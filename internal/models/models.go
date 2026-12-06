package models

// 全局配置文件结构体
type AppConfig struct {
	Qbittorrent  QBConfig           `json:"qbittorrent"`
	Server       ServerConfig       `json:"server"`
	Notifier     NotifierConfig     `json:"notifier"`
	RSS          RSSConfig          `json:"rss"`
	Limiter      LimiterConfig      `json:"limiter"`
	FileManager  FileManagerConfig  `json:"fileManager"`
	Proxy        ProxyConfig        `json:"proxy"`
	AutoCategory AutoCategoryConfig `json:"autoCategory"`
	Archive      ArchiveConfig      `json:"archive"`
	Stalled      StalledConfig      `json:"stalled"`
}

// 停滞任务回收档位，逐级放开不可逆程度。默认 notify（只告警），
// 老配置缺键时由 config 层补成 notify，升级后不能凭空开始暂停用户的任务。
const (
	StalledModeOff    = "off"    // 不扫描
	StalledModeNotify = "notify" // 只告警 + 审计 + 打标？否：纯只读，任务与文件都不动
	StalledModePause  = "pause"  // 打标签 + 暂停任务，释放活动下载名额
	// demote 把停滞任务移到队列底部。qB 队列调度在活动名额满时会停掉队尾的
	// 活动任务，让前面的 queuedDL 上位——与暂停同样释放名额，但任务仍是
	// 未暂停状态，源恢复后轮到它会自动重试，不需要人工/定时唤醒。
	StalledModeDemote = "demote"
)

// StalledConfig 长期零速任务回收：定期扫描处于活动下载态、但速度长期为 0
// 的任务（死种子 / 卡元数据的磁链），按档位告警或暂停，把被白白占用的
// 活动下载名额释放给后面 queuedDL 的任务。
//
// 判定只看三件事：状态属于活动下载态、上下行速度都低于阈值、
// 最后活动时间距今超过 IdleMinutes。三者同时满足才算候选，避免误伤
// 刚启动的瞬时零速、正在校验的任务，以及用户手动强制启动的任务。
type StalledConfig struct {
	Enabled bool `json:"enabled"` // 主开关
	// Interval 扫描间隔（秒），默认 60
	Interval int `json:"interval"`
	// IdleMinutes 零速持续时间门槛（分钟）：最后活动时间距今超过它才算长期零速。
	// 默认 30。qB 自己的「慢速种子非活动计时器」默认才 60 秒，远不足以过滤死种子。
	IdleMinutes int `json:"idleMinutes"`
	// SpeedKiB 速度阈值（KiB/s）：上下行都 ≤ 它才视为零速。默认 5；
	// 填 0 表示严格为 0（dl=0 且 up=0）。
	SpeedKiB int `json:"speedKiB"`
	// Mode 处置档位，见 StalledMode* 常量
	Mode string `json:"mode"`
	// Tag 处置时给任务打的标签，便于事后在 qB 里筛选与手动恢复。默认「零速回收」
	Tag string `json:"tag"`
	// ExcludeTag 保护标签：带此标签的任务一律不回收，用于手动保活个别任务
	ExcludeTag string `json:"excludeTag"`
	// MaxPerRound 单轮最多处置多少条，超出的留待后续轮次逐轮排空，
	// 并发一条「本轮超限」告警——阈值配错时同样表现为每轮超限，不能只写日志。
	// 计数只算真正动手的条数：notify 档处于告警冷却中的候选不占配额。默认 20
	MaxPerRound int `json:"maxPerRound"`
	// NotifyCooldownMinutes 同一任务的告警冷却（分钟），notify 模式下避免刷屏。默认 60
	NotifyCooldownMinutes int `json:"notifyCooldownMinutes"`
}

// 重复下载守卫的档位，逐级放开不可逆动作。
// 缺省必须是 off：老 config.json 没有这个键，升级后不能凭空开始删文件。
const (
	GuardModeOff         = "off"          // 不扫描
	GuardModeNotify      = "notify"       // 只告警，任务与文件都不动（试运行）
	GuardModeRemove      = "remove"       // 移除任务，文件留在磁盘
	GuardModeRemoveFiles = "remove-files" // 先清掉本次重下写出的文件，再移除任务
)

