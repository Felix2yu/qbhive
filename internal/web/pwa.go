package web

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/gin-gonic/gin"
)

// swBuildPlaceholder 是 web/static/sw.js 里的构建版本占位符。
const swBuildPlaceholder = "__BUILD_VERSION__"

// staticFingerprint 对静态目录内全部普通文件的内容做确定性指纹。
// sw.js 每次响应都把 uid 注入缓存名：任一前端文件变化 → sw.js 字节变化 →
// 浏览器重装 SW 并淘汰旧缓存，避免长期复用旧壳。
func staticFingerprint(webRoot string) string {
	h := sha256.New()
	_ = filepath.Walk(webRoot, func(path string, info os.FileInfo, err error) error {
		if err != nil || info == nil || !info.Mode().IsRegular() {
			return nil
		}
		rel, relErr := filepath.Rel(webRoot, path)
		if relErr != nil {
			return nil
		}
		h.Write([]byte(filepath.ToSlash(rel)))
		h.Write([]byte{0})
		if f, openErr := os.Open(path); openErr == nil {
			_, _ = io.Copy(h, f)
			_ = f.Close()
		}
		h.Write([]byte{0})
		return nil
	})
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// handleServiceWorker 返回 /sw.js：从磁盘读取模板并注入当前静态目录指纹。
func handleServiceWorker(webRoot string) gin.HandlerFunc {
	return func(c *gin.Context) {
		tpl, err := os.ReadFile(filepath.Join(webRoot, "sw.js"))
		if err != nil {
			c.Status(http.StatusNotFound)
			return
		}
		body := strings.ReplaceAll(string(tpl), swBuildPlaceholder, staticFingerprint(webRoot))
		c.Header("Cache-Control", "no-cache")
		c.Data(http.StatusOK, "text/javascript; charset=utf-8", []byte(body))
	}
}

// handleManifest 返回 /manifest.json：Go 的扩展名表把 .json 映射为 application/json，
// 但 PWA 契约要求 manifests 以 application/manifest+json 响应（浏览器否则拒收/告警）。
func handleManifest(webRoot string) gin.HandlerFunc {
	return func(c *gin.Context) {
		data, err := os.ReadFile(filepath.Join(webRoot, "manifest.json"))
		if err != nil {
			c.Status(http.StatusNotFound)
			return
		}
		c.Header("Cache-Control", "no-cache")
		c.Data(http.StatusOK, "application/manifest+json; charset=utf-8", data)
	}
}
