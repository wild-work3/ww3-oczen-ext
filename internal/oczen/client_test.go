package oczen

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/wild-work3/ww3-protocol/chat"
)

var sesRe = regexp.MustCompile(`^ses_[0-9a-f]{12}[0-9A-Za-z]{14}$`)

func TestLocalShapes(t *testing.T) {
	var gotPath, gotSes, gotProj string
	var gotBody map[string]any
	var hdr http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		hdr = r.Header.Clone()
		gotSes = r.Header.Get("x-opencode-session")
		gotProj = r.Header.Get("x-opencode-project")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":1,\"total_tokens\":4}}\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()

	c := NewClient(Config{BaseURL: srv.URL})
	if got := c.base(""); got != srv.URL {
		t.Fatalf("base override = %q", got)
	}
	c2 := NewClient(Config{})
	if c2.base(AnonymousKey) != AnonymousBase {
		t.Fatalf("anon base = %q", c2.base(AnonymousKey))
	}
	if c2.base("sk-abc") != DefaultBase {
		t.Fatalf("keyed base = %q", c2.base("sk-abc"))
	}

	body, _ := json.Marshal(map[string]any{"model": "big-pickle", "messages": []map[string]any{{"role": "user", "content": "x"}}})
	rc, status, _, err := c.ChatStream(context.Background(), AnonymousAuth(), body)
	if err != nil || rc == nil || status != 200 {
		t.Fatalf("ChatStream err=%v status=%d", err, status)
	}
	var text strings.Builder
	usage, finish, perr := ParseStream(rc, func(ev string, p any) error {
		if ev == "text.delta" {
			text.WriteString(p.(map[string]any)["content"].(string))
		}
		return nil
	}, "big-pickle")
	rc.Close()
	if perr != nil || finish != "stop" || usage == nil || usage.TotalTokens != 4 || text.String() != "hi" {
		t.Fatalf("parse perr=%v finish=%q usage=%v text=%q", perr, finish, usage, text.String())
	}

	if gotPath != EpChat {
		t.Fatalf("path=%q", gotPath)
	}
	if !sesRe.MatchString(gotSes) || !descendingTimePartPattern.MatchString(gotSes[4:16]) {
		t.Fatalf("session shape bad: %q", gotSes)
	}
	if len(gotProj) != 40 || strings.ToLower(gotProj) != gotProj || strings.Contains(gotProj, "prj_") {
		t.Fatalf("project id bad: %q", gotProj)
	}
	for _, h := range []string{"User-Agent", "x-opencode-client", "x-opencode-session", "x-opencode-session-id", "x-session-affinity", "X-Session-Id", "x-opencode-project"} {
		if hdr.Get(h) == "" {
			t.Fatalf("missing header %s", h)
		}
	}
	if hdr.Get("x-opencode-request") != "" {
		t.Fatalf("must not send x-opencode-request")
	}
	if hdr.Get("Authorization") != "Bearer public" {
		t.Fatalf("auth = %q", hdr.Get("Authorization"))
	}
	if gotBody["stream"] != true {
		t.Fatalf("stream not true")
	}
	tools, _ := gotBody["tools"].([]any)
	names := map[string]bool{}
	for _, tv := range tools {
		fn, _ := tv.(map[string]any)["function"].(map[string]any)
		if n, ok := fn["name"].(string); ok {
			names[n] = true
		}
	}
	if !names["bash"] || !names["read"] {
		t.Fatalf("stub tools missing: %v", names)
	}
	var _ = chat.Usage{}
}
