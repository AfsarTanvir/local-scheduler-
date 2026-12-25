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

const openaiTestKey = "sk-test-0123456789"

// fakeOpenAI answers every request with status and reply, and keeps the
// last request.
type fakeOpenAI struct {
	Provider
	status int
	reply  string
	auth   string
	path   string
	raw    string
}

func newFakeOpenAI(t *testing.T) *fakeOpenAI {
	t.Helper()
	f := &fakeOpenAI{status: http.StatusOK}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		f.auth, f.path, f.raw = r.Header.Get("Authorization"), r.URL.String(), string(b)
		w.WriteHeader(f.status)
		io.WriteString(w, f.reply)
	}))
	t.Cleanup(srv.Close)
	p, err := New(Config{Provider: "OpenAI", APIKey: openaiTestKey, Model: "test-model", BaseURL: srv.URL + "/v1/"})
	if err != nil {
		t.Fatal(err)
	}
	f.Provider = p
	return f
}

func TestOpenAIToolRoundTrip(t *testing.T) {
	f := newFakeOpenAI(t)
	items := `{"id":"rs_1","type":"reasoning","summary":[],"encrypted_content":"ENC"},` +
		`{"id":"msg_1","type":"message","status":"completed","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"Let me look.","annotations":[]}]},` +
		`{"id":"fc_1","type":"function_call","status":"completed","call_id":"c1","name":"top_jobs","arguments":"{\"sort\":\"failures\"}"},` +
		`{"id":"fc_2","type":"function_call","status":"completed","call_id":"c2","name":"list_apps","arguments":"{}"}`
	f.reply = `{"status":"completed","error":null,"incomplete_details":null,"output":[` + items + `]}`
	req := Request{System: "be short", Messages: []Message{{Role: RoleUser, Text: "q0"}, {Role: RoleModel, Text: "a0"}, {Role: RoleUser, Text: "which job fails most?"}},
		Tools: []Tool{{Name: "top_jobs", Description: "d", Parameters: map[string]any{"type": "object"}}, {Name: "list_apps", Description: "d"}}}
	m, err := f.Send(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Calls) != 2 || m.Calls[0].ID != "c1" || m.Calls[0].Name != "top_jobs" || m.Calls[0].Args["sort"] != "failures" || m.Calls[1].ID != "c2" {
		t.Fatalf("calls: %+v", m)
	}
	if f.path != "/v1/responses" || f.auth != "Bearer "+openaiTestKey {
		t.Errorf("request: %s %s", f.path, f.auth)
	}
	want := `{"model":"test-model","instructions":"be short","input":[{"role":"user","content":"q0"},{"role":"assistant","content":"a0"},{"role":"user","content":"which job fails most?"}],` +
		`"tools":[{"type":"function","name":"top_jobs","description":"d","parameters":{"type":"object"},"strict":false},` +
		`{"type":"function","name":"list_apps","description":"d","parameters":{"properties":{},"type":"object"},"strict":false}],"store":false}`
	if f.raw != want {
		t.Errorf("first request\n%s\nwant\n%s", f.raw, want)
	}

	req.Messages = append(req.Messages, m, Message{Role: RoleTool, Results: []Result{
		{CallID: "c1", Name: "top_jobs", Value: []string{"a"}}, {CallID: "c2", Name: "list_apps", Error: "not allowed"}}})
	f.reply = `{"status":"completed","output":[{"type":"reasoning"},
		{"type":"message","phase":"commentary","content":[{"type":"output_text","text":"Checking."}]},
		{"type":"message","phase":"final_answer","content":[{"type":"output_text","text":"Job a "},{"type":"output_text","text":"failed most."}]}]}`
	if m, err = f.Send(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if m.Text != "Job a failed most." || len(m.Calls) != 0 {
		t.Fatalf("answer: %+v", m)
	}
	// The model's items go back as they came, then each call's output.
	want = items + `,{"type":"function_call_output","call_id":"c1","output":"[\"a\"]"},` +
		`{"type":"function_call_output","call_id":"c2","output":"{\"error\":\"not allowed\"}"}]`
	if !strings.Contains(f.raw, want) {
		t.Errorf("second request lacks\n%s\n%s", want, f.raw)
	}
}

func TestOpenAIErrors(t *testing.T) {
	f := newFakeOpenAI(t)
	apiErr := func(kind, code string) string {
		b, _ := json.Marshal(map[string]any{"status": 400, // a number, as the real API sends it
			"error": oError{Type: kind, Code: code, Message: "org-acme used " + openaiTestKey}})
		return string(b)
	}
	call := `[{"type":"function_call","call_id":"c","name":"x","arguments":"{}"}]`
	for _, c := range []struct {
		status int
		reply  string
		want   error
		text   string
	}{
		{401, apiErr("invalid_request_error", "invalid_api_key"), ErrAuth, ""},
		{403, apiErr("invalid_request_error", "x"), ErrAuth, ""},
		{403, apiErr("invalid_request_error", "model_not_found"), ErrModel, "[key]"},
		{404, apiErr("invalid_request_error", "model_not_found"), ErrModel, "[key]"},
		{429, apiErr("rate_limit_error", "slow_down"), ErrRateLimited, ""},
		{429, apiErr("tokens", "rate_limit_exceeded"), ErrRateLimited, ""},
		{429, apiErr("insufficient_quota", "insufficient_quota"), ErrBilling, ""},
		{429, apiErr("x", "credit_balance_exhausted"), ErrBilling, ""},
		{429, apiErr("x", "billing_not_active"), ErrBilling, ""},
		{429, apiErr("x", "project_spend_limit_exceeded"), ErrBilling, ""},
		{503, apiErr("service_unavailable_error", "server_is_overloaded"), ErrBusy, ""},
		{400, `{"error":{"type":"invalid_request_error","code":null,"message":"bad"}}`, ErrRequest, "bad"},
		{302, ``, nil, "302"},
		{500, `oops`, nil, "500"},
		{200, `not json`, nil, "bad reply"},
		{200, `{"status":"incomplete","incomplete_details":{"reason":"content_filter"},"output":` + call + `}`, ErrRefused, ""},
		{200, `{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":` + call + `}`, nil, "cut off"},
		{200, `{"status":"failed","error":{"code":"server_error","message":"broke"},"output":` + call + `}`, nil, "broke"},
		{200, `{"status":"completed","output":[{"type":"message","content":[{"type":"refusal","refusal":"no"}]}]}`, ErrRefused, ""},
		{200, `{"status":"completed","output":[{"type":"function_call","call_id":"c","name":"x","arguments":"{\"a"}]}`, nil, "bad tool call"},
		{200, `{"status":"completed","output":[]}`, nil, "empty answer"},
	} {
		f.status, f.reply = c.status, c.reply
		m, err := f.Send(context.Background(), Request{Messages: []Message{{Role: RoleUser, Text: "q"}}})
		if err == nil || (c.want != nil && !errors.Is(err, c.want)) || !strings.Contains(err.Error(), c.text) || strings.Contains(err.Error(), openaiTestKey) {
			t.Errorf("%d %s: %+v, %v", c.status, c.reply, m, err)
		}
		// Only the model error may repeat what the provider said.
		if c.want != nil && c.want != ErrModel && strings.Contains(err.Error(), "org-acme") {
			t.Errorf("%v names the organization", err)
		}
	}
}