// ArchiveConfig 任务移除与留存账本。
// 移除＝把已完成且文件处理完毕的任务从 qB 移除（磁盘文件保留），元数据写进账本仍可检索。
type ArchiveConfig struct {
	Enabled  bool `json:"enabled"`
	Interval int  `json:"interval"` // 移除扫描间隔，秒
	// DryRun 只建档不删任务。安全闸门，缺省视为 true（见 config.applyConfigDefaults）
	DryRun    *bool `json:"dryRun"`
	BatchSize int   `json:"batchSize"` // 单轮最多提交多少条删除，一次请求一批
	// QuietMinutes 最后一条后处理命令结束后再冷却多久才允许移除，
	// 避免转码刚收尾就动任务
	QuietMinutes int `json:"quietMinutes"`
	// 做种门槛：三者任一满足即可移除（只对文件完好已完成的任务生效）
	MinRatio      float64 `json:"minRatio"`
	MinHours      int     `json:"minHours"`
	MinUploadedMB int64   `json:"minUploadedMB"`
	// ExemptLostFiles 实体缺失（原片已被转码清理）的任务免做种门槛。
	// 安全闸门，缺省视为 true
	ExemptLostFiles *bool       `json:"exemptLostFiles"`
	CategoryInclude string      `json:"categoryInclude"`
	CategoryExclude string      `json:"categoryExclude"`
	TagInclude      string      `json:"tagInclude"`
	TagExclude      string      `json:"tagExclude"`
	Guard           GuardConfig `json:"guard"`
}

// GuardConfig 重复下载守卫：定期比对 qB 现有任务与账本，
// 发现「移除后又被重新添加」的同一 信息哈希 就按档位处置。
type GuardConfig struct {
	Mode     string `json:"mode"`     // 见 GuardMode* 常量，缺省 off
	Interval int    `json:"interval"` // 扫描间隔，秒
	// MaxPerRound 单轮候选上限，超过则本轮只告警不动手，
	// 防止账本误导入造成批量删文件
	MaxPerRound           int `json:"maxPerRound"`
	NotifyCooldownMinutes int `json:"notifyCooldownMinutes"`
}

// ProxyConfig 控制 qbhive 所有出网请求（RSS 抓取、通知、远程 qB/AI）走哪个代理。
// qB/Ollama 等 localhost 目标恒定直连，不受影响。
//
// 零值（旧 config.json 缺省）Mode="" 等价 "system"：自动跟随 macOS 系统代理。
type ProxyConfig struct {
	// Mode: "" / "system"（跟随 macOS 系统代理，失败回退 HTTP_PROXY 环境变量）、
	// "manual"（固定用 URL）、"off"（强制直连，忽略系统代理与环境变量）
	Mode string `json:"mode"`
	// URL 手动代理地址，Mode=manual 时生效；支持 http:// host:port 与 socks5:// host:port
	URL string `json:"url"`
}

type QBConfig struct {
	URL      string `json:"url"`      // 如 http://192.168.1.10:8080
	Username string `json:"username"` // 用户名（cookie 模式）
	Password string `json:"password"` // 密码（cookie 模式）
	APIKey   string `json:"apiKey"`   // API key (qBittorrent v5.2.0+)；填写则优先使用，跳过 cookie 登录
}

type ServerConfig struct {
	Listen string `json:"listen"` // 如 :8088
}

type NotifierConfig struct {
	Enabled     bool     `json:"enabled"`
	AppriseURLs []string `json:"appriseUrls"`
	FilterTitle string   `json:"filterTitle"`
	// Fields 完成通知正文包含的字段 key（取值见 NotifyFields）；
	// 空表示全部发送（兼容未配置该选项的旧 config.json）
	Fields []string `json:"fields"`
}

// NotifyFields 完成通知的可选字段清单：
// Key 用于配置持久化，Label 用于 UI 展示；切片顺序即通知正文中的行顺序。
var NotifyFields = []struct {
	Key   string `json:"key"`
	Label string `json:"label"`
}{
	{"name", "任务名"},
	{"size", "文件大小"},
	{"category", "分类"},
	{"addedOn", "添加时间"},
	{"completedOn", "完成时间"},
	{"savePath", "保存路径"},
	{"tags", "标签"},
	{"hash", "Hash"},
}

