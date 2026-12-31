package web

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Felix2yu/qbhive/internal/archive"
	"github.com/Felix2yu/qbhive/internal/categorizer"
	"github.com/Felix2yu/qbhive/internal/config"
	"github.com/Felix2yu/qbhive/internal/filemgr"
	"github.com/Felix2yu/qbhive/internal/limiter"
	"github.com/Felix2yu/qbhive/internal/logger"
	qbhivemcp "github.com/Felix2yu/qbhive/internal/mcp"
	"github.com/Felix2yu/qbhive/internal/models"
	"github.com/Felix2yu/qbhive/internal/notifier"
	qb "github.com/Felix2yu/qbhive/internal/qbittorrent"
	"github.com/Felix2yu/qbhive/internal/rss"
	"github.com/Felix2yu/qbhive/internal/scheduler"
	"github.com/Felix2yu/qbhive/internal/stalled"

	"github.com/gin-contrib/static"
	"github.com/gin-gonic/gin"
)

type Server struct {
	cfg       *config.Manager
	qbClient  *qb.Client
	limiter   *limiter.Limiter
	rssEngine *rss.Engine
	notifier  *notifier.Notifier
	scheduler *scheduler.Scheduler
	fileMgr   *filemgr.Manager
	httpSrv   *http.Server

	// 鉴权 token（从环境变量 QBHIVE_TOKEN 读取；空则不鉴权，向后兼容）
	authToken string

	// torrents 缓存：key = "filter|sort|reverse"，value = cachedResult
	tcacheMu sync.Mutex
	tcache   map[string]*cacheEntry

	// stats 缓存（概览用，刷新频率更高）
	scacheMu sync.Mutex
	scache   *cacheEntry

	// 共享任务快照：由 qbittorrent.TorrentCache 常驻增量维护。
	// nil 或未就绪时回退到上面的直连缓存路径（启动首秒、qB 尚未全量同步）。
	torrentCache *qb.TorrentCache

	// 自动分类引擎，仅用于设置页的试算接口（可选）
	categorizer *categorizer.Manager

	// 留存账本与移除扫描器（可选；未注入时归档接口返回「未加载」）
	archiveStore *archive.Store
	remover      *archive.Remover

	// 停滞回收引擎，仅用于试算/审计/手动扫描接口（可选）
	stalled *stalled.Manager
}

// SetStalled 注入停滞回收引擎（可选；nil 时相关接口返回「未加载」）。
func (s *Server) SetStalled(m *stalled.Manager) { s.stalled = m }

// SetTorrentCache 注入共享任务快照（装配层调用一次）。
func (s *Server) SetTorrentCache(c *qb.TorrentCache) { s.torrentCache = c }

// SetCategorizer 注入自动分类引擎（可选；nil 时试算接口返回「未启用」）。
func (s *Server) SetCategorizer(c *categorizer.Manager) { s.categorizer = c }

// SetArchive 注入留存账本与移除扫描器（装配层调用一次）。
func (s *Server) SetArchive(store *archive.Store, ret *archive.Remover) {
	s.archiveStore = store
	s.remover = ret
}

type cacheEntry struct {
	data      interface{}
	expiresAt time.Time
}

const (
	torrentCacheTTL = 5 * time.Second
	statsCacheTTL   = 3 * time.Second
	defaultLimit    = 500
	maxLimit        = 2000
)

// qBittorrent 5.x 的 filter 参数值（torrentscontroller.cpp parseTorrentStatus）：
// all, downloading, seeding, completed, stopped, running, active, inactive,
// stalled, stalled_uploading, stalled_downloading, checking, moving, errored
// （4.x 的 paused 在 5.x 已移除，传入会被静默忽略并返回全部）
//
// 前端用 torrent 的 state 值（如 stoppedUP、stoppedDL、stalledUP）作为 filter，
// 这里把 state 值映射到 qB 的 filter 参数；拉回后再按 state 二次过滤，
// 因为 stoppedUP / stoppedDL 共用 "stopped" filter，stalled 类同理。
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

// 需要按 state 二次过滤的前端 filter（因为一个 filter 参数可能返回多个 state 值）
var needsStateFilter = map[string]bool{
	"stoppedUP": true,
	"stoppedDL": true,
}

// stateFilterSets 定义每个前端 filter 对应的 state 集合
var stateFilterSets = map[string]map[string]bool{
	"stoppedUP": {"stoppedUP": true},
	"stoppedDL": {"stoppedDL": true},
}

func New(cfg *config.Manager, qbClient *qb.Client, lim *limiter.Limiter, rssEngine *rss.Engine, not *notifier.Notifier, sch *scheduler.Scheduler, fm *filemgr.Manager) *Server {
	token := strings.TrimSpace(os.Getenv("QBHIVE_TOKEN"))
	if token != "" {
		fmt.Println("[qbhive] Web auth enabled (QBHIVE_TOKEN set); UI will require login")
	}
	return &Server{
		cfg:       cfg,
		qbClient:  qbClient,
		limiter:   lim,
		rssEngine: rssEngine,
		notifier:  not,
		scheduler: sch,
		fileMgr:   fm,
		authToken: token,
		// tcache 必须显式初始化：Go 的 nil map 读安全但写会 panic，
		// listTorrents 每次缓存 miss 后写缓存，未初始化会导致 500 空响应
		tcache: make(map[string]*cacheEntry),
	}
}

// publicAssets 是无需鉴权即可访问的静态资源：查询路径 → 是否放行。
//
// 只收图标与 PWA 清单——它们不含任何业务数据，也不泄露配置；
// 目的是让未登录状态下浏览器标签页、iOS「添加到主屏」、PWA 安装仍能取到图标。
// 页面、样式、脚本一律不放行（否则整个前端就绕过了鉴权）。
var publicAssets = map[string]bool{
	"/favicon.ico":           true,
	"/favicon.svg":           true,
	"/icon.svg":              true,
	"/apple-touch-icon.png":  true,
	"/icon-192.png":          true,
	"/icon-512.png":          true,
	"/icon-maskable-192.png": true,
	"/icon-maskable-512.png": true,
	"/manifest.json":         true,
}

// authMiddleware 根据 QBHIVE_TOKEN 校验请求。
// 支持三种方式：Authorization: Bearer <token>、Cookie: qbhive_token=<token>、?token=<token>
func (s *Server) authMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if s.authToken == "" {
			c.Next()
			return
		}
		// /healthz /api/ping /api/login /api/logout /api/auth/status 放行
		p := c.Request.URL.Path
		if p == "/healthz" || p == "/api/ping" || p == "/api/login" || p == "/api/logout" || p == "/api/auth/status" {
			c.Next()
			return
		}
		// 图标类静态资源放行（见 publicAssets 注释）
		if publicAssets[p] {
			c.Next()
			return
		}
		var provided string
		if h := c.GetHeader("Authorization"); h != "" {
			provided = strings.TrimPrefix(h, "Bearer ")
		}
		if provided == "" {
			if cookie, err := c.Cookie("qbhive_token"); err == nil {
				provided = cookie
			}
		}
		if provided == "" {
			provided = c.Query("token")
		}
		if provided != s.authToken {
			c.AbortWithStatusJSON(http.StatusUnauthorized, models.APIResponse{
				Success: false, Message: "unauthorized", Data: map[string]bool{"auth": true},
			})
			return
		}
		c.Next()
	}
}

