// Package channel 是 oczen-ext（OpenCodeZen 匿名免费通道）渠道插件的实现：
// 控制面 + 会话面同一份方法表。
//
// 运行形态（与 raccoon-ext / workbuddy-ext 一致）：`call` 一次性（stdin 一条
// invoke → 事件 + result → 退出）与 `stdio` 常连；core 一律用 call，无常驻进程。
package channel

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"wild-work3/oczen-ext/internal/oczen"
	"github.com/wild-work3/ww3-protocol/authflow"
	"github.com/wild-work3/ww3-protocol/chat"
	"github.com/wild-work3/ww3-protocol/cli"
	"github.com/wild-work3/ww3-protocol/errkind"
	"github.com/wild-work3/ww3-protocol/meta"
	"github.com/wild-work3/ww3-protocol/plugin"
	"github.com/wild-work3/ww3-protocol/stat"
)

// PluginID 是插件 ID（模型命名空间前缀同为 oczen）。
const PluginID = "oczen"

// Log 是插件进程级日志器（main 里初始化；nil 时静默）。
var Log *cli.Logger

// Manifest 返回插件清单。
func Manifest() meta.Manifest {
	return meta.Manifest{
		ID:              PluginID,
		Name:            "OpenCodeZen（oczen）",
		// Free:true = 开箱即用的免费通道（W3-78）：匿名免密，装上插件就能用，
		// 账号页不出「＋ OpenCodeZen」按钮（没有可添加的东西）。
		// 注意：用户仍可选「自备 API Key」的 form 登录（那不走本入口，走面板里的配置）。
		DefaultChannels: []meta.DefaultChannel{{ID: PluginID, Name: "OpenCodeZen", Config: map[string]any{}, Free: true}},
		Version:         "1.0.1",
		Protocol:        meta.ProtocolRng{Min: 1, Max: 1},
		Execution: meta.Execution{
			Control:      plugin.ModeCall,
			Conversation: plugin.ModeCall,
			MaxWorkers:   4,
		},
		Capabilities: meta.Capabilities{
			Control: []string{
				"models.list", "config.schema", "config.get", "config.set",
				"auth.methods", "auth.begin", "auth.status", "auth.finish", "auth.cancel",
				"accounts.list", "accounts.resource_detail", "accounts.refresh",
				"credits.get", "stats.get", "health.check", "ping",
				// W3-30 可选业务能力（非流式一次性调用，归控制面）。
				"systemone.decide",
			},
			Conversation: []string{"chat.generate"},
		},
		Icon:  "oczen",
		Color: "#6c7cff",
		Description: "OpenCodeZen 渠道：匿名免费通道（Bearer public，/inference）开箱即用，" +
			"亦可填自备 sk-… key 走键控车道（/zen）；OpenAI 兼容 SSE 透传，模型前缀 oczen。",
	}
}

// Daemon 是控制面状态（凭据仓库 + 登录流程目录 + 统计）。
type Daemon struct {
	dataDir string
	store   *oczen.Store
	flows   *oczen.FlowStore
	stat    *stat.Store
}

// NewDaemon 创建控制面（dataDir 由 core 通过 --data 注入）。
func NewDaemon(dataDir string) *Daemon {
	return &Daemon{
		dataDir: dataDir,
		store:   oczen.NewStore(dataDir),
		flows:   oczen.NewFlowStore(dataDir),
		stat:    stat.OpenFor(dataDir, PluginID),
	}
}

// Serve 运行插件（唯一形态 call，W3-65）。
func Serve(ctx context.Context, dataDir string, in io.Reader, out io.Writer) error {
	r := registry(NewDaemon(dataDir))
	// W3-59：请求/响应落盘（WW3_TRACE=1 时生效），联调复盘看「core 发了什么 / 我们回了什么」。
	r.SetTrace(cli.Trace(dataDir, PluginID))
	_ = plugin.ModeCall // 唯一形态（W3-65）：conversation/control 都只走 call
	return r.ServeOnce(ctx, in, out)
}

