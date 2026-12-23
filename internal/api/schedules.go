package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/AfsarTanvir/local-scheduler-/internal/job"
)

// /schedules is a small API in the style of AWS EventBridge Scheduler's
// one-time schedules: "at fireAt, send this JSON body to this URL", known by
// a name the caller picks. Creating a schedule with a name that exists
// replaces it, so rescheduling needs no delete first. Apps that already
// talk to EventBridge this way can use the scheduler for local development
// by pointing at it, without other changes.
//
// Each schedule is an http job whose code is the schedule's name, so it is
// also visible and manageable through /jobs and /codes/{name}.

// scheduleRequest is the body of POST /schedules.
type scheduleRequest struct {
	Name    string            `json:"name"`              // unique; also the job's code
	FireAt  *time.Time        `json:"fireAt"`            // when to call, RFC 3339 with a zone
	URL     string            `json:"url"`               // where to send the request
	Method  string            `json:"method,omitempty"`  // default POST
	Headers map[string]string `json:"headers,omitempty"` // extra request headers
	Body    json.RawMessage   `json:"body,omitempty"`    // JSON sent as the request body
}

func (s *Server) putSchedule(w http.ResponseWriter, r *http.Request) {
	var req scheduleRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if err := job.ValidateCode(req.Name); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_schedule", "name: "+err.Error())
		return
	}
	if req.FireAt == nil {
		writeError(w, http.StatusBadRequest, "invalid_schedule", "fireAt is required")
		return
	}

	target := &job.HTTPTarget{URL: req.URL, Method: req.Method, Headers: map[string]string{}}
	if target.Method == "" {
		target.Method = http.MethodPost
	}
	for k, v := range req.Headers {
		target.Headers[k] = v
	}
	if body := bytes.TrimSpace(req.Body); len(body) > 0 && !bytes.Equal(body, []byte("null")) {
		// A JSON string is sent as its text; anything else as the JSON itself.
		var text string
		if json.Unmarshal(body, &text) == nil {
			target.Body = text
		} else {
			target.Body = string(body)
			if !hasHeader(target.Headers, "Content-Type") {
				target.Headers["Content-Type"] = "application/json"
			}
		}
	}
	if len(target.Headers) == 0 {
		target.Headers = nil
	}

	s.putByCode(w, r, req.Name, job.Spec{
		Name:  req.Name,
		RunAt: req.FireAt,
		Type:  job.TypeHTTP,
		HTTP:  target,
	})
}

func (s *Server) deleteSchedule(w http.ResponseWriter, r *http.Request) {
	name, ok := codeParam(w, r, "name")
	if !ok {
		return
	}
	if err := s.store.DeleteByCode(callerOf(r).appID, name); err != nil {
		writeStoreError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// hasHeader reports whether headers has key, ignoring case as HTTP does.
func hasHeader(headers map[string]string, key string) bool {
	for k := range headers {
		if strings.EqualFold(k, key) {
			return true
		}
	}
	return false
}
