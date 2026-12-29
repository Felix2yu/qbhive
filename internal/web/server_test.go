package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/Felix2yu/qbhive/internal/config"
	"github.com/Felix2yu/qbhive/internal/filemgr"
	"github.com/Felix2yu/qbhive/internal/logger"
	"github.com/Felix2yu/qbhive/internal/models"
	"github.com/Felix2yu/qbhive/internal/notifier"
	qb "github.com/Felix2yu/qbhive/internal/qbittorrent"
	"github.com/gin-gonic/gin"
)

// =============== pure functions (validateConfig) ===============

func emptyAppCfg() *models.AppConfig {
	return &models.AppConfig{
		Qbittorrent: models.QBConfig{URL: "http://127.0.0.1:8080"},
		RSS: models.RSSConfig{
			Enabled: true, Interval: 15,
			Feeds: []models.RSSFeed{
				{ID: "f1", Name: "feed", URL: "https://example.com/feed.xml", Enabled: true},
			},
		},
		Limiter: models.LimiterConfig{
			Enabled: true, Interval: 10,
			Rules: []models.LimitRule{
				{ID: "r1", Name: "rule", Enabled: true, Match: ".*\\.mkv$"},
			},
		},
		FileManager: models.FileManagerConfig{Enabled: true, ScanInterval: 60},
		Notifier:    models.NotifierConfig{Enabled: true, AppriseURLs: []string{"tgram://abc/123"}},
	}
}

func TestValidateConfig_HappyPath(t *testing.T) {
	if msg := validateConfig(emptyAppCfg()); msg != "" {
		t.Errorf("expected empty on valid config, got: %s", msg)
	}
}

func TestValidateConfig_QBUrlMustBeHTTP(t *testing.T) {
	cfg := emptyAppCfg()
	cfg.Qbittorrent.URL = "ftp://x"
	if !strings.Contains(validateConfig(cfg), "http:// 或 https://") {
		t.Error("expected QB URL error")
	}
	cfg.Qbittorrent.URL = "https://qb.example.com:8080"
	if validateConfig(cfg) != "" {
		t.Error("https URL should pass")
	}
	cfg.Qbittorrent.URL = ""
	if validateConfig(cfg) != "" {
		t.Error("empty QB URL should pass (unconfigured)")
	}
}

func TestValidateConfig_IntervalZeroChecks(t *testing.T) {
	cfg := emptyAppCfg()
	cfg.RSS.Interval = 0
	if !strings.Contains(validateConfig(cfg), "RSS 刷新间隔必须 ≥ 1") {
		t.Error("expected RSS interval error")
	}
	cfg.RSS.Enabled = false
	cfg.RSS.Interval = 0
	if validateConfig(cfg) != "" {
		t.Error("disabled RSS should skip interval check")
	}

	cfg = emptyAppCfg()
	cfg.Limiter.Interval = 0
	if !strings.Contains(validateConfig(cfg), "限速器刷新间隔必须 ≥ 1") {
		t.Error("expected limiter interval error")
	}

	cfg = emptyAppCfg()
	cfg.FileManager.ScanInterval = 0
	if !strings.Contains(validateConfig(cfg), "文件管理扫描间隔必须 ≥ 1") {
		t.Error("expected filemanager interval error")
	}
}

func TestValidateConfig_AppriseURLMissingScheme(t *testing.T) {
	cfg := emptyAppCfg()
	cfg.Notifier.AppriseURLs = []string{"tgram://ok", "missing-scheme", ""}
	if !strings.Contains(validateConfig(cfg), "缺少协议前缀") {
		t.Error("expected apprise scheme error")
	}
}

// 覆盖 validateConfig 里 "空串 continue" 分支
func TestValidateConfig_AppriseURLEmptyIsSkipped(t *testing.T) {
	cfg := emptyAppCfg()
	cfg.Notifier.AppriseURLs = []string{"", "tgram://ok"}
	if validateConfig(cfg) != "" {
		t.Errorf("empty should be skipped, got: %s", validateConfig(cfg))
	}
}

