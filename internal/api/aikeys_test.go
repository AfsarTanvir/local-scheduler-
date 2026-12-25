package api

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AfsarTanvir/local-scheduler-/internal/ai"
	"github.com/AfsarTanvir/local-scheduler-/internal/keybox"
	"github.com/AfsarTanvir/local-scheduler-/internal/scheduler"
	"github.com/AfsarTanvir/local-scheduler-/internal/store"
)

const (
	aliceKey = "alice-key-0123456789-AAAA"
	bobKey   = "bob-key-0123456789-BBBB"
	badKey   = "refused-key-0123456789-CCCC"
)

// aiKeysServer has an owner alice and a viewer bob, logged in, and a fake
// Gemini that records the key and path of every request.
type aiKeysServer struct {
	t     *testing.T
	st    store.Store
	srv   *Server
	base  string
	ids   map[string]int64
	mu    sync.Mutex
	calls []string // "<key> <path>"
}

func newAIKeysServer(t *testing.T) *aiKeysServer {
	t.Helper()
	k := &aiKeysServer{t: t, st: openStore(t), ids: map[string]int64{}}
	gemini := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("x-goog-api-key")
		k.mu.Lock()
		k.calls = append(k.calls, key+" "+r.URL.Path)
		k.mu.Unlock()
		if key == badKey {
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"API key not valid."}}`)
			return
		}
		if body, _ := io.ReadAll(r.Body); strings.Contains(r.URL.Path, "no-tools") && strings.Contains(string(body), "functionDeclarations") {
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"Function calling is not enabled for `+key+` `+strings.Repeat("x", 500)+`"}}`)
			return
		}
		if strings.Contains(r.URL.Path, "unknown") {
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"error":{"code":404,"status":"NOT_FOUND","message":"models/unknown is not found"}}`)
			return
		}
		io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"hello"}]},"finishReason":"STOP"}]}`)
	}))
	t.Cleanup(gemini.Close)
	k.base = gemini.URL
	k.srv = New(k.st, scheduler.New(k.st, fakeRun), false, "admin")
	k.secret(strings.Repeat("s", 32))
	for name, role := range map[string]string{"alice": "owner", "bob": "viewer"} {
		u, err := k.st.CreateUser(store.User{Email: name + "@example.com", PasswordHash: "x", Role: role, CreatedAt: time.Now()})
		if err == nil {
			err = k.st.CreateSession(hashToken(name), u.ID, time.Now().Add(time.Hour))
		}
		if err != nil {
			t.Fatal(err)
		}
		k.ids[name] = u.ID
	}
	return k
}

// secret starts users' own keys over with another server secret.
func (k *aiKeysServer) secret(s string) {
	k.t.Helper()
	box, err := keybox.New(s)
	if err != nil {
		k.t.Fatal(err)
	}
	k.srv.UserAI = NewUserAI(box, map[string]string{"gemini": k.base}, 0)
	k.srv.aiLimiter = nil // these tests ask more than 3 questions a minute
}

// as sends a request as alice, bob or "admin" (the admin key), or with an
// application key.
func (k *aiKeysServer) as(who, method, path, body string) *httptest.ResponseRecorder {
	k.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if _, ok := k.ids[who]; ok {
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: who})
		req.Header.Set(csrfHeader, "test")
	} else {
		req.Header.Set("Authorization", "Bearer "+who)
	}
	rec := httptest.NewRecorder()
	k.srv.Handler().ServeHTTP(rec, req)
	return rec
}

func (k *aiKeysServer) want(rec *httptest.ResponseRecorder, status int, code string) {
	k.t.Helper()
	if rec.Code != status || (code != "" && errorCode(k.t, rec) != code) {
		k.t.Fatalf("want %d %s, got %d %s", status, code, rec.Code, rec.Body)
	}
}

func (k *aiKeysServer) save(who, key string) {
	k.t.Helper()
	k.want(k.as(who, "PUT", "/me/ai-key", `{"provider":"gemini","model":"models/m-1","key":"`+key+`"}`), http.StatusOK, "")
}

