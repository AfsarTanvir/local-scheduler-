package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/AfsarTanvir/local-scheduler-/internal/job"
	"github.com/AfsarTanvir/local-scheduler-/internal/runner"
	"github.com/AfsarTanvir/local-scheduler-/internal/store"
)

// patchError is a problem with the PATCH body, answered with 400 (or 403).
type patchError struct {
	status int
	code   string
	msg    string
}

func (e *patchError) Error() string { return e.msg }

// patchJob changes some fields of a job and keeps the rest. The body holds
// only the fields to change, with the same names as for POST /jobs:
//
//   - "http" or "shell" replaces the whole target (headers included), so a
//     header can be removed by sending the target without it;
//   - "schedule" makes the job repeating and clears runAt; "runAt" makes it
//     one-time and clears schedule;
//   - "type" with a new target switches between http and shell.
//
// The id, code, application, creation time, run history and pause state are
// kept. The next run moves only when schedule, runAt or timezone changes. A
// run in progress is not interrupted; the change applies from the next run.
func (s *Server) patchJob(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	if len(fields) == 0 {
		writeError(w, http.StatusBadRequest, "invalid_json", "send at least one field to change")
		return
	}
	c := callerOf(r)
	now := time.Now()
	j, err := s.store.Update(r.PathValue("id"), func(j *job.Job) error {
		if !c.admin && j.AppID != c.appID {
			return store.ErrNotFound // another application's job: same answer as a missing one
		}
		spec := j.Spec
		if _, ok := fields["http"]; ok {
			spec.HTTP = nil
		}
		if _, ok := fields["shell"]; ok {
			spec.Shell = nil
		}
		if _, ok := fields["type"]; ok {
			spec.HTTP, spec.Shell = nil, nil // the new type must bring its target
		}
		if _, ok := fields["schedule"]; ok {
			spec.RunAt = nil
		}
		if _, ok := fields["runAt"]; ok {
			spec.Schedule = ""
		}
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&spec); err != nil {
			return &patchError{http.StatusBadRequest, "invalid_json", err.Error()}
		}
		if spec.Type == job.TypeShell && !s.allowShell {
			return &patchError{http.StatusForbidden, "shell_disabled",
				"shell jobs are disabled; start the server with ALLOW_SHELL_JOBS=true to enable them"}
		}
		fresh, err := job.New(spec, now)
		if err != nil {
			return &patchError{http.StatusBadRequest, "invalid_job", err.Error()}
		}
		if fresh.HTTP != nil {
			u, _ := url.Parse(fresh.HTTP.URL)
			if err := runner.CheckURL(u); err != nil {
				return &patchError{http.StatusBadRequest, "target_blocked", err.Error()}
			}
		}
		j.Spec = fresh.Spec
		// Only a change of timing moves the next run. Otherwise a finished
		// one-time job would get its past runAt back and run again.
		_, sched := fields["schedule"]
		_, at := fields["runAt"]
		_, tz := fields["timezone"]
		if sched || at || tz {
			j.NextRunAt = fresh.NextRunAt
		}
		return nil
	})
	var pe *patchError
	switch {
	case errors.As(err, &pe):
		writeError(w, pe.status, pe.code, pe.msg)
	case err != nil:
		writeStoreError(w, err)
	default:
		auditApp(r, j.AppID)
		writeJSON(w, http.StatusOK, j)
	}
}
