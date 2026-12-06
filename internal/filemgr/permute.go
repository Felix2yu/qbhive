package filemgr

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/Felix2yu/qbhive/internal/logger"
	"github.com/Felix2yu/qbhive/internal/models"
)

// ---- Permute MCP 客户端 ----
//
// Permute 4 自带一个 Streamable HTTP 形式的 MCP 服务（默认 127.0.0.1:43871），
// 这里只用其中三件事：
//
//	list_presets  读取可用预设（设置页「读取预设」与转码前校验）
//	convert       提交一个转码任务并最多等待 wait_seconds 秒
//	get_job       任务还没完成时继续轮询，直到 outputs 落盘
//
// 不引入第三方 MCP SDK：协议面很小（initialize + tools/call），自己发 JSON-RPC
// 反而便于控制超时与错误提示，也不会把一整套依赖带进一个只在本机跑的集成里。

const (
	// permuteMCPTimeout 单次 initialize / list_presets 的 HTTP 超时。
	// convert / get_job 由外层 context（总预算）控制，不在这里限死。
	permuteMCPTimeout = 20 * time.Second
	// permuteWaitSeconds 每次 convert/get_job 最多让 Permute 等多久（协议上限 300）。
	// 取 60 秒：既不会频繁空转，也能在总预算到点时及时收手。
	permuteWaitSeconds = 60
	// permuteProtocolVersion 与实测可用的 Permute 4.1.x 对齐
	permuteProtocolVersion = "2024-11-05"
)

// PermutePreset list_presets 返回的预设（只保留界面需要的字段）
type PermutePreset struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	FileExtension string   `json:"file_extension"`
	OutputType    string   `json:"output_type"`
	InputTypes    []string `json:"input_types"`
}

// permuteHTTPTransport 全局复用一个直连 transport：Permute 跑在本机，必须绕开
// HTTP_PROXY（否则 127.0.0.1 也可能被代理出去）；同时避免每次转码都新建连接池
// 留下空闲 fd。响应通常是 Connection: close，池化本身只是兜底。
var permuteHTTPTransport = &http.Transport{
	Proxy:           nil,
	MaxIdleConns:    4,
	IdleConnTimeout: 90 * time.Second,
}

// mcpClient 一个最小 MCP Streamable HTTP 客户端（一次转码任务用一个实例）
type mcpClient struct {
	url         string
	token       string
	httpClient  *http.Client
	sessionID   string
	nextID      int64
	initialized bool
}

func newMCPClient(rawURL, token string) *mcpClient {
	url := strings.TrimSpace(rawURL)
	if url == "" {
		url = models.DefaultPermuteMCPURL
	}
	return &mcpClient{
		url:   url,
		token: strings.TrimSpace(token),
		// 10 分钟只是兜底：单次 convert/get_job 最多 wait 60 秒，正常远用不到；
		// 但请求必须有上限，否则 Permute 卡住时会一直占着全局转码闸门。
		httpClient: &http.Client{Transport: permuteHTTPTransport, Timeout: 10 * time.Minute},
	}
}

type mcpRPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

type mcpRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *mcpRPCError    `json:"error,omitempty"`
}

type mcpToolResult struct {
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	StructuredContent json.RawMessage `json:"structuredContent,omitempty"`
	IsError           bool            `json:"isError,omitempty"`
}

// mcpToolError Permute 在工具失败时返回的结构：message 描述问题，hint 告诉用户
// 需要去 Permute 里做什么（例如未配置 FFmpeg 二进制）。hint 要原样带给用户。
type mcpToolError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Hint    string `json:"hint"`
}

func (e *mcpToolError) Error() string {
	msg := e.Message
	if msg == "" {
		msg = e.Code
	}
	if e.Hint != "" {
		msg += "（" + e.Hint + "）"
	}
	return msg
}

func (r *mcpToolResult) text() string {
	var b strings.Builder
	for _, c := range r.Content {
		if c.Type == "" || c.Type == "text" {
			b.WriteString(c.Text)
		}
	}
	return strings.TrimSpace(b.String())
}