func (s *Server) Start(webRoot string) error {
	r := gin.Default()
	// 缺 Cache-Control 时浏览器按 Last-Modified 启发式缓存，部署后普通刷新仍复用旧前端文件；no-cache 强制每次回源校验，未变更走 304
	r.Use(func(c *gin.Context) {
		c.Header("Cache-Control", "no-cache")
		c.Next()
	})
	r.Use(s.authMiddleware())

	// MCP（Streamable HTTP，无状态 JSON 响应）；鉴权沿用上面的 authMiddleware
	r.Any("/mcp", gin.WrapH(qbhivemcp.HTTPHandler(&qbhivemcp.Deps{
		Config:       s.cfg,
		QB:           s.qbClient,
		TorrentCache: s.torrentCache,
		RSS:          s.rssEngine,
		FileMgr:      s.fileMgr,
		Archive:      s.archiveStore,
		EnableWrites: qbhivemcp.WriteEnabled(),
		OnMutate:     s.invalidateTorrentCache,
	})))

	// /healthz 是跨仓库统一探活入口（见 .github/docs/api-contract.md）；/api/ping 保留为别名。
	r.GET("/healthz", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	})

	api := r.Group("/api")
	{
		api.GET("/ping", func(c *gin.Context) {
			c.JSON(200, models.APIResponse{Success: true, Message: "pong"})
		})

		api.POST("/login", s.login)
		api.POST("/logout", s.logout)
		api.GET("/auth/status", func(c *gin.Context) {
			c.JSON(200, models.APIResponse{
				Success: true,
				Data:    map[string]bool{"auth_required": s.authToken != ""},
			})
		})

		api.GET("/config", s.getConfig)
		api.POST("/config", s.saveConfig)
		api.POST("/test-qb", s.testQB)

		api.GET("/torrents", s.listTorrents)
		api.GET("/debug/qb-raw", s.debugQBRaw)
		api.GET("/torrents/stats", s.torrentsStats)
		api.POST("/torrents/add", s.addTorrent)
		api.GET("/torrents/:hash/limit", s.getTorrentLimit)
		api.POST("/torrents/:hash/limit", s.setTorrentLimit)
		// 任务控制（暂停/恢复/校验、改分类标签、删除）——移动端应急操作入口
		api.POST("/torrents/:hash/action", s.torrentAction)
		api.POST("/torrents/:hash/meta", s.torrentSetMeta)
		api.DELETE("/torrents/:hash", s.torrentDelete)

		api.GET("/rss/status", s.rssStatus)
		api.POST("/rss/reset", s.rssReset)
		api.POST("/rss/force", s.forceRSS)

		api.POST("/notify/test", s.testNotify)

		// 运行日志：读 logger 内存环形缓冲，不落盘、不重启即失效
		api.GET("/logs", s.logs)

		// 文件管理：重命名审计日志与回退、批量重命名（模板）、下载完成后处理
		api.GET("/filemgr/audit", s.filemgrAudit)
		api.POST("/filemgr/audit/rollback", s.filemgrRollback)
		api.POST("/filemgr/batch/preview", s.filemgrBatchPreview)
		api.POST("/filemgr/batch/apply", s.filemgrBatchApply)
		api.POST("/filemgr/postprocess/test", s.postProcessTest)
		api.POST("/filemgr/permute/presets", s.postProcessPermutePresets)

		// 自动分类：试算（只读，不写 qB、不落状态）
		api.POST("/category/preview", s.categoryPreview)

		// 停滞回收：试算（只读）、手动扫一轮、审计记录
		api.POST("/stalled/preview", s.stalledPreview)
		api.POST("/stalled/scan", s.stalledScan)
		api.GET("/stalled/audit", s.stalledAudit)

		// 归档：移除后的任务元数据检索、手动移除、以及「我确实想重下」的逃生口
		api.GET("/archive", s.archiveSearch)
		api.POST("/archive/remove", s.archiveRemove)
		api.DELETE("/archive/:hash", s.archiveDelete)
	}

	if webRoot != "" {
		// /sw.js 注入静态内容指纹（构建期占位符替换的等价实现）；manifest 需显式 MIME。
		r.GET("/sw.js", handleServiceWorker(webRoot))
		r.GET("/manifest.json", handleManifest(webRoot))
		r.Use(static.Serve("/", static.LocalFile(webRoot, true)))
	}

	s.httpSrv = &http.Server{
		Addr:    s.cfg.Get().Server.Listen,
		Handler: r,
	}
	return s.httpSrv.ListenAndServe()
}

func (s *Server) Shutdown() error {
	if s.httpSrv != nil {
		return s.httpSrv.Shutdown(context.Background())
	}
	return nil
}

