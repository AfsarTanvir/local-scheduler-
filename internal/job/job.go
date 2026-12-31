// Package job defines what a job is: what to run, when to run it,
// and the state the scheduler keeps about it.
package job

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
)

// Type says how a job is executed.
type Type string

const (
	TypeHTTP  Type = "http"  // send an HTTP request
	TypeShell Type = "shell" // run a shell command
)

const (
	DefaultTimeoutSeconds = 30
	MaxTimeoutSeconds     = 3600
	DefaultRetries        = 3
	MaxRetries            = 10
)

// HTTPTarget is the request an http job sends.
type HTTPTarget struct {
	URL     string            `json:"url"`
	Method  string            `json:"method,omitempty"` // default GET
	Headers map[string]string `json:"headers,omitempty"`
	Body    string            `json:"body,omitempty"`
}

// ShellTarget is the command a shell job runs.
type ShellTarget struct {
	Command string `json:"command"`
}

// Spec is what the user sends to create a job.
// A job has either Schedule (repeats) or RunAt (runs once), never both.
type Spec struct {
	Name           string       `json:"name"`
	Schedule       string       `json:"schedule,omitempty"` // cron expression, e.g. "0 2 * * *"
	RunAt          *time.Time   `json:"runAt,omitempty"`    // one-time run, e.g. "2026-10-04T02:00:00Z"
	Timezone       string       `json:"timezone,omitempty"` // IANA name used with Schedule, default UTC
	Type           Type         `json:"type"`
	HTTP           *HTTPTarget  `json:"http,omitempty"`
	Shell          *ShellTarget `json:"shell,omitempty"`
	TimeoutSeconds int          `json:"timeoutSeconds,omitempty"` // default 30
	// Retries is how many more times a failed run is tried, 0 to 10.
	// nil means DefaultRetries (also for jobs saved before retries existed).
	Retries *int `json:"retries,omitempty"`
	// History says which runs are kept in the run history: "all" (default),
	// "failures" or "none". Jobs that run every second can use "failures"
	// or "none"; their last run, fail streak and hourly stats are kept anyway.
	History History `json:"history,omitempty"`
	// StoreOutput keeps the first 4 KB of each run's response or command
	// output. Default true; set false when responses may hold data that
	// should not sit in the scheduler's database.
	StoreOutput *bool `json:"storeOutput,omitempty"`
}

// History is which runs a job keeps in its run history.
type History string

const (
	HistoryAll      History = "all"
	HistoryFailures History = "failures"
	HistoryNone     History = "none"
)

// Status is the outcome of one run.
type Status string

const (
	StatusRunning  Status = "running"  // only seen in run history, while in progress
	StatusRetrying Status = "retrying" // failed, another attempt is planned at RetryAt
	StatusSuccess  Status = "success"
	StatusFailed   Status = "failed"
)

// Run is the result of executing a job once.
type Run struct {
	ID         int64      `json:"id,omitempty"`
	StartedAt  time.Time  `json:"startedAt"`
	FinishedAt time.Time  `json:"finishedAt,omitzero"` // empty while running
	Status     Status     `json:"status"`
	Attempts   int        `json:"attempts,omitempty"`   // tries so far, 1 for the first
	RetryAt    *time.Time `json:"retryAt,omitempty"`    // next try, while status is retrying
	HTTPStatus int        `json:"httpStatus,omitempty"` // response status of the last try of an http job
	DurationMs int64      `json:"durationMs"`           // of the last try
	Output     string     `json:"output,omitempty"`
	Error      string     `json:"error,omitempty"`
	NoRetry    bool       `json:"-"` // failed in a way that trying again cannot help
}

// Job is a Spec plus the state the scheduler manages.
type Job struct {
	ID string `json:"id"`
	// Code is the caller's own name for the job, e.g. "invoice:42". Optional
	// and unique. Lets a caller find, replace or delete its job without
	// keeping the id the scheduler made up.
	Code string `json:"code,omitempty"`
	// App is the name of the application that owns the job. Jobs of one
	// application are invisible to the keys of another. AppID is its row id.
	App   string `json:"app"`
	AppID int64  `json:"-"`
	Spec
	Enabled   bool       `json:"enabled"`             // false while paused
	Running   bool       `json:"running"`             // true while a run is in progress
	NextRunAt *time.Time `json:"nextRunAt,omitempty"` // nil when nothing is left to run
	// FailStreak is how many runs in a row failed; 0 after a success.
	FailStreak int       `json:"failStreak"`
	LastRun    *Run      `json:"lastRun,omitempty"`
	CreatedAt  time.Time `json:"createdAt"`
}

