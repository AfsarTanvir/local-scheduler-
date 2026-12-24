package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/AfsarTanvir/local-scheduler-/internal/ai"
	"github.com/AfsarTanvir/local-scheduler-/internal/job"
	"github.com/AfsarTanvir/local-scheduler-/internal/scheduler"
	"github.com/AfsarTanvir/local-scheduler-/internal/store"
)

// scripted is a fake provider: each Send returns the next step's reply and
// records the request.
type scripted struct {
	mu    sync.Mutex
	steps []func(ai.Request) (ai.Message, error)
	seen  []ai.Request
}

func (p *scripted) Name() string { return "fake" }

func (p *scripted) Send(_ context.Context, r ai.Request) (ai.Message, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.seen = append(p.seen, r)
	if len(p.steps) == 0 {
		return ai.Message{Role: ai.RoleModel, Text: "done"}, nil
	}
	f := p.steps[0]
	p.steps = p.steps[1:]
	return f(r)
}

func call(name string, args map[string]any) func(ai.Request) (ai.Message, error) {
	return func(ai.Request) (ai.Message, error) {
		return ai.Message{Role: ai.RoleModel, Calls: []ai.Call{{ID: "c-" + name, Name: name, Args: args}}}, nil
	}
}

func answer(text string) func(ai.Request) (ai.Message, error) {
	return func(ai.Request) (ai.Message, error) { return ai.Message{Role: ai.RoleModel, Text: text}, nil }
}

// lastResults returns the tool results the model was sent last, as JSON.
func (p *scripted) lastResults(t *testing.T) string {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	msgs := p.seen[len(p.seen)-1].Messages
	b, _ := json.Marshal(msgs[len(msgs)-1].Results)
	return string(b)
}

const secretJob = `{"name":"nightly invoices","retries":0,"code":"invoice:cust-77","schedule":"0 2 * * *","type":"http",
	"http":{"url":"http://secret.example/hook?token=s3cr3t","headers":{"Authorization":"Bearer hdr-s3cr3t"},"body":"{\"card\":\"4111\"}"}}`

// assistantServer has apps x and y, each with one job, and the fake provider.
func assistantServer(t *testing.T, p ai.Provider) (send func(method, path, key, body string) *httptest.ResponseRecorder, x, y string) {
	t.Helper()
	send, x, y, _ = assistantServerStore(t, p)
	return
}