func (s *Server) login(c *gin.Context) {
	if s.authToken == "" {
		c.JSON(200, models.APIResponse{Success: true, Message: "auth disabled"})
		return
	}
	var body struct {
		Token string `json:"token"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(400, models.APIResponse{Success: false, Message: err.Error()})
		return
	}
	if body.Token != s.authToken {
		c.JSON(401, models.APIResponse{Success: false, Message: "invalid token"})
		return
	}
	c.SetCookie("qbhive_token", s.authToken, 7*24*60*60, "/", "", false, false)
	c.JSON(200, models.APIResponse{Success: true})
}

func (s *Server) logout(c *gin.Context) {
	c.SetCookie("qbhive_token", "", -1, "/", "", false, false)
	c.JSON(200, models.APIResponse{Success: true})
}

func (s *Server) getConfig(c *gin.Context) {
	cfg := s.cfg.Get()
	if cfg.Qbittorrent.Password != "" {
		cfg.Qbittorrent.Password = "********"
	}
	if cfg.Qbittorrent.APIKey != "" {
		cfg.Qbittorrent.APIKey = "********"
	}
	// AI 通道 APIKey 与 qB 凭据同一套掩码逻辑
	for i := range cfg.FileManager.AIChannels {
		if cfg.FileManager.AIChannels[i].APIKey != "" {
			cfg.FileManager.AIChannels[i].APIKey = "********"
		}
	}
	// Permute MCP 的 Bearer 令牌同样是凭据，前端只显示掩码；保存时按掩码/空值回退
	if cfg.FileManager.PostProcess.Permute.Token != "" {
		cfg.FileManager.PostProcess.Permute.Token = "********"
	}
	// AppriseURLs 不做掩码：掩码容易导致"用户改了又丢 / 没改又被固化"的各种状态不一致问题。
	// 密码/APIKey 掩码是因为输入敏感、输错了要改回来；Apprise URL 是复制粘贴用的，
	// 用户需要看到完整值来维护（换 Token、改路径等），掩码反而有害无益。
	// 后端 saveConfig 里对 AppriseURLs 也不再需要特殊处理，和其他字段一样走普通覆盖。
	c.JSON(200, models.APIResponse{Success: true, Data: cfg})
}

func validateConfig(in *models.AppConfig) string {
	// URL 格式（qB 连接目标）
	if strings.TrimSpace(in.Qbittorrent.URL) != "" {
		if !(strings.HasPrefix(in.Qbittorrent.URL, "http://") || strings.HasPrefix(in.Qbittorrent.URL, "https://")) {
			return "qBittorrent URL 必须以 http:// 或 https:// 开头"
		}
	}
	// 代理配置：mode 限定枚举；manual 或「填了 URL」时须是受支持的代理地址
	switch in.Proxy.Mode {
	case "", "system", "off", "manual":
	default:
		return "代理模式只能是 跟随系统 / 关闭 / 手动"
	}
	if proxyURL := strings.TrimSpace(in.Proxy.URL); proxyURL != "" {
		u, err := url.Parse(proxyURL)
		if err != nil {
			return "代理地址无法解析：" + proxyURL
		}
		switch strings.ToLower(u.Scheme) {
		case "http", "https", "socks5", "socks5h":
		default:
			return "代理地址协议仅支持 http/https/socks5/socks5h：" + proxyURL
		}
		if u.Host == "" {
			return "代理地址缺少主机/端口：" + proxyURL
		}
	}
	// 间隔字段 >= 1
	if in.RSS.Interval < 1 && in.RSS.Enabled {
		return "RSS 刷新间隔必须 ≥ 1 分钟"
	}
	if in.Limiter.Interval < 1 && in.Limiter.Enabled {
		return "限速器刷新间隔必须 ≥ 1 秒"
	}
	if in.FileManager.ScanInterval < 1 && in.FileManager.Enabled {
		return "文件管理扫描间隔必须 ≥ 1 秒"
	}
	// Apprise URL 协议前缀
	for _, u := range in.Notifier.AppriseURLs {
		if strings.TrimSpace(u) == "" {
			continue
		}
		if !strings.Contains(u, "://") {
			return fmt.Sprintf("Apprise URL 缺少协议前缀: %s", u)
		}
	}
	// 通知字段：key 必须来自 models.NotifyFields；空列表合法（= 全部发送）
	if len(in.Notifier.Fields) > 0 {
		allowed := make(map[string]bool, len(models.NotifyFields))
		for _, f := range models.NotifyFields {
			allowed[f.Key] = true
		}
		for _, k := range in.Notifier.Fields {
			if !allowed[k] {
				return fmt.Sprintf("未知的通知字段: %s", k)
			}
		}
	}
	// RSS 规则正则编译（仅 regex 模式校验）
	for _, feed := range in.RSS.Feeds {
		if strings.TrimSpace(feed.URL) != "" && !strings.HasPrefix(feed.URL, "http") {
			return fmt.Sprintf("RSS 订阅源 URL 必须以 http 开头: %s", feed.Name)
		}
		for _, rule := range feed.Rules {
			if rule.Mode == "regex" {
				if strings.TrimSpace(rule.Include) != "" {
					if _, err := regexp.Compile(rule.Include); err != nil {
						return fmt.Sprintf("订阅源 %s / 规则 %s 的 include 正则无效: %v", feed.Name, rule.Name, err)
					}
				}
				if strings.TrimSpace(rule.Exclude) != "" {
					if _, err := regexp.Compile(rule.Exclude); err != nil {
						return fmt.Sprintf("订阅源 %s / 规则 %s 的 exclude 正则无效: %v", feed.Name, rule.Name, err)
					}
				}
			}
		}
	}
	// 限速规则正则编译
	for _, r := range in.Limiter.Rules {
		if strings.TrimSpace(r.Match) != "" {
			if _, err := regexp.Compile(r.Match); err != nil {
				return fmt.Sprintf("限速规则 %s 的 match 正则无效: %v", r.Name, err)
			}
		}
	}
	// 文件管理：清理自定义正则
	if len(in.FileManager.CleanRules) > 32 {
		return "文件名清理自定义规则数量不能超过 32 条"
	}
	for i, r := range in.FileManager.CleanRules {
		if len(r) > 256 {
			return fmt.Sprintf("文件名清理规则 %d 长度超过 256 字符", i+1)
		}
		if strings.TrimSpace(r) != "" {
			if _, err := regexp.Compile(r); err != nil {
				return fmt.Sprintf("文件名清理规则 %d 正则无效: %v", i+1, err)
			}
		}
	}
	// 文件管理：AI 通道
	if len(in.FileManager.AIChannels) > 8 {
		return "AI 通道数量不能超过 8 个"
	}
	for _, ch := range in.FileManager.AIChannels {
		if !ch.Enabled {
			continue
		}
		if !(strings.HasPrefix(ch.BaseURL, "http://") || strings.HasPrefix(ch.BaseURL, "https://")) {
			return fmt.Sprintf("AI 通道 %s 的 BaseURL 必须以 http:// 或 https:// 开头", ch.Name)
		}
		if strings.TrimSpace(ch.Model) == "" {
			return fmt.Sprintf("AI 通道 %s 未填写模型名", ch.Name)
		}
		if len(ch.Prompt) > 4000 {
			return fmt.Sprintf("AI 通道 %s 的提示词超过 4000 字符", ch.Name)
		}
	}
	// 转码后处理：模式枚举与两种模式各自的必填项/取值范围
	pp := &in.FileManager.PostProcess
	switch pp.Mode {
	case "", models.PostProcessModeCommand, models.PostProcessModePermute:
	default:
		return "转码后处理模式只能是 命令行 / Permute MCP"
	}
	if pp.Timeout < 0 {
		return "后处理超时不能为负数"
	}
	if pp.Enabled {
		switch pp.EffectiveMode() {
		case models.PostProcessModeCommand:
			if strings.TrimSpace(pp.Command) == "" {
				return "后处理已启用，请填写要执行的命令"
			}
		case models.PostProcessModePermute:
			if strings.TrimSpace(pp.Permute.PresetID) == "" {
				return "Permute MCP 模式已启用，请选择或填写预设 ID"
			}
			if u := strings.TrimSpace(pp.Permute.MCPURL); u != "" &&
				!(strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://")) {
				return "Permute MCP 地址必须以 http:// 或 https:// 开头"
			}
			if d := strings.TrimSpace(pp.Permute.DestinationFolder); d != "" && !filepath.IsAbs(d) {
				return "Permute 产物输出目录必须是绝对路径"
			}
			if p := pp.Permute.ScalingPercentage; p < 0 || p > 1000 {
				return "Permute 缩放百分比必须在 0-1000 之间（0 表示沿用预设）"
			}
			if b := pp.Permute.Bitrate; b != 0 && (b < 300 || b > 100000) {
				return "Permute 视频码率必须在 300-100000 kbit/s 之间（0 表示沿用预设）"
			}
			if b := pp.Permute.AudioBitrate; b != 0 && (b < 20 || b > 512) {
				return "Permute 音频码率必须在 20-512 kbit/s 之间（0 表示沿用预设）"
			}
		}
	}
	// 自动分类：间隔下限、规则条件与分类名合法性
	if in.AutoCategory.Interval < 1 && in.AutoCategory.Enabled {
		return "自动分类扫描间隔必须 ≥ 1 秒"
	}
	if msg := categorizer.ValidateRules(in.AutoCategory.Rules); msg != "" {
		return msg
	}
	if fb := strings.TrimSpace(in.AutoCategory.Fallback); fb != "" {
		if msg := categorizer.ValidateCategoryName(fb); msg != "" {
			return "自动分类兜底分类不合法：" + msg
		}
	}
	// 停滞回收：档位枚举 + 数值下限。与归档一样按「是否启用」判，
	// 局部保存（如 RSS 页）不该因为没填停滞段而被拒。
	switch in.Stalled.Mode {
	case "", models.StalledModeOff, models.StalledModeNotify, models.StalledModePause, models.StalledModeDemote:
	default:
		return "停滞回收档位只能是 关闭 / 只告警 / 告警并暂停 / 告警并下沉队尾"
	}
	if in.Stalled.Enabled && in.Stalled.Mode != models.StalledModeOff {
		if in.Stalled.Interval < 1 {
			return "停滞回收扫描间隔必须 ≥ 1 秒"
		}
		if in.Stalled.IdleMinutes < 1 {
			return "停滞回收零速时长门槛必须 ≥ 1 分钟"
		}
		if in.Stalled.SpeedKiB < 0 {
			return "停滞回收速度阈值不能为负数"
		}
		if in.Stalled.MaxPerRound < 1 {
			return "停滞回收单轮上限必须 ≥ 1"
		}
	}
	if in.Stalled.NotifyCooldownMinutes < 0 {
		return "停滞回收告警冷却不能为负数"
	}
	// 归档移除与重复守卫：这几个数值在运行时会被静默兜底成默认值
	// （interval/batchSize/maxPerRound ≤0 → 60/100/20），填 0 的人以为关掉了，
	// 实际是按默认值在跑，所以在入口就拦下来。
	// 一律按「该子系统是否启用」来判：整段缺省（零值）的老客户端与局部保存
	// 请求不该因为没填归档而被拒。
	if in.Archive.Enabled {
		if in.Archive.Interval < 1 {
			return "移除扫描间隔必须 ≥ 1 秒"
		}
		if in.Archive.BatchSize < 1 {
			return "归档单轮批量必须 ≥ 1"
		}
	}
	if in.Archive.QuietMinutes < 0 {
		return "归档冷却时间不能为负数"
	}
	switch in.Archive.Guard.Mode {
	case "", models.GuardModeOff, models.GuardModeNotify, models.GuardModeRemove, models.GuardModeRemoveFiles:
	default:
		return "重复守卫档位只能是 关闭 / 只告警 / 移除任务 / 移除任务与文件"
	}
	if in.Archive.Guard.Mode != "" && in.Archive.Guard.Mode != models.GuardModeOff {
		if in.Archive.Guard.Interval < 1 {
			return "重复守卫扫描间隔必须 ≥ 1 秒"
		}
		if in.Archive.Guard.MaxPerRound < 1 {
			return "重复守卫单轮上限必须 ≥ 1"
		}
	}
	if in.Archive.Guard.NotifyCooldownMinutes < 0 {
		return "重复守卫通知冷却不能为负数"
	}
	return ""
}

func (s *Server) saveConfig(c *gin.Context) {
	var in models.AppConfig
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(400, models.APIResponse{Success: false, Message: err.Error()})
		return
	}
	cur := s.cfg.Get()
	// 局部保存：RSS 页只编辑 rss 一个子段，而设置页编辑的是整份配置。
	// 两页都走「GET 全量 → 改自己那块 → POST 全量」，谁后保存谁就把对方
	// 在这期间的改动静默回滚。前端可以用 ?only=rss（可逗号分隔多段）声明
	// 本次只提交哪些段，未声明的段一律沿用当前内存值。
	if only := strings.TrimSpace(c.Query("only")); only != "" {
		known := map[string]bool{
			"qbittorrent": true, "server": true, "notifier": true, "rss": true,
			"limiter": true, "fileManager": true, "proxy": true, "autoCategory": true,
			"archive": true, "stalled": true,
		}
		keep := make(map[string]bool, 4)
		for _, name := range strings.Split(only, ",") {
			name = strings.TrimSpace(name)
			if name == "" {
				continue
			}
			if !known[name] {
				c.JSON(400, models.APIResponse{Success: false, Message: "未知的配置段：" + name})
				return
			}
			keep[name] = true
		}
		if !keep["qbittorrent"] {
			in.Qbittorrent = cur.Qbittorrent
		}
		if !keep["server"] {
			in.Server = cur.Server
		}
		if !keep["notifier"] {
			in.Notifier = cur.Notifier
		}
		if !keep["rss"] {
			in.RSS = cur.RSS
		}
		if !keep["limiter"] {
			in.Limiter = cur.Limiter
		}
		if !keep["fileManager"] {
			in.FileManager = cur.FileManager
		}
		if !keep["proxy"] {
			in.Proxy = cur.Proxy
		}
		if !keep["autoCategory"] {
			in.AutoCategory = cur.AutoCategory
		}
		if !keep["archive"] {
			in.Archive = cur.Archive
		}
		if !keep["stalled"] {
			in.Stalled = cur.Stalled
		}
	}
	// P1: 后端校验——在任何持久化/热生效之前拦截非法输入
	if msg := validateConfig(&in); msg != "" {
		c.JSON(400, models.APIResponse{Success: false, Message: msg})
		return
	}
	if strings.TrimSpace(in.Qbittorrent.Password) == "" || in.Qbittorrent.Password == "********" {
		in.Qbittorrent.Password = cur.Qbittorrent.Password
	}
	if strings.TrimSpace(in.Qbittorrent.APIKey) == "" || in.Qbittorrent.APIKey == "********" {
		in.Qbittorrent.APIKey = cur.Qbittorrent.APIKey
	}
	// AppriseURLs 不再掩码 → 前端传回什么就是什么（trim 后按行过滤空项即可）。
	// 不再需要 isMaskedAppriseURL / maskAppriseURL，也不需要 cur 的 merge 逻辑。
	// 注：之前的 bug 已经可能把掩码值固化到磁盘；这次用户在前端看到完整值后
	// 随便编辑一次再保存，就能把污染的掩码值替换成真实值。
	if in.Notifier.AppriseURLs != nil {
		cleaned := make([]string, 0, len(in.Notifier.AppriseURLs))
		for _, u := range in.Notifier.AppriseURLs {
			trimmed := strings.TrimSpace(u)
			if trimmed != "" {
				cleaned = append(cleaned, trimmed)
			}
		}
		in.Notifier.AppriseURLs = cleaned
	}
	// AI 通道 APIKey 掩码还原；同时为缺少 ID 的通道补 ID
	for i := range in.FileManager.AIChannels {
		ch := &in.FileManager.AIChannels[i]
		if strings.TrimSpace(ch.APIKey) == "" || ch.APIKey == "********" {
			if i < len(cur.FileManager.AIChannels) {
				ch.APIKey = cur.FileManager.AIChannels[i].APIKey
			}
		}
		if strings.TrimSpace(ch.ID) == "" {
			ch.ID = fmt.Sprintf("ai-%d-%s", time.Now().UnixMilli(), strings.ToLower(RandomID()[:6]))
		}
	}
	// Permute MCP 令牌沿用「掩码/留空即保留原值」的规则，避免每次保存都被清掉
	pt := &in.FileManager.PostProcess.Permute
	if strings.TrimSpace(pt.Token) == "" || pt.Token == "********" {
		pt.Token = cur.FileManager.PostProcess.Permute.Token
	}
	// MCP 地址留空时落成默认端点，UI 与配置文件里都能直接看到实际使用的地址
	if strings.TrimSpace(pt.MCPURL) == "" {
		pt.MCPURL = models.DefaultPermuteMCPURL
	}
	s.cfg.Set(in)
	if err := s.cfg.Save(); err != nil {
		c.JSON(500, models.APIResponse{Success: false, Message: err.Error()})
		return
	}
	// P0-3 热更新所有后台模块
	if s.scheduler != nil {
		s.scheduler.ReloadAll(in.Qbittorrent)
	}
	s.notifier.Reload(in.Notifier)
	// RSS 匹配规则变了要清掉 seen 重扫，否则改完规则保存、历史条目依旧被去重表挡住，
	// 新规则看起来完全没生效。放在 ReloadAll 之后：此时引擎已切到新配置，
	// 重新拉到的条目才会按新规则判定。
	if s.rssEngine != nil {
		s.rssEngine.OnConfigSaved(cur.RSS, in.RSS)
	}
	c.JSON(200, models.APIResponse{Success: true})
}

func (s *Server) testQB(c *gin.Context) {
	var in models.QBConfig
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(400, models.APIResponse{Success: false, Message: err.Error()})
		return
	}
	// 掩码回退：前端保持默认掩码值/空值时，沿用当前已保存的真实凭据
	cur := s.cfg.Get()
	if strings.TrimSpace(in.Password) == "" || in.Password == "********" {
		in.Password = cur.Qbittorrent.Password
	}
	if strings.TrimSpace(in.APIKey) == "" || in.APIKey == "********" {
		in.APIKey = cur.Qbittorrent.APIKey
	}
	cli := qb.New(in.URL, in.Username, in.Password, in.APIKey)
	if err := cli.TestConnection(); err != nil {
		c.JSON(200, models.APIResponse{Success: false, Message: err.Error()})
		return
	}
	c.JSON(200, models.APIResponse{Success: true})
}

// debugQBRaw 对比两种路径：原始 HTTP vs client.GetTorrents()
func (s *Server) debugQBRaw(c *gin.Context) {
	filter := c.Query("filter")
	sort := c.Query("sort")
	reverse := c.Query("reverse")

	// === 路径 A: 直接 HTTP（绕过 client 层） ===
	qbURL := s.cfg.Get().Qbittorrent.URL
	if qbURL == "" {
		c.String(500, "no qbittorrent url configured")
		return
	}
	v := url.Values{}
	if filter != "" {
		v.Set("filter", filter)
	}
	if sort != "" {
		v.Set("sort", sort)
	}
	if reverse != "" {
		v.Set("reverse", reverse)
	}
	path := "/api/v2/torrents/info"
	if len(v) > 0 {
		path += "?" + v.Encode()
	}
	reqURL := qbURL + path
	req, _ := http.NewRequest("GET", reqURL, nil)
	if key := s.cfg.Get().Qbittorrent.APIKey; key != "" {
		req.Header.Set("X-Webapi-Key", key)
	} else if ck := s.qbClient.GetCookie(); ck != "" {
		req.Header.Set("Cookie", ck)
	}
	respA, errA := http.DefaultClient.Do(req)
	var bodyA []byte
	var statusA int
	if errA == nil {
		statusA = respA.StatusCode
		bodyA, _ = io.ReadAll(respA.Body)
		respA.Body.Close()
	}

	// === 路径 B: 走 client.GetTorrents() ===
	listB, errB := s.qbClient.GetTorrents(filter, sort, reverse)

	c.Header("Content-Type", "text/plain; charset=utf-8")
	c.String(200,
		"=== 路径 A: 直接 HTTP ===\nURL: %s\nStatus: %d\nLen: %d\nBody[:300]: %q\n\n"+
			"=== 路径 B: client.GetTorrents(%q, %q, %q) ===\nlistLen=%d err=%v\n",
		reqURL, statusA, len(bodyA), string(bodyA[:min(len(bodyA), 300)]),
		filter, sort, reverse, len(listB), errB,
	)
}

func (s *Server) listTorrents(c *gin.Context) {
	filter := c.Query("filter")
	if filter == "" {
		filter = "active"
	}
	// 前端 filter 值（qBittorrent 5.0+ 的 torrent state 值）→ qB API filter 参数
	qbFilter, _ := stateToFilter[filter]
	if qbFilter == "" {
		qbFilter = filter // 未知值原样透传，让 qB 自己决定
	}

	sortField := c.Query("sort")
	if sortField == "" {
		sortField = "added_on" // 默认按添加时间倒序，新任务排前
	}
	reverse := c.Query("reverse")
	if reverse == "" {
		reverse = "true"
	}
	// qBittorrent 的 reverse 参数只接受 "true"/"false"
	r := strings.ToLower(reverse)
	switch r {
	case "1", "yes", "on":
		reverse = "true"
	case "0", "no", "off":
		reverse = "false"
	default:
		// 保持原值，让 qB 自己校验
	}

	// limit 处理：默认 500，最大 2000，0 表示全量（加 warning）
	var limit int
	limitStr := c.Query("limit")
	if limitStr == "" {
		limit = defaultLimit
	} else if n, e := strconv.Atoi(limitStr); e == nil {
		switch {
		case n == 0:
			c.Header("X-Warning", "full list requested, may be slow with thousands of torrents")
		case n > 0 && n <= maxLimit:
			limit = n
		case n > maxLimit:
			limit = maxLimit
			c.Header("X-Warning", fmt.Sprintf("limit capped at %d", maxLimit))
		default:
			limit = defaultLimit
		}
	} else {
		limit = defaultLimit
	}

	cacheKey := filter + "|" + sortField + "|" + reverse

	// 共享快照命中时全部在内存完成：过滤 → 排序 → 截断，不再触发 qB 序列化全表
	if s.torrentCache != nil {
		if list, err := s.torrentCache.GetTorrents(qbFilter, sortField, reverse); err == nil {
			list = applyStateFilter(list, filter)
			if limit > 0 && limit < len(list) {
				list = list[:limit]
			}
			c.JSON(200, models.APIResponse{Success: true, Data: list})
			return
		}
	}

	// 查缓存
	s.tcacheMu.Lock()
	if ent, ok := s.tcache[cacheKey]; ok && time.Now().Before(ent.expiresAt) {
		cached := ent.data.([]models.QBTorrent)
		s.tcacheMu.Unlock()
		if limit > 0 && limit < len(cached) {
			cached = cached[:limit]
		}
		c.JSON(200, models.APIResponse{Success: true, Data: cached})
		return
	}
	s.tcacheMu.Unlock()

	// 拉 qBittorrent（用映射后的 filter 参数）
	list, err := s.qbClient.GetTorrents(qbFilter, sortField, reverse)
	if err != nil {
		c.JSON(502, models.APIResponse{Success: false, Message: err.Error()})
		return
	}

	// stoppedUP / stoppedDL 共用 qB filter="stopped"，拉回后按 state 二次过滤
	list = applyStateFilter(list, filter)

	// 写缓存：按筛选/排序组合为 key，加容量上限防止长期运行条目无限增长
	s.tcacheMu.Lock()
	if len(s.tcache) >= 512 {
		now := time.Now()
		for k, ent := range s.tcache {
			if !now.Before(ent.expiresAt) {
				delete(s.tcache, k)
			}
		}
		if len(s.tcache) >= 512 {
			clear(s.tcache)
		}
	}
	s.tcache[cacheKey] = &cacheEntry{
		data:      list,
		expiresAt: time.Now().Add(torrentCacheTTL),
	}
	s.tcacheMu.Unlock()

	// limit 截断
	if limit > 0 && limit < len(list) {
		list = list[:limit]
	}

	c.JSON(200, models.APIResponse{Success: true, Data: list})
}

// applyStateFilter 把 qB 的宽 filter 结果收窄到前端选中的具体 state
// （stoppedUP / stoppedDL 共用 qB 的 "stopped"）。
func applyStateFilter(list []models.QBTorrent, filter string) []models.QBTorrent {
	if !needsStateFilter[filter] {
		return list
	}
	allowed := stateFilterSets[filter]
	filtered := make([]models.QBTorrent, 0, len(list))
	for _, t := range list {
		if allowed[t.State] {
			filtered = append(filtered, t)
		}
	}
	return filtered
}

// torrentsStats 是概览页用的轻量统计。
// 共享快照就绪时直接读内存（含 maindata 的全局速度），否则回退到
// 并发拉 5 路：transfer info（全局速度）+ active + stopped + stalled + errored。

func (s *Server) torrentsStats(c *gin.Context) {
	// 共享快照：计数和速度都在内存里，单次耗时微秒级
	if s.torrentCache != nil {
		if st, ok := s.torrentCache.Stats(); ok {
			c.JSON(200, models.APIResponse{Success: true, Data: map[string]interface{}{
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
			}})
			return
		}
	}

	// 查缓存
	s.scacheMu.Lock()
	if ent := s.scache; ent != nil && time.Now().Before(ent.expiresAt) {
		out := ent.data.(map[string]interface{})
		s.scacheMu.Unlock()
		c.JSON(200, models.APIResponse{Success: true, Data: out})
		return
	}
	s.scacheMu.Unlock()

	var (
		ti          *qb.TransferInfo
		tiErr       error
		activeList  []models.QBTorrent
		stoppedList []models.QBTorrent
		stalledList []models.QBTorrent
		erroredList []models.QBTorrent
	)
	// 五路 qB 请求并发：transferInfo + active + stopped + stalled + errored。
	// 5.x 语义（torrentimpl.cpp）：active filter = 有实际传输速度的任务
	// （isActive: upload/download payload rate > 0），停滞与异常任务没有速度、
	// 进不了 active 列表，所以 stalled/errored 必须各走独立 filter（均在
	// 5.x parseTorrentStatus 白名单内），否则这两项计数恒为 0。
	var wg sync.WaitGroup
	wg.Add(5)
	go func() {
		defer wg.Done()
		ti, tiErr = s.qbClient.GetTransferInfo()
	}()
	go func() {
		defer wg.Done()
		activeList, _ = s.qbClient.GetTorrents("active", "", "")
	}()
	go func() {
		defer wg.Done()
		// qBittorrent 5.x stopped filter 包含 stoppedUP + stoppedDL
		stoppedList, _ = s.qbClient.GetTorrents("stopped", "", "")
	}()
	go func() {
		defer wg.Done()
		// stalled filter = stalledUP + stalledDL
		stalledList, _ = s.qbClient.GetTorrents("stalled", "", "")
	}()
	go func() {
		defer wg.Done()
		// errored filter = error + missingFiles（TorrentImpl::isErrored）
		erroredList, _ = s.qbClient.GetTorrents("errored", "", "")
	}()
	wg.Wait()

	// 速度（transfer info）失败是致命的；列表失败则计数归零（与原行为一致）
	if tiErr != nil {
		c.JSON(502, models.APIResponse{Success: false, Message: tiErr.Error()})
		return
	}

	var (
		stoppedUpCount   int
		stoppedDlCount   int
		downloadingCount int
		seedingCount     int
		stalledCount     int
		erroredCount     int
	)
	for _, t := range stoppedList {
		switch t.State {
		case "stoppedUP":
			stoppedUpCount++
		case "stoppedDL":
			stoppedDlCount++
		}
	}
	// active = 有速度的任务：下载（含元数据）与做种各自计数；
	// checking/queued/stalled/error 等无速度状态不会出现在该列表里
	for _, t := range activeList {
		switch t.State {
		case "downloading", "forcedDL", "metaDL", "forcedMetaDL":
			downloadingCount++
		case "uploading", "forcedUP":
			seedingCount++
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
			erroredCount++
		}
	}

	out := map[string]interface{}{
		"dlSpeed":          ti.DlSpeed,
		"upSpeed":          ti.UpSpeed,
		"dlSpeedLimit":     ti.DlSpeedLimit,
		"upSpeedLimit":     ti.UpSpeedLimit,
		"activeCount":      len(activeList),
		"stoppedUP":        stoppedUpCount,
		"stoppedDL":        stoppedDlCount,
		"downloadingCount": downloadingCount,
		"seedingCount":     seedingCount,
		"stalledCount":     stalledCount,
		"erroredCount":     erroredCount,
	}

	// 写缓存
	s.scacheMu.Lock()
	s.scache = &cacheEntry{
		data:      out,
		expiresAt: time.Now().Add(statsCacheTTL),
	}
	s.scacheMu.Unlock()

	c.JSON(200, models.APIResponse{Success: true, Data: out})
}

type limitPayload struct {
	UploadLimit int `json:"uploadLimit"`
}

func (s *Server) setTorrentLimit(c *gin.Context) {
	hash := c.Param("hash")
	var p limitPayload
	if err := c.ShouldBindJSON(&p); err != nil {
		c.JSON(400, models.APIResponse{Success: false, Message: err.Error()})
		return
	}
	var limit int64
	if p.UploadLimit == 0 {
		limit = -1
	} else {
		limit = int64(p.UploadLimit) * 1024
	}
	if err := s.qbClient.SetUploadLimit(hash, limit); err != nil {
		c.JSON(500, models.APIResponse{Success: false, Message: err.Error()})
		return
	}
	c.JSON(200, models.APIResponse{Success: true})
}

// getTorrentLimit 读取单任务当前上传限速（KB/s，0 = 不限速），
// 对应 qBittorrent 5.x 的 GET /api/v2/torrents/uploadLimit
func (s *Server) getTorrentLimit(c *gin.Context) {
	hash := c.Param("hash")
	limit, err := s.qbClient.GetUploadLimit(hash)
	if err != nil {
		c.JSON(500, models.APIResponse{Success: false, Message: err.Error()})
		return
	}
	// qB 用 -1 表示不限速
	var kb int
	if limit > 0 {
		kb = int(limit) / 1024
	}
	c.JSON(200, models.APIResponse{Success: true, Data: limitPayload{UploadLimit: kb}})
}

// invalidateTorrentCache 任务发生变更后清空列表缓存，避免前端看到操作前的旧状态
func (s *Server) invalidateTorrentCache() {
	s.tcacheMu.Lock()
	s.tcache = make(map[string]*cacheEntry)
	s.tcacheMu.Unlock()
}

// addTorrent 通过 magnet / http(s) 链接新增任务（移动端补「添加下载」的能力）。
func (s *Server) addTorrent(c *gin.Context) {
	var body struct {
		URLs     string `json:"urls"`
		SavePath string `json:"save_path"`
		Category string `json:"category"`
		Tags     string `json:"tags"`
		Stopped  bool   `json:"stopped"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(400, models.APIResponse{Success: false, Message: err.Error()})
		return
	}
	urls := strings.TrimSpace(body.URLs)
	if urls == "" {
		c.JSON(400, models.APIResponse{Success: false, Message: "请填写磁力链接或种子地址"})
		return
	}
	if len(urls) > 8192 {
		c.JSON(400, models.APIResponse{Success: false, Message: "链接过长"})
		return
	}
	for _, line := range strings.Split(urls, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		lower := strings.ToLower(line)
		if !strings.HasPrefix(lower, "magnet:") &&
			!strings.HasPrefix(lower, "http://") &&
			!strings.HasPrefix(lower, "https://") {
			c.JSON(400, models.APIResponse{Success: false, Message: "只支持 magnet 或 http(s) 链接"})
			return
		}
	}
	if err := s.qbClient.AddTorrentURL(strings.TrimSpace(body.URLs), body.SavePath, body.Category, body.Tags, body.Stopped); err != nil {
		// 重复添加（qB 409）按幂等成功处理：同一个磁链点多次不该报错，
		// 磁链接管器也靠这个判定避免把已存在的链接回退给 qB 并拉活它的窗口。
		if errors.Is(err, qb.ErrTorrentExists) {
			logger.Info.Printf("添加任务：链接已存在，qBittorrent 未重复添加")
			c.JSON(200, models.APIResponse{Success: true, Message: "任务已存在，未重复添加"})
			return
		}
		c.JSON(500, models.APIResponse{Success: false, Message: err.Error()})
		return
	}
	s.invalidateTorrentCache()
	logger.Info.Printf("添加任务：%d 个链接", len(strings.Split(strings.TrimSpace(body.URLs), "\n")))
	c.JSON(200, models.APIResponse{Success: true, Message: "已提交到 qBittorrent"})
}

