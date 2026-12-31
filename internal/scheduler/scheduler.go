// Package scheduler decides when jobs run.
//
// Every second it looks for jobs whose NextRunAt has passed, marks each
// one as running, moves its NextRunAt forward and starts it in a
// goroutine. When the run finishes, the result is saved on the job.
package scheduler

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/AfsarTanvir/local-scheduler-/internal/job"
	"github.com/AfsarTanvir/local-scheduler-/internal/store"
)

var (
	ErrAlreadyRunning = errors.New("job is already running")
	ErrStopped        = errors.New("scheduler is shutting down")

	errNotDue = errors.New("job is not due")
	errBusy   = errors.New("job is due but its previous run is still in progress")
)

// tickInterval is how often the scheduler checks for due jobs.
// Jobs therefore start at most about one second late.
const tickInterval = time.Second

// RunFunc executes a job once. In production it is runner.Run;
// tests pass a fake.
type RunFunc func(ctx context.Context, j job.Job) job.Run

type Scheduler struct {
	store store.Store
	run   RunFunc

	ctx    context.Context    // passed to runs; canceled to force-stop them
	cancel context.CancelFunc //
	quit   chan struct{}      // closed to stop the loop
	done   chan struct{}      // closed when the loop has stopped

	mu      sync.Mutex     // guards stopped, and makes "check stopped + start run" atomic
	stopped bool           //
	running sync.WaitGroup // counts runs in progress
}

func New(st store.Store, run RunFunc) *Scheduler {
	ctx, cancel := context.WithCancel(context.Background())
	return &Scheduler{
		store:  st,
		run:    run,
		ctx:    ctx,
		cancel: cancel,
		quit:   make(chan struct{}),
	}
}

// Start begins the scheduling loop in the background.
func (s *Scheduler) Start() {
	s.done = make(chan struct{})
	go func() {
		defer close(s.done)
		ticker := time.NewTicker(tickInterval)
		defer ticker.Stop()
		for {
			select {
			case <-s.quit:
				return
			case now := <-ticker.C:
				s.tick(now)
			}
		}
	}()
}

// tick starts every job that is due at now.
func (s *Scheduler) tick(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return
	}

	s.startRetries(now)
	jobs, err := s.store.Due(now)
	if err != nil {
		slog.Error("loading due jobs failed", "err", err)
		return
	}
	for _, j := range jobs {
		start := false
		claimed, err := s.store.Update(j.ID, func(j *job.Job) error {
			// Check again inside the transaction: the job may have been
			// paused, deleted or started since Due.
			if !isDue(*j, now) {
				return errNotDue
			}
			if j.Running {
				if j.IsOneTime() {
					// A one-time job has no later run to fall back on. Keep
					// its time and start once the current run (e.g. a "run
					// now") has ended, instead of losing the run.
					return errBusy
				}
				// The previous run is still going. Skip this run
				// instead of running the same job twice at once.
				j.NextRunAt = j.NextRun(now)
				return nil
			}
			j.NextRunAt = j.NextRun(now)
			j.Running = true
			start = true
			return nil
		})
		if err != nil {
			continue
		}
		if !start {
			slog.Warn("skipped run: previous run still in progress", "job", j.ID, "name", j.Name)
			continue
		}
		s.start(claimed)
	}
}

// isDue reports whether j should start at now.
func isDue(j job.Job, now time.Time) bool {
	return j.Enabled && j.NextRunAt != nil && !j.NextRunAt.After(now)
}

// RunNow starts a job immediately, outside its schedule.
// Its NextRunAt does not change.
func (s *Scheduler) RunNow(id string) (job.Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return job.Job{}, ErrStopped
	}

	claimed, err := s.store.Update(id, func(j *job.Job) error {
		if j.Running {
			return ErrAlreadyRunning
		}
		j.Running = true
		return nil
	})
	if err != nil {
		return job.Job{}, err
	}
	s.start(claimed)
	return claimed, nil
}

// start runs j in a goroutine as a new run.
// The caller must hold s.mu and must have set j.Running.
func (s *Scheduler) start(j job.Job) {
	s.launch(j, job.Run{})
}

