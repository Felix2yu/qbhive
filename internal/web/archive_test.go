package web

// 归档接口测试。账本自身的过滤/排序/分页语义在 internal/archive/store_test.go 里覆盖，
// 这里只验证 web 层该做的事：查询参数有没有真的传进 Query、鉴权是否挡住写操作、
// 逃生口是否只动账本不动 qB、手动移除是否绕过 dryRun 且 deleteFiles 恒 false。

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Felix2yu/qbhive/internal/archive"
	"github.com/Felix2yu/qbhive/internal/models"
	qb "github.com/Felix2yu/qbhive/internal/qbittorrent"
	"github.com/gin-gonic/gin"
)

// =============== 夹具 ===============

type archiveEnv struct {
	srv   *Server
	store *archive.Store
	qb    *mockQB
	dir   string
}

func newArchiveEnv(t *testing.T, token, torrentsBody string) *archiveEnv {
	t.Helper()
	m := newMockQB(t)
	if torrentsBody == "" {
		// 账本接口测试默认让 qB 空着，避免历史合并视图引入与用例无关的任务；
		// 需要验证合并时再显式传入 qB 任务列表。
		torrentsBody = "[]"
	}
	m.torrentsBody = torrentsBody
	dir := t.TempDir()
	s := setupTestServerFull(t, dir, m.URL(), token)
	store := archive.NewStore(filepath.Join(dir, "archive.jsonl"))
	s.SetArchive(store, archive.NewRemover(s.cfg, s.qbClient, store, s.fileMgr))
	return &archiveEnv{srv: s, store: store, qb: m, dir: dir}
}

func (e *archiveEnv) seed(t *testing.T, recs ...archive.Record) {
	t.Helper()
	for _, r := range recs {
		if err := e.store.Append(r); err != nil {
			t.Fatalf("写入账本失败：%v", err)
		}
	}
}

// archiveRouter 只挂归档三条路由，但带上与 Start 相同的鉴权中间件
func archiveRouter(s *Server) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(s.authMiddleware())
	api := r.Group("/api")
	api.GET("/archive", s.archiveSearch)
	api.POST("/archive/remove", s.archiveRemove)
	api.DELETE("/archive/:hash", s.archiveDelete)
	return r
}

func archRecord(hash, name, category, tags, savePath string, size, completedOn, removedAt int64) archive.Record {
	return archive.Record{
		Hash: hash, Name: name, Category: category, Tags: tags,
		SavePath: savePath, ContentPath: savePath + "/" + name,
		Tracker: "http://tr.example/announce",
		Magnet:  "magnet:?xt=urn:btih:" + hash,
		Size:    size, Uploaded: size * 2, AddedOn: completedOn - 100,
		CompletedOn: completedOn, Ratio: 2, RemovedAt: removedAt,
		Reason: archive.ReasonLostFiles,
	}
}

// seedThree 三条记录，每个过滤维度都能单独区分出来；h3 是已建档未移除的候选。
// size 刻意与 name/completedOn 不同序：否则「sort 参数没接上」也会因为
// 默认 completedOn 排序恰好同序而测不出来。
func (e *archiveEnv) seedThree(t *testing.T) {
	e.seed(t,
		archRecord("h1", "Alpha.mkv", "电影", "转码,4k", "/media/alpha", 300, 1000, 1100),
		archRecord("h2", "Beta.mkv", "剧集", "4k", "/media/beta", 100, 2000, 2100),
		archRecord("h3", "Gamma.mkv", "电影", "转码", "/data/gamma", 200, 3000, 0),
	)
}

type archivePage struct {
	Records []archive.Record `json:"records"`
	Total   int              `json:"total"`
}

func searchArchive(t *testing.T, r *gin.Engine, query string) archivePage {
	t.Helper()
	w := serveJSON(t, r, "GET", "/api/archive?"+query, "")
	if w.Code != 200 {
		t.Fatalf("检索应返回 200，got %d body=%s", w.Code, w.Body.String())
	}
	resp := decodeAPI(t, w)
	if !resp.Success {
		t.Fatalf("检索应 success，got message=%q", resp.Message)
	}
	var page archivePage
	resp.bindData(t, &page)
	return page
}

func hashesOf(page archivePage) string {
	out := make([]string, 0, len(page.Records))
	for _, r := range page.Records {
		out = append(out, r.Hash)
	}
	return strings.Join(out, ",")
}

// mockDeletes 取出 mock 收到的 /torrents/delete 请求参数
func mockDeletes(m *mockQB) []url.Values {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []url.Values
	for _, a := range m.actionReq {
		if !strings.HasPrefix(a, "/api/v2/torrents/delete?") {
			continue
		}
		v, err := url.ParseQuery(strings.TrimPrefix(a, "/api/v2/torrents/delete?"))
		if err != nil {
			continue
		}
		out = append(out, v)
	}
	return out
}

func archBoolPtr(b bool) *bool { return &b }

const twoTasksJSON = `[{"hash":"aaa","name":"A.mkv","state":"stoppedUP","progress":1,"size":100,` +
	`"completion_on":1000,"added_on":900,"save_path":"/media/a","category":"电影","tags":"转码","tracker":"http://tr/announce"},` +
	`{"hash":"bbb","name":"B.mkv","state":"missingFiles","progress":1,"size":200,` +
	`"completion_on":2000,"added_on":1900,"save_path":"/media/b","category":"剧集","tags":"","tracker":""}]`

// =============== GET /api/archive：查询参数是否真的落到 Query ===============

