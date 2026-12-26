package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/AfsarTanvir/local-scheduler-/internal/scheduler"
	"github.com/AfsarTanvir/local-scheduler-/internal/store"
)

type browser struct {
	t      *testing.T
	h      http.Handler
	cookie *http.Cookie
}

func (b *browser) send(method, path, body string, csrf bool) *httptest.ResponseRecorder {
	b.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if b.cookie != nil {
		req.AddCookie(b.cookie)
	}
	if csrf {
		req.Header.Set(csrfHeader, "dashboard")
	}
	rec := httptest.NewRecorder()
	b.h.ServeHTTP(rec, req)
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookie {
			b.cookie = c
		}
	}
	return rec
}

func usersServer(t *testing.T) (http.Handler, store.Store) {
	t.Helper()
	st := openStore(t)
	if ok, err := EnsureOwner(st, "owner@example.com", "correct horse battery"); !ok || err != nil {
		t.Fatalf("EnsureOwner: %v %v", ok, err)
	}
	if ok, _ := EnsureOwner(st, "owner@example.com", "another password!!"); ok {
		t.Fatal("EnsureOwner created the same user twice")
	}
	return New(st, scheduler.New(st, fakeRun), false, "admin").Handler(), st
}

func TestPasswordHash(t *testing.T) {
	h, _ := HashPassword("secret password")
	h2, _ := HashPassword("secret password")
	if h == h2 || !strings.HasPrefix(h, "pbkdf2-sha256$600000$") {
		t.Fatalf("hashes: %s %s", h, h2)
	}
	if !checkPassword(h, "secret password") || checkPassword(h, "secret passwore") || checkPassword("junk", "x") {
		t.Fatal("checkPassword wrong")
	}
}

// The dummy hash must cost as much to check as a real one, or the time a
// login takes tells whether the email exists.
func TestDummyHashLooksReal(t *testing.T) {
	h, err := HashPassword("secret password")
	if err != nil {
		t.Fatal(err)
	}
	real, dummy := strings.Split(h, "$"), strings.Split(dummyHash, "$")
	if len(dummy) != 4 || dummy[0] != real[0] || dummy[1] != real[1] || len(dummy[2]) != len(real[2]) || len(dummy[3]) != len(real[3]) {
		t.Fatalf("dummy hash %q is not like a real one %q", dummyHash, h)
	}
	if checkPassword(dummyHash, "") || checkPassword(dummyHash, "not a real password") {
		t.Fatal("a password matches the dummy hash")
	}
}