func (k *aiKeysServer) lastCall() string {
	k.mu.Lock()
	defer k.mu.Unlock()
	if len(k.calls) == 0 {
		return ""
	}
	return k.calls[len(k.calls)-1]
}

func TestEachUserAsksWithTheirOwnKey(t *testing.T) {
	k := newAIKeysServer(t)
	k.want(k.as("alice", "POST", "/assistant", ask("hi")), http.StatusConflict, "ai_key_missing")
	k.save("alice", aliceKey)
	k.want(k.as("bob", "POST", "/assistant", ask("hi")), http.StatusConflict, "ai_key_missing")
	k.save("bob", bobKey) // a viewer may too
	for who, key := range map[string]string{"alice": aliceKey, "bob": bobKey} {
		k.want(k.as(who, "POST", "/assistant", ask("hi")), http.StatusOK, "")
		if got := k.lastCall(); got != key+" /models/m-1:generateContent" {
			t.Errorf("%s asked with %q", who, got)
		}
		k.want(k.as(who, "POST", "/me/ai-key/test", ""), http.StatusOK, "")
	}

	// Nothing gives a key back, not even to its owner or in the audit log.
	for _, path := range []string{"/me/ai-key", "/me", "/users", "/audit"} {
		body := k.as("alice", "GET", path, "").Body.String()
		if strings.Contains(body, aliceKey) || strings.Contains(body, bobKey) || strings.Contains(body, "BBBB") {
			t.Errorf("GET %s shows a key: %s", path, body)
		}
	}
	saved, err := k.st.AIKey(k.ids["alice"])
	if err != nil || strings.Contains(string(saved.Sealed), "alice-key") || saved.Last4 != "AAAA" {
		t.Fatalf("stored: %+v %v", saved, err)
	}

	// Another user's sealed key copied into bob's row does not open.
	saved.UserID = k.ids["bob"]
	if err := k.st.PutAIKey(saved); err != nil {
		t.Fatal(err)
	}
	k.want(k.as("bob", "POST", "/assistant", ask("hi")), http.StatusConflict, "ai_key_unreadable")
}

// The server's own key is for whoever runs the server, unless shared.
func TestServerKeyIsNotSharedByDefault(t *testing.T) {
	k := newAIKeysServer(t)
	server := &scripted{}
	k.srv.AI = server
	app := newAppKey(t, func(method, path, key, body string) *httptest.ResponseRecorder { return k.as(key, method, path, body) }, "x")
	assistant := func(who string) any {
		var me map[string]any
		json.Unmarshal(k.as(who, "GET", "/me", "").Body.Bytes(), &me)
		return me["assistant"]
	}

	k.want(k.as("admin", "POST", "/assistant", ask("hi")), http.StatusOK, "")
	k.want(k.as("alice", "POST", "/assistant", ask("hi")), http.StatusConflict, "ai_key_missing")
	k.want(k.as(app, "POST", "/assistant", ask("hi")), http.StatusServiceUnavailable, "assistant_off")
	if len(server.seen) != 1 || assistant("admin") != true || assistant("alice") != true || assistant(app) != false {
		t.Fatalf("server key used %d times; shown: %v %v %v", len(server.seen), assistant("admin"), assistant("alice"), assistant(app))
	}

	k.srv.ShareAI = true
	k.want(k.as("alice", "POST", "/assistant", ask("hi")), http.StatusOK, "")
	k.want(k.as(app, "POST", "/assistant", ask("hi")), http.StatusOK, "")
	if len(server.seen) != 3 {
		t.Fatalf("server key used %d times", len(server.seen))
	}

	// A user's own key comes first, and its failure never spends the server's.
	k.save("alice", badKey)
	rec := k.as("alice", "POST", "/assistant", ask("hi"))
	k.want(rec, http.StatusBadGateway, "assistant_key")
	if !strings.Contains(rec.Body.String(), "your key") || strings.Contains(rec.Body.String(), "AI_API_KEY") {
		t.Errorf("message: %s", rec.Body)
	}
	k.want(k.as("alice", "POST", "/me/ai-key/test", ""), http.StatusBadGateway, "assistant_key")
	k.secret(strings.Repeat("t", 32))
	k.want(k.as("alice", "POST", "/assistant", ask("hi")), http.StatusConflict, "ai_key_unreadable")
	if !strings.Contains(k.as("alice", "GET", "/me/ai-key", "").Body.String(), `"readable":false`) {
		t.Error("an unreadable key is not reported")
	}
	if len(server.seen) != 3 {
		t.Fatal("the server's key was used for a user with their own")
	}

	// Without users' own keys and without sharing, users have no assistant.
	k.srv.UserAI, k.srv.ShareAI = nil, false
	k.want(k.as("bob", "POST", "/assistant", ask("hi")), http.StatusServiceUnavailable, "assistant_off")
	k.want(k.as("bob", "GET", "/me/ai-key", ""), http.StatusServiceUnavailable, "ai_keys_off")
	if assistant("bob") != false {
		t.Error("assistant shown to bob")
	}
}

