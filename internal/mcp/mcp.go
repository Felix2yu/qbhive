// Package mcp 把「QBHive」的下载任务管理、RSS 订阅、文件命名审计与归档检索暴露为
// MCP 服务，供 AI 客户端做「读状态 → 决策 → 执行」的下载运维流程。
//
// 约定：
//   - 直接复用 qb / rss / filemgr / archive / config 领域层，不在 MCP 层写文件或 SQL；
//   - 默认只读，QBHIVE_MCP_WRITE=1 时才注册写工具（添加/控制/删除任务、RSS 重置、
//     批量重命名与回退）；
//   - 不可逆或批量写操作在工具层强制「先预览、confirm=true 才执行」；
//   - 配置读取（config_get）沿用 Web 的凭据掩码口径；
//   - 鉴权由 web 层的 QBHIVE_TOKEN 中间件统一覆盖 /mcp，与 /api/* 同一道门。
package mcp

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"

	"github.com/Felix2yu/qbhive/internal/archive"
	"github.com/Felix2yu/qbhive/internal/config"
	"github.com/Felix2yu/qbhive/internal/filemgr"
	"github.com/Felix2yu/qbhive/internal/models"
	qb "github.com/Felix2yu/qbhive/internal/qbittorrent"
	"github.com/Felix2yu/qbhive/internal/rss"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// Deps 是 MCP 工具所需的依赖（全部为领域层对象，由 web.Server 注入）。
type Deps struct {
	Config       *config.Manager
	QB           *qb.Client
	TorrentCache *qb.TorrentCache
	RSS          *rss.Engine
	FileMgr      *filemgr.Manager
	Archive      *archive.Store
	EnableWrites bool
	// OnMutate 在任务/文件状态发生变更后回调（web 层用它清列表缓存）。
	OnMutate func()
}

// Result 是工具的文本输出。
type Result struct {
	Text string `json:"text"`
}

// Server 持有依赖与 MCP 服务器实例。
type Server struct {
	d   *Deps
	srv *sdkmcp.Server
}

// WriteEnabled 读取 QBHIVE_MCP_WRITE（1/true/yes/on 视为开启）。
func WriteEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("QBHIVE_MCP_WRITE"))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// New 构造 MCP 服务器并注册工具、资源与提示词。
func New(deps *Deps) *Server {
	s := &Server{
		d: deps,
		srv: sdkmcp.NewServer(&sdkmcp.Implementation{
			Name: "qbhive", Version: "1.0.0",
		}, nil),
	}
	s.registerReadTools()
	if deps.EnableWrites {
		s.registerWriteTools()
	}
	s.registerResources()
	s.registerPrompts()
	return s
}

// HTTPHandler 返回以 Streamable HTTP 暴露的处理器（无状态 + JSON 响应）。
func HTTPHandler(deps *Deps) http.Handler {
	s := New(deps)
	return sdkmcp.NewStreamableHTTPHandler(
		func(*http.Request) *sdkmcp.Server { return s.srv },
		&sdkmcp.StreamableHTTPOptions{
			Stateless:                  true,
			JSONResponse:               true,
			DisableLocalhostProtection: true,
		},
	)
}

func (s *Server) result(v any, err error) (*sdkmcp.CallToolResult, Result, error) {
	if err != nil {
		msg := err.Error()
		return &sdkmcp.CallToolResult{
			Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "操作失败: " + msg}},
			IsError: true,
		}, Result{Text: msg}, nil
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		msg := "序列化结果失败: " + err.Error()
		return &sdkmcp.CallToolResult{
			Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: msg}},
			IsError: true,
		}, Result{Text: msg}, nil
	}
	text := string(b)
	return &sdkmcp.CallToolResult{
		Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: text}},
	}, Result{Text: text}, nil
}

func (s *Server) mutated() {
	if s.d.OnMutate != nil {
		s.d.OnMutate()
	}
}

func boolPtr(v bool) *bool { return &v }

// ---------- 任务列表口径（与 web 层 listTorrents 保持一致） ----------

// stateToFilter 把前端/工具使用的 torrent state 映射为 qB 的 filter 参数。
var stateToFilter = map[string]string{
	"active":      "active",
	"downloading": "downloading",
	"seeding":     "seeding",
	"stoppedUP":   "stopped",
	"stoppedDL":   "stopped",
	"stalledUP":   "stalled_uploading",
	"stalledDL":   "stalled_downloading",
	"completed":   "completed",
	"all":         "all",
}