// registry 组装完整方法表（控制面 + 会话面）。
func registry(d *Daemon) *plugin.Registry {
	r := plugin.New()
	r.Lifecycle(Manifest())

	r.Handle("config.schema", func(_ context.Context, _ Raw) (Raw, *Err) {
		return mustJSON(configSchema()), nil
	})
	r.Handle("config.get", func(_ context.Context, p Raw) (Raw, *Err) {
		cfg := d.loadConfig()
		if in := parseConfig(p); in.Proxy != "" || in.BaseURL != "" || in.Auth != "" || in.Timeout != 0 {
			cfg = mergeOne(cfg, in)
		}
		return mustJSON(map[string]any{"config": cfg}), nil
	})
	r.Handle("config.set", func(_ context.Context, p Raw) (Raw, *Err) {
		in := parseConfig(p)
		cfg := mergeOne(d.loadConfig(), in)
		if err := d.saveConfig(cfg); err != nil {
			return nil, errf(errkind.BadParams, errkind.ScopeRequest, "保存配置失败: %v", err)
		}
		return mustJSON(map[string]any{"ok": true}), nil
	})

	r.Handle("auth.methods", func(_ context.Context, p Raw) (Raw, *Err) {
		return mustJSON(authMethods(parseConfig(p))), nil
	})
	r.Handle("auth.begin", func(ctx context.Context, p Raw) (Raw, *Err) {
		return d.authBegin(ctx, p)
	})
	r.Handle("auth.status", func(_ context.Context, p Raw) (Raw, *Err) {
		return d.authStatus(p)
	})
	r.Handle("auth.finish", func(ctx context.Context, p Raw) (Raw, *Err) {
		return d.authFinish(ctx, p)
	})
	r.Handle("auth.cancel", func(_ context.Context, p Raw) (Raw, *Err) {
		var req authflow.CancelRequest
		_ = json.Unmarshal(p, &req)
		if req.FlowID == "" {
			return nil, errf(errkind.BadParams, errkind.ScopeRequest, "缺少 flow_id")
		}
		if err := d.flows.Delete(req.FlowID); err != nil {
			return nil, errf(errkind.NotFound, errkind.ScopeAccount, "登录流程不存在: %v", err)
		}
		return mustJSON(map[string]any{"ok": true}), nil
	})

	r.Handle("accounts.list", func(_ context.Context, _ Raw) (Raw, *Err) {
		return d.accountsList()
	})
	r.Handle("accounts.resource_detail", func(_ context.Context, p Raw) (Raw, *Err) {
		return d.resourceDetail(p)
	})
	r.Handle("accounts.refresh", func(ctx context.Context, p Raw) (Raw, *Err) {
		return d.accountRefresh(ctx, p)
	})
	r.Handle("models.list", func(ctx context.Context, p Raw) (Raw, *Err) {
		return d.modelsList(ctx, p)
	})
	r.Handle("credits.get", func(_ context.Context, p Raw) (Raw, *Err) {
		return d.creditsGet(p)
	})
	r.Handle("stats.get", func(_ context.Context, p Raw) (Raw, *Err) {
		return d.statsGet(p)
	})
	// W3-30 可选业务能力：结构化决策（jev）。非流式一次性调用，归控制面。
	r.Handle("systemone.decide", func(ctx context.Context, p Raw) (Raw, *Err) {
		return d.systemoneDecide(ctx, p)
	})
	r.HandleStream("chat.generate", d.generate)
	return r
}

// ---------- 配置 ----------

func (d *Daemon) configPath() string {
	if d.dataDir == "" {
		return ""
	}
	return filepath.Join(d.dataDir, "config.json")
}

func (d *Daemon) loadConfig() oczen.Config {
	p := d.configPath()
	if p == "" {
		return oczen.Config{}
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return oczen.Config{}
	}
	var cfg oczen.Config
	_ = json.Unmarshal(b, &cfg)
	return cfg
}

