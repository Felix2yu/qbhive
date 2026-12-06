package filemgr

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Felix2yu/qbhive/internal/models"
)

// fakeMCPResult 拼一个 JSON-RPC tools/call 成功响应
func fakeMCPResult(w http.ResponseWriter, structured any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"result": map[string]any{
			"structuredContent": structured,
			"content": []map[string]any{
				{"type": "text", "text": "ok"},
			},
		},
	})
}

func fakeMCPError(w http.ResponseWriter, code, message, hint string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"result": map[string]any{
			"isError": true,
			"structuredContent": map[string]any{
				"error": map[string]any{"code": code, "message": message, "hint": hint},
			},
			"content": []map[string]any{{"type": "text", "text": message}},
		},
	})
}

// TestPermuteConvertFile_FullFlow 覆盖 initialize → convert → get_job 的完整链路，
// 并确认会话头、Bearer 令牌、预设/输出目录/缩放参数都真的发出去了。
func TestPermuteConvertFile_FullFlow(t *testing.T) {
	dest := t.TempDir()
	src := filepath.Join(t.TempDir(), "源 文件.mov")
	if err := os.WriteFile(src, []byte("fake-video"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dest, "产物 1.mp4")
	if err := os.WriteFile(out, []byte("converted"), 0o644); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var authHeaders []string
	var sessionHeaders []string
	var convertArgs map[string]any
	convertCalls := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		authHeaders = append(authHeaders, r.Header.Get("Authorization"))
		sessionHeaders = append(sessionHeaders, r.Header.Get("Mcp-Session-Id"))
		mu.Unlock()

		var req struct {
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("解析请求失败：%v", err)
			return
		}
		switch req.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "sess-1")
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": 1,
				"result": map[string]any{
					"protocolVersion": "2024-11-05",
					"serverInfo":      map[string]any{"name": "permute", "version": "test"},
				},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/call":
			var p struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			if err := json.Unmarshal(req.Params, &p); err != nil {
				t.Errorf("解析 tools/call 参数失败：%v", err)
				return
			}
			switch p.Name {
			case "convert":
				convertCalls++
				convertArgs = p.Arguments
				// 第一次故意返回 running，逼客户端走 get_job 轮询
				fakeMCPResult(w, map[string]any{
					"job_id":  "job-1",
					"state":   "running",
					"outputs": []string{},
					"files": []map[string]any{{
						"file_id": "f1", "path": src, "state": "running", "progress": 0.5,
					}},
				})
			case "get_job":
				fakeMCPResult(w, map[string]any{
					"job_id":  "job-1",
					"state":   "completed",
					"outputs": []string{out},
					"files": []map[string]any{{
						"file_id": "f1", "path": src, "output_path": out, "state": "completed", "progress": 1,
					}},
				})
			default:
				t.Errorf("未预期的工具：%s", p.Name)
			}
		default:
			t.Errorf("未预期的方法：%s", req.Method)
		}
	}))
	defer srv.Close()

	pc := models.PostProcessConfig{
		Mode: models.PostProcessModePermute,
		Permute: models.PermuteConfig{
			MCPURL:            srv.URL,
			Token:             "secret-token",
			PresetID:          "preset-hevc",
			DestinationFolder: dest,
			ScalingPercentage: 50,
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c := newMCPClient(pc.Permute.MCPURL, pc.Permute.Token)
	outputs, err := c.convertFile(ctx, src, "QBHive: test", pc)
	if err != nil {
		t.Fatalf("convertFile 失败：%v", err)
	}
	if len(outputs) != 1 || outputs[0] != out {
		t.Fatalf("产物路径不对：%#v", outputs)
	}
	if convertCalls != 1 {
		t.Errorf("convert 应只调用一次，got %d", convertCalls)
	}
	if convertArgs["preset_id"] != "preset-hevc" {
		t.Errorf("preset_id 未传对：%#v", convertArgs["preset_id"])
	}
	if convertArgs["destination_folder"] != dest {
		t.Errorf("destination_folder 未传对：%#v", convertArgs["destination_folder"])
	}
	custom, _ := convertArgs["customizations"].(map[string]any)
	scaling, _ := custom["scaling"].(map[string]any)
	if scaling["percentage"] != float64(50) || scaling["type"] != "percentage" {
		t.Errorf("缩放参数未传对：%#v", custom)
	}
	for _, h := range authHeaders {
		if h != "Bearer secret-token" {
			t.Errorf("Authorization 头不对：%q", h)
		}
	}
	// initialize 自己不带会话头，之后的通知与 tools/call 必须带上
	if len(sessionHeaders) < 3 || sessionHeaders[len(sessionHeaders)-1] != "sess-1" {
		t.Errorf("后续请求未带会话头：%#v", sessionHeaders)
	}
}

// TestPermuteConvertFile_ErrorHint 工具级错误必须把 Permute 给的 hint 原样带出来
func TestPermuteConvertFile_ErrorHint(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "initialize" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{}}`))
			return
		}
		if req.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		fakeMCPError(w, "binary_missing", "FFmpeg is not available.",
			"The user needs to set it up in Permute's Settings > Binaries.")
	}))
	defer srv.Close()

	c := newMCPClient(srv.URL, "")
	_, err := c.convertFile(context.Background(), "/tmp/x.mov", "n", models.PostProcessConfig{
		Mode:    models.PostProcessModePermute,
		Permute: models.PermuteConfig{PresetID: "p"},
	})
	if err == nil {
		t.Fatal("应返回错误")
	}
	for _, want := range []string{"FFmpeg is not available", "Binaries"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("错误里缺少 %q：%v", want, err)
		}
	}
}

// TestPermuteConvertFile_GetJobFailureNotRetried 检查「任务已提交、查询失败」会被
// 标记成可识别的错误：外层据此放弃重试，避免同一个文件被排两个转码任务。
func TestPermuteConvertFile_GetJobFailureNotRetried(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "initialize":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{}}`))
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		default:
			var p struct {
				Name string `json:"name"`
			}
			_ = json.Unmarshal(req.Params, &p)
			if p.Name == "convert" {
				fakeMCPResult(w, map[string]any{
					"job_id": "job-9", "state": "running", "outputs": []string{},
				})
				return
			}
			http.Error(w, "boom", http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	c := newMCPClient(srv.URL, "")
	_, err := c.convertFile(context.Background(), "/tmp/x.mov", "n", models.PostProcessConfig{
		Mode:    models.PostProcessModePermute,
		Permute: models.PermuteConfig{PresetID: "p"},
	})
	if err == nil {
		t.Fatal("应返回错误")
	}
	var submitted *permuteSubmittedError
	if !errors.As(err, &submitted) {
		t.Fatalf("应标记为已提交任务，got %T: %v", err, err)
	}
	if submitted.jobID != "job-9" {
		t.Errorf("job_id 不对：%q", submitted.jobID)
	}
	if !strings.Contains(err.Error(), "job-9") {
		t.Errorf("错误里应带 job_id 方便排查：%v", err)
	}
}