type RSSConfig struct {
	Enabled  bool      `json:"enabled"`
	Interval int       `json:"interval"` // 分钟
	Proxies  []string  `json:"proxies"`  // 可选代理
	Feeds    []RSSFeed `json:"feeds"`
}

type RSSFeed struct {
	ID      string    `json:"id"`
	Name    string    `json:"name"`
	URL     string    `json:"url"`
	Enabled bool      `json:"enabled"`
	Rules   []RSSRule `json:"rules"`
}

type RSSRule struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Enabled     bool   `json:"enabled"`
	Mode        string `json:"mode"`    // keyword / regex
	Include     string `json:"include"` // 匹配表达式（标题中必须包含）
	Exclude     string `json:"exclude"` // 排除表达式
	SavePath    string `json:"savePath"`
	Category    string `json:"category"`
	Tags        string `json:"tags"`
	UploadLimit int    `json:"uploadLimit"` // KB/s，0 表示不限制
	Stopped     bool   `json:"stopped"`     // 添加到 qBittorrent 后是否保持停止（不自动开始下载）
}

type LimiterConfig struct {
	Enabled  bool        `json:"enabled"`
	Interval int         `json:"interval"` // 秒，刷新限速的间隔
	Rules    []LimitRule `json:"rules"`
}

type LimitRule struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Enabled     bool   `json:"enabled"`
	Match       string `json:"match"`       // 正则匹配 torrent 名称
	UploadLimit int    `json:"uploadLimit"` // KB/s，0 表示无限制
	// RatioTarget 预期分享比率：比率超过它以后按 target/ratio 连续压低 UploadLimit。
	// 零值 = 不启用比率维度，旧配置行为不变。
	RatioTarget float64 `json:"ratioTarget"`
	// MinUploaded 已上传量门槛（MB）：达不到这个数就不看比率。
	// 小体积种子随手传完一轮比率就虚高，没门槛会被误判成「已经赚够了」而压速。
	MinUploaded int64 `json:"minUploaded"`
}

type FileManagerConfig struct {
	Enabled      bool `json:"enabled"`
	ScanInterval int  `json:"scanInterval"` // 秒
	// CleanEnabled 文件名自动清理开关：移除下载站附加的域名前缀/后缀等冗余模式。
	// 旧 config.json 缺省时零值 false，默认关闭
	CleanEnabled bool     `json:"cleanEnabled"`
	CleanRules   []string `json:"cleanRules,omitempty"` // 自定义清理正则，每条一条，匹配内容被移除
	// AIEnabled AI 格式化文件名开关：正则清洗后调用 OpenAI 兼容接口二次美化文件名
	AIEnabled   bool              `json:"aiEnabled"`
	AIChannels  []AIChannel       `json:"aiChannels,omitempty"` // AI 通道列表（本地 / 云端皆可）
	AIActive    string            `json:"aiActive"`             // 当前使用的通道 ID
	PostProcess PostProcessConfig `json:"postProcess"`          // 下载完成后的转码后处理（命令行或 Permute MCP）
}

const (
	// PostProcessModeCommand 通过 /bin/sh -c 执行用户配置的命令行（旧行为，缺省值）
	PostProcessModeCommand = "command"
	// PostProcessModePermute 通过本机 Permute 的 MCP 服务直接提交转码任务
	PostProcessModePermute = "permute"
	// DefaultPermuteMCPURL Permute MCP 的默认 Streamable HTTP 端点
	DefaultPermuteMCPURL = "http://127.0.0.1:43871/mcp"
)

