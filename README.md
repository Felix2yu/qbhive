# QBHive

qBittorrent 的 Web 管理面板与自动化工具箱：一个单二进制、零外部依赖的 Go 服务，自带网页前端，
把「看任务、订 RSS、发通知、控限速、整理文件」这几件事集中到一个界面里。

- 后端：Go + [Gin](https://github.com/gin-gonic/gin)，`CGO_ENABLED=0` 纯静态二进制
- 前端：原生 HTML/CSS/JS，构建时随二进制一同打包，无需 Node 工具链；`web/static/ui.js`
  是全站共享的 Hive Console 设计系统组件层
- 界面：桌面侧栏工作区 + 移动端底部导航，暗色 / 亮色 / 跟随系统三套主题，七个页面共用
  同一套间距、字体层级、控件与交互反馈
- 对接：qBittorrent WebUI API v2，**仅支持 qBittorrent 5.x**（stop/start 端点、`stopped` 状态与 filter；
  不兼容 4.x 的 pause/resume 端点），支持 Cookie 登录与 v5.2.0+ 的 API Key

## 功能

### 概览
- 六块实时指标卡：下载中 / 做种中 / 停滞 / 停止未完成 / 已完成 / 异常
- 上下行吞吐卡片，显示当前速度与全局限速的占用比例
- 最近活跃任务列表，后台静默刷新不打断操作

### 任务
- 状态筛选（活跃 / 下载中 / 做种中 / 已完成 / 全量等）、Top N、关键字搜索（名称 / 分类 / 标签）
- 前端分页，数千条任务也能流畅浏览；窄屏下表格横向滚动，名称列始终保留
- 行内图标操作：暂停 / 继续、强制校验、改分类与标签、上传限速、移除任务

### RSS 自动下载
- 多订阅源管理，可单独启停；支持可选代理
- 每个源下多条规则：关键词 / 正则两种模式，包含 + 排除表达式
- 命中后自动提交 qBittorrent，可指定保存路径、分类、标签、上传限速
- 条目去重持久化（`data/rss_seen.json`），首次接入源只记录不下载（快照模式）
- 运行状态面板：最近拉取时间 / 成功与否 / 条目数 / 命中数 / 提交数 / 最近 100 条处理记录
- 支持强制立即拉取、重置单个或全部源的去重状态

### 完成通知
- 基于 [Apprise-Go](https://github.com/unraid/apprise-go)，一行一个 URL 即可接入上百种渠道
  （Telegram / Discord / Slack / 企业微信 / 邮件 / Gotify / Bark ...）
- 每 10 秒扫描完成事件，已通知哈希持久化到 `data/finished.json`，重启不重发
- 可在设置页勾选通知正文包含的字段（任务名 / 大小 / 分类 / 时间 / 路径 / 标签 / Hash）
- 支持一键发送测试通知

### 限速规则
- 按正则匹配任务名称，批量下发上传限速
- 可选按分享比率连续压速：比率超过目标后，限速按「基准 × 目标 ÷ 实际比率」下降，最低 1 KB/s
- 只对「限速值发生变化」的任务调用 qB API，避免无效请求；比率压速另有 10% 迟滞带，比率小幅漂移不重复下发

### 文件管理（自动归档 & 文件名清理）
- **单文件自动归档**：下载完成后若内容目录（5.x `content_path`，回退 `savePath/任务名`）下只有一个文件，自动上移到保存路径并清理空目录
- 对全部完成做种态生效（stoppedUP / uploading / stalledUP / queuedUP / forcedUP），不依赖「完成即暂停」设置；校验中（checkingUP）暂缓
- 优先走 qB 的 `renameFile` API（保持做种一致性），失败时回退本地 `os.Rename`；qB 的磁盘移动是异步的，提交后不立即删目录，留待下一轮确认目录已空再清理，避免误删尚未移动的文件
- **文件名自动清理**：自动识别并移除下载站附加的域名水印（`www.xxx.com - ` 前缀、`[xxx.com]`/`【xxx.com】` 括号、`@xxx.com` 后缀等）与 emoji / 颜文字装饰（🔥★♥、`(◕‿◕)`、`(╯°□°）╯` 等）；带域名合法性启发式（不误删 `S01E01`、`v1.2.3`、`Movie.2023.GER`），含实文字的括号组（`(2023)`、`【4K】`、假名/韩文）不受影响，覆盖种子内全部文件名与顶层目录名；内置规则 + 自定义正则
- **AI 格式化**（可选）：正则清洗后调用 OpenAI 兼容接口二次美化文件名，支持本地（Ollama 等）与云端多通道切换、自定义提示词；每任务只调用一次，失败自动降级为仅正则清洗
- **安全护栏**：保留扩展名、结果非空、不含非法字符；目标已存在时自动加 `_hash8` 兜底名，仍冲突则跳过——**任何情况下绝不覆盖、不删除已有文件**
- **审计与回退**：每次自动重命名记录在 `data/filemgr_audit.jsonl`，网页「文件」页可查看（时间 / 任务 / 变更 / 方式 / 状态）并一键回退
- **转码后处理**（下载完成即转码一次）：按 qB 报告的任务文件列表，对每个命中白名单的视频文件各处理一次。
  支持两种执行方式：**命令行**（典型是调用 macOS 快捷指令）或 **Permute MCP**（直接提交给本机 Permute 的
  MCP 服务，产物路径由 MCP 返回）；可按任务的**分类 / 标签**过滤（包含 + 排除），全服务同时只跑一条转码任务、
  其余文件排队，任务在后台异步执行、不阻塞扫描，失败退避重试 2 次后放弃，已派发的文件不会重复跑（重启同样）；
  设置页可填测试路径「运行一次」验证配置本身
- **批量重命名（模板）**：「文件」页选任务 → 输入模板 → 预览 → 执行。变量：`{date}` 完成日期、
  `{type}` 类型分类（video/audio/image/archive/doc/other）、`{index}` 任务内序号、
  `{orig}` 原文件名、`{title}` 任务名；仅重命名文件名（扩展名保留），目录名不变；
  执行时按当前文件列表重新计算，同样写入审计日志、可回退

### 转码后处理（命令行示例：Permute 快捷指令）

下载完成后，对该任务文件列表里每个命中白名单的视频文件各跑一条 shell 命令。设置页
「文件管理 → 转码后处理」里填：

```
命令：/usr/bin/shortcuts run "Permute HEVC 50%缩放" -i "$FILE"
```

⚠️ 快捷指令名必须与 `shortcuts list` 输出**逐字符一致**（空格、半全角都算），
差一个空格就会报「找不到快捷指令」。拿不准就先在终端跑 `shortcuts list` 对照。

- 目标从哪来：以 qB 的 `/torrents/files`（任务自己的文件列表）为准，不翻目录猜路径。
  文件散在共享分类根（几百个任务挤在同一个目录）时，也只有 qB 知道哪些文件属于本任务；
  文件绝对路径 = `save_path` + qB 报出的相对路径（拼接后会校验没越出 `save_path`）
- 一个种子里多个视频**逐个派发**：每轮扫描最多交出一个文件，且全服务同时只跑一条命令，
  其余文件在后面的轮次里排队（转码吃满 CPU 与磁盘带宽，并发跑只会互相拖慢）
- 归档在途时让路：qB 的 `renameFile` 磁盘移动是异步的，原目录还没清空就先不转，
  等文件到了最终路径才派发，不会出现「先转码后移动」拿错路径的情况
- 文件还挂在 libtorrent 的未完成临时名（尾缀 `.!qB`）、或磁盘上暂时取不到时，
  只算「这一轮没落齐」，下轮再看；连续 20 轮都拿不到才放弃这个任务
- 派发过的文件记在 `filemgr_clean.json` 的 `postDispatched` 里，重启不会把同一个文件再转一遍
- 命令走 `sh -c`，可以自己写引号、管道；`$FILE` 是文件的绝对路径（务必带双引号，
  路径含空格/中文才安全），也可以用 `{file}` 占位符（自动加单引号，同样安全）
- 后台异步执行，不阻塞扫描；`timeout` 是**总预算**（含重试），`0` 表示不限
- 「扩展名白名单」建议填 `mov,m4v,mkv,mp4`，只有视频才转码
- **分类 / 标签过滤**（`categoryInclude`/`categoryExclude`/`tagInclude`/`tagExclude`、
  不区分大小写，多条之间用逗号分隔——`, ， 、 ; ； |` 与换行都算分隔符）：对**整个任务**生效，
  被挡掉的任务连 `/torrents/files` 都不会请求。
  包含名单留空即不过滤；非空时**未分类 / 无标签的任务不命中任何包含名单**（会被跳过）。
  标签命中**任意一个**即算，不要求全部。同一个任务同时命中包含与排除时**排除优先**。
- 过滤结果是持久化的（`filemgr_clean.json` 里记 `postDone` + 当时的名单指纹），但**改了名单就会重扫历史
  任务**：先前被挡掉、漏转的会补转，已经转过的不会重转（按 `postDispatched` 的文件级去重），
  无需重启、无需手改状态文件。因此「先按分类过滤、后来想放宽」是可逆的；反过来收紧名单也只影响之后
  还会被转的文件，已经转出来的产物不会撤回
- 首次接入先填测试路径点「运行一次」，只验证命令本身，不做任何清理。「测试运行」还可以填
  **模拟分类 / 标签**：值会原样交给命令的 `$CATEGORY` / `$TAGS`，用来验证脚本里按分类、标签
  分派的分支；结果里同时回报「按当前名单这一组会不会被转码」（只是回报，命令照样跑）

**按标签分派不同快捷指令**：任务在 qB 里的分类与标签已经直接交给脚本了
（`$CATEGORY`、`$TAGS`——逗号分隔的标签原值，无标签时为空串），按种子标签二选一就用它们，
不必去读文件元数据：

```sh
#!/bin/sh
case ",$TAGS," in
  *,videoai*) exec /usr/bin/shortcuts run "Permute HEVC 50%缩放" -i "$1" ;;
esac
exec /usr/bin/shortcuts run "Permute HEVC" -i "$1"
```

需要按**视频元数据**（写进容器里的标签）决定用哪个快捷指令时，别把判断塞进单行命令里，
写成脚本更可维护（qbhive 的命令栏填 `~/bin/xxx.sh "$FILE"` 即可）。例如按 `videoai` 标签二选一：

```sh
#!/bin/sh
# 有 videoai 标签 → 缩放到 50%；没有 → 保持原分辨率
tag=$(/opt/homebrew/bin/ffprobe -v error -show_format -select_streams v:0 -show_streams \
        -of default=nw=1 "$1" 2>/dev/null | grep -i -m1 -E '^(TAG:)?videoai=' | sed 's/^[^=]*=//')
if [ -n "$tag" ]; then exec /usr/bin/shortcuts run "Permute HEVC 50%缩放" -i "$1"; fi
exec /usr/bin/shortcuts run "Permute HEVC" -i "$1"
```

两个容易踩的点：

- **键名形态因容器而异**，匹配要兼容：mkv 的标签会被规范化成大写（ffprobe 输出
  `TAG:VIDEOAI=1`），mov/mp4 的 udta 里则保持原样小写（`TAG:videoai=Enhanced using ...`，
  值里常含空格与分号）。正则要大小写不敏感、`TAG:` 前缀可有可无。
  另外 **ffmpeg 自己写不进 udta 自定义标签**（`-metadata videoai=1` 对 mp4/mov 无效），
  但 AI 增强类工具写进去的能被 ffprobe 正常读到——所以「mp4/mov 读不到标签」不能一概而论，
  要以文件实际元数据为准（`ffprobe -show_format 文件名 | grep -i videoai`）。
- macOS 的 `/bin/sh`（bash 3.2）在 `set -u` 下会把 `"$NAME"「` 这种**紧跟全角标点**的
  变量引用当成 `NAME「` 报 `unbound variable`，变量后接中文标点一律写 `${NAME}`。

**按大小清理（可选，默认关闭）**：转码成功后比较「产物 vs 原片」——产物更小就删原片
保留产物，产物更大就保留原片并删产物。命令行模式下产物要同时满足「与原片同目录、
**与原片同名**（只换扩展名）、mtime 不早于命令开始时刻」才被认下来；Permute MCP 模式
直接用 MCP 返回的产物路径。找不到可用产物就不动任何文件；产物小于原片 5%（疑似半成品）
时两边都不删。
加「同名」这条是因为文件可能散在共享分类根：只按「同目录 + 新文件」认产物，
会把别的任务刚下完的片子当成产物，进而删掉原片或删掉别人的文件。
删除会写进「文件」页审计日志（状态 `已删除`，不可回退）。⚠️ 删掉原片会让 qB 认为种子缺文件，
留下的任务壳由下文「任务移除与留存账本」清掉。

**删除前校验（默认开启，硬闸门）**：单看体积判断「转码成功」是不够的——转码被中断、
封装损坏时命令照样返回 0，只留一个同样更小的坏文件，按大小判定就会拿坏文件顶掉完好的
原片。开启后删原片**必须**同时满足：

- 本机能找到 `ffprobe`（`probePath` 指定，否则按 `PATH → /opt/homebrew/bin →
  /usr/local/bin → /usr/bin` 自动探测；Homebrew 装的 ffmpeg 不在启动程序的 shell 的
  PATH 里时，把绝对路径填进 `probePath`）
- 产物能被 ffprobe 解出视频流（校验日志会打出编码与分辨率）
- 产物体积在「原片 5% ~ 原片大小」之间

校验器缺失或产物校验不通过时，**一个文件都不删**（原片完整保留，日志里写明原因）。
未通过校验的产物也保留，不做二次删除——「删不掉的视频」比「多一个占空间的文件」安全。
关闭该选项（设置页「删除前校验产物」）会退回到纯按大小判定。

### 转码后处理（Permute MCP，无需快捷指令）

Permute 4 自带一个本机 MCP 服务（默认 `http://127.0.0.1:43871/mcp`，认证走
`Authorization: Bearer <token>`）。如果已经在用 Claude Code 之类的客户端连接它
（`claude mcp add --transport http permute http://127.0.0.1:43871/mcp --header "Authorization: Bearer <token>"`），
可以直接把同一个地址与令牌填进 QBHive，让下载完成后由 QBHive 提交转码，不必再维护快捷指令：

1. 设置 → 文件管理 → 转码后处理 → 执行方式选 **Permute MCP**
2. 填 **MCP 地址**（留空即默认端点）与 **访问令牌**
3. 点 **读取预设** 拉取预设列表，选一个（例如 `HEVC - 50%`；保存的是预设 ID）
4. 可选：**产物输出目录**（留空与原片同目录）、缩放百分比、视频/音频码率

行为与命令行模式一致：按任务文件列表逐个派发、全服务串行、分类/标签过滤、失败退避重试、
`timeout` 作为总预算（`0` 不限）。区别在于：

- QBHive 调用 MCP 的 `convert` 提交任务，未完成就每 60 秒用 `get_job` 轮询一次；
  产物路径以 Permute 返回的 `outputs` 为准，**不会自己猜文件名**
- 「按大小清理产物」直接用这些真实产物路径（可以输出到别的目录、也可以被 Permute 自动改名），
  删除前仍会过 ffprobe 校验
- Permute 自己需要先配好 FFmpeg：若返回 `FFmpeg is not available`，按提示到
  **Permute → Settings → Binaries** 指定 FFmpeg 即可
- Permute 与 QBHive 必须看到**同一份磁盘**：MCP 传过去的是本机绝对路径，qB 跑在
  另一台机器/容器里时，两边路径要对得上（或在两边挂同一个卷）

### 任务移除与留存账本
转码清理掉原片后，qB 里留下一个 `missingFiles` 的任务壳。实测那台服务器 **7283 条任务里 7155 条
是这种壳**：每次启动都要加载它们的 resume 数据，`torrents/info` 全量 **20.60 MB**、
`sync/maindata` 首次全量 **27.45 MB / 2.38 s**，原生客户端冷启动必须吃下这一整包。

移除扫描（默认 60 s 一轮）把文件处理完毕的任务从 qB 移除、**磁盘文件一个不动**，元数据与磁链写进
`data/archive.jsonl`，网页「历史」页仍可检索。两条判定路径：

| | 实体缺失 | 文件完好已完成 |
| --- | --- | --- |
| 状态 | `missingFiles`/`error` 且已有完成时间 | `stoppedUP`/`stalledUP`/`uploading`/`queuedUP`/`forcedUP` 且进度 ≥ 99.9% |
| 做种门槛 | **免**（`exemptLostFiles`，原片已不在） | `minRatio` / `minHours` / `minUploadedMB` 任一达标 |

两条路径都还要求：名单（分类/标签包含排除，与转码后处理同一套语义）不跳过、文件侧操作已结束
——清理与转码都提交完且**命令真的跑完**，再冷却 `quietMinutes` 分钟。原有的 `PostDone` 只表示
「提交完」，最后一条转码命令可能还在后台跑几十分钟，所以移除前会另行记录命令结束时刻。

- **先建档再删**：账本追加并 `fsync` 成功才进删除批次，写失败一个删除请求都不发
- `deleteFiles` **恒 false**，一批 `batchSize` 条一次请求；删成功再追加同 hash 修正行填移除时间
- **`dryRun` 默认 true**：只建档、零删除请求，先在「历史」页切到「待移除候选」核对条数与抽样记录
- 移除与守卫都读**共享快照**（`maindata` 增量 2 s），不额外拉全表；文件管理与限速规则的扫描
  也已改读同一份快照，不再各自绕过去拉 20 MB 全量

**重复下载守卫**（默认 `off`）：同一 信息哈希 移除后又被加回来时按档位处置。默认 5 s 一轮读内存
快照，快照未就绪就跳过本轮（绝不直连兜底）。触发要求账本里已移除、本次 `added_on > removedAt`
（排除正在移除的任务）、状态不在校验/移动中。

| 档位 | 动作 |
| --- | --- |
| `off` | 不扫 |
| `notify` | 只告警 + 日志，列出判定依据。**这就是试运行**，用它核对判定准不准 |
| `remove` | 移除任务，文件留着（会留下孤儿半成品，是刻意的中间档） |
| `remove-files` | 先清本次重下写出来的文件，再移除任务 |

`remove-files` **不用 qB 的 `deleteFiles`**：qB 按元数据路径删、不看完成度，会把未转码任务的完好
原片一把删光。它逐个文件过四道闸门——路径不越界（与转码同一套防护）、磁盘上是普通文件（绝不删
目录）、**`mtime >= added_on`**（证明是本次重下写出来的）、取不到 mtime 就**不删**并降级为只移除
任务（Docker 没挂存储卷时就是这种情况）。qB 的 `.!qB` 临时名两种写法都试；转码产物与原片同名不同
扩展名、不在种子元数据里，天然不会被删。每个删除写审计（不可回退）。单轮候选超过 `maxPerRound`
只告警不动手，同一 hash 的通知按 `notifyCooldownMinutes` 冷却。

**历史页**：账本与 qB 当前任务按 info hash 合并成同一张表——查「qB 里有没有」和「以前是否归档过」
不用再分别搜两处。支持搜索名称/保存路径、分类与标签筛选、排序、服务端分页（几千条不整表下发），
行内复制磁链。状态列区分：

| 状态 | 含义 |
| --- | --- |
| 未归档 | 只在 qB 中，账本没有（下载过但还没归档） |
| 待移除 | 账本已建档，任务仍在 qB（`dryRun` 候选或待移除） |
| 已归档 | 账本已移除，qB 中已经没有这条任务 |
| 重新下载 | 账本已移除，但 qB 中又出现同一 hash（重复下载守卫的判定依据） |
| 候选已丢失 | 账本尚未回填移除时刻，qB 中却已找不到任务（多半是手动删了任务） |

qB 任务还会带一个实时状态标签（下载 / 做种 / 已完成 / 缺文件等）。范围下拉可只看
「在 qB 中 / 未归档 / 账本记录 / 已归档 / 待移除候选 / 重新下载」；qB 快照不可用时自动退化为只查账本并提示，
不会把账本候选误标成「候选已丢失」。「待移除候选」视图给「确认移除 N 条」（只提交仍在 qB 的候选，
已丢失任务的账本记录保留，需单条删除）；单条删除是
**「我确实想重下」的逃生口**——删掉账本记录后守卫不再拦。接口 `GET /api/archive`（`status` 取值见上表、
`pending=1` 兼容旧版）、`DELETE /api/archive/:hash`、`POST /api/archive/remove`，与其它接口共用
`QBHIVE_TOKEN` 鉴权。不新增添加入口：守卫已覆盖 qB WebUI / 原生客户端 / RSS 全部路径，不需要改加磁链的习惯。

**已知限制**：完成时间为 0 的实体缺失任务移除不了；检测窗口内会真的下几秒（5 s 轮询 + 2 s 快照
新鲜度，最坏约 7 s）；删文件要求 qbhive 看得到 qB 的存储；账本不备份 `.torrent`，移除后无法一键
加回恢复做种；文件完好已完成任务过门槛后移除即**停止做种**——PT 场景把 `minRatio`/`minHours` 调到站点
要求以上，或只开实体缺失那条路径。

### 运行日志
- 四把 logger（INFO / WARN / ERROR / DEBUG）在写 stdout/stderr 的同时旁路抄一份进内存环形缓冲，
  网页「日志」页即可查看；stdout 输出格式一字未改，`server.log` / `docker logs` 照旧能 grep
- 缓冲只保留最近 **2000 条**，级别前缀与时间头剥掉后按「级别 + 时间 + 正文」存下来；
  **只在内存里**，不落盘，服务重启即清空——要翻历史仍然得看 `server.log`
- 页面上支持：级别筛选、关键字搜索（都在浏览器侧做，切换筛选不会漏日志）、2 秒增量轮询
  （按 `cursor` 拉新行，既不重复也不丢）、「滚到底部」开关、按当前筛选导出 txt
- 接口 `GET /api/logs?since=&limit=`，与其它接口共用 `QBHIVE_TOKEN` 鉴权（未登录 401）。
  日志正文里可能出现订阅地址、通知渠道串，**不要把监听地址暴露到局域网**

### 磁链默认客户端（macOS）

点磁链默认会拉活 qBittorrent 并把窗口拽到前台。把 `magnet:` 的默认处理器换成一个极小的包装 App，
磁链就变成后台投递：App 收到链接后直接 `POST /api/torrents/add` 交给 qbhive，再由 qbhive 转投 qB。

- 脚本：`scripts/magnet-handler/install.sh`（加 `--dry-run` 只构建不改系统默认）、
  `uninstall.sh`（默认处理器交回 qBittorrent 并删除 App）
- App 装在 `~/Applications/QBHiveMagnet.app`（bundle id `com.felix2yu.qbhive.magnet`），
  `LSUIElement` + accessory 激活策略：无 Dock 图标、不抢焦点、处理完立即退出
- 运行时读 `server.listen` 推 API 地址（空 / `0.0.0.0` 走回环，绑具体 IP 时直接用该 IP），
  失败重试 3 次；仍失败则弹系统通知并把磁链交回 qBittorrent（`open -b`，
  `QBHIVE_MAGNET_FALLBACK=` 置空则只提示不下载）
- 同一个磁链重复点击按幂等处理：qB 返回 409 时 `POST /api/torrents/add` 也回 200
  「任务已存在」，不会被误判成失败而回退拉活 qB 窗口
- 转发日志：`~/Library/Application Support/qbhive/magnet.log`
- 依赖 Xcode Command Line Tools（`swiftc`）；App 必须落在 LaunchServices 索引的目录
  （`~/Applications`、`/Applications`），放 `/tmp` 会导致系统报「无法打开该 URL」

### Alfred workflow（macOS）

键盘唤起 qbhive：归档检索、活任务管理、添加磁力、状态速览，全部走同一套 `/api` 接口。

- 安装：双击 `scripts/qbhive-archive.alfredworkflow` 导入 Alfred（源码在 `scripts/alfred-archive/`，
  改完 `info.plist` / `qb_archive.py` 后重新打包并导入覆盖）
- 环境变量（Alfred workflow 配置里设）：`QBHIVE_URL`（服务地址，空则读 config 的 `server.listen`）、
  `QBHIVE_TOKEN`（服务端开了鉴权才需要）；自检：`python3 qb_archive.py doctor`

| Keyword | 功能 |
| --- | --- |
| `qba` | 归档账本检索：关键词 / 状态筛选（`--archived`、`--pending`、`--live`…），`--help` 全部参数 |
| `qbt` | 活任务搜索：名称/分类/标签/hash，`--dl` / `--seed` / `--stop` / `--stall` / `--err` 按状态筛 |
| `qbadd` | 添加磁力或 http(s) 种子链接；输入框留空自动读剪贴板，⌘↵ 添加后保持暂停 |
| `qbstat` | 全局状态速览：上下行速度与限速、传输/停滞/停止/异常计数 |

`qbt` 回车进入**操作菜单**（不直接暂停），菜单内可选：暂停/恢复、复制路径、Finder 打开、
复制磁链/hash、强制校验、移除任务（保留文件 / 连文件删除，均需确认）。
列表上修饰键可直达：⌘↵ 路径 · ⌥↵ Finder · ⇧↵ 磁链 · ⌃↵ 校验 · ⌘⌥↵ 移除。

### 其它
- 亮色 / 暗色 / 跟随系统 三主题
- 可选 Token 登录鉴权（设置 `QBHIVE_TOKEN` 环境变量即启用）
- 所有配置均可在网页「设置」页修改并热重载，无需重启

## 快速开始

### Docker Compose（推荐）

```bash
git clone https://github.com/Felix2yu/qbhive.git
cd qbhive
docker compose up -d
```

镜像来自 GHCR 多架构 manifest（linux/amd64 + linux/arm64），`data/` 目录会挂载为配置与状态持久化卷。

### Docker 单命令

```bash
docker run -d --name qbhive \
  -p 8088:8088 \
  -v "$PWD/data:/app/data" \
  -e TZ=Asia/Shanghai \
  ghcr.io/felix2yu/qbhive:latest
```

> 注意：qbittorrent 需要能被容器访问到；如果 qB 在另一台机器/容器里，
> 建议像 `docker-compose.yml` 那样挂同一网络，或把 `qbittorrent.url` 写成容器可达的地址。

### 直接下载二进制

从 [Releases](https://github.com/Felix2yu/qbhive/releases) 页面下载对应平台的二进制（附 `SHA256SUMS.txt`）：

```bash
chmod +x qbhive-linux-amd64
./qbhive-linux-amd64 -config config.json -web web/static
```

已提供：`linux/amd64`、`linux/arm64`、`darwin/arm64`、`darwin/amd64`。

### 从源码构建

需要 Go 1.27+（版本以 `go.mod` 为准）：

```bash
go build ./...          # 构建
go vet ./...            # 静态检查
go test ./...           # 单元测试
go build -o qbhive ./cmd/server
```

## 配置

首次启动会在配置路径生成/读取 `config.json`，也可以直接在网页「设置」页修改。
示例：

```json
{
  "qbittorrent": {
    "url": "http://192.168.1.10:8080",
    "username": "admin",
    "password": "admin",
    "apiKey": ""
  },
  "server": { "listen": ":8088" },
  "notifier": {
    "enabled": false,
    "appriseUrls": ["telegram://BOT_TOKEN/CHAT_ID"],
    "filterTitle": "",
    "fields": ["name", "size", "category", "addedOn", "completedOn", "savePath", "tags", "hash"]
  },
  "rss": {
    "enabled": true,
    "interval": 15,
    "proxies": [],
    "feeds": [
      {
        "id": "feed1",
        "name": "示例订阅源",
        "url": "https://example.com/feed",
        "enabled": true,
        "rules": [
          {
            "id": "rule1",
            "name": "规则 1",
            "enabled": true,
            "mode": "keyword",
            "include": "keyword",
            "exclude": "",
            "savePath": "",
            "category": "",
            "tags": "",
            "uploadLimit": 0
          }
        ]
      }
    ]
  },
  "limiter": {
    "enabled": false,
    "interval": 10,
    "rules": [
      { "id": "l1", "name": "限速示例", "enabled": true, "match": "^SomePrefix", "uploadLimit": 512, "ratioTarget": 1, "minUploaded": 2048 }
    ]
  },
  "fileManager": {
    "enabled": false,
    "scanInterval": 15,
    "cleanEnabled": false,
    "cleanRules": ["^【[^】]*】\\s*"],
    "aiEnabled": false,
    "aiActive": "ai1",
    "aiChannels": [
      {
        "id": "ai1",
        "name": "本地 Ollama",
        "baseURL": "http://127.0.0.1:11434/v1",
        "apiKey": "",
        "model": "qwen2.5:7b",
        "prompt": "",
        "enabled": true
      }
    ]
  },
  "archive": {
    "enabled": false,
    "interval": 60,
    "dryRun": true,
    "batchSize": 100,
    "quietMinutes": 5,
    "minRatio": 1.0,
    "minHours": 24,
    "minUploadedMB": 0,
    "exemptLostFiles": true,
    "categoryInclude": "",
    "categoryExclude": "",
    "tagInclude": "",
    "tagExclude": "",
    "guard": { "mode": "off", "interval": 5, "maxPerRound": 20, "notifyCooldownMinutes": 10 }
  }
}
```

### 字段说明

| 字段 | 说明 |
| --- | --- |
| `qbittorrent.url` | qBittorrent WebUI 地址 |
| `qbittorrent.username` / `password` | Cookie 登录凭据 |
| `qbittorrent.apiKey` | qBittorrent v5.2.0+ 的 API Key，**填写后优先使用并跳过 Cookie 登录** |
| `server.listen` | Web 监听地址，默认 `:8088` |
| `notifier.appriseUrls` | 每行/每项一个 Apprise URL |
| `notifier.fields` | 完成通知正文包含的字段 key 列表，缺省/空 = 全部发送 |
| `rss.interval` | RSS 拉取间隔（分钟） |
| `rss.proxies` | 可选代理列表 |
| `rss.feeds[].rules[].mode` | `keyword` 或 `regex` |
| `rss.feeds[].rules[].uploadLimit` | 该规则下载任务的上传限速（KB/s），`0` 表示不限制 |
| `limiter.rules[].match` | 匹配任务名的正则 |
| `limiter.rules[].uploadLimit` | 命中后的上传限速（KB/s），`0` 表示不限制 |
| `limiter.rules[].ratioTarget` | 预期分享比率，超过后按「`uploadLimit` × 目标 ÷ 实际比率」连续压速，最低 1 KB/s；`0` 表示不按比率压速。基准为「不限制」时无从缩放，此项不生效 |
| `limiter.rules[].minUploaded` | 已上传量门槛（MB），未达到前不看比率，防止小体积种子刚传一点就比率虚高被误压速；`0` 表示不设门槛 |
| `fileManager.scanInterval` | 单文件归档扫描间隔（秒） |
| `fileManager.cleanEnabled` | 文件名自动清理开关（默认关闭） |
| `fileManager.cleanRules` | 自定义清理正则列表（在内置规则之后执行，匹配内容被移除），最多 32 条、单条 ≤256 字符 |
| `fileManager.aiEnabled` | AI 格式化文件名开关（默认关闭） |
| `fileManager.aiActive` | 当前使用的 AI 通道 ID；未指定时用第一个启用的通道 |
| `fileManager.aiChannels[]` | OpenAI 兼容通道（`baseURL`/`apiKey`/`model`/`prompt`），本地与云端皆可；`prompt` 为空用内置默认，支持 `{files}`/`{torrent}` 变量，≤4000 字符 |
| `fileManager.postProcess.enabled` | 下载完成后处理开关（默认关闭，可与自动归档并存） |
| `fileManager.postProcess.mode` | 执行方式：`command`（缺省，命令行）/ `permute`（Permute MCP）。老配置缺这个键时按 `command` 处理 |
| `fileManager.postProcess.command` | 命令行模式：单行 shell 命令，走 `sh -c`；支持 `{file}`/`{dir}`/`{name}`/`{category}`/`{tags}`/`{savepath}` 占位符，以及同名大写环境变量 `$FILE`/`$DIR`/`$NAME`/`$CATEGORY`/`$TAGS`/`$SAVEPATH`（`$TAGS` 是 qB 的逗号分隔标签原值） |
| `fileManager.postProcess.permute.mcpUrl` | Permute MCP 地址，留空用 `http://127.0.0.1:43871/mcp` |
| `fileManager.postProcess.permute.token` | Permute MCP 的 Bearer 令牌（配置接口读取时掩码为 `********`） |
| `fileManager.postProcess.permute.presetId` | Permute 预设 ID（来自 MCP 的 `list_presets`，设置页可一键读取） |
| `fileManager.postProcess.permute.destinationFolder` | 产物输出目录（绝对路径），留空表示与原片同目录 |
| `fileManager.postProcess.permute.scalingPercentage` | 可选缩放百分比（如 `50`），`0` 表示沿用预设默认 |
| `fileManager.postProcess.permute.bitrate` / `audioBitrate` | 可选视频/音频码率覆盖（kbit/s），`0` 表示沿用预设默认 |
| `fileManager.postProcess.extensions` | 扩展名白名单（多条用逗号分隔、不写点，分隔符兼容 `, ， 、 ; ； |` 与换行），留空表示不过滤 |
| `fileManager.postProcess.categoryInclude` | 分类白名单（不区分大小写，分隔符兼容 `, ， 、 ; ； |` 与换行），留空表示不按分类过滤；未分类的任务不命中任何白名单 |
| `fileManager.postProcess.categoryExclude` | 分类黑名单（分隔符兼容 `, ， 、 ; ； |` 与换行），命中的任务整任务跳过转码，优先级高于包含 |
| `fileManager.postProcess.tagInclude` | 标签白名单（分隔符兼容 `, ， 、 ; ； |` 与换行），任务标签命中任意一个即转；留空表示不按标签过滤 |
| `fileManager.postProcess.tagExclude` | 标签黑名单（分隔符兼容 `, ， 、 ; ； |` 与换行），任务标签命中任意一个即整任务跳过，优先级高于包含 |
| `fileManager.postProcess.timeout` | 转码总预算秒数（两种模式共用，含重试），`0` 表示不限 |
| `fileManager.postProcess.sizePrune` | 转码成功后按大小二选一清理（产物更小则删原片，否则保留原片删产物）；Permute 模式用 MCP 返回的产物路径判定 |
| `fileManager.postProcess.verify` | 删原片前用 ffprobe 校验产物是否真能解出视频流（`true`/`false`，缺省按 `true`）。校验不通过或找不到 ffprobe 则不删任何文件 |
| `fileManager.postProcess.probePath` | ffprobe 绝对路径，留空自动探测（默认按 `PATH → /opt/homebrew/bin → /usr/local/bin → /usr/bin` 找） |
| `archive.enabled` | 任务移除扫描开关（默认关闭）。开启后把文件处理完毕的完成任务从 qB 移除、**磁盘文件一个不动**，元数据与磁链写进账本 |
| `archive.interval` | 移除扫描间隔（秒），默认 60 |
| `archive.dryRun` | 只建档、零删除请求，**缺省视为 `true`**（安全闸门：老配置升级不会突然开始删任务）。在「历史」页「待移除候选」视图核对完再改 `false` |
| `archive.batchSize` | 单轮最多提交多少条删除，一批一次请求，默认 100 |
| `archive.quietMinutes` | 最后一条后处理命令**结束**后再冷却多少分钟才允许移除，默认 5（`<=0` 按 5）。命令提交完不等于跑完 |
| `archive.minRatio` / `minHours` / `minUploadedMB` | 文件完好已完成任务的做种门槛，三者**任一**达标即可移除；`<=0` 表示该项不启用。实体缺失路径不看这三项 |
| `archive.exemptLostFiles` | 实体缺失（原片已被转码清理）的任务免做种门槛，**缺省视为 `true`** |
| `archive.categoryInclude` / `categoryExclude` / `tagInclude` / `tagExclude` | 移除名单，语义与 `fileManager.postProcess` 的同名字段完全一致（共用同一套实现，不另写一份） |
| `archive.guard.mode` | 重复下载守卫档位：`off`（默认）/ `notify`（试运行，只告警）/ `remove`（移除任务、文件留着）/ `remove-files`（清掉本次重下写出的文件再移除）。**填错的值一律降为 `off`** |
| `archive.guard.interval` | 守卫扫描间隔（秒），默认 5。读内存快照，不产生额外 qB 请求；快照未就绪就跳过本轮 |
| `archive.guard.maxPerRound` | 单轮候选上限，超过则本轮只告警不动手，默认 20 |
| `archive.guard.notifyCooldownMinutes` | 同一 hash 的告警冷却（分钟），默认 10 |

### 环境变量

| 变量 | 说明 |
| --- | --- |
| `QBHIVE_CONFIG` | 配置文件路径（默认 `config.json`；容器内为 `/app/data/config.json`）。留存账本 `archive.jsonl` 跟它同目录，未设此变量时为 `data/archive.jsonl`——**只改 `-config` 参数不改这个变量，账本会落到 `data/` 下** |
| `QBHIVE_WEB` | 静态资源目录（默认 `web/static`；容器内为 `/app/web/static`） |
| `QBHIVE_TOKEN` | 设置后 Web UI 需要登录，API 走 Bearer Token / Cookie（`/mcp` 同门禁） |
| `QBHIVE_MCP_WRITE` | 设为 `1`/`true` 时向 MCP 暴露写工具（添加/控制/删除任务、RSS 重置、批量重命名与回退）；默认只暴露只读工具 |
| `TZ` | 时区，例如 `Asia/Shanghai` |

## MCP（AI 客户端接入）

`/mcp` 以 Streamable HTTP（无状态 + JSON 响应）暴露 MCP 服务，供 Claude / Cursor 等 AI 客户端接入（官方 `github.com/modelcontextprotocol/go-sdk`）。

- **鉴权**：与 `/api/*` 共用 `QBHIVE_TOKEN`（`Authorization: Bearer <token>` / Cookie / `?token=`）；未配置令牌时不鉴权（沿用现有行为）。
- **只读工具（默认可用）**：`torrents_list`、`torrents_stats`、`torrent_get`、`rss_status`、`filemgr_audit`、`filemgr_rename_preview`、`archive_search`、`config_get`（凭据掩码）。
- **写工具（`QBHIVE_MCP_WRITE=1` 开启）**：`torrent_add`、`torrent_action`、`torrent_set_limit`、`torrent_set_meta`、`torrent_delete`、`rss_force`、`rss_reset`、`filemgr_rename_apply`、`filemgr_rollback`。删除、RSS 重置、批量重命名与回退默认只返回预览（`dryRun: true`），须带 `confirm: true` 才执行。
- **资源**：`qbhive://torrents/active`、`qbhive://rss/status`、`qbhive://audit/recent`。
- **提示词**：`triage_stalled`、`cleanup_filenames`、`rss_rule_suggest`。

客户端配置示例（未设 `QBHIVE_TOKEN` 时省略 `headers`）：

```json
{
  "mcpServers": {
    "qbhive": {
      "type": "http",
      "url": "http://localhost:8088/mcp",
      "headers": { "Authorization": "Bearer <QBHIVE_TOKEN>" }
    }
  }
}
```

## 使用

启动后浏览器访问 `http://<主机>:8088`：

1. **概览** —— 速度、状态计数、最近活跃任务
2. **任务** —— 全量任务浏览、搜索、排序、单任务限速
3. **文件** —— 文件名审计日志（时间 / 任务 / 变更 / 方式 / 状态），可一键回退任意自动重命名
4. **历史** —— 账本与 qB 在库任务按 info hash 合并检索，未归档任务也显示，状态区分
   未归档 / 待移除 / 已归档 / 重新下载；支持分类标签筛选、排序、分页、行内复制磁链；
   「待移除候选」视图可「确认移除」，单条删除是「我确实想重下」的逃生口
5. **RSS** —— 订阅源与规则管理，查看每个源的抓取状态与最近条目
6. **日志** —— 服务进程内存里的运行日志（最近 2000 条），可按级别筛选、搜索、导出
7. **设置** —— 主题、qBittorrent 连接（可测试连接）、监听地址、限速规则、通知、文件管理、
   任务移除与重复下载守卫，改完点「保存全部设置」即热生效

## 项目结构

```
cmd/server/          入口：装配各模块、信号处理
internal/
  config/            配置读写与热重载
  logger/            分级日志：stdout/stderr + 内存环形缓冲（供网页「日志」页读取）
  qbittorrent/       qB WebUI API v2 客户端
  scheduler/         后台调度：完成通知扫描、移除与守卫启停、状态持久化
  notifier/          Apprise-Go 通知
  rss/               RSS 拉取、规则匹配、去重与提交
  limiter/           按规则下发上传限速
  filemgr/           单文件自动归档、文件名清理（正则 + AI）、转码后处理、审计与回退
  archive/           留存账本（append-only JSONL）、移除扫描、重复下载守卫
  web/               HTTP API + 鉴权
  models/            配置与数据结构
web/static/          前端（原生 HTML/CSS/JS）
data/                运行状态（finished.json / rss_seen.json / filemgr_clean.json / filemgr_audit.jsonl / archive.jsonl），不入库
```

## CI / 发布

- **Build**（`.github/workflows/build.yml`）：push / PR 到 `main` 时执行 `go vet`、`go build`、`go test`，
  并在 `main` 上构建 linux/amd64 + linux/arm64 镜像推到 GHCR，合并为 `:latest` 多架构 manifest
- **Release**（`.github/workflows/release.yml`）：发布 GitHub Release 时交叉编译
  4 个平台二进制 + `SHA256SUMS.txt`，自动挂到该 Release 上

## License

本仓库暂未附带 LICENSE 文件，使用前请与作者确认授权方式。