func TestValidateConfig_RegexCompilation(t *testing.T) {
	cfg := emptyAppCfg()

	cfg.RSS.Feeds[0].URL = "ftp://feed"
	if !strings.Contains(validateConfig(cfg), "RSS 订阅源 URL 必须以 http") {
		t.Error("expected feed URL error")
	}

	cfg = emptyAppCfg()
	cfg.RSS.Feeds[0].Rules = []models.RSSRule{{ID: "r1", Name: "bad", Mode: "regex", Include: "["}}
	if !strings.Contains(validateConfig(cfg), "include 正则无效") {
		t.Error("expected include regex error")
	}

	cfg = emptyAppCfg()
	cfg.RSS.Feeds[0].Rules = []models.RSSRule{{ID: "r1", Name: "bad", Mode: "regex", Include: "ok", Exclude: "("}}
	if !strings.Contains(validateConfig(cfg), "exclude 正则无效") {
		t.Error("expected exclude regex error")
	}

	cfg = emptyAppCfg()
	cfg.Limiter.Rules = []models.LimitRule{{ID: "r1", Name: "bad", Match: "*"}}
	if !strings.Contains(validateConfig(cfg), "match 正则无效") {
		t.Error("expected limiter match regex error")
	}

	cfg = emptyAppCfg()
	cfg.RSS.Feeds[0].Rules = []models.RSSRule{{ID: "r1", Name: "kw", Mode: "keyword", Include: "[invalid"}}
	if validateConfig(cfg) != "" {
		t.Error("keyword mode should skip regex compile")
	}
}

func TestValidateConfig_PostProcessModes(t *testing.T) {
	// 命令行模式：启用后必须填命令
	cfg := emptyAppCfg()
	cfg.FileManager.PostProcess = models.PostProcessConfig{
		Enabled: true, Mode: models.PostProcessModeCommand,
	}
	if !strings.Contains(validateConfig(cfg), "请填写要执行的命令") {
		t.Error("命令行模式缺少命令应被拦截")
	}
	cfg.FileManager.PostProcess.Command = "true"
	if msg := validateConfig(cfg); msg != "" {
		t.Errorf("命令行模式应通过，got %q", msg)
	}

	// Permute 模式：预设必填、地址协议/输出目录/缩放范围都要校验
	cfg.FileManager.PostProcess = models.PostProcessConfig{
		Enabled: true, Mode: models.PostProcessModePermute,
	}
	if !strings.Contains(validateConfig(cfg), "预设 ID") {
		t.Error("Permute 模式缺少预设应被拦截")
	}
	cfg.FileManager.PostProcess.Permute = models.PermuteConfig{
		PresetID: "p1", MCPURL: "ftp://bad",
	}
	if !strings.Contains(validateConfig(cfg), "http:// 或 https://") {
		t.Error("Permute MCP 地址协议错误应被拦截")
	}
	cfg.FileManager.PostProcess.Permute.MCPURL = "http://127.0.0.1:43871/mcp"
	cfg.FileManager.PostProcess.Permute.DestinationFolder = "relative/dir"
	if !strings.Contains(validateConfig(cfg), "绝对路径") {
		t.Error("Permute 输出目录必须是绝对路径")
	}
	cfg.FileManager.PostProcess.Permute.DestinationFolder = "/tmp/out"
	cfg.FileManager.PostProcess.Permute.ScalingPercentage = 2000
	if !strings.Contains(validateConfig(cfg), "缩放百分比") {
		t.Error("Permute 缩放范围错误应被拦截")
	}
	cfg.FileManager.PostProcess.Permute.ScalingPercentage = 50
	if msg := validateConfig(cfg); msg != "" {
		t.Errorf("Permute 模式应通过，got %q", msg)
	}

	// 未知模式永远拒绝，避免拼错一个词就静默退回命令行
	cfg.FileManager.PostProcess.Mode = "permut"
	if !strings.Contains(validateConfig(cfg), "命令行 / Permute MCP") {
		t.Error("未知模式应被拦截")
	}
}

// =============== httptest handler tests (B 层) ===============

