package store

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/AfsarTanvir/local-scheduler-/internal/job"
)

// openTemp opens a new database in a temporary directory that is
// deleted after the test.
func openTemp(t *testing.T) (*SQLite, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "data", "test.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, path
}

// fullJob returns a job with every field set, to check nothing is lost.
func fullJob(t *testing.T) job.Job {
	t.Helper()
	j, err := job.New(job.Spec{
		Name:     "backup",
		Schedule: "0 2 * * *",
		Timezone: "Asia/Dhaka",
		Type:     job.TypeHTTP,
		HTTP: &job.HTTPTarget{
			URL:     "http://example.com/backup",
			Method:  "POST",
			Headers: map[string]string{"Authorization": "Bearer x"},
			Body:    `{"db":"main"}`,
		},
		TimeoutSeconds: 10,
	}, time.Date(2026, 10, 3, 12, 0, 0, 123456789, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	j.LastRun = &job.Run{
		StartedAt:  time.Date(2026, 10, 3, 12, 1, 0, 0, time.UTC),
		FinishedAt: time.Date(2026, 10, 3, 12, 1, 2, 0, time.UTC),
		Status:     job.StatusFailed,
		Output:     "500 Internal Server Error",
		Error:      "unexpected status",
	}
	j.AppID, j.App = DefaultAppID, "default"
	return j
}

func TestRoundTripKeepsAllFields(t *testing.T) {
	s, _ := openTemp(t)
	want := fullJob(t)
	if err := s.Add(want); err != nil {
		t.Fatal(err)
	}
	got, err := s.Get(want.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("job changed after save and load\n got: %+v\nwant: %+v", got, want)
	}
}

func TestAddGetListDelete(t *testing.T) {
	s, _ := openTemp(t)
	if list, err := s.List(); err != nil || list == nil || len(list) != 0 {
		t.Fatalf("empty store should list [], got %v, %v", list, err)
	}

	now := time.Now()
	s.Add(job.Job{ID: "b", CreatedAt: now.Add(time.Second)})
	s.Add(job.Job{ID: "a", CreatedAt: now})

	if got, err := s.Get("a"); err != nil || got.ID != "a" {
		t.Fatalf("Get(a) = %v, %v", got, err)
	}
	if list, _ := s.List(); len(list) != 2 || list[0].ID != "a" {
		t.Fatalf("List should be oldest first, got %v", list)
	}
	if err := s.Add(job.Job{ID: "a", CreatedAt: now}); err == nil {
		t.Fatal("adding a duplicate id should fail")
	}
	if err := s.Delete("a"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get("a"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get after Delete: want ErrNotFound, got %v", err)
	}
	if err := s.Delete("a"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second Delete: want ErrNotFound, got %v", err)
	}
}

func TestUpdateSavesOnlyOnSuccess(t *testing.T) {
	s, _ := openTemp(t)
	s.Add(job.Job{ID: "a", Enabled: true})

	errStop := errors.New("stop")
	_, err := s.Update("a", func(j *job.Job) error {
		j.Enabled = false
		return errStop
	})
	if !errors.Is(err, errStop) {
		t.Fatalf("want errStop, got %v", err)
	}
	if j, _ := s.Get("a"); !j.Enabled {
		t.Fatal("change was saved even though fn returned an error")
	}

	next := time.Now().UTC().Truncate(time.Millisecond)
	updated, err := s.Update("a", func(j *job.Job) error {
		j.Enabled = false
		j.NextRunAt = &next
		return nil
	})
	if err != nil || updated.Enabled {
		t.Fatalf("Update = %v, %v", updated, err)
	}
	if j, _ := s.Get("a"); j.Enabled || !j.NextRunAt.Equal(next) {
		t.Fatalf("change was not saved: %+v", j)
	}

	if _, err := s.Update("missing", func(*job.Job) error { return nil }); !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
}

func TestDue(t *testing.T) {
	s, _ := openTemp(t)
	now := time.Date(2026, 10, 3, 12, 0, 0, 0, time.UTC)
	past, future := now.Add(-time.Minute), now.Add(time.Minute)

	s.Add(job.Job{ID: "due", Enabled: true, NextRunAt: &past})
	s.Add(job.Job{ID: "due-exactly-now", Enabled: true, NextRunAt: &now})
	s.Add(job.Job{ID: "future", Enabled: true, NextRunAt: &future})
	s.Add(job.Job{ID: "paused", Enabled: false, NextRunAt: &past})
	s.Add(job.Job{ID: "finished", Enabled: true, NextRunAt: nil})

	due, err := s.Due(now)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, j := range due {
		ids = append(ids, j.ID)
	}
	if want := []string{"due", "due-exactly-now"}; !reflect.DeepEqual(ids, want) {
		t.Fatalf("Due = %v, want %v", ids, want)
	}
}

func TestJobsSurviveReopen(t *testing.T) {
	s, path := openTemp(t)
	want := fullJob(t)
	s.Add(want)
	s.Close()

	s2, err := Open(path) // runs migrate again: must not fail or lose data
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	got, err := s2.Get(want.ID)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("after reopen: %+v, %v", got, err)
	}
}

func TestTimeFormat(t *testing.T) {
	a := time.Date(2026, 10, 3, 9, 0, 0, 0, time.UTC)
	b := a.Add(time.Millisecond)
	c := time.Date(2026, 10, 3, 15, 0, 0, 0, time.FixedZone("Dhaka", 6*3600)) // 09:00 UTC
	if !(formatTime(a) < formatTime(b)) {
		t.Fatal("number order differs from time order")
	}
	if formatTime(a) != formatTime(c) {
		t.Fatal("same instant in different zones should be the same number")
	}
	if got := parseTime(formatTime(b)); !got.Equal(b) || got.Location() != time.UTC {
		t.Fatalf("parse(format(t)) = %v, want %v in UTC", got, b)
	}
	if got := parseTime(formatTime(b.Add(999 * time.Microsecond))); !got.Equal(b) {
		t.Fatalf("less than a millisecond should be dropped, got %v", got)
	}
}

// TestMigrateTextTimes opens a database written by the previous version
// (times as text) and checks the data is kept and converted.
func TestMigrateTextTimes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		migrations[0],
		migrations[1],
		`PRAGMA user_version = 2`,
		`INSERT INTO jobs VALUES ('a', '{"name":"a"}', 1, 0, '2026-10-03T12:00:00.123456789Z', NULL, '2026-10-01T08:30:00.000000000Z')`,
		`INSERT INTO jobs VALUES ('b', '{"name":"b"}', 0, 0, NULL, NULL, '2026-10-02T00:00:00.000000000Z')`,
		`INSERT INTO runs (job_id, started_at, finished_at, status) VALUES ('a', '2026-10-03T11:00:00.000000000Z', '2026-10-03T11:00:01.500000000Z', 'success')`,
		`INSERT INTO runs (job_id, started_at, finished_at, status) VALUES ('a', '2026-10-03T11:30:00.000000000Z', NULL, 'running')`,
		`INSERT INTO runs (job_id, started_at, status) VALUES ('b', '2026-10-03T11:40:00.000000000Z', 'success')`,
		`DELETE FROM runs WHERE job_id = 'b'`, // id 3 was used once and must never come back
	} {
		if _, err := old.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	old.Close()

	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	a, err := s.Get("a")
	if err != nil {
		t.Fatal(err)
	}
	if want := time.Date(2026, 10, 3, 12, 0, 0, 123_000_000, time.UTC); a.NextRunAt == nil || !a.NextRunAt.Equal(want) {
		t.Fatalf("next run = %v, want %v", a.NextRunAt, want)
	}
	if want := time.Date(2026, 10, 1, 8, 30, 0, 0, time.UTC); !a.CreatedAt.Equal(want) {
		t.Fatalf("created = %v, want %v", a.CreatedAt, want)
	}
	if b, _ := s.Get("b"); b.NextRunAt != nil || b.Enabled {
		t.Fatalf("b changed: %+v", b)
	}

	runs, err := s.Runs("a", 10)
	if err != nil || len(runs) != 2 {
		t.Fatalf("runs = %+v, %v", runs, err)
	}
	if !runs[0].FinishedAt.IsZero() || runs[0].Status != job.StatusRunning {
		t.Fatalf("running run changed: %+v", runs[0])
	}
	if want := time.Date(2026, 10, 3, 11, 0, 1, 500_000_000, time.UTC); !runs[1].FinishedAt.Equal(want) {
		t.Fatalf("finished = %v, want %v", runs[1].FinishedAt, want)
	}

	if id, _ := s.StartRun("a", time.Now()); id != 4 {
		t.Fatalf("new run id = %d, want 4 (ids of deleted runs are not reused)", id)
	}
	if due, _ := s.Due(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)); len(due) != 1 || due[0].ID != "a" {
		t.Fatalf("Due after migration = %+v", due)
	}

	// Foreign keys are on again: deleting a job deletes its runs.
	s.Delete("a")
	var n int
	s.db.QueryRow(`SELECT count(*) FROM runs`).Scan(&n)
	if n != 0 {
		t.Fatalf("%d runs left after deleting their job", n)
	}
}