// torrentAction 单任务控制：暂停 / 恢复 / 强制校验。
func (s *Server) torrentAction(c *gin.Context) {
	hash := strings.TrimSpace(c.Param("hash"))
	if hash == "" {
		c.JSON(400, models.APIResponse{Success: false, Message: "缺少任务 hash"})
		return
	}
	var body struct {
		Action string `json:"action"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(400, models.APIResponse{Success: false, Message: err.Error()})
		return
	}
	var err error
	var msg string
	switch body.Action {
	case "pause":
		err, msg = s.qbClient.StopTorrents(hash), "任务已暂停"
	case "resume":
		err, msg = s.qbClient.StartTorrents(hash), "任务已恢复"
	case "recheck":
		err, msg = s.qbClient.Recheck(hash), "已开始强制校验"
	default:
		c.JSON(400, models.APIResponse{Success: false, Message: "未知操作：" + body.Action})
		return
	}
	if err != nil {
		c.JSON(500, models.APIResponse{Success: false, Message: err.Error()})
		return
	}
	s.invalidateTorrentCache()
	logger.Info.Printf("任务操作：%s → %s", body.Action, hash)
	c.JSON(200, models.APIResponse{Success: true, Message: msg})
}

// torrentSetMeta 修改任务的分类 / 标签（只对传了的字段生效，缺省字段保持不变）。
func (s *Server) torrentSetMeta(c *gin.Context) {
	hash := strings.TrimSpace(c.Param("hash"))
	if hash == "" {
		c.JSON(400, models.APIResponse{Success: false, Message: "缺少任务 hash"})
		return
	}
	var body struct {
		Category *string `json:"category"`
		Tags     *string `json:"tags"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(400, models.APIResponse{Success: false, Message: err.Error()})
		return
	}
	if body.Category == nil && body.Tags == nil {
		c.JSON(400, models.APIResponse{Success: false, Message: "没有需要修改的字段"})
		return
	}
	if body.Category != nil {
		if err := s.qbClient.SetCategory([]string{hash}, strings.TrimSpace(*body.Category)); err != nil {
			c.JSON(500, models.APIResponse{Success: false, Message: "设置分类失败：" + err.Error()})
			return
		}
	}
	if body.Tags != nil {
		if err := s.qbClient.SetTags([]string{hash}, *body.Tags); err != nil {
			c.JSON(500, models.APIResponse{Success: false, Message: "设置标签失败：" + err.Error()})
			return
		}
	}
	s.invalidateTorrentCache()
	logger.Info.Printf("任务元数据已更新：%s", hash)
	c.JSON(200, models.APIResponse{Success: true, Message: "已更新"})
}

