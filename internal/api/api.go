// Package api is the HTTP + JSON interface of the scheduler. Anything
// that can send an HTTP request (curl, Python, Node, Java, .NET, PHP, ...)
// can create and manage jobs through it.
package api

import (
	_ "embed"
	"encoding/json"
	"github.com/AfsarTanvir/local-scheduler-/internal/ai"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/AfsarTanvir/local-scheduler-/internal/job"
	"github.com/AfsarTanvir/local-scheduler-/internal/runner"
	"github.com/AfsarTanvir/local-scheduler-/internal/scheduler"
	"github.com/AfsarTanvir/local-scheduler-/internal/store"
	"github.com/AfsarTanvir/local-scheduler-/internal/ui"
)

// openAPISpec describes the whole API. It is compiled into the binary.
//
//go:embed openapi.yaml
var openAPISpec []byte

// maxBodyBytes limits the size of a request body.
const maxBodyBytes = 1 << 20 // 1 MB

type Server struct {
	store      store.Store
	sched      *scheduler.Scheduler
	allowShell bool   // shell jobs run commands on this machine, so they are opt-in
	apiKey     string // the admin key; when set, every route except /health and /openapi.yaml needs a key

	// LocalDev lets requests without a key in as the admin even when apiKey
	// is set, for apps that call a local scheduler without one. A request
	// that sends a key must still send a valid one.
	LocalDev bool

	limiter      *limiter
	loginLimiter *limiter
	aiLimiter    *limiter // questions to the assistant, per caller
	tokens       proposalTokens

	// SecureCookies marks the session cookie Secure even without TLS here,
	// for servers behind a proxy that does TLS.
	SecureCookies bool

	// AI is the assistant's model provider with the server's own key; nil
	// when there is none. Dashboard users and application keys may use it
	// only with ShareAI.
	AI      ai.Provider
	ShareAI bool
	// UserAI lets dashboard users save their own AI key; nil when off.
	UserAI *UserAI
}

// SetRateLimit allows each key (or address, without a key) perMinute
// requests a minute. 0 turns the limit off. Call it before Handler.
func (s *Server) SetRateLimit(perMinute int) {
	s.limiter = newLimiter(perMinute)
}

// New returns the API. An empty apiKey leaves the API open, which is fine
// when only this machine can reach it.
func New(st store.Store, sched *scheduler.Scheduler, allowShell bool, apiKey string) *Server {
	return &Server{store: st, sched: sched, allowShell: allowShell, apiKey: apiKey, loginLimiter: newLimiter(loginsPerMinute), aiLimiter: newLimiter(assistantPerMin)}
}

