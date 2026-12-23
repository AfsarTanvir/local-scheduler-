package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/AfsarTanvir/local-scheduler-/internal/job"
	"github.com/AfsarTanvir/local-scheduler-/internal/scheduler"
)

// keyedServer returns a server with admin key "admin" and a send function.
func keyedServer(t *testing.T, localDev bool) func(method, path, key, body string) *httptest.ResponseRecorder {
	t.Helper()
	st := openStore(t)
	s := New(st, scheduler.New(st, fakeRun), false, "admin")
	s.LocalDev = localDev
	h := s.Handler()
	return func(method, path, key, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:4000" // this machine, like a local app
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
}

// newAppKey creates an application and a key for it, and returns the key.
func newAppKey(t *testing.T, send func(string, string, string, string) *httptest.ResponseRecorder, app string) string {
	t.Helper()
	if rec := send("POST", "/applications", "admin", `{"name":"`+app+`"}`); rec.Code != http.StatusCreated {
		t.Fatalf("create app: %d %s", rec.Code, rec.Body)
	}
	rec := send("POST", "/applications/"+app+"/keys", "admin", `{"label":"test"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create key: %d %s", rec.Code, rec.Body)
	}
	var k struct {
		Key, Prefix, App string
		ID               int64
	}
	json.Unmarshal(rec.Body.Bytes(), &k)
	if !strings.HasPrefix(k.Key, k.Prefix+"_") || k.App != app || k.ID == 0 {
		t.Fatalf("unexpected key response: %s", rec.Body)
	}
	return k.Key
}

func TestAppKeysSeeOnlyTheirJobs(t *testing.T) {
	send := keyedServer(t, false)
	x := newAppKey(t, send, "x")
	y := newAppKey(t, send, "y")

	rec := send("POST", "/jobs", x, `{"name":"a","code":"invoice:1","runAt":"2099-01-01T00:00:00Z","type":"http","http":{"url":"http://example.com"}}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	var j job.Job
	json.Unmarshal(rec.Body.Bytes(), &j)
	if j.App != "x" {
		t.Fatalf("job app = %q, want x", j.App)
	}

	// y cannot see, run, pause or delete x's job; it looks missing.
	for _, r := range []struct{ method, path string }{
		{"GET", "/jobs/" + j.ID}, {"GET", "/jobs/" + j.ID + "/runs"}, {"POST", "/jobs/" + j.ID + "/run"},
		{"POST", "/jobs/" + j.ID + "/pause"}, {"POST", "/jobs/" + j.ID + "/resume"},
		{"DELETE", "/jobs/" + j.ID}, {"GET", "/codes/invoice:1"}, {"DELETE", "/codes/invoice:1"},
	} {
		if rec := send(r.method, r.path, y, ""); rec.Code != http.StatusNotFound {
			t.Errorf("%s %s with y's key: got %d, want 404", r.method, r.path, rec.Code)
		}
	}
	// The same code is free in another application.
	if rec := send("PUT", "/codes/invoice:1", y, `{"name":"b","runAt":"2099-01-01T00:00:00Z","type":"http","http":{"url":"http://example.com"}}`); rec.Code != http.StatusCreated {
		t.Fatalf("y put same code: %d %s", rec.Code, rec.Body)
	}
	count := func(key, path string) int {
		var list []job.Job
		json.Unmarshal(send("GET", path, key, "").Body.Bytes(), &list)
		return len(list)
	}
	if n := count(x, "/jobs"); n != 1 {
		t.Fatalf("x sees %d jobs, want 1", n)
	}
	if n := count("admin", "/jobs"); n != 2 {
		t.Fatalf("admin sees %d jobs, want 2", n)
	}
	if n := count("admin", "/jobs?app=y"); n != 1 {
		t.Fatalf("admin ?app=y sees %d jobs, want 1", n)
	}
	// An app key cannot manage applications or put jobs elsewhere.
	if rec := send("GET", "/applications", x, ""); rec.Code != http.StatusForbidden {
		t.Fatalf("app key listing apps: got %d", rec.Code)
	}
	if rec := send("POST", "/jobs", x, `{"app":"y","name":"a","runAt":"2099-01-01T00:00:00Z","type":"http","http":{"url":"http://example.com"}}`); rec.Code != http.StatusForbidden {
		t.Fatalf("x creating in y: got %d", rec.Code)
	}
	// The admin can.
	if rec := send("POST", "/jobs", "admin", `{"app":"y","name":"a","runAt":"2099-01-01T00:00:00Z","type":"http","http":{"url":"http://example.com"}}`); rec.Code != http.StatusCreated {
		t.Fatalf("admin creating in y: got %d %s", rec.Code, rec.Body)
	}
	if rec := send("GET", "/me", y, ""); !strings.Contains(rec.Body.String(), `"app":"y"`) {
		t.Fatalf("/me: %s", rec.Body)
	}
}

func TestRevokedAndDeletedKeys(t *testing.T) {
	send := keyedServer(t, false)
	x := newAppKey(t, send, "x")
	if rec := send("GET", "/jobs", x, ""); rec.Code != http.StatusOK {
		t.Fatalf("fresh key: %d", rec.Code)
	}
	// A key that only shares the prefix is refused.
	if rec := send("GET", "/jobs", x[:len(x)-1]+"0", ""); rec.Code != http.StatusUnauthorized && x[len(x)-1] != '0' {
		t.Fatalf("tampered key: %d", rec.Code)
	}
	var keys []struct {
		ID        int64
		Prefix    string
		LastUsed  *string `json:"lastUsedAt"`
		RevokedAt *string
	}
	json.Unmarshal(send("GET", "/applications/x/keys", "admin", "").Body.Bytes(), &keys)
	if len(keys) != 1 || keys[0].LastUsed == nil || strings.Contains(send("GET", "/applications/x/keys", "admin", "").Body.String(), x) {
		t.Fatalf("key list: %+v", keys)
	}
	if rec := send("DELETE", "/applications/x/keys/1", "admin", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("revoke: %d %s", rec.Code, rec.Body)
	}
	if rec := send("GET", "/jobs", x, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked key: got %d", rec.Code)
	}
	if rec := send("DELETE", "/applications/default", "admin", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("delete default: got %d", rec.Code)
	}
	if rec := send("DELETE", "/applications/x", "admin", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("delete app: got %d", rec.Code)
	}
	if rec := send("POST", "/applications", "admin", `{"name":"Bad Name"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad name: got %d", rec.Code)
	}
}

func TestLocalDevLetsKeylessSchedulesIn(t *testing.T) {
	send := keyedServer(t, true)
	body := `{"name":"dev-1","fireAt":"2099-01-01T00:00:00Z","url":"http://a.b"}`
	if rec := send("POST", "/schedules", "", body); rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
		t.Fatalf("keyless schedule in local dev: got %d %s", rec.Code, rec.Body)
	}
	if rec := send("DELETE", "/schedules/dev-1", "", ""); rec.Code >= 300 {
		t.Fatalf("keyless schedule delete in local dev: got %d", rec.Code)
	}
	// From another machine even schedules need a key.
	st := openStore(t)
	srv := New(st, scheduler.New(st, fakeRun), false, "admin")
	srv.LocalDev = true
	req := httptest.NewRequest("POST", "/schedules", strings.NewReader(body))
	req.RemoteAddr = "192.168.0.50:4000"
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("keyless schedule from the network: got %d", rec.Code)
	}
	// Everything else still needs a key or a login.
	for _, path := range []string{"/jobs", "/applications", "/users", "/me", "/stats", "/audit"} {
		if rec := send("GET", path, "", ""); rec.Code != http.StatusUnauthorized {
			t.Fatalf("keyless GET %s in local dev: got %d", path, rec.Code)
		}
	}
	if rec := send("POST", "/jobs", "", `{"name":"x","runAt":"2099-01-01T00:00:00Z","type":"http","http":{"url":"http://a.b"}}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("keyless POST /jobs in local dev: got %d", rec.Code)
	}
	if rec := send("GET", "/jobs", "wrong", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong key in local dev: got %d", rec.Code)
	}
	if rec := send("GET", "/applications", "admin", ""); rec.Code != http.StatusOK {
		t.Fatalf("admin key in local dev: got %d", rec.Code)
	}
	// Without LOCAL_DEV a key is needed.
	send = keyedServer(t, false)
	if rec := send("GET", "/jobs", "", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("keyless without local dev: got %d", rec.Code)
	}
}

func TestSigningSecrets(t *testing.T) {
	send := keyedServer(t, false)
	x := newAppKey(t, send, "x")
	secret := func(key, path string) (cur, prev string) {
		t.Helper()
		rec := send("GET", path, key, "")
		var b struct{ Secret, PreviousSecret string }
		json.Unmarshal(rec.Body.Bytes(), &b)
		if rec.Code != http.StatusOK || !strings.HasPrefix(b.Secret, "whsec_") {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
		}
		return b.Secret, b.PreviousSecret
	}
	cur, prev := secret("admin", "/applications/x/signing-secret")
	if mine, _ := secret(x, "/me/signing-secret"); mine != cur || prev != "" {
		t.Fatalf("app sees %q, admin %q (prev %q)", mine, cur, prev)
	}
	if def, _ := secret("admin", "/me/signing-secret"); def == cur {
		t.Fatal("default and x share a secret")
	}
	rec := send("POST", "/applications/x/signing-secret", "admin", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("rotate: %d %s", rec.Code, rec.Body)
	}
	newCur, newPrev := secret(x, "/me/signing-secret")
	if newCur == cur || newPrev != cur {
		t.Fatalf("after rotate: cur %q prev %q, old %q", newCur, newPrev, cur)
	}
	if rec := send("POST", "/applications/x/signing-secret", x, ""); rec.Code != http.StatusForbidden {
		t.Fatalf("app rotating: %d", rec.Code)
	}
}