func (d *Daemon) saveConfig(cfg oczen.Config) error {
	p := d.configPath()
	if p == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// mergeOne 用非空字段覆盖（配置面板逐项提交，未提交项保留）。
func mergeOne(base, in oczen.Config) oczen.Config {
	if in.Proxy != "" {
		base.Proxy = in.Proxy
	}
	if in.Timeout != 0 {
		base.Timeout = in.Timeout
	}
	if in.BaseURL != "" {
		base.BaseURL = in.BaseURL
	}
	if in.Auth != "" {
		base.Auth = in.Auth
	}
	return base
}

// parseConfig 解析 core 下发的渠道配置（先试 {"config":{...}} 信封，再回落直读）。
func parseConfig(p Raw) oczen.Config {
	var w struct {
		Config oczen.Config `json:"config"`
	}
	if err := json.Unmarshal(p, &w); err == nil &&
		(w.Config.Proxy != "" || w.Config.BaseURL != "" || w.Config.Timeout != 0 || w.Config.Auth != "") {
		return w.Config
	}
	var direct oczen.Config
	_ = json.Unmarshal(p, &direct)
	return direct
}

// channelConfig 解析 chat.generate 参数里的 channel_config 字段。
func channelConfig(raw Raw) oczen.Config {
	var w struct {
		ChannelConfig json.RawMessage `json:"channel_config"`
	}
	_ = json.Unmarshal(raw, &w)
	if len(w.ChannelConfig) == 0 {
		return oczen.Config{}
	}
	return oczen.ParseConfig(w.ChannelConfig)
}

// mergeConfig 用请求内嵌的渠道配置覆盖外层配置（非空字段优先）。
// 必须做：渠道配置随请求走，只读 params.config 会丢掉 proxy/timeout/base_url（AGENTS 陷阱 20）。
func mergeConfig(cfg oczen.Config, req chat.GenerateRequest) oczen.Config {
	return mergeOne(cfg, oczen.ParseConfig(req.ChannelConfig))
}

// uidOf 解析 params 里的账号选择。
func uidOf(p Raw) string {
	var w struct {
		UID string `json:"uid"`
	}
	_ = json.Unmarshal(p, &w)
	return w.UID
}

func configSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"proxy": map[string]any{
				"type":        "string",
				"title":       "代理",
				"description": "HTTP(S)/SOCKS5 代理，例如 http://127.0.0.1:7890（出口 IP 被上游判定滥用时必填）",
			},
			"timeout": map[string]any{
				"type":        "integer",
				"title":       "超时（秒）",
				"default":     300,
				"description": "上游请求超时（秒）；流式对话不设总时长上限，靠空闲看门狗兜底",
			},
			"base_url": map[string]any{
				"type":  "string",
				"title": "上游基址",
				"description": "高级：覆盖上游基址（联调/自建反代用）。留空按车道自动选择：匿名 " +
					oczen.AnonymousBase + "，键控 " + oczen.DefaultBase,
			},
			"auth": map[string]any{
				"type":        "string",
				"title":       "指定凭据",
				"description": "指定使用某个凭据（" + oczen.AnonymousUID + " 或自备 key 的账号标识）；留空走匿名免费通道",
			},
		},
	}
}

// ---------- 登录 ----------

// authMethods 只声明表单（自备 API Key）。
//
// 匿名（anonymous）**不再作为登录方式列出**：OpenCodeZen 的匿名免费通道
// 已声明为开箱即用（DefaultChannel.Free，W3-78），装插件就自动就绪，
// 不需要在登录弹窗里选一次。留着会让用户以为「要选匿名才能用」，
// 实际不选也照样走匿名（未配 key 时插件自己就回落到匿名车道）。
func authMethods(cfg oczen.Config) authflow.MethodsResult {
	region := oczen.DefaultRegion
	return authflow.MethodsResult{
		Region: region,
		Methods: []authflow.Method{
			{
				ID:          "apikey",
				Type:        authflow.TypeForm,
				Label:       "自备 API Key",
				Default:     true,
				Description: "填入 OpenCodeZen 的 sk-… key，走键控车道（" + oczen.DefaultBase + "），可用付费模型。",
				Fields: map[string]any{
					"api_key": map[string]any{
						"type":        "string",
						"title":       "API Key",
						"description": "sk-… 开头的 OpenCodeZen key（留空则走匿名通道）",
					},
					"nickname": map[string]any{
						"type":        "string",
						"title":       "备注名",
						"description": "可选，账号展示名",
					},
				},
				Region: region,
			},
		},
		Note: "默认无需登录。未配置任何 key 时自动使用匿名免费通道；" +
			"base_url/proxy 可在渠道配置里调整（匿名车道基址 " + oczen.AnonymousBase + "）。",
	}
}

