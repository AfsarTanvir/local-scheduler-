package ai

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const claudeTestKey = "sk-test-0123456789"

// fakeClaude answers every request with status and reply, and keeps the
// last request.
type fakeClaude struct {
	Provider
	status int
	reply  string
	header http.Header
	path   string
	body   map[string]any
	raw    string
}

func newFakeClaude(t *testing.T) *fakeClaude {
	t.Helper()
	f := &fakeClaude{status: http.StatusOK}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		f.header, f.path, f.raw, f.body = r.Header, r.URL.String(), string(b), nil
		json.Unmarshal(b, &f.body)
		w.WriteHeader(f.status)
		io.WriteString(w, f.reply)
	}))
	t.Cleanup(srv.Close)
	p, err := New(Config{Provider: "Claude", APIKey: claudeTestKey, Model: "test-model", BaseURL: srv.URL + "/"})
	if err != nil {
		t.Fatal(err)
	}
	f.Provider = p
	return f
}

func TestClaudeToolRoundTrip(t *testing.T) {
	f := newFakeClaude(t)
	f.reply = `{"type":"message","role":"assistant","stop_reason":"tool_use","content":[
		{"type":"thinking","thinking":"","signature":"SIG"},
		{"type":"text","text":"Let me look."},
		{"type":"tool_use","id":"t1","name":"top_jobs","input":{"sort":"failures"}},
		{"type":"tool_use","id":"t2","name":"list_apps","input":{}}]}`
	req := Request{System: "be short", Messages: []Message{{Role: RoleUser, Text: "q0"}, {Role: RoleModel, Text: "a0"}, {Role: RoleUser, Text: "which job fails most?"}},
		Tools: []Tool{{Name: "top_jobs", Description: "d", Parameters: map[string]any{"type": "object"}}, {Name: "list_apps", Description: "d"}}}
	m, err := f.Send(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Calls) != 2 || m.Calls[0].ID != "t1" || m.Calls[0].Name != "top_jobs" || m.Calls[0].Args["sort"] != "failures" || m.Calls[1].ID != "t2" {
		t.Fatalf("calls: %+v", m)
	}
	if f.path != "/v1/messages" || f.header.Get("x-api-key") != claudeTestKey || f.header.Get("anthropic-version") != claudeVersion {
		t.Errorf("request: %s %v", f.path, f.header)
	}
	if f.body["model"] != "test-model" || f.body["system"] != "be short" || f.body["max_tokens"] != float64(claudeMaxTokens) {
		t.Errorf("body: %s", f.raw)
	}
	for _, want := range []string{`{"role":"assistant","content":[{"type":"text","text":"a0"}]}`,
		// A tool without parameters still needs a schema.
		`{"name":"list_apps","description":"d","input_schema":{"properties":{},"type":"object"}}`} {
		if !strings.Contains(f.raw, want) {
			t.Errorf("first request lacks %s: %s", want, f.raw)
		}
	}

	req.Messages = append(req.Messages, m, Message{Role: RoleTool, Results: []Result{
		{CallID: "t1", Name: "top_jobs", Value: []string{"a"}}, {CallID: "t2", Name: "list_apps", Error: "not allowed"}}})
	f.reply = `{"stop_reason":"end_turn","content":[{"type":"thinking","thinking":"hidden","signature":"S2"},{"type":"text","text":"Job a "},{"type":"text","text":"failed most."}]}`
	if m, err = f.Send(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if m.Text != "Job a failed most." || len(m.Calls) != 0 {
		t.Fatalf("answer: %+v", m)
	}
	// The model's turn goes back as it came, signature included; all results
	// in one user message after it.
	want := `{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"SIG"},{"type":"text","text":"Let me look."},` +
		`{"type":"tool_use","id":"t1","name":"top_jobs","input":{"sort":"failures"}},{"type":"tool_use","id":"t2","name":"list_apps","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"[\"a\"]"},{"type":"tool_result","tool_use_id":"t2","content":"not allowed","is_error":true}]}`
	if !strings.Contains(f.raw, want) {
		t.Errorf("second request lacks\n%s\n%s", want, f.raw)
	}
}

func TestClaudeErrors(t *testing.T) {
	f := newFakeClaude(t)
	apiErr := func(kind string) string {
		return `{"type":"error","error":{"type":"` + kind + `","message":"about ` + claudeTestKey + `"}}`
	}
	halfCall := `[{"type":"tool_use","id":"t","name":"x","input":{}}]`
	for _, c := range []struct {
		status int
		reply  string
		want   error
		text   string
	}{
		{401, apiErr("authentication_error"), ErrAuth, "[key]"},
		{403, apiErr("permission_error"), ErrAuth, "[key]"},
		{402, apiErr("billing_error"), ErrBilling, "[key]"},
		{400, `{"error":{"type":"invalid_request_error","message":"Your credit balance is too low to access the Anthropic API."}}`, ErrBilling, "too low"},
		{404, apiErr("not_found_error"), ErrModel, "[key]"},
		{429, apiErr("rate_limit_error"), ErrRateLimited, "[key]"},
		{529, apiErr("overloaded_error"), ErrBusy, "[key]"},
		{400, apiErr("invalid_request_error"), ErrRequest, "about [key]"},
		{302, ``, nil, "302"},
		{500, `oops`, nil, "500"},
		{200, `not json`, nil, "bad reply"},
		{200, `{"stop_reason":"refusal","stop_details":{"category":"cyber"},"content":` + halfCall + `}`, ErrRefused, "cyber"},
		{200, `{"stop_reason":"refusal","stop_details":null,"content":[]}`, ErrRefused, ""},
		{200, `{"stop_reason":"max_tokens","content":` + halfCall + `}`, nil, "cut off"},
		{200, `{"stop_reason":"something_new","content":` + halfCall + `}`, nil, "something_new"},
		{200, `{"stop_reason":"end_turn","content":` + halfCall + `}`, nil, "empty answer"},
		{200, `{"stop_reason":"end_turn","content":[]}`, nil, "empty answer"},
	} {
		f.status, f.reply = c.status, c.reply
		m, err := f.Send(context.Background(), Request{Messages: []Message{{Role: RoleUser, Text: "q"}}})
		if err == nil || (c.want != nil && !errors.Is(err, c.want)) || !strings.Contains(err.Error(), c.text) || strings.Contains(err.Error(), claudeTestKey) {
			t.Errorf("%d %s: %+v, %v", c.status, c.reply, m, err)
		}
	}
}

func TestNewClaude(t *testing.T) {
	for _, c := range []Config{{Provider: "claude", Model: "m"}, {Provider: "claude", APIKey: "k"}, {Provider: "claude", APIKey: "k", Model: "m", BaseURL: "http://example.com"}} {
		if _, err := New(c); err == nil {
			t.Errorf("%+v accepted", c)
		}
	}
	for _, name := range Providers {
		if p, err := New(Config{Provider: name, APIKey: "k", Model: "m"}); err != nil || p.Name() != name {
			t.Errorf("%s: %v %v", name, p, err)
		}
	}
}