// setupTestServer: 返回一个带真实 config.Manager + 可选 httptest qB mock 的 Server
func setupTestServer(t *testing.T, qbURL string, authToken string) *Server {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	cfg := config.New(cfgPath)
	cfg.Set(models.AppConfig{
		Qbittorrent: models.QBConfig{URL: qbURL, Username: "u", Password: "p"},
	})
	var qbCli *qb.Client
	if qbURL != "" {
		qbCli = qb.New(qbURL, "u", "p", "")
	} else {
		qbCli = qb.New("http://localhost", "", "", "")
	}
	srv := New(cfg, qbCli, nil, nil, notifier.New(models.NotifierConfig{Enabled: false}), nil, nil)
	srv.authToken = authToken // 直接设，绕过 env 依赖
	// 不手动 make tcache：必须依赖 New() 的初始化，
	// 否则会掩盖 "nil map 写 panic -> listTorrents 500" 这类回归
	return srv
}

func TestAuthMiddleware_NoTokenAllowsAll(t *testing.T) {
	s := setupTestServer(t, "", "")
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(s.authMiddleware())
	r.GET("/api/ping", func(c *gin.Context) { c.JSON(200, gin.H{"ok": true}) })
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/api/ping", nil)
	r.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Errorf("no token set -> should allow, got %d body=%s", w.Code, w.Body.String())
	}
}

func TestAuthMiddleware_WithToken_Bearer(t *testing.T) {
	s := setupTestServer(t, "", "secret123")
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(s.authMiddleware())
	r.GET("/api/config", func(c *gin.Context) { c.JSON(200, gin.H{"ok": true}) })

	// 无 token → 401
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/api/config", nil)
	r.ServeHTTP(w, req)
	if w.Code != 401 {
		t.Errorf("expected 401, got %d", w.Code)
	}

	// 正确 Bearer token → 200
	w = httptest.NewRecorder()
	req, _ = http.NewRequest("GET", "/api/config", nil)
	req.Header.Set("Authorization", "Bearer secret123")
	r.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Errorf("expected 200 with correct token, got %d", w.Code)
	}

	// 错误 token → 401
	w = httptest.NewRecorder()
	req, _ = http.NewRequest("GET", "/api/config", nil)
	req.Header.Set("Authorization", "Bearer wrong")
	r.ServeHTTP(w, req)
	if w.Code != 401 {
		t.Errorf("expected 401 with wrong token, got %d", w.Code)
	}
}

// /mcp 与 /api/* 共用同一道令牌门禁：不在放行白名单内，无令牌 401、带令牌 200。
func TestAuthMiddleware_MCPRequiresToken(t *testing.T) {
	s := setupTestServer(t, "", "secret123")
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(s.authMiddleware())
	r.POST("/mcp", func(c *gin.Context) { c.JSON(200, gin.H{"ok": true}) })

	w := httptest.NewRecorder()
	req, _ := http.NewRequest("POST", "/mcp", nil)
	r.ServeHTTP(w, req)
	if w.Code != 401 {
		t.Errorf("/mcp without token: expected 401, got %d", w.Code)
	}

	w = httptest.NewRecorder()
	req, _ = http.NewRequest("POST", "/mcp", nil)
	req.Header.Set("Authorization", "Bearer secret123")
	r.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Errorf("/mcp with token: expected 200, got %d", w.Code)
	}
}

func TestAuthMiddleware_WithToken_Cookie(t *testing.T) {
	s := setupTestServer(t, "", "secret123")
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(s.authMiddleware())
	r.GET("/api/config", func(c *gin.Context) { c.JSON(200, gin.H{"ok": true}) })

	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/api/config", nil)
	req.AddCookie(&http.Cookie{Name: "qbhive_token", Value: "secret123"})
	r.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Errorf("expected 200 with cookie token, got %d", w.Code)
	}
}

func TestAuthMiddleware_WithToken_QueryParam(t *testing.T) {
	s := setupTestServer(t, "", "secret123")
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(s.authMiddleware())
	r.GET("/api/config", func(c *gin.Context) { c.JSON(200, gin.H{"ok": true}) })

	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/api/config?token=secret123", nil)
	r.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Errorf("expected 200 with query token, got %d", w.Code)
	}
}