// Handler returns all routes. Method and {id} patterns need Go 1.22+.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	// Public: health checks (Docker, load balancers) and the API description.
	mux.HandleFunc("GET /health", s.health)
	mux.HandleFunc("GET /openapi.yaml", s.openAPI)
	// The dashboard. It logs in with POST /login and then uses this API.
	mux.Handle("GET /ui/", ui.Handler())
	mux.Handle("GET /{$}", http.RedirectHandler("/ui/", http.StatusFound))

	mux.HandleFunc("POST /jobs", s.requireKey(s.createJob))
	mux.HandleFunc("GET /jobs", s.requireKey(s.listJobs))
	mux.HandleFunc("GET /jobs/{id}", s.requireKey(s.getJob))
	mux.HandleFunc("GET /jobs/{id}/runs", s.requireKey(s.listRuns))
	mux.HandleFunc("DELETE /jobs/{id}", s.requireKey(s.deleteJob))
	mux.HandleFunc("PATCH /jobs/{id}", s.requireKey(s.patchJob))
	mux.HandleFunc("GET /schedule-preview", s.requireKey(s.schedulePreview))
	mux.HandleFunc("POST /jobs/{id}/run", s.requireKey(s.runJob))
	mux.HandleFunc("POST /jobs/{id}/pause", s.requireKey(s.pauseJob))
	mux.HandleFunc("POST /jobs/{id}/resume", s.requireKey(s.resumeJob))

	// By the caller's own code instead of the id.
	mux.HandleFunc("GET /codes/{code}", s.requireKey(s.getJobByCode))
	mux.HandleFunc("PUT /codes/{code}", s.requireKey(s.putJobByCode))
	mux.HandleFunc("DELETE /codes/{code}", s.requireKey(s.deleteJobByCode))

	// One-time HTTP callbacks named like AWS EventBridge schedules; see schedules.go.
	mux.HandleFunc("POST /schedules", s.requireKey(s.putSchedule))
	mux.HandleFunc("DELETE /schedules/{name}", s.requireKey(s.deleteSchedule))

	// Applications and their keys: admin only.
	admin := func(h http.HandlerFunc) http.HandlerFunc { return s.requireKey(adminOnly(h)) }
	owner := func(h http.HandlerFunc) http.HandlerFunc { return s.requireKey(ownerOnly(h)) }
	mux.HandleFunc("POST /applications", admin(s.createApp))
	mux.HandleFunc("GET /applications", admin(s.listApps))
	mux.HandleFunc("DELETE /applications/{app}", admin(s.deleteApp))
	mux.HandleFunc("POST /applications/{app}/keys", admin(s.createKey))
	mux.HandleFunc("GET /applications/{app}/keys", admin(s.listKeys))
	mux.HandleFunc("DELETE /applications/{app}/keys/{id}", admin(s.revokeKey))
	// Secrets sign calls: viewers may not see them.
	mux.HandleFunc("GET /applications/{app}/signing-secret", owner(s.getSecret))
	mux.HandleFunc("POST /applications/{app}/signing-secret", owner(s.rotateSecret))
	mux.HandleFunc("GET /me/signing-secret", s.requireKey(notViewer(s.mySecret)))

	// Usage, runs across jobs and the audit log, for dashboards.
	mux.HandleFunc("GET /stats", s.requireKey(s.stats))
	mux.HandleFunc("GET /status", s.requireKey(s.status))
	mux.HandleFunc("POST /assistant", s.requireKey(s.assistant))
	mux.HandleFunc("GET /runs", s.requireKey(s.findRuns))
	mux.HandleFunc("DELETE /runs", s.requireKey(s.clearRuns))
	mux.HandleFunc("GET /audit", s.requireKey(s.auditLog))

	// Dashboard users. Login is public (rate limited per address).
	mux.HandleFunc("POST /login", s.login)
	mux.HandleFunc("POST /logout", s.requireKey(s.logout))
	mux.HandleFunc("GET /users", admin(s.listUsers))
	mux.HandleFunc("POST /users", owner(s.createUser))
	mux.HandleFunc("POST /users/{id}/disable", owner(s.disableUser))
	mux.HandleFunc("POST /users/{id}/role", owner(s.setRole))
	mux.HandleFunc("POST /users/{id}/password", s.requireKey(s.setPassword))

	// Whoever is calling: lets an app check its key and see its application.
	mux.HandleFunc("GET /me", s.requireKey(s.me))
	// A dashboard user's own AI key.
	mux.HandleFunc("GET /me/ai-key", s.requireKey(s.userOnly(s.getAIKey)))
	mux.HandleFunc("PUT /me/ai-key", s.requireKey(s.userOnly(s.putAIKey)))
	mux.HandleFunc("DELETE /me/ai-key", s.requireKey(s.userOnly(s.deleteAIKey)))
	mux.HandleFunc("POST /me/ai-key/test", s.requireKey(s.userOnly(s.testAIKey)))
	return mux
}

func (s *Server) me(w http.ResponseWriter, r *http.Request) {
	c := callerOf(r)
	me := map[string]any{"admin": c.admin, "app": c.app, "assistant": s.canUseAssistant(c), "aiKeys": s.UserAI != nil && c.userID != 0}
	if c.user != "" {
		role := "owner"
		if c.viewer {
			role = "viewer"
		}
		me["user"] = map[string]any{"id": c.userID, "email": c.user, "role": role}
	}
	writeJSON(w, http.StatusOK, me)
}

// ownJob returns the job with the {id} in the path if the caller may see
// it. A job of another application is reported as not found, so a key
// cannot even learn which ids exist.
func (s *Server) ownJob(w http.ResponseWriter, r *http.Request) (job.Job, bool) {
	j, err := s.store.Get(r.PathValue("id"))
	if err == nil && !callerOf(r).admin && j.AppID != callerOf(r).appID {
		err = store.ErrNotFound
	}
	if err == nil {
		auditApp(r, j.AppID)
	}
	if err != nil {
		writeStoreError(w, err)
		return job.Job{}, false
	}
	return j, true
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// openAPI serves the API description. Tools like Swagger UI, Postman or
// OpenAPI Generator can read it to show docs or generate clients.
func (s *Server) openAPI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/yaml")
	w.Write(openAPISpec)
}

// createRequest is the body of POST /jobs: a job spec plus an optional code.
type createRequest struct {
	job.Spec
	Code string `json:"code,omitempty"`
	// App puts the job in another application. Admin only; an application
	// key always creates jobs in its own application.
	App string `json:"app,omitempty"`
}

// decodeJSON reads a JSON body into v. Unknown fields are an error, so a
// typo like "shedule" is reported instead of silently ignored. It writes
// the error response itself and reports whether decoding worked.
func decodeJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return false
	}
	return true
}

// newJob checks spec and returns a new job, or writes the error response.
func (s *Server) newJob(w http.ResponseWriter, spec job.Spec, now time.Time) (job.Job, bool) {
	if spec.Type == job.TypeShell && !s.allowShell {
		writeError(w, http.StatusForbidden, "shell_disabled",
			"shell jobs are disabled; start the server with ALLOW_SHELL_JOBS=true to enable them")
		return job.Job{}, false
	}
	j, err := job.New(spec, now)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_job", err.Error())
		return job.Job{}, false
	}
	if j.HTTP != nil {
		// Checked again on every call; this only reports it early.
		u, _ := url.Parse(j.HTTP.URL)
		if err := runner.CheckURL(u); err != nil {
			writeError(w, http.StatusBadRequest, "target_blocked", err.Error())
			return job.Job{}, false
		}
	}
	return j, true
}

