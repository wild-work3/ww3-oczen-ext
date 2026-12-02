package oczen

import (
	"context"
	"errors"
	"net"
	"strings"

	"github.com/wild-work3/ww3-protocol/errkind"
)

// Error 是渠道层的结构化错误（替换旧版 provider.Error）。
type Error struct {
	Kind   errkind.Kind
	Status int
	Msg    string
}

func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	return e.Msg
}

// NewErr 构造结构化错误。
func NewErr(kind errkind.Kind, status int, msg string) *Error {
	return &Error{Kind: kind, Status: status, Msg: msg}
}

// AsError 提取 *Error，否则包装为 kind。
func AsError(err error, kind errkind.Kind) *Error {
	if err == nil {
		return nil
	}
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return NewErr(errkind.Cancel, 0, err.Error())
	}
	return NewErr(kind, 0, err.Error())
}

// Classify 上游错误分类。本渠道是单账号（且不可人工恢复），分类原则是
// 「绝不因请求级问题惩罚账号」，否则唯一账号一冷却就等于整条渠道下线：
//   - 429 → SoftRate：真限流，短冷却 —— 单账号渠道唯一需要的背压；
//   - 其它 4xx（含 401/402/403 的 FreeTierError/RegionError）→ Passthrough：
//     原文透传、不计错不冷却 —— 这些是请求形态/地域限制，换账号无从规避；
//     尤其不得归 SessionDead：那会永久禁用账号，而匿名账号不可重登；
//   - 5xx → Server（core 侧对 server 不罚账号）；
//   - 其余（含 0/2xx 异常路径）→ Server。
//
// 注：RegionError 现在多半到不了这里——上游 403 由客户端原样透传，
// 本条归 Passthrough 的语义仍然正确（不罚账号）。
func Classify(status int, body string) errkind.Kind {
	switch {
	case status == 429:
		return errkind.SoftRate
	case status >= 500:
		return errkind.Server
	case status >= 400:
		return errkind.Passthrough
	default:
		return errkind.Server
	}
}

// KindOfNetErr 把底层网络错误归类。
func KindOfNetErr(err error) errkind.Kind {
	if err == nil {
		return errkind.Server
	}
	if errors.Is(err, context.Canceled) {
		return errkind.Cancel
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return errkind.IdleTimeout
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return errkind.IdleTimeout
	}
	return errkind.Conn
}

// regionBlockedMarkers 是「换出口 IP 有可能救回来」的拒绝文案。
//
// 实测形态：
//   - 403 + `{"error":{"type":"RegionError",...}}`：地域受限的免费模型
//     （如 muse-spark-*-contributor-free）。
//   - 403 + `{"error":{"type":"FreeTierError","message":"...aren't available from
//     your current network because we've detected abusive traffic from this IP
//     address..."}}`：**出口 IP 级**封禁。2026-10-19 实盘：同一条请求在武汉家宽、
//     日本/香港/新加坡/英国/德国/韩国/土耳其/加拿大/法国节点全部命中此文案，
//     而换到干净的美国出口后同一实现立刻 200 —— 判据必须是「换 IP 能救」，此文案正合。
//
// 判据**宁窄勿宽**：命中会多发一发经代理的重放请求，误判的代价是把流量发到第三方出口，
// 故只认明确的地区/国家/出口 IP 语义文案；`access forbidden` 这类宽文案仍不得入选。
var regionBlockedMarkers = []string{
	"regionerror", // 实测的 error.type 字面量
	"not available in your region",
	"not available in your country",
	"region-restricted",
	"geo-block",
	"geoblock",
	"abusive traffic",                     // FreeTierError：出口 IP 被判定滥用（换 IP 可解）
	"available from your current network", // FreeTierError：网络/出口级不可用（换 IP 可解）
}

// IsRegionBlocked 报告响应是否属于「地域限制」（可提示用户换代理/出口）。
// 状态码限 403/451：其余状态一律不认（保守，避免把限流/风控误报成地域问题）。
func IsRegionBlocked(status int, body string) bool {
	if status != 403 && status != 451 {
		return false
	}
	low := strings.ToLower(body)
	for _, m := range regionBlockedMarkers {
		if strings.Contains(low, m) {
			return true
		}
	}
	return false
}