// decodeStructured 优先解析 structuredContent，缺失时退回 text 里的同一份 JSON
func (r *mcpToolResult) decodeStructured(v any) error {
	raw := r.StructuredContent
	if len(raw) == 0 || string(raw) == "null" {
		raw = json.RawMessage(r.text())
	}
	if len(raw) == 0 {
		return fmt.Errorf("MCP 响应缺少结构化内容")
	}
	return json.Unmarshal(raw, v)
}

// toolError 把 isError / structuredContent.error 统一成可读错误
func (r *mcpToolResult) toolError() error {
	raw := r.StructuredContent
	if len(raw) == 0 {
		raw = json.RawMessage(r.text())
	}
	if len(raw) > 0 {
		var payload struct {
			Error *mcpToolError `json:"error"`
		}
		if json.Unmarshal(raw, &payload) == nil && payload.Error != nil {
			return payload.Error
		}
	}
	if text := r.text(); text != "" {
		return fmt.Errorf("%s", text)
	}
	return fmt.Errorf("Permute MCP 工具调用失败")
}

func (c *mcpClient) newID() int64 {
	c.nextID++
	return c.nextID
}

// post 发起一次 JSON-RPC 请求，返回解析后的响应与响应头。
// notify=true 时不带 id、不等待响应（initialized 通知用）。
func (c *mcpClient) post(ctx context.Context, method string, params any, notify bool) (*mcpRPCResponse, http.Header, error) {
	payload := map[string]any{"jsonrpc": "2.0", "method": method}
	if params != nil {
		payload["params"] = params
	}
	if !notify {
		payload["id"] = c.newID()
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	if c.sessionID != "" {
		req.Header.Set("Mcp-Session-Id", c.sessionID)
	}
	if c.initialized {
		req.Header.Set("MCP-Protocol-Version", permuteProtocolVersion)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("连接 Permute MCP 失败：%w", err)
	}
	defer resp.Body.Close()
	if session := resp.Header.Get("Mcp-Session-Id"); session != "" {
		c.sessionID = session
	}
	if notify {
		// 通知没有响应体；HTTP 状态不是 2xx 也只在调用方需要时关心
		_, _ = io.Copy(io.Discard, resp.Body)
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, resp.Header, fmt.Errorf("MCP 通知返回 HTTP %d", resp.StatusCode)
		}
		return nil, resp.Header, nil
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, resp.Header, fmt.Errorf("读取 Permute MCP 响应失败：%w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// 认证失败等场景常常直接回 401 + 空/纯文本，带上状态码比只报 EOF 好排查
		msg := strings.TrimSpace(string(data))
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		return nil, resp.Header, fmt.Errorf("Permute MCP 返回 HTTP %d：%s", resp.StatusCode, msg)
	}
	rpc, err := decodeMCPResponse(resp.Header.Get("Content-Type"), data)
	if err != nil {
		return nil, resp.Header, err
	}
	if rpc.Error != nil {
		return nil, resp.Header, fmt.Errorf("Permute MCP 错误 %d：%s", rpc.Error.Code, rpc.Error.Message)
	}
	return rpc, resp.Header, nil
}

// decodeMCPResponse 兼容两种传输形态：普通 application/json，以及
// text/event-stream（只取带 result/error 的 data 事件）。
func decodeMCPResponse(contentType string, data []byte) (*mcpRPCResponse, error) {
	if strings.Contains(strings.ToLower(contentType), "text/event-stream") {
		var out *mcpRPCResponse
		for _, line := range strings.Split(string(data), "\n") {
			line = strings.TrimRight(line, "\r")
			if !strings.HasPrefix(line, "data:") {
				continue
			}
			raw := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if raw == "" || raw == "[DONE]" {
				continue
			}
			var rpc mcpRPCResponse
			if json.Unmarshal([]byte(raw), &rpc) != nil {
				continue
			}
			if len(rpc.Result) > 0 || rpc.Error != nil {
				out = &rpc
			}
		}
		if out == nil {
			return nil, fmt.Errorf("Permute MCP 事件流里没有 JSON-RPC 响应")
		}
		return out, nil
	}
	var rpc mcpRPCResponse
	if err := json.Unmarshal(data, &rpc); err != nil {
		return nil, fmt.Errorf("解析 Permute MCP 响应失败：%w", err)
	}
	return &rpc, nil
}

// initialize 完成 MCP 握手。同一个客户端只做一次。
func (c *mcpClient) initialize(ctx context.Context) error {
	if c.initialized {
		return nil
	}
	params := map[string]any{
		"protocolVersion": permuteProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "qbhive", "version": "1.0"},
	}
	if _, _, err := c.post(ctx, "initialize", params, false); err != nil {
		return err
	}
	c.initialized = true
	// initialized 是规范要求的通知，失败不影响后续 tools/call（Permute 实测不强制）
	notifyCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, _, _ = c.post(notifyCtx, "notifications/initialized", nil, true)
	return nil
}

