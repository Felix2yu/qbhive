package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/Felix2yu/qbhive/internal/logger"
	"github.com/Felix2yu/qbhive/internal/models"
	qb "github.com/Felix2yu/qbhive/internal/qbittorrent"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// registerReadTools 注册只读工具（始终可用）。
func (s *Server) registerReadTools() {
	sdkmcp.AddTool(s.srv, &sdkmcp.Tool{
		Name: "torrents_list",
		Description: "列出 qBittorrent 任务，可按状态/分类/标签/关键词筛选并排序。filter 取 " +
			"all/active/downloading/seeding/stoppedUP/stoppedDL/stalledUP/stalledDL/completed/errored 等，默认 active；" +
			"limit 默认 50、最大 2000（0 表示全量）",
		Annotations: &sdkmcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *sdkmcp.CallToolRequest, in struct {
		Filter   string `json:"filter,omitempty" jsonschema:"任务状态过滤，默认 active"`
		Sort     string `json:"sort,omitempty" jsonschema:"排序字段（qB 字段名），默认 added_on"`
		Reverse  string `json:"reverse,omitempty" jsonschema:"是否倒序，true/false，默认 true"`
		Category string `json:"category,omitempty" jsonschema:"按分类精确过滤（本地过滤）"`
		Tag      string `json:"tag,omitempty" jsonschema:"按标签过滤（任务标签里含该标签）"`
		Keyword  string `json:"keyword,omitempty" jsonschema:"按任务名关键词过滤（不区分大小写）"`
		Limit    *int   `json:"limit,omitempty" jsonschema:"返回条数，默认 50，最大 2000；0 表示全量"`
	}) (*sdkmcp.CallToolResult, Result, error) {
		list, err := s.listTorrents(in.Filter, in.Sort, in.Reverse)
		if err != nil {
			return s.result(nil, err)
		}
		if cat := strings.TrimSpace(in.Category); cat != "" {
			kept := make([]models.QBTorrent, 0, len(list))
			for _, t := range list {
				if t.Category == cat {
					kept = append(kept, t)
				}
			}
			list = kept
		}
		if tag := strings.TrimSpace(in.Tag); tag != "" {
			kept := make([]models.QBTorrent, 0, len(list))
			for _, t := range list {
				if hasTag(t.Tags, tag) {
					kept = append(kept, t)
				}
			}
			list = kept
		}
		if kw := strings.ToLower(strings.TrimSpace(in.Keyword)); kw != "" {
			kept := make([]models.QBTorrent, 0, len(list))
			for _, t := range list {
				if strings.Contains(strings.ToLower(t.Name), kw) {
					kept = append(kept, t)
				}
			}
			list = kept
		}
		total := len(list)
		limit := defaultListLimit
		if in.Limit != nil {
			limit = *in.Limit
			if limit > maxListLimit {
				limit = maxListLimit
			}
		}
		if limit > 0 && limit < len(list) {
			list = list[:limit]
		}
		return s.result(map[string]any{
			"filter": in.Filter, "total": total, "count": len(list), "items": list,
		}, nil)
	})

	sdkmcp.AddTool(s.srv, &sdkmcp.Tool{
		Name:        "torrents_stats",
		Description: "概览统计：全局上传/下载速度与限速、活动/下载/做种/暂停/停滞/异常任务计数",
		Annotations: &sdkmcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *sdkmcp.CallToolRequest, _ struct{}) (*sdkmcp.CallToolResult, Result, error) {
		out, err := s.statsPayload()
		return s.result(out, err)
	})

	sdkmcp.AddTool(s.srv, &sdkmcp.Tool{
		Name:        "torrent_get",
		Description: "读取单个任务详情：基础信息、当前上传限速（KB/s）与文件列表",
		Annotations: &sdkmcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *sdkmcp.CallToolRequest, in struct {
		Hash string `json:"hash" jsonschema:"任务 hash"`
	}) (*sdkmcp.CallToolResult, Result, error) {
		hash := strings.TrimSpace(in.Hash)
		if hash == "" {
			return s.result(nil, errors.New("缺少任务 hash"))
		}
		if s.d.QB == nil {
			return s.result(nil, errors.New("qBittorrent 客户端未配置"))
		}
		info, err := s.d.QB.GetTorrentInfo([]string{hash})
		if err != nil {
			return s.result(nil, err)
		}
		if len(info) == 0 {
			return s.result(nil, fmt.Errorf("任务不存在：%s", hash))
		}
		out := map[string]any{"torrent": info[0]}
		var warnings []string
		if lim, err := s.d.QB.GetUploadLimit(hash); err != nil {
			warnings = append(warnings, "读取上传限速失败："+err.Error())
		} else {
			kb := 0
			if lim > 0 {
				kb = int(lim) / 1024
			}
			out["uploadLimitKB"] = kb
		}
		if files, err := s.d.QB.GetTorrentFiles(hash); err != nil {
			warnings = append(warnings, "读取文件列表失败："+err.Error())
		} else {
			out["files"] = files
		}
		if len(warnings) > 0 {
			out["warnings"] = warnings
		}
		return s.result(out, nil)
	})

	sdkmcp.AddTool(s.srv, &sdkmcp.Tool{
		Name:        "rss_status",
		Description: "RSS 订阅运行状态：各 feed 的开关、最近拉取结果、命中/下载/失败计数与已见条目数",
		Annotations: &sdkmcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *sdkmcp.CallToolRequest, _ struct{}) (*sdkmcp.CallToolResult, Result, error) {
		feeds, err := s.rssStatus()
		if err != nil {
			return s.result(nil, err)
		}
		return s.result(map[string]any{"feeds": feeds}, nil)
	})

	sdkmcp.AddTool(s.srv, &sdkmcp.Tool{
		Name:        "filemgr_audit",
		Description: "文件变更审计记录（按时间倒序，最新在前），含旧名/新名/来源/状态",
		Annotations: &sdkmcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *sdkmcp.CallToolRequest, in struct {
		Offset int `json:"offset,omitempty" jsonschema:"偏移量，默认 0"`
		Limit  int `json:"limit,omitempty" jsonschema:"返回条数，默认 50，最大 500"`
	}) (*sdkmcp.CallToolResult, Result, error) {
		if s.d.FileMgr == nil {
			return s.result(nil, errors.New("文件管理模块未加载"))
		}
		offset := in.Offset
		if offset < 0 {
			offset = 0
		}
		limit := in.Limit
		if limit <= 0 {
			limit = 50
		}
		if limit > 500 {
			limit = 500
		}
		entries, total := s.d.FileMgr.AuditList(offset, limit)
		return s.result(map[string]any{"entries": entries, "total": total}, nil)
	})

	sdkmcp.AddTool(s.srv, &sdkmcp.Tool{
		Name:        "filemgr_rename_preview",
		Description: "按命名模板预览某任务的批量重命名计划（只读，不提交任何重命名）",
		Annotations: &sdkmcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *sdkmcp.CallToolRequest, in struct {
		Hash     string `json:"hash" jsonschema:"任务 hash"`
		Template string `json:"template" jsonschema:"重命名模板（见 filemgr 模板语法）"`
	}) (*sdkmcp.CallToolResult, Result, error) {
		if s.d.FileMgr == nil {
			return s.result(nil, errors.New("文件管理模块未加载"))
		}
		plan, err := s.d.FileMgr.PreviewBatch(strings.TrimSpace(in.Hash), in.Template)
		if err != nil {
			return s.result(nil, err)
		}
		return s.result(map[string]any{"plan": plan, "total": len(plan)}, nil)
	})

	sdkmcp.AddTool(s.srv, &sdkmcp.Tool{
		Name: "archive_search",
		Description: "归档检索：合并留存账本与 qB 当前任务的历史视图，可按关键词/分类/标签/状态/时间过滤，" +
			"状态取 pending/removed/inQb/archived 等（见归档模块 Status 常量）",
		Annotations: &sdkmcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *sdkmcp.CallToolRequest, in struct {
		Q        string `json:"q,omitempty" jsonschema:"关键词（匹配名称与保存路径，不区分大小写）"`
		Category string `json:"category,omitempty" jsonschema:"分类精确匹配"`
		Tag      string `json:"tag,omitempty" jsonschema:"标签匹配"`
		Status   string `json:"status,omitempty" jsonschema:"状态过滤（pending/removed/inQb 等）"`
		Pending  bool   `json:"pending,omitempty" jsonschema:"仅看已建档未移除的候选"`
		From     int64  `json:"from,omitempty" jsonschema:"完成时间下界（Unix 秒）"`
		To       int64  `json:"to,omitempty" jsonschema:"完成时间上界（Unix 秒）"`
		Sort     string `json:"sort,omitempty" jsonschema:"排序字段：name/size/addedOn/completedOn/removedAt"`
		Order    string `json:"order,omitempty" jsonschema:"asc/desc，默认 desc"`
		Offset   int    `json:"offset,omitempty" jsonschema:"偏移量，默认 0"`
		Limit    int    `json:"limit,omitempty" jsonschema:"返回条数，默认 50，最大 500"`
	}) (*sdkmcp.CallToolResult, Result, error) {
		if s.d.Archive == nil {
			return s.result(nil, errors.New("归档模块未加载"))
		}
		limit := in.Limit
		if limit <= 0 {
			limit = 50
		}
		if limit > 500 {
			limit = 500
		}
		q := archiveQuery(in.Q, in.Category, in.Tag, in.Status, in.Sort, in.Order, in.Pending,
			in.From, in.To, in.Offset, limit)
		live, ready, warming := s.archiveLiveTorrents()
		records, total := s.d.Archive.SearchHistory(q, live, ready)
		return s.result(map[string]any{
			"records": records, "total": total, "liveReady": ready, "liveWarming": warming,
		}, nil)
	})

	sdkmcp.AddTool(s.srv, &sdkmcp.Tool{
		Name:        "config_get",
		Description: "读取当前配置（密码、API Key、AI 通道 Key 与 Permute 令牌已掩码为 ********）",
		Annotations: &sdkmcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *sdkmcp.CallToolRequest, _ struct{}) (*sdkmcp.CallToolResult, Result, error) {
		if s.d.Config == nil {
			return s.result(nil, errors.New("配置管理器未加载"))
		}
		return s.result(maskedConfig(s.d.Config.Get()), nil)
	})
}