func TestAuthMiddleware_ExemptRoutes(t *testing.T) {
	s := setupTestServer(t, "", "secret123")
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(s.authMiddleware())
	r.GET("/api/ping", func(c *gin.Context) { c.JSON(200, gin.H{"ok": true}) })
	r.POST("/api/login", func(c *gin.Context) { c.JSON(200, gin.H{"ok": true}) })
	r.POST("/api/logout", func(c *gin.Context) { c.JSON(200, gin.H{"ok": true}) })
	r.GET("/api/auth/status", func(c *gin.Context) { c.JSON(200, gin.H{"ok": true}) })

	for _, path := range []string{"/api/ping", "/api/login", "/api/logout", "/api/auth/status"} {
		w := httptest.NewRecorder()
		var req *http.Request
		if path == "/api/login" || path == "/api/logout" {
			req, _ = http.NewRequest("POST", path, nil)
		} else {
			req, _ = http.NewRequest("GET", path, nil)
		}
		r.ServeHTTP(w, req)
		if w.Code != 200 {
			t.Errorf("path %s should be exempt from auth, got %d", path, w.Code)
		}
	}
}

func TestGetConfig_MasksSecrets(t *testing.T) {
	s := setupTestServer(t, "", "")
	s.cfg.Set(models.AppConfig{
		Qbittorrent: models.QBConfig{URL: "http://x:8080", Password: "realpass", APIKey: "realkey"},
		Notifier:    models.NotifierConfig{AppriseURLs: []string{"tgram://bottoken/secretchat"}},
	})
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/api/config", s.getConfig)
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/api/config", nil)
	r.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("getConfig failed: %d %s", w.Code, w.Body.String())
	}
	var resp models.APIResponse
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	b, _ := json.Marshal(resp.Data)
	if strings.Contains(string(b), "realpass") || strings.Contains(string(b), "realkey") {
		t.Error("password/apiKey should be masked in response")
	}
	if strings.Contains(string(b), "bottoken") {
		// AppriseURLs 不再掩码，返回真实值
	} else {
		t.Error("apprise URL should NOT be masked anymore (return real value)")
	}
}

func TestSaveConfig_ValidConfigPersists(t *testing.T) {
	s := setupTestServer(t, "", "")
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/api/config", s.saveConfig)

	body := `{"qbittorrent":{"url":"http://new.example.com:8080","username":"u","password":"p"},"rss":{"enabled":true,"interval":15,"feeds":[]},"limiter":{"enabled":true,"interval":10,"rules":[]},"fileManager":{"enabled":false},"notifier":{"enabled":false}}`
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("POST", "/api/config", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("saveConfig expected 200, got %d %s", w.Code, w.Body.String())
	}

	// 验证 cfg 实际更新了
	got := s.cfg.Get()
	if got.Qbittorrent.URL != "http://new.example.com:8080" {
		t.Errorf("cfg URL not updated: %q", got.Qbittorrent.URL)
	}
}

