package oczen

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/wild-work3/ww3-protocol/errkind"
	"github.com/wild-work3/ww3-protocol/meta"
)

// Client 是 OpenCodeZen 上游的协议客户端。
//
// 两条车道共用同一实现，仅基址与凭证不同：
//   - 匿名车道：Bearer public + AnonymousBase(/inference)
//   - 键控车道：Bearer sk-… + DefaultBase(/zen)
type Client struct {
	HTTP        *http.Client // 目录/探测等短请求
	StreamHTTP  *http.Client // 流式对话（无总超时，靠 IdleTimeout 兜底）
	IdleTimeout time.Duration

	// Base 显式基址覆盖（config.base_url，联调必需）。空则按车道自动选择。
	Base string

	cfg Config
}

// NewClient 构造客户端。Header 超时硬下限 180s，流式无总超时。
func NewClient(cfg Config) *Client {
	header := cfg.TimeoutDur()
	if header < 180*time.Second {
		header = 180 * time.Second
	}
	return &Client{
		HTTP:        &http.Client{Timeout: RequestTimeout, Transport: newTransport(cfg, header)},
		StreamHTTP:  &http.Client{Transport: newTransport(cfg, header)},
		IdleTimeout: DefaultIdleTimeout,
		Base:        strings.TrimSpace(cfg.BaseURL),
		cfg:         cfg,
	}
}

// newTransport 构造上游 Transport：强制 HTTP/1.1、可配代理、Header 超时。
func newTransport(cfg Config, headerTimeout time.Duration) *http.Transport {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 15 * time.Second}
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     false,
		TLSNextProto:          map[string]func(string, *tls.Conn) http.RoundTripper{},
		TLSHandshakeTimeout:   10 * time.Second,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   20,
		IdleConnTimeout:       30 * time.Second,
		ResponseHeaderTimeout: headerTimeout,
		ExpectContinueTimeout: time.Second,
	}
	if pu, err := parseProxy(cfg.Proxy); err != nil {
		// 非法代理地址：不阻断构造，交由请求路径报错（配置面板可改）。
		_ = err
	} else if pu != nil {
		tr.Proxy = http.ProxyURL(pu)
	}
	return tr
}

// parseProxy 解析代理地址（支持 http/https/socks5 与 host:port）。
func parseProxy(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	pu, err := url.Parse(raw)
	if err != nil {
		return nil, NewErr(errkind.BadParams, 0, "代理地址非法: "+raw)
	}
	if pu.Host == "" {
		return nil, NewErr(errkind.BadParams, 0, "代理地址非法: "+raw)
	}
	return pu, nil
}

// base 按车道返回出站基址。
//
// 顺序：显式 Base（config.base_url）> 键控 DefaultBase(/zen) > 匿名 AnonymousBase(/inference)。
// 匿名车道**必须**走 /inference：上游 2026-10-14 把 keyless 推理迁出 /zen，
// 留在 /zen 会恒 403 FreeTierError（issue #117 形态，见 R69）。
func (c *Client) base(key string) string {
	if c.Base != "" {
		return strings.TrimSuffix(c.Base, "/")
	}
	if key != "" && key != AnonymousKey {
		return DefaultBase
	}
	return AnonymousBase
}

// authKey 取本次请求使用的凭证字面量（空 → 匿名 public）。
func authKey(a *Auth) string {
	if a == nil {
		return AnonymousKey
	}
	k := strings.TrimSpace(a.AccessToken)
	if k == "" {
		return AnonymousKey
	}
	return k
}

