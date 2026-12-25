package archive

import (
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Felix2yu/qbhive/internal/config"
	"github.com/Felix2yu/qbhive/internal/filemgr"
	"github.com/Felix2yu/qbhive/internal/logger"
	"github.com/Felix2yu/qbhive/internal/models"
	qb "github.com/Felix2yu/qbhive/internal/qbittorrent"
)

const (
	defaultRemoveInterval = 60
	defaultBatchSize      = 100
	// progressDone 与 filemgr 的完成判定同阈值：qB 的 progress 是浮点，
	// 完成的任务偶尔报 0.9999 而不是 1
	progressDone = 0.999
)

// FileState 是移除判定需要的 filemgr 视图：文件侧还有没有在跑或待落地的操作。
// 用接口而不是 *filemgr.Manager，是为了让移除矩阵测试能直接摆出各种文件侧操作已结束状态，
// 不必把清理/转码整条流水线跑一遍。
type FileState interface {
	Settled(hash string, quiet time.Duration) bool
	Idle(hash string) bool
}

// Remover 移除扫描器：把已完成且文件处理完毕的任务从 qB 移除（磁盘文件保留），
// 元数据先落账本，此后仍可检索。
//
// 自带 ticker，不挂在 filemgr 的扫描循环里：filemgr 的完成态白名单不含
// missingFiles，那 7000+ 条空壳根本进不了它的循环，移除必须自己扫。
type Remover struct {
	cfg    *config.Manager
	client *qb.Client
	store  *Store
	files  FileState

	torrentCache *qb.TorrentCache

	// nowFn 仅测试注入固定时钟；为 nil 时使用系统时间。
	nowFn func() int64

	stop       chan struct{}
	tickerStop chan struct{}

	// lifeMu 串行化 Start/Reload/Stop 对 tickerStop 的读-close-重建。
	// 两次并发的配置保存会同时走到 Reload，不加锁就是 close of closed channel。
	lifeMu sync.Mutex

	mu     sync.Mutex
	notify func(title, body string)
}

func NewRemover(cfg *config.Manager, client *qb.Client, store *Store, files FileState) *Remover {
	return &Remover{
		cfg:    cfg,
		client: client,
		store:  store,
		files:  files,
		stop:   make(chan struct{}),
	}
}

// SetTorrentCache 注入共享任务快照（装配层在 Start 之前调用一次）
func (r *Remover) SetTorrentCache(c *qb.TorrentCache) { r.torrentCache = c }

func (r *Remover) nowUnix() int64 {
	if r.nowFn != nil {
		return r.nowFn()
	}
	return time.Now().Unix()
}

// SetNotifier 注入通知通道，nil 时静默跳过
func (r *Remover) SetNotifier(fn func(title, body string)) {
	r.mu.Lock()
	r.notify = fn
	r.mu.Unlock()
}

func (r *Remover) SetClient(c *qb.Client) { r.client = c }

func (r *Remover) interval() time.Duration {
	sec := r.cfg.Get().Archive.Interval
	if sec <= 0 {
		sec = defaultRemoveInterval
	}
	return time.Duration(sec) * time.Second
}

func (r *Remover) Start() {
	r.lifeMu.Lock()
	defer r.lifeMu.Unlock()
	if !r.cfg.Get().Archive.Enabled {
		logger.Info.Println("归档移除已停用")
		return
	}
	logger.Info.Printf("归档移除启动，间隔=%s", r.interval())
	r.runTicker(r.interval())
}

func (r *Remover) Reload(c *qb.Client) {
	r.lifeMu.Lock()
	defer r.lifeMu.Unlock()
	if c != nil {
		r.client = c
	}
	if r.tickerStop != nil {
		close(r.tickerStop)
		r.tickerStop = nil
	}
	if !r.cfg.Get().Archive.Enabled {
		logger.Info.Println("归档移除已停用（重载）")
		return
	}
	logger.Info.Printf("归档移除重载，间隔=%s", r.interval())
	r.runTicker(r.interval())
}

// runTicker 调用方必须持有 lifeMu
func (r *Remover) runTicker(interval time.Duration) {
	r.tickerStop = make(chan struct{})
	stop := r.tickerStop
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-r.stop:
				return
			case <-ticker.C:
				r.scan()
			}
		}
	}()
}

func (r *Remover) Stop() {
	r.lifeMu.Lock()
	defer r.lifeMu.Unlock()
	close(r.stop)
	if r.tickerStop != nil {
		close(r.tickerStop)
		r.tickerStop = nil
	}
}