// Keys of the default application must not see the admin's other changes,
// also those logged before the upgrade.
func TestOldAdminEntriesLeaveDefaultApp(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range append(append([]string{}, migrations[:12]...),
		`PRAGMA user_version = 12`,
		`INSERT INTO audit_log (at, application_id, key_id, actor, action, target, status) VALUES
			(1, 1, NULL, 'user:o@example.com', 'POST /users', '/users', 201),
			(1, 1, NULL, 'user:o@example.com', 'POST /users/{id}/disable', '/users/2/disable', 204),
			(1, 1, NULL, 'user:o@example.com', 'PUT /me/ai-key', '/me/ai-key', 200),
			(1, 1, NULL, 'user:o@example.com', 'POST /assistant', '/assistant', 200),
			(1, 1, NULL, 'admin', 'POST /jobs', '/jobs', 201),
			(1, 1, NULL, 'admin', 'PUT /codes/{code}', '/codes/a', 200),
			(1, 1, 7, 'key:lsk_x', 'POST /users', '/users', 403),
			(1, 2, NULL, 'admin', 'POST /applications', '/applications', 201)`,
	) {
		if _, err := old.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	old.Close()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for app, want := range map[int64]string{0: "8 7 6 5 4 3 2 1", 1: "7 6 5", 2: "8"} {
		entries, err := s.Audit(AuditFilter{AppID: app})
		var ids []string
		for _, e := range entries {
			ids = append(ids, fmt.Sprint(e.ID))
		}
		if got := strings.Join(ids, " "); err != nil || got != want {
			t.Errorf("audit log of application %d: %q, %v, want %q", app, got, err, want)
		}
	}
}

// The audit log is kept by application id, so an id must never come back.
func TestAppIDsAreNotReused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range append(append([]string{}, migrations[:11]...),
		`PRAGMA user_version = 11`,
		`INSERT INTO applications (id, name, created_at, signing_secret, previous_secret, previous_until) VALUES (2, 'kept', 5, 'whsec_a', 'whsec_b', 9)`,
		`INSERT INTO api_keys (application_id, prefix, hash, created_at) VALUES (2, 'lsk_x', x'00', 1)`,
		// The id of application 2 belonged to another one before.
		`INSERT INTO audit_log (at, application_id, actor, action, target, status) VALUES
			(1, 2, 'admin', 'POST /applications', '/applications', 201),
			(1, 1, 'admin', 'POST /jobs', '/jobs', 201),
			(1, 2, 'admin', 'DELETE /applications/{app}', '/applications/first', 204),
			(1, 2, 'admin', 'POST /applications', '/applications', 201),
			(1, 2, 'viewer', 'DELETE /applications/{app}', '/applications/kept', 403)`,
		// Application 4 was deleted before the upgrade.
		`INSERT INTO audit_log (at, application_id, actor, action, target, status) VALUES (1, 4, 'admin', 'DELETE /applications/{app}', '/applications/gone', 204)`,
	) {
		if _, err := old.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	old.Close()

	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var row string
	if err := s.db.QueryRow(`SELECT name || created_at || signing_secret || previous_secret || previous_until FROM applications WHERE id = 2`).Scan(&row); err != nil || row != "kept5whsec_awhsec_b9" {
		t.Fatalf("application changed: %q, %v", row, err)
	}
	for app, want := range map[int64]string{0: "6 5 4 3 2 1", 1: "2", 2: "5 4", 4: ""} {
		entries, err := s.Audit(AuditFilter{AppID: app})
		var ids []string
		for _, e := range entries {
			ids = append(ids, fmt.Sprint(e.ID))
		}
		if got := strings.Join(ids, " "); err != nil || got != want {
			t.Errorf("audit log of application %d: %q, %v, want %q", app, got, err, want)
		}
	}
	for _, want := range []int64{5, 6} { // 6: also when 5 left no trace at all
		a, err := s.CreateApp("new", time.Now())
		if err != nil || a.ID != want {
			t.Fatalf("new application: %+v, %v, want id %d", a, err, want)
		}
		if err := s.DeleteApp(a.ID); err != nil {
			t.Fatal(err)
		}
	}
	// Keys still belong to their application, and go with it.
	if keys, err := s.Keys(2); err != nil || len(keys) != 1 {
		t.Fatalf("keys: %+v, %v", keys, err)
	}
	if err := s.DeleteApp(2); err != nil {
		t.Fatal(err)
	}
	if keys, _ := s.Keys(2); len(keys) != 0 {
		t.Fatalf("keys left: %+v", keys)
	}
}

func TestRunHistory(t *testing.T) {
	s, _ := openTemp(t)
	j := fullJob(t)
	j.LastRun = nil
	j.Running = true
	s.Add(j)

	start := time.Date(2026, 10, 3, 12, 0, 0, 0, time.UTC)
	runID, err := s.StartRun(j.ID, start)
	if err != nil {
		t.Fatal(err)
	}

	runs, err := s.Runs(j.ID, 10)
	if err != nil || len(runs) != 1 || runs[0].Status != job.StatusRunning || !runs[0].FinishedAt.IsZero() {
		t.Fatalf("while running: %+v, %v", runs, err)
	}

	result := job.Run{ID: runID, StartedAt: start, FinishedAt: start.Add(time.Second), Status: job.StatusSuccess, Attempts: 1, Output: "ok"}
	if err := s.FinishRun(j.ID, result); err != nil {
		t.Fatal(err)
	}

	runs, _ = s.Runs(j.ID, 10)
	if len(runs) != 1 || !reflect.DeepEqual(runs[0], result) {
		t.Fatalf("after finish: got %+v, want %+v", runs, result)
	}
	got, _ := s.Get(j.ID)
	if got.Running || got.LastRun == nil || !reflect.DeepEqual(*got.LastRun, result) {
		t.Fatalf("job not updated: %+v", got)
	}

	if _, err := s.Runs("missing", 10); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Runs of missing job: want ErrNotFound, got %v", err)
	}
}