// authBegin 发起登录。TypeForm/TypeNone 都是**同步完成**：本方法内即完成
// 校验 + 落盘，flow 直接进终态，auth.status 只是回放事实（core 侧仍会 poll 一次
// 以拿 account 落库）。
func (d *Daemon) authBegin(ctx context.Context, p Raw) (Raw, *Err) {
	var req authflow.BeginRequest
	_ = json.Unmarshal(p, &req)
	cfg := parseConfig(p)
	method := req.Method
	if method == "" || method == "default" {
		// 缺省不再是 anonymous：匿名免费通道开箱即用（W3-78），
		// 而走到 auth.begin 说明用户是想添加真实账号，那唯一有意义的方式就是填 key。
		method = "apikey"
	}
	flow := &oczen.Flow{ID: oczen.RandomID("flow", 8), Method: method}

	switch method {
	case "anonymous", "none":
		a := oczen.AnonymousAuth()
		if _, err := d.store.Save(a); err != nil && Log != nil {
			Log.Errorf("保存匿名账号失败: %v", err)
		}
		flow.State = string(authflow.StateSuccess)
		flow.Hint = "已启用匿名免费通道（Bearer public）"
		flow.Account = flowAccount(a, string(authflow.TypeNone))
	case "apikey", "form":
		key := strings.TrimSpace(req.Values["api_key"])
		if key == "" {
			return nil, errf(errkind.BadParams, errkind.ScopeRequest, "缺少 api_key")
		}
		// 单次连通性探测（非批量探测）：只发 1 条 8-token 的 ping。
		status, body, err := d.client(cfg).TestKey(ctx, key)
		if err != nil {
			return nil, errf(errkind.Conn, errkind.ScopeChannel, "连通性探测失败: %v", err)
		}
		if status != 200 && status != 429 {
			return nil, errf(oczen.Classify(status, body), errkind.ScopeAccount,
				"API Key 校验失败（HTTP %d）：%s", status, oczen.Truncate(body, 300))
		}
		a := &oczen.Auth{
			AccessToken: key,
			ExpiresAt:   oczen.NoExpiry,
			UID:         keyAccountUID(key),
			Nickname:    strings.TrimSpace(req.Values["nickname"]),
			Region:      oczen.DefaultRegion,
		}
		if a.Nickname == "" {
			a.Nickname = "自备 Key " + keyTail(key)
		}
		name, err := d.store.Save(a)
		if err != nil {
			return nil, errf(errkind.AccountFault, errkind.ScopeAccount, "保存凭据失败: %v", err)
		}
		a.AuthFile = name
		flow.State = string(authflow.StateSuccess)
		flow.Hint = "API Key 校验通过，已保存"
		if status == 429 {
			flow.Hint = "API Key 有效，但上游当前限流（429）"
		}
		flow.Account = flowAccount(a, string(authflow.TypeForm))
	default:
		return nil, errf(errkind.BadParams, errkind.ScopeRequest, "未知登录方式: %s", method)
	}

	if err := d.flows.Save(flow); err != nil && Log != nil {
		Log.Errorf("保存登录流程失败: %v", err)
	}
	return mustJSON(authflow.BeginResult{
		FlowID:    flow.ID,
		Type:      authflow.Normalize(methodType(flow.Method)),
		Method:    flow.Method,
		State:     flow.State,
		Prompt:    flow.Hint,
		ExpiresAt: time.Now().Add(oczen.FlowTTL).Format(time.RFC3339),
	}), nil
}

// authFinish 手工补充提交（本渠道的 form/none 都在 auth.begin 内同步完成，
// 正常路径走不到这里；保留实现是为了 core 的统一入口不因缺能力而报错，
// 例如用户在面板里重填 key 后走 finish 而不是重新 begin）。
func (d *Daemon) authFinish(ctx context.Context, p Raw) (Raw, *Err) {
	var req authflow.FinishRequest
	_ = json.Unmarshal(p, &req)
	if req.FlowID == "" {
		return nil, errf(errkind.BadParams, errkind.ScopeRequest, "缺少 flow_id")
	}
	f, _ := d.flows.Load(req.FlowID)
	// 已是终态：直接回放事实，不重复探测上游。
	if f != nil && authflow.State(f.State).Terminal() {
		return d.authStatus(mustJSON(map[string]any{"flow_id": req.FlowID}))
	}
	method := "anonymous"
	if f != nil && f.Method != "" {
		method = f.Method
	}
	return d.authBegin(ctx, mustJSON(map[string]any{
		"method": method, "values": req.Values, "config": parseConfig(p),
	}))
}