// allTorrents 优先读共享快照，未就绪时回退直连
func (r *Remover) allTorrents() ([]models.QBTorrent, error) {
	if r.torrentCache != nil {
		if list, err := r.torrentCache.GetTorrents("all", "", ""); err == nil {
			return list, nil
		}
	}
	return r.client.GetTorrents("all", "", "")
}

// scan 一轮移除：判定 → 先建档并 Sync → 再批量移除任务 → 回填移除时刻。
// 顺序不能反：账本写失败却删了任务，就是不可逆的元数据丢失。
func (r *Remover) scan() {
	ac := r.cfg.Get().Archive
	if !ac.Enabled {
		return
	}
	list, err := r.allTorrents()
	if err != nil {
		logger.Warn.Printf("归档移除获取任务列表失败：%v", err)
		return
	}

	batchSize := ac.BatchSize
	if batchSize <= 0 {
		batchSize = defaultBatchSize
	}
	dryRun := ac.DryRun == nil || *ac.DryRun
	exempt := ac.ExemptLostFiles == nil || *ac.ExemptLostFiles
	quiet := time.Duration(ac.QuietMinutes) * time.Minute
	now := r.nowUnix()

	var batch []string
	var recorded int
	for _, t := range list {
		if t.Hash == "" {
			continue
		}
		reason, ok := r.candidate(t, ac, exempt, quiet, now)
		if !ok {
			continue
		}
		rec, exists := r.store.Get(t.Hash)
		// 已移除但快照还残留着这条（快照最多旧 2s）：不再重复处理
		if exists && rec.RemovedAt > 0 {
			continue
		}
		if !exists {
			if err := r.store.Append(buildRecord(t, reason)); err != nil {
				// 写失败绝不删：这条留在 qB 里，下轮重试
				logger.Warn.Printf("归档移除建档失败，跳过 %s：%v", t.Name, err)
				continue
			}
			recorded++
		}
		if dryRun {
			continue
		}
		batch = append(batch, t.Hash)
		if len(batch) >= batchSize {
			break
		}
	}

	if len(batch) == 0 {
		if dryRun && recorded > 0 {
			logger.Info.Printf("归档移除试运行：本轮新建档 %d 条候选，未发出任何删除请求（账本共 %d 条）",
				recorded, r.store.Len())
			r.sendNotify("归档移除试运行",
				"本轮新增 "+strconv.Itoa(recorded)+" 条候选，未移除任何任务。核对历史页后关闭试运行即可开始移除。")
		}
		return
	}
	r.remove(batch)
}

// remove 提交一批移除并回填移除时刻。deleteFiles 恒 false：
// qB 的删除按元数据路径走、不看完成度，未转码任务的完好原片会被一把删光。
func (r *Remover) remove(batch []string) {
	if err := r.client.DeleteTorrents(batch, false); err != nil {
		logger.Warn.Printf("归档移除移除 %d 条任务失败（文件未动，下轮重试）：%v", len(batch), err)
		return
	}
	ts := r.nowUnix()
	for _, h := range batch {
		if err := r.store.MarkRemoved(h, ts); err != nil {
			logger.Warn.Printf("归档移除回填时刻失败 %s：%v", h, err)
		}
	}
	logger.Info.Printf("归档移除：已移除 %d 条任务（磁盘文件保留），账本共 %d 条", len(batch), r.store.Len())
}

// ManualRemove 手动移除指定 hash（历史页的「确认移除」），绕过 dryRun。
// 只处理快照里还在的任务：已经不在 qB 里的没什么可移除的。
func (r *Remover) ManualRemove(hashes []string) (int, error) {
	if len(hashes) == 0 {
		return 0, nil
	}
	list, err := r.allTorrents()
	if err != nil {
		return 0, err
	}
	want := make(map[string]bool, len(hashes))
	for _, h := range hashes {
		want[h] = true
	}
	var batch []string
	for _, t := range list {
		if !want[t.Hash] {
			continue
		}
		if rec, ok := r.store.Get(t.Hash); !ok {
			if err := r.store.Append(buildRecord(t, ReasonManual)); err != nil {
				logger.Warn.Printf("归档手动移除建档失败，跳过 %s：%v", t.Name, err)
				continue
			}
		} else if rec.RemovedAt > 0 {
			continue
		}
		batch = append(batch, t.Hash)
	}
	if len(batch) == 0 {
		return 0, nil
	}
	if err := r.client.DeleteTorrents(batch, false); err != nil {
		return 0, err
	}
	ts := r.nowUnix()
	for _, h := range batch {
		if err := r.store.MarkRemoved(h, ts); err != nil {
			logger.Warn.Printf("归档手动移除回填时刻失败 %s：%v", h, err)
		}
	}
	return len(batch), nil
}