func TestRunHistoryIsLimited(t *testing.T) {
	s, _ := openTemp(t)
	s.Add(job.Job{ID: "a"})
	for range keepRuns + 5 {
		id, _ := s.StartRun("a", time.Now())
		s.FinishRun("a", job.Run{ID: id, Status: job.StatusSuccess})
	}
	runs, _ := s.Runs("a", 1000)
	if len(runs) != keepRuns {
		t.Fatalf("want %d runs kept, got %d", keepRuns, len(runs))
	}
	if runs[0].ID != keepRuns+5 {
		t.Fatalf("newest run should be kept first, got id %d", runs[0].ID)
	}
}

func TestDeleteJobDeletesRuns(t *testing.T) {
	s, _ := openTemp(t)
	s.Add(job.Job{ID: "a"})
	s.StartRun("a", time.Now())
	s.Delete("a")

	var count int
	s.db.QueryRow(`SELECT COUNT(*) FROM runs`).Scan(&count)
	if count != 0 {
		t.Fatalf("runs of a deleted job should be deleted, %d left", count)
	}
}

func TestRecoverInterrupted(t *testing.T) {
	s, _ := openTemp(t)
	start := time.Date(2026, 10, 3, 12, 0, 0, 0, time.UTC)

	// "a" crashed during a run; "b" crashed after being claimed, before StartRun.
	s.Add(job.Job{ID: "a", Running: true})
	s.Add(job.Job{ID: "b", Running: true})
	runID, _ := s.StartRun("a", start)

	now := start.Add(time.Minute)
	n, err := s.RecoverInterrupted(now)
	if err != nil || n != 1 {
		t.Fatalf("RecoverInterrupted = %d, %v; want 1, nil", n, err)
	}

	runs, _ := s.Runs("a", 10)
	if len(runs) != 1 || runs[0].ID != runID || runs[0].Status != job.StatusFailed ||
		!runs[0].FinishedAt.Equal(now) || !strings.Contains(runs[0].Error, "interrupted") {
		t.Fatalf("interrupted run not marked failed: %+v", runs)
	}
	a, _ := s.Get("a")
	b, _ := s.Get("b")
	if a.Running || b.Running || a.LastRun == nil || a.LastRun.Status != job.StatusFailed {
		t.Fatalf("jobs not freed: a=%+v b=%+v", a, b)
	}

	if n, _ := s.RecoverInterrupted(now); n != 0 {
		t.Fatalf("second call should find nothing, found %d", n)
	}
}

