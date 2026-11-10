package oczen

import (
	"encoding/json"
	"strings"
	"time"
)

// Config 是 channel_config / config.json 里与 oczen 相关的配置项。
type Config struct {
	Proxy   string `json:"proxy,omitempty"`
	Timeout int    `json:"timeout,omitempty"`  // 秒；0 表示默认
	BaseURL string `json:"base_url,omitempty"` // 覆盖上游基址（联调必需）
	Auth    string `json:"auth,omitempty"`     // 指定凭据名（可选）
}

// ParseConfig 尽力解析渠道配置；空/非法时返回零值（不报错，交由调用方决定）。
func ParseConfig(raw json.RawMessage) Config {
	var c Config
	if len(raw) == 0 {
		return c
	}
	_ = json.Unmarshal(raw, &c)
	return c
}

// TimeoutDur 返回请求超时；<=0 用默认 180s。
func (c Config) TimeoutDur() time.Duration {
	if c.Timeout > 0 {
		return time.Duration(c.Timeout) * time.Second
	}
	return 180 * time.Second
}

// Auth 是落盘的凭据体（内部私有，绝不外泄 token）。
//
// 匿名车道的凭据就是字面量 "public"（AccessToken），无 refreshToken、无 token 轮换；
// 键控车道的 AccessToken 是用户自备的 sk-… key。
type Auth struct {
	AccessToken  string `json:"accessToken"`
	RefreshToken string `json:"refreshToken,omitempty"`
	ExpiresAt    int64  `json:"expiresAt,omitempty"` // Unix 秒
	Domain       string `json:"domain,omitempty"`
	UID          string `json:"uid,omitempty"`
	Nickname     string `json:"nickname,omitempty"`
	Region       string `json:"region,omitempty"`
	AuthFile     string `json:"-"`
}

// AnonymousAuth 构造匿名虚拟账号。唯一合法匿名账号，由 daemon 兜底注入。
// ExpiresAt 取远期值：使 Expired 恒为假，避免走无意义的 token 刷新路径。
func AnonymousAuth() *Auth {
	return &Auth{
		AccessToken: AnonymousKey,
		ExpiresAt:   NoExpiry,
		UID:         AnonymousUID,
		Nickname:    AnonymousName,
		Region:      DefaultRegion,
	}
}

// IsAnonymous 报告凭据是否走匿名免费车道（空或字面量 public）。
func (a *Auth) IsAnonymous() bool {
	if a == nil {
		return true
	}
	key := strings.TrimSpace(a.AccessToken)
	return key == "" || key == AnonymousKey
}

// ExpiresAtText 返回 RFC3339 文本（空表示未知）。
func (a *Auth) ExpiresAtText() string {
	if a == nil || a.ExpiresAt <= 0 {
		return ""
	}
	return time.Unix(a.ExpiresAt, 0).Format(time.RFC3339)
}

// RegionOf 返回凭据所属区域（oczen 单区域，固定为渠道名）。
func (a *Auth) RegionOf() string {
	if a == nil || strings.TrimSpace(a.Region) == "" {
		return AuthPrefix
	}
	return a.Region
}

// Expired 判断凭据是否已过期（预留 60s 余量）。
func (a *Auth) Expired() bool {
	if a == nil || a.ExpiresAt <= 0 {
		return false
	}
	return time.Now().Unix() >= a.ExpiresAt-60
}
