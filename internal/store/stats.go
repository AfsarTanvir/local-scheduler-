package store

import (
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// StatsFilter picks usage rows. Zero values mean "any".
type StatsFilter struct {
	AppID    int64
	JobID    string
	From, To time.Time // From inclusive, To exclusive; compared to the hour
	// GroupBy is "app" (one row per application), "job" (per application
	// and job) or "hour" (per application and hour).
	GroupBy string
	// Sort orders rows biggest first by runs, failures, retries, totalMs,
	// maxMs or avgMs; empty keeps the grouping order. Limit (0: all) keeps
	// only the first rows, for "top 10" questions.
	Sort  string
	Limit int
}

// statSorts maps a Sort value to its SQL. avgMs is total time per run.
var statSorts = map[string]string{
	"runs": "sum(runs)", "failures": "sum(failures)", "retries": "sum(retries)",
	"totalMs": "sum(total_ms)", "maxMs": "max(max_ms)", "avgMs": "sum(total_ms) / max(sum(runs), 1)",
}

// StatRow is summed usage. Hour is set when grouped by hour, JobID when
// grouped by job.
type StatRow struct {
	App      string     `json:"app"`
	Hour     *time.Time `json:"hour,omitempty"`
	JobID    string     `json:"jobId,omitempty"`
	JobName  string     `json:"jobName,omitempty"` // empty when the job was deleted
	Runs     int64      `json:"runs"`
	Failures int64      `json:"failures"`
	Retries  int64      `json:"retries"`
	TotalMs  int64      `json:"totalMs"`
	MaxMs    int64      `json:"maxMs"`
	AvgMs    int64      `json:"avgMs"`
}

// Stats sums run_stats. Filtering by application and hour range uses the
// primary key (application_id, hour, job_id).
func (s *SQLite) Stats(f StatsFilter) ([]StatRow, error) {
	var where []string
	var args []any
	if f.AppID != 0 {
		where, args = append(where, "s.application_id = ?"), append(args, f.AppID)
	}
	if f.JobID != "" {
		where, args = append(where, "s.job_id = ?"), append(args, f.JobID)
	}
	if !f.From.IsZero() {
		where, args = append(where, "s.hour >= ?"), append(args, formatTime(f.From.UTC().Truncate(time.Hour)))
	}
	if !f.To.IsZero() {
		where, args = append(where, "s.hour < ?"), append(args, formatTime(f.To))
	}
	var group, extra string
	switch f.GroupBy {
	case "", "app":
		group, extra = "a.name", "NULL, '', ''"
	case "job":
		group, extra = "a.name, s.job_id", "NULL, s.job_id, coalesce(json_extract(j.spec, '$.name'), '')"
	case "hour":
		group, extra = "a.name, s.hour", "s.hour, '', ''"
	default:
		return nil, fmt.Errorf("unknown grouping %q", f.GroupBy)
	}
	order := group
	if f.Sort != "" {
		expr, ok := statSorts[f.Sort]
		if !ok {
			return nil, fmt.Errorf("unknown sort %q", f.Sort)
		}
		order = expr + " DESC, " + group
	}
	q := `SELECT a.name, ` + extra + `, sum(runs), sum(failures), sum(retries), sum(total_ms), max(max_ms)
		FROM run_stats s JOIN applications a ON a.id = s.application_id`
	if f.GroupBy == "job" {
		q += ` LEFT JOIN jobs j ON j.id = s.job_id`
	}
	if len(where) > 0 {
		q += ` WHERE ` + strings.Join(where, " AND ")
	}
	q += ` GROUP BY ` + group + ` ORDER BY ` + order
	if f.Limit > 0 {
		q += ` LIMIT ?`
		args = append(args, f.Limit)
	}
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []StatRow{}
	for rows.Next() {
		var r StatRow
		var hour *int64
		if err := rows.Scan(&r.App, &hour, &r.JobID, &r.JobName, &r.Runs, &r.Failures, &r.Retries, &r.TotalMs, &r.MaxMs); err != nil {
			return nil, err
		}
		if r.Runs > 0 {
			r.AvgMs = r.TotalMs / r.Runs
		}
		if hour != nil {
			t := parseTime(*hour)
			r.Hour = &t
		}
		list = append(list, r)
	}
	return list, rows.Err()
}

// Snapshot is what is going on right now.
type Snapshot struct {
	Jobs   int64 `json:"jobs"`
	Paused int64 `json:"paused"`
	// Runs in progress and runs waiting for their next try: how many, and
	// the oldest snapshotListMax of each.
	RunningCount  int64     `json:"runningCount"`
	RetryingCount int64     `json:"retryingCount"`
	Running       []NowRun  `json:"running"`
	Retrying      []NowRun  `json:"retrying"`
	Next          []NextJob `json:"next"` // the next jobs due, soonest first
}

// snapshotListMax caps Snapshot's lists of runs, which also go to the AI
// assistant: after a crash or under load there can be thousands.
const snapshotListMax = 50

// NowRun is a run in progress or waiting to retry.
type NowRun struct {
	RunID     int64      `json:"runId"`
	JobID     string     `json:"jobId"`
	JobName   string     `json:"jobName"`
	App       string     `json:"app"`
	StartedAt time.Time  `json:"startedAt"`
	Attempts  int        `json:"attempts"`
	RetryAt   *time.Time `json:"retryAt,omitempty"`
}

// NextJob is an enabled job and when it runs next.
type NextJob struct {
	JobID     string    `json:"jobId"`
	JobName   string    `json:"jobName"`
	App       string    `json:"app"`
	NextRunAt time.Time `json:"nextRunAt"`
}

// Snapshot returns the current state of one application (appID) or all (0).
// next is how many upcoming jobs to list.
func (s *SQLite) Snapshot(appID int64, next int) (Snapshot, error) {
	var snap Snapshot
	appCond, args := "", []any{}
	if appID != 0 {
		appCond, args = " AND j.application_id = ?", []any{appID}
	}
	if err := s.db.QueryRow(`SELECT count(*), coalesce(sum(enabled = 0), 0) FROM jobs j WHERE 1`+appCond, args...).
		Scan(&snap.Jobs, &snap.Paused); err != nil {
		return snap, err
	}
	snap.Running, snap.Retrying, snap.Next = []NowRun{}, []NowRun{}, []NextJob{}
	for _, st := range []struct {
		status string
		count  *int64
		list   *[]NowRun
	}{{"running", &snap.RunningCount, &snap.Running}, {"retrying", &snap.RetryingCount, &snap.Retrying}} {
		from := ` FROM runs r JOIN jobs j ON j.id = r.job_id JOIN applications a ON a.id = j.application_id
			WHERE r.status = ?` + appCond
		qargs := append([]any{st.status}, args...)
		if err := s.db.QueryRow(`SELECT count(*)`+from, qargs...).Scan(st.count); err != nil {
			return snap, err
		}
		rows, err := s.db.Query(`SELECT r.id, j.id, json_extract(j.spec, '$.name'), a.name, r.started_at, r.attempts, r.retry_at`+
			from+` ORDER BY r.id LIMIT ?`, append(qargs, snapshotListMax)...)
		if err != nil {
			return snap, err
		}
		for rows.Next() {
			var n NowRun
			var started int64
			var retryAt sql.NullInt64
			if err := rows.Scan(&n.RunID, &n.JobID, &n.JobName, &n.App, &started, &n.Attempts, &retryAt); err != nil {
				rows.Close()
				return snap, err
			}
			n.StartedAt, n.RetryAt = parseTime(started), optTime(retryAt)
			*st.list = append(*st.list, n)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return snap, err
		}
	}
	rows, err := s.db.Query(`SELECT j.id, json_extract(j.spec, '$.name'), a.name, j.next_run_at
		FROM jobs j JOIN applications a ON a.id = j.application_id
		WHERE j.enabled = 1 AND j.next_run_at IS NOT NULL`+appCond+` ORDER BY j.next_run_at LIMIT ?`, append(args, next)...)
	if err != nil {
		return snap, err
	}
	defer rows.Close()
	for rows.Next() {
		var n NextJob
		var at int64
		if err := rows.Scan(&n.JobID, &n.JobName, &n.App, &at); err != nil {
			return snap, err
		}
		n.NextRunAt = parseTime(at)
		snap.Next = append(snap.Next, n)
	}
	return snap, rows.Err()
}