// PostProcessConfig 下载完成后的转码后处理。目标文件取自 qB 的任务文件列表
// （/torrents/files），命中白名单的每个视频各派发一次、全局一次只跑一条；
// 归档还在异步移动时先让路，保证拿到的是最终路径。
//
// 两种执行模式：
//
//   - command（缺省）：Command 是单行 shell 命令，走 /bin/sh -c 执行。典型用法是
//     调用 macOS 快捷指令启动 Permute。支持占位符 {file} {dir} {name} {category}
//     {tags} {savepath}（替换成加了单引号的字面量）与环境变量 $FILE $DIR $NAME
//     $CATEGORY $TAGS $SAVEPATH（原样传入）。
//   - permute：通过 Permute 的 MCP 服务（默认 http://127.0.0.1:43871/mcp）提交
//     convert 任务并轮询 get_job，由 Permute 自己维护转码队列。产物路径由 MCP
//     返回，因此「按大小清理」能直接对真实产物判定，不依赖同目录同名的命名约定。
type PostProcessConfig struct {
	Enabled bool `json:"enabled"`
	// Mode 执行模式：command（缺省，命令行）或 permute（Permute MCP）。
	// 老配置文件没有这个键时按 command 处理，升级后行为不变。
	Mode string `json:"mode,omitempty"`
	// Command 单行 shell 命令模板，如
	// /usr/bin/shortcuts run "Permute HEVC 50% 缩放" -i "$FILE"
	Command string `json:"command"`
	// Extensions 扩展名白名单（逗号分隔，不写点），只有命中才执行；留空表示不按扩展名过滤
	Extensions string `json:"extensions,omitempty"`
	// CategoryInclude 分类白名单（逗号分隔，不区分大小写）。留空表示不按分类过滤；
	// 非空时只有分类命中其中任意一项的任务才转码。未分类（category 为空）的任务
	// 不命中任何白名单项，因此会被跳过。
	CategoryInclude string `json:"categoryInclude,omitempty"`
	// CategoryExclude 分类黑名单（逗号分隔）：任务分类命中其中任意一项就整任务跳过转码。
	// 优先级高于白名单——同时命中两边时不转。
	CategoryExclude string `json:"categoryExclude,omitempty"`
	// TagInclude 标签白名单（逗号分隔）。留空表示不按标签过滤；非空时任务的 qB 标签里
	// 至少有一个命中才转码（命中任意一个即可，不要求全部）。无标签的任务不命中，会被跳过。
	TagInclude string `json:"tagInclude,omitempty"`
	// TagExclude 标签黑名单（逗号分隔）：任务标签里命中任意一项就整任务跳过转码，
	// 优先级高于白名单。
	TagExclude string `json:"tagExclude,omitempty"`
	// Timeout 单次转码的总预算秒数（两种模式共用，含重试），0 表示不限
	Timeout int `json:"timeout"`
	// SizePrune 转码成功后按大小二选一清理：产物比源文件小则删源文件保留产物，
	// 产物比源文件大则保留源文件并删掉产物。删除动作会写审计日志（不可回退）。
	// 命令行模式按「同目录 + 同主名 + 新文件」发现产物；Permute 模式直接用 MCP
	// 返回的 outputs，因此输出到别的目录或被 Permute 改名也能正确判定。
	SizePrune bool `json:"sizePrune"`
	// Verify 删除源文件之前先用 ffprobe 校验产物是不是真能解出视频流。
	//
	// 这是防误删的硬闸门：转码「退出码 0」并不代表产物可用（转码中途被快捷键
	// 打断、封装损坏都会留下一个小体积文件），此时若只按大小判定就删原片，
	// 用户丢的是完整的源片。开启后以下三种情况一律**不动任何文件**：
	//
	//   - 本机找不到 ffprobe（校验器不可用）
	//   - 产物解不出视频流（转码失败留下的坏文件）
	//   - 产物体积小于源文件 postMinOutputRatio（疑似半成品）
	//
	// 指针语义：老配置文件里没有这个字段时反序列化为 nil，由 config 层补成 true，
	// 避免升级后校验静默关闭、退回到「只看大小」的旧风险行为。
	Verify *bool `json:"verify,omitempty"`
	// ProbePath 指定 ffprobe 的绝对路径（留空则按 PATH → /opt/homebrew/bin →
	// /usr/local/bin → /usr/bin 的顺序自动探测）。Homebrew 装的 ffmpeg 若不在
	// 当前登录 shell 的 PATH 里，就可以在这里填死路径。
	ProbePath string `json:"probePath,omitempty"`
	// Permute Mode=permute 时使用的 MCP 连接与转码参数。
	Permute PermuteConfig `json:"permute"`
}

