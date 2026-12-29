package mcp

import (
	"context"
	"encoding/json"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// registerResources 暴露只读资源：活跃任务、RSS 运行状态与最近文件变更审计。
func (s *Server) registerResources() {
	s.srv.AddResource(&sdkmcp.Resource{
		URI:         "qbhive://torrents/active",
		Name:        "active_torrents",
		Title:       "活跃任务",
		Description: "当前有传输速度的 qBittorrent 任务（精简字段，最多 200 条）",
		MIMEType:    "application/json",
	}, func(_ context.Context, req *sdkmcp.ReadResourceRequest) (*sdkmcp.ReadResourceResult, error) {
		list, err := s.listTorrents("active", "", "")
		if err != nil {
			return nil, err
		}
		if len(list) > 200 {
			list = list[:200]
		}
		return jsonResource(req.Params.URI, map[string]any{
			"total": len(list), "items": compact(list),
		})
	})

	s.srv.AddResource(&sdkmcp.Resource{
		URI:         "qbhive://rss/status",
		Name:        "rss_status",
		Title:       "RSS 运行状态",
		Description: "各订阅源开关、最近拉取结果与命中/下载/失败计数",
		MIMEType:    "application/json",
	}, func(_ context.Context, req *sdkmcp.ReadResourceRequest) (*sdkmcp.ReadResourceResult, error) {
		feeds, err := s.rssStatus()
		if err != nil {
			return nil, err
		}
		return jsonResource(req.Params.URI, map[string]any{"feeds": feeds})
	})

	s.srv.AddResource(&sdkmcp.Resource{
		URI:         "qbhive://audit/recent",
		Name:        "recent_audit",
		Title:       "最近文件变更",
		Description: "最近 20 条文件重命名审计记录（旧名/新名/来源/状态）",
		MIMEType:    "application/json",
	}, func(_ context.Context, req *sdkmcp.ReadResourceRequest) (*sdkmcp.ReadResourceResult, error) {
		if s.d.FileMgr == nil {
			return jsonResource(req.Params.URI, map[string]any{
				"entries": []any{}, "total": 0, "warning": "文件管理模块未加载",
			})
		}
		entries, total := s.d.FileMgr.AuditList(0, 20)
		return jsonResource(req.Params.URI, map[string]any{
			"entries": entries, "total": total,
		})
	})
}

func jsonResource(uri string, v any) (*sdkmcp.ReadResourceResult, error) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, err
	}
	return &sdkmcp.ReadResourceResult{
		Contents: []*sdkmcp.ResourceContents{{
			URI: uri, MIMEType: "application/json", Text: string(b),
		}},
	}, nil
}
