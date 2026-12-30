package api

import (
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/AfsarTanvir/local-scheduler-/internal/job"
	"github.com/AfsarTanvir/local-scheduler-/internal/store"
)

// Read-only views for dashboards. An application key sees only its own
// application; the admin sees all, or one with ?app=name.

// appFilter returns the application to filter on (0: all), or writes the error.
func (s *Server) appFilter(w http.ResponseWriter, r *http.Request) (int64, bool) {
	c := callerOf(r)
	name := r.URL.Query().Get("app")
	if !c.admin {
		if name != "" && name != c.app {
			writeError(w, http.StatusForbidden, "forbidden", "an application key can only see its own application")
			return 0, false
		}
		return c.appID, true
	}
	if name == "" {
		return 0, true
	}
	a, err := s.store.AppByName(name)
	if err != nil {
		writeStoreError(w, err)
		return 0, false
	}
	return a.ID, true
}

// timeRange reads ?from= and ?to= (RFC 3339; from inclusive, to exclusive).
func timeRange(w http.ResponseWriter, r *http.Request) (from, to time.Time, ok bool) {
	for _, p := range []struct {
		name string
		t    *time.Time
	}{{"from", &from}, {"to", &to}} {
		v := r.URL.Query().Get(p.name)
		if v == "" {
			continue
		}
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_time", p.name+" must be an RFC 3339 time, e.g. 2026-10-04T00:00:00Z")
			return from, to, false
		}
		*p.t = t
	}
	if !from.IsZero() && !to.IsZero() && !to.After(from) {
		writeError(w, http.StatusBadRequest, "invalid_time", "to must be after from")
		return from, to, false
	}
	return from, to, true
}

// page reads ?limit= (1 to 500, default 100) and ?before= (an id).
func page(w http.ResponseWriter, r *http.Request) (limit int, before int64, ok bool) {
	limit = 100
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 500 {
			writeError(w, http.StatusBadRequest, "invalid_limit", "limit must be a number from 1 to 500")
			return 0, 0, false
		}
		limit = n
	}
	if v := r.URL.Query().Get("before"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 1 {
			writeError(w, http.StatusBadRequest, "invalid_before", "before must be an id")
			return 0, 0, false
		}
		before = n
	}
	return limit, before, true
}

// stats returns usage: runs, failures, retries and time, summed per
// application (?groupBy=app, default), per job (job) or per hour (hour).
func (s *Server) stats(w http.ResponseWriter, r *http.Request) {
	appID, ok := s.appFilter(w, r)
	if !ok {
		return
	}
	from, to, ok := timeRange(w, r)
	if !ok {
		return
	}
	group := r.URL.Query().Get("groupBy")
	switch group {
	case "", "app", "job", "hour":
	default:
		writeError(w, http.StatusBadRequest, "invalid_group", `groupBy must be "app", "job" or "hour"`)
		return
	}
	sort := r.URL.Query().Get("sort")
	switch sort {
	case "", "runs", "failures", "retries", "totalMs", "maxMs", "avgMs":
	default:
		writeError(w, http.StatusBadRequest, "invalid_sort", "sort must be runs, failures, retries, totalMs, maxMs or avgMs")
		return
	}
	n := 0
	if v := r.URL.Query().Get("limit"); v != "" {
		var err error
		if n, err = strconv.Atoi(v); err != nil || n < 1 || n > 500 {
			writeError(w, http.StatusBadRequest, "invalid_limit", "limit must be a number from 1 to 500")
			return
		}
	}
	rows, err := s.store.Stats(store.StatsFilter{AppID: appID, JobID: r.URL.Query().Get("job"), From: from, To: to,
		GroupBy: group, Sort: sort, Limit: n})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rows)
}