func (s *Server) createJob(w http.ResponseWriter, r *http.Request) {
	var req createRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.Code != "" {
		if err := job.ValidateCode(req.Code); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_code", err.Error())
			return
		}
	}
	j, ok := s.newJob(w, req.Spec, time.Now())
	if !ok {
		return
	}
	j.Code = req.Code
	c := callerOf(r)
	j.AppID, j.App = c.appID, c.app
	if req.App != "" && req.App != c.app {
		if !c.admin {
			writeError(w, http.StatusForbidden, "forbidden", "an application key can only create jobs in its own application")
			return
		}
		a, err := s.store.AppByName(req.App)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		j.AppID, j.App = a.ID, a.Name
		auditApp(r, a.ID)
	}
	if err := s.store.Add(j); err != nil {
		writeStoreError(w, err)
		return
	}

	w.Header().Set("Location", "/jobs/"+j.ID)
	writeJSON(w, http.StatusCreated, j)
}

// listJobs lists the caller's jobs. The admin sees every job, or one
// application's with ?app=name.
func (s *Server) listJobs(w http.ResponseWriter, r *http.Request) {
	c := callerOf(r)
	var jobs []job.Job
	var err error
	switch app := r.URL.Query().Get("app"); {
	case !c.admin:
		jobs, err = s.store.ListApp(c.appID)
	case app != "":
		var a store.App
		if a, err = s.store.AppByName(app); err == nil {
			jobs, err = s.store.ListApp(a.ID)
		}
	default:
		jobs, err = s.store.List()
	}
	if err != nil {
		writeStoreError(w, err)
		return
	}
	page, next, ok := pageJobs(w, r, jobs)
	if !ok {
		return
	}
	if next != "" {
		w.Header().Set("X-Next-After", next)
	}
	writeJSON(w, http.StatusOK, page)
}

// pageJobs returns one page of jobs (oldest first) for ?limit=N&after=<id>.
// Without limit every job is returned, as before. next is the id to pass as
// after for the following page, or "" on the last page.
func pageJobs(w http.ResponseWriter, r *http.Request, jobs []job.Job) (page []job.Job, next string, ok bool) {
	q := r.URL.Query()
	if after := q.Get("after"); after != "" {
		i := slices.IndexFunc(jobs, func(j job.Job) bool { return j.ID == after })
		if i < 0 {
			writeError(w, http.StatusBadRequest, "invalid_after", "after must be the id of a job in this list")
			return nil, "", false
		}
		jobs = jobs[i+1:]
	}
	if q.Get("limit") == "" {
		return jobs, "", true
	}
	n, err := strconv.Atoi(q.Get("limit"))
	if err != nil || n < 1 || n > 500 {
		writeError(w, http.StatusBadRequest, "invalid_limit", "limit must be a number from 1 to 500")
		return nil, "", false
	}
	if len(jobs) > n {
		return jobs[:n], jobs[n-1].ID, true
	}
	return jobs, "", true
}

// schedulePreview answers ?schedule=&timezone= with the next 5 run times,
// so the dashboard can show them before a job is saved. It saves nothing.
func (s *Server) schedulePreview(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	runs, err := job.PreviewRuns(q.Get("schedule"), q.Get("timezone"), time.Now(), 5)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_schedule", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"next": runs})
}

func (s *Server) getJob(w http.ResponseWriter, r *http.Request) {
	if j, ok := s.ownJob(w, r); ok {
		writeJSON(w, http.StatusOK, j)
	}
}

// listRuns returns the job's run history, newest first.
// ?limit=N (1 to 100, default 20) sets how many runs are returned.
func (s *Server) listRuns(w http.ResponseWriter, r *http.Request) {
	limit := 20
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 100 {
			writeError(w, http.StatusBadRequest, "invalid_limit", "limit must be a number from 1 to 100")
			return
		}
		limit = n
	}
	if _, ok := s.ownJob(w, r); !ok {
		return
	}

	runs, err := s.store.Runs(r.PathValue("id"), limit)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, runs)
}

func (s *Server) deleteJob(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.ownJob(w, r); !ok {
		return
	}
	if err := s.store.Delete(r.PathValue("id")); err != nil {
		writeStoreError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// runJob starts a job now. The run happens in the background, so the
// response is 202 Accepted; poll GET /jobs/{id} to see lastRun.
func (s *Server) runJob(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.ownJob(w, r); !ok {
		return
	}
	j, err := s.sched.RunNow(r.PathValue("id"))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, j)
}

func (s *Server) pauseJob(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.ownJob(w, r); !ok {
		return
	}
	j, err := s.sched.Pause(r.PathValue("id"))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, j)
}

func (s *Server) resumeJob(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.ownJob(w, r); !ok {
		return
	}
	j, err := s.sched.Resume(r.PathValue("id"))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, j)
}
