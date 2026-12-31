package store

import (
	"database/sql"
	"strings"
	"time"

	"github.com/AfsarTanvir/local-scheduler-/internal/job"
)

// RunFilter picks runs across jobs, newest first. Zero values mean "any".
type RunFilter struct {
	AppID    int64
	Status   job.Status
	From, To time.Time // on started_at; From inclusive, To exclusive
	Before   int64     // only runs with a smaller id: the next page after the last id seen
	Limit    int
}

// RunEntry is a run with the job it belongs to.
type RunEntry struct {
	job.Run
	JobID   string `json:"jobId"`
	JobName string `json:"jobName"`
	Code    string `json:"code,omitempty"`
	App     string `json:"app"`
}

// AuditEntry is one change made through the API.
type AuditEntry struct {
	ID     int64     `json:"id"`
	At     time.Time `json:"at"`
	App    string    `json:"app,omitempty"`
	AppID  int64     `json:"-"`
	KeyID  int64     `json:"-"`
	Actor  string    `json:"actor"`
	Action string    `json:"action"`
	Target string    `json:"target"`
	Status int       `json:"status"`
}

// AuditFilter picks audit entries, newest first.
type AuditFilter struct {
	AppID    int64
	From, To time.Time
	Before   int64
	Limit    int
}

// History is the cross-job view used by dashboards.
type History interface {
	// FindRuns returns runs across jobs; never nil.
	FindRuns(f RunFilter) ([]RunEntry, error)
	// AddAudit records a change.
	AddAudit(e AuditEntry) error
	// Audit returns audit entries; never nil.
	Audit(f AuditFilter) ([]AuditEntry, error)
}

// where builds "WHERE a AND b" from the parts that are set.
type where struct {
	parts []string
	args  []any
}

func (w *where) add(cond string, arg any) {
	w.parts = append(w.parts, cond)
	w.args = append(w.args, arg)
}

func (w *where) String() string {
	if len(w.parts) == 0 {
		return ""
	}
	return " WHERE " + strings.Join(w.parts, " AND ")
}

func limit(n int) int {
	if n < 1 || n > 500 {
		return 100
	}
	return n
}

func (s *SQLite) FindRuns(f RunFilter) ([]RunEntry, error) {
	var w where
	if f.AppID != 0 {
		w.add("j.application_id = ?", f.AppID)
	}
	if f.Status != "" {
		w.add("r.status = ?", f.Status)
	}
	if !f.From.IsZero() {
		w.add("r.started_at >= ?", formatTime(f.From))
	}
	if !f.To.IsZero() {
		w.add("r.started_at < ?", formatTime(f.To))
	}
	if f.Before != 0 {
		w.add("r.id < ?", f.Before)
	}
	rows, err := s.db.Query(`SELECT r.id, r.started_at, r.finished_at, r.status, r.attempts, r.retry_at, r.http_status,
		coalesce(r.duration_ms, 0), r.output, r.error, j.id, json_extract(j.spec, '$.name'), coalesce(j.code, ''), a.name
		FROM runs r JOIN jobs j ON j.id = r.job_id JOIN applications a ON a.id = j.application_id`+
		w.String()+` ORDER BY r.id DESC LIMIT ?`, append(w.args, limit(f.Limit))...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []RunEntry{}
	for rows.Next() {
		var e RunEntry
		var started int64
		var finished, retryAt, httpStatus sql.NullInt64
		if err := rows.Scan(&e.ID, &started, &finished, &e.Status, &e.Attempts, &retryAt, &httpStatus,
			&e.DurationMs, &e.Output, &e.Error, &e.JobID, &e.JobName, &e.Code, &e.App); err != nil {
			return nil, err
		}
		e.StartedAt = parseTime(started)
		if finished.Valid {
			e.FinishedAt = parseTime(finished.Int64)
		}
		e.RetryAt = optTime(retryAt)
		e.HTTPStatus = int(httpStatus.Int64)
		list = append(list, e)
	}
	return list, rows.Err()
}

func (s *SQLite) AddAudit(e AuditEntry) error {
	_, err := s.db.Exec(`INSERT INTO audit_log (at, application_id, key_id, actor, action, target, status)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, formatTime(e.At), nullInt64(e.AppID), nullInt64(e.KeyID),
		e.Actor, e.Action, e.Target, e.Status)
	return err
}

func nullInt64(n int64) any {
	if n == 0 {
		return nil
	}
	return n
}

func (s *SQLite) Audit(f AuditFilter) ([]AuditEntry, error) {
	var w where
	if f.AppID != 0 {
		w.add("l.application_id = ?", f.AppID)
	}
	if !f.From.IsZero() {
		w.add("l.at >= ?", formatTime(f.From))
	}
	if !f.To.IsZero() {
		w.add("l.at < ?", formatTime(f.To))
	}
	if f.Before != 0 {
		w.add("l.id < ?", f.Before)
	}
	rows, err := s.db.Query(`SELECT l.id, l.at, coalesce(a.name, ''), l.actor, l.action, l.target, l.status
		FROM audit_log l LEFT JOIN applications a ON a.id = l.application_id`+
		w.String()+` ORDER BY l.id DESC LIMIT ?`, append(w.args, limit(f.Limit))...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []AuditEntry{}
	for rows.Next() {
		var e AuditEntry
		var at int64
		if err := rows.Scan(&e.ID, &at, &e.App, &e.Actor, &e.Action, &e.Target, &e.Status); err != nil {
			return nil, err
		}
		e.At = parseTime(at)
		list = append(list, e)
	}
	return list, rows.Err()
}

// ClearFilter picks finished runs to delete. Zero values mean "any". Runs in
// progress or waiting to retry are never deleted. Usage counts (run_stats)
// are kept.
type ClearFilter struct {
	AppID  int64
	JobID  string
	Status job.Status // success or failed; empty for both
	Before time.Time  // started before; zero for all
}

// ClearRuns deletes the runs f picks, in batches so other writers are not
// held up, and returns how many.
func (s *SQLite) ClearRuns(f ClearFilter) (int64, error) {
	w := where{parts: []string{"r.status IN ('success', 'failed')"}}
	if f.AppID != 0 {
		w.add("j.application_id = ?", f.AppID)
	}
	if f.JobID != "" {
		w.add("r.job_id = ?", f.JobID)
	}
	if f.Status != "" {
		w.add("r.status = ?", f.Status)
	}
	if !f.Before.IsZero() {
		w.add("r.started_at < ?", formatTime(f.Before))
	}
	q := `DELETE FROM runs WHERE id IN (SELECT r.id FROM runs r JOIN jobs j ON j.id = r.job_id` + w.String() + ` LIMIT 1000)`
	var total int64
	for {
		res, err := s.db.Exec(q, w.args...)
		if err != nil {
			return total, err
		}
		n, _ := res.RowsAffected()
		total += n
		if n < 1000 {
			return total, nil
		}
	}
}
