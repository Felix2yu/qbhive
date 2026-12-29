package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Felix2yu/qbhive/internal/archive"
	"github.com/Felix2yu/qbhive/internal/config"
	"github.com/Felix2yu/qbhive/internal/filemgr"
	"github.com/Felix2yu/qbhive/internal/models"
	qb "github.com/Felix2yu/qbhive/internal/qbittorrent"
	"github.com/Felix2yu/qbhive/internal/rss"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// 本文件走真实 MCP 协议栈（内存传输 + initialize / tools/list / tools/call /
// resources / prompts），锁住工具清单、只读默认与写开关、写操作的预览/确认语义。

var wantReadTools = []string{
	"torrents_list", "torrents_stats", "torrent_get", "rss_status",
	"filemgr_audit", "filemgr_rename_preview", "archive_search", "config_get",
}

var wantWriteTools = []string{
	"torrent_add", "torrent_action", "torrent_set_limit", "torrent_set_meta",
	"torrent_delete", "rss_force", "rss_reset", "filemgr_rename_apply", "filemgr_rollback",
}

// fakeQB 模拟 qBittorrent WebUI API v2 的最小可用子集，并记录写请求。
type fakeQB struct {
	mu          sync.Mutex
	torrents    []models.QBTorrent
	files       map[string][]models.QBFile
	addCalls    int
	lastAddForm url.Values
	deleteCalls []url.Values
	renameCalls []url.Values
	limitCalls  []url.Values
	tagCalls    []url.Values
	stopCalls   int
	startCalls  int
	recheckCall int
}

func (f *fakeQB) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/v2/auth/login" {
		w.Write([]byte("Ok."))
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/api/v2/torrents/info":
		hashes := r.URL.Query().Get("hashes")
		list := f.torrents
		if hashes != "" {
			want := map[string]bool{}
			for _, h := range strings.Split(hashes, "|") {
				want[h] = true
			}
			var out []models.QBTorrent
			for _, t := range list {
				if want[t.Hash] {
					out = append(out, t)
				}
			}
			list = out
		}
		_ = json.NewEncoder(w).Encode(list)
	case "/api/v2/transfer/info":
		_, _ = w.Write([]byte(`{"dl_info_speed":1024,"up_info_speed":2048,"dl_rate_limit":0,"up_rate_limit":4096}`))
	case "/api/v2/torrents/uploadLimit":
		hash := r.URL.Query().Get("hashes")
		_ = json.NewEncoder(w).Encode(map[string]int64{hash: 1048576})
	case "/api/v2/torrents/files":
		hash := r.URL.Query().Get("hash")
		if f.files[hash] == nil {
			_, _ = w.Write([]byte(`[]`))
			return
		}
		_ = json.NewEncoder(w).Encode(f.files[hash])
	case "/api/v2/torrents/add":
		f.addCalls++
		_ = r.ParseForm()
		f.lastAddForm = r.PostForm
		if strings.Contains(r.PostForm.Get("urls"), "exists") {
			w.WriteHeader(http.StatusConflict)
			return
		}
		w.Write([]byte("Ok."))
	case "/api/v2/torrents/delete":
		_ = r.ParseForm()
		f.deleteCalls = append(f.deleteCalls, r.PostForm)
		w.Write([]byte("Ok."))
	case "/api/v2/torrents/setUploadLimit":
		_ = r.ParseForm()
		f.limitCalls = append(f.limitCalls, r.PostForm)
		w.Write([]byte("Ok."))
	case "/api/v2/torrents/setCategory", "/api/v2/torrents/addTags", "/api/v2/torrents/removeTags":
		_ = r.ParseForm()
		f.tagCalls = append(f.tagCalls, r.PostForm)
		w.Write([]byte("Ok."))
	case "/api/v2/torrents/renameFile":
		_ = r.ParseForm()
		oldPath, newPath := r.PostForm.Get("oldPath"), r.PostForm.Get("newPath")
		hash := r.PostForm.Get("hash")
		f.renameCalls = append(f.renameCalls, r.PostForm)
		for i := range f.files[hash] {
			if f.files[hash][i].Name == oldPath {
				f.files[hash][i].Name = newPath
			}
		}
		w.Write([]byte("Ok."))
	case "/api/v2/torrents/stop":
		f.stopCalls++
		w.Write([]byte("Ok."))
	case "/api/v2/torrents/start":
		f.startCalls++
		w.Write([]byte("Ok."))
	case "/api/v2/torrents/recheck":
		f.recheckCall++
		w.Write([]byte("Ok."))
	default:
		w.Write([]byte("Ok."))
	}
}

