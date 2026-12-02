package archive

import (
	"sort"
	"strings"

	"github.com/Felix2yu/qbhive/internal/models"
)

// 历史合并视图的状态。账本记录与 qB 当前任务按 info hash 去重后，
// 每条记录带一个状态，前端据此区分「下载过但还留着」和「已经归档」。
const (
	StatusArchived = "archived" // 已归档：账本有记录，且已从 qB 移除
	StatusPending  = "pending"  // 待移除：账本已建档，任务仍在 qB
	StatusRequeued = "requeued" // 重新下载：账本显示已移除，qB 中又出现了同一 hash
	StatusLive     = "live"     // 未归档：qB 中存在，账本没有
	StatusOrphan   = "orphan"   // 候选已丢失：账本未移除，但 qB 中已找不到任务
)

// HistoryItem 历史页的一行：账本记录字段 + 与 qB 合并后的来源状态。
// Record 匿名内嵌，JSON 字段保持与旧接口一致，前端旧字段不用改。
type HistoryItem struct {
	Record
	Status    string  `json:"status"`
	InLedger  bool    `json:"inLedger"`
	InQb      bool    `json:"inQb"`
	LiveState string  `json:"liveState,omitempty"` // qB 原始 state，已归档记录为空
	Progress  float64 `json:"progress,omitempty"`  // qB 当前进度，仅 InQb 时有意义
}