func TestSaveConfig_InvalidRejectsWith400(t *testing.T) {
	s := setupTestServer(t, "", "")
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/api/config", s.saveConfig)

	// 非法 URL
	body := `{"qbittorrent":{"url":"ftp://bad"},"rss":{"enabled":true,"interval":0,"feeds":[]},"limiter":{"enabled":true,"interval":10,"rules":[]},"fileManager":{"enabled":false},"notifier":{"enabled":false}}`
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("POST", "/api/config", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != 400 {
		t.Fatalf("expected 400, got %d %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "http:// 或 https://") {
		t.Error("error msg should mention http://")
	}
}

func TestSaveConfig_PreservesMaskedPassword(t *testing.T) {
	s := setupTestServer(t, "", "")
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/api/config", s.saveConfig)

	// 先存一个真实密码
	s.cfg.Set(models.AppConfig{Qbittorrent: models.QBConfig{URL: "http://x", Password: "original-secret", APIKey: "original-key"}})
	_ = s.cfg.Save()

	// 提交掩码形式（前端从 getConfig 拿到的）
	body := `{"qbittorrent":{"url":"http://x","username":"u","password":"********","apiKey":"********"},"rss":{"enabled":true,"interval":15,"feeds":[]},"limiter":{"enabled":true,"interval":10,"rules":[]},"fileManager":{"enabled":false},"notifier":{"enabled":false}}`
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("POST", "/api/config", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)

	got := s.cfg.Get()
	if got.Qbittorrent.Password != "original-secret" || got.Qbittorrent.APIKey != "original-key" {
		t.Errorf("masked password should preserve original, got pwd=%q key=%q", got.Qbittorrent.Password, got.Qbittorrent.APIKey)
	}
}

func TestSaveConfig_AppriseURLs_PlainTrimFilter(t *testing.T) {
	// AppriseURLs 不再掩码。后端直接 trim + 过滤空项后存。
	s := setupTestServer(t, "", "")
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/api/config", s.saveConfig)

	body := `{"qbittorrent":{"url":"http://x"},"rss":{"enabled":true,"interval":15,"feeds":[]},"limiter":{"enabled":true,"interval":10,"rules":[]},"fileManager":{"enabled":false},"notifier":{"enabled":true,"appriseUrls":["ntfys://realKey@ntfy.sh/x","  slack://TOKEN/CH  ","","mailto://a@b.c"]}}`
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("POST", "/api/config", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)

	if w.Code != 200 {
		t.Fatalf("expected 200, got %d %s", w.Code, w.Body.String())
	}
	got := s.cfg.Get()
	urls := got.Notifier.AppriseURLs
	if len(urls) != 3 {
		t.Fatalf("expected 3 URLs (空行被过滤), got %d: %v", len(urls), urls)
	}
	if urls[0] != "ntfys://realKey@ntfy.sh/x" {
		t.Errorf("URL[0] wrong: %q", urls[0])
	}
	if urls[1] != "slack://TOKEN/CH" {
		t.Errorf("URL[1] should be trimmed: %q", urls[1])
	}
	if urls[2] != "mailto://a@b.c" {
		t.Errorf("URL[2] wrong: %q", urls[2])
	}
}

func TestSaveConfig_PreservesMaskedPermuteToken(t *testing.T) {
	s := setupTestServer(t, "", "")
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/api/config", s.saveConfig)

	s.cfg.Set(models.AppConfig{
		FileManager: models.FileManagerConfig{
			PostProcess: models.PostProcessConfig{
				Mode: models.PostProcessModePermute,
				Permute: models.PermuteConfig{
					Token: "real-permute-token", PresetID: "p1",
				},
			},
		},
	})
	_ = s.cfg.Save()

	// 前端拿到的是掩码；MCP 地址留空表示「用默认」
	body := `{"qbittorrent":{"url":"http://x"},"rss":{"enabled":true,"interval":15,"feeds":[]},"limiter":{"enabled":true,"interval":10,"rules":[]},"fileManager":{"enabled":false,"postProcess":{"enabled":false,"mode":"permute","permute":{"mcpUrl":"","token":"********","presetId":"p1"}}},"notifier":{"enabled":false}}`
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("POST", "/api/config", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("expected 200, got %d %s", w.Code, w.Body.String())
	}
	got := s.cfg.Get().FileManager.PostProcess.Permute
	if got.Token != "real-permute-token" {
		t.Errorf("掩码令牌应保留原值，got %q", got.Token)
	}
	if got.MCPURL != models.DefaultPermuteMCPURL {
		t.Errorf("留空的 MCP 地址应落默认端点，got %q", got.MCPURL)
	}
}

// 「读取预设」允许直接用表单里尚未保存的地址与令牌测试连通性。
func TestPostProcessPermutePresets_Handler(t *testing.T) {
	mcp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if req.Method == "initialize" {
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{}}`))
			return
		}
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":2,"result":{"structuredContent":{"presets":[{"id":"p1","name":"HEVC - 50%","output_type":"video","file_extension":"mov"}]}}}`))
	}))
	defer mcp.Close()

	s := setupTestServer(t, "", "")
	s.fileMgr = &filemgr.Manager{}
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/api/filemgr/permute/presets", s.postProcessPermutePresets)

	body := `{"mcpUrl":"` + mcp.URL + `","token":"form-token"}`
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("POST", "/api/filemgr/permute/presets", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("expected 200, got %d %s", w.Code, w.Body.String())
	}
	var resp models.APIResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.Success {
		t.Fatalf("读取预设应成功：%s", resp.Message)
	}
	b, _ := json.Marshal(resp.Data)
	if !strings.Contains(string(b), `"p1"`) || !strings.Contains(string(b), "HEVC") {
		t.Errorf("预设数据不对：%s", b)
	}
}