type testEnv struct {
	deps      *Deps
	mock      *fakeQB
	cfgMgr    *config.Manager
	mutated   int
	cfgPath   string
	savePath  string
	archiveOK bool
}

func newTestEnv(t *testing.T, writes bool) *testEnv {
	t.Helper()
	savePath := t.TempDir()
	fake := &fakeQB{
		torrents: []models.QBTorrent{
			{Hash: "aaa", Name: "Movie.One.mkv", State: "downloading", Progress: 0.5,
				DownloadSpeed: 100, Category: "电影", Tags: "hd,中文", SavePath: savePath,
				AddedOn: 1700000000, CompletedOn: 0},
			{Hash: "bbb", Name: "Show.S01.www.xxx.com.mp4", State: "stalledDL", Progress: 0.3,
				DownloadSpeed: 0, Category: "剧集", Tags: "tv", SavePath: savePath,
				AddedOn: 1700000100, CompletedOn: 0},
		},
		files: map[string][]models.QBFile{
			"aaa": {{Name: "Movie.One.mkv", Size: 100, Progress: 1}},
			"bbb": {{Name: "Show.S01.www.xxx.com.mp4", Size: 200, Progress: 1}},
		},
	}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

	cfgPath := filepath.Join(t.TempDir(), "config.json")
	t.Setenv("QBHIVE_CONFIG", cfgPath)
	cfgMgr := config.New(cfgPath)
	cfgMgr.Set(models.AppConfig{
		Qbittorrent: models.QBConfig{URL: srv.URL, Username: "u", Password: "secretpass"},
		RSS: models.RSSConfig{
			Enabled: false, Interval: 15,
			Feeds: []models.RSSFeed{{ID: "f1", Name: "Feed1", URL: "https://example.com/rss.xml", Enabled: false}},
		},
		FileManager: models.FileManagerConfig{
			Enabled:    true,
			AIChannels: []models.AIChannel{{ID: "ai-1", Name: "本地", APIKey: "sk-test"}},
			PostProcess: models.PostProcessConfig{
				Permute: models.PermuteConfig{Token: "perm-token"},
			},
		},
	})
	if err := cfgMgr.Save(); err != nil {
		t.Fatalf("保存测试配置失败: %v", err)
	}
	qbCli := qb.New(srv.URL, "u", "secretpass", "")
	fm := filemgr.New(cfgMgr, qbCli)
	rssE := rss.New(cfgMgr, qbCli)
	arch := archive.NewStore(filepath.Join(t.TempDir(), "archive.jsonl"))

	env := &testEnv{mock: fake, cfgMgr: cfgMgr, cfgPath: cfgPath, savePath: savePath}
	env.deps = &Deps{
		Config:       cfgMgr,
		QB:           qbCli,
		RSS:          rssE,
		FileMgr:      fm,
		Archive:      arch,
		EnableWrites: writes,
		OnMutate:     func() { env.mutated++ },
	}
	return env
}

func connect(t *testing.T, d *Deps) *sdkmcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	clientT, serverT := sdkmcp.NewInMemoryTransports()
	ss, err := New(d).srv.Connect(ctx, serverT, nil)
	if err != nil {
		t.Fatalf("服务端连接失败: %v", err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	c := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "qbhive-test", Version: "0.0.1"}, nil)
	cs, err := c.Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatalf("客户端连接失败: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func callTool(t *testing.T, cs *sdkmcp.ClientSession, name string, args map[string]any) (string, bool) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &sdkmcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("调用 %s 失败: %v", name, err)
	}
	text := ""
	if len(res.Content) > 0 {
		if tc, ok := res.Content[0].(*sdkmcp.TextContent); ok {
			text = tc.Text
		}
	}
	return text, res.IsError
}

func TestToolList_ReadOnlyDefault(t *testing.T) {
	env := newTestEnv(t, false)
	cs := connect(t, env.deps)
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("tools/list 失败: %v", err)
	}
	got := map[string]bool{}
	for _, tool := range res.Tools {
		got[tool.Name] = true
	}
	if len(got) != len(wantReadTools) {
		t.Errorf("只读工具数量 = %d，期望 %d", len(got), len(wantReadTools))
	}
	for _, name := range wantReadTools {
		if !got[name] {
			t.Errorf("缺少只读工具 %s", name)
		}
	}
	for _, name := range wantWriteTools {
		if got[name] {
			t.Errorf("未开启 QBHIVE_MCP_WRITE 时不应暴露写工具 %s", name)
		}
	}
}