func methodType(method string) string {
	if method == "apikey" || method == "form" {
		return string(authflow.TypeForm)
	}
	return string(authflow.TypeNone)
}

// authStatus 总是返回 StatusResult（错误以 Error 字段承载，Go error 为 nil）。
func (d *Daemon) authStatus(p Raw) (Raw, *Err) {
	var req authflow.StatusRequest
	_ = json.Unmarshal(p, &req)
	if req.FlowID == "" {
		return mustJSON(authflow.StatusResult{
			State: authflow.StateFailed,
			Hint:  "缺少 flow_id",
			Error: &authflow.Error{Kind: string(errkind.BadParams), Message: "缺少 flow_id"},
		}), nil
	}
	f, err := d.flows.Load(req.FlowID)
	if err != nil || f == nil {
		return mustJSON(authflow.StatusResult{
			State: authflow.StateExpired,
			Hint:  "登录流程不存在或已过期，请重新发起",
		}), nil
	}
	res := authflow.StatusResult{
		State:      authflow.State(f.State),
		Hint:       f.Hint,
		NextPollMS: 2000,
	}
	if authflow.State(f.State).Terminal() {
		res.NextPollMS = 0
	}
	if f.Account != nil {
		res.Account = &authflow.Account{
			UID:       f.Account.UID,
			Nickname:  f.Account.Nickname,
			ChannelID: f.Account.ChannelID,
			Region:    f.Account.Region,
			ExpiresAt: f.Account.ExpiresAt,
			LoginKind: f.Account.LoginKind,
			AuthFile:  f.Account.AuthFile,
		}
	}
	if f.ErrorKind != "" {
		res.Error = &authflow.Error{Kind: f.ErrorKind, Message: f.ErrorMsg}
	}
	return mustJSON(res), nil
}

func flowAccount(a *oczen.Auth, loginKind string) *oczen.FlowAcct {
	if a == nil {
		return nil
	}
	return &oczen.FlowAcct{
		UID:       a.UID,
		Nickname:  a.Nickname,
		ChannelID: PluginID,
		Region:    a.RegionOf(),
		ExpiresAt: a.ExpiresAtText(),
		LoginKind: loginKind,
		AuthFile:  a.AuthFile,
	}
}

// keyAccountUID 由 key 派生稳定 UID（同一 key 重复登录不产生重复账号）。
func keyAccountUID(key string) string {
	return "key-" + keyTail(key)
}

// keyTail 取 key 的尾部 8 位作为可辨识标识（**不落全量 key 到展示名**）。
func keyTail(key string) string {
	k := strings.TrimSpace(key)
	if len(k) <= 8 {
		return "…"
	}
	return k[len(k)-8:]
}

// ---------- 账号 ----------

// accountsList 恒定包含虚拟匿名账号，其后是用户自备 key 的账号。
func (d *Daemon) accountsList() (Raw, *Err) {
	out := []meta.AccountInfo{anonymousAccountInfo()}
	list, _ := d.store.List()
	for _, a := range list {
		if a.IsAnonymous() {
			continue
		}
		uid := a.UID
		if uid == "" {
			uid = a.AuthFile
		}
		status := "ok"
		if a.Expired() {
			status = "expired"
		}
		out = append(out, meta.AccountInfo{
			UID:       uid,
			Nickname:  a.Nickname,
			Status:    status,
			LoginKind: string(authflow.TypeForm),
			ExpiresAt: a.ExpiresAtText(),
			ChannelID: PluginID,
			Region:    a.RegionOf(),
			Prefixes:  []string{oczen.AuthPrefix},
			AuthFile:  a.AuthFile,
		})
	}
	return mustJSON(map[string]any{"accounts": out}), nil
}