// EffectiveMode 返回实际生效的执行模式：空值与未知值都按 command 处理，
// 保持对老配置文件的兼容（升级后不会因为缺 mode 键而停止转码）。
func (pc PostProcessConfig) EffectiveMode() string {
	if pc.Mode == PostProcessModePermute {
		return PostProcessModePermute
	}
	return PostProcessModeCommand
}

// PermuteConfig 连接本机 Permute MCP 服务并提交转码任务所需的参数。
//
// Permute 的 MCP 端点默认是本机 Streamable HTTP（http://127.0.0.1:43871/mcp），
// 认证走 Authorization: Bearer。convert 会立即在 Permute 队列里创建任务，
// 未在 wait_seconds 内完成时再通过 get_job 轮询；产物路径以 MCP 返回的
// outputs 为准（Permute 会挑一个不冲突的文件名，不能自己猜）。
type PermuteConfig struct {
	// MCPURL Permute MCP 的 Streamable HTTP 端点；留空使用 DefaultPermuteMCPURL
	MCPURL string `json:"mcpUrl,omitempty"`
	// Token 认证令牌（Authorization: Bearer）。配置接口读取时掩码为 ********
	Token string `json:"token,omitempty"`
	// PresetID Permute 预设 ID，来自 list_presets（如 HEVC - 50% 的 ID）
	PresetID string `json:"presetId,omitempty"`
	// DestinationFolder 产物输出目录，必须是绝对路径；留空表示与原片同目录
	DestinationFolder string `json:"destinationFolder,omitempty"`
	// ScalingPercentage 缩放百分比（如 50 表示缩到一半）；0 表示沿用预设默认
	ScalingPercentage int `json:"scalingPercentage,omitempty"`
	// Bitrate 视频码率（kbit/s），0 表示沿用预设默认；Permute 允许 300-100000
	Bitrate int `json:"bitrate,omitempty"`
	// AudioBitrate 音频码率（kbit/s），0 表示沿用预设默认；Permute 允许 20-512
	AudioBitrate int `json:"audioBitrate,omitempty"`
}

// AIChannel OpenAI 兼容的 AI 通道配置（一个通道 = 一个 baseURL + model 组合，
// 本地模型如 Ollama 与云端服务只是不同的 baseURL）
type AIChannel struct {
	ID      string `json:"id"`
	Name    string `json:"name"`    // 展示名，如「本地 Ollama」
	BaseURL string `json:"baseURL"` // 如 http://localhost:11434/v1
	APIKey  string `json:"apiKey"`  // 可空（本地模型常无需）
	Model   string `json:"model"`   // 如 qwen2.5:7b
	Prompt  string `json:"prompt"`  // 自定义提示词，为空用内置默认；支持 {files}/{torrent} 变量
	Enabled bool   `json:"enabled"`
}

// AutoCategoryConfig 种子任务自动分类。
//
// 扫描 qB 任务列表，按 Rules **顺序**逐条求值，先命中先得；全部未命中则落入
// Fallback（为空表示保持原样不动）。规则与开关都写在 config.json 里，
// 该文件已被 .gitignore 排除，不会进入版本库。
type AutoCategoryConfig struct {
	Enabled bool `json:"enabled"`
	// Interval 扫描间隔（秒）。分类是低频动作，默认 60 秒足够
	Interval int `json:"interval"`
	// OnlyIfEmpty 只处理未分类的任务（默认开）。
	//
	// 这是防止覆盖用户手动分类的安全闸门：qB 里已经打过分类的任务一律跳过。
	// 指针语义 —— 老配置文件缺这个键时若退化成 false，就会把用户手工整理好的
	// 分类全部冲掉，因此由 config 层补成 true。
	OnlyIfEmpty *bool `json:"onlyIfEmpty,omitempty"`
	// Fallback 兜底分类名：所有规则都没命中时归入它；留空表示不动
	Fallback string         `json:"fallback"`
	Rules    []CategoryRule `json:"rules"`
}