func assistantServerStore(t *testing.T, p ai.Provider) (send func(method, path, key, body string) *httptest.ResponseRecorder, x, y string, st store.Store) {
	t.Helper()
	st = openStore(t)
	srv := New(st, scheduler.New(st, fakeRun), false, "admin")
	srv.AI = p
	h := srv.Handler()
	send = func(method, path, key, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	x, y = newAppKey(t, send, "x"), newAppKey(t, send, "y")
	for _, k := range []string{x, y} {
		if rec := send("POST", "/jobs", k, secretJob); rec.Code != http.StatusCreated {
			t.Fatalf("job: %d %s", rec.Code, rec.Body)
		}
	}
	return send, x, y, st
}

func ask(q string) string {
	b, _ := json.Marshal(map[string]any{"messages": []map[string]string{{"role": "user", "text": q}}})
	return string(b)
}

func TestAssistantOff(t *testing.T) {
	send, _, _ := assistantServer(t, nil)
	if rec := send("POST", "/assistant", "admin", ask("hi")); rec.Code != http.StatusServiceUnavailable || errorCode(t, rec) != "assistant_off" {
		t.Fatalf("off: %d %s", rec.Code, rec.Body)
	}
	var me map[string]any
	json.Unmarshal(send("GET", "/me", "admin", "").Body.Bytes(), &me)
	if me["assistant"] != false {
		t.Fatalf("me: %v", me)
	}
}

func TestAssistantToolLoop(t *testing.T) {
	p := &scripted{steps: []func(ai.Request) (ai.Message, error){
		call("list_jobs", map[string]any{}),
		answer("You have one job, nightly invoices."),
	}}
	send, x, _ := assistantServer(t, p)
	rec := send("POST", "/assistant", x, ask("what jobs do I have?"))
	var out struct {
		Answer string
		Tools  []string
	}
	json.Unmarshal(rec.Body.Bytes(), &out)
	if rec.Code != http.StatusOK || out.Answer != "You have one job, nightly invoices." || len(out.Tools) != 1 || out.Tools[0] != "list_jobs" {
		t.Fatalf("answer: %d %s", rec.Code, rec.Body)
	}
	res := p.lastResults(t)
	if !strings.Contains(res, `"more":false`) {
		t.Fatalf("no more flag: %s", res)
	}
	if !strings.Contains(res, `"name":"nightly invoices"`) || !strings.Contains(res, `"app":"x"`) || strings.Contains(res, `"app":"y"`) {
		t.Fatalf("x's key must see only x's job: %s", res)
	}
	// The app key's model is offered no list of all applications.
	for _, tool := range p.seen[0].Tools {
		if tool.Name == "list_apps" {
			t.Fatal("list_apps offered to an application key")
		}
	}
	if !strings.Contains(p.seen[0].System, "only the application x") {
		t.Fatalf("system prompt: %s", p.seen[0].System)
	}
}

func TestAssistantCannotSeeOtherApps(t *testing.T) {
	p := &scripted{steps: []func(ai.Request) (ai.Message, error){
		call("usage", map[string]any{"groupBy": "job", "app": "y"}),
		call("list_apps", map[string]any{}),
		answer("no"),
	}}
	send, x, _ := assistantServer(t, p)
	if rec := send("POST", "/assistant", x, ask("show me y")); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	p.mu.Lock()
	first, _ := json.Marshal(p.seen[1].Messages[len(p.seen[1].Messages)-1].Results)
	p.mu.Unlock()
	if !strings.Contains(string(first), "can only see the application x") {
		t.Fatalf("other app: %s", first)
	}
	if res := p.lastResults(t); !strings.Contains(res, "not allowed") {
		t.Fatalf("list_apps for an app key: %s", res)
	}
}

// No tool may send target URLs, headers, bodies, output or error text.
func TestAssistantToolsSendNoSecrets(t *testing.T) {
	steps := []func(ai.Request) (ai.Message, error){}
	for _, c := range []struct {
		name string
		args map[string]any
	}{
		{"list_jobs", nil}, {"usage", map[string]any{"groupBy": "job"}}, {"status_now", nil},
		{"failed_runs", nil}, {"list_apps", nil},
	} {
		steps = append(steps, call(c.name, c.args))
	}
	p := &scripted{steps: append(steps, answer("ok"))}
	send, _, _, st := assistantServerStore(t, p)
	// A failed run with output and error text.
	jobs, _ := st.List()
	now := time.Now()
	id, _ := st.StartRun(jobs[0].ID, now)
	if err := st.FinishRun(jobs[0].ID, job.Run{ID: id, StartedAt: now, FinishedAt: now, Status: job.StatusFailed, Attempts: 1,
		HTTPStatus: 500, Output: "body with s3cr3t", Error: "dial secret.example: refused"}); err != nil {
		t.Fatal(err)
	}
	if rec := send("POST", "/assistant", "admin", ask("tell me everything")); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	all, _ := json.Marshal(p.seen)
	for _, secret := range []string{"secret.example", "s3cr3t", "4111", "Authorization", "cust-77"} {
		if strings.Contains(string(all), secret) {
			t.Errorf("%q reached the provider", secret)
		}
	}
	if !strings.Contains(string(all), "nightly invoices") || !strings.Contains(string(all), `"y"`) || !strings.Contains(string(all), `"httpStatus":500`) {
		t.Errorf("expected names in the results: %.400s", all)
	}
}

func TestAssistantBadToolArgs(t *testing.T) {
	p := &scripted{steps: []func(ai.Request) (ai.Message, error){
		call("usage", map[string]any{"groupBy": "job", "from": "yesterday"}),
		call("failed_runs", map[string]any{"limit": 9999.0}),
		call("nope", nil),
		answer("sorry"),
	}}
	send, _, _ := assistantServer(t, p)
	if rec := send("POST", "/assistant", "admin", ask("q")); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for i, want := range []string{"RFC 3339", "1 to 50", `no tool named \"nope\"`} {
		msgs := p.seen[i+1].Messages
		b, _ := json.Marshal(msgs[len(msgs)-1].Results)
		if !strings.Contains(string(b), want) {
			t.Errorf("step %d: %s", i, b)
		}
	}
}

func TestAssistantRequests(t *testing.T) {
	p := &scripted{}
	send, _, _ := assistantServer(t, p)
	long := strings.Repeat("a", assistantMaxChars+1)
	for _, body := range []string{
		`{"messages":[]}`,
		`{"messages":[{"role":"assistant","text":"hi"}]}`,
		`{"messages":[{"role":"system","text":"hi"}]}`,
		`{"messages":[{"role":"user","text":"  "}]}`,
		ask(long),
	} {
		if rec := send("POST", "/assistant", "admin", body); rec.Code != http.StatusBadRequest {
			t.Errorf("%.60s: %d", body, rec.Code)
		}
	}
	if rec := send("POST", "/assistant", "", ask("q")); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no key: %d", rec.Code)
	}
	// History is passed on, in order.
	body := `{"messages":[{"role":"user","text":"a"},{"role":"assistant","text":"b"},{"role":"user","text":"c"}]}`
	if rec := send("POST", "/assistant", "admin", body); rec.Code != http.StatusOK {
		t.Fatalf("history: %d %s", rec.Code, rec.Body)
	}
	m := p.seen[len(p.seen)-1].Messages
	if len(m) != 3 || m[1].Role != ai.RoleModel || m[2].Text != "c" {
		t.Fatalf("history: %+v", m)
	}
	// Rate limit per caller.
	var last int
	for range assistantPerMin + 1 {
		last = send("POST", "/assistant", "admin", ask("q")).Code
	}
	if last != http.StatusTooManyRequests {
		t.Fatalf("rate limit: %d", last)
	}
}