func anonymousAccountInfo() meta.AccountInfo {
	a := oczen.AnonymousAuth()
	return meta.AccountInfo{
		UID:       a.UID,
		Nickname:  a.Nickname,
		Status:    "ok",
		LoginKind: string(authflow.TypeNone),
		ExpiresAt: a.ExpiresAtText(),
		ChannelID: PluginID,
		Region:    a.RegionOf(),
		Prefixes:  []string{oczen.AuthPrefix},
		AuthFile:  oczen.AuthFileName(a),
	}
}

// resourceDetail 上游无额度接口，恒返回空明细（裸数组，契约要求）。
func (d *Daemon) resourceDetail(_ Raw) (Raw, *Err) {
	return mustJSON([]meta.ResourceItem{}), nil
}

// accountRefresh 匿名车道无需刷新；键控车道重做一次连通性校验并回报结论。
func (d *Daemon) accountRefresh(ctx context.Context, p Raw) (Raw, *Err) {
	cfg := parseConfig(p)
	a, aerr := d.pickAuth(cfg, uidOf(p))
	if aerr != nil {
		return nil, errf(aerr.Kind, scopeOfKind(aerr.Kind), "%s", aerr.Msg)
	}
	if a.IsAnonymous() {
		return mustJSON(map[string]any{"ok": true, "message": "匿名免费通道无需刷新（Bearer public 恒定有效）"}), nil
	}
	status, body, err := d.client(cfg).TestKey(ctx, a.AccessToken)
	if err != nil {
		return nil, errf(errkind.Conn, errkind.ScopeChannel, "校验失败: %v", err)
	}
	msg := "凭据有效"
	switch {
	case status == 200:
		msg = "凭据有效"
	case status == 429:
		msg = "凭据有效，但上游当前限流（429）"
	default:
		return nil, errf(oczen.Classify(status, body), errkind.ScopeAccount,
			"凭据校验失败（HTTP %d）：%s", status, oczen.Truncate(body, 300))
	}
	return mustJSON(map[string]any{"ok": true, "message": msg}), nil
}

// ---------- 模型 / 积分 / 统计 ----------

func (d *Daemon) modelsList(ctx context.Context, p Raw) (Raw, *Err) {
	cfg := parseConfig(p)
	a, aerr := d.pickAuth(cfg, uidOf(p))
	if aerr != nil {
		a = oczen.AnonymousAuth()
	}
	ms := d.client(cfg).FetchModels(ctx, a)
	if len(ms) == 0 {
		ms = oczen.StaticModels()
	}
	return mustJSON(map[string]any{"models": prefixModels(ms)}), nil
}

func prefixModels(ms []meta.ModelInfo) []meta.ModelInfo {
	out := make([]meta.ModelInfo, 0, len(ms))
	for _, m := range ms {
		m.ID = oczen.PrefixModel(m.ID)
		out = append(out, m)
	}
	return out
}

// ---------- W3-30 可选业务能力：systemone.decide ----------

