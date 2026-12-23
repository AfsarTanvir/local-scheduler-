package scheduler

import (
	"context"
	"testing"
	"time"

	"github.com/AfsarTanvir/local-scheduler-/internal/job"
	"github.com/AfsarTanvir/local-scheduler-/internal/store"
)

// scripted returns the results in order, one per try, then success.
func scripted(results ...job.Run) (RunFunc, *int) {
	n := 0
	return func(ctx context.Context, j job.Job) job.Run {
		n++
		if n <= len(results) {
			return results[n-1]
		}
		return job.Run{Status: job.StatusSuccess}
	}, &n
}

func failed(httpStatus int) job.Run {
	return job.Run{Status: job.StatusFailed, Error: "boom", HTTPStatus: httpStatus}
}

func oneTime(t *testing.T, st store.Store, now time.Time, retries *int) job.Job {
	t.Helper()
	j, err := job.New(job.Spec{Name: "t", RunAt: &now, Type: job.TypeHTTP,
		HTTP: &job.HTTPTarget{URL: "http://example.com"}, Retries: retries}, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Add(j); err != nil {
		t.Fatal(err)
	}
	return j
}

func TestRetryThenSuccess(t *testing.T) {
	st := openStore(t)
	run, calls := scripted(failed(500), failed(0)) // a 500, then a network error, then success
	s := New(st, run)
	now := time.Now()
	j := oneTime(t, st, now, nil)

	s.tick(now)
	s.running.Wait()
	got, _ := st.Get(j.ID)
	if !got.Running || got.LastRun.Status != job.StatusRetrying || got.LastRun.Attempts != 1 {
		t.Fatalf("after try 1: running=%v last=%+v", got.Running, got.LastRun)
	}
	if d := got.LastRun.RetryAt.Sub(now); d < 9*time.Second || d > 12*time.Second {
		t.Fatalf("first retry after %s, want about 10s", d)
	}
	if _, err := s.RunNow(j.ID); err != ErrAlreadyRunning {
		t.Fatalf("RunNow while waiting for a retry: %v", err)
	}

	s.tick(now.Add(5 * time.Second)) // not due yet
	s.running.Wait()
	if *calls != 1 {
		t.Fatalf("retried too early: %d calls", *calls)
	}
	s.tick(now.Add(11 * time.Second))
	s.running.Wait()
	got, _ = st.Get(j.ID)
	if got.LastRun.Attempts != 2 || got.LastRun.Status != job.StatusRetrying {
		t.Fatalf("after try 2: %+v", got.LastRun)
	}
	if d := got.LastRun.RetryAt.Sub(now); d < 60*time.Second {
		t.Fatalf("second retry should wait about a minute, at +%s", d)
	}
	s.tick(now.Add(2 * time.Minute))
	s.running.Wait()

	got, _ = st.Get(j.ID)
	runs, _ := st.Runs(j.ID, 10)
	if got.Running || got.LastRun.Status != job.StatusSuccess || got.LastRun.Attempts != 3 || len(runs) != 1 {
		t.Fatalf("after try 3: running=%v last=%+v runs=%d", got.Running, got.LastRun, len(runs))
	}
	if !runs[0].StartedAt.Equal(now.UTC().Truncate(time.Millisecond)) && runs[0].StartedAt.Sub(now) > time.Second {
		t.Fatalf("run should keep its first start, got %s", runs[0].StartedAt)
	}
	if *calls != 3 {
		t.Fatalf("calls = %d, want 3", *calls)
	}
}

func TestRetriesRunOut(t *testing.T) {
	st := openStore(t)
	run, calls := scripted(failed(503), failed(503), failed(503))
	s := New(st, run)
	now := time.Now()
	one := 1
	j := oneTime(t, st, now, &one) // 1 retry: 2 tries in all

	s.tick(now)
	s.running.Wait()
	s.tick(now.Add(time.Hour))
	s.running.Wait()
	s.tick(now.Add(2 * time.Hour))
	s.running.Wait()
	got, _ := st.Get(j.ID)
	if *calls != 2 || got.Running || got.LastRun.Status != job.StatusFailed || got.LastRun.Attempts != 2 || got.LastRun.HTTPStatus != 503 {
		t.Fatalf("calls=%d running=%v last=%+v", *calls, got.Running, got.LastRun)
	}
}

func TestNoRetryOnClientError(t *testing.T) {
	for _, tc := range []struct {
		status int
		retry  bool
	}{{404, false}, {400, false}, {429, true}, {408, true}, {500, true}} {
		st := openStore(t)
		run, _ := scripted(failed(tc.status))
		s := New(st, run)
		now := time.Now()
		j := oneTime(t, st, now, nil)
		s.tick(now)
		s.running.Wait()
		got, _ := st.Get(j.ID)
		if (got.LastRun.Status == job.StatusRetrying) != tc.retry {
			t.Errorf("status %d: got %s, retry want %v", tc.status, got.LastRun.Status, tc.retry)
		}
	}
}

func TestZeroRetries(t *testing.T) {
	st := openStore(t)
	run, _ := scripted(failed(500))
	s := New(st, run)
	now := time.Now()
	zero := 0
	j := oneTime(t, st, now, &zero)
	s.tick(now)
	s.running.Wait()
	got, _ := st.Get(j.ID)
	if got.Running || got.LastRun.Status != job.StatusFailed {
		t.Fatalf("retries 0: %+v", got.LastRun)
	}
}

func TestRetrySurvivesRestart(t *testing.T) {
	st := openStore(t)
	run, calls := scripted(failed(500))
	s := New(st, run)
	now := time.Now()
	j := oneTime(t, st, now, nil)
	s.tick(now)
	s.running.Wait()

	// Restart: crash recovery must keep the waiting run and the busy job.
	if _, err := st.RecoverInterrupted(now); err != nil {
		t.Fatal(err)
	}
	got, _ := st.Get(j.ID)
	if !got.Running {
		t.Fatal("recovery freed a job that waits for a retry")
	}
	s2 := New(st, run)
	s2.tick(now.Add(time.Minute))
	s2.running.Wait()
	got, _ = st.Get(j.ID)
	if *calls != 2 || got.Running || got.LastRun.Status != job.StatusSuccess {
		t.Fatalf("after restart: calls=%d last=%+v", *calls, got.LastRun)
	}
}

func TestRepeatingJobSkipsWhileRetrying(t *testing.T) {
	st := openStore(t)
	run, calls := scripted(failed(500))
	s := New(st, run)
	now := time.Now()
	j := addJob(t, st, now, "* * * * *", time.Time{})
	first := *j.NextRunAt
	s.tick(first)
	s.running.Wait()
	// The retry is due 10 s later, before the next minute's run.
	s.tick(first.Add(30 * time.Second)) // the retry runs and succeeds
	s.running.Wait()
	if *calls != 2 {
		t.Fatalf("calls = %d, want 2 (try + retry)", *calls)
	}
	got, _ := st.Get(j.ID)
	if got.Running || got.LastRun.Attempts != 2 {
		t.Fatalf("after retry: %+v", got.LastRun)
	}
	s.tick(first.Add(time.Minute)) // the schedule goes on
	s.running.Wait()
	if *calls != 3 {
		t.Fatalf("calls = %d, want 3", *calls)
	}
}
