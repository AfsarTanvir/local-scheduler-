package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/AfsarTanvir/local-scheduler-/internal/job"
	"github.com/AfsarTanvir/local-scheduler-/internal/scheduler"
	"github.com/AfsarTanvir/local-scheduler-/internal/store"
)

// reportServer has apps x and y with one finished run each (x's failed).
func reportServer(t *testing.T) (send func(method, path, key, body string) *httptest.ResponseRecorder, x, y string) {
	t.Helper()
	st := openStore(t)
	sched := scheduler.New(st, fakeRun)
	h := New(st, sched, false, "admin").Handler()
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
	for _, key := range []string{x, y} {
		rec := send("POST", "/jobs", key, `{"name":"j","retries":0,"runAt":"2099-01-01T00:00:00Z","type":"http","http":{"url":"http://example.com"}}`)
		var j job.Job
		json.Unmarshal(rec.Body.Bytes(), &j)
		if rec := send("POST", "/jobs/"+j.ID+"/run", key, ""); rec.Code != http.StatusAccepted {
			t.Fatalf("run: %d", rec.Code)
		}
	}
	// Wait until both runs are saved.
	for range 200 {
		if runs, _ := st.FindRuns(store.RunFilter{Status: job.StatusSuccess}); len(runs) == 2 {
			return send, x, y
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("runs did not finish")
	return
}

func TestStatsAndRunsAreScoped(t *testing.T) {
	send, x, _ := reportServer(t)
	var stats []struct {
		App  string
		Runs int
	}
	json.Unmarshal(send("GET", "/stats", "admin", "").Body.Bytes(), &stats)
	if len(stats) != 2 || stats[0].App != "x" || stats[0].Runs != 1 {
		t.Fatalf("admin stats: %+v", stats)
	}
	json.Unmarshal(send("GET", "/stats", x, "").Body.Bytes(), &stats)
	if len(stats) != 1 || stats[0].App != "x" {
		t.Fatalf("x stats: %+v", stats)
	}
	if rec := send("GET", "/stats?app=y", x, ""); rec.Code != http.StatusForbidden {
		t.Fatalf("x asking for y: %d", rec.Code)
	}
	var runs []struct{ App, JobName string }
	json.Unmarshal(send("GET", "/runs?status=success", x, "").Body.Bytes(), &runs)
	if len(runs) != 1 || runs[0].App != "x" || runs[0].JobName != "j" {
		t.Fatalf("x runs: %+v", runs)
	}
	json.Unmarshal(send("GET", "/runs", "admin", "").Body.Bytes(), &runs)
	if len(runs) != 2 {
		t.Fatalf("admin runs: %+v", runs)
	}
	json.Unmarshal(send("GET", "/runs?status=failed", "admin", "").Body.Bytes(), &runs)
	if len(runs) != 0 {
		t.Fatalf("failed runs: %+v", runs)
	}
	future := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	json.Unmarshal(send("GET", "/runs?from="+future, "admin", "").Body.Bytes(), &runs)
	if len(runs) != 0 {
		t.Fatalf("runs from the future: %+v", runs)
	}
	for _, bad := range []string{"/runs?from=yesterday", "/runs?status=odd", "/runs?limit=0", "/stats?groupBy=week",
		"/runs?from=2026-01-02T00:00:00Z&to=2026-01-01T00:00:00Z"} {
		if rec := send("GET", bad, "admin", ""); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: got %d", bad, rec.Code)
		}
	}
	// Pages: limit 1, then before the first id.
	var page1, page2 []struct{ ID int64 }
	json.Unmarshal(send("GET", "/runs?limit=1", "admin", "").Body.Bytes(), &page1)
	json.Unmarshal(send("GET", "/runs?limit=1&before="+itoa(page1[0].ID), "admin", "").Body.Bytes(), &page2)
	if len(page1) != 1 || len(page2) != 1 || page2[0].ID >= page1[0].ID {
		t.Fatalf("pages: %+v %+v", page1, page2)
	}
}

func itoa(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func TestAuditLog(t *testing.T) {
	send, x, y := reportServer(t)
	send("DELETE", "/jobs/nope", y, "") // refused changes are logged too

	type entry struct {
		App, Actor, Action, Target string
		Status                     int
	}
	var all, mine []entry
	json.Unmarshal(send("GET", "/audit?limit=500", "admin", "").Body.Bytes(), &all)
	json.Unmarshal(send("GET", "/audit", x, "").Body.Bytes(), &mine)
	has := func(list []entry, f func(entry) bool) bool {
		for _, e := range list {
			if f(e) {
				return true
			}
		}
		return false
	}
	if !has(all, func(e entry) bool {
		return e.Action == "POST /applications" && e.Actor == "admin" && e.App == "x" && e.Status == 201
	}) {
		t.Errorf("app creation not logged: %+v", all)
	}
	if !has(all, func(e entry) bool {
		return e.Action == "DELETE /jobs/{id}" && e.Status == 404 && strings.HasPrefix(e.Actor, "key:lsk_")
	}) {
		t.Errorf("refused delete not logged: %+v", all)
	}
	if !has(mine, func(e entry) bool { return e.Action == "POST /jobs/{id}/run" }) || has(mine, func(e entry) bool { return e.App != "x" }) {
		t.Errorf("x's audit view: %+v", mine)
	}
	// Reading is not logged.
	if has(all, func(e entry) bool { return strings.HasPrefix(e.Action, "GET") }) {
		t.Error("GET requests logged")
	}
}

// Keys of the default application see its jobs' changes, not the admin's others.
func TestAuditOfDefaultApp(t *testing.T) {
	send, _, _ := reportServer(t)
	var k struct{ Key string }
	json.Unmarshal(send("POST", "/applications/default/keys", "admin", `{}`).Body.Bytes(), &k)
	send("POST", "/users", "admin", `{"email":"someone@example.com","password":"a long password","role":"viewer"}`)
	send("POST", "/jobs", "admin", validJob)
	send("PUT", "/codes/c1", "admin", validJob)
	body := send("GET", "/audit?limit=500", k.Key, "").Body.String()
	if strings.Contains(body, "/users") || strings.Contains(body, "POST /applications\"") {
		t.Errorf("a default key sees: %s", body)
	}
	for _, want := range []string{`"POST /jobs"`, `"PUT /codes/{code}"`, `"POST /applications/{app}/keys"`} {
		if !strings.Contains(body, want) {
			t.Errorf("no %s in %s", want, body)
		}
	}
	if all := send("GET", "/audit?limit=500", "admin", "").Body.String(); !strings.Contains(all, "POST /users") {
		t.Errorf("the admin no longer sees it: %s", all)
	}
}

func TestStatsSortAndStatus(t *testing.T) {
	send, x, _ := reportServer(t)
	var rows []struct{ App, JobName string }
	rec := send("GET", "/stats?groupBy=job&sort=failures&limit=1", "admin", "")
	json.Unmarshal(rec.Body.Bytes(), &rows)
	if rec.Code != 200 || len(rows) != 1 || rows[0].JobName != "j" {
		t.Fatalf("top job: %d %s", rec.Code, rec.Body)
	}
	for _, q := range []string{"sort=name", "limit=0", "limit=501"} {
		if rec := send("GET", "/stats?"+q, "admin", ""); rec.Code != 400 {
			t.Errorf("%s: %d", q, rec.Code)
		}
	}
	var snap store.Snapshot
	rec = send("GET", "/status", x, "")
	json.Unmarshal(rec.Body.Bytes(), &snap)
	if rec.Code != 200 || snap.Jobs != 1 || len(snap.Next) != 1 || snap.Next[0].App != "x" {
		t.Fatalf("app status: %d %s", rec.Code, rec.Body)
	}
	json.Unmarshal(send("GET", "/status", "admin", "").Body.Bytes(), &snap)
	if snap.Jobs != 2 {
		t.Fatalf("admin status: %+v", snap)
	}
	if rec := send("GET", "/status?app=y", x, ""); rec.Code != 403 {
		t.Fatalf("other app: %d", rec.Code)
	}
	if rec := send("GET", "/status?next=0", "admin", ""); rec.Code != 400 {
		t.Fatalf("next=0: %d", rec.Code)
	}
	if rec := send("GET", "/status", "", ""); rec.Code != 401 {
		t.Fatalf("no key: %d", rec.Code)
	}
}

func TestClearRuns(t *testing.T) {
	send, x, y := reportServer(t) // one successful run each in x and y
	type res struct{ Deleted int }
	clear := func(path, key string) (int, int) {
		t.Helper()
		rec := send("DELETE", path, key, "")
		var r res
		json.Unmarshal(rec.Body.Bytes(), &r)
		return rec.Code, r.Deleted
	}
	if code, _ := clear("/runs", "admin"); code != http.StatusBadRequest {
		t.Fatalf("no filter: %d", code)
	}
	if code, _ := clear("/runs?status=running", "admin"); code != http.StatusBadRequest {
		t.Fatalf("running: %d", code)
	}
	if code, _ := clear("/runs?before=yesterday", "admin"); code != http.StatusBadRequest {
		t.Fatalf("bad time: %d", code)
	}
	if code, _ := clear("/runs?app=y", x); code != http.StatusForbidden {
		t.Fatalf("x clears y: %d", code)
	}
	// Ignoring any of these would delete more than was asked for.
	for _, query := range []string{"app=y&job=", "status=success&from=2026-12-24T00:00:00Z", "app=&status=success", "status=success&before=",
		"app=y&app=x", "status=success&all=false", "all=", "all=true&limit=1", "app=y&job=%zz", "app=y;job=1"} {
		if code, n := clear("/runs?"+query, "admin"); code != http.StatusBadRequest || n != 0 {
			t.Errorf("%s: %d, %d deleted", query, code, n)
		}
	}
	// y's job id, used with x's key: not found.
	var yRuns []struct{ JobID string }
	json.Unmarshal(send("GET", "/runs", y, "").Body.Bytes(), &yRuns)
	if code, _ := clear("/runs?job="+yRuns[0].JobID, x); code != http.StatusNotFound {
		t.Fatalf("x clears y's job: %d", code)
	}
	// x's key without a filter needs all=true, and clears only x's runs.
	if code, _ := clear("/runs", x); code != http.StatusBadRequest {
		t.Fatalf("x no filter: %d", code)
	}
	if code, n := clear("/runs?all=true", x); code != 200 || n != 1 {
		t.Fatalf("x all: %d %d", code, n)
	}
	if code, n := clear("/runs?job="+yRuns[0].JobID+"&status=success", "admin"); code != 200 || n != 1 {
		t.Fatalf("admin y's job: %d %d", code, n)
	}
	var left []any
	json.Unmarshal(send("GET", "/runs", "admin", "").Body.Bytes(), &left)
	if len(left) != 0 {
		t.Fatalf("left: %v", left)
	}
	// Usage is kept, and the change is in the audit log.
	var stats []struct{ Runs int }
	json.Unmarshal(send("GET", "/stats", "admin", "").Body.Bytes(), &stats)
	if len(stats) != 2 || stats[0].Runs != 1 {
		t.Fatalf("usage: %+v", stats)
	}
	// It says what was cleared; clearing all applications is about none.
	if code, _ := clear("/runs?all=true", "admin"); code != 200 {
		t.Fatalf("admin all: %d", code)
	}
	var log []struct{ App, Action, Target string }
	json.Unmarshal(send("GET", "/audit?limit=2", "admin", "").Body.Bytes(), &log)
	if len(log) != 2 || log[0].Action != "DELETE /runs" || log[0].Target != "/runs?all=true" || log[0].App != "" ||
		log[1].Target != "/runs?job="+yRuns[0].JobID+"&status=success" || log[1].App != "y" {
		t.Fatalf("audit log: %+v", log)
	}
}
