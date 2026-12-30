package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	srv.AI, srv.ShareAI = p, true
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
	// The page sends the browser's zone; one this server cannot load
	// falls back to UTC instead of making every question fail.
	for _, tz := range []string{"Etc/Unknown", "Local"} { // 3 questions a minute per asker
		p.mu.Lock()
		p.seen = nil
		p.mu.Unlock()
		if rec := send("POST", "/assistant", "admin", `{"timezone":"`+tz+`","messages":[{"role":"user","text":"q"}]}`); rec.Code != http.StatusOK {
			t.Errorf("%s: %d %s", tz, rec.Code, rec.Body)
			continue
		}
		if sys := p.seen[0].System; !strings.Contains(sys, "UTC") || strings.Contains(sys, tz) {
			t.Errorf("%s: prompt: %s", tz, sys)
		}
	}
}

// proposals asks once with the given tool calls and returns the actions.
func proposals(t *testing.T, send func(string, string, string, string) *httptest.ResponseRecorder, key string, p *scripted, calls ...func(ai.Request) (ai.Message, error)) ([]proposal, *scripted) {
	t.Helper()
	p.mu.Lock()
	p.steps = append(calls, answer("Ready to confirm below."))
	p.seen = nil
	p.mu.Unlock()
	rec := send("POST", "/assistant", key, ask("do it"))
	if rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	var out struct{ Actions []proposal }
	json.Unmarshal(rec.Body.Bytes(), &out)
	return out.Actions, p
}

func TestAssistantProposesAndConfirmRuns(t *testing.T) {
	p := &scripted{}
	send, x, _ := assistantServer(t, p)
	acts, _ := proposals(t, send, x, p, call("propose_pause_job", map[string]any{"job": "Nightly Invoices"}))
	if len(acts) != 1 || acts[0].Method != "POST" || !strings.HasSuffix(acts[0].Path, "/pause") ||
		acts[0].Summary != `Pause job "nightly invoices" (application x)` {
		t.Fatalf("proposal: %+v", acts)
	}
	// Proposing changed nothing.
	var jobs []job.Job
	json.Unmarshal(send("GET", "/jobs", x, "").Body.Bytes(), &jobs)
	if !jobs[0].Enabled {
		t.Fatal("proposing paused the job")
	}
	// The model was told it is not done.
	if res := p.lastResults(t); !strings.Contains(res, "Not done yet") {
		t.Fatalf("result to model: %s", res)
	}
	// Confirming makes the call.
	rec := sendVia(t, send, acts[0], x)
	if rec.Code != http.StatusOK {
		t.Fatalf("confirm: %d %s", rec.Code, rec.Body)
	}
	json.Unmarshal(send("GET", "/jobs", x, "").Body.Bytes(), &jobs)
	if jobs[0].Enabled {
		t.Fatal("not paused after confirm")
	}
	// Now it is paused: pausing again is refused, resuming is proposed.
	acts, p = proposals(t, send, x, p, call("propose_pause_job", map[string]any{"job": "nightly invoices"}))
	if len(acts) != 0 || !strings.Contains(p.lastResults(t), "already paused") {
		t.Fatalf("pause twice: %+v %s", acts, p.lastResults(t))
	}
}

// sendVia makes a proposal's call as the page would.
func sendVia(t *testing.T, send func(string, string, string, string) *httptest.ResponseRecorder, a proposal, key string) *httptest.ResponseRecorder {
	t.Helper()
	body := ""
	if a.Body != nil {
		b, _ := json.Marshal(a.Body)
		body = string(b)
	}
	return send(a.Method, a.Path, key, body) // the X-Via marker is checked in TestAuditMarksAssistant
}

