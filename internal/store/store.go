// Package store keeps jobs and their run history. Store is what the rest
// of the program uses; SQLite is the implementation that saves everything
// in one database file, so it survives restarts. Both are safe for
// concurrent use.
package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite" // pure-Go SQLite: no C compiler needed, builds for every OS

	"github.com/AfsarTanvir/local-scheduler-/internal/job"
)

var (
	ErrNotFound  = errors.New("job not found")
	ErrLocked    = errors.New("database is locked")
	ErrCodeTaken = errors.New("another job of this application already has this code")
)

// DefaultAppID is the built-in "default" application. It owns jobs made
// before applications existed, and jobs made with the admin key.
const DefaultAppID = 1

// keepRuns is how many runs of each job are kept in the history.
const keepRuns = 100

// Store keeps jobs and their run history. Every method is safe for
// concurrent use. SQLite implements it; another database (PostgreSQL)
// can be added later without changing the scheduler or the API.
type Store interface {
	// Add saves a new job. Adding an id that exists is an error.
	Add(j job.Job) error
	// Get returns the job with the given id, or ErrNotFound.
	Get(id string) (job.Job, error)
	// List returns all jobs, oldest first; never nil.
	List() ([]job.Job, error)
	// Due returns the enabled jobs whose next run time is at or before now.
	Due(now time.Time) ([]job.Job, error)
	// ListApp returns the jobs of one application, oldest first; never nil.
	ListApp(appID int64) ([]job.Job, error)
	// GetByCode returns the application's job with the given code, or ErrNotFound.
	GetByCode(appID int64, code string) (job.Job, error)
	// Delete removes a job and its run history, or returns ErrNotFound.
	Delete(id string) error
	// DeleteByCode removes the application's job with the given code, or returns ErrNotFound.
	DeleteByCode(appID int64, code string) error
	// PutByCode creates or replaces the job with the given code, atomically.
	// build gets the current job (nil if there is none) and returns the job
	// to save; its id and code are set by PutByCode. It reports whether the
	// job was created.
	PutByCode(appID int64, code string, build func(current *job.Job) (job.Job, error)) (job.Job, bool, error)
	// Update changes a job atomically: fn gets the current job, and the
	// change is saved only if fn returns nil.
	Update(id string, fn func(*job.Job) error) (job.Job, error)
	// StartRun records that a run has started and returns its id.
	StartRun(jobID string, startedAt time.Time) (int64, error)
	// FinishRun saves the result of a run, sets the job's lastRun and
	// frees the job, in one step.
	FinishRun(jobID string, r job.Run) error
	// RetryRun saves a failed try of run r (r.ID) and plans the next try at
	// r.RetryAt. The job stays busy (running) until the run is finished.
	RetryRun(jobID string, r job.Run) error
	// DueRetries returns the runs whose next try is due at now.
	DueRetries(now time.Time) ([]Retry, error)
	// ClaimRetry marks a waiting run as running again. It reports false
	// if the run is no longer waiting (deleted, or claimed already).
	ClaimRetry(runID int64) (bool, error)
	// Stats sums hourly usage; see StatsFilter.
	Stats(f StatsFilter) ([]StatRow, error)
	// Snapshot is what is running, retrying and due next.
	Snapshot(appID int64, next int) (Snapshot, error)
	// Cleanup deletes finished runs that started before runsBefore and usage
	// rows older than statsBefore, at most batch rows per statement so the
	// database is never locked for long. It returns how many rows it deleted.
	Cleanup(runsBefore, statsBefore time.Time, batch int) (int64, error)
	// ClearRuns deletes finished runs on request; see ClearFilter.
	ClearRuns(f ClearFilter) (int64, error)
	// RecoverInterrupted marks runs left "running" by a crash as failed
	// and frees their jobs. Call it before the scheduler starts.
	RecoverInterrupted(now time.Time) (int, error)
	// Runs returns up to limit runs of a job, newest first.
	Runs(jobID string, limit int) ([]job.Run, error)

	Apps    // applications and their API keys; see apps.go
	History // runs across jobs and the audit log; see history.go
	Users   // dashboard users and sessions; see users.go
	AIKeys  // users' own AI provider keys, encrypted; see aikeys.go
	Close() error
}

// SQLite is a Store in a SQLite database file.
type SQLite struct {
	db   *sql.DB
	lock *os.File // held while open: one scheduler per database file
}

