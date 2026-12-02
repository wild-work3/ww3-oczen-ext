// oczen-ext：OpenCodeZen（oczen）渠道插件。
//
// 渠道特性：**双车道**
//   - 匿名车道（默认）：凭证是字面量 "public"，基址 https://opencode.ai/inference/v1，
//     开箱即用、无需登录，只能访问免费模型集合；
//   - 键控车道：用户自备 sk-… key，基址 https://opencode.ai/zen/v1，可用付费模型。
//
// 命令行形态（契约见 protocol/docs/PLUGIN_CLI.md）：
//
//	oczen-ext.exe <command> --data <dir> [--switch value ...]
//
//	call          协议本体：stdin 读一帧 invoke → 事件 + result → 退出（core 的调用方式）
//	manifest      输出 manifest.json
//	ping          控制面逐项自检
//	login         走登录流程（--method apikey --key sk-…；缺省启用匿名通道）
//	status        查一次登录状态（--flow）
//	accounts      列出账号（脱敏，不含 token）
//	models        拉模型列表（带 oczen/ 前缀）
//	chat          直接对话，正文打到 stdout
//
// 数据目录（W3-22）：<data>/{auths,logs,stat}。凭据文件 <data>/auths/oczen-<uid>.json。
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"

	"wild-work3/oczen-ext/internal/channel"
	"wild-work3/oczen-ext/internal/oczen"
	"github.com/wild-work3/ww3-protocol/chat"
	"github.com/wild-work3/ww3-protocol/cli"
	"github.com/wild-work3/ww3-protocol/plugin"
)

// dataDirGlobal 是本次进程解析出的数据目录（便利命令要显式传给子进程）。
var dataDirGlobal string