// launch runs one try of j in a goroutine. prev is the run being retried,
// or empty for a new run, which is recorded in the history first.
//
// A failed try that may be repeated is saved as "retrying" with the time
// of the next try; the job stays busy, so its schedule skips meanwhile.
// Otherwise the result is saved and the job is freed. A try cut off by
// shutdown also counts as failed and is retried after the restart.
func (s *Scheduler) launch(j job.Job, prev job.Run) {
	s.running.Add(1)
	go func() {
		defer s.running.Done()
		runID := prev.ID
		if runID == 0 {
			var err error
			if runID, err = s.store.StartRun(j.ID, time.Now()); err != nil {
				// Don't run without a history row; free the job for its next run.
				slog.Error("could not record run start", "job", j.ID, "err", err)
				s.store.Update(j.ID, func(j *job.Job) error {
					j.Running = false
					return nil
				})
				return
			}
		}
		attempt := prev.Attempts + 1
		slog.Info("job started", "job", j.ID, "name", j.Name, "run", runID, "attempt", attempt)
		info := job.RunInfo{RunID: runID}
		if j.Type == job.TypeHTTP {
			// Without secrets the call still goes out, with the run headers
			// but unsigned; receivers that check signatures will refuse it.
			var err error
			if info.Secrets, err = s.store.SigningSecrets(j.AppID, time.Now()); err != nil {
				slog.Error("could not load signing secret", "job", j.ID, "err", err)
			}
		}
		result := s.run(job.WithRunInfo(s.ctx, info), j)
		result.ID = runID
		result.Attempts = attempt
		if !j.KeepsOutput() {
			result.Output = ""
		}
		if !prev.StartedAt.IsZero() {
			result.StartedAt = prev.StartedAt // a run starts with its first try
		}

		if result.Status == job.StatusFailed && attempt < j.MaxAttempts() && result.Retryable() {
			at := time.Now().Add(job.RetryDelay(attempt)).UTC().Truncate(time.Millisecond)
			result.RetryAt = &at
			if err := s.store.RetryRun(j.ID, result); err != nil {
				slog.Error("could not save retry", "job", j.ID, "run", runID, "err", err)
				s.finish(j, result) // free the job rather than leaving it busy
				return
			}
			slog.Warn("job failed, will retry", "job", j.ID, "name", j.Name, "run", runID,
				"attempt", attempt, "retryAt", at, "error", result.Error)
			return
		}
		s.finish(j, result)
	}()
}

// finish saves the final result of a run and frees the job.
func (s *Scheduler) finish(j job.Job, result job.Run) {
	result.RetryAt = nil
	if err := s.store.FinishRun(j.ID, result); err != nil {
		slog.Error("could not save run result", "job", j.ID, "run", result.ID, "err", err)
	}
	slog.Info("job finished", "job", j.ID, "name", j.Name, "run", result.ID, "status", result.Status,
		"attempts", result.Attempts, "error", result.Error)
}

// startRetries starts the tries that are due at now. The caller must hold s.mu.
func (s *Scheduler) startRetries(now time.Time) {
	retries, err := s.store.DueRetries(now)
	if err != nil {
		slog.Error("loading due retries failed", "err", err)
		return
	}
	for _, r := range retries {
		claimed, err := s.store.ClaimRetry(r.RunID)
		if err != nil || !claimed {
			continue
		}
		j, err := s.store.Get(r.JobID)
		if err != nil {
			continue // deleted meanwhile: its runs went with it
		}
		s.launch(j, job.Run{ID: r.RunID, Attempts: r.Attempts, StartedAt: r.StartedAt})
	}
}

// Pause stops future runs of a job. A run already in progress finishes normally.
func (s *Scheduler) Pause(id string) (job.Job, error) {
	return s.store.Update(id, func(j *job.Job) error {
		j.Enabled = false
		return nil
	})
}

// Resume enables a paused job again. A repeating job continues from now,
// so runs missed while it was paused are skipped. A one-time job that has
// not run yet keeps its RunAt, and runs right away if that time has passed.
func (s *Scheduler) Resume(id string) (job.Job, error) {
	now := time.Now()
	return s.store.Update(id, func(j *job.Job) error {
		if !j.Enabled && !j.IsOneTime() {
			j.NextRunAt = j.NextRun(now)
		}
		j.Enabled = true
		return nil
	})
}

// Stop shuts down gracefully: no new runs start, and runs in progress
// get until ctx ends to finish. After that they are canceled.
func (s *Scheduler) Stop(ctx context.Context) error {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return nil
	}
	s.stopped = true
	s.mu.Unlock()
	defer s.cancel()

	close(s.quit)
	if s.done != nil {
		<-s.done
	}

	finished := make(chan struct{})
	go func() {
		s.running.Wait()
		close(finished)
	}()

	select {
	case <-finished:
		return nil
	case <-ctx.Done():
		slog.Warn("canceling running jobs", "reason", context.Cause(ctx))
		s.cancel()
		<-finished
		return ctx.Err()
	}
}