// listTorrents + torrentsStats 需要 httptest mock qB
func TestListTorrents_HappyPath(t *testing.T) {
	mockQB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-bittorrent")
		if r.URL.Path == "/api/v2/auth/login" {
			w.Write([]byte("Ok."))
			return
		}
		w.Write([]byte(`[{"hash":"aaa","name":"Movie.mkv","state":"downloading","progress":0.5,"size":1073741824}]`))
	}))
	defer mockQB.Close()

	s := setupTestServer(t, mockQB.URL, "")
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/api/torrents", s.listTorrents)

	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/api/torrents?filter=active", nil)
	r.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("listTorrents got %d: %s", w.Code, w.Body.String())
	}
	var resp models.APIResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	list, ok := resp.Data.([]interface{})
	if !ok || len(list) != 1 {
		t.Errorf("expected 1 torrent, got %v", resp.Data)
	}
}

func TestTorrentsStats_HappyPath(t *testing.T) {
	mockQB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-bittorrent")
		if r.URL.Path == "/api/v2/auth/login" {
			w.Write([]byte("Ok."))
			return
		}
		if r.URL.Path == "/api/v2/transfer/info" {
			w.Write([]byte(`{"dl_info_speed":1024,"up_info_speed":2048}`))
			return
		}
		// 按 filter 返回对应列表（5.x 语义：active 只含"有速度"的任务）
		switch r.URL.Query().Get("filter") {
		case "active":
			w.Write([]byte(`[{"state":"downloading"},{"state":"uploading"}]`))
		case "stopped":
			w.Write([]byte(`[{"state":"stoppedUP"},{"state":"stoppedDL"}]`))
		case "stalled":
			w.Write([]byte(`[{"state":"stalledDL"},{"state":"stalledUP"},{"state":"stalledUP"}]`))
		case "errored":
			w.Write([]byte(`[{"state":"error"},{"state":"missingFiles"}]`))
		default:
			w.Write([]byte(`[]`))
		}
	}))
	defer mockQB.Close()

	s := setupTestServer(t, mockQB.URL, "")
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/api/torrents/stats", s.torrentsStats)

	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/api/torrents/stats", nil)
	r.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("torrentsStats got %d: %s", w.Code, w.Body.String())
	}
	var resp models.APIResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	data, _ := resp.Data.(map[string]interface{})
	want := map[string]float64{
		"dlSpeed":          1024,
		"upSpeed":          2048,
		"activeCount":      2,
		"stoppedUP":        1,
		"stoppedDL":        1,
		"downloadingCount": 1,
		"seedingCount":     1,
		"stalledCount":     3,
		"erroredCount":     2,
	}
	for k, v := range want {
		if got, ok := data[k].(float64); !ok || got != v {
			t.Errorf("stats[%s] = %v, want %v", k, data[k], v)
		}
	}
}

