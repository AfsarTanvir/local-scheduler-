package api

import (
	"net/http"
	"time"

	"github.com/AfsarTanvir/local-scheduler-/internal/job"
)

// Routes that use the caller's own code instead of the id. A caller that
// names its jobs (e.g. "invoice:42") never has to store the id the
// scheduler made up.

// codeParam returns the {code} or {name} path value, or writes 400 if it is not a valid code.
func codeParam(w http.ResponseWriter, r *http.Request, name string) (string, bool) {
	code := r.PathValue(name)
	if err := job.ValidateCode(code); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_code", err.Error())
		return "", false
	}
	return code, true
}

func (s *Server) getJobByCode(w http.ResponseWriter, r *http.Request) {
	code, ok := codeParam(w, r, "code")
	if !ok {
		return
	}
	j, err := s.store.GetByCode(callerOf(r).appID, code)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, j)
}

// putJobByCode creates the job with this code, or replaces it. The body is
// the same as for POST /jobs. Calling it twice with the same body changes
// nothing the second time, so a caller can always "make sure the job looks
// like this". Answers 201 when it created the job and 200 when it replaced one.
func (s *Server) putJobByCode(w http.ResponseWriter, r *http.Request) {
	code, ok := codeParam(w, r, "code")
	if !ok {
		return
	}
	var spec job.Spec
	if !decodeJSON(w, r, &spec) {
		return
	}
	s.putByCode(w, r, code, spec)
}

// putByCode saves spec as the job with this code and writes the response.
//
// A replaced job keeps its id, creation time, run history and last run, and
// a run in progress is not interrupted. It is enabled again, and its next
// run is computed from the new spec, as for a new job.
func (s *Server) putByCode(w http.ResponseWriter, r *http.Request, code string, spec job.Spec) {
	now := time.Now()
	fresh, ok := s.newJob(w, spec, now)
	if !ok {
		return
	}
	j, created, err := s.store.PutByCode(callerOf(r).appID, code, func(current *job.Job) (job.Job, error) {
		if current != nil {
			fresh.CreatedAt = current.CreatedAt
			fresh.Running = current.Running
			fresh.LastRun = current.LastRun
		}
		return fresh, nil
	})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	w.Header().Set("Location", "/jobs/"+j.ID)
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, j)
}

func (s *Server) deleteJobByCode(w http.ResponseWriter, r *http.Request) {
	code, ok := codeParam(w, r, "code")
	if !ok {
		return
	}
	if err := s.store.DeleteByCode(callerOf(r).appID, code); err != nil {
		writeStoreError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
