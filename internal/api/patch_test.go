package api

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/AfsarTanvir/local-scheduler-/internal/job"
	"github.com/AfsarTanvir/local-scheduler-/internal/scheduler"
)

func TestPatchJob(t *testing.T) {
	h := newTestServer(t)
	rec := do(t, h, "POST", "/jobs", `{"name":"a","schedule":"0 2 * * *","type":"http",
		"http":{"url":"http://example.com/x","method":"POST","headers":{"X-Token":"old"}},"retries":2}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	orig := decodeJob(t, rec)
	do(t, h, "POST", "/jobs/"+orig.ID+"/pause", "")

	// Only the name: everything else, the next run and the pause state stay.
	rec = do(t, h, "PATCH", "/jobs/"+orig.ID, `{"name":"renamed"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch name: %d %s", rec.Code, rec.Body)
	}
	got := decodeJob(t, rec)
	if got.Name != "renamed" || got.Schedule != "0 2 * * *" || *got.Retries != 2 || got.Enabled ||
		got.ID != orig.ID || !got.CreatedAt.Equal(orig.CreatedAt) || !got.NextRunAt.Equal(*orig.NextRunAt) {
		t.Fatalf("patch name changed more than the name: %+v", got)
	}

	// The target is replaced whole: the old header is gone.
	got = decodeJob(t, do(t, h, "PATCH", "/jobs/"+orig.ID, `{"http":{"url":"http://example.com/y"}}`))
	if got.HTTP.URL != "http://example.com/y" || got.HTTP.Method != "GET" || len(got.HTTP.Headers) != 0 {
		t.Fatalf("http not replaced: %+v", got.HTTP)
	}

	// runAt turns it into a one-time job and clears the schedule.
	at := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	got = decodeJob(t, do(t, h, "PATCH", "/jobs/"+orig.ID, `{"runAt":"`+at.Format(time.RFC3339)+`"}`))
	if got.Schedule != "" || got.RunAt == nil || !got.NextRunAt.Equal(at) {
		t.Fatalf("runAt: %+v", got)
	}
	// And schedule turns it back.
	got = decodeJob(t, do(t, h, "PATCH", "/jobs/"+orig.ID, `{"schedule":"*/5 * * * *"}`))
	if got.RunAt != nil || got.Schedule != "*/5 * * * *" {
		t.Fatalf("schedule: %+v", got)
	}

	for _, tc := range []struct{ body, code string }{
		{`{}`, "invalid_json"},
		{`{"nope":1}`, "invalid_json"},
		{`{"id":"x"}`, "invalid_json"},             // not a spec field: cannot be changed
		{`{"schedule":"not cron"}`, "invalid_job"}, // validated like a new job
		{`{"retries":11}`, "invalid_job"},
		{`{"type":"shell","shell":{"command":"ls"}}`, "shell_disabled"},
		{`{"http":{"url":"http://169.254.169.254/"}}`, "target_blocked"},
	} {
		rec := do(t, h, "PATCH", "/jobs/"+orig.ID, tc.body)
		if rec.Code/100 != 4 || errorCode(t, rec) != tc.code {
			t.Errorf("%s: got %d %s, want %s", tc.body, rec.Code, rec.Body, tc.code)
		}
	}
	// A refused patch changes nothing.
	if j := decodeJob(t, do(t, h, "GET", "/jobs/"+orig.ID, "")); j.Schedule != "*/5 * * * *" || j.Name != "renamed" {
		t.Fatalf("refused patch changed the job: %+v", j)
	}
	if rec := do(t, h, "PATCH", "/jobs/missing", `{"name":"x"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("missing job: %d", rec.Code)
	}
}

func TestPatchFinishedOneTimeJobDoesNotRunAgain(t *testing.T) {
	st := openStore(t)
	sched := scheduler.New(st, fakeRun)
	h := New(st, sched, false, "").Handler()
	at := time.Now().Add(time.Second).UTC().Format(time.RFC3339Nano)
	j := decodeJob(t, do(t, h, "POST", "/jobs", `{"name":"once","runAt":"`+at+`","type":"http","http":{"url":"http://example.com"}}`))
	sched.Start()
	t.Cleanup(func() { sched.Stop(context.Background()) })
	var got job.Job
	for range 400 { // the loop runs it when it is due, then it has no next run
		if got = decodeJob(t, do(t, h, "GET", "/jobs/"+j.ID, "")); got.LastRun != nil && !got.Running && got.NextRunAt == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got.NextRunAt != nil || got.LastRun == nil {
		t.Fatalf("one-time job did not finish: %+v", got)
	}
	got = decodeJob(t, do(t, h, "PATCH", "/jobs/"+j.ID, `{"name":"once, renamed"}`))
	if got.NextRunAt != nil {
		t.Fatalf("renaming a finished one-time job planned another run at %v", got.NextRunAt)
	}
	// Moving its runAt plans it again, on purpose.
	later := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	if got = decodeJob(t, do(t, h, "PATCH", "/jobs/"+j.ID, `{"runAt":"`+later+`"}`)); got.NextRunAt == nil {
		t.Fatal("new runAt did not plan a run")
	}
}

func TestPatchOtherAppsJobIsNotFound(t *testing.T) {
	send := keyedServer(t, false)
	x := newAppKey(t, send, "x")
	y := newAppKey(t, send, "y")
	rec := send("POST", "/jobs", x, `{"name":"a","schedule":"@every 1m","type":"http","http":{"url":"http://example.com"}}`)
	j := decodeJob(t, rec)
	if rec := send("PATCH", "/jobs/"+j.ID, y, `{"name":"stolen"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("other app's key: %d", rec.Code)
	}
	if rec := send("PATCH", "/jobs/"+j.ID, x, `{"name":"mine"}`); rec.Code != http.StatusOK {
		t.Fatalf("own key: %d %s", rec.Code, rec.Body)
	}
}

func TestListJobsPages(t *testing.T) {
	h := newTestServer(t)
	var ids []string
	for range 5 {
		ids = append(ids, decodeJob(t, do(t, h, "POST", "/jobs", validJob)).ID)
	}
	page := func(q string) ([]job.Job, string) {
		rec := do(t, h, "GET", "/jobs"+q, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", q, rec.Code, rec.Body)
		}
		var list []job.Job
		json.Unmarshal(rec.Body.Bytes(), &list)
		return list, rec.Header().Get("X-Next-After")
	}
	all, next := page("")
	if len(all) != 5 || next != "" {
		t.Fatalf("no limit: %d jobs, next %q", len(all), next)
	}
	// Pages follow the full list: oldest first, and by id for jobs made in
	// the same millisecond.
	ids = ids[:0]
	for _, j := range all {
		ids = append(ids, j.ID)
	}
	var seen []string
	q := "?limit=2"
	for {
		list, next := page(q)
		for _, j := range list {
			seen = append(seen, j.ID)
		}
		if next == "" {
			break
		}
		q = "?limit=2&after=" + next
	}
	if len(seen) != 5 {
		t.Fatalf("pages gave %v, want %v", seen, ids)
	}
	for i := range ids {
		if seen[i] != ids[i] {
			t.Fatalf("pages gave %v, want %v (the full list's order)", seen, ids)
		}
	}
	for _, q := range []string{"?limit=0", "?limit=501", "?limit=x", "?after=nope"} {
		if rec := do(t, h, "GET", "/jobs"+q, ""); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", q, rec.Code)
		}
	}
}

func TestSchedulePreview(t *testing.T) {
	h := newTestServer(t)
	rec := do(t, h, "GET", "/schedule-preview?schedule=*/15+*+*+*+*&timezone=Asia/Dhaka", "")
	var b struct{ Next []time.Time }
	if json.Unmarshal(rec.Body.Bytes(), &b); rec.Code != http.StatusOK || len(b.Next) != 5 || b.Next[1].Sub(b.Next[0]) != 15*time.Minute {
		t.Fatalf("preview: %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, h, "GET", "/schedule-preview?schedule=nope", ""); rec.Code != http.StatusBadRequest || errorCode(t, rec) != "invalid_schedule" {
		t.Fatalf("bad schedule: %d %s", rec.Code, rec.Body)
	}
}

func TestViewerCannotPatch(t *testing.T) {
	h, _ := usersServer(t)
	owner := &browser{t: t, h: h}
	owner.send("POST", "/login", `{"email":"owner@example.com","password":"correct horse battery"}`, false)
	j := decodeJob(t, owner.send("POST", "/jobs", validJob, true))
	owner.send("POST", "/users", `{"email":"v@example.com","password":"viewer password 1","role":"viewer"}`, true)
	viewer := &browser{t: t, h: h}
	viewer.send("POST", "/login", `{"email":"v@example.com","password":"viewer password 1"}`, false)
	if rec := viewer.send("PATCH", "/jobs/"+j.ID, `{"name":"changed by viewer"}`, true); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer PATCH: %d %s", rec.Code, rec.Body)
	}
	if got := decodeJob(t, owner.send("GET", "/jobs/"+j.ID, "", false)); got.Name != j.Name {
		t.Fatalf("viewer changed the job: %q", got.Name)
	}
}

func TestListJobsPagesOnlyOwnApp(t *testing.T) {
	send := keyedServer(t, false)
	x := newAppKey(t, send, "x")
	y := newAppKey(t, send, "y")
	for i := range 3 {
		send("POST", "/jobs", x, `{"name":"x`+strconv.Itoa(i)+`","schedule":"@every 1m","type":"http","http":{"url":"http://example.com"}}`)
		send("POST", "/jobs", y, `{"name":"y`+strconv.Itoa(i)+`","schedule":"@every 1m","type":"http","http":{"url":"http://example.com"}}`)
	}
	var names []string
	q := "?limit=2"
	for {
		rec := send("GET", "/jobs"+q, x, "")
		var list []job.Job
		json.Unmarshal(rec.Body.Bytes(), &list)
		for _, j := range list {
			names = append(names, j.Name)
		}
		next := rec.Header().Get("X-Next-After")
		if next == "" {
			break
		}
		q = "?limit=2&after=" + next
	}
	slices.Sort(names) // same-millisecond jobs are ordered by id, not by name
	if strings.Join(names, ",") != "x0,x1,x2" {
		t.Fatalf("app x pages: %v", names)
	}
	// Another app's job id is not a valid page start.
	rec := send("GET", "/jobs", y, "")
	var ys []job.Job
	json.Unmarshal(rec.Body.Bytes(), &ys)
	if rec := send("GET", "/jobs?limit=1&after="+ys[0].ID, x, ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("after = other app's job: %d", rec.Code)
	}
}

func TestPatchDuringRun(t *testing.T) {
	st := openStore(t)
	started := make(chan job.Job, 2)
	release := make(chan struct{})
	run := func(ctx context.Context, j job.Job) job.Run {
		started <- j
		<-release
		return job.Run{Status: job.StatusSuccess}
	}
	sched := scheduler.New(st, run)
	h := New(st, sched, false, "").Handler()
	j := decodeJob(t, do(t, h, "POST", "/jobs", `{"name":"slow","schedule":"0 2 * * *","type":"http","http":{"url":"http://example.com/old"}}`))
	if rec := do(t, h, "POST", "/jobs/"+j.ID+"/run", ""); rec.Code/100 != 2 {
		t.Fatalf("run now: %d", rec.Code)
	}
	first := <-started
	got := decodeJob(t, do(t, h, "PATCH", "/jobs/"+j.ID, `{"http":{"url":"http://example.com/new"}}`))
	if !got.Running || got.HTTP.URL != "http://example.com/new" {
		t.Fatalf("patch during a run: running=%v url=%s", got.Running, got.HTTP.URL)
	}
	close(release)
	if first.HTTP.URL != "http://example.com/old" {
		t.Fatalf("the run in progress used %s", first.HTTP.URL)
	}
	for range 200 {
		if got = decodeJob(t, do(t, h, "GET", "/jobs/"+j.ID, "")); !got.Running && got.LastRun != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got.Running || got.LastRun == nil || got.LastRun.Status != job.StatusSuccess || got.HTTP.URL != "http://example.com/new" {
		t.Fatalf("after the run: %+v", got)
	}
	// The next run uses the new settings.
	do(t, h, "POST", "/jobs/"+j.ID+"/run", "")
	if second := <-started; second.HTTP.URL != "http://example.com/new" {
		t.Fatalf("next run used %s", second.HTTP.URL)
	}
	sched.Stop(context.Background())
}