func TestCodes(t *testing.T) {
	s, _ := openTemp(t)
	s.Add(job.Job{ID: "a", Code: "invoice:1"})
	s.Add(job.Job{ID: "b"}) // no code
	s.Add(job.Job{ID: "c"}) // jobs without a code never collide

	if err := s.Add(job.Job{ID: "d", Code: "invoice:1"}); !errors.Is(err, ErrCodeTaken) {
		t.Fatalf("duplicate code: want ErrCodeTaken, got %v", err)
	}
	if _, err := s.Update("b", func(j *job.Job) error { j.Code = "invoice:1"; return nil }); !errors.Is(err, ErrCodeTaken) {
		t.Fatalf("Update to a taken code: want ErrCodeTaken, got %v", err)
	}
	if j, err := s.GetByCode(DefaultAppID, "invoice:1"); err != nil || j.ID != "a" {
		t.Fatalf("GetByCode = %+v, %v", j, err)
	}
	if b, _ := s.Get("b"); b.Code != "" {
		t.Fatalf("job without a code got code %q", b.Code)
	}
	if _, err := s.GetByCode(DefaultAppID, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetByCode(missing): want ErrNotFound, got %v", err)
	}
	if err := s.DeleteByCode(DefaultAppID, "invoice:1"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteByCode(DefaultAppID, "invoice:1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second DeleteByCode: want ErrNotFound, got %v", err)
	}
}