func TestChangeAndDeleteAIKey(t *testing.T) {
	k := newAIKeysServer(t)
	for name, body := range map[string]string{
		"no key yet":       `{"provider":"gemini","model":"m"}`,
		"unknown provider": `{"provider":"other","model":"m","key":"` + aliceKey + `"}`,
		"no model":         `{"provider":"gemini","model":"","key":"` + aliceKey + `"}`,
		"model with path":  `{"provider":"gemini","model":"../x:y","key":"` + aliceKey + `"}`,
		"short key":        `{"provider":"gemini","model":"m","key":"short"}`,
		"key with newline": `{"provider":"gemini","model":"m","key":"0123456789\n0123456789"}`,
	} {
		t.Run(name, func(t *testing.T) {
			if rec := k.as("alice", "PUT", "/me/ai-key", body); rec.Code != http.StatusBadRequest || strings.Contains(rec.Body.String(), aliceKey) {
				t.Errorf("%d %s", rec.Code, rec.Body)
			}
		})
	}
	k.want(k.as("admin", "GET", "/me/ai-key", ""), http.StatusForbidden, "forbidden")
	k.want(k.as("alice", "DELETE", "/me/ai-key", ""), http.StatusNotFound, "not_found")

	// Only the model changes when no key is sent.
	k.save("alice", aliceKey)
	k.want(k.as("alice", "PUT", "/me/ai-key", `{"provider":"gemini","model":"m-2"}`), http.StatusOK, "")
	k.want(k.as("alice", "POST", "/assistant", ask("hi")), http.StatusOK, "")
	if got := k.lastCall(); got != aliceKey+" /models/m-2:generateContent" {
		t.Errorf("asked with %q", got)
	}
	k.want(k.as("alice", "PUT", "/me/ai-key", `{"provider":"gemini","model":"unknown"}`), http.StatusOK, "")
	k.want(k.as("alice", "POST", "/me/ai-key/test", ""), http.StatusBadGateway, "assistant_model")
	// A new key is used from the next question on.
	k.save("alice", bobKey)
	k.want(k.as("alice", "POST", "/assistant", ask("hi")), http.StatusOK, "")
	if got := k.lastCall(); !strings.HasPrefix(got, bobKey) {
		t.Errorf("asked with %q", got)
	}
	k.want(k.as("alice", "DELETE", "/me/ai-key", ""), http.StatusNoContent, "")
	k.want(k.as("alice", "POST", "/assistant", ask("hi")), http.StatusConflict, "ai_key_missing")

	// A cookie alone cannot change it (CSRF).
	req := httptest.NewRequest("PUT", "/me/ai-key", strings.NewReader(`{"provider":"gemini","model":"m","key":"`+aliceKey+`"}`))
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: "alice"})
	rec := httptest.NewRecorder()
	k.srv.Handler().ServeHTTP(rec, req)
	k.want(rec, http.StatusForbidden, "csrf")

	// Disabling a user deletes their key.
	k.save("bob", bobKey)
	if err := k.st.DisableUser(k.ids["bob"], time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := k.st.AIKey(k.ids["bob"]); err != store.ErrNoAIKey {
		t.Errorf("bob's key after disabling: %v", err)
	}
	if err := k.st.PutAIKey(store.AIKey{UserID: k.ids["bob"], Sealed: []byte("x")}); err != store.ErrUserNotFound {
		t.Errorf("a key was saved for a disabled user: %v", err)
	}
}

