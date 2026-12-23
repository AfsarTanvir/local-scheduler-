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
)

func decodeJob(t *testing.T, rec *httptest.ResponseRecorder) job.Job {
	t.Helper()
	var j job.Job
	if err := json.Unmarshal(rec.Body.Bytes(), &j); err != nil {
		t.Fatalf("response is not a job: %s", rec.Body)
	}
	return j
}

func TestCreateWithCode(t *testing.T) {
	h := newTestServer(t)
	withCode := strings.Replace(validJob, `"name"`, `"code": "backup:main", "name"`, 1)

	rec := do(t, h, "POST", "/jobs", withCode)
	if rec.Code != http.StatusCreated || decodeJob(t, rec).Code != "backup:main" {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, h, "POST", "/jobs", withCode); rec.Code != http.StatusConflict || errorCode(t, rec) != "code_taken" {
		t.Fatalf("duplicate code: %d %s", rec.Code, rec.Body)
	}
	bad := strings.Replace(validJob, `"name"`, `"code": "has space", "name"`, 1)
	if rec := do(t, h, "POST", "/jobs", bad); rec.Code != http.StatusBadRequest || errorCode(t, rec) != "invalid_code" {
		t.Fatalf("invalid code: %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, h, "GET", "/codes/backup:main", ""); rec.Code != http.StatusOK || decodeJob(t, rec).Name != "backup" {
		t.Fatalf("get by code: %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, h, "GET", "/codes/missing", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("missing code: %d", rec.Code)
	}
	if rec := do(t, h, "GET", "/codes/has%20space", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid code in path: %d", rec.Code)
	}
}

func TestPutByCode(t *testing.T) {
	h, sched := newServer(t, false)

	rec := do(t, h, "PUT", "/codes/report", validJob)
	if rec.Code != http.StatusCreated {
		t.Fatalf("first put: %d %s", rec.Code, rec.Body)
	}
	first := decodeJob(t, rec)
	if first.Code != "report" || rec.Header().Get("Location") != "/jobs/"+first.ID {
		t.Fatalf("first put: %+v, Location %q", first, rec.Header().Get("Location"))
	}

	// Run it once and pause it: a replace keeps history, and enables it again.
	if _, err := sched.RunNow(first.ID); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, h, first.ID)
	do(t, h, "POST", "/jobs/"+first.ID+"/pause", "")

	changed := strings.Replace(validJob, `"0 2 * * *"`, `"30 4 * * *"`, 1)
	rec = do(t, h, "PUT", "/codes/report", changed)
	if rec.Code != http.StatusOK {
		t.Fatalf("replace: %d %s", rec.Code, rec.Body)
	}
	second := decodeJob(t, rec)
	if second.ID != first.ID || second.Schedule != "30 4 * * *" || !second.Enabled || second.LastRun == nil ||
		!second.CreatedAt.Equal(first.CreatedAt) {
		t.Fatalf("replace should keep id, createdAt and lastRun, and enable: %+v", second)
	}
	if second.NextRunAt == nil || second.NextRunAt.UTC().Hour() != 4 {
		t.Fatalf("next run should follow the new schedule: %v", second.NextRunAt)
	}
	rec = do(t, h, "GET", "/jobs/"+first.ID+"/runs", "")
	if !strings.Contains(rec.Body.String(), `"success"`) {
		t.Fatalf("history lost: %s", rec.Body)
	}
	var list []job.Job
	json.Unmarshal(do(t, h, "GET", "/jobs", "").Body.Bytes(), &list)
	if len(list) != 1 {
		t.Fatalf("replace must not add a job, have %d", len(list))
	}

	if rec := do(t, h, "PUT", "/codes/report", `{"name": "x"}`); rec.Code != http.StatusBadRequest || errorCode(t, rec) != "invalid_job" {
		t.Fatalf("invalid spec: %d %s", rec.Code, rec.Body)
	}
	shell := `{"name": "s", "schedule": "@hourly", "type": "shell", "shell": {"command": "true"}}`
	if rec := do(t, h, "PUT", "/codes/sh", shell); rec.Code != http.StatusForbidden {
		t.Fatalf("shell jobs must stay disabled through PUT: %d", rec.Code)
	}

	if rec := do(t, h, "DELETE", "/codes/report", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("delete: %d", rec.Code)
	}
	if rec := do(t, h, "DELETE", "/codes/report", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("second delete: %d", rec.Code)
	}
}

// waitIdle waits until the job's run has finished.
func waitIdle(t *testing.T, h http.Handler, id string) {
	t.Helper()
	for range 100 {
		if !decodeJob(t, do(t, h, "GET", "/jobs/"+id, "")).Running {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("run did not finish")
}

// TestSchedulesLikeEventBridgeClients sends exactly what an app that talks to AWS
// EventBridge sends to a local scheduler: one-time schedules named
// "<Prefix>-<id>", re-posted to reschedule and deleted by name.
func TestSchedulesLikeEventBridgeClients(t *testing.T) {
	h := newTestServer(t)
	const body = `{
		"name": "reminder-42",
		"fireAt": "2030-01-02T09:30:00.000Z",
		"url": "http://localhost:3000/hooks/scheduled",
		"method": "POST",
		"body": {"kind": "reminder", "id": 42, "callbackUrl": "http://x.test/cb"}
	}`

	rec := do(t, h, "POST", "/schedules", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	j := decodeJob(t, rec)
	if j.Code != "reminder-42" || j.Type != job.TypeHTTP || j.HTTP.Method != "POST" ||
		j.HTTP.URL != "http://localhost:3000/hooks/scheduled" {
		t.Fatalf("job: %+v", j)
	}
	if j.HTTP.Headers["Content-Type"] != "application/json" {
		t.Fatalf("a JSON body needs Content-Type application/json, headers: %v", j.HTTP.Headers)
	}
	var sent map[string]any
	if err := json.Unmarshal([]byte(j.HTTP.Body), &sent); err != nil || sent["kind"] != "reminder" || sent["id"] != 42.0 {
		t.Fatalf("body sent to the app: %q", j.HTTP.Body)
	}
	if want := time.Date(2030, 1, 2, 9, 30, 0, 0, time.UTC); j.NextRunAt == nil || !j.NextRunAt.Equal(want) {
		t.Fatalf("next run = %v, want %v", j.NextRunAt, want)
	}

	// Reschedule: same name, new time. Same job, no second one.
	moved := strings.Replace(body, "09:30", "11:00", 1)
	rec = do(t, h, "POST", "/schedules", moved)
	if rec.Code != http.StatusOK || decodeJob(t, rec).ID != j.ID || decodeJob(t, rec).NextRunAt.UTC().Hour() != 11 {
		t.Fatalf("reschedule: %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, h, "GET", "/codes/reminder-42", ""); rec.Code != http.StatusOK {
		t.Fatalf("schedule should be visible as a job: %d", rec.Code)
	}

	if rec := do(t, h, "DELETE", "/schedules/reminder-42", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("delete: %d", rec.Code)
	}
	// The app treats 404 as "already gone".
	if rec := do(t, h, "DELETE", "/schedules/reminder-42", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("second delete: %d", rec.Code)
	}
}

func TestSchedulesValidation(t *testing.T) {
	h := newTestServer(t)
	cases := map[string]string{
		"no name":     `{"fireAt": "2030-01-01T00:00:00Z", "url": "http://a.test/x"}`,
		"bad name":    `{"name": "a b", "fireAt": "2030-01-01T00:00:00Z", "url": "http://a.test/x"}`,
		"no fireAt":   `{"name": "a", "url": "http://a.test/x"}`,
		"bad url":     `{"name": "a", "fireAt": "2030-01-01T00:00:00Z", "url": "ftp://a.test/x"}`,
		"no zone":     `{"name": "a", "fireAt": "2030-01-01T00:00:00", "url": "http://a.test/x"}`,
		"unknown key": `{"name": "a", "fireAt": "2030-01-01T00:00:00Z", "url": "http://a.test/x", "rate": "1h"}`,
		"bad method":  `{"name": "a", "fireAt": "2030-01-01T00:00:00Z", "url": "http://a.test/x", "method": "TRACE"}`,
		"not json":    `name=a`,
	}
	for name, body := range cases {
		if rec := do(t, h, "POST", "/schedules", body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: want 400, got %d %s", name, rec.Code, rec.Body)
		}
	}

	// A string body is sent as its text, with no Content-Type added.
	rec := do(t, h, "POST", "/schedules", `{"name": "txt", "fireAt": "2030-01-01T00:00:00Z", "url": "http://a.test/x", "body": "hello"}`)
	if j := decodeJob(t, rec); rec.Code != http.StatusCreated || j.HTTP.Body != "hello" || j.HTTP.Headers != nil {
		t.Fatalf("string body: %d %s", rec.Code, rec.Body)
	}
	// The caller's own Content-Type wins.
	rec = do(t, h, "POST", "/schedules", `{"name": "ct", "fireAt": "2030-01-01T00:00:00Z", "url": "http://a.test/x",
		"headers": {"content-type": "application/vnd.x+json"}, "body": {"a": 1}}`)
	if j := decodeJob(t, rec); rec.Code != http.StatusCreated || len(j.HTTP.Headers) != 1 || j.HTTP.Headers["content-type"] != "application/vnd.x+json" {
		t.Fatalf("own content type: %d %s", rec.Code, rec.Body)
	}
}

func TestSchedulesNeedTheAPIKey(t *testing.T) {
	st := openStore(t)
	h := New(st, scheduler.New(st, fakeRun), false, "secret").Handler()
	body := `{"name": "a", "fireAt": "2030-01-01T00:00:00Z", "url": "http://a.test/x"}`
	for _, req := range [][2]string{{"POST", "/schedules"}, {"DELETE", "/schedules/a"}, {"GET", "/codes/a"}, {"PUT", "/codes/a"}, {"DELETE", "/codes/a"}} {
		if rec := do(t, h, req[0], req[1], body); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s without key: want 401, got %d", req[0], req[1], rec.Code)
		}
	}
}