func TestToolList_WritesWhenEnabled(t *testing.T) {
	env := newTestEnv(t, true)
	cs := connect(t, env.deps)
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("tools/list 失败: %v", err)
	}
	got := map[string]bool{}
	for _, tool := range res.Tools {
		got[tool.Name] = true
	}
	if len(got) != len(wantReadTools)+len(wantWriteTools) {
		t.Errorf("工具总数 = %d，期望 %d", len(got), len(wantReadTools)+len(wantWriteTools))
	}
	for _, name := range append(append([]string{}, wantReadTools...), wantWriteTools...) {
		if !got[name] {
			t.Errorf("缺少工具 %s", name)
		}
	}
}

func TestReadTools(t *testing.T) {
	env := newTestEnv(t, false)
	cs := connect(t, env.deps)

	// torrents_list：默认 active 全部；关键词/分类/标签/limit 过滤
	text, isErr := callTool(t, cs, "torrents_list", nil)
	if isErr {
		t.Fatalf("torrents_list 失败: %s", text)
	}
	var listOut struct {
		Total int `json:"total"`
		Count int `json:"count"`
		Items []struct {
			Hash string `json:"hash"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(text), &listOut); err != nil {
		t.Fatalf("解析 torrents_list 失败: %v\n%s", err, text)
	}
	if listOut.Total != 2 || listOut.Count != 2 {
		t.Errorf("torrents_list total=%d count=%d，期望 2/2", listOut.Total, listOut.Count)
	}
	for _, c := range []struct {
		name string
		args map[string]any
		want int
	}{
		{"keyword", map[string]any{"keyword": "show"}, 1},
		{"category", map[string]any{"category": "电影"}, 1},
		{"tag", map[string]any{"tag": "hd"}, 1},
		{"limit", map[string]any{"limit": 1}, 1},
	} {
		text, isErr := callTool(t, cs, "torrents_list", c.args)
		if isErr {
			t.Fatalf("torrents_list(%s) 失败: %s", c.name, text)
		}
		var out struct {
			Count int `json:"count"`
		}
		if err := json.Unmarshal([]byte(text), &out); err != nil {
			t.Fatalf("解析 %s 结果失败: %v", c.name, err)
		}
		if out.Count != c.want {
			t.Errorf("torrents_list(%s) count=%d，期望 %d", c.name, out.Count, c.want)
		}
	}

	// torrents_stats：回退直连路径（无共享快照）
	text, isErr = callTool(t, cs, "torrents_stats", nil)
	if isErr {
		t.Fatalf("torrents_stats 失败: %s", text)
	}
	var stats map[string]float64
	if err := json.Unmarshal([]byte(text), &stats); err != nil {
		t.Fatalf("解析 torrents_stats 失败: %v\n%s", err, text)
	}
	if stats["dlSpeed"] != 1024 || stats["upSpeed"] != 2048 {
		t.Errorf("torrents_stats 速度异常: %+v", stats)
	}
	if stats["downloadingCount"] != 1 || stats["stalledCount"] != 1 {
		t.Errorf("torrents_stats 计数异常: %+v", stats)
	}

	// torrent_get
	text, isErr = callTool(t, cs, "torrent_get", map[string]any{"hash": "aaa"})
	if isErr || !strings.Contains(text, `"uploadLimitKB": 1024`) || !strings.Contains(text, "Movie.One.mkv") {
		t.Errorf("torrent_get 结果异常: isErr=%v text=%s", isErr, text)
	}
	if _, isErr = callTool(t, cs, "torrent_get", map[string]any{"hash": "nope"}); !isErr {
		t.Error("不存在的 hash 应返回 isError")
	}

	// rss_status
	text, isErr = callTool(t, cs, "rss_status", nil)
	if isErr || !strings.Contains(text, "Feed1") {
		t.Errorf("rss_status 结果异常: isErr=%v text=%s", isErr, text)
	}

	// filemgr_audit（尚无记录）
	text, isErr = callTool(t, cs, "filemgr_audit", nil)
	if isErr || !strings.Contains(text, `"total": 0`) {
		t.Errorf("filemgr_audit 初始结果异常: isErr=%v text=%s", isErr, text)
	}

	// filemgr_rename_preview
	text, isErr = callTool(t, cs, "filemgr_rename_preview", map[string]any{
		"hash": "bbb", "template": "{index}-{orig}",
	})
	if isErr {
		t.Fatalf("filemgr_rename_preview 失败: %s", text)
	}
	var prev struct {
		Total int `json:"total"`
		Plan  []struct {
			Old string `json:"old"`
			New string `json:"new"`
		} `json:"plan"`
	}
	if err := json.Unmarshal([]byte(text), &prev); err != nil {
		t.Fatalf("解析预览失败: %v\n%s", err, text)
	}
	if prev.Total != 1 || prev.Plan[0].New != "1-Show.S01.www.xxx.com.mp4" {
		t.Errorf("预览结果异常: %+v", prev)
	}

	// archive_search（账本为空，qB 可读）
	text, isErr = callTool(t, cs, "archive_search", nil)
	if isErr || !strings.Contains(text, `"liveReady": true`) {
		t.Errorf("archive_search 结果异常: isErr=%v text=%s", isErr, text)
	}

	// config_get：凭据脱敏
	text, isErr = callTool(t, cs, "config_get", nil)
	if isErr {
		t.Fatalf("config_get 失败: %s", text)
	}
	for _, secret := range []string{"secretpass", "sk-test", "perm-token"} {
		if strings.Contains(text, secret) {
			t.Errorf("config_get 泄露凭据 %q: %s", secret, text)
		}
	}
	if !strings.Contains(text, "********") {
		t.Errorf("config_get 应输出掩码: %s", text)
	}
}

func TestWriteTools(t *testing.T) {
	env := newTestEnv(t, true)
	cs := connect(t, env.deps)

	// torrent_add：合法链接成功；非法链接报错；409 按幂等成功
	text, isErr := callTool(t, cs, "torrent_add", map[string]any{"urls": "magnet:?xt=urn:btih:abc"})
	if isErr {
		t.Fatalf("torrent_add 失败: %s", text)
	}
	if env.mock.addCalls != 1 {
		t.Errorf("add 调用次数 = %d，期望 1", env.mock.addCalls)
	}
	if _, isErr = callTool(t, cs, "torrent_add", map[string]any{"urls": "ftp://x"}); !isErr {
		t.Error("非法链接应返回 isError")
	}
	text, isErr = callTool(t, cs, "torrent_add", map[string]any{"urls": "magnet:?exists"})
	if isErr || !strings.Contains(text, "已存在") {
		t.Errorf("重复添加应按幂等成功返回: isErr=%v text=%s", isErr, text)
	}

	// torrent_action
	for action, want := range map[string]string{"pause": "暂停", "resume": "恢复", "recheck": "校验"} {
		text, isErr = callTool(t, cs, "torrent_action", map[string]any{"hash": "aaa", "action": action})
		if isErr || !strings.Contains(text, want) {
			t.Errorf("torrent_action(%s) 异常: isErr=%v text=%s", action, isErr, text)
		}
	}
	if env.mock.stopCalls != 1 || env.mock.startCalls != 1 || env.mock.recheckCall != 1 {
		t.Errorf("动作调用计数异常: stop=%d start=%d recheck=%d",
			env.mock.stopCalls, env.mock.startCalls, env.mock.recheckCall)
	}
	if _, isErr = callTool(t, cs, "torrent_action", map[string]any{"hash": "aaa", "action": "fly"}); !isErr {
		t.Error("未知 action 应返回 isError")
	}

	// torrent_set_limit：KB → 字节；0 → -1
	if _, isErr = callTool(t, cs, "torrent_set_limit", map[string]any{"hash": "aaa", "upload_limit": 512}); isErr {
		t.Fatalf("torrent_set_limit 失败: %s", text)
	}
	if _, isErr = callTool(t, cs, "torrent_set_limit", map[string]any{"hash": "aaa", "upload_limit": 0}); isErr {
		t.Fatalf("torrent_set_limit(0) 失败: %s", text)
	}
	if len(env.mock.limitCalls) != 2 {
		t.Fatalf("限速调用次数 = %d，期望 2", len(env.mock.limitCalls))
	}
	if env.mock.limitCalls[0].Get("limit") != "524288" || env.mock.limitCalls[1].Get("limit") != "-1" {
		t.Errorf("限速参数异常: %q / %q", env.mock.limitCalls[0].Get("limit"), env.mock.limitCalls[1].Get("limit"))
	}
	if _, isErr = callTool(t, cs, "torrent_set_limit", map[string]any{"hash": "aaa", "upload_limit": -1}); !isErr {
		t.Error("负数限速应返回 isError")
	}

	// torrent_set_meta
	if _, isErr = callTool(t, cs, "torrent_set_meta", map[string]any{"hash": "aaa", "category": "电影", "tags": "a,b"}); isErr {
		t.Fatalf("torrent_set_meta 失败")
	}
	if _, isErr = callTool(t, cs, "torrent_set_meta", map[string]any{"hash": "aaa"}); !isErr {
		t.Error("未传任何字段应返回 isError")
	}

	// torrent_delete：无 confirm 只预览，confirm 才执行
	text, isErr = callTool(t, cs, "torrent_delete", map[string]any{"hash": "bbb"})
	if isErr || !strings.Contains(text, `"dryRun": true`) {
		t.Errorf("torrent_delete 无 confirm 应返回预览: isErr=%v text=%s", isErr, text)
	}
	if len(env.mock.deleteCalls) != 0 {
		t.Fatalf("无 confirm 时不应调用删除，got %d", len(env.mock.deleteCalls))
	}
	if _, isErr = callTool(t, cs, "torrent_delete", map[string]any{"hash": "bbb", "delete_files": true, "confirm": true}); isErr {
		t.Fatalf("torrent_delete confirm 失败: %s", text)
	}
	if len(env.mock.deleteCalls) != 1 || env.mock.deleteCalls[0].Get("deleteFiles") != "true" {
		t.Errorf("删除参数异常: %+v", env.mock.deleteCalls)
	}

	// rss_force
	if _, isErr = callTool(t, cs, "rss_force", nil); isErr {
		t.Error("rss_force 不应报错")
	}

	// rss_reset：无 confirm 只预览，confirm 才重置
	text, isErr = callTool(t, cs, "rss_reset", map[string]any{"feed_id": "f1"})
	if isErr || !strings.Contains(text, `"dryRun": true`) {
		t.Errorf("rss_reset 无 confirm 应返回预览: isErr=%v text=%s", isErr, text)
	}
	if _, isErr = callTool(t, cs, "rss_reset", map[string]any{"feed_id": "f1", "confirm": true}); isErr {
		t.Errorf("rss_reset confirm 不应报错: %s", text)
	}

	// filemgr_rename_apply：无 confirm 只预览，confirm 执行并写审计
	text, isErr = callTool(t, cs, "filemgr_rename_apply", map[string]any{
		"hash": "bbb", "template": "{index}-{orig}",
	})
	if isErr || !strings.Contains(text, `"dryRun": true`) {
		t.Errorf("rename_apply 无 confirm 应返回预览: isErr=%v text=%s", isErr, text)
	}
	if len(env.mock.renameCalls) != 0 {
		t.Fatal("无 confirm 时不应提交重命名")
	}
	text, isErr = callTool(t, cs, "filemgr_rename_apply", map[string]any{
		"hash": "bbb", "template": "{index}-{orig}", "confirm": true,
	})
	if isErr {
		t.Fatalf("rename_apply confirm 失败: %s", text)
	}
	var applyOut struct {
		Applied int `json:"applied"`
	}
	if err := json.Unmarshal([]byte(text), &applyOut); err != nil || applyOut.Applied != 1 {
		t.Errorf("rename_apply 返回异常: %v\n%s", err, text)
	}
	if len(env.mock.renameCalls) != 1 {
		t.Fatalf("rename 调用次数 = %d，期望 1", len(env.mock.renameCalls))
	}

	// 取审计记录 ID，验证回退预览与确认回退
	text, isErr = callTool(t, cs, "filemgr_audit", nil)
	if isErr {
		t.Fatalf("filemgr_audit 失败: %s", text)
	}
	var auditOut struct {
		Total   int `json:"total"`
		Entries []struct {
			ID  string `json:"id"`
			Old string `json:"old"`
			New string `json:"new"`
		} `json:"entries"`
	}
	if err := json.Unmarshal([]byte(text), &auditOut); err != nil || auditOut.Total != 1 {
		t.Fatalf("审计记录异常: %v\n%s", err, text)
	}
	id := auditOut.Entries[0].ID
	if id == "" || auditOut.Entries[0].Old != "Show.S01.www.xxx.com.mp4" {
		t.Fatalf("审计条目内容异常: %+v", auditOut.Entries[0])
	}

	text, isErr = callTool(t, cs, "filemgr_rollback", map[string]any{"id": id})
	if isErr || !strings.Contains(text, `"dryRun": true`) || !strings.Contains(text, `"id": "`+id+`"`) {
		t.Errorf("rollback 无 confirm 应返回预览: isErr=%v text=%s", isErr, text)
	}
	if _, isErr = callTool(t, cs, "filemgr_rollback", map[string]any{"id": id, "confirm": true}); isErr {
		t.Errorf("rollback confirm 不应报错: %s", text)
	}
	if len(env.mock.renameCalls) != 2 {
		t.Errorf("rollback 后 rename 调用次数 = %d，期望 2", len(env.mock.renameCalls))
	}

	if env.mutated == 0 {
		t.Error("写操作后应触发 OnMutate 清缓存")
	}
}

func TestResourcesAndPrompts(t *testing.T) {
	env := newTestEnv(t, false)
	cs := connect(t, env.deps)
	ctx := context.Background()

	resList, err := cs.ListResources(ctx, nil)
	if err != nil {
		t.Fatalf("resources/list 失败: %v", err)
	}
	uris := map[string]bool{}
	for _, r := range resList.Resources {
		uris[r.URI] = true
	}
	for _, want := range []string{"qbhive://torrents/active", "qbhive://rss/status", "qbhive://audit/recent"} {
		if !uris[want] {
			t.Errorf("缺少资源 %s", want)
		}
	}

	read := func(uri string) (string, error) {
		res, err := cs.ReadResource(ctx, &sdkmcp.ReadResourceParams{URI: uri})
		if err != nil {
			return "", err
		}
		return res.Contents[0].Text, nil
	}
	if text, err := read("qbhive://torrents/active"); err != nil || !strings.Contains(text, `"items"`) {
		t.Errorf("读取活跃任务资源异常: err=%v text=%s", err, text)
	}
	if text, err := read("qbhive://rss/status"); err != nil || !strings.Contains(text, "Feed1") {
		t.Errorf("读取 RSS 状态资源异常: err=%v text=%s", err, text)
	}
	if text, err := read("qbhive://audit/recent"); err != nil || !strings.Contains(text, `"entries"`) {
		t.Errorf("读取审计资源异常: err=%v text=%s", err, text)
	}

	promptList, err := cs.ListPrompts(ctx, nil)
	if err != nil {
		t.Fatalf("prompts/list 失败: %v", err)
	}
	names := map[string]bool{}
	for _, p := range promptList.Prompts {
		names[p.Name] = true
	}
	for _, name := range []string{"triage_stalled", "cleanup_filenames", "rss_rule_suggest"} {
		if !names[name] {
			t.Errorf("缺少提示词 %s", name)
		}
	}

	res, err := cs.GetPrompt(ctx, &sdkmcp.GetPromptParams{
		Name:      "cleanup_filenames",
		Arguments: map[string]string{"hash": "bbb", "template": "{index}-{orig}"},
	})
	if err != nil {
		t.Fatalf("获取 cleanup_filenames 失败: %v", err)
	}
	tc, ok := res.Messages[0].Content.(*sdkmcp.TextContent)
	if !ok || !strings.Contains(tc.Text, "bbb") || !strings.Contains(tc.Text, "{index}-{orig}") ||
		!strings.Contains(tc.Text, "filemgr_rename_apply") {
		t.Errorf("cleanup_filenames 文案异常: %+v", tc)
	}
	res, err = cs.GetPrompt(ctx, &sdkmcp.GetPromptParams{Name: "triage_stalled"})
	if err != nil || !strings.Contains(res.Messages[0].Content.(*sdkmcp.TextContent).Text, "torrents_stats") {
		t.Errorf("triage_stalled 文案异常: %v", err)
	}
	res, err = cs.GetPrompt(ctx, &sdkmcp.GetPromptParams{Name: "rss_rule_suggest"})
	if err != nil || !strings.Contains(res.Messages[0].Content.(*sdkmcp.TextContent).Text, "rss_status") {
		t.Errorf("rss_rule_suggest 文案异常: %v", err)
	}
}