// Testing a key does not use up the questions.
func TestAIKeyTestsHaveTheirOwnLimit(t *testing.T) {
	k := newAIKeysServer(t)
	k.srv.aiLimiter = newLimiter(assistantPerMin)
	k.save("alice", aliceKey)
	for range assistantPerMin {
		k.want(k.as("alice", "POST", "/me/ai-key/test", ""), http.StatusOK, "")
	}
	k.want(k.as("alice", "POST", "/me/ai-key/test", ""), http.StatusTooManyRequests, "rate_limited")
	k.want(k.as("alice", "POST", "/assistant", ask("hi")), http.StatusOK, "")
}

// A test must fail when every question would, and say why.
func TestAIKeyTestIsLikeAQuestion(t *testing.T) {
	k := newAIKeysServer(t)
	k.save("bob", bobKey)
	k.want(k.as("bob", "PUT", "/me/ai-key", `{"provider":"gemini","model":"no-tools"}`), http.StatusOK, "")
	for _, rec := range []*httptest.ResponseRecorder{k.as("bob", "POST", "/me/ai-key/test", ""), k.as("bob", "POST", "/assistant", ask("hi"))} {
		k.want(rec, http.StatusBadGateway, "assistant_request")
		if body := rec.Body.String(); !strings.Contains(body, "Function calling is not enabled for [key]") || strings.Contains(body, bobKey) || len(body) > 600 {
			t.Errorf("message: %s", body)
		}
	}
	// With the server's key the provider's text stays in the log.
	server, err := ai.New(ai.Config{Provider: "gemini", Model: "no-tools", APIKey: aliceKey, BaseURL: k.base})
	if err != nil {
		t.Fatal(err)
	}
	k.srv.AI = server
	rec := k.as("admin", "POST", "/assistant", ask("hi"))
	k.want(rec, http.StatusBadGateway, "assistant_failed")
	if strings.Contains(rec.Body.String(), "Function calling") {
		t.Errorf("shows the provider's text: %s", rec.Body)
	}
}

// Changing only the model must not bring back a key that was replaced or
// deleted after it was read.
func TestModelChangeDoesNotRestoreAKey(t *testing.T) {
	k := newAIKeysServer(t)
	k.save("alice", aliceKey)
	old, _ := k.st.AIKey(k.ids["alice"])
	k.save("alice", bobKey)
	if err := k.st.SetAIModel(old, "m", time.Now()); err != store.ErrNoAIKey {
		t.Errorf("after replacing: %v", err)
	}
	k.want(k.as("alice", "DELETE", "/me/ai-key", ""), http.StatusNoContent, "")
	if err := k.st.SetAIModel(old, "m", time.Now()); err != store.ErrNoAIKey {
		t.Errorf("after deleting: %v", err)
	}
}