func TestArchiveSearch_QueryParams(t *testing.T) {
	e := newArchiveEnv(t, "", "")
	e.seedThree(t)
	r := archiveRouter(e.srv)

	// 未指定排序时默认 completedOn 降序，即 h3,h2,h1
	cases := []struct {
		name  string
		query url.Values
		want  string
	}{
		{"无参数返回全部", url.Values{}, "h3,h2,h1"},
		{"q 匹配名称且大小写不敏感", url.Values{"q": {"aLpHa"}}, "h1"},
		{"q 匹配保存路径", url.Values{"q": {"/DATA"}}, "h3"},
		{"q 无命中", url.Values{"q": {"不存在"}}, ""},
		{"category 精确匹配", url.Values{"category": {"电影"}}, "h3,h1"},
		{"category 不做子串匹配", url.Values{"category": {"电"}}, ""},
		{"tag 命中标签串中任一项", url.Values{"tag": {"4K"}}, "h2,h1"},
		{"tag 中文", url.Values{"tag": {"转码"}}, "h3,h1"},
		{"from 按完成时间下界", url.Values{"from": {"2000"}}, "h3,h2"},
		{"to 按完成时间上界", url.Values{"to": {"2000"}}, "h2,h1"},
		{"from+to 闭区间", url.Values{"from": {"2000"}, "to": {"2000"}}, "h2"},
		{"pending=1 只看候选", url.Values{"pending": {"1"}}, "h3"},
		{"pending=true 同义", url.Values{"pending": {"true"}}, "h3"},
		{"pending=0 不过滤", url.Values{"pending": {"0"}}, "h3,h2,h1"},
		{"sort=name 升序", url.Values{"sort": {"name"}, "order": {"asc"}}, "h1,h2,h3"},
		{"sort=name 降序", url.Values{"sort": {"name"}, "order": {"desc"}}, "h3,h2,h1"},
		{"sort=size 升序", url.Values{"sort": {"size"}, "order": {"asc"}}, "h2,h3,h1"},
		{"sort=size 降序", url.Values{"sort": {"size"}, "order": {"desc"}}, "h1,h3,h2"},
		{"sort=addedOn 升序", url.Values{"sort": {"addedOn"}, "order": {"asc"}}, "h1,h2,h3"},
		{"sort=removedAt 升序", url.Values{"sort": {"removedAt"}, "order": {"asc"}}, "h3,h1,h2"},
		{"sort=completedOn 显式降序", url.Values{"sort": {"completedOn"}, "order": {"desc"}}, "h3,h2,h1"},
		{"offset+limit 翻页", url.Values{"sort": {"name"}, "order": {"asc"}, "offset": {"1"}, "limit": {"1"}}, "h2"},
		{"非法 limit/offset 走默认值", url.Values{"limit": {"abc"}, "offset": {"abc"}}, "h3,h2,h1"},
		{"非法 from/to 视为不限", url.Values{"from": {"abc"}, "to": {"abc"}}, "h3,h2,h1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			page := searchArchive(t, r, tc.query.Encode())
			if got := hashesOf(page); got != tc.want {
				t.Errorf("want %q got %q", tc.want, got)
			}
		})
	}
}

func TestArchiveSearch_TotalIsMatchCountNotPageSize(t *testing.T) {
	e := newArchiveEnv(t, "", "")
	e.seedThree(t)
	page := searchArchive(t, archiveRouter(e.srv), "limit=1&offset=0")
	if page.Total != 3 {
		t.Errorf("total 应是命中总数 3，got %d", page.Total)
	}
	if len(page.Records) != 1 {
		t.Errorf("本页应只有 1 条，got %d", len(page.Records))
	}
}

