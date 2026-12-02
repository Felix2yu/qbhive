package archive

import (
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/Felix2yu/qbhive/internal/models"
)

func historyHashes(items []HistoryItem) string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, it.Hash)
	}
	return strings.Join(out, ",")
}

func historyStore(t *testing.T) *Store {
	t.Helper()
	return NewStore(filepath.Join(t.TempDir(), storeFile))
}

func appendRec(t *testing.T, s *Store, r Record) {
	t.Helper()
	if err := s.Append(r); err != nil {
		t.Fatalf("Append: %v", err)
	}
}

// 四种基本状态：已归档、待移除（仍在 qB）、候选已丢失、未归档（仅在 qB）。
func TestSearchHistory_MergesLedgerAndLive(t *testing.T) {
	s := historyStore(t)
	appendRec(t, s, Record{Hash: "a", Name: "Alpha", SavePath: "/media/a", CompletedOn: 1000, RemovedAt: 500,
		Magnet: "magnet:?xt=urn:btih:a"})
	appendRec(t, s, Record{Hash: "b", Name: "Beta", SavePath: "/media/b", CompletedOn: 2000,
		Category: "电影", Tags: "旧标签", Size: 100})
	appendRec(t, s, Record{Hash: "c", Name: "Gamma", SavePath: "/media/c", CompletedOn: 3000})

	live := []models.QBTorrent{
		{Hash: "b", Name: "Beta 改名", State: "uploading", Progress: 1, Size: 200,
			Category: "剧集", Tags: "新标签", SavePath: "/media/b-new", Tracker: "http://tr/b"},
		{Hash: "d", Name: "Delta", State: "downloading", Progress: 0.4, Size: 300,
			Category: "动漫", Tags: "追番", SavePath: "/media/d", Tracker: "http://tr/d",
			AddedOn: 3800, CompletedOn: 0, Ratio: 0.1},
	}

	items, total := s.SearchHistory(Query{}, live, true)
	if total != 4 || len(items) != 4 {
		t.Fatalf("应合并出 4 条，got total=%d len=%d", total, len(items))
	}
	if got := historyHashes(items); got != "c,b,a,d" {
		t.Fatalf("默认按完成时间倒序；未完成的 qB 任务 completion_on=0 排最后，want c,b,a,d got %s", got)
	}

	byHash := make(map[string]HistoryItem, len(items))
	for _, it := range items {
		byHash[it.Hash] = it
	}
	if byHash["a"].Status != StatusArchived || byHash["a"].InQb || !byHash["a"].InLedger {
		t.Errorf("a 应是已归档账本记录：%+v", byHash["a"])
	}
	if byHash["b"].Status != StatusPending || !byHash["b"].InQb {
		t.Errorf("b 应是仍在 qB 的待移除候选：%+v", byHash["b"])
	}
	if byHash["b"].Name != "Beta 改名" || byHash["b"].Size != 200 || byHash["b"].Category != "剧集" {
		t.Errorf("b 应使用 qB 的实时元数据：%+v", byHash["b"])
	}
	if byHash["b"].CompletedOn != 2000 {
		t.Errorf("qB completion_on=0 不能覆盖账本完成时间：%+v", byHash["b"])
	}
	if byHash["c"].Status != StatusOrphan || byHash["c"].InQb {
		t.Errorf("c 应是账本候选但 qB 已无任务：%+v", byHash["c"])
	}
	if byHash["d"].Status != StatusLive || byHash["d"].InLedger || !byHash["d"].InQb {
		t.Errorf("d 应是只在 qB 的未归档任务：%+v", byHash["d"])
	}
	if byHash["d"].Magnet != BuildMagnet("d", "Delta", "http://tr/d") {
		t.Errorf("未归档任务也要能复制磁链，got %q", byHash["d"].Magnet)
	}
	if byHash["d"].LiveState != "downloading" || byHash["d"].Progress != 0.4 {
		t.Errorf("未归档任务应带 qB 状态与进度：%+v", byHash["d"])
	}
}

func TestSearchHistory_Requeued(t *testing.T) {
	s := historyStore(t)
	appendRec(t, s, Record{Hash: "a", Name: "Alpha", CompletedOn: 1000, RemovedAt: 1100,
		Magnet: "magnet:?xt=urn:btih:a"})
	live := []models.QBTorrent{{Hash: "a", Name: "Alpha 重下", State: "downloading", Progress: 0.2}}

	items, _ := s.SearchHistory(Query{Status: "requeued"}, live, true)
	if len(items) != 1 {
		t.Fatalf("应命中 1 条重新下载，got %d", len(items))
	}
	if items[0].Status != StatusRequeued || !items[0].InQb || !items[0].InLedger {
		t.Errorf("账本已移除但 qB 又出现，应标记重新下载：%+v", items[0])
	}
	if items[0].Name != "Alpha 重下" {
		t.Errorf("应显示 qB 当前任务名：%+v", items[0])
	}
	if items[0].RemovedAt != 1100 {
		t.Errorf("RemovedAt 必须保留，前端据此解除守卫：%+v", items[0])
	}
}

