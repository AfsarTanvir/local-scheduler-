package store

import (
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
}

// StatRow is summed usage. Hour is set when grouped by hour, JobID when
// grouped by job.
type StatRow struct {
	App      string     `json:"app"`
	Hour     *time.Time `json:"hour,omitempty"`
	JobID    string     `json:"jobId,omitempty"`
	Runs     int64      `json:"runs"`
	Failures int64      `json:"failures"`
	Retries  int64      `json:"retries"`
	TotalMs  int64      `json:"totalMs"`
	MaxMs    int64      `json:"maxMs"`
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
		group, extra = "a.name", "NULL, ''"
	case "job":
		group, extra = "a.name, s.job_id", "NULL, s.job_id"
	case "hour":
		group, extra = "a.name, s.hour", "s.hour, ''"
	default:
		return nil, fmt.Errorf("unknown grouping %q", f.GroupBy)
	}
	q := `SELECT a.name, ` + extra + `, sum(runs), sum(failures), sum(retries), sum(total_ms), max(max_ms)
		FROM run_stats s JOIN applications a ON a.id = s.application_id`
	if len(where) > 0 {
		q += ` WHERE ` + strings.Join(where, " AND ")
	}
	q += ` GROUP BY ` + group + ` ORDER BY ` + group
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []StatRow{}
	for rows.Next() {
		var r StatRow
		var hour *int64
		if err := rows.Scan(&r.App, &hour, &r.JobID, &r.Runs, &r.Failures, &r.Retries, &r.TotalMs, &r.MaxMs); err != nil {
			return nil, err
		}
		if hour != nil {
			t := parseTime(*hour)
			r.Hour = &t
		}
		list = append(list, r)
	}
	return list, rows.Err()
}
