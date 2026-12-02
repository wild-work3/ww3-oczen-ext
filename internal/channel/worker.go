package channel

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"wild-work3/oczen-ext/internal/oczen"
	"github.com/wild-work3/ww3-protocol/chat"
	"github.com/wild-work3/ww3-protocol/errkind"
	"github.com/wild-work3/ww3-protocol/plugin"
)

// generate 实现 chat.generate 流式对话（8 步顺序见 port_spec）。
func (d *Daemon) generate(ctx context.Context, raw Raw, emit plugin.Emit) (Raw, *Err) {
	var req chat.GenerateRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, errf(errkind.BadParams, errkind.ScopeRequest, "请求体解析失败: %v", err)
	}
	// 陷阱 20：渠道配置在 req.ChannelConfig 里（不是顶层 params），
	// 而 mergeConfig 会用请求内嵌配置覆盖外层 config.json。
	cfg := channelConfig(raw)
	cfg = mergeConfig(cfg, req)

	// 模型前缀校验：core 可能下发 "oczen/<id>"；剥前缀后必须仍属本渠道。
	// 只校验**前缀**不校验目录：键控车道的付费模型清单是上游动态下发的，
	// 本地白名单会误杀合法模型（匿名车道由上游免费档校验兜底）。
	model, merr := stripModel(req.Model)
	if merr != nil {
		return nil, errf(errkind.ModelBlocked, errkind.ScopeModel, "%s", merr.Error())
	}

	a, rerr := d.account(ctx, cfg, req.AccountUID)
	if rerr != nil {
		return nil, errf(rerr.Kind, scopeOfKind(rerr.Kind), "%s", rerr.Msg)
	}
	client := d.client(cfg)

	body, err := buildUpstreamBody(&req, model)
	if err != nil {
		return nil, errf(errkind.BadParams, errkind.ScopeRequest, "构造上游请求失败: %v", err)
	}

	start := time.Now()
	rc, status, respBody, err := client.ChatStream(ctx, a, body)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
			return nil, errf(errkind.Cancel, errkind.ScopeRequest, "请求已取消")
		}
		e := oczen.AsError(err, errkind.Server)
		d.recordChat(a, model, false, e.Kind, nil, 0, time.Since(start))
		return nil, errf(e.Kind, scopeOfKind(e.Kind), "上游请求失败: %s", e.Msg)
	}
	// 陷阱 21：**先判 rc == nil 再 defer rc.Close()** —— 非 200 时 rc 为 nil。
	if rc == nil {
		kind := oczen.Classify(status, string(respBody))
		e := oczen.AsError(errFromStatus(status, respBody), kind)
		d.recordChat(a, model, false, kind, nil, 0, time.Since(start))
		return nil, errf(kind, scopeOfKind(kind), "上游返回 %d: %s", status, e.Msg)
	}
	defer rc.Close()

	usage, finish, perr := oczen.ParseStream(rc, oczen.Emitter(emit), model)
	if perr != nil {
		if errors.Is(perr, context.Canceled) || ctx.Err() != nil {
			return nil, errf(errkind.Cancel, errkind.ScopeRequest, "请求已取消")
		}
		e := oczen.AsError(perr, errkind.Server)
		if errors.Is(perr, oczen.ErrIdleTimeout) {
			e = oczen.AsError(perr, errkind.IdleTimeout)
		}
		d.recordChat(a, model, false, e.Kind, usage, 0, time.Since(start))
		return nil, errf(e.Kind, scopeOfKind(e.Kind), "流式读取失败: %s", e.Msg)
	}

	if finish == "" {
		finish = "stop"
	}
	_ = emit("finish_reason", map[string]any{"reason": finish})
	if usage == nil {
		usage = &chat.Usage{}
	}
	_ = emit("usage", usage)
	_ = emit("completed", map[string]any{})

	d.recordChat(a, model, true, "", usage, 0, time.Since(start))
	return mustJSON(usage), nil
}

