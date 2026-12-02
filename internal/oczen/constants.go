// constants.go OpenCodeZen 渠道的常量与静态模型目录。
//
// 渠道特性（2026-09 实测，见 docs/opencodezen渠道接入备忘.md）：
//   - 匿名凭证是字面量 "public"（Authorization: Bearer public），无需登录、无 token 轮换；
//   - 上游免费档有三道校验，缺一即 403 FreeTierError：
//     ① 会话头不仅须匹配官方客户端外形 ses_<12位小写hex><14位Base62>，其 12 位
//     hex 时间戳段还须是官方 Identifier.descending() 编码（~(unix_ms<<12|counter)
//     取低 48 位，故末三位为 0xFFF-counter，实测只接受 counter 1–63）；
//     摘要段/升序 ID 即便外形正确也被拒（2026-10-13 实盘）。
//     ② 请求体须为「智能体形态」：stream=true 且 tools 内同时含 bash 与 read 两个 function；
//     ③ 伪装头齐套且**只能带被接受的那些**：User-Agent / x-opencode-client /
//     x-opencode-session / x-opencode-session-id / x-session-affinity / X-Session-Id /
//     裸 40 位小写 hex 的 x-opencode-project。**不得带 x-opencode-request**，
//     也不得用 prj_ 前缀的规范 project id（见 headered 与 R69）。
//   - 匿名通道未观测到请求数配额（1900+ 次、峰值 230 req/min、64 并发均无 429），
//     唯一约束是并发升高时的延迟背压（排队不拒绝）。
package oczen

import (
	"strings"
	"time"

	"github.com/wild-work3/ww3-protocol/meta"
)

const (
	// ChannelName 渠道标识，同时是模型名前缀（插件 ID）。
	ChannelName = "oczen"

	// DefaultRegion 本渠道单区域，固定为渠道名。
	DefaultRegion = "oczen"

	// AuthPrefix 凭据文件名前缀（<data>/auths/oczen-<uid>.json）。
	AuthPrefix = "oczen"

	// DefaultBase 键控车道基址（用户自备 sk-… key，OpenAI 兼容面）。
	//
	// 凭据为空（匿名 public）时**不用本常量**，见 AnonymousBase —— 上游
	// 2026-10-14 把无密钥推理迁到独立入口，两条车道的基址已分离。
	DefaultBase = "https://opencode.ai/zen/v1"

	// AnonymousBase 匿名免费档基址。
	//
	// 上游自 2026-10-14 起把 **keyless**（匿名 public）推理从 /zen 迁到 /inference。
	// 移值后果：user 报「测试恒 403 / 对话恒 403 FreeTierError」而模型目录一切正常
	// （两个基址的 GET /models 完全相同）。参考实现 opencode2api 的 anonymous
	// 车道走的也是 /inference（其 config 注释原文："Upstream moved keyless
	// inference off /zen onto its own host"）。
	//
	// 本仓无法从 CN/JP 出口复现该 403（约 56 次匿名调用全 200，含 /zen/v1），
	// 判断为上游按出口/后端金丝雀下发；换到 /inference 在两种情形下都安全，
	// 故跟随参考实现。见 R69。
	AnonymousBase = "https://opencode.ai/inference/v1"

	// AnonymousKey 匿名免费凭证：字面量 "public"，无需注册。
	// 来源：opencode2api gateway.go anonymousZenKey。
	AnonymousKey = "public"

	// AnonymousUID 虚拟账号 UID。仅有一个，不可增删停用。
	AnonymousUID = "oczen-anonymous"

	// AnonymousName 面板展示名：仅凭证形态（匿名/私有Key），
	// 渠道名由前端 badge 渲染（避免重复「OpenCodeZen OpenCodeZen」）。
	AnonymousName = "匿名"

	// EpChat 对话端点（OpenAI 兼容）。
	EpChat = "/chat/completions"

	// EpModels 模型目录端点（两条车道返回相同清单）。
	EpModels = "/models"

	// EpSystemone 结构化决策端点（W3-30；jev 决策模型，非流式）。
	EpSystemone = "/systemone"

	// JevModel 决策模型固定值（上游默认、免费；客户端不得自选）。
	JevModel = "jev-1.13-free"

	// systemoneRespCap systemone 响应读取上限（旧版 io.LimitReader 1<<20 同值）。
	systemoneRespCap = 1 << 20

	// userAgent 伪装 OpenCode CLI 的 UA（上游 1.18.x 实测可通过）。
	userAgent = "opencode/1.18.31 (windows amd64; node22)"

	// DefaultModel 默认模型：上游命名不含 free 但成本为 0。
	DefaultModel = "big-pickle"

	// NoExpiry 虚拟账号的过期时刻（2100-01-01）。
	// 必须设成远期值：auth.NeedsRefresh 对 ExpiresAt<=0 恒返回 true，
	// 会让 server/定价刷新路径反复调用 RefreshToken 并冷却账号（匿名通道无 token 可刷）。
	NoExpiry int64 = 4102444800

	// RequestTimeout 单次非流式请求超时上限。
	RequestTimeout = 10 * time.Minute

	// DefaultIdleTimeout 聊天 SSE 流中空闲超时（流式无总时长上限，靠本值兜底
	// 「上游中途卡死」）。
	DefaultIdleTimeout = 90 * time.Second
)