// TestListPermutePresets 设置页「读取预设」走的是同一套握手与工具调用
func TestListPermutePresets(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "initialize":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{}}`))
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		default:
			fakeMCPResult(w, map[string]any{
				"presets": []map[string]any{
					{"id": "p1", "name": "HEVC - 50%", "file_extension": "mov"},
					{"id": "p2", "name": "MP4", "file_extension": "mp4"},
				},
			})
		}
	}))
	defer srv.Close()

	m := &Manager{}
	presets, err := m.ListPermutePresets(srv.URL, "tok")
	if err != nil {
		t.Fatalf("ListPermutePresets 失败：%v", err)
	}
	if len(presets) != 2 || presets[0].ID != "p1" || presets[0].FileExtension != "mov" {
		t.Fatalf("预设解析不对：%#v", presets)
	}
}

// decodeMCPResponse 要能处理 Streamable HTTP 的 SSE 形态
func TestDecodeMCPResponse_SSE(t *testing.T) {
	body := []byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":2,\"result\":{\"ok\":true}}\n\n")
	rpc, err := decodeMCPResponse("text/event-stream", body)
	if err != nil {
		t.Fatalf("解析 SSE 失败：%v", err)
	}
	if string(rpc.Result) != `{"ok":true}` {
		t.Errorf("result 不对：%s", rpc.Result)
	}
}

// TestPostPruneOutputs_UsesExplicitPaths 是 Permute 模式的关键差异：产物在别的目录、
// 名字也完全不同，仍要能用 MCP 返回的真实路径完成「更小就删原片」的判定。
func TestPostPruneOutputs_UsesExplicitPaths(t *testing.T) {
	srcDir := t.TempDir()
	src := filepath.Join(srcDir, "原片.mov")
	writeFileSized(t, src, 1000)

	outDir := t.TempDir()
	out := filepath.Join(outDir, "Permute 自动改名的产物.mp4")
	writeFileSized(t, out, 400)

	pc := models.PostProcessConfig{SizePrune: true, Verify: okPtr(false)}
	m := setupPostProcess(t, pc)
	m.postPruneOutputs(models.QBTorrent{Name: "n"}, src, time.Now().Add(-time.Second), pc, []string{out})

	if _, err := os.Stat(src); err == nil {
		t.Error("显式产物更小时应删除原片")
	}
	if _, err := os.Stat(out); err != nil {
		t.Error("显式产物应保留")
	}
}

// 显式产物更大时保留原片、删掉产物；不存在的产物路径不能拿来动原片
func TestPostPruneOutputs_BiggerOrMissing(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "原片.mov")
	writeFileSized(t, src, 400)
	out := filepath.Join(dir, "产物.mp4")
	writeFileSized(t, out, 1000)

	pc := models.PostProcessConfig{SizePrune: true, Verify: okPtr(false)}
	m := setupPostProcess(t, pc)
	m.postPruneOutputs(models.QBTorrent{Name: "n"}, src, time.Now().Add(-time.Second), pc, []string{out})
	if _, err := os.Stat(src); err != nil {
		t.Error("产物更大时应保留原片")
	}
	if _, err := os.Stat(out); err == nil {
		t.Error("更大的产物应被删除")
	}

	// 只给一个不存在的产物：原片必须原封不动
	src2 := filepath.Join(dir, "原片2.mov")
	writeFileSized(t, src2, 400)
	m.postPruneOutputs(models.QBTorrent{Name: "n2"}, src2, time.Now(), pc, []string{filepath.Join(dir, "不存在.mp4")})
	if _, err := os.Stat(src2); err != nil {
		t.Error("没有可用产物时绝不能动原片")
	}
}

// 显式产物路径可能通过符号链接/规范化路径指回源文件本身（/var ↔ /private/var）。
// 这种「产物」必须被 SameFile 拦下，绝不能进入大小比较。
func TestPostPruneOutputs_IgnoresSourceItself(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "原片.mov")
	writeFileSized(t, src, 400)
	link := filepath.Join(dir, "看起来是产物.mp4")
	if err := os.Symlink(src, link); err != nil {
		t.Fatal(err)
	}

	pc := models.PostProcessConfig{SizePrune: true, Verify: okPtr(false)}
	m := setupPostProcess(t, pc)
	m.postPruneOutputs(models.QBTorrent{Name: "n"}, src, time.Now().Add(-time.Hour), pc, []string{link})

	if _, err := os.Stat(src); err != nil {
		t.Error("源文件不能动")
	}
	if _, err := os.Lstat(link); err != nil {
		t.Error("指向源文件的链接不应被当成产物删除")
	}
}

func TestPostProcessConfigError(t *testing.T) {
	if got := postProcessConfigError(models.PostProcessConfig{}); got == "" {
		t.Error("空配置应报缺少命令")
	}
	if got := postProcessConfigError(models.PostProcessConfig{Command: "true"}); got != "" {
		t.Errorf("命令行模式填了命令应通过，got %q", got)
	}
	if got := postProcessConfigError(models.PostProcessConfig{Mode: models.PostProcessModePermute}); got == "" {
		t.Error("Permute 模式缺少预设应报错")
	}
	if got := postProcessConfigError(models.PostProcessConfig{
		Mode: models.PostProcessModePermute, Permute: models.PermuteConfig{PresetID: "p"},
	}); got != "" {
		t.Errorf("Permute 模式填了预设应通过，got %q", got)
	}
}
