package web

import (
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

// TestStart_PWAHeadersAndServiceWorkerVersion 覆盖 PWA 静态服务契约：
// /manifest.json 以 application/manifest+json 响应；/sw.js 注入静态内容指纹，
// 且任一前端文件变化都会让指纹（即 SW 缓存版本）变化。
func TestStart_PWAHeadersAndServiceWorkerVersion(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := setupTestServerFull(t, t.TempDir(), "", "")

	webRoot := t.TempDir()
	files := map[string]string{
		"index.html":    "<html>QBHive Home</html>",
		"app.js":        "console.log('qbhive')",
		"sw.js":         "const BUILD_VERSION = '__BUILD_VERSION__';\nconst CACHE = `qbhive-${BUILD_VERSION}`;\n",
		"manifest.json": `{"id":"/","start_url":"/"}`,
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(webRoot, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	addr := freeLocalAddr(t)
	cfg := s.cfg.Get()
	cfg.Server.Listen = addr
	s.cfg.Set(cfg)

	errCh := make(chan error, 1)
	go func() { errCh <- s.Start(webRoot) }()
	waitListening(t, addr)
	defer func() {
		_ = s.Shutdown()
		<-errCh
	}()

	verRe := regexp.MustCompile(`BUILD_VERSION = '([0-9a-f]{16})'`)
	getSWVersion := func() string {
		t.Helper()
		code, body, hdr := httpGet(t, "http://"+addr+"/sw.js")
		if code != http.StatusOK {
			t.Fatalf("/sw.js 应 200，got %d", code)
		}
		if ct := hdr.Get("Content-Type"); !strings.Contains(ct, "javascript") {
			t.Errorf("/sw.js Content-Type = %q，应含 javascript", ct)
		}
		if cc := hdr.Get("Cache-Control"); cc != "no-cache" {
			t.Errorf("/sw.js Cache-Control = %q，应 no-cache", cc)
		}
		if strings.Contains(body, swBuildPlaceholder) {
			t.Fatalf("/sw.js 仍含未替换的 %s", swBuildPlaceholder)
		}
		m := verRe.FindStringSubmatch(body)
		if len(m) != 2 {
			t.Fatalf("/sw.js 未注入 16 位十六进制指纹: %q", body)
		}
		return m[1]
	}

	v1 := getSWVersion()

	// 改任一前端文件：指纹必须变化，浏览器才会安装新 SW 淘汰旧缓存
	if err := os.WriteFile(filepath.Join(webRoot, "index.html"), []byte("<html>QBHive v2</html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	v2 := getSWVersion()
	if v2 == v1 {
		t.Errorf("index.html 变化后 /sw.js 版本未变（仍为 %s）", v1)
	}

	code, body, hdr := httpGet(t, "http://"+addr+"/manifest.json")
	if code != http.StatusOK || !strings.Contains(body, `"start_url"`) {
		t.Fatalf("/manifest.json 应 200 且返回内容，got code=%d body=%q", code, body)
	}
	// Gin 默认会附带 charset；优先判断主类型，避免因参数细节误伤
	if ct := hdr.Get("Content-Type"); !strings.HasPrefix(ct, "application/manifest+json") {
		t.Errorf("/manifest.json Content-Type = %q，应为 application/manifest+json", ct)
	}
}