// stripModel 剥掉渠道前缀并校验归属。
//
// 接受 "oczen/<id>" 与裸 "<id>"（CLI 直调），拒绝其它渠道前缀
// （那说明 core 路由错了，报 ModelBlocked 而不是硬发上游）。
func stripModel(model string) (string, error) {
	m := strings.TrimSpace(model)
	if m == "" {
		return "", errors.New("请求缺 model 字段")
	}
	if i := strings.Index(m, "/"); i >= 0 {
		if m[:i] != PluginID {
			return "", errors.New("模型 " + m + " 不属于本渠道（前缀应为 " + PluginID + "/）")
		}
		m = strings.TrimSpace(m[i+1:])
		if m == "" {
			return "", errors.New("模型名为空")
		}
	}
	return m, nil
}

// buildUpstreamBody 构造上游 JSON 请求体：透传 OpenAI 字段，强制删除推理档位，
// 并按需注入 stream_options 以获得 usage。
//
// 免费档校验（第二道）由 oczen.ChatStream 里的 EnsureAgentShape 注入
// stream=true + bash/read 桩工具，故这里不必重复。
func buildUpstreamBody(req *chat.GenerateRequest, model string) ([]byte, error) {
	m := map[string]any{}
	if len(req.Extra) > 0 {
		if err := json.Unmarshal(req.Extra, &m); err != nil {
			return nil, err
		}
	}
	delete(m, "channel_config")
	delete(m, "account_uid")
	delete(m, "conversation_id")
	// 上游无「推理档位」概念：下发 reasoning_effort/thinking 只可能被拒或削弱，
	// 故一律删除（与旧版 forceUpstreamDeepThinking 同款取舍）。
	delete(m, "reasoning_effort")
	delete(m, "thinking")
	m["model"] = model
	m["messages"] = req.Messages
	m["stream"] = true
	if len(req.Tools) > 0 {
		m["tools"] = req.Tools
	}
	if req.ToolChoice != nil {
		m["tool_choice"] = req.ToolChoice
	}
	if req.Temperature != nil {
		m["temperature"] = *req.Temperature
	}
	if req.MaxTokens != nil {
		m["max_tokens"] = *req.MaxTokens
	}
	if _, ok := m["stream_options"]; !ok {
		m["stream_options"] = map[string]any{"include_usage": true}
	}
	return json.Marshal(m)
}

// errFromStatus 把上游非 200 响应转为可分类错误。
func errFromStatus(status int, body []byte) error {
	msg := string(body)
	var env struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Msg     string `json:"msg"`
		Error   struct {
			Message string `json:"message"`
			Type    string `json:"type"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &env) == nil {
		switch {
		case env.Message != "":
			msg = env.Message
		case env.Error.Message != "":
			msg = env.Error.Message
		case env.Msg != "":
			msg = env.Msg
		}
	}
	return oczen.NewErr(oczen.Classify(status, msg), status, msg)
}

// recordChat 记录一次对话统计（fail-open）。
func (d *Daemon) recordChat(a *oczen.Auth, model string, ok bool, kind errkind.Kind, usage *chat.Usage, firstTokenMs int, dtime time.Duration) {
	rec := statRecord{
		Kind:  "chat",
		OK:    ok,
		Model: model,
		Time:  dtime,
	}
	if a != nil {
		rec.Account = a.UID
		rec.Region = a.RegionOf()
	}
	if kind != "" {
		rec.ErrKind = kind
	}
	rec.FirstTokenMs = firstTokenMs
	if usage != nil {
		rec.PromptTokens = usage.PromptTokens
		rec.CompletionTokens = usage.CompletionTokens
		rec.TotalTokens = usage.TotalTokens
		rec.PromptReported = usage.PromptReported
		rec.CompletionReported = usage.CompletionReported
		rec.TotalReported = usage.TotalReported
		if usage.Cache != nil {
			rec.CachedTokens = usage.Cache.Cached
			rec.CachedReported = usage.Cache.CachedReported
		}
		if rec.FirstTokenMs == 0 && usage.FirstTokenMs > 0 {
			rec.FirstTokenMs = int(usage.FirstTokenMs)
		}
	} else {
		rec.PromptTokens = -1
		rec.CompletionTokens = -1
		rec.TotalTokens = -1
	}
	d.appendStat(rec)
}