func TestLoginAndRoles(t *testing.T) {
	h, _ := usersServer(t)
	anon := &browser{t: t, h: h}
	if rec := anon.send("POST", "/login", `{"email":"owner@example.com","password":"wrong password!"}`, false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong password: %d", rec.Code)
	}
	if rec := anon.send("GET", "/jobs", "", false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no session: %d", rec.Code)
	}

	owner := &browser{t: t, h: h}
	rec := owner.send("POST", "/login", `{"email":"owner@example.com","password":"correct horse battery"}`, false)
	if rec.Code != http.StatusOK || owner.cookie == nil || !owner.cookie.HttpOnly || owner.cookie.SameSite != http.SameSiteStrictMode {
		t.Fatalf("login: %d %+v", rec.Code, owner.cookie)
	}
	if rec := owner.send("GET", "/me", "", false); !strings.Contains(rec.Body.String(), `"role":"owner"`) {
		t.Fatalf("/me: %s", rec.Body)
	}
	// Changes need the CSRF header.
	if rec := owner.send("POST", "/applications", `{"name":"x"}`, false); rec.Code != http.StatusForbidden || errorCode(t, rec) != "csrf" {
		t.Fatalf("no csrf header: %d %s", rec.Code, rec.Body)
	}
	if rec := owner.send("POST", "/applications", `{"name":"x"}`, true); rec.Code != http.StatusCreated {
		t.Fatalf("owner creates app: %d %s", rec.Code, rec.Body)
	}
	if rec := owner.send("POST", "/users", `{"email":"v@example.com","password":"short","role":"viewer"}`, true); rec.Code != http.StatusBadRequest {
		t.Fatalf("short password: %d", rec.Code)
	}
	rec = owner.send("POST", "/users", `{"email":"v@example.com","password":"viewer password 1","role":"viewer"}`, true)
	if rec.Code != http.StatusCreated || strings.Contains(rec.Body.String(), "pbkdf2") {
		t.Fatalf("create viewer: %d %s", rec.Code, rec.Body)
	}
	var viewerUser struct{ ID int64 }
	json.Unmarshal(rec.Body.Bytes(), &viewerUser)

	viewer := &browser{t: t, h: h}
	viewer.send("POST", "/login", `{"email":"V@example.com","password":"viewer password 1"}`, false) // email is case-insensitive
	if rec := viewer.send("GET", "/jobs", "", false); rec.Code != http.StatusOK {
		t.Fatalf("viewer reads: %d", rec.Code)
	}
	for _, r := range []struct{ method, path, body string }{
		{"POST", "/applications", `{"name":"y"}`},
		{"POST", "/jobs", validJob},
		{"POST", "/users", `{"email":"z@example.com","password":"zzzzzzzzzzzzzz"}`},
		{"GET", "/applications/x/signing-secret", ""},
		{"GET", "/me/signing-secret", ""},
		{"POST", "/users/1/password", `{"password":"take over the owner"}`},
		// Names that look like a route viewers may use.
		{"PUT", "/codes/password", validJob},
		{"DELETE", "/codes/password", ""},
		{"DELETE", "/schedules/password", ""},
		{"DELETE", "/applications/password", ""},
	} {
		if rec := viewer.send(r.method, r.path, r.body, true); rec.Code != http.StatusForbidden {
			t.Errorf("viewer %s %s: %d", r.method, r.path, rec.Code)
		}
	}
	// A viewer may change their own password; it ends their sessions.
	if rec := viewer.send("POST", "/users/"+itoa(viewerUser.ID)+"/password", `{"password":"a new viewer password"}`, true); rec.Code != http.StatusNoContent {
		t.Fatalf("own password: %d %s", rec.Code, rec.Body)
	}
	if rec := viewer.send("GET", "/jobs", "", false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("session after password change: %d", rec.Code)
	}

	// Disabling a user ends their sessions and logins.
	viewer.send("POST", "/login", `{"email":"v@example.com","password":"a new viewer password"}`, false)
	if rec := owner.send("POST", "/users/"+itoa(viewerUser.ID)+"/disable", "", true); rec.Code != http.StatusNoContent {
		t.Fatalf("disable: %d", rec.Code)
	}
	if rec := viewer.send("GET", "/jobs", "", false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("disabled user's session: %d", rec.Code)
	}
	if rec := viewer.send("POST", "/login", `{"email":"v@example.com","password":"a new viewer password"}`, false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("disabled user login: %d", rec.Code)
	}
	if rec := owner.send("POST", "/users/1/disable", "", true); rec.Code != http.StatusBadRequest {
		t.Fatalf("disable self: %d", rec.Code)
	}

	// Logout ends the session.
	owner.send("POST", "/logout", "", true)
	if rec := owner.send("GET", "/jobs", "", false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("after logout: %d", rec.Code)
	}
	// The audit log names the user.
	req := httptest.NewRequest("GET", "/audit?limit=500", nil)
	req.Header.Set("Authorization", "Bearer admin")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), `"actor":"user:owner@example.com","action":"POST /applications"`) {
		t.Fatalf("audit does not name the user: %s", rec.Body)
	}
}