// callTool 调用一个 MCP 工具，并把工具级 isError 转成 error。
func (c *mcpClient) callTool(ctx context.Context, name string, args any) (*mcpToolResult, error) {
	if err := c.initialize(ctx); err != nil {
		return nil, err
	}
	rpc, _, err := c.post(ctx, "tools/call", map[string]any{
		"name":      name,
		"arguments": args,
	}, false)
	if err != nil {
		return nil, err
	}
	var result mcpToolResult
	if len(rpc.Result) == 0 {
		return nil, fmt.Errorf("Permute MCP 工具 %s 没有返回结果", name)
	}
	if err := json.Unmarshal(rpc.Result, &result); err != nil {
		return nil, fmt.Errorf("解析 Permute MCP 工具 %s 结果失败：%w", name, err)
	}
	if result.IsError {
		return nil, result.toolError()
	}
	return &result, nil
}

// permuteJob convert / get_job 返回的任务结构（只声明用得到的字段）
type permuteJob struct {
	JobID   string           `json:"job_id"`
	State   string           `json:"state"`
	Outputs []string         `json:"outputs"`
	Files   []permuteJobFile `json:"files"`
	Error   json.RawMessage  `json:"error,omitempty"`
}

type permuteJobFile struct {
	FileID     string  `json:"file_id"`
	Path       string  `json:"path"`
	OutputPath string  `json:"output_path"`
	State      string  `json:"state"`
	Status     string  `json:"status"`
	Progress   float64 `json:"progress"`
}

// outputPaths 汇总产物路径：outputs 是权威来源，缺失时退回各文件的 output_path
func (j *permuteJob) outputPaths() []string {
	seen := make(map[string]bool)
	out := make([]string, 0, len(j.Outputs))
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" || seen[p] {
			return
		}
		seen[p] = true
		out = append(out, p)
	}
	for _, p := range j.Outputs {
		add(p)
	}
	for _, f := range j.Files {
		add(f.OutputPath)
	}
	return out
}

func (j *permuteJob) jobError() string {
	if len(j.Error) > 0 && string(j.Error) != "null" {
		var e mcpToolError
		if json.Unmarshal(j.Error, &e) == nil && (e.Message != "" || e.Code != "") {
			return e.Error()
		}
		var s string
		if json.Unmarshal(j.Error, &s) == nil && strings.TrimSpace(s) != "" {
			return s
		}
		return string(j.Error)
	}
	var details []string
	for _, f := range j.Files {
		switch strings.ToLower(f.State) {
		case "failed", "error", "cancelled", "canceled":
			msg := strings.TrimSpace(f.Status)
			if msg == "" {
				msg = f.State
			}
			if f.Path != "" {
				msg = filepath.Base(f.Path) + "：" + msg
			}
			details = append(details, msg)
		}
	}
	return strings.Join(details, "；")
}

func permuteJobFailed(state string) bool {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "failed", "error", "cancelled", "canceled", "stopped":
		return true
	}
	return false
}

func permuteJobRunning(state string) bool {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "completed", "complete", "done", "finished", "":
		return false
	}
	return true
}

// permuteDestination 产物输出目录：配置为空时与原片同目录，由 Permute 自己挑
// 不冲突的文件名（它绝不覆盖原片，返回的 outputs 才是真实路径）。
func permuteDestination(file string, pc models.PostProcessConfig) string {
	if d := strings.TrimSpace(pc.Permute.DestinationFolder); d != "" {
		return d
	}
	return filepath.Dir(file)
}