// New validates spec, fills in defaults and returns a new, enabled job.
func New(spec Spec, now time.Time) (Job, error) {
	if err := spec.Validate(); err != nil {
		return Job{}, err
	}
	spec = spec.withDefaults()
	return Job{
		ID:        newID(),
		Spec:      spec,
		Enabled:   true,
		NextRunAt: spec.FirstRun(now),
		CreatedAt: now.UTC().Truncate(time.Millisecond), // stored to the millisecond
	}, nil
}

// Validate returns the first problem found in s, or nil.
func (s Spec) Validate() error {
	if strings.TrimSpace(s.Name) == "" {
		return errors.New("name is required")
	}

	switch {
	case s.Schedule == "" && s.RunAt == nil:
		return errors.New("either schedule or runAt is required")
	case s.Schedule != "" && s.RunAt != nil:
		return errors.New("use schedule or runAt, not both")
	case s.Schedule != "":
		sched, err := cron.ParseStandard(s.Schedule)
		if err != nil {
			return fmt.Errorf("invalid schedule: %w", err)
		}
		if sched.Next(time.Now()).IsZero() {
			return errors.New("schedule never runs")
		}
	}

	if _, err := time.LoadLocation(s.Timezone); err != nil { // "" means UTC
		return fmt.Errorf("invalid timezone: %w", err)
	}

	switch s.Type {
	case TypeHTTP:
		if s.HTTP == nil {
			return errors.New(`an http job needs an "http" object`)
		}
		u, err := url.Parse(s.HTTP.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return errors.New("http.url must be a full http:// or https:// URL")
		}
		switch strings.ToUpper(s.HTTP.Method) {
		case "", "GET", "POST", "PUT", "PATCH", "DELETE", "HEAD":
		default:
			return fmt.Errorf("unsupported http.method %q", s.HTTP.Method)
		}
	case TypeShell:
		if s.Shell == nil || strings.TrimSpace(s.Shell.Command) == "" {
			return errors.New("shell.command is required")
		}
	default:
		return errors.New(`type must be "http" or "shell"`)
	}

	switch s.History {
	case "", HistoryAll, HistoryFailures, HistoryNone:
	default:
		return errors.New(`history must be "all", "failures" or "none"`)
	}
	if s.Retries != nil && (*s.Retries < 0 || *s.Retries > MaxRetries) {
		return fmt.Errorf("retries must be between 0 and %d", MaxRetries)
	}
	if s.TimeoutSeconds < 0 || s.TimeoutSeconds > MaxTimeoutSeconds {
		return fmt.Errorf("timeoutSeconds must be between 0 and %d", MaxTimeoutSeconds)
	}
	return nil
}

// withDefaults returns a copy of s with empty optional fields filled in,
// so API responses show the values that are really used.
func (s Spec) withDefaults() Spec {
	if s.Timezone == "" {
		s.Timezone = "UTC"
	}
	if s.TimeoutSeconds == 0 {
		s.TimeoutSeconds = DefaultTimeoutSeconds
	}
	if s.Retries == nil {
		n := DefaultRetries
		s.Retries = &n
	}
	if s.History == "" {
		s.History = HistoryAll
	}
	if s.StoreOutput == nil {
		yes := true
		s.StoreOutput = &yes
	}
	if s.RunAt != nil {
		// Times are stored to the millisecond; drop the rest now, so the
		// job looks the same before and after it is saved.
		t := s.RunAt.Truncate(time.Millisecond)
		s.RunAt = &t
	}
	if s.HTTP != nil {
		h := *s.HTTP // copy, so the caller's value is not changed
		h.Method = strings.ToUpper(h.Method)
		if h.Method == "" {
			h.Method = "GET"
		}
		s.HTTP = &h
	}
	return s
}

// MaxCodeLength is the longest code a job may have.
const MaxCodeLength = 128