// headered 为上游请求注入 OpenCode CLI 伪装头。
//
// 头集与官方客户端镜像（2026-10-14 起上游收紧）：
//   - **不发 `x-opencode-request`**：该关联头一旦出现即判非官方客户端 ⇒ 403；
//   - `x-opencode-project` 必须是**裸 40 位小写 hex**（官方 CLI 自身形态）；
//     `prj_` 前缀的规范 id 会被拒，值本身不校验只校验形状；
//   - 会话头四个都要带：`x-opencode-session` + `x-opencode-session-id`
//   - `x-session-affinity` + `X-Session-Id`，且同值（缺 `-id` 变体会被拒）。
func (c *Client) headered(req *http.Request, key, session string) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("x-opencode-client", "cli")
	// 会话头族：上游要求「两个 session 头携带同一 descending id」，官方客户端
	// 同时发 -session 与 -session-id 两种拼写，故四个都发同一值。
	req.Header.Set("x-opencode-session", session)
	req.Header.Set("x-opencode-session-id", session)
	req.Header.Set("x-session-affinity", session)
	req.Header.Set("X-Session-Id", session)
	// project 由 session 确定性派生裸 40 位 hex：形状合规，且同一会话恒定映射
	// 到同一 project（保住上游 prompt cache 亲和）。
	req.Header.Set("x-opencode-project", ClientProjectID(session))
}

// ChatStream 改写客户端请求体后转发到上游。
//
// 返回 (rc, status, body, err)：
//   - 200 → rc 非空（已套空闲监控），body 为 nil；
//   - 非 200 → rc 为 nil，body 为原始错误体（≤1MB），err 为结构化错误。
//
// 上游恒为流式：非流式客户端由 core 侧 Accumulator 本地聚合。
func (c *Client) ChatStream(ctx context.Context, a *Auth, rawBody []byte) (io.ReadCloser, int, []byte, error) {
	var obj map[string]any
	if err := json.Unmarshal(rawBody, &obj); err != nil {
		return nil, 0, nil, NewErr(errkind.BadParams, 0, "请求体解析失败: "+err.Error())
	}
	// 第一道：会话头按官方 Identifier.descending() 编码生成。
	// 第二道：请求体改成「智能体形态」（stream + bash/read 桩工具）。
	EnsureAgentShape(obj)
	seed := ConversationSeed(obj)
	if seed == "" {
		seed = RandomID("fallback", 16)
	}
	session := CanonicalSessionID(seed)

	body, err := json.Marshal(obj)
	if err != nil {
		return nil, 0, nil, NewErr(errkind.BadParams, 0, "请求体编码失败: "+err.Error())
	}
	key := authKey(a)
	url := c.base(key) + EpChat
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, 0, nil, NewErr(errkind.BadParams, 0, err.Error())
	}
	c.headered(req, key, session)

	resp, err := c.StreamHTTP.Do(req)
	if err != nil {
		return nil, 0, nil, NewErr(KindOfNetErr(err), 0, err.Error())
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return nil, resp.StatusCode, raw, NewErr(Classify(resp.StatusCode, string(raw)), resp.StatusCode,
			Truncate(string(raw), 400))
	}
	// 200：套空闲监控（上游长思考时可能长时间无字节）。
	return NewIdleReader(resp.Body, c.IdleTimeout), resp.StatusCode, nil, nil
}

// TestKey 用最小请求探测凭证/连通性（auth.finish 与 ping 复用）。
//
// 判定口径：200 有效；429 有效但限流（仍算连通）；401/403 无效/风控；
// 402 余额不足；5xx 上游故障。
func (c *Client) TestKey(ctx context.Context, key string) (int, string, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		key = AnonymousKey
	}
	obj := map[string]any{
		"model":      DefaultModel,
		"stream":     true,
		"max_tokens": 8,
		"messages":   []map[string]any{{"role": "user", "content": "ping"}},
	}
	EnsureAgentShape(obj)
	body, err := json.Marshal(obj)
	if err != nil {
		return 0, "", NewErr(errkind.BadParams, 0, err.Error())
	}
	session := CanonicalSessionID(RandomID("testkey", 8))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base(key)+EpChat, bytes.NewReader(body))
	if err != nil {
		return 0, "", NewErr(errkind.BadParams, 0, err.Error())
	}
	c.headered(req, key, session)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return 0, "", NewErr(KindOfNetErr(err), 0, err.Error())
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	return resp.StatusCode, string(raw), nil
}