// stubToolName 免费档校验要求的两个 function 工具名（大小写敏感，实测仅小写可通过）。
var stubToolNames = [2]string{"bash", "read"}

// staticModel 是离线兜底的模型事实。
//
// 注：meta.ModelInfo 契约里没有 MaxTokens 字段（只有 Context 指针 + 能力位），
// MaxTokens 仅作为渠道事实记录，不下发。
type staticModel struct {
	ID        string
	Name      string
	Context   int
	MaxTokens int
	Vision    bool
	Reasoning bool
}

// freeIDs 已知免费模型元数据（models.dev 目录 + 2026-09 实测上下文/能力）。
// 用途有二：① 给动态拉取到的模型补上下文与能力（/v1/models 不返回这些字段）；
// ② 上游列表拉取失败时的静态兜底，保证面板与客户端至少能看到可用清单。
// 2026-09-24 与 models.dev opencode 渠道对齐：补 deepseek-v4-flash-free/space-bunny-free
// （此前缺项致 live enrichment 落空、面板显示「未知」）；
// mimo/muse-spark/space-bunny 按 models.dev 补 SupportsImages 多模态声明。
var freeIDs = []staticModel{
	{ID: "big-pickle", Name: "Big Pickle", Context: 200000, MaxTokens: 32000, Reasoning: true},
	{ID: "deepseek-v4-flash-free", Name: "DeepSeek V4 Flash Free", Context: 200000, MaxTokens: 128000, Reasoning: true},
	{ID: "ling-3.0-flash-fin-free", Name: "Ling 3.0 Flash Fin Free", Context: 262144, MaxTokens: 32768, Reasoning: true},
	{ID: "mimo-v2.5-free", Name: "MiMo V2.5 Free", Context: 200000, MaxTokens: 32000, Reasoning: true, Vision: true},
	{ID: "mimo-v2.6-flash-free", Name: "MiMo-V2.6-Flash Free", Context: 200000, MaxTokens: 32000, Reasoning: true, Vision: true},
	{ID: "muse-spark-1.2-contributor-free", Name: "Muse Spark 1.2 Free", Context: 1048576, MaxTokens: 131072, Reasoning: true, Vision: true},
	{ID: "muse-spark-1.3-contributor-free", Name: "Muse Spark 1.3 Free", Context: 1048576, MaxTokens: 131072, Reasoning: true, Vision: true},
	{ID: "nemotron-3-ultra-free", Name: "Nemotron 3 Ultra Free", Context: 1000000, MaxTokens: 128000, Reasoning: true},
	{ID: "nemotron-3.5-lightning-free", Name: "Nemotron 3.5 Lightning Free", Context: 262144, MaxTokens: 262144, Reasoning: true},
	{ID: "space-bunny-free", Name: "Space Bunny Free", Context: 1048576, MaxTokens: 524288, Reasoning: true, Vision: true},
}