// Open opens the database file at path, creating it if needed, and brings
// its schema up to date.
func Open(path string) (*SQLite, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	lock, err := lockFile(path)
	if err != nil {
		return nil, err
	}
	// busy_timeout: wait up to 5 s instead of failing when another process
	//               (for example the sqlite3 CLI) is holding a lock.
	// journal_mode=WAL: readers do not block the writer, and the reverse.
	// foreign_keys: SQLite only enforces REFERENCES (and ON DELETE CASCADE) when this is on.
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)")
	if err != nil {
		lock.Close()
		return nil, err
	}
	// SQLite allows one writer at a time. With a single connection every
	// call runs one after another, like the mutex in the old in-memory store,
	// and a transaction makes Update's "check then change" atomic.
	db.SetMaxOpenConns(1)

	if err := migrate(db); err != nil {
		db.Close()
		lock.Close()
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	return &SQLite{db: db, lock: lock}, nil
}

func (s *SQLite) Close() error {
	err := s.db.Close()
	s.lock.Close() // releases the lock
	return err
}

// Add saves a new job.
func (s *SQLite) Add(j job.Job) error {
	vals, err := jobValues(j)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(insertJob, vals...)
	return codeErr(err)
}

// GetByCode returns the job with the given code.
func (s *SQLite) GetByCode(appID int64, code string) (job.Job, error) {
	return getJobByCode(s.db, appID, code)
}

// DeleteByCode removes the job with the given code.
func (s *SQLite) DeleteByCode(appID int64, code string) error {
	res, err := s.db.Exec(`DELETE FROM jobs WHERE application_id = ? AND code = ?`, appID, code)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// PutByCode creates or replaces the job with the given code. Reading the
// current job, build and the write happen in one transaction, so two
// callers putting the same code at once cannot create two jobs.
func (s *SQLite) PutByCode(appID int64, code string, build func(current *job.Job) (job.Job, error)) (job.Job, bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return job.Job{}, false, err
	}
	defer tx.Rollback()

	var current *job.Job
	old, err := getJobByCode(tx, appID, code)
	switch {
	case err == nil:
		current = &old
	case !errors.Is(err, ErrNotFound):
		return job.Job{}, false, err
	}

	j, err := build(current)
	if err != nil {
		return job.Job{}, false, err
	}
	j.Code = code
	j.AppID = appID
	if current != nil {
		j.ID = current.ID
	}
	vals, err := jobValues(j)
	if err != nil {
		return job.Job{}, false, err
	}
	if current == nil {
		_, err = tx.Exec(insertJob, vals...)
	} else {
		_, err = tx.Exec(updateJob, append(vals[2:], j.ID)...)
	}
	if err != nil {
		return job.Job{}, false, codeErr(err)
	}
	// Read it back, so the app name is filled in.
	saved, err := getJob(tx, j.ID)
	if err != nil {
		return job.Job{}, false, err
	}
	return saved, current == nil, tx.Commit()
}

// codeErr turns SQLite's unique-constraint error on jobs.code into ErrCodeTaken.
func codeErr(err error) error {
	if err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed: jobs.application_id, jobs.code") {
		return ErrCodeTaken
	}
	return err
}

// Get returns the job with the given id.
func (s *SQLite) Get(id string) (job.Job, error) {
	return getJob(s.db, id)
}

// List returns all jobs, oldest first. It never returns nil,
// so an empty list is encoded as [] in JSON.
func (s *SQLite) List() ([]job.Job, error) {
	return s.queryJobs(selectJob + ` ORDER BY created_at, id`)
}

// ListApp returns the jobs of one application, oldest first.
func (s *SQLite) ListApp(appID int64) ([]job.Job, error) {
	return s.queryJobs(selectJob+` WHERE application_id = ? ORDER BY created_at, id`, appID)
}

// Due returns the enabled jobs whose next run time is at or before now.
// The partial index jobs_due holds only enabled jobs, so this stays fast
// with many jobs, paused ones included.
func (s *SQLite) Due(now time.Time) ([]job.Job, error) {
	return s.queryJobs(selectJob+`
		WHERE enabled = 1 AND next_run_at <= ?
		ORDER BY next_run_at`, formatTime(now))
}

// queryJobs runs a query that selects selectJob columns and reads all rows.
// Rows are read completely before returning, which matters with a
// single connection: an open result would block every other call.
func (s *SQLite) queryJobs(query string, args ...any) ([]job.Job, error) {
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	list := []job.Job{}
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, j)
	}
	return list, rows.Err()
}