var stateFilterSets = map[string]map[string]bool{
	"stoppedUP": {"stoppedUP": true},
	"stoppedDL": {"stoppedDL": true},
}

// applyStateFilter 把 qB 的宽 filter 结果收窄到具体 state（stoppedUP/stoppedDL 共用 stopped）。
func applyStateFilter(list []models.QBTorrent, filter string) []models.QBTorrent {
	allowed := stateFilterSets[filter]
	if allowed == nil {
		return list
	}
	out := make([]models.QBTorrent, 0, len(list))
	for _, t := range list {
		if allowed[t.State] {
			out = append(out, t)
		}
	}
	return out
}

const (
	defaultListLimit = 50
	maxListLimit     = 2000
)

// listTorrents 按 filter/sort/reverse 取任务（优先共享快照，回退直连）。
func (s *Server) listTorrents(filter, sortField, reverse string) ([]models.QBTorrent, error) {
	if filter == "" {
		filter = "active"
	}
	qbFilter := stateToFilter[filter]
	if qbFilter == "" {
		qbFilter = filter
	}
	if sortField == "" {
		sortField = "added_on"
	}
	if reverse == "" {
		reverse = "true"
	}
	switch strings.ToLower(reverse) {
	case "1", "yes", "on":
		reverse = "true"
	case "0", "no", "off":
		reverse = "false"
	}
	if s.d.TorrentCache != nil {
		if list, err := s.d.TorrentCache.GetTorrents(qbFilter, sortField, reverse); err == nil {
			return applyStateFilter(list, filter), nil
		}
	}
	if s.d.QB == nil {
		return nil, fmt.Errorf("qBittorrent 客户端未配置")
	}
	list, err := s.d.QB.GetTorrents(qbFilter, sortField, reverse)
	if err != nil {
		return nil, err
	}
	return applyStateFilter(list, filter), nil
}

// statsPayload 返回概览统计：优先共享快照，否则并发拉 5 路（与 web 层口径一致）。
func (s *Server) statsPayload() (map[string]any, error) {
	if s.d.TorrentCache != nil {
		if st, ok := s.d.TorrentCache.Stats(); ok {
			return map[string]any{
				"dlSpeed":          st.DlSpeed,
				"upSpeed":          st.UpSpeed,
				"dlSpeedLimit":     st.DlSpeedLimit,
				"upSpeedLimit":     st.UpSpeedLimit,
				"activeCount":      st.ActiveCount,
				"stoppedUP":        st.StoppedUP,
				"stoppedDL":        st.StoppedDL,
				"downloadingCount": st.DownloadingCount,
				"seedingCount":     st.SeedingCount,
				"stalledCount":     st.StalledCount,
				"erroredCount":     st.ErroredCount,
			}, nil
		}
	}
	if s.d.QB == nil {
		return nil, fmt.Errorf("qBittorrent 客户端未配置")
	}
	var (
		ti          *qb.TransferInfo
		tiErr       error
		activeList  []models.QBTorrent
		stoppedList []models.QBTorrent
		stalledList []models.QBTorrent
		erroredList []models.QBTorrent
	)
	var wg sync.WaitGroup
	wg.Add(5)
	go func() { defer wg.Done(); ti, tiErr = s.d.QB.GetTransferInfo() }()
	go func() { defer wg.Done(); activeList, _ = s.d.QB.GetTorrents("active", "", "") }()
	go func() { defer wg.Done(); stoppedList, _ = s.d.QB.GetTorrents("stopped", "", "") }()
	go func() { defer wg.Done(); stalledList, _ = s.d.QB.GetTorrents("stalled", "", "") }()
	go func() { defer wg.Done(); erroredList, _ = s.d.QB.GetTorrents("errored", "", "") }()
	wg.Wait()
	if tiErr != nil {
		return nil, tiErr
	}
	var stoppedUp, stoppedDl, downloading, seeding, stalledCount, errored int
	for _, t := range stoppedList {
		switch t.State {
		case "stoppedUP":
			stoppedUp++
		case "stoppedDL":
			stoppedDl++
		}
	}
	for _, t := range activeList {
		switch t.State {
		case "downloading", "forcedDL", "metaDL", "forcedMetaDL":
			downloading++
		case "uploading", "forcedUP":
			seeding++
		}
	}
	for _, t := range stalledList {
		switch t.State {
		case "stalledDL", "stalledUP":
			stalledCount++
		}
	}
	for _, t := range erroredList {
		switch t.State {
		case "error", "missingFiles":
			errored++
		}
	}
	return map[string]any{
		"dlSpeed":          ti.DlSpeed,
		"upSpeed":          ti.UpSpeed,
		"dlSpeedLimit":     ti.DlSpeedLimit,
		"upSpeedLimit":     ti.UpSpeedLimit,
		"activeCount":      len(activeList),
		"stoppedUP":        stoppedUp,
		"stoppedDL":        stoppedDl,
		"downloadingCount": downloading,
		"seedingCount":     seeding,
		"stalledCount":     stalledCount,
		"erroredCount":     errored,
	}, nil
}