// staticFree 返回静态目录副本（StaticModels 用，避免调用方改到包级变量）。
func staticFree() []staticModel {
	return append([]staticModel{}, freeIDs...)
}

// staticByID 已知模型的 id → 元数据索引。
func staticByID() map[string]staticModel {
	m := make(map[string]staticModel, len(freeIDs))
	for _, mi := range freeIDs {
		m[mi.ID] = mi
	}
	return m
}

// toModelInfo 把渠道事实转成协议模型信息（Context 用指针区分「未知」）。
func toModelInfo(m staticModel) meta.ModelInfo {
	ctx := m.Context
	return meta.ModelInfo{
		ID:      m.ID,
		Name:    m.Name,
		Context: &ctx,
		Capabilities: meta.Capabilities2{
			Tools:     true,
			Vision:    m.Vision,
			Reasoning: m.Reasoning,
		},
	}
}

// StaticModels 上游不可达时的静态兜底清单（只含免费模型）。
func StaticModels() []meta.ModelInfo {
	src := staticFree()
	out := make([]meta.ModelInfo, 0, len(src))
	for _, m := range src {
		out = append(out, toModelInfo(m))
	}
	return out
}

// IsFreeModel 报告模型 ID 是否属于对客户端暴露的免费集合
// （ID 含 free，或为 big-pickle）。
func IsFreeModel(id string) bool {
	low := strings.ToLower(strings.TrimSpace(id))
	if low == "" {
		return false
	}
	return strings.Contains(low, "free") || low == "big-pickle"
}

// filterFree 从上游返回的模型清单中筛出免费集合，并用静态目录补齐
// 名称/上下文/能力。已知模型的值来自静态目录（估值），未知模型保持 0
// 由前端显示「未知」。
func filterFree(ids []string) []meta.ModelInfo {
	known := staticByID()
	out := make([]meta.ModelInfo, 0, len(ids))
	for _, id := range ids {
		if !IsFreeModel(id) {
			continue
		}
		if mi, ok := known[id]; ok {
			out = append(out, toModelInfo(mi))
			continue
		}
		out = append(out, meta.ModelInfo{ID: id, Name: id, Capabilities: meta.Capabilities2{Tools: true}})
	}
	return out
}

// enrichAll 键控车道用：上游清单全量下发（持 key 即可用付费模型），
// 已知模型用静态目录补名称/上下文/能力，未知模型只报 id。
func enrichAll(ids []string) []meta.ModelInfo {
	known := staticByID()
	out := make([]meta.ModelInfo, 0, len(ids))
	seen := map[string]bool{}
	for _, id := range ids {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		if mi, ok := known[id]; ok {
			out = append(out, toModelInfo(mi))
			continue
		}
		out = append(out, meta.ModelInfo{ID: id, Name: id, Capabilities: meta.Capabilities2{Tools: true}})
	}
	return out
}

// KnownModel 判断 id 是否属于内置已知模型（默认模型 / 静态表）。
func KnownModel(id string) bool {
	id = TrimModel(id)
	if id == "" {
		return false
	}
	if id == DefaultModel {
		return true
	}
	_, ok := staticByID()[id]
	return ok
}

// TrimModel 去掉渠道前缀（core 可能以 "oczen/<id>" 形式下发）。
func TrimModel(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndex(s, "/"); i >= 0 {
		s = s[i+1:]
	}
	return strings.TrimSpace(s)
}

// PrefixModel 给模型 ID 加渠道前缀（models.list 展示用）。
func PrefixModel(id string) string {
	if id == "" {
		return id
	}
	if strings.HasPrefix(id, ChannelName+"/") {
		return id
	}
	return ChannelName + "/" + id
}