// Someone who sets another user's password could log in as them, and must
// not get to spend their key.
func TestPasswordSetByAnotherDeletesAIKey(t *testing.T) {
	k := newAIKeysServer(t)
	for who, key := range map[string]string{"alice": aliceKey, "bob": bobKey} {
		k.save(who, key)
	}
	path := func(who string) string { return fmt.Sprintf("/users/%d/password", k.ids[who]) }
	k.want(k.as("alice", "POST", path("bob"), `{"password":"a new password 12"}`), http.StatusNoContent, "")
	k.want(k.as("alice", "POST", path("alice"), `{"password":"a new password 12"}`), http.StatusNoContent, "")
	if _, err := k.st.AIKey(k.ids["bob"]); err != store.ErrNoAIKey {
		t.Errorf("bob's key after alice set it: %v", err)
	}
	if _, err := k.st.AIKey(k.ids["alice"]); err != nil {
		t.Errorf("alice's key after changing it themselves: %v", err)
	}
}

// The request limit belongs to the key: saving it again, another model or
// another user does not start it over, and other keys do not share it.
func TestAIKeyLimitIsPerKey(t *testing.T) {
	u := newAIKeysServer(t).srv.UserAI
	now := time.Now()
	a := u.limiter("gemini", aliceKey, now)
	if a != u.limiter("gemini", aliceKey, now.Add(time.Minute)) || a == u.limiter("gemini", bobKey, now.Add(time.Minute)) {
		t.Fatal("not one limiter per key")
	}
	u.limiter("gemini", bobKey, now.Add(time.Minute+2*keyLimitIdle))
	if n := len(u.limits); n != 1 {
		t.Fatalf("%d limiters in memory: unused ones should be dropped", n)
	}
}

// Users pick their provider, and a key only ever goes to its own one.
func TestEachProviderGetsOnlyItsOwnKeys(t *testing.T) {
	k := newAIKeysServer(t)
	var claudeKeys []string
	status := http.StatusOK
	claude := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claudeKeys = append(claudeKeys, r.Header.Get("x-api-key")+r.Header.Get("x-goog-api-key"))
		w.WriteHeader(status)
		io.WriteString(w, `{"stop_reason":"end_turn","content":[{"type":"text","text":"from claude"}],"error":{"type":"billing_error","message":"pay"}}`)
	}))
	defer claude.Close()
	k.srv.UserAI.baseURLs["claude"] = claude.URL

	k.save("alice", aliceKey)
	k.want(k.as("bob", "PUT", "/me/ai-key", `{"provider":"claude","model":"m","key":"`+bobKey+`"}`), http.StatusOK, "")
	k.want(k.as("alice", "POST", "/assistant", ask("hi")), http.StatusOK, "")
	rec := k.as("bob", "POST", "/assistant", ask("hi"))
	k.want(rec, http.StatusOK, "")
	if !strings.Contains(rec.Body.String(), "from claude") || len(claudeKeys) != 1 || claudeKeys[0] != bobKey || len(k.calls) != 1 || !strings.HasPrefix(k.calls[0], aliceKey+" ") {
		t.Fatalf("claude got %v, gemini got %v, bob got %s", claudeKeys, k.calls, rec.Body)
	}
	status = http.StatusPaymentRequired
	k.want(k.as("bob", "POST", "/me/ai-key/test", ""), http.StatusBadGateway, "assistant_billing")
	// The saved Gemini key must not become a Claude key.
	k.want(k.as("alice", "PUT", "/me/ai-key", `{"provider":"claude","model":"m"}`), http.StatusBadRequest, "invalid_ai_key")
}

func TestModelIDPerProvider(t *testing.T) {
	k := newAIKeysServer(t)
	for body, want := range map[string]int{
		`{"provider":"openai","model":"ft:base-model:org::id1"`: http.StatusOK,
		`{"provider":"openai","model":"../x"`:                   http.StatusBadRequest,
		`{"provider":"gemini","model":"x:y"`:                    http.StatusBadRequest,
		`{"provider":"claude","model":"x:y"`:                    http.StatusBadRequest,
	} {
		if rec := k.as("alice", "PUT", "/me/ai-key", body+`,"key":"`+aliceKey+`"}`); rec.Code != want {
			t.Errorf("%s: %d, want %d", body, rec.Code, want)
		}
	}
}