// systemoneDecide 结构化决策（jev）。params 契约见 protocol/docs/PLUGIN_PROTOCOL.md §5.8.1。
//
// 分界：core/gateway 只做「state 键存在 / questions 非空」快速失败；
// questions 的 type/criteria 合法性归本插件本地校验（上游对非法形状报错不友好）。
func (d *Daemon) systemoneDecide(ctx context.Context, p Raw) (Raw, *Err) {
	var in struct {
		State     *string        `json:"state"`
		Questions map[string]any `json:"questions"`
		Model     string         `json:"model"`
		UID       string         `json:"uid"`
		Config    oczen.Config   `json:"config"`
	}
	if err := json.Unmarshal(p, &in); err != nil {
		return nil, errf(errkind.BadParams, errkind.ScopeRequest, "参数解析失败: %v", err)
	}
	if in.State == nil {
		return nil, errf(errkind.BadParams, errkind.ScopeRequest, "缺少必填字段 state")
	}
	if len(in.Questions) == 0 {
		return nil, errf(errkind.BadParams, errkind.ScopeRequest, "缺少必填字段 questions（不能为空）")
	}
	// 决策模型固定：客户端传了别的模型名也不采信（上游会静默回落，静默回落比报错更难查）。
	if m := strings.TrimSpace(in.Model); m != "" && m != oczen.JevModel {
		return nil, errf(errkind.ModelBlocked, errkind.ScopeModel,
			"决策模型固定为 %s，不支持 %s", oczen.JevModel, m)
	}
	cfg := mergeOne(d.loadConfig(), in.Config)
	a, aerr := d.pickAuth(cfg, in.UID)
	if aerr != nil {
		return nil, errf(aerr.Kind, scopeOfKind(aerr.Kind), "%s", aerr.Msg)
	}
	status, raw, err := d.client(cfg).SystemOne(ctx, a, *in.State, in.Questions)
	if err != nil {
		if e, ok := err.(*oczen.Error); ok {
			return nil, errf(e.Kind, scopeOfKind(e.Kind), "%s", e.Msg)
		}
		return nil, errf(errkind.Conn, errkind.ScopeChannel, "%v", err)
	}
	if status >= 400 {
		// 上游错误原文透传（契约：不得把上游 500 原样抛回，但 passthrough 例外）。
		k := oczen.Classify(status, string(raw))
		return nil, errf(k, scopeOfKind(k), "上游 HTTP %d: %s", status, oczen.Truncate(string(raw), 400))
	}
	// 解析上游响应，只做字段归一（answers 原样透传，不改写不猜语义）。
	var up struct {
		Model   string         `json:"model"`
		Answers map[string]any `json:"answers"`
		Usage   struct {
			InputTokens      *int `json:"input_tokens"`
			OutputTokens     *int `json:"output_tokens"`
			PromptTokens     *int `json:"prompt_tokens"`
			CompletionTokens *int `json:"completion_tokens"`
			TotalTokens      *int `json:"total_tokens"`
		} `json:"usage"`
		Cost any `json:"cost"`
	}
	if err := json.Unmarshal(raw, &up); err != nil {
		return nil, errf(errkind.Server, errkind.ScopeChannel, "上游响应解析失败: %v", err)
	}
	out := map[string]any{
		"model":   firstNonEmpty(up.Model, oczen.JevModel),
		"answers": up.Answers,
	}
	// usage 归一：input/output → prompt/completion；未上报的字段**省略不写 0**。
	u := map[string]any{}
	prompt := firstIntPtr(up.Usage.PromptTokens, up.Usage.InputTokens)
	completion := firstIntPtr(up.Usage.CompletionTokens, up.Usage.OutputTokens)
	if prompt != nil {
		u["prompt_tokens"] = *prompt
	}
	if completion != nil {
		u["completion_tokens"] = *completion
	}
	if t := firstIntPtr(up.Usage.TotalTokens); t != nil {
		u["total_tokens"] = *t
	} else if prompt != nil && completion != nil {
		u["total_tokens"] = *prompt + *completion
	}
	if len(u) > 0 {
		out["usage"] = u
	}
	if up.Cost != nil {
		out["cost"] = up.Cost
	}
	// 统计流水：只记一笔（虚拟模型键 systemone，与 models.list 无关）。
	if d.stat != nil {
		d.appendStat(statRecord{Kind: "systemone", OK: true, Model: oczen.JevModel,
			Account: firstNonEmpty(in.UID, oczen.AnonymousUID), PromptTokens: iptr(prompt),
			CompletionTokens: iptr(completion), TotalTokens: iptr(up.Usage.TotalTokens)})
	}
	return mustJSON(out), nil
}

// firstNonEmpty 返回第一个非空串。
func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if v != "" {
			return v
		}
	}
	return ""
}

// firstIntPtr 返回第一个非 nil 的指针（usage 字段多形态归一）。
func firstIntPtr(ps ...*int) *int {
	for _, p := range ps {
		if p != nil {
			return p
		}
	}
	return nil
}

// iptr 解指针，nil 回 -1（W3-22 统计口径：未上报写 -1，不写 0 冒充）。
func iptr(p *int) int {
	if p == nil {
		return -1
	}
	return *p
}