func main() {
	app := cli.NewApp("oczen-ext", "OpenCodeZen 渠道插件（匿名免费通道 / 自备 API Key）", "call")
	channelManifest := channel.Manifest()
	app.SetManifestVersion(channelManifest.ID, channelManifest.Version,
		channelManifest.Protocol.Min, channelManifest.Protocol.Max) // --version 自报身份（W3-57）

	// ---- 协议本体 ----
	cCall := app.Cmd("call", "协议本体：一次性执行一条 invoke（core 的调用方式）")
	pCall := cCall.Str("data", "", "插件数据目录（缺省 $WW3_DATA，再缺省 exe 目录）")
	cManifest := app.Cmd("manifest", "输出 manifest.json")
	pManOut := cManifest.Str("out", "", "写到文件（缺省打到 stdout）")

	// ---- 便利命令 ----
	cPing := app.Cmd("ping", "控制面逐项自检")
	nPing := addNetFlags(cPing)
	cLogin := app.Cmd("login", "走登录流程（缺省启用匿名通道）")
	nLogin := addNetFlags(cLogin)
	loginMethod := cLogin.Str("method", "anonymous", "登录方式：anonymous（匿名免费通道）| apikey（自备 Key）")
	loginKey := cLogin.Str("key", os.Getenv("WW3_API_KEY"), "自备 API Key（--method apikey 时必填）")
	loginNick := cLogin.Str("nickname", "", "账号备注名（可选）")
	cStatus := app.Cmd("status", "查询一次登录状态")
	nStatus := addNetFlags(cStatus)
	statusFlow := cStatus.Str("flow", "", "登录流程 ID（login 命令输出）")
	cAccounts := app.Cmd("accounts", "列出账号（脱敏）")
	nAccounts := addNetFlags(cAccounts)
	cModels := app.Cmd("models", "拉取模型列表（带 oczen/ 前缀）")
	nModels := addNetFlags(cModels)
	cChat := app.Cmd("chat", "发起一次对话，正文打到 stdout")
	nChat := addNetFlags(cChat)
	chatModel := cChat.Str("model", os.Getenv("WW3_MODEL"), "模型名，如 oczen/big-pickle")
	chatPrompt := cChat.Str("prompt", "你好，请用一句话自我介绍", "提示词")
	chatRaw := cChat.Str("raw", "", "直接给出 chat.generate 的 JSON 请求体（调试用，覆盖 --prompt）")
	// W3-30 可选业务能力：结构化决策（jev）。命令仍存在，能力不支持时退出码非 0。
	cSysone := app.Cmd("systemone", "结构化决策（jev）：--state + --questions，结果 JSON 打到 stdout")
	nSysone := addNetFlags(cSysone)
	sysoneState := cSysone.Str("state", "", "待决策的原文（必填）")
	sysoneQuestions := cSysone.Str("questions", "", "questions JSON 对象（或 @文件路径，必填）")
	sysoneRaw := cSysone.Bool("raw", false, "原样打印插件返回的 result（默认只打 answers）")

	cmd, err := app.Parse(os.Args[1:])
	if err != nil {
		if err == cli.ErrHelp {
			return
		}
		fmt.Fprintf(os.Stderr, "%v\n", err)
		os.Exit(2)
	}

	var dataFlag string
	switch cmd.CmdName() {
	case "call":
		dataFlag = *pCall
	case "ping":
		dataFlag = *nPing.data
	case "login":
		dataFlag = *nLogin.data
	case "status":
		dataFlag = *nStatus.data
	case "accounts":
		dataFlag = *nAccounts.data
	case "models":
		dataFlag = *nModels.data
	case "chat":
		dataFlag = *nChat.data
	case "systemone":
		dataFlag = *nSysone.data
	}
	dataDirGlobal = cli.ResolveData(dataFlag)
	// manifest 是纯元数据命令（core/gateway 安装对表会跑它），不该为它建数据目录：
	// core 调 `exe manifest` 时不带 --data，若这里无条件 NewLogger，日志会落到 exe 所在
	// 目录（plugins/<id>/logs/），污染安装树（W3-58）。
	if cmd.CmdName() != "manifest" {
		channel.Log, _ = cli.NewLogger("oczen", cli.LogPath(dataDirGlobal, "oczen"))
		if channel.Log != nil {
			defer channel.Log.Close()
		}
	}

	switch cmd.CmdName() {
	case plugin.ModeCall:
		if err := channel.Serve(context.Background(), dataDirGlobal, os.Stdin, os.Stdout); err != nil {
			fail("%s 退出: %v", cmd.CmdName(), err)
		}
	case "manifest":
		b, _ := json.MarshalIndent(channel.Manifest(), "", "  ")
		if *pManOut != "" {
			if err := os.WriteFile(*pManOut, append(b, '\n'), 0o644); err != nil {
				fail("写 %s 失败: %v", *pManOut, err)
			}
			fmt.Fprintf(os.Stderr, "已写出 %s\n", *pManOut)
			return
		}
		fmt.Println(string(b))
	case "login":
		runLogin(nLogin.cfg(), *loginMethod, *loginKey, *loginNick)
	case "status":
		runStatus(nStatus.cfg(), *statusFlow)
	case "accounts":
		runAccounts(nAccounts.cfg())
	case "models":
		runModels(nModels.cfg())
	case "chat":
		runChat(nChat.cfg(), *nChat.auth, *chatModel, *chatPrompt, *chatRaw)
	case "systemone":
		runSystemone(nSysone.cfg(), *nSysone.auth, *sysoneState, *sysoneQuestions, *sysoneRaw)
	case "ping":
		runPing(nPing.cfg())
	default:
		fail("未知命令: %s", cmd.CmdName())
	}
}

// netFlags 是 §3 契约网络开关。
type netFlags struct {
	data    *string
	config  *string
	region  *string
	auth    *string
	proxy   *string
	baseURL *string
	timeout *int
}

func addNetFlags(c *cli.Command) *netFlags {
	n := &netFlags{
		data:    c.Str("data", "", "插件数据目录（缺省 $WW3_DATA，再缺省 exe 目录）"),
		config:  c.Str("config", "", "渠道配置 JSON，或 @文件路径"),
		region:  c.Str("region", os.Getenv("WW3_REGION"), "区域（本渠道固定 oczen）"),
		auth:    c.Str("auth", os.Getenv("WW3_AUTH"), "凭据标识（auths/ 文件名去后缀；缺省 "+oczen.AnonymousUID+"）"),
		proxy:   c.Str("proxy", os.Getenv("WW3_PROXY"), "出站代理"),
		baseURL: c.Str("base-url", os.Getenv("WW3_BASE_URL"), "上游基址覆盖（联调/自建反代）"),
	}
	n.timeout = c.Int("timeout", 300, "上游超时（秒）")
	return n
}