// permuteCustomizations 把配置里的可选调整转成 convert 的 customizations 参数。
// 只传非零项：Permute 的预设并不都支持全部调整，传未设置的字段会被判为不支持。
func permuteCustomizations(pc models.PostProcessConfig) map[string]any {
	out := make(map[string]any)
	if pc.Permute.ScalingPercentage > 0 {
		out["scaling"] = map[string]any{
			"type":       "percentage",
			"percentage": pc.Permute.ScalingPercentage,
		}
	}
	if pc.Permute.Bitrate > 0 {
		out["bitrate"] = pc.Permute.Bitrate
	}
	if pc.Permute.AudioBitrate > 0 {
		out["audio_bitrate"] = pc.Permute.AudioBitrate
	}
	return out
}

func permuteWaitFor(ctx context.Context, ceiling int) int {
	wait := ceiling
	if deadline, ok := ctx.Deadline(); ok {
		remain := time.Until(deadline)
		if remain <= 0 {
			return 0
		}
		// 留 1 秒给网络往返，避免刚好卡在 deadline 上
		if remain < time.Duration(wait+1)*time.Second {
			wait = int(remain.Seconds())
		}
	}
	if wait < 1 {
		wait = 1
	}
	if wait > 300 {
		wait = 300
	}
	return wait
}

// permuteSubmittedError convert 已经创建任务、但后续查询/解析失败。
// 此时再重试会为同一个文件再排一个转码任务，产生重复产物；转码流程遇到它
// 必须直接放弃。错误里带上 job_id，用户可以去 Permute 队列里查那个任务。
type permuteSubmittedError struct {
	jobID string
	err   error
}

func (e *permuteSubmittedError) Error() string {
	if e.jobID != "" {
		return fmt.Sprintf("Permute 任务 %s 已提交但查询失败：%v（为避免重复转码不再重试，可在 Permute 中查看该任务）", e.jobID, e.err)
	}
	return fmt.Sprintf("Permute 任务已提交但查询失败：%v（为避免重复转码不再重试）", e.err)
}

func (e *permuteSubmittedError) Unwrap() error { return e.err }

// convertFile 提交一个文件给 Permute 并轮询到完成，返回真实产物路径。
// ctx 的 deadline 是整体预算（pc.Timeout 换算而来），0 表示不限。
func (c *mcpClient) convertFile(ctx context.Context, file, jobName string, pc models.PostProcessConfig) ([]string, error) {
	if strings.TrimSpace(pc.Permute.PresetID) == "" {
		return nil, fmt.Errorf("未配置 Permute 预设 ID")
	}
	wait := permuteWaitFor(ctx, permuteWaitSeconds)
	if wait <= 0 {
		return nil, context.DeadlineExceeded
	}
	args := map[string]any{
		"paths":              []string{file},
		"preset_id":          pc.Permute.PresetID,
		"destination_folder": permuteDestination(file, pc),
		"name":               jobName,
		"wait_seconds":       wait,
	}
	if custom := permuteCustomizations(pc); len(custom) > 0 {
		args["customizations"] = custom
	}
	res, err := c.callTool(ctx, "convert", args)
	if err != nil {
		return nil, err
	}
	var job permuteJob
	if err := res.decodeStructured(&job); err != nil {
		return nil, fmt.Errorf("解析 Permute convert 响应失败：%w", err)
	}

	for {
		if permuteJobFailed(job.State) {
			if detail := job.jobError(); detail != "" {
				return nil, fmt.Errorf("Permute 转码失败（%s）：%s", job.State, detail)
			}
			return nil, fmt.Errorf("Permute 转码失败（%s）", job.State)
		}
		outputs := job.outputPaths()
		if len(outputs) > 0 && !permuteJobRunning(job.State) {
			return outputs, nil
		}
		if strings.EqualFold(strings.TrimSpace(job.State), "completed") {
			if detail := job.jobError(); detail != "" {
				return nil, fmt.Errorf("Permute 任务已完成但没有返回产物路径：%s", detail)
			}
			return nil, fmt.Errorf("Permute 任务已完成但没有返回产物路径")
		}
		if strings.TrimSpace(job.JobID) == "" {
			return nil, fmt.Errorf("Permute 未返回任务 ID，无法继续轮询")
		}
		wait := permuteWaitFor(ctx, permuteWaitSeconds)
		if wait <= 0 {
			return nil, &permuteSubmittedError{jobID: job.JobID, err: context.DeadlineExceeded}
		}
		jobID := job.JobID
		res, err = c.callTool(ctx, "get_job", map[string]any{
			"job_id":       jobID,
			"wait_seconds": wait,
		})
		if err != nil {
			return nil, &permuteSubmittedError{jobID: jobID, err: err}
		}
		job = permuteJob{}
		if err := res.decodeStructured(&job); err != nil {
			return nil, &permuteSubmittedError{jobID: jobID, err: fmt.Errorf("解析 Permute get_job 响应失败：%w", err)}
		}
	}
}

