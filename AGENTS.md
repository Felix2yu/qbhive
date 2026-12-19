# AGENTS.md（qbhive）

跨仓库契约以 `Felix2yu/.github` 为准，尤其是 `docs/api-contract.md`、`docs/backup.md`、
`docs/makefile.md`、`docs/build-script.md`。

## 项目概览

qbhive 是 qBittorrent 的 Web 管理面板与自动化工具箱：任务查看、RSS 自动下载、通知、
限速与文件整理。Go 1.27 单二进制（Gin），前端为原生 HTML/CSS/JS（无 Node 构建链），
配置与账本落在 `config.json` 及同目录的 JSONL/JSON 文件。

## 目录

- `cmd/server/`：唯一 main 包
- `internal/web/`：HTTP 路由、鉴权中间件、静态资源与页面接口
- `internal/qbittorrent/`：qBittorrent WebUI API v2 客户端（仅支持 5.x）
- `internal/rss/`、`internal/scheduler/`、`internal/notifier/`：RSS 规则、定时调度、apprise 通知
- `internal/filemgr/`：文件整理与命名清洗
- `internal/proxy/`、`internal/archive/`、`internal/limiter/`、`internal/stalled/` 等：辅助能力
- `web/static/`：前端源码与 Hive Console 共享组件（`ui.js`）
- `scripts/magnet-handler/`：磁力链接处理脚本
- `config.json`、`data/`：默认配置与运行数据；不要把本机数据提交进仓库

## 命令

```bash
make build   # 构建二进制
make dev     # 开发调试
make test    # 运行测试
make lint    # vet / 静态检查
make fmt     # gofmt
make docker  # 构建镜像
make clean
```

## HTTP 契约

- 存量路径统一 `/api` 前缀（Gin `:id` 保持现状）；不要为统一而改名。
- 必须保留免鉴权 `GET /healthz`（`/api/ping` 为存量别名）。
- 鉴权令牌来自 `QBHIVE_TOKEN`；管理面未配置令牌时的放行行为保持显式，不静默扩大写权限。
- 错误体保持本仓现有 JSON 信封；5xx 不回传内部错误细节或驱动原文。
- 环境变量统一 `QBHIVE_` 前缀（`QBHIVE_CONFIG`、`QBHIVE_WEB`、`QBHIVE_TOKEN` 等）。

## 改动后自查

1. `gofmt -l ./cmd ./internal` 无输出
2. `go vet ./...`
3. `go test ./...`
4. 前端改动同步检查 `web/static` 页面与移动端布局；保持 Hive Console 设计 token

## 不要做

- 不要引入 Node/打包器依赖到前端构建链。
- 不要破坏对 qBittorrent 5.x API 的兼容（stop/start、`stopped` 状态与 filter）。
- 不要把 `err.Error()` 或驱动原文拼进 5xx 响应体。