func TestSearchHistory_StatusFilters(t *testing.T) {
	s := historyStore(t)
	appendRec(t, s, Record{Hash: "a", Name: "Archived", CompletedOn: 1000, RemovedAt: 1100})
	appendRec(t, s, Record{Hash: "b", Name: "Pending", CompletedOn: 2000})
	appendRec(t, s, Record{Hash: "c", Name: "Orphan", CompletedOn: 3000})
	live := []models.QBTorrent{
		{Hash: "b", Name: "Pending", State: "uploading", Progress: 1},
		{Hash: "d", Name: "Live", State: "downloading", Progress: 0.5},
	}

	cases := []struct {
		status string
		want   string
	}{
		{"", "c,b,a,d"},
		{"all", "c,b,a,d"},
		{"ledger", "c,b,a"},
		{"inqb", "b,d"},
		{"live", "d"},
		{"archived", "a"},
		{"pending", "c,b"}, // 账本未移除的候选，包括任务已丢失的 c
		{"orphan", "c"},
		{"requeued", ""},
		{"unknown", "c,b,a,d"},
	}
	for _, tc := range cases {
		t.Run(tc.status, func(t *testing.T) {
			items, _ := s.SearchHistory(Query{Status: tc.status}, live, true)
			if got := historyHashes(items); got != tc.want {
				t.Errorf("status=%q want %q got %q", tc.status, tc.want, got)
			}
		})
	}
}

// qB 快照不可用时不能把账本候选误标成「任务已丢失」，也不能凭空造出未归档任务。
func TestSearchHistory_LiveNotReady(t *testing.T) {
	s := historyStore(t)
	appendRec(t, s, Record{Hash: "a", Name: "Archived", CompletedOn: 1000, RemovedAt: 1100})
	appendRec(t, s, Record{Hash: "b", Name: "Pending", CompletedOn: 2000})

	items, total := s.SearchHistory(Query{}, []models.QBTorrent{
		{Hash: "b", Name: "Should be ignored", State: "uploading"},
		{Hash: "d", Name: "Live but not ready", State: "downloading"},
	}, false)
	if total != 2 || len(items) != 2 {
		t.Fatalf("快照未就绪时只返回账本 2 条，got total=%d len=%d", total, len(items))
	}
	for _, it := range items {
		if it.InQb || it.LiveState != "" {
			t.Errorf("快照未就绪时不应标记任何在库信息：%+v", it)
		}
		switch it.Hash {
		case "a":
			if it.Status != StatusArchived {
				t.Errorf("a 应仍是已归档，got %q", it.Status)
			}
		case "b":
			if it.Status != StatusPending {
				t.Errorf("b 不能因快照缺失被标成 orphan，got %q", it.Status)
			}
		}
	}
}

func TestSearchHistory_PendingIgnoresLiveOnly(t *testing.T) {
	s := historyStore(t)
	live := []models.QBTorrent{{Hash: "live1", Name: "Still downloading", State: "downloading"}}
	items, _ := s.SearchHistory(Query{Pending: true}, live, true)
	if len(items) != 0 {
		t.Fatalf("待移除候选绝不能包含未归档任务，否则会误删：%+v", items)
	}
}

func TestSearchHistory_PaginationAndStableOrder(t *testing.T) {
	s := historyStore(t)
	for _, h := range []string{"a", "b", "c", "d", "e"} {
		appendRec(t, s, Record{Hash: h, Name: h, CompletedOn: 1000}) // 同时间，靠 hash 稳定
	}
	items, total := s.SearchHistory(Query{Sort: "completedOn", Order: "asc", Offset: 1, Limit: 2}, nil, true)
	if total != 5 || len(items) != 2 {
		t.Fatalf("分页后 total 应是 5、本页 2 条，got total=%d len=%d", total, len(items))
	}
	if got := historyHashes(items); got != "b,c" {
		t.Fatalf("排序值相同时必须按 hash 稳定翻页，want b,c got %s", got)
	}

	// 再翻一页，拼接起来不能重复或漏项
	next, _ := s.SearchHistory(Query{Sort: "completedOn", Order: "asc", Offset: 3, Limit: 2}, nil, true)
	if got := historyHashes(next); got != "d,e" {
		t.Fatalf("第二页应接上 d,e，got %s", got)
	}

	hashes := []string{}
	for _, it := range items {
		hashes = append(hashes, it.Hash)
	}
	for _, it := range next {
		hashes = append(hashes, it.Hash)
	}
	sort.Strings(hashes)
	if strings.Join(hashes, ",") != "b,c,d,e" {
		t.Fatalf("两页不应重复或漏项，got %s", strings.Join(hashes, ","))
	}
}

func TestSearchHistory_MagnetFallbackForLedger(t *testing.T) {
	s := historyStore(t)
	appendRec(t, s, Record{Hash: "a", Name: "No Magnet", Tracker: "http://tr/a", CompletedOn: 1000})
	items, _ := s.SearchHistory(Query{}, nil, false)
	if len(items) != 1 {
		t.Fatalf("应有 1 条，got %d", len(items))
	}
	want := BuildMagnet("a", "No Magnet", "http://tr/a")
	if items[0].Magnet != want {
		t.Errorf("账本磁链为空时应补构造，want %q got %q", want, items[0].Magnet)
	}
}