// torrentDelete 从 qB 移除任务。默认只移除任务、保留磁盘文件；
// 传 deleteFiles=true 才连文件一起删除（不可逆，需要前端二次确认）。
func (s *Server) torrentDelete(c *gin.Context) {
	hash := strings.TrimSpace(c.Param("hash"))
	if hash == "" {
		c.JSON(400, models.APIResponse{Success: false, Message: "缺少任务 hash"})
		return
	}
	deleteFiles := c.Query("deleteFiles") == "true" || c.Query("deleteFiles") == "1"
	if err := s.qbClient.DeleteTorrents([]string{hash}, deleteFiles); err != nil {
		c.JSON(500, models.APIResponse{Success: false, Message: err.Error()})
		return
	}
	s.invalidateTorrentCache()
	if deleteFiles {
		logger.Warn.Printf("任务已删除（含磁盘文件）：%s", hash)
	} else {
		logger.Info.Printf("任务已移除（保留文件）：%s", hash)
	}
	msg := "任务已移除，磁盘文件保留"
	if deleteFiles {
		msg = "任务与磁盘文件已删除"
	}
	c.JSON(200, models.APIResponse{Success: true, Message: msg})
}

func (s *Server) forceRSS(c *gin.Context) {
	s.rssEngine.ForceFetch()
	c.JSON(200, models.APIResponse{Success: true, Message: "RSS fetch triggered"})
}

