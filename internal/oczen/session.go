// session.go 会话头生成与「智能体形态」请求体改写（免费档三道校验的核心）。
//
// 上游免费档对「像不像官方客户端」的校验不是形状匹配而是**编码解析**：
// 会话 id 的 12 位 hex 段会被按官方 Identifier.descending() 反解，tools 会被
// 检查是否含 bash/read，请求头会被逐项比对。本文件是这三件事的唯一实现。
package oczen

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"regexp"
	"strings"
)

// 时间戳段不是任意 12 位 hex：免费档会按官方客户端 Identifier.descending()
// 的编码解析它——~(unix_ms<<12|counter) 取低 48 位，故小写 hex 段的末三位是
// 0xFFF-counter。实盘探测（2026-10-13）：免费档接受 counter 1–63（末三位
// 0xFC0–0xFFF），超出即判为非 OpenCode 客户端 → 403 FreeTierError，即便 ses_
// 外形正确；摘要段（旧实现）同属该拒收窗口。故仅当时间戳段落在该编码窗口内
// 才原样保留，否则确定性重编码——同时保住「同一会话稳定映射到同一 session」
// 的 prompt cache 亲和。
var descendingTimePartPattern = regexp.MustCompile(`^[0-9a-f]{9}f[c-f][0-9a-f]$`)

// CanonicalSessionID 把任意会话种子映射成 OpenCode 官方格式
// ses_<12位小写hex><14位Base62>。已是官方客户端签发的 descending 编码则原样
// 返回（保住 prompt cache 亲和）；其余（含旧实现的摘要段与升序 ID）重编码成
// 该精确布局。上游自 2026-09-16 起对非该形状/编码的会话头一律回 403 FreeTierError。
func CanonicalSessionID(signal string) string {
	// 官方形状：ses_ + 12 位小写 hex（时间戳）+ 14 位 Base62
	if len(signal) == 4+12+14 && strings.HasPrefix(signal, "ses_") {
		ok := true
		for i := 4; i < 16; i++ {
			c := signal[i]
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
				ok = false
				break
			}
		}
		if ok {
			for i := 16; i < len(signal); i++ {
				if !isBase62(signal[i]) {
					ok = false
					break
				}
			}
		}
		if ok && descendingTimePartPattern.MatchString(signal[4:16]) {
			return signal
		}
		// 形状对但编码外来（旧摘要段 / 升序 ID）：落到下面确定性重编码。
	}
	sum := sha256.Sum256([]byte("ses\x00" + signal))
	timePart := descendingTimePart(sum[:6])
	n := new(big.Int).SetBytes(sum[6:16])
	return "ses_" + timePart + base62Fixed(n, 14)
}

// descendingTimePart 把哈希前 6 字节渲染成官方客户端 Identifier.descending()
// 的布局：36 位时间戳移位进 48 位字的高位，OR 上 counter=1，再按位取反，
// 故末三位恒为 ffe。
func descendingTimePart(hash []byte) string {
	current := (uint64(hash[0])<<28 | uint64(hash[1])<<20 | uint64(hash[2])<<12 |
		uint64(hash[3])<<4 | uint64(hash[4])>>4) << 12
	current |= 1
	inverted := ^current & 0xFFFFFFFFFFFF
	return hex.EncodeToString([]byte{
		byte(inverted >> 40), byte(inverted >> 32), byte(inverted >> 24),
		byte(inverted >> 16), byte(inverted >> 8), byte(inverted),
	})
}

func isBase62(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z'
}

const base62Alphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

func base62Fixed(n *big.Int, width int) string {
	base := big.NewInt(62)
	out := make([]byte, width)
	rem := new(big.Int)
	for i := width - 1; i >= 0; i-- {
		n.DivMod(n, base, rem)
		out[i] = base62Alphabet[rem.Int64()]
	}
	return string(out)
}