func TestAssistantActionScope(t *testing.T) {
	p := &scripted{}
	send, x, _ := assistantServer(t, p)
	// An app key sees only its own jobs: y's job of the same name is not found
	// as ambiguous, and admin tools are not offered.
	acts, p := proposals(t, send, x, p, call("propose_delete_job", map[string]any{"job": "nightly invoices"}),
		call("propose_delete_app", map[string]any{"name": "y"}))
	if len(acts) != 1 || acts[0].Kind != "delete_job" || !acts[0].Danger || !strings.Contains(acts[0].Summary, "application x") {
		t.Fatalf("x: %+v", acts)
	}
	if !strings.Contains(p.lastResults(t), "may not make this change") {
		t.Fatalf("delete_app by an app key: %s", p.lastResults(t))
	}
	for _, tool := range p.seen[0].Tools {
		if tool.Name == "propose_delete_app" || tool.Name == "list_keys" || tool.Name == "propose_create_user" {
			t.Fatalf("%s offered to an app key", tool.Name)
		}
	}
	// The admin sees both jobs of that name, so the app must be named.
	acts, p = proposals(t, send, "admin", p, call("propose_run_job", map[string]any{"job": "nightly invoices"}),
		call("propose_run_job", map[string]any{"job": "nightly invoices", "app": "y"}))
	if !strings.Contains(p.seen[1].Messages[len(p.seen[1].Messages)-1].Results[0].Error, "2 jobs are named") ||
		len(acts) != 1 || !strings.Contains(acts[0].Summary, "application y") {
		t.Fatalf("ambiguous: %+v", acts)
	}
}