func TestAssistantProviderErrors(t *testing.T) {
	for _, c := range []struct {
		err  error
		code int
		name string
	}{
		{ai.ErrBusy, 503, "assistant_busy"},
		{ai.ErrRateLimited, 503, "assistant_busy"},
		{ai.ErrAuth, 502, "assistant_key"},
		{ai.ErrRefused, 422, "assistant_refused"},
		{errors.New("boom at https://proxy.internal"), 502, "assistant_failed"},
	} {
		p := &scripted{steps: []func(ai.Request) (ai.Message, error){func(ai.Request) (ai.Message, error) { return ai.Message{}, c.err }}}
		send, _, _ := assistantServer(t, p)
		rec := send("POST", "/assistant", "admin", ask("q"))
		if rec.Code != c.code || errorCode(t, rec) != c.name {
			t.Errorf("%v: %d %s", c.err, rec.Code, rec.Body)
		}
		if strings.Contains(rec.Body.String(), "proxy.internal") {
			t.Errorf("internal address shown to the asker: %s", rec.Body)
		}
	}
	// A model that keeps calling tools is stopped.
	loop := &scripted{}
	for range assistantRounds {
		loop.steps = append(loop.steps, call("status_now", nil))
	}
	send, _, _ := assistantServer(t, loop)
	if rec := send("POST", "/assistant", "admin", ask("q")); rec.Code != http.StatusBadGateway || errorCode(t, rec) != "assistant_gave_up" {
		t.Fatalf("loop: %d %s", rec.Code, rec.Body)
	}
}

func TestViewerMayAsk(t *testing.T) {
	h, _ := usersServer(t)
	owner := &browser{t: t, h: h}
	owner.send("POST", "/login", `{"email":"owner@example.com","password":"correct horse battery"}`, false)
	owner.send("POST", "/users", `{"email":"v@example.com","password":"viewer password 1","role":"viewer"}`, true)
	viewer := &browser{t: t, h: h}
	viewer.send("POST", "/login", `{"email":"v@example.com","password":"viewer password 1"}`, false)
	// Through the viewer check; the assistant is off on this server.
	if rec := viewer.send("POST", "/assistant", ask("q"), true); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("viewer: %d %s", rec.Code, rec.Body)
	}
	if rec := viewer.send("POST", "/assistant", ask("q"), false); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer without csrf header: %d", rec.Code)
	}
}

func TestAssistantHistoryLimits(t *testing.T) {
	p := &scripted{steps: []func(ai.Request) (ai.Message, error){answer(strings.Repeat("é", assistantMaxReply+10))}}
	send, _, _ := assistantServer(t, p)
	// Bangla counts characters, not bytes: 1500 characters are 4500 bytes.
	rec := send("POST", "/assistant", "admin", ask(strings.Repeat("ক", 1500)))
	var out struct{ Answer string }
	json.Unmarshal(rec.Body.Bytes(), &out)
	if rec.Code != http.StatusOK || utf8.RuneCountInString(out.Answer) != assistantMaxReply {
		t.Fatalf("%d, answer of %d characters", rec.Code, utf8.RuneCountInString(out.Answer))
	}
	// That long answer can be sent back as history, and a history whose
	// first question was cut off still works.
	b, _ := json.Marshal(map[string]any{"messages": []map[string]string{
		{"role": "assistant", "text": out.Answer}, {"role": "user", "text": "and then?"}}})
	if rec := send("POST", "/assistant", "admin", string(b)); rec.Code != http.StatusOK {
		t.Fatalf("history: %d %s", rec.Code, rec.Body)
	}
	if m := p.seen[len(p.seen)-1].Messages; len(m) != 1 || m[0].Role != ai.RoleUser {
		t.Fatalf("leading answer not dropped: %+v", m)
	}
}