// SystemOne 调用 jev 结构化决策端点（POST /v1/systemone，非流式）。
//
// 与旧版 dev/internal/oczen/client.go:606 Client.SystemOne 同形：透传 state+questions，
// 固定注入 model（JevModel，客户端不得自选），伪装头与 chat 路径一致（同一 session 头族）。
// 返回上游原始 JSON 响应体与状态码；status>=400 时 body 为错误详情（供 Classify）。
func (c *Client) SystemOne(ctx context.Context, a *Auth, state string, questions map[string]any) (int, []byte, error) {
	body := map[string]any{
		"model":     JevModel,
		"state":     state,
		"questions": questions,
	}
	out, err := json.Marshal(body)
	if err != nil {
		return 0, nil, NewErr(errkind.BadParams, 0, "systemone 编码失败: "+err.Error())
	}
	key := authKey(a)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base(key)+EpSystemone, bytes.NewReader(out))
	if err != nil {
		return 0, nil, NewErr(errkind.BadParams, 0, err.Error())
	}
	c.headered(req, key, CanonicalSessionID(RandomID("sysone", 8)))
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return 0, nil, NewErr(KindOfNetErr(err), 0, err.Error())
	}
	defer resp.Body.Close()
	// 读上限 1MB（契约 §5.8.1）：超限报 truncated，不得静默截断（否则下游拿到残缺 JSON）。
	raw, rerr := io.ReadAll(io.LimitReader(resp.Body, systemoneRespCap+1))
	if rerr != nil {
		return resp.StatusCode, nil, NewErr(KindOfNetErr(rerr), resp.StatusCode, rerr.Error())
	}
	if len(raw) > systemoneRespCap {
		return resp.StatusCode, nil, NewErr(errkind.Truncated, resp.StatusCode,
			fmt.Sprintf("systemone 响应超过 %d 字节上限", systemoneRespCap))
	}
	return resp.StatusCode, raw, nil
}

// FetchModels 拉取上游模型目录并逐模型标注倍率：免费渠道显式 0 倍率
// （Explicit=true 面板显「免费」而非 unknown，对齐旧版 FetchModelPricing）。
// 上游不可达/为空时回静态兜底：匿名渠道无账号可轮换，报错只会让面板空白。
// 匿名车道只暴露免费集合；键控车道全量下发（持 key 即可用付费模型）。
func (c *Client) FetchModels(ctx context.Context, a *Auth) []meta.ModelInfo {
	ms := c.fetchModels(ctx, a)
	yes := true
	for i := range ms {
		ms[i].Pricing = &meta.Pricing{Rate: 0, Explicit: &yes}
	}
	return ms
}

// fetchModels 拉取上游模型目录本体（不标注倍率）。
func (c *Client) fetchModels(ctx context.Context, a *Auth) []meta.ModelInfo {
	ids, err := c.fetchModelIDs(ctx, a)
	if err != nil || len(ids) == 0 {
		return StaticModels()
	}
	if authKey(a) == AnonymousKey {
		free := filterFree(ids)
		if len(free) == 0 {
			return StaticModels()
		}
		return free
	}
	return enrichAll(ids)
}

// fetchModelIDs 请求 GET /models（同样需要伪装头）。
func (c *Client) fetchModelIDs(ctx context.Context, a *Auth) ([]string, error) {
	key := authKey(a)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base(key)+EpModels, nil)
	if err != nil {
		return nil, err
	}
	c.headered(req, key, CanonicalSessionID(RandomID("catalog", 8)))
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("oczen: models http %d", resp.StatusCode)
	}
	var out struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&out); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(out.Data))
	for _, d := range out.Data {
		if d.ID != "" {
			ids = append(ids, d.ID)
		}
	}
	return ids, nil
}

// truncate 截断文本用于错误消息。
func Truncate(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