// rssReset 清空指定 feed (feedId) 或全部 (feedId=空字符串) 的 seen 状态。
// 用户修改匹配规则后调这个 + 立即拉取，让新规则对历史条目重新评估。
func (s *Server) rssReset(c *gin.Context) {
	var body struct {
		FeedID string `json:"feedId"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(400, models.APIResponse{Success: false, Message: err.Error()})
		return
	}
	if body.FeedID == "" {
		s.rssEngine.ResetAll()
	} else {
		s.rssEngine.ResetFeed(body.FeedID)
	}
	s.rssEngine.ForceFetch() // 重置后立刻拉一次，新规则立即生效
	c.JSON(200, models.APIResponse{Success: true, Message: "RSS seen reset, fetch triggered"})
}

func (s *Server) rssStatus(c *gin.Context) {
	c.JSON(200, models.APIResponse{Success: true, Data: s.rssEngine.Status()})
}

func (s *Server) testNotify(c *gin.Context) {
	var cfg models.NotifierConfig
	if err := c.ShouldBindJSON(&cfg); err != nil {
		c.JSON(400, models.APIResponse{Success: false, Message: err.Error()})
		return
	}
	if !cfg.Enabled || len(cfg.AppriseURLs) == 0 {
		c.JSON(400, models.APIResponse{Success: false, Message: "通知渠道未配置"})
		return
	}
	tmp := notifier.New(cfg)
	if err := tmp.Notify("QBHive 通知测试", "这是一条来自 QBHive 的测试通知 🎉\n如果你看到了，说明通知已配置成功。"); err != nil {
		c.JSON(200, models.APIResponse{Success: false, Message: err.Error()})
		return
	}
	c.JSON(200, models.APIResponse{Success: true, Message: "测试通知已发送"})
}

// logs 返回内存环形缓冲中的运行日志，旧→新。前端首屏 since=0 全量拉取，
// 之后带 cursor 增量拉取；boot 变了就是服务重启过，前端整份重拉。
func (s *Server) logs(c *gin.Context) {
	since, _ := strconv.ParseUint(c.Query("since"), 10, 64)
	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "500"))
	entries, cursor := logger.Query(since, limit)
	c.JSON(200, models.APIResponse{Success: true, Data: map[string]interface{}{
		"entries": entries,
		"cursor":  cursor,
		"boot":    logger.BootID,
	}})
}

// RandomID 已由前端 genID() 取代（前端直接生成），保留后端版本供可能的未来扩展。
func RandomID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		// 极端情况：crypto/rand 无法读取时 fallback 为零值哈希前缀，保证返回有效长度
		return "0000000000000000"
	}
	return hex.EncodeToString(b)
}

// filemgrAudit 分页返回重命名审计日志（倒序，最新在前）
func (s *Server) filemgrAudit(c *gin.Context) {
	if s.fileMgr == nil {
		c.JSON(500, models.APIResponse{Success: false, Message: "文件管理模块未加载"})
		return
	}
	offset, _ := strconv.Atoi(c.DefaultQuery("offset", "0"))
	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "50"))
	entries, total := s.fileMgr.AuditList(offset, limit)
	c.JSON(200, models.APIResponse{Success: true, Data: map[string]interface{}{
		"entries": entries,
		"total":   total,
	}})
}

// filemgrRollback 回退一条审计记录（new → old）
func (s *Server) filemgrRollback(c *gin.Context) {
	if s.fileMgr == nil {
		c.JSON(500, models.APIResponse{Success: false, Message: "文件管理模块未加载"})
		return
	}
	var body struct {
		ID string `json:"id"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || strings.TrimSpace(body.ID) == "" {
		c.JSON(400, models.APIResponse{Success: false, Message: "缺少审计记录 ID"})
		return
	}
	if err := s.fileMgr.RollbackAudit(body.ID); err != nil {
		c.JSON(400, models.APIResponse{Success: false, Message: err.Error()})
		return
	}
	c.JSON(200, models.APIResponse{Success: true, Message: "回退已提交，文件名将在 qBittorrent 处理后恢复"})
}

// batchRenameReq 批量重命名请求体
type batchRenameReq struct {
	Hash     string `json:"hash"`
	Template string `json:"template"`
}

func (r *batchRenameReq) validate() string {
	if strings.TrimSpace(r.Hash) == "" {
		return "缺少任务 hash"
	}
	if strings.TrimSpace(r.Template) == "" {
		return "缺少重命名模板"
	}
	return ""
}

// filemgrBatchPreview 按模板生成批量重命名预览（只读，不提交）
func (s *Server) filemgrBatchPreview(c *gin.Context) {
	if s.fileMgr == nil {
		c.JSON(500, models.APIResponse{Success: false, Message: "文件管理模块未加载"})
		return
	}
	var body batchRenameReq
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(400, models.APIResponse{Success: false, Message: "参数错误"})
		return
	}
	if msg := body.validate(); msg != "" {
		c.JSON(400, models.APIResponse{Success: false, Message: msg})
		return
	}
	plan, err := s.fileMgr.PreviewBatch(body.Hash, body.Template)
	if err != nil {
		c.JSON(400, models.APIResponse{Success: false, Message: err.Error()})
		return
	}
	c.JSON(200, models.APIResponse{Success: true, Data: map[string]interface{}{
		"plan":  plan,
		"total": len(plan),
	}})
}