// cfg 组装渠道配置：--config 为底，其余显式开关覆盖。
func (n *netFlags) cfg() map[string]any {
	cfg := map[string]any{}
	if s := *n.config; s != "" {
		if err := json.Unmarshal([]byte(cli.ConfigArg(s)), &cfg); err != nil {
			fail("--config 解析失败: %v", err)
		}
	}
	if v := *n.region; v != "" {
		cfg["region"] = v
	} else {
		cfg["region"] = oczen.DefaultRegion
	}
	if v := *n.baseURL; v != "" {
		cfg["base_url"] = v
	}
	if v := *n.proxy; v != "" {
		cfg["proxy"] = v
	}
	if *n.timeout > 0 {
		cfg["timeout"] = *n.timeout
	}
	return cfg
}

// callOnce 起一个一次性子进程调一个方法（与 core 的调用方式完全一致，不存在 CLI 专用捷径）。
// --data 必须显式传给子进程，否则子进程按 $WW3_DATA / exe 目录解析，会与父进程分裂。
func callOnce(method string, params any) string {
	exe, err := os.Executable()
	if err != nil {
		fail("定位自身可执行文件失败: %v", err)
	}
	args := []string{plugin.ModeCall}
	if dataDirGlobal != "" {
		args = append(args, "--data", dataDirGlobal)
	}
	p, err := cli.Spawn("oczen-call", exe, args, channel.Log)
	if err != nil {
		fail("启动子进程失败: %v", err)
	}
	defer p.Close()
	res, err := p.InvokeSimple(context.Background(), method, params)
	if err != nil {
		fail("%s 失败: %v", method, err)
	}
	return string(res.Raw)
}

