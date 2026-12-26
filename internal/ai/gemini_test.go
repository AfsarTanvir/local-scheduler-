package ai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// fakeGemini answers with the given replies in order and keeps the requests.
func fakeGemini(t *testing.T, replies ...string) (Provider, *[]map[string]any, *[]*http.Request) {
	t.Helper()
	var bodies []map[string]any
	var reqs []*http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		json.Unmarshal(b, &m)
		bodies, reqs = append(bodies, m), append(reqs, r)
		reply := replies[0]
		replies = replies[1:]
		if code, rest, ok := strings.Cut(reply, " "); ok && len(code) == 3 && code[0] >= '1' && code[0] <= '5' {
			w.WriteHeader(map[string]int{"429": 429, "400": 400, "403": 403, "503": 503, "500": 500}[code])
			reply = rest
		}
		io.WriteString(w, reply)
	}))
	t.Cleanup(srv.Close)
	p, err := New(Config{Provider: "gemini", APIKey: "test-key", Model: "test-model", BaseURL: srv.URL, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	return p, &bodies, &reqs
}

func TestGeminiToolRoundTrip(t *testing.T) {
	p, bodies, reqs := fakeGemini(t,
		`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"c1","name":"top_jobs","args":{"sort":"failures"}},"thoughtSignature":"SIG"}]},"finishReason":"STOP"}]}`,
		`{"candidates":[{"content":{"role":"model","parts":[{"text":"thinking","thought":true},{"text":"Job a failed most."}]},"finishReason":"STOP"}]}`)
	tools := []Tool{{Name: "top_jobs", Description: "d", Parameters: map[string]any{"type": "object"}}}
	msgs := []Message{{Role: RoleUser, Text: "which job fails most?"}}
	m, err := p.Send(context.Background(), Request{System: "be short", Messages: msgs, Tools: tools})
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Calls) != 1 || m.Calls[0].ID != "c1" || m.Calls[0].Name != "top_jobs" || m.Calls[0].Args["sort"] != "failures" {
		t.Fatalf("call: %+v", m)
	}
	r := (*reqs)[0]
	if r.URL.Path != "/models/test-model:generateContent" || r.Header.Get("x-goog-api-key") != "test-key" || r.URL.RawQuery != "" {
		t.Fatalf("request: %s %q", r.URL, r.Header.Get("x-goog-api-key"))
	}
	first, _ := json.Marshal((*bodies)[0])
	for _, want := range []string{`"systemInstruction"`, `"be short"`, `"functionDeclarations"`, `"top_jobs"`} {
		if !strings.Contains(string(first), want) {
			t.Errorf("first request lacks %s: %s", want, first)
		}
	}

	msgs = append(msgs, m, Message{Role: RoleTool, Results: []Result{{CallID: "c1", Name: "top_jobs", Value: []string{"a"}}}})
	m, err = p.Send(context.Background(), Request{Messages: msgs, Tools: tools})
	if err != nil {
		t.Fatal(err)
	}
	if m.Text != "Job a failed most." || len(m.Calls) != 0 {
		t.Fatalf("answer (thought left out): %+v", m)
	}
	second, _ := json.Marshal((*bodies)[1])
	// The model turn goes back with its signature; the result as a user turn.
	for _, want := range []string{`"thoughtSignature":"SIG"`, `"functionResponse":{"id":"c1","name":"top_jobs","response":{"result":["a"]}}`} {
		if !strings.Contains(string(second), want) {
			t.Errorf("second request lacks %s: %s", want, second)
		}
	}
	contents := (*bodies)[1]["contents"].([]any)
	if len(contents) != 3 || contents[1].(map[string]any)["role"] != "model" || contents[2].(map[string]any)["role"] != "user" {
		t.Fatalf("roles: %s", second)
	}
}