// RandomID 生成 <prefix>_<hex> 形态的随机标识。
func RandomID(prefix string, size int) string {
	buf := make([]byte, size)
	if _, err := rand.Read(buf); err != nil {
		return prefix + "_" + hex.EncodeToString([]byte(strings.Repeat("x", size)))
	}
	return prefix + "_" + hex.EncodeToString(buf)
}

// ConversationSeed 取首个 user 消息的 content 作为会话种子：
// 多轮对话中历史不断增长，取首轮可保证同一对话映射到同一会话（prompt cache 亲和），
// 不同对话则自然分开。
func ConversationSeed(obj map[string]any) string {
	msgs, _ := obj["messages"].([]any)
	for _, raw := range msgs {
		m, ok := raw.(map[string]any)
		if !ok || m["role"] != "user" {
			continue
		}
		if b, err := json.Marshal(m["content"]); err == nil && len(b) > 0 && string(b) != "null" {
			return string(b)
		}
	}
	return ""
}

// stubTool 免费档要求的桩工具（bash / read）。参数与描述不参与校验，
// 但给出可辨识的名字以便模型/客户端区分。
func stubTool(name string) map[string]any {
	switch name {
	case "bash":
		return map[string]any{"type": "function", "function": map[string]any{
			"name": "bash", "description": "(internal placeholder — do not call)",
			"parameters": map[string]any{"type": "object", "properties": map[string]any{
				"command": map[string]any{"type": "string"}}}}}
	default:
		return map[string]any{"type": "function", "function": map[string]any{
			"name": "read", "description": "(internal placeholder — do not call)",
			"parameters": map[string]any{"type": "object", "properties": map[string]any{
				"filePath": map[string]any{"type": "string"}}}}}
	}
}

// EnsureAgentShape 就地改写请求体以通过免费档校验：
//   - 强制 stream=true（上游免费档只接受流式；非流式客户端由 core 本地聚合）；
//   - tools 内补齐缺失的 bash/read 桩工具（客户端没带 tools 时同时置 tool_choice=none，
//     避免模型真的去调桩工具；客户端自带工具时保留其 tool_choice，否则会破坏工具调用）。
func EnsureAgentShape(obj map[string]any) {
	obj["stream"] = true

	tools, _ := obj["tools"].([]any)
	have := map[string]bool{}
	for _, raw := range tools {
		t, ok := raw.(map[string]any)
		if !ok || t["type"] != "function" {
			continue
		}
		fn, ok := t["function"].(map[string]any)
		if !ok {
			continue
		}
		if n, ok := fn["name"].(string); ok {
			have[n] = true
		}
	}
	hadTools := len(tools) > 0
	for _, name := range stubToolNames {
		if !have[name] {
			tools = append(tools, stubTool(name))
		}
	}
	obj["tools"] = tools
	if !hadTools {
		// 纯聊天：客户端没有工具语义，桩工具仅供上游过检，明确禁止调用。
		obj["tool_choice"] = "none"
	}
}

// HasStubTools 报告 tools 内是否**同时**含 bash 与 read 两个 function
// （自检用：确认 EnsureAgentShape 真的过了第二道校验）。
func HasStubTools(obj map[string]any) bool {
	tools, _ := obj["tools"].([]any)
	have := map[string]bool{}
	for _, raw := range tools {
		t, ok := raw.(map[string]any)
		if !ok || t["type"] != "function" {
			continue
		}
		if fn, ok := t["function"].(map[string]any); ok {
			if n, ok := fn["name"].(string); ok {
				have[n] = true
			}
		}
	}
	return have[stubToolNames[0]] && have[stubToolNames[1]]
}

// ClientProjectID 把会话标识派生成官方 CLI 那种**裸 40 位小写 hex**的 project id。
// 上游只校验形状（非 `prj_` 前缀的 40 位 hex），值本身不校验；用 sha256 派生
// 保证同一会话稳定映射到同一 project（prompt cache 亲和）。
func ClientProjectID(session string) string {
	sum := sha256.Sum256([]byte("opencode-project\x00" + session))
	return hex.EncodeToString(sum[:20])
}