// candidate 判定一条任务本轮能不能移除，返回移除理由。
//
//	实体缺失：missingFiles/error 且有过完成时间 —— 原片已被转码清理，只剩空壳
//	文件完好已完成：做种态且 progress 达标 —— 还要过做种门槛
//
// 两条路径都要求名单不跳过、文件侧操作已结束。
func (r *Remover) candidate(t models.QBTorrent, ac models.ArchiveConfig, exempt bool, quiet time.Duration, now int64) (string, bool) {
	if skip, _ := filemgr.MatchLists(t.Category, t.Tags,
		ac.CategoryInclude, ac.CategoryExclude, ac.TagInclude, ac.TagExclude); skip {
		return "", false
	}

	lost := (t.State == "missingFiles" || t.State == "error") && t.CompletedOn > 0
	healthy := isSeedingState(t.State) && t.Progress >= progressDone
	if !lost && !healthy {
		return "", false
	}

	if lost {
		// 实体缺失的任务进不了 filemgr 的完成态白名单，多数根本没有记录，
		// 用 Settled 判会一条都移除不了；但仍可能有在跑的转码命令，所以看 Idle
		if !r.files.Idle(t.Hash) {
			return "", false
		}
		if exempt {
			return ReasonLostFiles, true
		}
	} else if !r.files.Settled(t.Hash, quiet) {
		return "", false
	}

	return seedingGate(t, ac, now)
}

// seedingGate 做种门槛：比率 / 时长 / 上传量三者任一达标即可。
// 门槛值 <=0 表示该判据不启用——老配置升级后三个都是 0，文件完好已完成任务一条都不移除。
func seedingGate(t models.QBTorrent, ac models.ArchiveConfig, now int64) (string, bool) {
	if ac.MinRatio > 0 && t.Ratio >= ac.MinRatio {
		return ReasonRatio, true
	}
	if ac.MinHours > 0 && t.CompletedOn > 0 && now-t.CompletedOn >= int64(ac.MinHours)*3600 {
		return ReasonHours, true
	}
	if ac.MinUploadedMB > 0 && t.Uploaded >= ac.MinUploadedMB*1024*1024 {
		return ReasonUploaded, true
	}
	return "", false
}

// isSeedingState 与 filemgr / scheduler 的完成态白名单保持一致。
// checkingUP（校验中）不算：此时磁盘状态不可信。
func isSeedingState(state string) bool {
	switch state {
	case "stoppedUP", "stalledUP", "uploading", "queuedUP", "forcedUP":
		return true
	}
	return false
}

func buildRecord(t models.QBTorrent, reason string) Record {
	return Record{
		Hash:        t.Hash,
		Name:        t.Name,
		Category:    t.Category,
		Tags:        t.Tags,
		SavePath:    t.SavePath,
		ContentPath: t.ContentPath,
		Tracker:     t.Tracker,
		Magnet:      BuildMagnet(t.Hash, t.Name, t.Tracker),
		Size:        t.Size,
		Uploaded:    t.Uploaded,
		AddedOn:     t.AddedOn,
		CompletedOn: t.CompletedOn,
		Ratio:       t.Ratio,
		Reason:      reason,
	}
}

// BuildMagnet 用 qB 已报的字段拼磁链，不调 torrents/trackers
// （7000+ 条就是 7000+ 次额外请求）。tracker 为空时只带 btih 与 dn。
func BuildMagnet(hash, name, tracker string) string {
	if hash == "" {
		return ""
	}
	var b strings.Builder
	b.WriteString("magnet:?xt=urn:btih:")
	b.WriteString(hash)
	if name != "" {
		b.WriteString("&dn=")
		b.WriteString(url.QueryEscape(name))
	}
	if tracker != "" {
		b.WriteString("&tr=")
		b.WriteString(url.QueryEscape(tracker))
	}
	return b.String()
}

func (r *Remover) sendNotify(title, body string) {
	r.mu.Lock()
	fn := r.notify
	r.mu.Unlock()
	if fn != nil {
		fn(title, body)
	}
}