// filemgrBatchApply 执行批量重命名（写入审计日志，可回退）
func (s *Server) filemgrBatchApply(c *gin.Context) {
	if s.fileMgr == nil {
		c.JSON(500, models.APIResponse{Success: false, Message: "文件管理模块未加载"})
		return
	}
	var body batchRenameReq
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(400, models.APIResponse{Success: false, Message: "参数错误"})
		return
	}
	if msg := body.validate(); msg != "" {
		c.JSON(400, models.APIResponse{Success: false, Message: msg})
		return
	}
	n, err := s.fileMgr.ApplyBatchRename(body.Hash, body.Template)
	if err != nil {
		c.JSON(400, models.APIResponse{Success: false, Message: err.Error()})
		return
	}
	c.JSON(200, models.APIResponse{Success: true, Message: fmt.Sprintf("已提交 %d 条重命名，稍后可在下方审计日志确认或回退", n), Data: map[string]interface{}{"applied": n}})
}

// categoryPreview 自动分类试算：把当前规则作用在给定的任务名（或 qB 里的真实任务）上，
// 返回「会分到哪个分类、命中哪条规则」。纯只读，不调用 qB 的 setCategory、不写状态，
// 因此可以在规则还没保存时就先看效果。
func (s *Server) categoryPreview(c *gin.Context) {
	if s.categorizer == nil {
		c.JSON(200, models.APIResponse{Success: false, Message: "自动分类引擎未加载"})
		return
	}
	var body struct {
		Names []string `json:"names"`
		Limit int      `json:"limit"`
		// Config 可选：前端把表单里**尚未保存**的规则传过来，试算就用它而不是已保存的配置
		Config *models.AutoCategoryConfig `json:"config"`
	}
	// body 为空是合法用法（此时用 qB 任务列表试算），忽略绑定错误
	_ = c.ShouldBindJSON(&body)
	names := make([]string, 0, len(body.Names))
	for _, n := range body.Names {
		if n = strings.TrimSpace(n); n != "" {
			names = append(names, n)
		}
	}
	ac := s.cfg.Get().AutoCategory
	if body.Config != nil {
		ac = *body.Config
	}
	items, err := s.categorizer.Preview(ac, names, body.Limit)
	if err != nil {
		c.JSON(200, models.APIResponse{Success: false, Message: err.Error()})
		return
	}
	c.JSON(200, models.APIResponse{Success: true, Data: items})
}

// stalledPreview 停滞回收试算：按表单里尚未保存的配置，列出会被判为长期零速的任务。
// 纯只读，不调用 qB 的暂停/打标接口，也不写状态。
func (s *Server) stalledPreview(c *gin.Context) {
	if s.stalled == nil {
		c.JSON(200, models.APIResponse{Success: false, Message: "停滞回收引擎未加载"})
		return
	}
	var body struct {
		Config *models.StalledConfig `json:"config"`
	}
	_ = c.ShouldBindJSON(&body)
	items, err := s.stalled.Preview(body.Config)
	if err != nil {
		c.JSON(200, models.APIResponse{Success: false, Message: err.Error()})
		return
	}
	c.JSON(200, models.APIResponse{Success: true, Data: items})
}

// stalledScan 手动触发一轮停滞回收扫描。是否真的动手由保存的档位决定
// （notify 只告警，pause 才暂停）；前端必须在档位为暂停时二次确认。
func (s *Server) stalledScan(c *gin.Context) {
	if s.stalled == nil {
		c.JSON(200, models.APIResponse{Success: false, Message: "停滞回收引擎未加载"})
		return
	}
	cfg := s.cfg.Get().Stalled
	if !cfg.Enabled || cfg.Mode == models.StalledModeOff {
		c.JSON(200, models.APIResponse{Success: false, Message: "停滞回收未启用或档位为关闭"})
		return
	}
	s.stalled.ScanNow()
	c.JSON(200, models.APIResponse{Success: true, Message: "本轮扫描已执行，详见运行日志与审计记录"})
}

// stalledAudit 返回停滞回收的处置审计（新→旧）
func (s *Server) stalledAudit(c *gin.Context) {
	if s.stalled == nil {
		c.JSON(200, models.APIResponse{Success: false, Message: "停滞回收引擎未加载"})
		return
	}
	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "100"))
	c.JSON(200, models.APIResponse{Success: true, Data: s.stalled.AuditList(limit)})
}

