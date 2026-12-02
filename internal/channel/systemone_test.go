package channel

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/wild-work3/ww3-protocol/errkind"
)

// TestSystemoneDecideLocal 用本地假上游跑 systemone.decide（不触真实上游）。
// 断言：注入固定模型、usage 归一（input/output → prompt/completion）、answers 原样透传。
func TestSystemoneDecideLocal(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/systemone" {
			t.Errorf("路径应为 /systemone，实际 %s", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer public" {
			t.Errorf("匿名车道应为 Bearer public，实际 %q", r.Header.Get("Authorization"))
		}
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"model":"jev-1.13-free","answers":{"refund":{"type":"noul","noul":0.92}},"usage":{"input_tokens":444,"output_tokens":69},"cost":"0"}`))
	}))
	defer srv.Close()

	d := NewDaemon(t.TempDir())
	cfg, _ := json.Marshal(map[string]any{"base_url": srv.URL})
	params, _ := json.Marshal(map[string]any{
		"state":     "客户要求退款",
		"questions": map[string]any{"refund": map[string]any{"type": "noul"}},
		"config":    json.RawMessage(cfg),
	})
	res, e := d.systemoneDecide(context.Background(), params)
	if e != nil {
		t.Fatalf("systemone err: %+v", e)
	}
	// 上游必须收到固定决策模型（客户端不得自选）
	if gotBody["model"] != "jev-1.13-free" {
		t.Fatalf("上游 model=%v，应为 jev-1.13-free", gotBody["model"])
	}
	var out struct {
		Model   string         `json:"model"`
		Answers map[string]any `json:"answers"`
		Usage   map[string]int `json:"usage"`
		Cost    string         `json:"cost"`
	}
	if err := json.Unmarshal(res, &out); err != nil {
		t.Fatalf("result 解析失败: %v（%s）", err, res)
	}
	if out.Usage["prompt_tokens"] != 444 || out.Usage["completion_tokens"] != 69 {
		t.Fatalf("usage 归一失败: %v", out.Usage)
	}
	if out.Usage["total_tokens"] != 513 {
		t.Fatalf("total 应补算 444+69=513，实际 %d", out.Usage["total_tokens"])
	}
	if out.Cost != "0" {
		t.Fatalf("cost 应原样透传，实际 %q", out.Cost)
	}
	if _, ok := out.Answers["refund"]; !ok {
		t.Fatalf("answers 应原样透传: %v", out.Answers)
	}
}

// TestSystemoneUnreportedUsageOmitted 未上报的 usage 字段必须省略，不写 0 冒充。
func TestSystemoneUnreportedUsageOmitted(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"answers":{}}`))
	}))
	defer srv.Close()

	d := NewDaemon(t.TempDir())
	cfg, _ := json.Marshal(map[string]any{"base_url": srv.URL})
	params, _ := json.Marshal(map[string]any{
		"state": "x", "questions": map[string]any{"a": map[string]any{"type": "noul"}},
		"config": json.RawMessage(cfg),
	})
	res, e := d.systemoneDecide(context.Background(), params)
	if e != nil {
		t.Fatalf("err: %+v", e)
	}
	var out map[string]any
	_ = json.Unmarshal(res, &out)
	if _, ok := out["usage"]; ok {
		t.Fatalf("上游未上报 usage 时不得写 usage 字段: %s", res)
	}
	if out["model"] != "jev-1.13-free" {
		t.Fatalf("model 应回落到固定值: %v", out["model"])
	}
}

// TestSystemoneLocalValidation 本地快速失败：缺 state / 空 questions / 未知模型。
func TestSystemoneLocalValidation(t *testing.T) {
	d := NewDaemon(t.TempDir())
	cases := []struct {
		name   string
		params map[string]any
		want   errkind.Kind
	}{
		{"缺 state", map[string]any{"questions": map[string]any{"a": 1}}, errkind.BadParams},
		{"空 questions", map[string]any{"state": "x", "questions": map[string]any{}}, errkind.BadParams},
		{"未知模型", map[string]any{"state": "x", "questions": map[string]any{"a": 1}, "model": "gpt-4o"}, errkind.ModelBlocked},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p, _ := json.Marshal(c.params)
			_, e := d.systemoneDecide(context.Background(), p)
			if e == nil {
				t.Fatalf("应报错")
			}
			if e.Kind != c.want {
				t.Fatalf("kind=%s，应为 %s", e.Kind, c.want)
			}
		})
	}
}

// TestSystemoneUpstreamError 上游 4xx 必须归 Passthrough（不罚账号），5xx 归 Server。
func TestSystemoneUpstreamError(t *testing.T) {
	for _, tc := range []struct {
		status int
		want   errkind.Kind
	}{
		{400, errkind.Passthrough},
		{429, errkind.SoftRate},
		{500, errkind.Server},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(tc.status)
			_, _ = w.Write([]byte(`{"error":{"message":"boom"}}`))
		}))
		d := NewDaemon(t.TempDir())
		cfg, _ := json.Marshal(map[string]any{"base_url": srv.URL})
		params, _ := json.Marshal(map[string]any{
			"state": "x", "questions": map[string]any{"a": map[string]any{"type": "noul"}},
			"config": json.RawMessage(cfg),
		})
		_, e := d.systemoneDecide(context.Background(), params)
		srv.Close()
		if e == nil {
			t.Fatalf("HTTP %d 应报错", tc.status)
		}
		if e.Kind != tc.want {
			t.Fatalf("HTTP %d kind=%s，应为 %s", tc.status, e.Kind, tc.want)
		}
	}
}