func TestAssistantAdminProposals(t *testing.T) {
	p := &scripted{}
	send, _, _, st := assistantServerStore(t, p)
	if _, err := st.CreateUser(store.User{Email: "v@example.com", PasswordHash: "x", Role: "viewer", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	// list_keys gives ids and labels, never the keys or their prefixes.
	_, p = proposals(t, send, "admin", p, call("list_keys", map[string]any{"app": "x"}))
	if res := p.lastResults(t); !strings.Contains(res, `"label":"test"`) || strings.Contains(res, "lsk_") || strings.Contains(res, "prefix") {
		t.Fatalf("keys: %s", res)
	}
	acts1, p := proposals(t, send, "admin", p,
		call("propose_create_app", map[string]any{"name": "billing"}),
		call("propose_create_app", map[string]any{"name": "x"}),
		call("propose_create_key", map[string]any{"app": "x", "label": "ci"}),
	)
	acts2, _ := proposals(t, send, "admin", p,
		call("propose_create_user", map[string]any{"email": "New@Example.com", "role": "viewer"}),
		call("propose_set_role", map[string]any{"email": "v@example.com", "role": "owner"}),
	)
	acts := append(acts1, acts2...)
	kinds := []string{}
	for _, a := range acts {
		kinds = append(kinds, a.Kind)
	}
	if strings.Join(kinds, ",") != "create_app,create_key,create_user,set_role" {
		t.Fatalf("kinds: %v", kinds)
	}
	if !acts[2].NeedsPassword || acts[2].Body.(map[string]any)["email"] != "new@example.com" {
		t.Fatalf("create user: %+v", acts[2])
	}
	if acts[3].Summary != "Make v@example.com an owner (now viewer)" || !acts[3].Danger || !acts[1].Danger || !acts[2].Danger {
		t.Fatalf("set role: %+v; key danger %v; viewer user danger %v", acts[3], acts[1].Danger, acts[2].Danger)
	}
	// The proposals work when sent as they are.
	for _, a := range acts[:2] {
		if rec := sendVia(t, send, a, "admin"); rec.Code != http.StatusCreated {
			t.Fatalf("%s: %d %s", a.Kind, rec.Code, rec.Body)
		}
	}
}

// Two jobs of one application may have the same name: the ids tell them apart.
func TestAssistantJobsWithTheSameName(t *testing.T) {
	p := &scripted{}
	send, x, y := assistantServer(t, p)
	var second struct{ ID string }
	json.Unmarshal(send("POST", "/jobs", x, `{"name":"Nightly invoices","schedule":"0 2 * * *","timezone":"Asia/Dhaka","type":"http","http":{"url":"http://localhost:1/a"}}`).Body.Bytes(), &second)
	acts, p := proposals(t, send, x, p, call("propose_pause_job", map[string]any{"job": "nightly invoices"}),
		call("propose_pause_job", map[string]any{"job": second.ID}), call("propose_clear_history", map[string]any{"job": second.ID}))
	msg := p.seen[1].Messages[len(p.seen[1].Messages)-1].Results[0].Error
	if !strings.Contains(msg, second.ID+" (application x, schedule 0 2 * * * Asia/Dhaka)") || !strings.Contains(msg, "schedule 0 2 * * * UTC)") {
		t.Errorf("the ids are not offered: %s", msg)
	}
	if len(acts) != 2 || acts[0].Path != "/jobs/"+second.ID+"/pause" || acts[0].Summary != `Pause job "Nightly invoices" (application x, schedule 0 2 * * * Asia/Dhaka, id `+second.ID+`)` ||
		!strings.Contains(acts[1].Summary, second.ID) {
		t.Fatalf("proposals: %+v", acts)
	}
	// An id opens nothing that the name would not.
	acts, p = proposals(t, send, y, p, call("propose_pause_job", map[string]any{"job": second.ID}))
	if len(acts) != 0 || !strings.Contains(p.lastResults(t), "no job named") {
		t.Fatalf("y pauses x's job: %+v", acts)
	}
}

func TestAssistantClearHistoryProposal(t *testing.T) {
	p := &scripted{}
	send, x, _ := assistantServer(t, p)
	acts, p := proposals(t, send, x, p,
		call("propose_clear_history", map[string]any{"job": 42.0, "status": "failed"}),
		call("propose_clear_history", map[string]any{}),
		call("propose_clear_history", map[string]any{"status": "failed", "before": "2026-12-01T00:00:00Z"}),
	)
	p.mu.Lock()
	notString := p.seen[1].Messages[len(p.seen[1].Messages)-1].Results[0].Error
	first := p.seen[2].Messages[len(p.seen[2].Messages)-1].Results[0].Error
	p.mu.Unlock()
	if !strings.Contains(notString, "must be a string") {
		t.Fatalf("job not a string: %q", notString)
	}
	if !strings.Contains(first, "all=true") {
		t.Fatalf("no filter: %q", first)
	}
	if len(acts) != 1 || acts[0].Path != "/runs?before=2026-12-01T00%3A00%3A00Z&status=failed" ||
		acts[0].Summary != "Delete all failed runs started before 2026-12-01 00:00 UTC, of application x from the history (usage counts are kept)" {
		t.Fatalf("clear: %+v", acts)
	}
	if rec := sendVia(t, send, acts[0], x); rec.Code != http.StatusOK {
		t.Fatalf("confirm: %d %s", rec.Code, rec.Body)
	}
}

func TestViewerGetsNoActionTools(t *testing.T) {
	c := caller{admin: true, viewer: true}
	if tools := actionTools(c); len(tools) != 0 {
		t.Fatalf("viewer offered %d action tools", len(tools))
	}
	s := &Server{}
	if _, err := s.propose(c, ai.Call{Name: "propose_pause_job", Args: map[string]any{"job": "x"}}); err == nil {
		t.Fatal("viewer proposal accepted")
	}
	if !strings.Contains(changeRules(c), "viewer") {
		t.Fatal("prompt for viewers")
	}
}

func TestAuditMarksAssistant(t *testing.T) {
	p := &scripted{steps: []func(ai.Request) (ai.Message, error){call("propose_create_app", map[string]any{"name": "via"}), answer("ok")}}
	st := openStore(t)
	srv := New(st, scheduler.New(st, fakeRun), false, "admin")
	srv.AI, srv.ShareAI = p, true
	h := srv.Handler()
	do := func(method, path, body string, hdr map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer admin")
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	var out struct{ Actions []proposal }
	json.Unmarshal(do("POST", "/assistant", ask("q"), nil).Body.Bytes(), &out)
	a := out.Actions[0]
	if len(a.Token) != 32 {
		t.Fatalf("token: %q", a.Token)
	}
	last := func() string {
		entries, _ := st.Audit(store.AuditFilter{})
		return entries[0].Actor
	}
	// A made-up token or one for another request is not marked.
	do("POST", "/applications", `{"name":"other"}`, map[string]string{"X-Assistant-Proposal": "made-up"})
	if last() != "admin" {
		t.Fatalf("made-up token: %s", last())
	}
	do("DELETE", "/applications/other", "", map[string]string{"X-Assistant-Proposal": a.Token})
	if last() != "admin" {
		t.Fatalf("token used for another request: %s", last())
	}
	// A failed try (bad body) does not use up the token.
	do(a.Method, a.Path, `{"name":"Not Valid"}`, map[string]string{"X-Assistant-Proposal": a.Token})
	// The proposal's own request is, once.
	b, _ := json.Marshal(a.Body)
	do(a.Method, a.Path, string(b), map[string]string{"X-Assistant-Proposal": a.Token})
	if last() != "ai:admin" {
		t.Fatalf("confirmed: %s", last())
	}
	do("DELETE", "/applications/via", "", nil)
	do(a.Method, a.Path, string(b), map[string]string{"X-Assistant-Proposal": a.Token})
	if last() != "admin" {
		t.Fatalf("token used twice: %s", last())
	}
	// A token works only for the caller it was given to.
	var out2 struct{ Actions []proposal }
	p.mu.Lock()
	p.steps = []func(ai.Request) (ai.Message, error){call("propose_create_app", map[string]any{"name": "via2"}), answer("ok")}
	p.mu.Unlock()
	json.Unmarshal(do("POST", "/assistant", ask("q"), nil).Body.Bytes(), &out2)
	if !srv.tokens.use(out2.Actions[0].Token, "admin", "POST", "/applications", time.Now()) {
		t.Fatal("admin's own token refused")
	}
	srv.tokens.issue(&out2.Actions[0], "admin", time.Now())
	if srv.tokens.use(out2.Actions[0].Token, "key:lsk_other", "POST", "/applications", time.Now()) {
		t.Fatal("another caller used the admin's token")
	}
}

func TestAssistantKeepsProposalsWhenItGivesUp(t *testing.T) {
	p := &scripted{steps: []func(ai.Request) (ai.Message, error){call("propose_run_job", map[string]any{"job": "nightly invoices"})}}
	for range assistantRounds - 1 {
		p.steps = append(p.steps, call("status_now", nil))
	}
	send, x, _ := assistantServer(t, p)
	rec := send("POST", "/assistant", x, ask("q"))
	var out struct{ Actions []proposal }
	json.Unmarshal(rec.Body.Bytes(), &out)
	if rec.Code != http.StatusOK || len(out.Actions) != 1 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

func TestAssistantKeepsProposalsWhenProviderFails(t *testing.T) {
	p := &scripted{steps: []func(ai.Request) (ai.Message, error){
		call("propose_run_job", map[string]any{"job": "nightly invoices"}),
		func(ai.Request) (ai.Message, error) { return ai.Message{}, ai.ErrRateLimited },
	}}
	send, x, _ := assistantServer(t, p)
	rec := send("POST", "/assistant", x, ask("q"))
	var out struct{ Actions []proposal }
	json.Unmarshal(rec.Body.Bytes(), &out)
	if rec.Code != http.StatusOK || len(out.Actions) != 1 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

func TestAssistantProposalWithEmptyAnswer(t *testing.T) {
	p := &scripted{steps: []func(ai.Request) (ai.Message, error){
		call("propose_create_key", map[string]any{"app": "x", "label": strings.Repeat("ক", 40)}), // 120 bytes
		call("propose_run_job", map[string]any{"job": "nightly invoices", "app": "x"}),
		answer(" "),
	}}
	send, _, _ := assistantServer(t, p)
	rec := send("POST", "/assistant", "admin", ask("q"))
	var out struct {
		Answer  string
		Actions []proposal
	}
	json.Unmarshal(rec.Body.Bytes(), &out)
	if rec.Code != http.StatusOK || len(out.Actions) != 1 || out.Answer == "" {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if r := p.seen[1].Messages[len(p.seen[1].Messages)-1].Results[0]; !strings.Contains(r.Error, "too long") {
		t.Fatalf("long label: %+v", r)
	}
}

// What the provider says about a limit can name the key owner's account:
// only for the asker's own key is it passed on.
func TestSharedKeyLimitHidesProviderText(t *testing.T) {
	for _, limit := range []error{ai.ErrRateLimited, ai.ErrBusy} {
		for _, own := range []bool{true, false} {
			rec := httptest.NewRecorder()
			writeAIError(rec, fmt.Errorf("%w: account acme", limit), own)
			body := rec.Body.String()
			if rec.Code != http.StatusServiceUnavailable || strings.Contains(body, "acme") != own || !strings.Contains(body, limit.Error()) {
				t.Errorf("own=%v: %d %s", own, rec.Code, body)
			}
		}
	}
}

// A single turn may take as long as the question has left.
func TestProviderTimeoutCoversAQuestion(t *testing.T) {
	if ai.DefaultTimeout <= assistantTimeout {
		t.Errorf("a request is cut off after %s, but a question has %s", ai.DefaultTimeout, assistantTimeout)
	}
}