// archiveLiveTorrents 取当前全量任务，供归档合并视图判定「仍在 qB」。
func (s *Server) archiveLiveTorrents() (list []models.QBTorrent, ready, warming bool) {
	if s.d.TorrentCache != nil {
		if !s.d.TorrentCache.Ready() {
			return nil, false, true
		}
		list, err := s.d.TorrentCache.GetTorrents("all", "", "")
		return list, err == nil, false
	}
	if s.d.QB == nil {
		return nil, false, false
	}
	list, err := s.d.QB.GetTorrents("all", "", "")
	if err != nil {
		return nil, false, false
	}
	return list, true, false
}

// maskedConfig 返回脱敏后的配置副本（与 Web GET /api/config 同口径）。
func maskedConfig(cfg models.AppConfig) models.AppConfig {
	out := cfg
	if out.Qbittorrent.Password != "" {
		out.Qbittorrent.Password = "********"
	}
	if out.Qbittorrent.APIKey != "" {
		out.Qbittorrent.APIKey = "********"
	}
	out.FileManager.AIChannels = append([]models.AIChannel(nil), cfg.FileManager.AIChannels...)
	for i := range out.FileManager.AIChannels {
		if out.FileManager.AIChannels[i].APIKey != "" {
			out.FileManager.AIChannels[i].APIKey = "********"
		}
	}
	if out.FileManager.PostProcess.Permute.Token != "" {
		out.FileManager.PostProcess.Permute.Token = "********"
	}
	return out
}

// compactTorrent 是资源与列表摘要用的精简任务字段（减少上下文占用）。
type compactTorrent struct {
	Hash          string  `json:"hash"`
	Name          string  `json:"name"`
	State         string  `json:"state"`
	Progress      float64 `json:"progress"`
	Size          int64   `json:"size"`
	DownloadSpeed int64   `json:"dlspeed"`
	UploadSpeed   int64   `json:"upspeed"`
	Category      string  `json:"category"`
	Tags          string  `json:"tags"`
	Ratio         float64 `json:"ratio"`
	Seeds         int     `json:"seeds"`
	Peers         int     `json:"peers"`
	Tracker       string  `json:"tracker"`
	SavePath      string  `json:"save_path"`
	AddedOn       int64   `json:"added_on"`
	CompletedOn   int64   `json:"completion_on"`
}

func compact(list []models.QBTorrent) []compactTorrent {
	out := make([]compactTorrent, 0, len(list))
	for _, t := range list {
		out = append(out, compactTorrent{
			Hash: t.Hash, Name: t.Name, State: t.State, Progress: t.Progress, Size: t.Size,
			DownloadSpeed: t.DownloadSpeed, UploadSpeed: t.UploadSpeed, Category: t.Category,
			Tags: t.Tags, Ratio: t.Ratio, Seeds: t.Seeds, Peers: t.Peers, Tracker: t.Tracker,
			SavePath: t.SavePath, AddedOn: t.AddedOn, CompletedOn: t.CompletedOn,
		})
	}
	return out
}

// archiveQuery 组装归档检索条件（与 GET /api/archive 的参数口径一致）。
func archiveQuery(q, category, tag, status, sort, order string, pending bool, from, to int64, offset, limit int) archive.Query {
	return archive.Query{
		Q: q, Category: category, Tag: tag, Status: status, Sort: sort, Order: order,
		Pending: pending, From: from, To: to, Offset: offset, Limit: limit,
	}
}

// rssStatus 返回各订阅源的运行状态。
func (s *Server) rssStatus() ([]rss.FeedStatus, error) {
	if s.d.RSS == nil {
		return nil, fmt.Errorf("RSS 模块未加载")
	}
	return s.d.RSS.Status(), nil
}
