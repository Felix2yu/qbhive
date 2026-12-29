package mcp

import (
	"context"
	"fmt"
	"strings"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// registerPrompts 注册面向用户的提示词模板（斜杠命令），把只读工具串成
// 「先诊断/预览、经用户确认、再执行」的安全工作流。
func (s *Server) registerPrompts() {
	s.srv.AddPrompt(&sdkmcp.Prompt{
		Name:        "triage_stalled",
		Title:       "停滞任务排查",
		Description: "分析停滞/零速任务的原因（无做种、限速、分类标签、tracker 异常等），给出逐项处置建议；执行前先确认。",
	}, s.promptTriageStalled)

	s.srv.AddPrompt(&sdkmcp.Prompt{
		Name:        "cleanup_filenames",
		Title:       "清理文件名",
		Description: "对指定任务按模板预览批量重命名，逐项确认后再执行；可查审计日志并回退。",
		Arguments: []*sdkmcp.PromptArgument{{
			Name:        "hash",
			Description: "任务 hash；不填则先列出活跃任务让用户选择",
		}, {
			Name:        "template",
			Description: "重命名模板；不填则先结合任务名与现有文件名给出建议模板",
		}},
	}, s.promptCleanupFilenames)

	s.srv.AddPrompt(&sdkmcp.Prompt{
		Name:        "rss_rule_suggest",
		Title:       "RSS 规则建议",
		Description: "根据各订阅源的拉取结果与当前规则配置，诊断未命中/失败原因并给出规则调整建议（本服务不写配置）。",
	}, s.promptRSSRuleSuggest)
}

func promptArg(req *sdkmcp.GetPromptRequest, name string) string {
	if req == nil || req.Params == nil {
		return ""
	}
	return strings.TrimSpace(req.Params.Arguments[name])
}

func promptResult(desc, text string) *sdkmcp.GetPromptResult {
	return &sdkmcp.GetPromptResult{
		Description: desc,
		Messages: []*sdkmcp.PromptMessage{{
			Role:    "user",
			Content: &sdkmcp.TextContent{Text: text},
		}},
	}
}

func (s *Server) promptTriageStalled(_ context.Context, _ *sdkmcp.GetPromptRequest) (*sdkmcp.GetPromptResult, error) {
	return promptResult("停滞任务排查", `请排查 QBHive 中停滞或零速的任务。诊断阶段只读，任何写操作都要先向用户确认。

步骤：
1. 用 torrents_stats 看全局速度、限速与停滞/异常任务计数。
2. 用 torrents_list 分别取 filter=stalledDL、stalledUP（必要时加 filter=completed 或 keyword 过滤），
   重点看：progress、seeds/peers、ratio、tracker、category/tags、dlspeed/upspeed、added_on。
3. 对可疑任务用 torrent_get 读详情与文件列表，必要时用 archive_search 看它是否反复被重下。
4. 按常见原因归类（每条给出依据字段）：
   - 无做种（seeds=0 且 progress 停滞）；
   - tracker 不可达或为私有站（看 tracker 域名与 peers）；
   - 磁盘空间/文件缺失（state 为 missingFiles/error）；
   - 限速卡住（全局或单任务限速：torrent_get 的 uploadLimitKB 与 stats 的限速）。
5. 输出表格化结论：任务名、hash 前 8 位、状态、判断原因、建议动作（如暂停/恢复/校验/删除保留文件/调整限速）。
不要直接执行；如用户同意，再调用 torrent_action / torrent_set_limit / torrent_delete 等写工具
（写工具需要 QBHIVE_MCP_WRITE=1；删除需先确认再传 confirm=true）。`), nil
}

func (s *Server) promptCleanupFilenames(_ context.Context, req *sdkmcp.GetPromptRequest) (*sdkmcp.GetPromptResult, error) {
	hash := promptArg(req, "hash")
	template := promptArg(req, "template")

	var b strings.Builder
	b.WriteString("请帮用户清理某个任务的下载站冗余文件名。修改文件名前必须先展示预览并取得确认。\n\n")
	b.WriteString("步骤：\n")
	if hash == "" {
		b.WriteString("1. 用户未指定任务：先用 torrents_list（默认 active）列出任务，请用户选择目标 hash。\n")
	} else {
		fmt.Fprintf(&b, "1. 目标任务 hash：%s。用 torrent_get 查看当前文件名。\n", hash)
	}
	if template == "" {
		b.WriteString("2. 用户未给模板：根据文件名里常见的前缀/后缀（如网站域名、发布组标记、重复分隔符）提出 1-2 个候选模板，请用户选择。\n")
	} else {
		fmt.Fprintf(&b, "2. 使用模板：%s\n", template)
	}
	b.WriteString(`3. 用 filemgr_rename_preview 获取重命名计划，逐条列出「旧名 → 新名」；若计划为空说明无需清理。
4. 明确请用户确认后才调用 filemgr_rename_apply 并传 confirm=true；该工具也自带预览，未传 confirm 不会执行。
5. 执行后可调用 filemgr_audit 查看提交结果；若用户要求撤销，用 filemgr_rollback（先预览，确认后 confirm=true）。
注意：写工具需要服务端开启 QBHIVE_MCP_WRITE=1；若工具不存在，请提示用户开启后重启。不要一次性批量处理多个任务。`)
	return promptResult("清理文件名", b.String()), nil
}

func (s *Server) promptRSSRuleSuggest(_ context.Context, _ *sdkmcp.GetPromptRequest) (*sdkmcp.GetPromptResult, error) {
	return promptResult("RSS 规则建议", `请根据 QBHive 的 RSS 运行情况给出订阅规则调整建议。全程只读，本服务不提供配置写入工具。

步骤：
1. 用 rss_status（或资源 qbhive://rss/status）查看每个 feed 的 enabled、lastOk、lastError、
   itemCount、matched、downloaded、failed 与已见条目数。
2. 用 config_get 查看当前 RSS 配置中的 feeds 与 rules（包含 include/exclude 正则与模式）。
3. 分析并输出（每条给出对应数据依据）：
   - 拉取失败或最近无成功记录的 feed：给出可能原因（URL、鉴权、解析错误）与排查步骤；
   - 长时间 itemCount 高但 matched=0 的 feed：结合规则给出放宽/收紧建议；
   - failed 计数高的条目：是提交 qB 失败（重复、磁链异常）还是规则过宽；
   - 规则冲突或过于宽泛的正则建议（说明会匹配哪些标题示例）。
4. 明确提醒：规则修改需要在 Web 设置页保存；保存后可用 rss_force 立即拉取（写工具，需用户确认）。
不要捏造未在数据中出现的条目或计数。`), nil
}