// findRuns returns runs across jobs, newest first: ?status=failed&from=...
// For the next page, pass the last id seen as ?before=.
func (s *Server) findRuns(w http.ResponseWriter, r *http.Request) {
	appID, ok := s.appFilter(w, r)
	if !ok {
		return
	}
	from, to, ok := timeRange(w, r)
	if !ok {
		return
	}
	limit, before, ok := page(w, r)
	if !ok {
		return
	}
	status := job.Status(r.URL.Query().Get("status"))
	switch status {
	case "", job.StatusRunning, job.StatusRetrying, job.StatusSuccess, job.StatusFailed:
	default:
		writeError(w, http.StatusBadRequest, "invalid_status", "status must be running, retrying, success or failed")
		return
	}
	runs, err := s.store.FindRuns(store.RunFilter{AppID: appID, Status: status, From: from, To: to, Before: before, Limit: limit})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, runs)
}

// auditLog returns changes made through the API, newest first.
func (s *Server) auditLog(w http.ResponseWriter, r *http.Request) {
	appID, ok := s.appFilter(w, r)
	if !ok {
		return
	}
	from, to, ok := timeRange(w, r)
	if !ok {
		return
	}
	limit, before, ok := page(w, r)
	if !ok {
		return
	}
	entries, err := s.store.Audit(store.AuditFilter{AppID: appID, From: from, To: to, Before: before, Limit: limit})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, entries)
}

// status returns what is going on now: runs in progress, runs waiting to
// retry, paused jobs and the next jobs due (?next=, 1 to 100, default 10).
func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	appID, ok := s.appFilter(w, r)
	if !ok {
		return
	}
	next := 10
	if v := r.URL.Query().Get("next"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 100 {
			writeError(w, http.StatusBadRequest, "invalid_next", "next must be a number from 1 to 100")
			return
		}
		next = n
	}
	snap, err := s.store.Snapshot(appID, next)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, snap)
}

// clearRuns deletes finished runs: ?app=, ?job= (an id), ?status=success or
// failed, ?before= (RFC 3339). With none of them, all=true is required, so a
// bare DELETE /runs can't wipe everything by mistake. Runs in progress or
// waiting to retry, and usage counts, are kept.
//
// A parameter that is unknown, empty or given twice is refused: ignoring it
// would delete more than was asked for.
func (s *Server) clearRuns(w http.ResponseWriter, r *http.Request) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_parameter", "the query string cannot be read: "+err.Error())
		return
	}
	for name, values := range q {
		if !slices.Contains([]string{"app", "job", "status", "before", "all"}, name) {
			writeError(w, http.StatusBadRequest, "invalid_parameter", fmt.Sprintf("unknown parameter %q; use app, job, status, before or all", name))
			return
		}
		if len(values) != 1 || values[0] == "" {
			writeError(w, http.StatusBadRequest, "invalid_parameter", name+" must be given once, with a value")
			return
		}
	}
	if q.Has("all") && q.Get("all") != "true" {
		writeError(w, http.StatusBadRequest, "invalid_parameter", "all can only be true")
		return
	}
	appID, ok := s.appFilter(w, r)
	if !ok {
		return
	}
	f := store.ClearFilter{AppID: appID, Status: job.Status(q.Get("status"))}
	switch f.Status {
	case "", job.StatusSuccess, job.StatusFailed:
	default:
		writeError(w, http.StatusBadRequest, "invalid_status", "status must be success or failed")
		return
	}
	if id := q.Get("job"); id != "" {
		j, err := s.store.Get(id)
		if err == nil && !callerOf(r).admin && j.AppID != callerOf(r).appID {
			err = store.ErrNotFound
		}
		if err != nil {
			writeStoreError(w, err)
			return
		}
		f.JobID = id
		auditApp(r, j.AppID)
	}
	if v := q.Get("before"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_time", "before must be an RFC 3339 time, e.g. 2026-10-04T00:00:00Z")
			return
		}
		f.Before = t
	}
	if q.Get("app") == "" && f.JobID == "" && f.Status == "" && f.Before.IsZero() && q.Get("all") != "true" {
		writeError(w, http.StatusBadRequest, "filter_required", "give app, job, status or before, or all=true to clear every finished run")
		return
	}
	if appID != 0 {
		auditApp(r, appID)
	}
	auditTarget(r, "/runs?"+q.Encode())
	n, err := s.store.ClearRuns(f)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]int64{"deleted": n})
}