// ListPermutePresets 读取 Permute 的预设列表，供设置页选择。
// 同时充当「测试连接」：连不上、令牌不对、Permute 未启动都会在这里报错。
// 实测 Permute 4.x 会忽略 media_type，索性不传，由界面按 output_type 标注
// 视频/音频/图片——白名单本身也不限视频，用户可能想转音频。
func (m *Manager) ListPermutePresets(rawURL, token string) ([]PermutePreset, error) {
	ctx, cancel := context.WithTimeout(context.Background(), permuteMCPTimeout)
	defer cancel()
	c := newMCPClient(rawURL, token)
	res, err := c.callTool(ctx, "list_presets", map[string]any{})
	if err != nil {
		return nil, err
	}
	var out struct {
		Presets []PermutePreset `json:"presets"`
	}
	if err := res.decodeStructured(&out); err != nil {
		return nil, fmt.Errorf("解析 Permute 预设列表失败：%w", err)
	}
	return out.Presets, nil
}

// runPermuteProcess 后台执行一次 Permute 转码。重试语义与命令行模式一致：
// 失败后退避再试，总预算由 pc.Timeout 控制；成功那一次才触发大小清理。
func (m *Manager) runPermuteProcess(t models.QBTorrent, file string, pc models.PostProcessConfig) {
	var deadline time.Time
	if pc.Timeout > 0 {
		deadline = time.Now().Add(time.Duration(pc.Timeout) * time.Second)
	}
	var lastErr error
	for attempt := 1; attempt <= postMaxAttempts; attempt++ {
		var ctx context.Context
		var cancel context.CancelFunc
		if deadline.IsZero() {
			ctx, cancel = context.Background(), func() {}
		} else {
			left := time.Until(deadline)
			if left <= 0 {
				logger.Warn.Printf("后处理 [%s] 超过总超时 %ds，第 %d 次尝试跳过", t.Name, pc.Timeout, attempt)
				break
			}
			ctx, cancel = context.WithTimeout(context.Background(), left)
		}
		started := time.Now()
		c := newMCPClient(pc.Permute.MCPURL, pc.Permute.Token)
		outputs, err := c.convertFile(ctx, file, fmt.Sprintf("QBHive: %s", t.Name), pc)
		cancel()
		if err == nil {
			logger.Info.Printf("后处理 [%s] Permute 转码完成，用时 %s，产物：%s",
				t.Name, time.Since(started).Round(time.Second), strings.Join(outputs, ", "))
			if pc.SizePrune {
				m.postPruneOutputs(t, file, started, pc, outputs)
			}
			return
		}
		lastErr = err
		logger.Warn.Printf("后处理 [%s] 第 %d/%d 次 Permute 转码失败：%v", t.Name, attempt, postMaxAttempts, err)
		// 任务已经在 Permute 队列里（或总预算已用尽）时再提交一次只会得到
		// 第二个重复任务，因此直接放弃；真正没提交成功的错误才值得重试。
		var submitted *permuteSubmittedError
		if errors.As(err, &submitted) ||
			errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			logger.Warn.Printf("后处理 [%s] Permute 任务已提交或总预算用尽，不为同一文件重复提交", t.Name)
			break
		}
		if attempt < postMaxAttempts {
			wait := postRetryDelay * time.Duration(attempt)
			if !deadline.IsZero() {
				if left := time.Until(deadline); left > 0 && wait > left {
					wait = left
				}
			}
			if wait > 0 {
				time.Sleep(wait)
			}
		}
	}
	logger.Warn.Printf("后处理 [%s] %s Permute 转码未完成，放弃：%v", t.Name, file, lastErr)
}