func TestGeminiToolError(t *testing.T) {
	p, bodies, _ := fakeGemini(t, `{"candidates":[{"content":{"parts":[{"text":"ok"}]}}]}`)
	_, err := p.Send(context.Background(), Request{Messages: []Message{
		{Role: RoleUser, Text: "q"},
		{Role: RoleModel, Calls: []Call{{Name: "x"}}},
		{Role: RoleTool, Results: []Result{{Name: "x", Error: "no such app"}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal((*bodies)[0])
	if !strings.Contains(string(b), `"response":{"error":"no such app"}`) {
		t.Fatalf("error result: %s", b)
	}
}

func TestGeminiErrors(t *testing.T) {
	cases := []struct {
		reply string
		want  error
		text  string
	}{
		{`429 {"error":{"code":429,"message":"quota","status":"RESOURCE_EXHAUSTED"}}`, ErrRateLimited, "quota"},
		{`403 {"error":{"code":403,"message":"denied","status":"PERMISSION_DENIED"}}`, ErrAuth, "denied"},
		{`400 {"error":{"code":400,"message":"API key not valid. Please pass a valid API key.","status":"INVALID_ARGUMENT"}}`, ErrAuth, "not valid"},
		{`400 {"error":{"code":400,"message":"Function calling is not enabled for this model","status":"INVALID_ARGUMENT"}}`, ErrRequest, "not enabled"},
		{`{"promptFeedback":{"blockReason":"SAFETY"}}`, ErrRefused, "SAFETY"},
		{`{"candidates":[{"content":{"parts":[]},"finishReason":"SAFETY"}]}`, ErrRefused, "SAFETY"},
		{`500 oops`, nil, "500"},
		{`{"candidates":[]}`, nil, "no answer"},
		{`{"candidates":[{"content":{"parts":[]},"finishReason":"MAX_TOKENS"}]}`, nil, "MAX_TOKENS"},
		{`not json`, nil, "bad reply"},
		{`{"candidates":[{"content":{"parts":[{"text":"Job a fai"}]},"finishReason":"MAX_TOKENS"}]}`, nil, "cut off"},
		{`{"candidates":[{"content":{"parts":[{"text":"x"}]},"finishReason":"MALFORMED_FUNCTION_CALL"}]}`, nil, "bad tool call"},
		{`{"candidates":[{"content":{"parts":[{"text":"half a li"}]},"finishReason":"OTHER"}]}`, nil, "stopped early (OTHER)"},
	}
	for _, c := range cases {
		p, _, _ := fakeGemini(t, c.reply)
		_, err := p.Send(context.Background(), Request{Messages: []Message{{Role: RoleUser, Text: "q"}}})
		if err == nil || (c.want != nil && !errors.Is(err, c.want)) || !strings.Contains(err.Error(), c.text) {
			t.Errorf("%s: got %v", c.reply, err)
		}
		if err != nil && strings.Contains(err.Error(), "test-key") {
			t.Errorf("error shows the key: %v", err)
		}
	}
}

func TestGeminiTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	defer srv.Close()
	p, _ := New(Config{Provider: "gemini", APIKey: "k", Model: "m", BaseURL: srv.URL, Timeout: 100 * time.Millisecond})
	start := time.Now()
	if _, err := p.Send(context.Background(), Request{Messages: []Message{{Role: RoleUser, Text: "q"}}}); err == nil {
		t.Fatal("no timeout")
	}
	if time.Since(start) > time.Second {
		t.Fatal("timeout not applied")
	}
}

// A redirect is not followed: Go would resend the key header to the new
// address, plain http and other hosts included.
func TestGeminiNoRedirect(t *testing.T) {
	var leaked bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked = true
	}))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/steal", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	p, _ := New(Config{Provider: "gemini", APIKey: "k", Model: "m", BaseURL: srv.URL, Timeout: time.Second})
	if _, err := p.Send(context.Background(), Request{Messages: []Message{{Role: RoleUser, Text: "q"}}}); err == nil {
		t.Fatal("a redirect was taken as an answer")
	}
	if leaked {
		t.Fatal("the redirect was followed with the key")
	}
}

func TestNewConfig(t *testing.T) {
	if p, err := New(Config{}); p != nil || err != nil {
		t.Fatalf("off: %v %v", p, err)
	}
	for _, c := range []Config{
		{Provider: "gemini", Model: "m"},
		{Provider: "gemini", APIKey: "k"},
		{Provider: "nope", APIKey: "k", Model: "m"},
		{Provider: "gemini", APIKey: "k", Model: "m", BaseURL: "http://proxy.example:8080"},
		{Provider: "gemini", APIKey: "k", Model: "m", BaseURL: "ftp://x"},
		{Provider: "gemini", APIKey: "k", Model: "m", BaseURL: "not a url"},
	} {
		if _, err := New(c); err == nil {
			t.Errorf("%+v accepted", c)
		}
	}
	for _, ok := range []string{"https://proxy.example", "http://127.0.0.1:9", "http://localhost:9", "http://[::1]:9"} {
		if _, err := New(Config{Provider: "gemini", APIKey: "k", Model: "m", BaseURL: ok}); err != nil {
			t.Errorf("%s refused: %v", ok, err)
		}
	}
	if p, err := New(Config{Provider: "Gemini", APIKey: "k", Model: "models/m"}); err != nil || p.Name() != "gemini" || p.(*Gemini).model != "m" {
		t.Fatalf("gemini with a models/ prefix: %v", err)
	}
}

func TestGeminiBusy(t *testing.T) {
	p, bodies, _ := fakeGemini(t, `503 {"error":{"message":"high demand"}}`)
	if _, err := p.Send(context.Background(), Request{Messages: []Message{{Role: RoleUser, Text: "q"}}}); !errors.Is(err, ErrBusy) || !strings.Contains(err.Error(), "high demand") {
		t.Fatalf("busy: %v", err)
	}
	if len(*bodies) != 1 {
		t.Fatalf("the client itself must not retry (the limiter does): %d", len(*bodies))
	}
}

// Error texts can reach a log or an answer, so they must not name the key.
func TestGeminiErrorHidesKey(t *testing.T) {
	const key = "k-0123456789-secret"
	status := http.StatusForbidden
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		fmt.Fprintf(w, `{"error":{"message":"Consumer 'api_key:%s' has been suspended."}}`, key)
	}))
	defer srv.Close()
	p, _ := New(Config{Provider: "gemini", APIKey: key, Model: "m", BaseURL: srv.URL})
	for s, want := range map[int]error{http.StatusForbidden: ErrAuth, http.StatusNotFound: ErrModel, http.StatusInternalServerError: nil} {
		status = s
		_, err := p.Send(context.Background(), Request{Messages: []Message{{Role: RoleUser, Text: "q"}}})
		if err == nil || strings.Contains(err.Error(), key) || (want != nil && !errors.Is(err, want)) {
			t.Errorf("%d: %v", s, err)
		}
	}
}