// CategoryRule 一条分类规则。When 是条件数组，语义为 AND（全部满足才算命中）。
type CategoryRule struct {
	ID       string         `json:"id"`
	Name     string         `json:"name"`
	Enabled  bool           `json:"enabled"`
	Category string         `json:"category"` // 命中后要打上的分类名
	When     []CategoryCond `json:"when"`
}

// CategoryCond 一个原子条件。Type 决定其余字段的含义：
//
//	code       —— 编号式命名（字母+连字符+数字），参数 MinLetters / MinDigits / Anchored
//	latinCount —— 名称里英文字母的数量 ≥ Min
//	cjkCount   —— 名称里汉字的数量 ≥ Min
//	regex      —— 名称匹配 Pattern（Go/RE2 语法）
//
// 设计上刻意不把计数类条件也译成正则：实测同一语义下正则比直接计数慢 60 倍
// （latinCount）到 2.8 倍（cjkCount），而且 `(?:[^A-Za-z]*[A-Za-z]){15,}` 这类
// 写法几乎不可读。regex 只作为逃生舱保留。
type CategoryCond struct {
	Type string `json:"type"`
	// Pattern 仅 regex 类型使用，Go/RE2 语法
	Pattern string `json:"pattern,omitempty"`
	// Min 仅 latinCount / cjkCount 使用，阈值（含）
	Min int `json:"min,omitempty"`
	// MinLetters / MinDigits 仅 code 类型使用：字母段与数字段的最小长度
	MinLetters int `json:"minLetters,omitempty"`
	MinDigits  int `json:"minDigits,omitempty"`
	// Anchored 仅 code 类型使用：是否要求编号出现在名称开头（默认开）。
	//
	// 关掉时 `[A-Za-z]+-[0-9]+` 会把 `Movie.2020.H-264.1080p` 里的编码标签
	// H-264 误判成编号，锚定后可挡掉这类误伤。
	Anchored *bool `json:"anchored,omitempty"`
}

// 条件类型常量
const (
	CondCode       = "code"
	CondLatinCount = "latinCount"
	CondCJKCount   = "cjkCount"
	CondRegex      = "regex"
)

// qBittorrent torrent 信息（来自 /api/v2/torrents/info）
// 字段名严格匹配 qBittorrent WebUI API v2 返回的 JSON key
type QBTorrent struct {
	Hash          string  `json:"hash"`
	Name          string  `json:"name"`
	State         string  `json:"state"`
	Progress      float64 `json:"progress"`
	Size          int64   `json:"size"`
	Downloaded    int64   `json:"downloaded"`
	Uploaded      int64   `json:"uploaded"`
	UploadSpeed   int64   `json:"upspeed"`
	DownloadSpeed int64   `json:"dlspeed"`
	Category      string  `json:"category"`
	Tags          string  `json:"tags"`
	SavePath      string  `json:"save_path"`
	ContentPath   string  `json:"content_path"`  // 5.x：单文件种子=文件完整路径，多文件种子=内容根目录完整路径
	AddedOn       int64   `json:"added_on"`      // Unix 秒，任务被添加到 qBittorrent 的时间（可视为开始时间）
	CompletedOn   int64   `json:"completion_on"` // Unix 秒，完成时间；未完成时为 0（5.x 字段名，4.x 为 completed_on）
	LastActivity  int64   `json:"last_activity"`
	Ratio         float64 `json:"ratio"`
	Seeds         int     `json:"num_seeds"`
	Peers         int     `json:"num_leechs"`
	Tracker       string  `json:"tracker"` // 当前主 tracker URL；构造磁链用，空表示无 tracker
}

// torrent 文件列表项（来自 /api/v2/torrents/files）
// 5.x 返回字段：index / name / size / progress / priority / availability /
// piece_range；4.x 独有的 downloaded 字段已移除
type QBFile struct {
	Name     string  `json:"name"`
	Size     int64   `json:"size"`
	Progress float64 `json:"progress"`
}

// API 通用响应
type APIResponse struct {
	Success bool        `json:"success"`
	Message string      `json:"message,omitempty"`
	Data    interface{} `json:"data,omitempty"`
}