// postProcessTest 手动跑一次后处理命令（设置页「测试运行」），同步执行并返回退出码与输出尾部。
// 只验证命令本身能不能跑通：不做任何大小清理，避免测试顺手删掉文件。
func (s *Server) postProcessTest(c *gin.Context) {
	if s.fileMgr == nil {
		c.JSON(500, models.APIResponse{Success: false, Message: "文件管理模块未加载"})
		return
	}
	var body struct {
		Path     string `json:"path"`
		Category string `json:"category"`
		Tags     string `json:"tags"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(400, models.APIResponse{Success: false, Message: "参数错误"})
		return
	}
	res, err := s.fileMgr.RunPostProcessTest(strings.TrimSpace(body.Path),
		strings.TrimSpace(body.Category), strings.TrimSpace(body.Tags))
	// 过滤判定只是回报：测试运行照样把命令跑一遍，好让脚本里的分类/标签分支能被验证
	filter := "按当前名单：会转码"
	if res.Filtered {
		filter = "按当前名单：不转码（" + res.Reason + "）"
	}
	if res.Code != 0 || err != nil {
		msg := fmt.Sprintf("退出码 %d", res.Code)
		// 启动失败时 output 是空的，把真实原因带回去，否则页面上只有一个 -1
		if err != nil {
			msg += "：" + err.Error()
		}
		c.JSON(200, models.APIResponse{
			Success: false,
			Message: msg,
			Data:    map[string]string{"exitCode": fmt.Sprint(res.Code), "output": res.Output, "filter": filter},
		})
		return
	}
	c.JSON(200, models.APIResponse{
		Success: true,
		Message: "执行成功",
		Data:    map[string]string{"exitCode": "0", "output": res.Output, "filter": filter},
	})
}

// postProcessPermutePresets 读取 Permute MCP 的预设列表，供设置页选择。
// 允许带上表单里尚未保存的地址/令牌：用户可以先测通再保存。
func (s *Server) postProcessPermutePresets(c *gin.Context) {
	if s.fileMgr == nil {
		c.JSON(500, models.APIResponse{Success: false, Message: "文件管理模块未加载"})
		return
	}
	var body struct {
		MCPURL string `json:"mcpUrl"`
		Token  string `json:"token"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(400, models.APIResponse{Success: false, Message: "参数错误"})
		return
	}
	cur := s.cfg.Get().FileManager.PostProcess.Permute
	mcpURL := strings.TrimSpace(body.MCPURL)
	if mcpURL == "" {
		mcpURL = cur.MCPURL
	}
	token := body.Token
	if strings.TrimSpace(token) == "" || token == "********" {
		token = cur.Token
	}
	presets, err := s.fileMgr.ListPermutePresets(mcpURL, token)
	if err != nil {
		c.JSON(200, models.APIResponse{Success: false, Message: "读取 Permute 预设失败：" + err.Error()})
		return
	}
	c.JSON(200, models.APIResponse{Success: true, Data: presets})
}

// archiveSearch 检索历史视图：留存账本 + qB 当前任务，按 info hash 合并。
// 过滤、排序、分页全在服务端做：几千条历史记录与在库任务不整表下发，
// 前端只拿当前页，并用 status 区分未归档 / 待移除 / 已归档 / 重新下载。
func (s *Server) archiveSearch(c *gin.Context) {
	if s.archiveStore == nil {
		c.JSON(500, models.APIResponse{Success: false, Message: "归档模块未加载"})
		return
	}
	q := archive.Query{
		Q:        c.Query("q"),
		Category: c.Query("category"),
		Tag:      c.Query("tag"),
		Status:   c.Query("status"),
		Sort:     c.Query("sort"),
		Order:    c.Query("order"),
		Pending:  c.Query("pending") == "1" || c.Query("pending") == "true",
	}
	q.From, _ = strconv.ParseInt(c.Query("from"), 10, 64)
	q.To, _ = strconv.ParseInt(c.Query("to"), 10, 64)
	q.Offset, _ = strconv.Atoi(c.DefaultQuery("offset", "0"))
	q.Limit, _ = strconv.Atoi(c.DefaultQuery("limit", "50"))
	live, liveReady, liveWarming := s.archiveLiveTorrents()
	records, total := s.archiveStore.SearchHistory(q, live, liveReady)
	c.JSON(200, models.APIResponse{Success: true, Data: map[string]interface{}{
		"records":     records,
		"total":       total,
		"liveReady":   liveReady,
		"liveWarming": liveWarming,
	}})
}

// archiveLiveTorrents 取 qB 当前全部任务，供历史页与账本合并。
//
// 优先读常驻快照（不产生 qB 请求）。装配了快照但尚未首轮同步时返回
// warming=true，让前端稍后自动重试，而不是再拉一遍 20 MB 全量；
// 只有未装配快照的环境才直连 qB，并保留 5 秒缓存与失败负缓存，
// 避免历史页搜索防抖连续触发时反复请求。
func (s *Server) archiveLiveTorrents() (list []models.QBTorrent, ready, warming bool) {
	if s.torrentCache != nil {
		if !s.torrentCache.Ready() {
			return nil, false, true
		}
		list, err := s.torrentCache.GetTorrents("all", "", "")
		return list, err == nil, false
	}
	if s.qbClient == nil {
		return nil, false, false
	}

	const liveKey, failKey = "archive-live", "archive-live-failed"
	now := time.Now()
	s.tcacheMu.Lock()
	if ent, ok := s.tcache[failKey]; ok && now.Before(ent.expiresAt) {
		s.tcacheMu.Unlock()
		return nil, false, false
	}
	if ent, ok := s.tcache[liveKey]; ok && now.Before(ent.expiresAt) {
		list, _ := ent.data.([]models.QBTorrent)
		s.tcacheMu.Unlock()
		return list, true, false
	}
	s.tcacheMu.Unlock()

	list, err := s.qbClient.GetTorrents("all", "", "")
	s.tcacheMu.Lock()
	if err != nil {
		s.tcache[failKey] = &cacheEntry{expiresAt: now.Add(torrentCacheTTL)}
		s.tcacheMu.Unlock()
		logger.Warn.Printf("历史合并视图拉取 qB 任务失败，仅显示账本：%v", err)
		return nil, false, false
	}
	s.tcache[liveKey] = &cacheEntry{data: list, expiresAt: now.Add(torrentCacheTTL)}
	delete(s.tcache, failKey)
	s.tcacheMu.Unlock()
	return list, true, false
}

// archiveRemove 手动批量移除：绕过 dryRun 与做种门槛，直接建档 + 移除任务（磁盘文件保留）。
// 不可逆（不备份 .torrent），前端必须二次确认。
func (s *Server) archiveRemove(c *gin.Context) {
	if s.remover == nil {
		c.JSON(500, models.APIResponse{Success: false, Message: "归档模块未加载"})
		return
	}
	var body struct {
		Hashes []string `json:"hashes"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(400, models.APIResponse{Success: false, Message: "参数错误"})
		return
	}
	hashes := make([]string, 0, len(body.Hashes))
	for _, h := range body.Hashes {
		if h = strings.TrimSpace(h); h != "" {
			hashes = append(hashes, h)
		}
	}
	if len(hashes) == 0 {
		c.JSON(400, models.APIResponse{Success: false, Message: "缺少任务 hash"})
		return
	}
	n, err := s.remover.ManualRemove(hashes)
	if err != nil {
		c.JSON(500, models.APIResponse{Success: false, Message: err.Error()})
		return
	}
	s.invalidateTorrentCache()
	c.JSON(200, models.APIResponse{
		Success: true,
		Message: fmt.Sprintf("已移除 %d 条任务，磁盘文件保留", n),
		Data:    map[string]int{"removed": n},
	})
}

// archiveDelete 从账本移除一条记录——「我确实想重下这个磁链」的逃生口。
// 记录没了，重复下载守卫就不再拦它；qB 里的任务与磁盘文件都不动。
func (s *Server) archiveDelete(c *gin.Context) {
	if s.archiveStore == nil {
		c.JSON(500, models.APIResponse{Success: false, Message: "归档模块未加载"})
		return
	}
	hash := strings.TrimSpace(c.Param("hash"))
	if hash == "" {
		c.JSON(400, models.APIResponse{Success: false, Message: "缺少任务 hash"})
		return
	}
	if err := s.archiveStore.Remove(hash); err != nil {
		c.JSON(400, models.APIResponse{Success: false, Message: err.Error()})
		return
	}
	logger.Info.Printf("归档记录已移除（重复守卫不再拦这条磁链）：%s", hash)
	c.JSON(200, models.APIResponse{Success: true, Message: "已从留存账本移除，重复守卫不再拦这条磁链"})
}