// ValidateCode checks a job code: 1 to MaxCodeLength letters, digits and
// . _ - : characters. The same set works in URLs without escaping, and
// covers names like AWS EventBridge schedule names.
func ValidateCode(code string) error {
	if code == "" || len(code) > MaxCodeLength {
		return fmt.Errorf("code must be 1 to %d characters", MaxCodeLength)
	}
	for _, c := range code {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '.', c == '_', c == '-', c == ':':
		default:
			return fmt.Errorf("code may only contain letters, digits and . _ - : (found %q)", c)
		}
	}
	return nil
}

// KeepsOutput reports whether run output is saved (default true).
func (s Spec) KeepsOutput() bool {
	return s.StoreOutput == nil || *s.StoreOutput
}

// MaxAttempts is how many times one run is tried in all: the first try plus the retries.
func (s Spec) MaxAttempts() int {
	if s.Retries == nil {
		return 1 + DefaultRetries
	}
	return 1 + *s.Retries
}

// RetryDelay is how long to wait before try number attempt+1, after
// attempt tries failed: 10 s, 1 min, then 5 min each.
func RetryDelay(attempt int) time.Duration {
	switch attempt {
	case 1:
		return 10 * time.Second
	case 2:
		return time.Minute
	default:
		return 5 * time.Minute
	}
}

// Retryable reports whether a failed try is worth repeating. A 4xx answer
// means the request itself is wrong and will fail again the same way, so it
// is not retried, except 408 (timeout), 425 (too early) and 429 (too many requests).
func (r Run) Retryable() bool {
	if r.NoRetry {
		return false
	}
	if r.HTTPStatus >= 400 && r.HTTPStatus < 500 {
		return r.HTTPStatus == 408 || r.HTTPStatus == 425 || r.HTTPStatus == 429
	}
	return true
}

// IsOneTime reports whether the job runs only once (RunAt instead of Schedule).
func (s Spec) IsOneTime() bool {
	return s.RunAt != nil
}

// Timeout is the longest one run may take.
func (s Spec) Timeout() time.Duration {
	return time.Duration(s.TimeoutSeconds) * time.Second
}

// FirstRun returns when a new job should run for the first time.
func (s Spec) FirstRun(now time.Time) *time.Time {
	if s.IsOneTime() {
		t := s.RunAt.UTC()
		return &t
	}
	return s.nextAfter(now)
}

// NextRun returns when the job should run again after a run started at now.
// One-time jobs return nil: they are finished after one run.
func (s Spec) NextRun(now time.Time) *time.Time {
	if s.IsOneTime() {
		return nil
	}
	return s.nextAfter(now)
}

// nextAfter returns the next time the cron schedule fires after t, in UTC,
// or nil if it never fires again.
func (s Spec) nextAfter(t time.Time) *time.Time {
	sched, err := cron.ParseStandard(s.Schedule)
	if err != nil {
		return nil // not reachable for a validated spec
	}
	loc, err := time.LoadLocation(s.Timezone)
	if err != nil {
		loc = time.UTC
	}
	// Cron fields like "2 AM" are read in the job's timezone.
	next := sched.Next(t.In(loc))
	if next.IsZero() {
		return nil
	}
	next = next.UTC()
	return &next
}

// PreviewRuns returns the next n run times (UTC) of a cron schedule in a
// timezone, after now, checked the same way as a job's schedule. It is for
// showing people when a schedule will run before they save it.
func PreviewRuns(schedule, timezone string, now time.Time, n int) ([]time.Time, error) {
	sched, err := cron.ParseStandard(schedule)
	if err != nil {
		return nil, fmt.Errorf("invalid schedule: %w", err)
	}
	loc, err := time.LoadLocation(timezone) // "" means UTC
	if err != nil {
		return nil, fmt.Errorf("invalid timezone: %w", err)
	}
	var runs []time.Time
	t := now.In(loc)
	for range n {
		if t = sched.Next(t); t.IsZero() {
			break
		}
		runs = append(runs, t.UTC())
	}
	if len(runs) == 0 {
		return nil, errors.New("schedule never runs")
	}
	return runs, nil
}

// newID returns a random 16-character hex ID.
func newID() string {
	b := make([]byte, 8)
	rand.Read(b) // never fails since Go 1.24
	return hex.EncodeToString(b)
}