func TestPutByCode(t *testing.T) {
	s, _ := openTemp(t)
	created := time.Date(2026, 10, 3, 12, 0, 0, 0, time.UTC)

	j, isNew, err := s.PutByCode(DefaultAppID, "report", func(current *job.Job) (job.Job, error) {
		if current != nil {
			t.Fatal("first put should see no current job")
		}
		return job.Job{ID: "first", Spec: job.Spec{Name: "v1"}, CreatedAt: created}, nil
	})
	if err != nil || !isNew || j.ID != "first" || j.Code != "report" {
		t.Fatalf("create: %+v, %v, %v", j, isNew, err)
	}
	runID, _ := s.StartRun("first", created)
	s.FinishRun("first", job.Run{ID: runID, StartedAt: created, FinishedAt: created, Status: job.StatusSuccess})

	j, isNew, err = s.PutByCode(DefaultAppID, "report", func(current *job.Job) (job.Job, error) {
		if current == nil || current.Name != "v1" {
			t.Fatalf("second put should see v1, got %+v", current)
		}
		return job.Job{ID: "ignored", Spec: job.Spec{Name: "v2"}, CreatedAt: created}, nil
	})
	if err != nil || isNew || j.ID != "first" {
		t.Fatalf("replace: %+v, %v, %v (id must stay the same)", j, isNew, err)
	}
	got, _ := s.GetByCode(DefaultAppID, "report")
	if got.Name != "v2" || got.ID != "first" {
		t.Fatalf("after replace: %+v", got)
	}
	if runs, _ := s.Runs("first", 10); len(runs) != 1 {
		t.Fatalf("history should be kept, got %d runs", len(runs))
	}
	if list, _ := s.List(); len(list) != 1 {
		t.Fatalf("replace must not add a job, have %d", len(list))
	}

	errStop := errors.New("stop")
	if _, _, err := s.PutByCode(DefaultAppID, "other", func(*job.Job) (job.Job, error) { return job.Job{}, errStop }); !errors.Is(err, errStop) {
		t.Fatalf("build error: want errStop, got %v", err)
	}
	if _, err := s.GetByCode(DefaultAppID, "other"); !errors.Is(err, ErrNotFound) {
		t.Fatal("nothing should be saved when build fails")
	}
}