// runLogin 走一次登录：匿名方式直接落虚拟账号，apikey 方式做单次连通性探测后落盘。
func runLogin(cfg map[string]any, method, key, nickname string) {
	values := map[string]string{}
	if key != "" {
		values["api_key"] = key
	}
	if nickname != "" {
		values["nickname"] = nickname
	}
	var br struct {
		FlowID string `json:"flow_id"`
		Type   string `json:"type"`
		State  string `json:"state"`
		Prompt string `json:"prompt"`
		Error  *struct {
			Kind    string `json:"kind"`
			Message string `json:"message"`
		} `json:"error"`
	}
	raw := callOnce("auth.begin", map[string]any{
		"method": method, "values": values, "config": cfg,
	})
	_ = json.Unmarshal([]byte(raw), &br)
	if br.FlowID == "" {
		fail("登录失败: %s", raw)
	}
	fmt.Println(br.FlowID) // stdout 只输出 flow_id，便于脚本消费
	if br.Prompt != "" {
		fmt.Fprintf(os.Stderr, "  [%s] %s\n", br.State, br.Prompt)
	}

	var st struct {
		State   string `json:"state"`
		Hint    string `json:"hint"`
		Account *struct {
			UID      string `json:"uid"`
			Nickname string `json:"nickname"`
			AuthFile string `json:"auth_file"`
		} `json:"account"`
		Error *struct {
			Kind    string `json:"kind"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal([]byte(callOnce("auth.status",
		map[string]any{"flow_id": br.FlowID, "config": cfg})), &st)
	fmt.Fprintf(os.Stderr, "  [status] %s %s\n", st.State, st.Hint)
	switch st.State {
	case "success":
		if st.Account != nil {
			fmt.Fprintf(os.Stderr, "登录成功：%s（auth=%s）\n", st.Account.Nickname, st.Account.AuthFile)
		}
	case "failed", "expired", "cancelled":
		if st.Error != nil {
			fail("登录失败（%s）：%s", st.Error.Kind, st.Error.Message)
		}
		fail("登录失败：%s", st.Hint)
	}
}

func runStatus(cfg map[string]any, flowID string) {
	if flowID == "" {
		fail("缺少 --flow")
	}
	fmt.Fprintln(os.Stderr, cli.RedactJSON(callOnce("auth.status",
		map[string]any{"flow_id": flowID, "config": cfg})))
}

func runAccounts(cfg map[string]any) {
	// 账号事实本身不含 token，仍统一过一遍 RedactJSON 兜底（§9 红线）
	fmt.Println(cli.RedactJSON(callOnce("accounts.list", map[string]any{"config": cfg})))
}

func runModels(cfg map[string]any) {
	fmt.Println(cli.RedactJSON(callOnce("models.list", map[string]any{"config": cfg})))
}

func runPing(cfg map[string]any) {
	probes := []string{"config.schema", "auth.methods", "accounts.list", "credits.get",
		"accounts.resource_detail", "accounts.refresh", "stats.get"}
	for _, m := range probes {
		r, err := spawnInvoke(m, map[string]any{"config": cfg})
		if err != nil {
			fmt.Fprintf(os.Stderr, "✗ %s: %v\n", m, err)
			continue
		}
		fmt.Fprintf(os.Stderr, "✓ %s → %s\n", m, truncateStr(r, 260))
	}
}

// spawnInvoke 起一次性子进程调一个方法并返回裸 result（ping 用，逐项报告失败）。
func spawnInvoke(method string, params any) (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	args := []string{plugin.ModeCall}
	if dataDirGlobal != "" {
		args = append(args, "--data", dataDirGlobal)
	}
	p, err := cli.Spawn("oczen-call", exe, args, channel.Log)
	if err != nil {
		return "", err
	}
	defer p.Close()
	r, err := p.InvokeSimple(context.Background(), method, params)
	if err != nil {
		return "", err
	}
	return string(r.Raw), nil
}

// runChat 命令行直接对话：spawn 自身 call 子进程走真实 IPC，正文打到 stdout。
func runChat(cfg map[string]any, authName, model, prompt, rawBody string) {
	if model == "" {
		model = oczen.PrefixModel(oczen.DefaultModel)
	}
	req := chat.GenerateRequest{Model: model, Stream: true, AccountUID: authName,
		ConversationID: fmt.Sprintf("cli-%d", os.Getpid())}
	if rawBody != "" {
		if err := json.Unmarshal([]byte(rawBody), &req); err != nil {
			fail("--raw 解析失败: %v", err)
		}
	} else {
		req.Messages = []chat.ChatMessage{{Role: "user", Content: prompt}}
	}
	req.ChannelConfig, _ = json.Marshal(cfg)

	exe, err := os.Executable()
	if err != nil {
		fail("定位自身可执行文件失败: %v", err)
	}
	args := []string{plugin.ModeCall}
	if dataDirGlobal != "" {
		args = append(args, "--data", dataDirGlobal)
	}
	p, err := cli.Spawn("oczen-call", exe, args, channel.Log)
	if err != nil {
		fail("启动子进程失败: %v", err)
	}
	defer p.Close()
	p.Out = os.Stdout // 正文实时输出到 stdout
	res, err := p.Invoke(context.Background(), cli.Step{Method: "chat.generate", Params: req, Stream: true})
	if err != nil {
		fail("chat.generate 失败: %v", err)
	}
	fmt.Fprintf(os.Stderr, "\n[结果] ok=%v finish=%s tokens=%d/%d 耗时=%dms 首字=%dms\n",
		res.OK, res.Finish, res.UsageInt("prompt_tokens"), res.UsageInt("completion_tokens"),
		res.UsageInt("time_ms"), res.UsageInt("first_token_ms"))
	if !res.OK {
		os.Exit(2)
	}
}

// runSystemone 结构化决策（W3-30）：spawn 自身 call 子进程走真实 IPC，结果 JSON 打到 stdout。
// 命令**仍存在**即使能力不支持（否则脚本先撞 unknown command）——错误走 stderr + 退出码非 0。
func runSystemone(cfg map[string]any, authName, state, questionsArg string, rawOut bool) {
	if state == "" {
		fail("缺少 --state")
	}
	if questionsArg == "" {
		fail("缺少 --questions（JSON 对象或 @文件路径）")
	}
	var q map[string]any
	if err := json.Unmarshal([]byte(cli.ConfigArg(questionsArg)), &q); err != nil {
		fail("--questions 解析失败（需 JSON 对象）: %v", err)
	}
	if len(q) == 0 {
		fail("--questions 不能为空")
	}
	params := map[string]any{"state": state, "questions": q, "config": cfg}
	if authName != "" {
		params["uid"] = authName
	}
	raw := callOnce("systemone.decide", params)
	if rawOut {
		fmt.Println(raw)
		return
	}
	// 默认只打 answers（契约 §2.1.1）：脚本关心的是判定结果，usage/cost 走 --raw
	var res struct {
		Answers json.RawMessage `json:"answers"`
	}
	if err := json.Unmarshal([]byte(raw), &res); err != nil || len(res.Answers) == 0 {
		fmt.Println(raw) // 形状意外时原样输出，不吞内容
		return
	}
	fmt.Println(string(res.Answers))
}

func truncateStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func fail(format string, a ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", a...)
	os.Exit(1)
}