// SearchHistory 合并账本与 qB 当前任务后做过滤、排序、分页，返回命中总数。
//
// live 为 qB 全量任务快照；liveReady 为 false（qB 未连接、快照未就绪）时
// 只返回账本记录，状态按 RemovedAt 判定——不能把「没拿到 qB 数据」误判成
// 「任务已从 qB 消失」。
func (s *Store) SearchHistory(q Query, live []models.QBTorrent, liveReady bool) ([]HistoryItem, int) {
	s.mu.Lock()
	ledger := make([]Record, 0, len(s.records))
	for _, r := range s.records {
		ledger = append(ledger, r)
	}
	s.mu.Unlock()

	// qB 的 hash 大小写不保证统一；合并与去重一律按小写。
	liveByHash := make(map[string]models.QBTorrent, len(live))
	if liveReady {
		for _, t := range live {
			if t.Hash == "" {
				continue
			}
			liveByHash[strings.ToLower(t.Hash)] = t
		}
	}

	items := make([]HistoryItem, 0, len(ledger)+len(liveByHash))
	for _, r := range ledger {
		key := strings.ToLower(r.Hash)
		t, inQb := liveByHash[key]
		if !liveReady {
			inQb = false
		}
		if inQb {
			delete(liveByHash, key)
		}
		items = append(items, historyItemFromLedger(r, t, inQb, liveReady))
	}
	if liveReady {
		for _, t := range liveByHash {
			items = append(items, historyItemFromLive(t))
		}
	}

	needle := strings.ToLower(strings.TrimSpace(q.Q))
	category := strings.TrimSpace(q.Category)
	tag := strings.ToLower(strings.TrimSpace(q.Tag))
	status := strings.ToLower(strings.TrimSpace(q.Status))
	if q.Pending {
		status = StatusPending
	}
	filtered := make([]HistoryItem, 0, len(items))
	for _, it := range items {
		if needle != "" &&
			!strings.Contains(strings.ToLower(it.Name), needle) &&
			!strings.Contains(strings.ToLower(it.SavePath), needle) {
			continue
		}
		if category != "" && it.Category != category {
			continue
		}
		if tag != "" && !hasTag(it.Tags, tag) {
			continue
		}
		if q.From > 0 && it.CompletedOn < q.From {
			continue
		}
		if q.To > 0 && it.CompletedOn > q.To {
			continue
		}
		if !matchHistoryStatus(it, status) {
			continue
		}
		filtered = append(filtered, it)
	}

	sortHistoryItems(filtered, q.Sort, strings.EqualFold(q.Order, "asc"))

	total := len(filtered)
	offset := q.Offset
	if offset < 0 {
		offset = 0
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > maxLimit {
		limit = maxLimit
	}
	out := make([]HistoryItem, 0, limit)
	for i := offset; i < total && len(out) < limit; i++ {
		out = append(out, filtered[i])
	}
	return out, total
}

// historyItemFromLedger 把账本记录与同 hash 的 qB 任务合并。
// 任务仍在 qB 时，名称/分类/标签/路径等取 qB 的实时值（可能已被用户改名），
// RemovedAt 与磁链仍以账本为准。
func historyItemFromLedger(r Record, t models.QBTorrent, inQb, liveReady bool) HistoryItem {
	it := HistoryItem{Record: r, InLedger: true, InQb: inQb}
	if inQb {
		it.LiveState = t.State
		it.Progress = t.Progress
		mergeLiveTorrent(&it.Record, t)
	}
	switch {
	case r.RemovedAt > 0 && inQb:
		it.Status = StatusRequeued
	case r.RemovedAt > 0:
		it.Status = StatusArchived
	case inQb:
		it.Status = StatusPending
	case liveReady:
		// 账本还没回填 RemovedAt，qB 里却已经没有它：多半是用户手动删了任务。
		it.Status = StatusOrphan
	default:
		// qB 快照不可用，只能按账本状态展示，不能断言任务已消失。
		it.Status = StatusPending
	}
	if it.Magnet == "" {
		it.Magnet = BuildMagnet(it.Hash, it.Name, it.Tracker)
	}
	return it
}

// historyItemFromLive 把只在 qB 中、尚未归档的任务转成历史行。
func historyItemFromLive(t models.QBTorrent) HistoryItem {
	r := Record{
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
	}
	return HistoryItem{
		Record:    r,
		Status:    StatusLive,
		InLedger:  false,
		InQb:      true,
		LiveState: t.State,
		Progress:  t.Progress,
	}
}

// mergeLiveTorrent 用 qB 的实时字段覆盖账本里可能过期的元数据。
// 数值字段只在 qB 有有效值时覆盖：qB 对未完成任务的 completion_on 报 0，
// 不能把它盖到账本已有的完成时间上。
func mergeLiveTorrent(r *Record, t models.QBTorrent) {
	if t.Name != "" {
		r.Name = t.Name
	}
	// 分类/标签/保存路径以 qB 当前值为准：用户可能在归档前改过，
	// 清空分类也要如实反映，不能继续显示账本里的旧快照。
	r.Category = t.Category
	r.Tags = t.Tags
	if t.SavePath != "" {
		r.SavePath = t.SavePath
	}
	if t.ContentPath != "" {
		r.ContentPath = t.ContentPath
	}
	if t.Tracker != "" {
		r.Tracker = t.Tracker
	}
	if t.Size > 0 {
		r.Size = t.Size
	}
	r.Uploaded = t.Uploaded
	r.Ratio = t.Ratio
	if t.AddedOn > 0 {
		r.AddedOn = t.AddedOn
	}
	if t.CompletedOn > 0 {
		r.CompletedOn = t.CompletedOn
	}
}

// matchHistoryStatus 判定合并视图的状态筛选。未知值等同全部，
// 与 qB 对未知 filter 静默回退的语义一致。
func matchHistoryStatus(it HistoryItem, status string) bool {
	switch status {
	case "", "all":
		return true
	case "ledger":
		return it.InLedger
	case "inqb":
		return it.InQb
	case "live":
		return !it.InLedger && it.InQb
	case "archived":
		return it.Status == StatusArchived
	case "pending":
		// 与旧 pending 语义一致：账本已建档未移除；live-only 任务没有 RemovedAt，
		// 绝不能混进「确认移除候选」，否则会误删用户还在下载的任务。
		return it.InLedger && it.RemovedAt == 0
	case "orphan":
		return it.Status == StatusOrphan
	case "requeued":
		return it.Status == StatusRequeued
	default:
		return true
	}
}

// sortHistoryItems 与账本排序共用字段语义，hash 作为稳定的末级键。
func sortHistoryItems(list []HistoryItem, field string, asc bool) {
	less := func(a, b HistoryItem) bool { return recordLess(a.Record, b.Record, field) }
	sort.Slice(list, func(i, j int) bool {
		a, b := list[i], list[j]
		if less(a, b) != less(b, a) {
			if asc {
				return less(a, b)
			}
			return less(b, a)
		}
		return a.Hash < b.Hash
	})
}