// registerWriteTools 注册写工具（仅 QBHIVE_MCP_WRITE 开启时）。
func (s *Server) registerWriteTools() {
	sdkmcp.AddTool(s.srv, &sdkmcp.Tool{
		Name:        "torrent_add",
		Description: "添加磁力/种子链接（magnet 或 http(s)，可多行）。已存在的同一任务按幂等成功返回；写操作，需先经用户确认",
		Annotations: &sdkmcp.ToolAnnotations{DestructiveHint: boolPtr(false)},
	}, func(_ context.Context, _ *sdkmcp.CallToolRequest, in struct {
		URLs     string `json:"urls" jsonschema:"magnet 或 http(s) 链接，可多行分隔"`
		SavePath string `json:"save_path,omitempty" jsonschema:"保存路径（可选）"`
		Category string `json:"category,omitempty" jsonschema:"分类（可选）"`
		Tags     string `json:"tags,omitempty" jsonschema:"标签（可选）"`
		Stopped  bool   `json:"stopped,omitempty" jsonschema:"添加后是否暂停"`
	}) (*sdkmcp.CallToolResult, Result, error) {
		urls := strings.TrimSpace(in.URLs)
		if urls == "" {
			return s.result(nil, errors.New("请填写磁力链接或种子地址"))
		}
		if len(urls) > 8192 {
			return s.result(nil, errors.New("链接过长"))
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
				return s.result(nil, errors.New("只支持 magnet 或 http(s) 链接"))
			}
		}
		if s.d.QB == nil {
			return s.result(nil, errors.New("qBittorrent 客户端未配置"))
		}
		if err := s.d.QB.AddTorrentURL(urls, in.SavePath, in.Category, in.Tags, in.Stopped); err != nil {
			if errors.Is(err, qb.ErrTorrentExists) {
				logger.Info.Printf("MCP 添加任务：链接已存在，qBittorrent 未重复添加")
				return s.result(map[string]any{"success": true, "message": "任务已存在，未重复添加"}, nil)
			}
			return s.result(nil, err)
		}
		s.mutated()
		n := 0
		for _, line := range strings.Split(urls, "\n") {
			if strings.TrimSpace(line) != "" {
				n++
			}
		}
		logger.Info.Printf("MCP 添加任务：%d 个链接", n)
		return s.result(map[string]any{
			"success": true, "message": "已提交到 qBittorrent", "count": n,
		}, nil)
	})

	sdkmcp.AddTool(s.srv, &sdkmcp.Tool{
		Name:        "torrent_action",
		Description: "控制单个任务：pause 暂停 / resume 恢复 / recheck 强制校验",
		Annotations: &sdkmcp.ToolAnnotations{DestructiveHint: boolPtr(false)},
	}, func(_ context.Context, _ *sdkmcp.CallToolRequest, in struct {
		Hash   string `json:"hash" jsonschema:"任务 hash"`
		Action string `json:"action" jsonschema:"操作：pause | resume | recheck"`
	}) (*sdkmcp.CallToolResult, Result, error) {
		hash := strings.TrimSpace(in.Hash)
		if hash == "" {
			return s.result(nil, errors.New("缺少任务 hash"))
		}
		if s.d.QB == nil {
			return s.result(nil, errors.New("qBittorrent 客户端未配置"))
		}
		var err error
		var msg string
		switch in.Action {
		case "pause":
			err, msg = s.d.QB.StopTorrents(hash), "任务已暂停"
		case "resume":
			err, msg = s.d.QB.StartTorrents(hash), "任务已恢复"
		case "recheck":
			err, msg = s.d.QB.Recheck(hash), "已开始强制校验"
		default:
			return s.result(nil, fmt.Errorf("未知操作：%s（支持 pause|resume|recheck）", in.Action))
		}
		if err != nil {
			return s.result(nil, err)
		}
		s.mutated()
		logger.Info.Printf("MCP 任务操作：%s → %s", in.Action, hash)
		return s.result(map[string]any{"success": true, "message": msg}, nil)
	})

	sdkmcp.AddTool(s.srv, &sdkmcp.Tool{
		Name:        "torrent_set_limit",
		Description: "设置单任务上传限速（KB/s）；0 表示不限速",
		Annotations: &sdkmcp.ToolAnnotations{DestructiveHint: boolPtr(false)},
	}, func(_ context.Context, _ *sdkmcp.CallToolRequest, in struct {
		Hash        string `json:"hash" jsonschema:"任务 hash"`
		UploadLimit int    `json:"upload_limit" jsonschema:"上传限速（KB/s）；0 表示不限速"`
	}) (*sdkmcp.CallToolResult, Result, error) {
		hash := strings.TrimSpace(in.Hash)
		if hash == "" {
			return s.result(nil, errors.New("缺少任务 hash"))
		}
		if in.UploadLimit < 0 {
			return s.result(nil, errors.New("上传限速不能为负数"))
		}
		var limit int64 = -1
		if in.UploadLimit > 0 {
			limit = int64(in.UploadLimit) * 1024
		}
		if s.d.QB == nil {
			return s.result(nil, errors.New("qBittorrent 客户端未配置"))
		}
		if err := s.d.QB.SetUploadLimit(hash, limit); err != nil {
			return s.result(nil, err)
		}
		return s.result(map[string]any{
			"success": true, "hash": hash, "uploadLimitKB": in.UploadLimit,
		}, nil)
	})

	sdkmcp.AddTool(s.srv, &sdkmcp.Tool{
		Name:        "torrent_set_meta",
		Description: "修改任务分类 / 标签（只传要改的字段，缺省字段保持不变）",
		Annotations: &sdkmcp.ToolAnnotations{DestructiveHint: boolPtr(false)},
	}, func(_ context.Context, _ *sdkmcp.CallToolRequest, in struct {
		Hash     string  `json:"hash" jsonschema:"任务 hash"`
		Category *string `json:"category,omitempty" jsonschema:"分类；传空字符串表示清除分类"`
		Tags     *string `json:"tags,omitempty" jsonschema:"标签（覆盖式设置）"`
	}) (*sdkmcp.CallToolResult, Result, error) {
		hash := strings.TrimSpace(in.Hash)
		if hash == "" {
			return s.result(nil, errors.New("缺少任务 hash"))
		}
		if in.Category == nil && in.Tags == nil {
			return s.result(nil, errors.New("没有需要修改的字段"))
		}
		if s.d.QB == nil {
			return s.result(nil, errors.New("qBittorrent 客户端未配置"))
		}
		if in.Category != nil {
			if err := s.d.QB.SetCategory([]string{hash}, strings.TrimSpace(*in.Category)); err != nil {
				return s.result(nil, fmt.Errorf("设置分类失败：%w", err))
			}
		}
		if in.Tags != nil {
			if err := s.d.QB.SetTags([]string{hash}, *in.Tags); err != nil {
				return s.result(nil, fmt.Errorf("设置标签失败：%w", err))
			}
		}
		s.mutated()
		logger.Info.Printf("MCP 任务元数据已更新：%s", hash)
		return s.result(map[string]any{"success": true, "message": "已更新"}, nil)
	})

	sdkmcp.AddTool(s.srv, &sdkmcp.Tool{
		Name: "torrent_delete",
		Description: "移除任务。默认只移除任务、保留磁盘文件；delete_files=true 连文件一起删除（不可逆）。" +
			"必须先调用一次不带 confirm 获取预览，确认后传 confirm=true 才执行",
		Annotations: &sdkmcp.ToolAnnotations{DestructiveHint: boolPtr(true)},
	}, func(_ context.Context, _ *sdkmcp.CallToolRequest, in struct {
		Hash        string `json:"hash" jsonschema:"任务 hash"`
		DeleteFiles bool   `json:"delete_files,omitempty" jsonschema:"是否同时删除磁盘文件（不可逆）"`
		Confirm     bool   `json:"confirm,omitempty" jsonschema:"确认执行；不传只返回预览，不做任何修改"`
	}) (*sdkmcp.CallToolResult, Result, error) {
		hash := strings.TrimSpace(in.Hash)
		if hash == "" {
			return s.result(nil, errors.New("缺少任务 hash"))
		}
		if s.d.QB == nil {
			return s.result(nil, errors.New("qBittorrent 客户端未配置"))
		}
		if !in.Confirm {
			preview := map[string]any{
				"dryRun":      true,
				"hash":        hash,
				"deleteFiles": in.DeleteFiles,
				"message":     "未执行任何操作：确认后将移除任务（磁盘文件保留）。请向用户确认后传 confirm=true",
			}
			if in.DeleteFiles {
				preview["message"] = "未执行任何操作：确认后将删除任务及磁盘文件（不可逆）。请向用户确认后传 confirm=true"
			}
			if info, err := s.d.QB.GetTorrentInfo([]string{hash}); err == nil && len(info) > 0 {
				preview["torrent"] = compact(info[:1])[0]
			} else {
				preview["warning"] = "未能读取任务详情（可能不存在或 qB 暂不可用）"
			}
			return s.result(preview, nil)
		}
		if err := s.d.QB.DeleteTorrents([]string{hash}, in.DeleteFiles); err != nil {
			return s.result(nil, err)
		}
		s.mutated()
		if in.DeleteFiles {
			logger.Warn.Printf("MCP 任务已删除（含磁盘文件）：%s", hash)
		} else {
			logger.Info.Printf("MCP 任务已移除（保留文件）：%s", hash)
		}
		msg := "任务已移除，磁盘文件保留"
		if in.DeleteFiles {
			msg = "任务与磁盘文件已删除"
		}
		return s.result(map[string]any{"success": true, "message": msg}, nil)
	})

	sdkmcp.AddTool(s.srv, &sdkmcp.Tool{
		Name:        "rss_force",
		Description: "立即触发一次 RSS 拉取（对所有启用的订阅源）",
		Annotations: &sdkmcp.ToolAnnotations{DestructiveHint: boolPtr(false)},
	}, func(_ context.Context, _ *sdkmcp.CallToolRequest, _ struct{}) (*sdkmcp.CallToolResult, Result, error) {
		if s.d.RSS == nil {
			return s.result(nil, errors.New("RSS 模块未加载"))
		}
		s.d.RSS.ForceFetch()
		return s.result(map[string]any{"success": true, "message": "RSS fetch triggered"}, nil)
	})

	sdkmcp.AddTool(s.srv, &sdkmcp.Tool{
		Name: "rss_reset",
		Description: "清空指定 feed（feed_id）或全部（feed_id 留空）的已见记录并立即重新拉取。" +
			"历史条目会被按当前规则重新评估，可能触发重复下载——必须先预览，确认后传 confirm=true",
		Annotations: &sdkmcp.ToolAnnotations{DestructiveHint: boolPtr(true)},
	}, func(_ context.Context, _ *sdkmcp.CallToolRequest, in struct {
		FeedID  string `json:"feed_id,omitempty" jsonschema:"订阅源 ID；留空表示全部"`
		Confirm bool   `json:"confirm,omitempty" jsonschema:"确认执行；不传只返回预览"`
	}) (*sdkmcp.CallToolResult, Result, error) {
		if s.d.RSS == nil {
			return s.result(nil, errors.New("RSS 模块未加载"))
		}
		feedID := strings.TrimSpace(in.FeedID)
		if !in.Confirm {
			scope := "全部订阅源"
			if feedID != "" {
				scope = "订阅源 " + feedID
			}
			return s.result(map[string]any{
				"dryRun":  true,
				"feedId":  feedID,
				"message": "未执行任何操作：将清空" + scope + "的已见记录并立即重新拉取，历史条目可能被重新下载。请向用户确认后传 confirm=true",
			}, nil)
		}
		if feedID == "" {
			s.d.RSS.ResetAll()
		} else {
			s.d.RSS.ResetFeed(feedID)
		}
		s.d.RSS.ForceFetch()
		return s.result(map[string]any{"success": true, "feedId": feedID, "message": "RSS seen reset, fetch triggered"}, nil)
	})

	sdkmcp.AddTool(s.srv, &sdkmcp.Tool{
		Name: "filemgr_rename_apply",
		Description: "按模板执行批量重命名（写入审计日志，可回退）。会先返回重命名计划预览，" +
			"确认后传 confirm=true 才真正提交",
		Annotations: &sdkmcp.ToolAnnotations{DestructiveHint: boolPtr(true)},
	}, func(_ context.Context, _ *sdkmcp.CallToolRequest, in struct {
		Hash     string `json:"hash" jsonschema:"任务 hash"`
		Template string `json:"template" jsonschema:"重命名模板"`
		Confirm  bool   `json:"confirm,omitempty" jsonschema:"确认执行；不传只返回预览"`
	}) (*sdkmcp.CallToolResult, Result, error) {
		if s.d.FileMgr == nil {
			return s.result(nil, errors.New("文件管理模块未加载"))
		}
		hash := strings.TrimSpace(in.Hash)
		if hash == "" {
			return s.result(nil, errors.New("缺少任务 hash"))
		}
		plan, err := s.d.FileMgr.PreviewBatch(hash, in.Template)
		if err != nil {
			return s.result(nil, err)
		}
		if !in.Confirm {
			return s.result(map[string]any{
				"dryRun": true, "hash": hash, "total": len(plan), "plan": plan,
				"message": "未执行任何操作：请把上述旧名→新名清单给用户确认，确认后传 confirm=true 执行",
			}, nil)
		}
		n, err := s.d.FileMgr.ApplyBatchRename(hash, in.Template)
		if err != nil {
			return s.result(nil, err)
		}
		s.mutated()
		logger.Info.Printf("MCP 批量重命名：%s 提交 %d 条", hash, n)
		return s.result(map[string]any{
			"success": true, "applied": n, "plan": plan,
			"message": fmt.Sprintf("已提交 %d 条重命名，可在审计日志确认或回退", n),
		}, nil)
	})

	sdkmcp.AddTool(s.srv, &sdkmcp.Tool{
		Name:        "filemgr_rollback",
		Description: "按审计记录 ID 回退一次文件重命名（new → old）。必须先预览，向用户确认后传 confirm=true",
		Annotations: &sdkmcp.ToolAnnotations{DestructiveHint: boolPtr(true)},
	}, func(_ context.Context, _ *sdkmcp.CallToolRequest, in struct {
		ID      string `json:"id" jsonschema:"审计记录 ID"`
		Confirm bool   `json:"confirm,omitempty" jsonschema:"确认执行；不传只返回预览"`
	}) (*sdkmcp.CallToolResult, Result, error) {
		if s.d.FileMgr == nil {
			return s.result(nil, errors.New("文件管理模块未加载"))
		}
		id := strings.TrimSpace(in.ID)
		if id == "" {
			return s.result(nil, errors.New("缺少审计记录 ID"))
		}
		if !in.Confirm {
			out := map[string]any{
				"dryRun":  true,
				"id":      id,
				"message": "未执行任何操作：确认后将把该记录的新文件名回退为旧文件名。请向用户确认后传 confirm=true",
			}
			if entry, ok := s.findAuditEntry(id); ok {
				out["entry"] = entry
			}
			return s.result(out, nil)
		}
		if err := s.d.FileMgr.RollbackAudit(id); err != nil {
			return s.result(nil, err)
		}
		s.mutated()
		logger.Info.Printf("MCP 回退文件重命名：审计记录 %s", id)
		return s.result(map[string]any{
			"success": true,
			"message": "回退已提交，文件名将在 qBittorrent 处理后恢复",
		}, nil)
	})
}

// findAuditEntry 在最近 500 条审计记录中查找指定 ID，供回退预览展示旧名/新名。
// auditEntry 是 filemgr 未导出类型，经 JSON 转成通用 map 再按键比对 ID。
func (s *Server) findAuditEntry(id string) (any, bool) {
	entries, _ := s.d.FileMgr.AuditList(0, 500)
	data, err := json.Marshal(entries)
	if err != nil {
		return nil, false
	}
	var list []map[string]any
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, false
	}
	for _, e := range list {
		if v, _ := e["id"].(string); v == id {
			return e, true
		}
	}
	return nil, false
}

func hasTag(tags, want string) bool {
	want = strings.ToLower(strings.TrimSpace(want))
	if want == "" {
		return true
	}
	for _, t := range strings.Split(tags, ",") {
		if strings.ToLower(strings.TrimSpace(t)) == want {
			return true
		}
	}
	return false
}