// creditsGet 上游无额度接口：恒回 null 余额 + 空明细（不报错，面板显示「不适用」）。
func (d *Daemon) creditsGet(_ Raw) (Raw, *Err) {
	return mustJSON(map[string]any{
		"balance": nil,
		"items":   []meta.ResourceItem{},
		"unit":    "credits",
	}), nil
}

func (d *Daemon) statsGet(p Raw) (Raw, *Err) {
	var q struct {
		Days int `json:"days"`
	}
	_ = json.Unmarshal(p, &q)
	days := q.Days
	if days <= 0 {
		days = 7
	}
	if d.stat == nil {
		return mustJSON(stat.Summary{Days: []stat.Day{}}), nil
	}
	return mustJSON(stat.Summarize(d.stat.Query(days))), nil
}

// ---------- 账号解析 ----------

// account 选取可用账号。匿名账号恒可用（虚拟、不落盘、无 token 刷新）。
func (d *Daemon) account(ctx context.Context, cfg oczen.Config, uid string) (*oczen.Auth, *oczen.Error) {
	_ = ctx
	return d.pickAuth(cfg, uid)
}

// pickAuth 按 uid / cfg.Auth 选取凭据；都为空时默认匿名车道。
func (d *Daemon) pickAuth(cfg oczen.Config, uid string) (*oczen.Auth, *oczen.Error) {
	if uid == "" {
		uid = cfg.Auth
	}
	if uid == "" {
		// 未指定账号 → 匿名免费通道（本渠道的默认车道，无需任何凭据）。
		return oczen.AnonymousAuth(), nil
	}
	// 匿名账号有三个等价标识：UID / 展示名 / 凭证字面量，外加 core 可能回传的
	// auth_file 名（accounts.list 里下发的是它）。任一命中都走匿名车道，
	// 且**不要求凭据文件存在**——匿名通道无需登录即可用。
	if uid == oczen.AnonymousUID || uid == oczen.AnonymousName || uid == oczen.AnonymousKey ||
		uid == oczen.AuthFileName(oczen.AnonymousAuth()) {
		return oczen.AnonymousAuth(), nil
	}
	if a, err := d.store.Load(uid); err == nil {
		return a, nil
	}
	if a, err := d.store.FindByUID(uid); err == nil {
		return a, nil
	}
	return nil, oczen.NewErr(errkind.Auth, 0,
		fmt.Sprintf("未找到账号 %s，请在渠道登录里填入 API Key，或改用匿名通道（%s）", uid, oczen.AnonymousUID))
}

// client 构造按配置定制的上游客户端。
func (d *Daemon) client(cfg oczen.Config) *oczen.Client {
	return oczen.NewClient(cfg)
}

// ---------- 统计 ----------

// statRecord 是待写入统计的一条记录（会话面内部结构）。
type statRecord struct {
	Kind               string
	OK                 bool
	Model              string
	Account            string
	Region             string
	ErrKind            string
	PromptTokens       int
	CompletionTokens   int
	TotalTokens        int
	CachedTokens       int
	CachedReported     bool
	PromptReported     bool
	CompletionReported bool
	TotalReported      bool
	FirstTokenMs       int
	Time               time.Duration
}

// appendStat 把内部记录写入 stat.Store（fail-open；未上报 token 记 -1）。
func (d *Daemon) appendStat(rec statRecord) {
	if d.stat == nil {
		return
	}
	p, cp, t := rec.PromptTokens, rec.CompletionTokens, rec.TotalTokens
	if p == 0 && cp == 0 && t == 0 {
		p, cp, t = -1, -1, -1
	}
	d.stat.Append(stat.Record{
		Kind:               rec.Kind,
		Channel:            PluginID,
		Account:            rec.Account,
		Region:             rec.Region,
		Model:              rec.Model,
		ErrKind:            rec.ErrKind,
		OK:                 rec.OK,
		PromptTokens:       p,
		CompletionTokens:   cp,
		TotalTokens:        t,
		CachedTokens:       rec.CachedTokens,
		CachedReported:     rec.CachedReported,
		PromptReported:     rec.PromptReported,
		CompletionReported: rec.CompletionReported,
		TotalReported:      rec.TotalReported,
		TimeMs:             int(rec.Time.Milliseconds()),
		FirstTokenMs:       rec.FirstTokenMs,
	})
}