func TestAssistantSaysWhenRowsAreLeftOut(t *testing.T) {
	p := &scripted{steps: []func(ai.Request) (ai.Message, error){
		call("list_jobs", map[string]any{"limit": 1.0}),
		answer("ok"),
	}}
	send, _, _ := assistantServer(t, p)
	send("POST", "/assistant", "admin", ask("q"))
	p.mu.Lock()
	defer p.mu.Unlock()
	msgs := p.seen[1].Messages
	if b, _ := json.Marshal(msgs[len(msgs)-1].Results); !strings.Contains(string(b), `"more":true`) {
		t.Errorf("list_jobs: %s", b)
	}
	if r := firstRows([]int{1, 2, 3}, 2); r["more"] != true || len(r["rows"].([]int)) != 2 {
		t.Errorf("firstRows cut: %v", r)
	}
	if r := firstRows([]int{1, 2}, 2); r["more"] != false || len(r["rows"].([]int)) != 2 {
		t.Errorf("firstRows whole: %v", r)
	}
	// list_apps has no parameters, so no (empty) schema is sent.
	for _, tool := range p.seen[0].Tools {
		if tool.Name == "list_apps" && tool.Parameters != nil {
			t.Fatalf("list_apps schema: %v", tool.Parameters)
		}
	}
}

func TestAssistantBlankAnswers(t *testing.T) {
	p := &scripted{steps: []func(ai.Request) (ai.Message, error){answer("\n  ")}}
	send, _, _ := assistantServer(t, p)
	if rec := send("POST", "/assistant", "admin", ask("q")); rec.Code != http.StatusBadGateway {
		t.Fatalf("blank answer: %d %s", rec.Code, rec.Body)
	}
	// A blank answer in the history is skipped, not refused.
	body := `{"messages":[{"role":"user","text":"a"},{"role":"assistant","text":"  "},{"role":"user","text":"b"}]}`
	if rec := send("POST", "/assistant", "admin", body); rec.Code != http.StatusOK {
		t.Fatalf("blank in history: %d %s", rec.Code, rec.Body)
	}
}

// slowFake answers after a moment, so two questions overlap.
type slowFake struct{}

func (slowFake) Name() string { return "slow" }
func (slowFake) Send(ctx context.Context, _ ai.Request) (ai.Message, error) {
	time.Sleep(200 * time.Millisecond)
	return ai.Message{Role: ai.RoleModel, Text: "ok"}, nil
}

func TestAssistantOneQuestionAtATime(t *testing.T) {
	send, x, _ := assistantServer(t, ai.Limited(slowFake{}, 5))
	first := make(chan int)
	go func() { first <- send("POST", "/assistant", "admin", ask("q")).Code }()
	time.Sleep(50 * time.Millisecond)
	if rec := send("POST", "/assistant", x, ask("q")); rec.Code != http.StatusServiceUnavailable || errorCode(t, rec) != "assistant_busy" {
		t.Fatalf("second while first runs: %d %s", rec.Code, rec.Body)
	}
	if code := <-first; code != http.StatusOK {
		t.Fatalf("first: %d", code)
	}
	// Refused questions don't count against x's 3 a minute.
	for range 3 {
		if rec := send("POST", "/assistant", x, ask("q")); rec.Code != http.StatusOK {
			t.Fatalf("x's question: %d %s", rec.Code, rec.Body)
		}
	}
	if rec := send("POST", "/assistant", x, ask("q")); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("x's 4th: %d", rec.Code)
	}
}

func TestAssistantRefusesWhenQueueIsLong(t *testing.T) {
	// 2 a minute; the first question takes both turns (a tool call and the
	// answer), so a second one's 3 turns can't fit in 90 s.
	limited := ai.Limited(&scripted{steps: []func(ai.Request) (ai.Message, error){call("status_now", nil), answer("ok")}}, 2)
	send, _, _ := assistantServer(t, limited)
	if rec := send("POST", "/assistant", "admin", ask("q")); rec.Code != http.StatusOK {
		t.Fatalf("first: %d %s", rec.Code, rec.Body)
	}
	start := time.Now()
	rec := send("POST", "/assistant", "admin", ask("q"))
	if rec.Code != http.StatusServiceUnavailable || errorCode(t, rec) != "assistant_busy" || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("second: %d %s", rec.Code, rec.Body)
	}
	if time.Since(start) > time.Second {
		t.Fatal("refused only after waiting")
	}
}

func TestAssistantTimezone(t *testing.T) {
	p := &scripted{}
	send, _, _ := assistantServer(t, p)
	body := `{"timezone":"Asia/Dhaka","messages":[{"role":"user","text":"failed yesterday?"}]}`
	if rec := send("POST", "/assistant", "admin", body); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if sys := p.seen[0].System; !strings.Contains(sys, "Asia/Dhaka") || !strings.Contains(sys, time.Now().In(time.FixedZone("BDT", 6*3600)).Format("2006-01-02")) {
		t.Fatalf("prompt: %s", sys)
	}
	for _, tz := range []string{"Mars/Base", "Local"} {
		if rec := send("POST", "/assistant", "admin", `{"timezone":"`+tz+`","messages":[{"role":"user","text":"q"}]}`); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", tz, rec.Code)
		}
	}
}
