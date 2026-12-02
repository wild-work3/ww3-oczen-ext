package channel

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"wild-work3/oczen-ext/internal/oczen"
	"github.com/wild-work3/ww3-protocol/chat"
	"github.com/wild-work3/ww3-protocol/plugin"
)

// TestGenerateLocal 用本地假上游跑完整 chat.generate（不触真实上游）。
func TestGenerateLocal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"pong\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":2,\"total_tokens\":7}}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	d := NewDaemon(t.TempDir())
	cfg, _ := json.Marshal(map[string]any{"base_url": srv.URL})
	req := chat.GenerateRequest{
		Model: "oczen/big-pickle", Stream: true,
		Messages:      []chat.ChatMessage{{Role: "user", Content: "hi"}},
		ChannelConfig: cfg,
	}
	params, _ := json.Marshal(req)
	var events []string
	emit := plugin.Emit(func(ev string, p any) error { events = append(events, ev); return nil })

	res, e := d.generate(context.Background(), params, emit)
	if e != nil {
		t.Fatalf("generate err: %+v", e)
	}
	var usage chat.Usage
	if err := json.Unmarshal(res, &usage); err != nil || usage.TotalTokens != 7 {
		t.Fatalf("usage=%s err=%v", res, err)
	}
	want := []string{"text.delta", "finish_reason", "usage", "completed"}
	if strings.Join(events, ",") != strings.Join(want, ",") {
		t.Fatalf("events=%v", events)
	}

	// 跨渠道前缀必须本地拒绝（不发给上游）
	bad, _ := json.Marshal(chat.GenerateRequest{Model: "other/x", ChannelConfig: cfg})
	if _, e := d.generate(context.Background(), bad, emit); e == nil || e.Kind != "model_blocked" {
		t.Fatalf("expected model_blocked, got %+v", e)
	}
}

// TestPickAuthAnonymous 验证匿名车道的三种等价标识与裸模型名。
func TestPickAuthAnonymous(t *testing.T) {
	d := NewDaemon(t.TempDir())
	for _, uid := range []string{"", "oczen-anonymous", "匿名", "public", "oczen-oczen-anonymous"} {
		a, e := d.pickAuth(oczen.Config{}, uid)
		if e != nil || a == nil || !a.IsAnonymous() {
			t.Fatalf("uid=%q → a=%+v e=%+v", uid, a, e)
		}
	}
	if _, e := d.pickAuth(oczen.Config{}, "nope"); e == nil || e.Kind != "auth" {
		t.Fatalf("unknown uid should be auth error, got %+v", e)
	}
	for in, want := range map[string]string{
		"oczen/big-pickle": "big-pickle",
		"big-pickle":       "big-pickle",
	} {
		if got, err := stripModel(in); err != nil || got != want {
			t.Fatalf("stripModel(%q)=%q,%v", in, got, err)
		}
	}
	for _, in := range []string{"", "other/x"} {
		if _, err := stripModel(in); err == nil {
			t.Fatalf("stripModel(%q) should fail", in)
		}
	}
}