func TestLoginLogout_NoTokenSkips(t *testing.T) {
	s := setupTestServer(t, "", "")
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/api/login", s.login)
	r.POST("/api/logout", s.logout)

	// login 无 auth 时返回 disabled
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("POST", "/api/login", strings.NewReader(`{"token":"x"}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if !strings.Contains(w.Body.String(), "auth disabled") {
		t.Errorf("expected disabled message, got %s", w.Body.String())
	}
}

func TestLoginLogout_WithToken(t *testing.T) {
	s := setupTestServer(t, "", "mysecret")
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/api/login", s.login)
	r.POST("/api/logout", s.logout)

	// 错误 token
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("POST", "/api/login", strings.NewReader(`{"token":"wrong"}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != 401 {
		t.Errorf("wrong token expected 401, got %d", w.Code)
	}

	// 正确 token
	w = httptest.NewRecorder()
	req, _ = http.NewRequest("POST", "/api/login", strings.NewReader(`{"token":"mysecret"}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Errorf("correct token expected 200, got %d %s", w.Code, w.Body.String())
	}

	// logout
	w = httptest.NewRecorder()
	req, _ = http.NewRequest("POST", "/api/logout", nil)
	r.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Errorf("logout expected 200, got %d", w.Code)
	}
}

// =============== /api/logs（应用内看日志） ===============

type logsPayload struct {
	Success bool `json:"success"`
	Data    struct {
		Entries []struct {
			Seq   uint64 `json:"seq"`
			TS    int64  `json:"ts"`
			Level string `json:"level"`
			Msg   string `json:"msg"`
		} `json:"entries"`
		Cursor uint64 `json:"cursor"`
		Boot   string `json:"boot"`
	} `json:"data"`
}

func TestLogsEndpoint(t *testing.T) {
	s := setupTestServer(t, "", "")
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/api/logs", s.logs)

	logger.Warn.Print("日志接口哨兵")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "/api/logs?since=0&limit=100", nil))
	if w.Code != 200 {
		t.Fatalf("code=%d body=%s", w.Code, w.Body.String())
	}
	var resp logsPayload
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v body=%s", err, w.Body.String())
	}
	if !resp.Success || len(resp.Data.Entries) == 0 {
		t.Fatalf("body=%s", w.Body.String())
	}
	last := resp.Data.Entries[len(resp.Data.Entries)-1]
	// 剥剩正文：不该再看到 [WARN] 或 log 包的时间头
	if last.Msg != "日志接口哨兵" || last.Level != "warn" {
		t.Errorf("最后一条 = %q/%q, want 日志接口哨兵/warn", last.Level, last.Msg)
	}
	if resp.Data.Cursor != last.Seq {
		t.Errorf("cursor=%d, want 末条 seq=%d", resp.Data.Cursor, last.Seq)
	}
	if resp.Data.Boot != logger.BootID {
		t.Errorf("boot=%q, want %q（前端靠它识别服务重启）", resp.Data.Boot, logger.BootID)
	}

	// 拉完再拉：没有新日志时增量为空，cursor 原地不动
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "/api/logs?since="+strconv.FormatUint(resp.Data.Cursor, 10), nil))
	var again logsPayload
	if err := json.Unmarshal(w.Body.Bytes(), &again); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(again.Data.Entries) != 0 {
		t.Errorf("无新日志时返回 %d 条, want 0", len(again.Data.Entries))
	}
	if again.Data.Cursor != resp.Data.Cursor {
		t.Errorf("cursor 变成 %d, want 仍是 %d", again.Data.Cursor, resp.Data.Cursor)
	}

	// 参数缺失或非法都不能 500：since 非数字退化成 0，limit 走默认值
	for _, q := range []string{"", "?since=abc&limit=xyz", "?limit=-1"} {
		w = httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("GET", "/api/logs"+q, nil))
		if w.Code != 200 {
			t.Errorf("query %q -> %d body=%s", q, w.Code, w.Body.String())
		}
	}
}

// 日志里会出现订阅地址、通知渠道等敏感串，鉴权开着时必须挡住未登录的请求
func TestLogsEndpoint_RequiresAuth(t *testing.T) {
	s := setupTestServer(t, "", "secret123")
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(s.authMiddleware())
	r.GET("/api/logs", s.logs)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "/api/logs", nil))
	if w.Code != 401 {
		t.Errorf("未登录访问日志 expected 401, got %d body=%s", w.Code, w.Body.String())
	}
}