// Delete removes the job with the given id.
func (s *SQLite) Delete(id string) error {
	res, err := s.db.Exec(`DELETE FROM jobs WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// Update changes a job atomically. fn gets the current job; the change is
// saved only if fn returns nil. Read, fn and write happen in one
// transaction, so no other change can happen in between.
func (s *SQLite) Update(id string, fn func(*job.Job) error) (job.Job, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return job.Job{}, err
	}
	defer tx.Rollback() // does nothing after Commit

	j, err := getJob(tx, id)
	if err != nil {
		return job.Job{}, err
	}
	if err := fn(&j); err != nil {
		return job.Job{}, err
	}

	vals, err := jobValues(j)
	if err != nil {
		return job.Job{}, err
	}
	_, err = tx.Exec(updateJob, append(vals[2:], id)...)
	if err != nil {
		return job.Job{}, codeErr(err)
	}
	return j, tx.Commit()
}

// StartRun records that a run of the job has started and returns the run's id.
func (s *SQLite) StartRun(jobID string, startedAt time.Time) (int64, error) {
	res, err := s.db.Exec(`INSERT INTO runs (job_id, started_at, status) VALUES (?, ?, ?)`,
		jobID, formatTime(startedAt), job.StatusRunning)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// FinishRun saves the result of run r (r.ID from StartRun): it updates the
// history row, sets the job's lastRun and running=false, and deletes old
// history. All in one transaction, so they never disagree.
func (s *SQLite) FinishRun(jobID string, r job.Run) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := finishRun(tx, jobID, r); err != nil {
		return err
	}
	return tx.Commit()
}

func finishRun(tx *sql.Tx, jobID string, r job.Run) error {
	if r.Attempts == 0 {
		r.Attempts = 1
	}
	_, err := tx.Exec(`UPDATE runs SET started_at = ?, finished_at = ?, status = ?, attempts = ?, retry_at = NULL,
		http_status = ?, duration_ms = ?, output = ?, error = ? WHERE id = ?`, formatTime(r.StartedAt), formatTime(r.FinishedAt),
		r.Status, r.Attempts, nullInt(r.HTTPStatus), r.DurationMs, r.Output, r.Error, r.ID)
	if err != nil {
		return err
	}

	lastRun, err := json.Marshal(r)
	if err != nil {
		return err
	}
	// If the job was deleted while running, this changes nothing.
	failed := r.Status != job.StatusSuccess
	if _, err := tx.Exec(`UPDATE jobs SET running = 0, last_run = ?,
		fail_streak = CASE WHEN ? THEN fail_streak + 1 ELSE 0 END WHERE id = ?`, string(lastRun), failed, jobID); err != nil {
		return err
	}
	// Usage per application, job and hour. Counted here, once per finished
	// run, so it stays right when the run itself is not kept.
	hour := r.FinishedAt.UTC().Truncate(time.Hour)
	if _, err := tx.Exec(`INSERT INTO run_stats (application_id, hour, job_id, runs, failures, retries, total_ms, max_ms)
		SELECT application_id, ?, id, 1, ?, ?, ?, ? FROM jobs WHERE id = ?
		ON CONFLICT (application_id, hour, job_id) DO UPDATE SET
			runs = runs + 1, failures = failures + excluded.failures, retries = retries + excluded.retries,
			total_ms = total_ms + excluded.total_ms, max_ms = max(max_ms, excluded.max_ms)`,
		formatTime(hour), failed, max(r.Attempts-1, 0), r.DurationMs, r.DurationMs, jobID); err != nil {
		return err
	}
	// The job's history setting: drop the run if it is not to be kept.
	if _, err := tx.Exec(`DELETE FROM runs WHERE id = ? AND EXISTS (SELECT 1 FROM jobs WHERE id = ? AND (
		json_extract(spec, '$.history') = 'none' OR (json_extract(spec, '$.history') = 'failures' AND ?)))`,
		r.ID, jobID, !failed); err != nil {
		return err
	}

	// Keep only the newest runs, so the table does not grow forever.
	_, err = tx.Exec(`DELETE FROM runs WHERE job_id = ? AND id NOT IN (
		SELECT id FROM runs WHERE job_id = ? ORDER BY id DESC LIMIT ?)`, jobID, jobID, keepRuns)
	return err
}

// Retry is a run waiting for its next try.
type Retry struct {
	RunID     int64
	JobID     string
	Attempts  int       // tries so far
	StartedAt time.Time // of the first try
}

func (s *SQLite) RetryRun(jobID string, r job.Run) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var retryAt any
	if r.RetryAt != nil {
		retryAt = formatTime(*r.RetryAt)
	}
	r.Status = job.StatusRetrying
	if _, err := tx.Exec(`UPDATE runs SET finished_at = ?, status = ?, attempts = ?, retry_at = ?, http_status = ?,
		duration_ms = ?, output = ?, error = ? WHERE id = ?`, formatTime(r.FinishedAt), r.Status, r.Attempts, retryAt,
		nullInt(r.HTTPStatus), r.DurationMs, r.Output, r.Error, r.ID); err != nil {
		return err
	}
	lastRun, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE jobs SET last_run = ? WHERE id = ?`, string(lastRun), jobID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *SQLite) DueRetries(now time.Time) ([]Retry, error) {
	rows, err := s.db.Query(`SELECT id, job_id, attempts, started_at FROM runs
		WHERE status = 'retrying' AND retry_at <= ? ORDER BY retry_at`, formatTime(now))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []Retry
	for rows.Next() {
		var r Retry
		var started int64
		if err := rows.Scan(&r.RunID, &r.JobID, &r.Attempts, &started); err != nil {
			return nil, err
		}
		r.StartedAt = parseTime(started)
		list = append(list, r)
	}
	return list, rows.Err()
}

func (s *SQLite) ClaimRetry(runID int64) (bool, error) {
	res, err := s.db.Exec(`UPDATE runs SET status = 'running', retry_at = NULL WHERE id = ? AND status = 'retrying'`, runID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (s *SQLite) Cleanup(runsBefore, statsBefore time.Time, batch int) (int64, error) {
	var total int64
	for _, q := range []struct {
		sql    string
		before time.Time
	}{
		{`DELETE FROM runs WHERE id IN (SELECT id FROM runs WHERE started_at < ?
			AND status IN ('success', 'failed') LIMIT ?)`, runsBefore},
		// run_stats has no rowid; its key is (application_id, hour, job_id).
		// This scans the table, once a day: fine at its size (see the plan).
		{`DELETE FROM run_stats WHERE (application_id, hour, job_id) IN (
			SELECT application_id, hour, job_id FROM run_stats WHERE hour < ? LIMIT ?)`, statsBefore},
	} {
		for {
			res, err := s.db.Exec(q.sql, formatTime(q.before), batch)
			if err != nil {
				return total, err
			}
			n, _ := res.RowsAffected()
			total += n
			if n < int64(batch) {
				break
			}
		}
	}
	return total, nil
}

// nullInt stores 0 as NULL.
func nullInt(n int) any {
	if n == 0 {
		return nil
	}
	return n
}

// RecoverInterrupted cleans up after a crash and must be called before the
// scheduler starts. Nothing can be running yet at that point, so runs still
// marked "running" were interrupted: they are marked failed. Jobs still
// marked running are freed so their next run can start.
// It returns the number of interrupted runs.
func (s *SQLite) RecoverInterrupted(now time.Time) (int, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	type interrupted struct {
		jobID string
		run   job.Run
	}
	var list []interrupted
	rows, err := tx.Query(`SELECT id, job_id, started_at FROM runs WHERE status = ?`, job.StatusRunning)
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var it interrupted
		var startedAt int64
		if err := rows.Scan(&it.run.ID, &it.jobID, &startedAt); err != nil {
			rows.Close()
			return 0, err
		}
		it.run.StartedAt = parseTime(startedAt)
		list = append(list, it)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	for _, it := range list {
		it.run.FinishedAt = now
		it.run.Status = job.StatusFailed
		it.run.Error = "interrupted: the scheduler stopped while this job was running"
		if err := finishRun(tx, it.jobID, it.run); err != nil {
			return 0, err
		}
	}
	// A job can be marked running without a run row if the crash came
	// between claiming it and StartRun.
	// Jobs with a run waiting for a retry stay busy: the retry runs after the restart.
	if _, err := tx.Exec(`UPDATE jobs SET running = 0 WHERE running = 1
		AND id NOT IN (SELECT job_id FROM runs WHERE status = 'retrying')`); err != nil {
		return 0, err
	}
	return len(list), tx.Commit()
}

// Runs returns up to limit runs of a job, newest first.
func (s *SQLite) Runs(jobID string, limit int) ([]job.Run, error) {
	if _, err := s.Get(jobID); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(`SELECT id, started_at, finished_at, status, attempts, retry_at, http_status,
		coalesce(duration_ms, 0), output, error FROM runs WHERE job_id = ? ORDER BY id DESC LIMIT ?`, jobID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	runs := []job.Run{}
	for rows.Next() {
		var (
			r          job.Run
			startedAt  int64
			finishedAt sql.NullInt64
			retryAt    sql.NullInt64
			httpStatus sql.NullInt64
		)
		if err := rows.Scan(&r.ID, &startedAt, &finishedAt, &r.Status, &r.Attempts, &retryAt, &httpStatus,
			&r.DurationMs, &r.Output, &r.Error); err != nil {
			return nil, err
		}
		r.StartedAt = parseTime(startedAt)
		if finishedAt.Valid {
			r.FinishedAt = parseTime(finishedAt.Int64)
		}
		r.RetryAt = optTime(retryAt)
		r.HTTPStatus = int(httpStatus.Int64)
		runs = append(runs, r)
	}
	return runs, rows.Err()
}

// insertJob saves a new job; its arguments are jobValues.
const insertJob = `INSERT INTO jobs (id, application_id, code, spec, enabled, running, next_run_at, last_run, created_at)
	VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`

// selectJob reads the columns scanJob expects, with the application's name.
const selectJob = `SELECT id, application_id, (SELECT name FROM applications a WHERE a.id = jobs.application_id),
	code, spec, enabled, running, next_run_at, last_run, created_at, fail_streak FROM jobs`

// updateJob saves every column but id and application_id (a job never
// moves to another application); its arguments are jobValues[2:] and the id.
const updateJob = `UPDATE jobs SET code = ?, spec = ?, enabled = ?, running = ?, next_run_at = ?, last_run = ?, created_at = ?
	WHERE id = ?`

// querier is what *sql.DB and *sql.Tx have in common.
type querier interface {
	QueryRow(query string, args ...any) *sql.Row
}

func getJob(q querier, id string) (job.Job, error) {
	return getJobWhere(q, `id = ?`, id)
}

func getJobByCode(q querier, appID int64, code string) (job.Job, error) {
	return getJobWhere(q, `application_id = ? AND code = ?`, appID, code)
}

// getJobWhere returns the one job matching the condition.
func getJobWhere(q querier, where string, args ...any) (job.Job, error) {
	j, err := scanJob(q.QueryRow(selectJob+` WHERE `+where, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return job.Job{}, ErrNotFound
	}
	return j, err
}

// jobValues returns the column values of j, in insertJob order.
// The Spec is stored as JSON because SQL never needs to look inside it;
// fields the scheduler filters on are real columns.
func jobValues(j job.Job) ([]any, error) {
	spec, err := json.Marshal(j.Spec)
	if err != nil {
		return nil, err
	}
	var nextRunAt, lastRun any // nil is stored as NULL
	if j.NextRunAt != nil {
		nextRunAt = formatTime(*j.NextRunAt)
	}
	if j.LastRun != nil {
		b, err := json.Marshal(j.LastRun)
		if err != nil {
			return nil, err
		}
		lastRun = string(b)
	}
	var code any // "" is stored as NULL, so jobs without a code don't collide
	if j.Code != "" {
		code = j.Code
	}
	appID := j.AppID
	if appID == 0 {
		appID = DefaultAppID
	}
	return []any{j.ID, appID, code, string(spec), j.Enabled, j.Running, nextRunAt, lastRun, formatTime(j.CreatedAt)}, nil
}

// scanJob reads one row of selectJob.
func scanJob(row interface{ Scan(...any) error }) (job.Job, error) {
	var (
		j         job.Job
		spec      string
		createdAt int64
		nextRunAt sql.NullInt64
		lastRun   sql.NullString
		code      sql.NullString
		app       sql.NullString
	)
	// fail_streak is written only by finishRun, never from a Job value.
	if err := row.Scan(&j.ID, &j.AppID, &app, &code, &spec, &j.Enabled, &j.Running, &nextRunAt, &lastRun, &createdAt, &j.FailStreak); err != nil {
		return job.Job{}, err
	}
	if err := json.Unmarshal([]byte(spec), &j.Spec); err != nil {
		return job.Job{}, fmt.Errorf("job %s: read spec: %w", j.ID, err)
	}
	j.Code = code.String
	j.App = app.String
	if nextRunAt.Valid {
		t := parseTime(nextRunAt.Int64)
		j.NextRunAt = &t
	}
	if lastRun.Valid {
		j.LastRun = &job.Run{}
		if err := json.Unmarshal([]byte(lastRun.String), j.LastRun); err != nil {
			return job.Job{}, fmt.Errorf("job %s: read last run: %w", j.ID, err)
		}
	}
	j.CreatedAt = parseTime(createdAt)
	return j, nil
}

// Times are stored as INTEGER Unix milliseconds (UTC): smaller than text,
// compared as numbers in SQL, and the same as BIGINT in PostgreSQL.
// Anything finer than a millisecond is dropped.

func formatTime(t time.Time) int64 {
	return t.UnixMilli()
}

func parseTime(ms int64) time.Time {
	return time.UnixMilli(ms).UTC()
}