func TestArchiveSearch_EmptyIsArrayNotNull(t *testing.T) {
	e := newArchiveEnv(t, "", "")
	w := serveJSON(t, archiveRouter(e.srv), "GET", "/api/archive", "")
	var resp struct {
		Data struct {
			Records json.RawMessage `json:"records"`
			Total   int             `json:"total"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if string(resp.Data.Records) != "[]" {
		t.Errorf("空账本的 records 必须是 []（前端会读 .length），got %s", resp.Data.Records)
	}
	if resp.Data.Total != 0 {
		t.Errorf("total 应为 0，got %d", resp.Data.Total)
	}
}

func TestArchiveSearch_RecordCarriesMagnetAndPaths(t *testing.T) {
	e := newArchiveEnv(t, "", "")
	e.seed(t, archRecord("h1", "Alpha.mkv", "电影", "转码", "/media/alpha", 100, 1000, 1100))
	page := searchArchive(t, archiveRouter(e.srv), "")
	if len(page.Records) != 1 {
		t.Fatalf("应有 1 条，got %d", len(page.Records))
	}
	r := page.Records[0]
	if r.Magnet != "magnet:?xt=urn:btih:h1" {
		t.Errorf("磁链应原样下发供前端复制，got %q", r.Magnet)
	}
	if r.SavePath != "/media/alpha" || r.ContentPath != "/media/alpha/Alpha.mkv" {
		t.Errorf("路径字段丢失：%+v", r)
	}
	if r.RemovedAt != 1100 || r.Reason != archive.ReasonLostFiles {
		t.Errorf("移除时刻/理由丢失：%+v", r)
	}
}

func TestArchiveSearch_ModuleNotLoaded(t *testing.T) {
	s := setupTestServerFull(t, t.TempDir(), "", "")
	w := serveJSON(t, archiveRouter(s), "GET", "/api/archive", "")
	if w.Code != 500 {
		t.Fatalf("未注入账本应返回 500，got %d", w.Code)
	}
	if resp := decodeAPI(t, w); resp.Success || resp.Message == "" {
		t.Errorf("应 success=false 且带说明，got %+v", resp)
	}
}

// =============== GET /api/archive：账本 + qB 合并视图 ===============

type archiveHistoryPage struct {
	Records     []archive.HistoryItem `json:"records"`
	Total       int                   `json:"total"`
	LiveReady   bool                  `json:"liveReady"`
	LiveWarming bool                  `json:"liveWarming"`
}

func searchArchiveHistory(t *testing.T, r *gin.Engine, query string) archiveHistoryPage {
	t.Helper()
	w := serveJSON(t, r, "GET", "/api/archive?"+query, "")
	if w.Code != 200 {
		t.Fatalf("检索应返回 200，got %d body=%s", w.Code, w.Body.String())
	}
	resp := decodeAPI(t, w)
	if !resp.Success {
		t.Fatalf("检索应 success，got message=%q", resp.Message)
	}
	var page archiveHistoryPage
	resp.bindData(t, &page)
	return page
}

func historyItemsByHash(page archiveHistoryPage) map[string]archive.HistoryItem {
	out := make(map[string]archive.HistoryItem, len(page.Records))
	for _, it := range page.Records {
		out[it.Hash] = it
	}
	return out
}

// 同 hash 的账本记录与 qB 任务只出现一次，状态按「是否已移除 / 是否仍在 qB」区分。
const archiveMergeJSON = `[` +
	`{"hash":"h2","name":"Gamma 在库改名","state":"stoppedUP","progress":1,"size":200,` +
	`"completion_on":3000,"added_on":2900,"save_path":"/data/gamma-new","category":"剧集","tags":"4k",` +
	`"tracker":"http://tr/gamma"},` +
	`{"hash":"h5","name":"Requeued 重下","state":"downloading","progress":0.2,"size":250,` +
	`"completion_on":0,"added_on":5000,"save_path":"/media/requeued","category":"电影","tags":"4k",` +
	`"tracker":"http://tr/requeued"},` +
	`{"hash":"h4","name":"Delta 未归档","state":"downloading","progress":0.5,"size":400,` +
	`"completion_on":0,"added_on":4000,"save_path":"/media/delta","category":"动漫","tags":"追番",` +
	`"tracker":"http://tr/delta"}]`

// 合并夹具覆盖四种状态：
// h1 已归档（qB 无）、h2 待移除（qB 有）、h3 候选已丢失（qB 无）、
// h5 重新下载（账本已移除但 qB 又有）、h4 未归档（仅 qB）。
func seedMergeLedger(t *testing.T, e *archiveEnv) {
	t.Helper()
	e.seed(t,
		archRecord("h1", "Alpha.mkv", "电影", "转码", "/media/alpha", 300, 1000, 1100),
		archRecord("h2", "Gamma.mkv", "电影", "转码", "/data/gamma", 200, 3000, 0),
		archRecord("h3", "Orphan.mkv", "剧集", "4k", "/data/orphan", 150, 2500, 0),
		archRecord("h5", "Requeued.mkv", "电影", "4k", "/media/requeued", 250, 1500, 1600),
	)
}

func TestArchiveSearch_MergesLedgerAndQbTasks(t *testing.T) {
	e := newArchiveEnv(t, "", archiveMergeJSON)
	seedMergeLedger(t, e)
	page := searchArchiveHistory(t, archiveRouter(e.srv), "")

	if !page.LiveReady {
		t.Fatal("qB 可达时 liveReady 应为 true")
	}
	if page.Total != 5 || len(page.Records) != 5 {
		t.Fatalf("账本 4 条 + 仅在 qB 的 h4 应合并成 5 条，got total=%d len=%d", page.Total, len(page.Records))
	}
	by := historyItemsByHash(page)
	if len(by) != 5 {
		t.Fatalf("同 hash 不能重复出现，got %d 个唯一 hash", len(by))
	}

	if it := by["h1"]; it.Status != archive.StatusArchived || it.InQb || !it.InLedger {
		t.Errorf("h1 已从 qB 移除，应是 archived：%+v", it)
	}
	if it := by["h2"]; it.Status != archive.StatusPending || !it.InQb || !it.InLedger {
		t.Errorf("h2 仍在 qB，应是 pending：%+v", it)
	} else {
		if it.Name != "Gamma 在库改名" || it.Category != "剧集" || it.SavePath != "/data/gamma-new" {
			t.Errorf("h2 应显示 qB 的实时元数据：%+v", it)
		}
		if it.LiveState != "stoppedUP" || it.Progress != 1 {
			t.Errorf("h2 应带 qB 状态与进度：%+v", it)
		}
	}
	if it := by["h3"]; it.Status != archive.StatusOrphan || it.InQb {
		t.Errorf("h3 账本未移除但 qB 已无任务，应是 orphan：%+v", it)
	}
	if it := by["h5"]; it.Status != archive.StatusRequeued || !it.InQb || it.RemovedAt != 1600 {
		t.Errorf("h5 账本已移除但 qB 又出现，应是 requeued 且保留 RemovedAt：%+v", it)
	}
	if it := by["h4"]; it.Status != archive.StatusLive || !it.InQb || it.InLedger {
		t.Errorf("h4 只在 qB 中，应是未归档 live：%+v", it)
	} else {
		if it.Magnet == "" || it.LiveState != "downloading" {
			t.Errorf("未归档任务也要带磁链和 qB 状态：%+v", it)
		}
	}

	// 搜索必须同时命中 qB 中未归档的任务
	page = searchArchiveHistory(t, archiveRouter(e.srv), "q="+url.QueryEscape("Delta"))
	if page.Total != 1 || len(page.Records) != 1 || page.Records[0].Hash != "h4" {
		t.Errorf("关键字搜到 qB 未归档任务 h4，got total=%d %+v", page.Total, page.Records)
	}
}

func TestArchiveSearch_MergedStatusFilters(t *testing.T) {
	e := newArchiveEnv(t, "", archiveMergeJSON)
	seedMergeLedger(t, e)
	r := archiveRouter(e.srv)

	cases := []struct {
		name  string
		query url.Values
		want  string
	}{
		{"仅在 qB", url.Values{"status": {"live"}}, "h4"},
		{"在 qB 中（含待移除与重新下载）", url.Values{"status": {"inqb"}}, "h2,h5,h4"},
		{"已归档", url.Values{"status": {"archived"}}, "h1"},
		{"仅账本", url.Values{"status": {"ledger"}}, "h2,h3,h5,h1"},
		{"待移除候选包含任务已丢失的账本记录", url.Values{"status": {"pending"}}, "h2,h3"},
		{"待移除候选不包含 live-only", url.Values{"pending": {"1"}}, "h2,h3"},
		{"候选已丢失", url.Values{"status": {"orphan"}}, "h3"},
		{"重新下载", url.Values{"status": {"requeued"}}, "h5"},
		{"未知状态等同全部", url.Values{"status": {"whatever"}}, "h2,h3,h5,h1,h4"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			page := searchArchiveHistory(t, r, tc.query.Encode())
			want := map[string]bool{}
			for _, h := range strings.Split(tc.want, ",") {
				if h != "" {
					want[h] = true
				}
			}
			if page.Total != len(want) {
				t.Errorf("total want %d got %d (%+v)", len(want), page.Total, page.Records)
			}
			for _, it := range page.Records {
				if !want[it.Hash] {
					t.Errorf("不该出现在结果里：%s (%s)", it.Hash, it.Status)
				}
			}
		})
	}
}

func TestArchiveSearch_RequeuedWhenQbHasArchivedHash(t *testing.T) {
	const requeuedJSON = `[{"hash":"h1","name":"Alpha 重下","state":"downloading","progress":0.1,` +
		`"size":300,"completion_on":0,"added_on":5000,"save_path":"/media/alpha","tracker":"http://tr/a"}]`
	e := newArchiveEnv(t, "", requeuedJSON)
	e.seedThree(t)

	page := searchArchiveHistory(t, archiveRouter(e.srv), "status=requeued")
	if page.Total != 1 || len(page.Records) != 1 {
		t.Fatalf("h1 账本已移除但 qB 又出现，应命中 1 条，got total=%d %+v", page.Total, page.Records)
	}
	it := page.Records[0]
	if it.Hash != "h1" || it.Status != archive.StatusRequeued || !it.InQb || !it.InLedger {
		t.Errorf("应标记 requeued 且保留账本归属：%+v", it)
	}
	if it.RemovedAt != 1100 {
		t.Errorf("RemovedAt 必须保留供前端解除守卫：%+v", it)
	}
}

// 装配了共享快照但首轮全量还没完成时，历史页先显示账本并告知前端
// warming（自动重试），不能为了合并再直连 qB 拉一遍全量。
func TestArchiveSearch_LiveSnapshotWarming(t *testing.T) {
	e := newArchiveEnv(t, "", "")
	e.srv.SetTorrentCache(qb.NewTorrentCache(e.qb.URL(), "u", "p", ""))
	e.seed(t, archRecord("h1", "Alpha.mkv", "电影", "转码", "/media/alpha", 100, 1000, 0))

	page := searchArchiveHistory(t, archiveRouter(e.srv), "")
	if page.LiveReady {
		t.Fatal("快照未就绪时 liveReady 必须为 false")
	}
	if !page.LiveWarming {
		t.Fatal("快照未就绪时应返回 liveWarming=true，前端据此自动重试")
	}
	if page.Total != 1 || len(page.Records) != 1 {
		t.Fatalf("应仍返回账本 1 条，got total=%d %+v", page.Total, page.Records)
	}
	if got := len(e.qb.torrentsRequests()); got != 0 {
		t.Errorf("快照未就绪时不该直连 qB 拉全量，got %d 次请求", got)
	}
}

// qB 不可达时只能展示账本，绝不能把候选误标成「任务已丢失」或凭空造出 live 行。
func TestArchiveSearch_QbUnavailableFallsBackToLedger(t *testing.T) {
	e := newArchiveEnv(t, "", "")
	e.seedThree(t)
	e.qb.torrentsStatus = http.StatusBadGateway
	e.qb.torrentsBody = "not-json"

	page := searchArchiveHistory(t, archiveRouter(e.srv), "")
	if page.LiveReady {
		t.Fatal("qB 请求失败时 liveReady 必须为 false")
	}
	if page.Total != 3 || len(page.Records) != 3 {
		t.Fatalf("应只返回账本 3 条，got total=%d len=%d", page.Total, len(page.Records))
	}
	for _, it := range page.Records {
		if it.InQb {
			t.Errorf("qB 不可达时不能标记 InQb：%+v", it)
		}
		if it.Hash == "h3" && it.Status != archive.StatusPending {
			t.Errorf("快照缺失不能把账本候选标成 orphan，got %q", it.Status)
		}
	}

	// 失败负缓存：短时间内再搜不应反复打超时的 qB
	before := len(e.qb.torrentsRequests())
	searchArchiveHistory(t, archiveRouter(e.srv), "q=Gamma")
	if after := len(e.qb.torrentsRequests()); after != before {
		t.Errorf("失败应缓存 5 秒，后续请求不该再打 qB，before=%d after=%d", before, after)
	}
}

// =============== DELETE /api/archive/:hash：逃生口 ===============

func TestArchiveDelete_RemovesRecordAndPersists(t *testing.T) {
	e := newArchiveEnv(t, "", "")
	e.seedThree(t)
	r := archiveRouter(e.srv)

	w := serveJSON(t, r, "DELETE", "/api/archive/h1", "")
	if w.Code != 200 {
		t.Fatalf("删除应返回 200，got %d body=%s", w.Code, w.Body.String())
	}
	if resp := decodeAPI(t, w); !resp.Success {
		t.Fatalf("应 success，got %+v", resp)
	}
	if _, ok := e.store.Get("h1"); ok {
		t.Error("h1 应已从账本移除")
	}
	if e.store.Len() != 2 {
		t.Errorf("应剩 2 条，got %d", e.store.Len())
	}
	// 落盘：重启后守卫读到的账本里也不该再有它
	reloaded := archive.NewStore(filepath.Join(e.dir, "archive.jsonl"))
	if _, ok := reloaded.Get("h1"); ok {
		t.Error("移除必须落盘，否则重启后守卫又开始拦")
	}
	// 逃生口只动账本：不碰 qB 的任务，也不碰磁盘文件
	if len(mockDeletes(e.qb)) != 0 {
		t.Errorf("逃生口不该向 qB 发删除请求，got %v", mockDeletes(e.qb))
	}
	if len(e.qb.torrentsRequests()) != 0 {
		t.Errorf("逃生口不该拉 qB 任务表，got %v", e.qb.torrentsRequests())
	}
}

func TestArchiveDelete_NotFound(t *testing.T) {
	e := newArchiveEnv(t, "", "")
	e.seedThree(t)
	w := serveJSON(t, archiveRouter(e.srv), "DELETE", "/api/archive/nope", "")
	if w.Code != 400 {
		t.Fatalf("不存在的记录应返回 400，got %d body=%s", w.Code, w.Body.String())
	}
	if resp := decodeAPI(t, w); resp.Success || resp.Message == "" {
		t.Errorf("应带错误说明，got %+v", resp)
	}
	if e.store.Len() != 3 {
		t.Errorf("失败的删除不该动账本，got %d 条", e.store.Len())
	}
}

func TestArchiveDelete_BlankHash(t *testing.T) {
	e := newArchiveEnv(t, "", "")
	w := serveJSON(t, archiveRouter(e.srv), "DELETE", "/api/archive/%20", "")
	if w.Code != 400 {
		t.Fatalf("空白 hash 应返回 400，got %d body=%s", w.Code, w.Body.String())
	}
	if resp := decodeAPI(t, w); resp.Success || !strings.Contains(resp.Message, "hash") {
		t.Errorf("应提示缺少 hash，got %+v", resp)
	}
}

func TestArchiveDelete_ModuleNotLoaded(t *testing.T) {
	s := setupTestServerFull(t, t.TempDir(), "", "")
	w := serveJSON(t, archiveRouter(s), "DELETE", "/api/archive/h1", "")
	if w.Code != 500 {
		t.Fatalf("未注入账本应返回 500，got %d", w.Code)
	}
}

// =============== POST /api/archive/remove：手动移除 ===============

func TestArchiveRemove_BypassesDryRunAndKeepsFiles(t *testing.T) {
	e := newArchiveEnv(t, "", twoTasksJSON)
	cfg := e.srv.cfg.Get()
	cfg.Archive.Enabled = true
	cfg.Archive.DryRun = archBoolPtr(true) // 手动移除必须绕过它
	e.srv.cfg.Set(cfg)

	w := serveJSON(t, archiveRouter(e.srv), "POST", "/api/archive/remove", `{"hashes":["aaa","bbb"]}`)
	if w.Code != 200 {
		t.Fatalf("手动移除应返回 200，got %d body=%s", w.Code, w.Body.String())
	}
	var data struct {
		Removed int `json:"removed"`
	}
	decodeAPI(t, w).bindData(t, &data)
	if data.Removed != 2 {
		t.Errorf("应移除 2 条，got %d", data.Removed)
	}

	dels := mockDeletes(e.qb)
	if len(dels) != 1 {
		t.Fatalf("应只发一次批量删除请求，got %d 次", len(dels))
	}
	if dels[0].Get("deleteFiles") != "false" {
		t.Errorf("deleteFiles 必须恒 false（磁盘文件保留），got %q", dels[0].Get("deleteFiles"))
	}
	if got := strings.Split(dels[0].Get("hashes"), "|"); len(got) != 2 {
		t.Errorf("两条 hash 应在同一批里，got %q", dels[0].Get("hashes"))
	}
	for _, h := range []string{"aaa", "bbb"} {
		rec, ok := e.store.Get(h)
		if !ok {
			t.Fatalf("%s 应已建档", h)
		}
		if rec.RemovedAt <= 0 {
			t.Errorf("%s 删成功后应填移除时刻，got %d", h, rec.RemovedAt)
		}
		if rec.Reason != archive.ReasonManual {
			t.Errorf("%s 移除理由应为 manual，got %q", h, rec.Reason)
		}
		if rec.Magnet == "" || rec.SavePath == "" {
			t.Errorf("%s 记录缺磁链或路径：%+v", h, rec)
		}
	}
}

func TestArchiveRemove_SkipsHashNotInQB(t *testing.T) {
	e := newArchiveEnv(t, "", twoTasksJSON)
	w := serveJSON(t, archiveRouter(e.srv), "POST", "/api/archive/remove", `{"hashes":["aaa","ghost"]}`)
	if w.Code != 200 {
		t.Fatalf("应返回 200，got %d body=%s", w.Code, w.Body.String())
	}
	var data struct {
		Removed int `json:"removed"`
	}
	decodeAPI(t, w).bindData(t, &data)
	if data.Removed != 1 {
		t.Errorf("qB 里没有的 hash 不该计数，got %d", data.Removed)
	}
	if _, ok := e.store.Get("ghost"); ok {
		t.Error("qB 里没有的任务不该建档")
	}
}

func TestArchiveRemove_BlankAndEmptyHashes(t *testing.T) {
	e := newArchiveEnv(t, "", twoTasksJSON)
	r := archiveRouter(e.srv)
	for _, body := range []string{`{"hashes":[]}`, `{"hashes":["  ",""]}`, `{}`} {
		w := serveJSON(t, r, "POST", "/api/archive/remove", body)
		if w.Code != 400 {
			t.Errorf("body=%s 应返回 400，got %d", body, w.Code)
		}
		if resp := decodeAPI(t, w); resp.Success || !strings.Contains(resp.Message, "hash") {
			t.Errorf("body=%s 应提示缺少 hash，got %+v", body, resp)
		}
	}
	if len(mockDeletes(e.qb)) != 0 {
		t.Error("参数不合法时不该发任何删除请求")
	}
}

// 非法 body 一律 400 且零副作用。绑定失败与「hash 列表为空」都会落到 400，
// 但前者必须报「参数错误」而不是「缺少任务 hash」——前端要能区分
// 「请求体坏了」和「你一条都没选」。
func TestArchiveRemove_InvalidJSON(t *testing.T) {
	e := newArchiveEnv(t, "", twoTasksJSON)
	r := archiveRouter(e.srv)
	for _, body := range []string{`not-json`, `{"hashes":["aaa"`, `{"hashes":"aaa"}`} {
		w := serveJSON(t, r, "POST", "/api/archive/remove", body)
		if w.Code != 400 {
			t.Errorf("body=%s 应返回 400，got %d", body, w.Code)
		}
		resp := decodeAPI(t, w)
		if resp.Success || resp.Message != "参数错误" {
			t.Errorf("body=%s 应报参数错误，got %+v", body, resp)
		}
	}
	if len(mockDeletes(e.qb)) != 0 {
		t.Error("参数不合法时不该发任何删除请求")
	}
	if e.store.Len() != 0 {
		t.Error("参数不合法时不该建档")
	}
}

func TestArchiveRemove_UpstreamFailureKeepsCandidate(t *testing.T) {
	e := newArchiveEnv(t, "", twoTasksJSON)
	e.qb.actionStatus = http.StatusInternalServerError
	w := serveJSON(t, archiveRouter(e.srv), "POST", "/api/archive/remove", `{"hashes":["aaa"]}`)
	if w.Code != 500 {
		t.Fatalf("qB 删除失败应返回 500，got %d body=%s", w.Code, w.Body.String())
	}
	if resp := decodeAPI(t, w); resp.Success || resp.Message == "" {
		t.Errorf("应带错误说明，got %+v", resp)
	}
	rec, ok := e.store.Get("aaa")
	if !ok {
		t.Fatal("删失败也要留档，下轮才能重试")
	}
	if rec.RemovedAt != 0 {
		t.Errorf("删失败不该标记已移除，got %d", rec.RemovedAt)
	}
}

func TestArchiveRemove_ModuleNotLoaded(t *testing.T) {
	s := setupTestServerFull(t, t.TempDir(), "", "")
	w := serveJSON(t, archiveRouter(s), "POST", "/api/archive/remove", `{"hashes":["aaa"]}`)
	if w.Code != 500 {
		t.Fatalf("未注入移除扫描器应返回 500，got %d", w.Code)
	}
}

// 移除会把任务从 qB 移除，直连列表缓存必须一起失效，
// 否则快照未就绪的那条回退路径上，页面还会显示已移除的任务最长 5 秒。
func TestArchiveRemove_InvalidatesTorrentListCache(t *testing.T) {
	e := newArchiveEnv(t, "", twoTasksJSON)
	e.srv.tcacheMu.Lock()
	e.srv.tcache["all||"] = &cacheEntry{data: []models.QBTorrent{}, expiresAt: time.Now().Add(time.Minute)}
	e.srv.tcacheMu.Unlock()

	w := serveJSON(t, archiveRouter(e.srv), "POST", "/api/archive/remove", `{"hashes":["aaa"]}`)
	if w.Code != 200 {
		t.Fatalf("应返回 200，got %d body=%s", w.Code, w.Body.String())
	}
	e.srv.tcacheMu.Lock()
	n := len(e.srv.tcache)
	e.srv.tcacheMu.Unlock()
	if n != 0 {
		t.Errorf("移除后直连列表缓存应被清空，还剩 %d 条", n)
	}
}

// =============== 鉴权 ===============

func TestArchiveAuth_WriteEndpointsRequireToken(t *testing.T) {
	e := newArchiveEnv(t, "secret123", twoTasksJSON)
	e.seedThree(t)
	r := archiveRouter(e.srv)

	w := serveJSON(t, r, "GET", "/api/archive", "")
	if w.Code != 401 {
		t.Errorf("未登录检索应 401，got %d", w.Code)
	}
	w = serveJSON(t, r, "DELETE", "/api/archive/h1", "")
	if w.Code != 401 {
		t.Errorf("未登录删除记录应 401，got %d", w.Code)
	}
	if _, ok := e.store.Get("h1"); !ok {
		t.Error("401 之后记录必须还在")
	}
	w = serveJSON(t, r, "POST", "/api/archive/remove", `{"hashes":["aaa"]}`)
	if w.Code != 401 {
		t.Errorf("未登录手动移除应 401，got %d", w.Code)
	}
	if len(mockDeletes(e.qb)) != 0 {
		t.Error("401 之后不该向 qB 发删除请求")
	}

	req := httptest.NewRequest("GET", "/api/archive", nil)
	req.Header.Set("Authorization", "Bearer secret123")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Errorf("带正确令牌应 200，got %d body=%s", w.Code, w.Body.String())
	}
}

// =============== 真实路由注册（Start 里挂没挂上） ===============

// archiveHTTP 向真实监听端口发一次请求。响应体读完再关：
// 提前 Close 会让这条连接被丢弃，Server.Shutdown 要等它收尾，测试凭空慢几秒。
func archiveHTTP(t *testing.T, method, rawURL, body string) (int, string) {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, rawURL, reader)
	if err != nil {
		t.Fatalf("构造请求失败：%v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s 失败：%v", method, rawURL, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("读取响应失败：%v", err)
	}
	return resp.StatusCode, string(b)
}

func TestArchiveRoutesRegisteredInStart(t *testing.T) {
	e := newArchiveEnv(t, "secret123", twoTasksJSON)
	e.seedThree(t)
	addr := freeLocalAddr(t)
	cfg := e.srv.cfg.Get()
	cfg.Server.Listen = addr
	e.srv.cfg.Set(cfg)
	go func() { _ = e.srv.Start("") }()
	t.Cleanup(func() { _ = e.srv.Shutdown() })
	waitListening(t, addr)
	base := "http://" + addr

	// 无令牌：三条路由都必须是 401 而不是 404（404 说明根本没注册）
	for _, tc := range []struct{ method, path, body string }{
		{"GET", "/api/archive", ""},
		{"POST", "/api/archive/remove", `{"hashes":[]}`},
		{"DELETE", "/api/archive/h1", ""},
	} {
		if code, _ := archiveHTTP(t, tc.method, base+tc.path, tc.body); code != 401 {
			t.Errorf("%s %s 无令牌应 401（404 意味着路由没注册），got %d", tc.method, tc.path, code)
		}
	}

	if code, body := archiveHTTP(t, "GET", base+"/api/archive?token=secret123&pending=1", ""); code != 200 || !strings.Contains(body, `"h3"`) {
		t.Errorf("带令牌检索候选应命中 h3，got %d %s", code, body)
	}
	if code, body := archiveHTTP(t, "DELETE", base+"/api/archive/h1?token=secret123", ""); code != 200 {
		t.Errorf("带令牌删除记录应 200，got %d %s", code, body)
	}
	if _, ok := e.store.Get("h1"); ok {
		t.Error("h1 应已被移除")
	}
	if code, body := archiveHTTP(t, "POST", base+"/api/archive/remove?token=secret123", `{"hashes":["aaa"]}`); code != 200 || !strings.Contains(body, `"removed":1`) {
		t.Errorf("带令牌手动移除应移除 1 条，got %d %s", code, body)
	}
}

// =============== 归档配置段：局部保存与校验 ===============

func postArchiveConfig(t *testing.T, s *Server, query string, cfg models.AppConfig) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/api/config", s.saveConfig)
	body, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("POST", "/api/config"+query, strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	return w
}

// archiveCfgBase 归档已启用、各字段合法的配置。校验用例在它上面做单点破坏，
// 这样「哪一条护栏拦下的」不会被别的非法字段掩盖。
func archiveCfgBase() models.AppConfig {
	return models.AppConfig{
		Qbittorrent: models.QBConfig{URL: "http://127.0.0.1:8080"},
		Limiter:     models.LimiterConfig{Enabled: true, Interval: 10},
		Archive: models.ArchiveConfig{
			Enabled: true, Interval: 60, DryRun: archBoolPtr(true), BatchSize: 100,
			QuietMinutes: 5, ExemptLostFiles: archBoolPtr(true),
			Guard: models.GuardConfig{
				Mode: models.GuardModeNotify, Interval: 5, MaxPerRound: 20, NotifyCooldownMinutes: 10,
			},
		},
	}
}

func TestArchiveConfig_OnlySectionKeepsOtherSections(t *testing.T) {
	t.Run("only=archive 不覆盖 limiter", func(t *testing.T) {
		s := newArchiveEnv(t, "", "").srv
		s.cfg.Set(archiveCfgBase())

		settings := archiveCfgBase()
		settings.Limiter.Interval = 30
		if w := postArchiveConfig(t, s, "", settings); w.Code != 200 {
			t.Fatalf("设置页保存失败：%d %s", w.Code, w.Body.String())
		}

		// 归档页用的是它打开时 GET 到的旧快照（limiter 仍为 10），只提交 archive 段
		page := archiveCfgBase()
		page.Limiter.Interval = 10
		page.Archive.Interval = 120
		page.Archive.Guard.Mode = models.GuardModeRemoveFiles
		if w := postArchiveConfig(t, s, "?only=archive", page); w.Code != 200 {
			t.Fatalf("归档段保存失败：%d %s", w.Code, w.Body.String())
		}

		got := s.cfg.Get()
		if got.Archive.Interval != 120 || got.Archive.Guard.Mode != models.GuardModeRemoveFiles {
			t.Errorf("archive 段应被写入，got interval=%d mode=%q", got.Archive.Interval, got.Archive.Guard.Mode)
		}
		if got.Limiter.Interval != 30 {
			t.Errorf("未声明的 limiter 段必须保留服务端当前值 30，got %d", got.Limiter.Interval)
		}
	})

	t.Run("only=rss 不覆盖归档段", func(t *testing.T) {
		s := newArchiveEnv(t, "", "").srv
		base := archiveCfgBase()
		base.Archive.Interval = 120
		s.cfg.Set(base)

		stale := archiveCfgBase() // 旧快照里 interval 还是 60
		stale.RSS.Enabled = true
		stale.RSS.Interval = 15
		if w := postArchiveConfig(t, s, "?only=rss", stale); w.Code != 200 {
			t.Fatalf("RSS 页保存失败：%d %s", w.Code, w.Body.String())
		}
		got := s.cfg.Get()
		if got.Archive.Interval != 120 {
			t.Errorf("未声明的 archive 段必须保留 120，got %d", got.Archive.Interval)
		}
		if !got.RSS.Enabled {
			t.Error("rss 段应被写入")
		}
	})

	// 老客户端与局部保存请求可能整段不带 archive：零值必须能存下去，
	// 否则「设置页保存」会被一个用户根本没填的段拦住
	t.Run("整段零值不拦保存", func(t *testing.T) {
		s := newArchiveEnv(t, "", "").srv
		s.cfg.Set(archiveCfgBase())
		cfg := archiveCfgBase()
		cfg.Archive = models.ArchiveConfig{}
		if w := postArchiveConfig(t, s, "", cfg); w.Code != 200 {
			t.Errorf("零值归档段应可保存，got %d %s", w.Code, w.Body.String())
		}
	})
}

func TestArchiveConfig_Validation(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*models.AppConfig)
		want   string
	}{
		{"移除间隔 0", func(c *models.AppConfig) { c.Archive.Interval = 0 }, "移除扫描间隔"},
		{"单轮批量 0", func(c *models.AppConfig) { c.Archive.BatchSize = 0 }, "归档单轮批量"},
		{"冷却时间负数", func(c *models.AppConfig) { c.Archive.QuietMinutes = -1 }, "归档冷却时间"},
		{"守卫档位打错字", func(c *models.AppConfig) { c.Archive.Guard.Mode = "remove-file" }, "重复守卫档位"},
		{"守卫间隔 0", func(c *models.AppConfig) { c.Archive.Guard.Interval = 0 }, "重复守卫扫描间隔"},
		{"守卫单轮上限 0", func(c *models.AppConfig) { c.Archive.Guard.MaxPerRound = 0 }, "重复守卫单轮上限"},
		{"守卫冷却负数", func(c *models.AppConfig) { c.Archive.Guard.NotifyCooldownMinutes = -1 }, "重复守卫通知冷却"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newArchiveEnv(t, "", "").srv
			s.cfg.Set(archiveCfgBase())
			cfg := archiveCfgBase()
			tc.mutate(&cfg)
			w := postArchiveConfig(t, s, "?only=archive", cfg)
			if w.Code != 400 || !strings.Contains(w.Body.String(), tc.want) {
				t.Fatalf("应 400 并提示 %q，got %d %s", tc.want, w.Code, w.Body.String())
			}
			if got := s.cfg.Get().Archive; got.Interval != 60 || got.Guard.Mode != models.GuardModeNotify {
				t.Errorf("被拒绝的请求不应写入任何改动，got %+v", got)
			}
		})
	}

	// 停用的子系统不该被下限拦住：零值 interval/batchSize 在运行时会被兜底成默认值，
	// 但既然没启用，就不该逼用户先填一遍
	for _, tc := range []struct {
		name   string
		mutate func(*models.AppConfig)
	}{
		{"合法基线", func(*models.AppConfig) {}},
		{"移除停用时的零值", func(c *models.AppConfig) {
			c.Archive.Enabled = false
			c.Archive.Interval = 0
			c.Archive.BatchSize = 0
		}},
		{"守卫关闭时的零值", func(c *models.AppConfig) {
			c.Archive.Guard = models.GuardConfig{Mode: models.GuardModeOff}
		}},
		{"守卫档位空串等价关闭", func(c *models.AppConfig) {
			c.Archive.Guard = models.GuardConfig{}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newArchiveEnv(t, "", "").srv
			s.cfg.Set(archiveCfgBase())
			cfg := archiveCfgBase()
			tc.mutate(&cfg)
			if w := postArchiveConfig(t, s, "?only=archive", cfg); w.Code != 200 {
				t.Errorf("应可保存，got %d %s", w.Code, w.Body.String())
			}
		})
	}
}