func TestAppKeyCannotChangePasswords(t *testing.T) {
	st := openStore(t)
	EnsureOwner(st, "owner@example.com", "correct horse battery")
	s := New(st, scheduler.New(st, fakeRun), false, "admin")
	h := s.Handler()
	send := func(method, path, key, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	x := newAppKey(t, send, "x")
	if rec := send("POST", "/users/1/password", x, `{"password":"take over the owner"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("app key changing a password: %d", rec.Code)
	}
	if rec := send("GET", "/users", x, ""); rec.Code != http.StatusForbidden {
		t.Fatalf("app key listing users: %d", rec.Code)
	}
}

// One user must not use up the limit of the others or of the admin key.
func TestRateLimitPerUser(t *testing.T) {
	st := openStore(t)
	srv := New(st, scheduler.New(st, fakeRun), false, "admin")
	srv.SetRateLimit(3)
	h := srv.Handler()
	get := func(user string) int {
		req := httptest.NewRequest("GET", "/me", nil)
		if user == "" {
			req.Header.Set("Authorization", "Bearer admin")
		} else {
			req.AddCookie(&http.Cookie{Name: sessionCookie, Value: user})
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	for _, name := range []string{"busy", "other"} {
		u, err := st.CreateUser(store.User{Email: name + "@example.com", PasswordHash: "x", Role: "viewer", CreatedAt: time.Now()})
		if err == nil {
			for _, session := range []string{name, name + "-2"} {
				err = errors.Join(err, st.CreateSession(hashToken(session), u.ID, time.Now().Add(time.Hour)))
			}
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	for i, want := range []int{200, 200, 200, 429} {
		if got := get("busy"); got != want {
			t.Fatalf("request %d: %d, want %d", i+1, got, want)
		}
	}
	if got := get("busy-2"); got != 429 {
		t.Errorf("a second login gives a second limit: %d", got)
	}
	if a, b := get("other"), get(""); a != 200 || b != 200 {
		t.Errorf("another user: %d, the admin key: %d", a, b)
	}
}

func TestLoginRateLimit(t *testing.T) {
	h, _ := usersServer(t)
	b := &browser{t: t, h: h}
	// Bad bodies: the limit is taken before the body is read, and they
	// skip the slow password hash, so the test does not depend on timing.
	for range loginsPerMinute {
		if rec := b.send("POST", "/login", `not json`, false); rec.Code != http.StatusBadRequest {
			t.Fatalf("bad body: %d", rec.Code)
		}
	}
	if rec := b.send("POST", "/login", `{"email":"owner@example.com","password":"correct horse battery"}`, false); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("after %d tries: %d", loginsPerMinute, rec.Code)
	}
}

func TestChangeRole(t *testing.T) {
	h, _ := usersServer(t)
	owner := &browser{t: t, h: h}
	owner.send("POST", "/login", `{"email":"owner@example.com","password":"correct horse battery"}`, false)
	rec := owner.send("POST", "/users", `{"email":"v@example.com","password":"viewer password 1","role":"viewer"}`, true)
	var v struct{ ID int64 }
	json.Unmarshal(rec.Body.Bytes(), &v)
	vid := strconv.FormatInt(v.ID, 10)

	viewer := &browser{t: t, h: h}
	viewer.send("POST", "/login", `{"email":"v@example.com","password":"viewer password 1"}`, false)
	// A viewer cannot promote itself.
	if rec := viewer.send("POST", "/users/"+vid+"/role", `{"role":"owner"}`, true); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer promotes itself: %d", rec.Code)
	}
	if rec := owner.send("POST", "/users/"+vid+"/role", `{"role":"admin"}`, true); rec.Code != http.StatusBadRequest || errorCode(t, rec) != "invalid_role" {
		t.Fatalf("bad role: %d %s", rec.Code, rec.Body)
	}
	if rec := owner.send("POST", "/users/"+vid+"/role", `{"role":"owner"}`, true); rec.Code != http.StatusNoContent {
		t.Fatalf("promote: %d %s", rec.Code, rec.Body)
	}
	// The new role applies to the session it already has.
	if rec := viewer.send("POST", "/applications", `{"name":"made-by-promoted"}`, true); rec.Code != http.StatusCreated {
		t.Fatalf("promoted user changes something: %d %s", rec.Code, rec.Body)
	}
	// Two owners: one may step down. Then the other is the last one.
	if rec := viewer.send("POST", "/users/1/role", `{"role":"viewer"}`, true); rec.Code != http.StatusNoContent {
		t.Fatalf("demote first owner: %d %s", rec.Code, rec.Body)
	}
	if rec := owner.send("POST", "/users/"+vid+"/role", `{"role":"viewer"}`, true); rec.Code != http.StatusForbidden {
		t.Fatalf("demoted owner still changes roles: %d", rec.Code)
	}
	if rec := viewer.send("POST", "/users/"+vid+"/role", `{"role":"viewer"}`, true); rec.Code != http.StatusConflict || errorCode(t, rec) != "last_owner" {
		t.Fatalf("last owner steps down: %d %s", rec.Code, rec.Body)
	}
	// The admin key cannot disable the last owner either.
	req := httptest.NewRequest("POST", "/users/"+vid+"/disable", nil)
	req.Header.Set("Authorization", "Bearer admin")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("admin disables last owner: %d %s", rec.Code, rec.Body)
	}
	if rec := viewer.send("POST", "/users/999/role", `{"role":"owner"}`, true); rec.Code != http.StatusNotFound {
		t.Fatalf("missing user: %d", rec.Code)
	}
	// The change is in the audit log.
	if rec := viewer.send("GET", "/audit?limit=50", "", false); !strings.Contains(rec.Body.String(), "/users/{id}/role") {
		t.Fatalf("role change not audited: %s", rec.Body)
	}
}