func TestSigningSecretRotation(t *testing.T) {
	s, _ := openTemp(t)
	now := time.Now()
	first, err := s.SigningSecrets(DefaultAppID, now)
	if err != nil || len(first) != 1 || len(first[0]) < 20 {
		t.Fatalf("default app secret: %v %v", first, err)
	}
	next, err := s.RotateSecret(DefaultAppID, now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := s.SigningSecrets(DefaultAppID, now.Add(time.Minute))
	if len(got) != 2 || got[0] != next || got[1] != first[0] {
		t.Fatalf("during grace: %v", got)
	}
	got, _ = s.SigningSecrets(DefaultAppID, now.Add(2*time.Hour))
	if len(got) != 1 || got[0] != next {
		t.Fatalf("after grace: %v", got)
	}
	if _, err := s.SigningSecrets(999, now); !errors.Is(err, ErrAppNotFound) {
		t.Fatalf("missing app: %v", err)
	}
}

// finishOne records a finished run of j at t.
func finishOne(t *testing.T, s *SQLite, j job.Job, at time.Time, status job.Status, attempts int, ms int64) int64 {
	t.Helper()
	id, err := s.StartRun(j.ID, at)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.FinishRun(j.ID, job.Run{ID: id, StartedAt: at, FinishedAt: at.Add(time.Duration(ms) * time.Millisecond),
		Status: status, Attempts: attempts, DurationMs: ms}); err != nil {
		t.Fatal(err)
	}
	return id
}

func addSpec(t *testing.T, s *SQLite, mod func(*job.Spec)) job.Job {
	t.Helper()
	spec := job.Spec{Name: "x", Schedule: "@every 1s", Type: job.TypeHTTP, HTTP: &job.HTTPTarget{URL: "http://a.b"}}
	mod(&spec)
	j, err := job.New(spec, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Add(j); err != nil {
		t.Fatal(err)
	}
	return j
}

func TestHistorySettingAndStats(t *testing.T) {
	s, _ := openTemp(t)
	base := time.Date(2026, 10, 3, 12, 0, 0, 0, time.UTC)
	all := addSpec(t, s, func(*job.Spec) {})
	failures := addSpec(t, s, func(sp *job.Spec) { sp.History = job.HistoryFailures })
	none := addSpec(t, s, func(sp *job.Spec) { sp.History = job.HistoryNone })
	for _, j := range []job.Job{all, failures, none} {
		finishOne(t, s, j, base, job.StatusSuccess, 1, 100)
		finishOne(t, s, j, base.Add(time.Minute), job.StatusFailed, 3, 300)
		finishOne(t, s, j, base.Add(time.Hour), job.StatusFailed, 1, 50)
	}
	want := map[string]int{all.ID: 3, failures.ID: 2, none.ID: 0}
	for id, n := range want {
		runs, _ := s.Runs(id, 10)
		if len(runs) != n {
			t.Errorf("job %s keeps %d runs, want %d", id, len(runs), n)
		}
		got, _ := s.Get(id)
		if got.FailStreak != 2 || got.LastRun == nil || got.LastRun.DurationMs != 50 {
			t.Errorf("job %s: streak %d last %+v", id, got.FailStreak, got.LastRun)
		}
	}
	finishOne(t, s, all, base.Add(2*time.Hour), job.StatusSuccess, 1, 10)
	if got, _ := s.Get(all.ID); got.FailStreak != 0 {
		t.Fatalf("success should reset the streak, got %d", got.FailStreak)
	}

	// Stats count every run, kept in the history or not.
	rows, err := s.Stats(StatsFilter{GroupBy: "app"})
	if err != nil || len(rows) != 1 {
		t.Fatalf("stats: %+v %v", rows, err)
	}
	if r := rows[0]; r.App != "default" || r.Runs != 10 || r.Failures != 6 || r.Retries != 6 || r.MaxMs != 300 || r.TotalMs != 3*450+10 {
		t.Fatalf("totals: %+v", r)
	}
	hours, _ := s.Stats(StatsFilter{GroupBy: "hour", From: base, To: base.Add(time.Hour)})
	if len(hours) != 1 || hours[0].Runs != 6 || !hours[0].Hour.Equal(base) {
		t.Fatalf("first hour: %+v", hours)
	}
	jobs, _ := s.Stats(StatsFilter{GroupBy: "job", JobID: none.ID})
	if len(jobs) != 1 || jobs[0].Runs != 3 || jobs[0].JobID != none.ID {
		t.Fatalf("one job: %+v", jobs)
	}
	// Usage stays after the job is deleted.
	s.Delete(none.ID)
	if rows, _ := s.Stats(StatsFilter{}); rows[0].Runs != 10 {
		t.Fatalf("after delete: %+v", rows)
	}
	if _, err := s.Stats(StatsFilter{GroupBy: "nope"}); err == nil {
		t.Fatal("bad grouping accepted")
	}
}

func TestCleanup(t *testing.T) {
	s, _ := openTemp(t)
	j := addSpec(t, s, func(*job.Spec) {})
	old := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range 5 {
		finishOne(t, s, j, old.Add(time.Duration(i)*time.Minute), job.StatusSuccess, 1, 1)
	}
	recent := finishOne(t, s, j, old.AddDate(0, 2, 0), job.StatusSuccess, 1, 1)
	running, _ := s.StartRun(j.ID, old) // old but unfinished: kept
	n, err := s.Cleanup(old.AddDate(0, 1, 0), old.Add(30*time.Minute), 2)
	if err != nil {
		t.Fatal(err)
	}
	runs, _ := s.Runs(j.ID, 100)
	if len(runs) != 2 || runs[0].ID != running || runs[1].ID != recent {
		t.Fatalf("left %+v", runs)
	}
	stats, _ := s.Stats(StatsFilter{GroupBy: "hour"})
	if n != 5+1 || len(stats) != 1 {
		t.Fatalf("deleted %d rows, stats left %+v", n, stats)
	}
}

func TestSecondOpenIsRefused(t *testing.T) {
	s, path := openTemp(t)
	if _, err := Open(path); !errors.Is(err, ErrLocked) {
		t.Fatalf("second open: want ErrLocked, got %v", err)
	}
	s.Close()
	again, err := Open(path)
	if err != nil {
		t.Fatalf("open after close: %v", err)
	}
	again.Close()
}

func TestStatsSortAndLimit(t *testing.T) {
	s, _ := openTemp(t)
	base := time.Date(2026, 10, 3, 12, 0, 0, 0, time.UTC)
	slow := addSpec(t, s, func(sp *job.Spec) { sp.Name = "slow" })
	flaky := addSpec(t, s, func(sp *job.Spec) { sp.Name = "flaky" })
	finishOne(t, s, slow, base, job.StatusSuccess, 1, 900)
	for i := range 3 {
		finishOne(t, s, flaky, base.Add(time.Duration(i)*time.Minute), job.StatusFailed, 1, 10)
	}
	top := func(sort string) StatRow {
		t.Helper()
		rows, err := s.Stats(StatsFilter{GroupBy: "job", Sort: sort, Limit: 1})
		if err != nil || len(rows) != 1 {
			t.Fatalf("sort %s: %+v %v", sort, rows, err)
		}
		return rows[0]
	}
	if r := top("totalMs"); r.JobName != "slow" || r.AvgMs != 900 {
		t.Fatalf("most time: %+v", r)
	}
	if r := top("failures"); r.JobName != "flaky" || r.Failures != 3 || r.AvgMs != 10 {
		t.Fatalf("most failures: %+v", r)
	}
	if r := top("runs"); r.JobName != "flaky" {
		t.Fatalf("most runs: %+v", r)
	}
	// A deleted job keeps its usage but has no name.
	s.Delete(slow.ID)
	if r := top("avgMs"); r.JobID != slow.ID || r.JobName != "" {
		t.Fatalf("deleted job: %+v", r)
	}
	if _, err := s.Stats(StatsFilter{Sort: "drop table"}); err == nil {
		t.Fatal("bad sort accepted")
	}
}

func TestSnapshot(t *testing.T) {
	s, _ := openTemp(t)
	now := time.Now().UTC()
	busy := addSpec(t, s, func(sp *job.Spec) { sp.Name = "busy" })
	waiting := addSpec(t, s, func(sp *job.Spec) { sp.Name = "waiting" })
	paused := addSpec(t, s, func(sp *job.Spec) { sp.Name = "paused" })
	if _, err := s.Update(paused.ID, func(j *job.Job) error { j.Enabled = false; return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartRun(busy.ID, now); err != nil {
		t.Fatal(err)
	}
	id, _ := s.StartRun(waiting.ID, now)
	retryAt := now.Add(time.Minute)
	if err := s.RetryRun(waiting.ID, job.Run{ID: id, StartedAt: now, FinishedAt: now, Attempts: 1, RetryAt: &retryAt}); err != nil {
		t.Fatal(err)
	}
	snap, err := s.Snapshot(0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Jobs != 3 || snap.Paused != 1 || snap.RunningCount != 1 || snap.RetryingCount != 1 {
		t.Fatalf("counts: %+v", snap)
	}
	if len(snap.Running) != 1 || snap.Running[0].JobName != "busy" || snap.Running[0].App != "default" {
		t.Fatalf("running: %+v", snap.Running)
	}
	if len(snap.Retrying) != 1 || snap.Retrying[0].RetryAt == nil || !snap.Retrying[0].RetryAt.Equal(retryAt.Truncate(time.Millisecond)) {
		t.Fatalf("retrying: %+v", snap.Retrying)
	}
	if len(snap.Next) != 2 {
		t.Fatalf("next (paused job left out): %+v", snap.Next)
	}
	if snap, _ := s.Snapshot(999, 10); snap.Jobs != 0 || len(snap.Running) != 0 || len(snap.Next) != 0 {
		t.Fatalf("other app: %+v", snap)
	}
}

func TestSnapshotCapsLists(t *testing.T) {
	s, _ := openTemp(t)
	j := addSpec(t, s, func(*job.Spec) {})
	for range snapshotListMax + 5 {
		if _, err := s.StartRun(j.ID, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	snap, err := s.Snapshot(0, 10)
	if err != nil || snap.RunningCount != snapshotListMax+5 || len(snap.Running) != snapshotListMax {
		t.Fatalf("count %d, listed %d, %v", snap.RunningCount, len(snap.Running), err)
	}
}

func TestClearRuns(t *testing.T) {
	s, _ := openTemp(t)
	base := time.Date(2026, 10, 3, 12, 0, 0, 0, time.UTC)
	a := addSpec(t, s, func(sp *job.Spec) { sp.Name = "a" })
	b := addSpec(t, s, func(sp *job.Spec) { sp.Name = "b" })
	for i := range 3 {
		at := base.Add(time.Duration(i) * time.Hour)
		finishOne(t, s, a, at, job.StatusFailed, 1, 10)
		finishOne(t, s, a, at, job.StatusSuccess, 1, 10)
		finishOne(t, s, b, at, job.StatusSuccess, 1, 10)
	}
	running, _ := s.StartRun(a.ID, base)
	count := func(id string) int { runs, _ := s.Runs(id, 100); return len(runs) }

	// Failed runs of a, before the last hour.
	if n, err := s.ClearRuns(ClearFilter{JobID: a.ID, Status: job.StatusFailed, Before: base.Add(2 * time.Hour)}); err != nil || n != 2 {
		t.Fatalf("failed before: %d %v", n, err)
	}
	if count(a.ID) != 5 || count(b.ID) != 3 { // a: 1 failed + 3 success + the running one
		t.Fatalf("left: a %d b %d", count(a.ID), count(b.ID))
	}
	// Everything finished; the running run stays, and usage counts too.
	if n, _ := s.ClearRuns(ClearFilter{}); n != 7 {
		t.Fatalf("all: %d", n)
	}
	runs, _ := s.Runs(a.ID, 10)
	if len(runs) != 1 || runs[0].ID != running || count(b.ID) != 0 {
		t.Fatalf("running run must stay: %+v", runs)
	}
	if rows, _ := s.Stats(StatsFilter{}); rows[0].Runs != 9 {
		t.Fatalf("usage was cleared: %+v", rows)
	}
	if n, _ := s.ClearRuns(ClearFilter{AppID: 999}); n != 0 {
		t.Fatalf("other app: %d", n)
	}
}
