package api

import (
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/AfsarTanvir/local-scheduler-/internal/ai"
	"github.com/AfsarTanvir/local-scheduler-/internal/job"
	"github.com/AfsarTanvir/local-scheduler-/internal/store"
)

// The assistant never changes anything itself. Its action tools only
// propose: the server finds the target, writes the description from what it
// found (not from the model's words) and returns the API call. The asker
// confirms on the page, which then makes that call with the asker's own
// login, so every usual check and the audit log apply.

const maxProposals = 5 // per answer

// proposal is a change waiting for the asker's confirmation.
type proposal struct {
	Kind    string `json:"kind"`
	Summary string `json:"summary"` // written by the server
	Method  string `json:"method"`
	Path    string `json:"path"`
	Body    any    `json:"body,omitempty"`
	// NeedsPassword: the page asks for a password and adds it to Body as
	// "password". The model never sees or sends one.
	NeedsPassword bool `json:"needsPassword,omitempty"`
	// Danger: can't be undone, or gives access (keys, owners). The page
	// asks once more. Names written by others reach the model, so a
	// proposal may come from text planted in them.
	Danger bool `json:"danger,omitempty"`
	// Token marks the confirming request (header X-Assistant-Proposal) so
	// the audit log can say it came via the assistant. One use, 15 minutes,
	// for the asker it was given to and the proposal's method and path. Not
	// the body: the page adds a password to some.
	Token string `json:"token"`
}

const proposalTTL = 15 * time.Minute

// proposalTokens remembers the proposals handed out, so only a request
// that confirms one is marked ai: in the audit log.
type proposalTokens struct {
	mu sync.Mutex
	m  map[string]issued
}

type issued struct {
	who, method, path string // who: the asker, as actorOf names them
	expires           time.Time
}

func (t *proposalTokens) issue(p *proposal, who string, now time.Time) {
	b := make([]byte, 16)
	rand.Read(b)
	p.Token = hex.EncodeToString(b)
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.m == nil {
		t.m = map[string]issued{}
	}
	if len(t.m) > 1000 {
		for k, v := range t.m {
			if now.After(v.expires) {
				delete(t.m, k)
			}
		}
	}
	if len(t.m) > 1000 {
		return // too many waiting: this one is simply not marked
	}
	t.m[p.Token] = issued{who, p.Method, p.Path, now.Add(proposalTTL)}
}

// use reports whether token was issued to who for this request, and
// forgets it.
func (t *proposalTokens) use(token, who, method, path string, now time.Time) bool {
	if token == "" {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	v, ok := t.m[token]
	if !ok || v.who != who || v.method != method || v.path != path || now.After(v.expires) {
		return false
	}
	delete(t.m, token)
	return true
}

func canChange(c caller) bool { return !c.viewer }
func canAdmin(c caller) bool  { return c.admin && !c.viewer }

var (
	pJob   = map[string]any{"type": "string", "description": "the job's name, exactly as listed, or its id if a tool gave you one"}
	pAppIn = map[string]any{"type": "string", "description": "the job's application, when several jobs share the name"}
)

// actionTools are the tools that propose changes, for callers who may make
// them. Users' emails are never listed to the model: only an email the
// asker typed is used, to find that one user.
func actionTools(c caller) []ai.Tool {
	if !canChange(c) {
		return nil
	}
	jobArgs := obj(map[string]any{"job": pJob, "app": pAppIn}, "job")
	tools := []ai.Tool{
		{Name: "propose_pause_job", Description: "Propose pausing a job: it stops running until resumed.", Parameters: jobArgs},
		{Name: "propose_resume_job", Description: "Propose resuming a paused job.", Parameters: jobArgs},
		{Name: "propose_run_job", Description: "Propose running a job once now (also to retry a failed one).", Parameters: jobArgs},
		{Name: "propose_delete_job", Description: "Propose deleting a job and its run history.", Parameters: jobArgs},
		{Name: "propose_clear_history", Description: "Propose deleting finished runs from the history. Usage counts are kept. Give at least one filter, or all=true.",
			Parameters: obj(map[string]any{
				"app":    pApp,
				"job":    map[string]any{"type": "string", "description": "only this job's runs (its name)"},
				"status": map[string]any{"type": "string", "enum": []string{"success", "failed"}},
				"before": map[string]any{"type": "string", "description": "only runs started before this, RFC 3339 UTC"},
				"all":    map[string]any{"type": "boolean", "description": "true to clear every finished run the asker can see"},
			})},
	}
	if canAdmin(c) {
		appArg := map[string]any{"type": "string", "description": "application name: lower case letters, digits, - and _"}
		tools = append(tools,
			ai.Tool{Name: "list_keys", Description: "An application's keys: id, label, when created and last used, and whether revoked. Never the keys themselves.",
				Parameters: obj(map[string]any{"app": appArg}, "app")},
			ai.Tool{Name: "propose_create_app", Description: "Propose creating an application.", Parameters: obj(map[string]any{"name": appArg}, "name")},
			ai.Tool{Name: "propose_delete_app", Description: "Propose deleting an application with all its jobs, keys and history.", Parameters: obj(map[string]any{"name": appArg}, "name")},
			ai.Tool{Name: "propose_create_key", Description: "Propose creating a key for an application. The key is shown only to the asker, on the page.",
				Parameters: obj(map[string]any{"app": appArg, "label": map[string]any{"type": "string", "description": "what the key is for"}}, "app")},
			ai.Tool{Name: "propose_revoke_key", Description: "Propose revoking an application's key, by its id from list_keys.",
				Parameters: obj(map[string]any{"app": appArg, "keyId": map[string]any{"type": "integer"}}, "app", "keyId")},
			ai.Tool{Name: "propose_create_user", Description: "Propose creating a dashboard user. The asker types the password on the page; never ask for it.",
				Parameters: obj(map[string]any{"email": map[string]any{"type": "string"}, "role": map[string]any{"type": "string", "enum": []string{"owner", "viewer"}}}, "email", "role")},
			ai.Tool{Name: "propose_set_role", Description: "Propose changing a dashboard user's role.",
				Parameters: obj(map[string]any{"email": map[string]any{"type": "string"}, "role": map[string]any{"type": "string", "enum": []string{"owner", "viewer"}}}, "email", "role")},
			ai.Tool{Name: "propose_disable_user", Description: "Propose disabling a dashboard user: they can no longer log in.",
				Parameters: obj(map[string]any{"email": map[string]any{"type": "string"}}, "email")},
		)
	}
	return tools
}

// findJob finds the one job of that name, or with that id, the caller may
// see. Names need not be unique; the error for several gives their ids.
func (s *Server) findJob(c caller, a map[string]any) (job.Job, error) {
	name, err := argString(a, "job")
	if err != nil || name == "" {
		return job.Job{}, errors.New("give the job's name")
	}
	appName, err := argString(a, "app")
	if err != nil {
		return job.Job{}, err
	}
	var jobs []job.Job
	if c.admin {
		jobs, err = s.store.List()
	} else {
		jobs, err = s.store.ListApp(c.appID)
	}
	if err != nil {
		return job.Job{}, err
	}
	var found []job.Job
	for _, j := range jobs {
		if j.ID == name && (appName == "" || j.App == appName) {
			return j, nil
		}
		if strings.EqualFold(j.Name, name) && (appName == "" || j.App == appName) {
			found = append(found, j)
		}
	}
	switch len(found) {
	case 0:
		return job.Job{}, fmt.Errorf("no job named %q", name)
	case 1:
		return found[0], nil
	}
	const most = 10
	which := []string{}
	for _, j := range found[:min(len(found), most)] {
		which = append(which, fmt.Sprintf("%s (application %s, %s)", j.ID, j.App, jobWhen(j)))
	}
	if len(found) > most {
		which = append(which, "and more")
	}
	return job.Job{}, fmt.Errorf("%d jobs are named %q: say which application, or call again with one of these ids as job: %s",
		len(found), name, strings.Join(which, "; "))
}

// jobWhen tells jobs of the same name apart.
func jobWhen(j job.Job) string {
	if j.RunAt != nil {
		return "once at " + j.RunAt.UTC().Format("2006-01-02 15:04:05 UTC")
	}
	return "schedule " + j.Schedule + " " + cmp.Or(j.Timezone, "UTC")
}

// jobLabel names a job in a proposal. Found by id, its name may not say
// which one it is, so its schedule is added, and the id for jobs that have
// even that in common.
func jobLabel(j job.Job, asked any) string {
	if asked == j.ID {
		return fmt.Sprintf("%q (application %s, %s, id %s)", j.Name, j.App, jobWhen(j), j.ID)
	}
	return fmt.Sprintf("%q (application %s)", j.Name, j.App)
}

func (s *Server) findUser(a map[string]any) (store.User, error) {
	email, err := argString(a, "email")
	if err != nil || email == "" {
		return store.User{}, errors.New("give the user's email")
	}
	u, err := s.store.UserByEmail(strings.ToLower(strings.TrimSpace(email)))
	if err != nil {
		return store.User{}, fmt.Errorf("no user with that email")
	}
	return u, nil
}

func argRole(a map[string]any) (string, error) {
	role, err := argString(a, "role")
	if err != nil || (role != "owner" && role != "viewer") {
		return "", errors.New(`role must be "owner" or "viewer"`)
	}
	return role, nil
}

// propose turns an action tool call into a proposal, or says why not.
func (s *Server) propose(c caller, call ai.Call) (*proposal, error) {
	a := call.Args
	if a == nil {
		a = map[string]any{}
	}
	if !canChange(c) || (!jobAction[call.Name] && !canAdmin(c)) {
		return nil, errors.New("the asker may not make this change")
	}
	switch call.Name {
	case "propose_pause_job", "propose_resume_job", "propose_run_job", "propose_delete_job":
		j, err := s.findJob(c, a)
		if err != nil {
			return nil, err
		}
		where := "job " + jobLabel(j, a["job"])
		p := &proposal{Kind: strings.TrimPrefix(call.Name, "propose_"), Method: "POST"}
		switch call.Name {
		case "propose_pause_job":
			if !j.Enabled {
				return nil, fmt.Errorf("%s is already paused", where)
			}
			p.Summary, p.Path = "Pause "+where, "/jobs/"+url.PathEscape(j.ID)+"/pause"
		case "propose_resume_job":
			if j.Enabled {
				return nil, fmt.Errorf("%s is not paused", where)
			}
			p.Summary, p.Path = "Resume "+where, "/jobs/"+url.PathEscape(j.ID)+"/resume"
		case "propose_run_job":
			if j.Running {
				return nil, fmt.Errorf("%s is running now", where)
			}
			p.Summary, p.Path = "Run "+where+" once now", "/jobs/"+url.PathEscape(j.ID)+"/run"
		case "propose_delete_job":
			p.Summary, p.Method, p.Path, p.Danger = "Delete "+where+" and its run history", "DELETE", "/jobs/"+url.PathEscape(j.ID), true
		}
		return p, nil

	case "propose_clear_history":
		q := url.Values{}
		var parts []string
		appName, err := argString(a, "app")
		if err != nil {
			return nil, err
		}
		if appName != "" {
			if _, err := s.toolApp(c, a); err != nil {
				return nil, err
			}
			q.Set("app", appName)
			parts = append(parts, "of application "+appName)
		}
		name, err := argString(a, "job")
		if err != nil {
			return nil, err
		}
		if name != "" {
			j, err := s.findJob(c, map[string]any{"job": name, "app": appName})
			if err != nil {
				return nil, err
			}
			q.Set("job", j.ID)
			parts = append(parts, "of job "+jobLabel(j, name))
		}
		status, err := argString(a, "status")
		if err != nil {
			return nil, err
		}
		switch status {
		case "":
		case "success", "failed":
			q.Set("status", status)
		default:
			return nil, errors.New("status must be success or failed")
		}
		before, err := argTime(a, "before")
		if err != nil {
			return nil, err
		}
		if !before.IsZero() {
			q.Set("before", before.UTC().Format(time.RFC3339))
			parts = append(parts, "started before "+before.UTC().Format("2006-01-02 15:04 UTC"))
		}
		all, _ := a["all"].(bool)
		if len(q) == 0 {
			if !all {
				return nil, errors.New("give app, job, status or before, or all=true")
			}
			q.Set("all", "true")
		}
		what := "all finished runs"
		if status != "" {
			what = "all " + status + " runs"
		}
		if !c.admin {
			parts = append(parts, "of application "+c.app)
		}
		summary := "Delete " + what
		if len(parts) > 0 {
			summary += " " + strings.Join(parts, ", ")
		}
		return &proposal{Kind: "clear_history", Summary: summary + " from the history (usage counts are kept)",
			Method: "DELETE", Path: "/runs?" + q.Encode(), Danger: true}, nil

	case "propose_create_app", "propose_delete_app":
		name, err := argString(a, "name")
		if err != nil || !appNameRE.MatchString(name) {
			return nil, errors.New("the name must be lower case letters, digits, - and _ (up to 63)")
		}
		if call.Name == "propose_create_app" {
			if _, err := s.store.AppByName(name); err == nil {
				return nil, fmt.Errorf("application %s already exists", name)
			}
			return &proposal{Kind: "create_app", Summary: "Create application " + name, Method: "POST", Path: "/applications", Body: map[string]string{"name": name}}, nil
		}
		if _, err := s.store.AppByName(name); err != nil {
			return nil, fmt.Errorf("no application named %s", name)
		}
		return &proposal{Kind: "delete_app", Summary: "Delete application " + name + " with all its jobs, keys and history",
			Method: "DELETE", Path: "/applications/" + url.PathEscape(name), Danger: true}, nil

	case "propose_create_key":
		app, err := argString(a, "app")
		if err != nil {
			return nil, err
		}
		if _, err := s.store.AppByName(app); err != nil {
			return nil, fmt.Errorf("no application named %q", app)
		}
		label, _ := argString(a, "label")
		if len(label) > 100 { // bytes, as POST /applications/{app}/keys counts them
			return nil, errors.New("the label is too long (up to 100 bytes)")
		}
		summary := "Create a key for application " + app
		if label != "" {
			summary += fmt.Sprintf(" (label %q)", label)
		}
		// Danger: a key gives access, so it asks twice like the other
		// changes that give or take away access.
		return &proposal{Kind: "create_key", Summary: summary + "; it is shown once, here", Method: "POST",
			Path: "/applications/" + url.PathEscape(app) + "/keys", Body: map[string]string{"label": label}, Danger: true}, nil

	case "propose_revoke_key":
		app, err := argString(a, "app")
		if err != nil {
			return nil, err
		}
		id, ok := a["keyId"].(float64)
		if !ok || id != float64(int64(id)) {
			return nil, errors.New("keyId must be a key's id from list_keys")
		}
		k, err := s.findKey(app, int64(id))
		if err != nil {
			return nil, err
		}
		summary := fmt.Sprintf("Revoke key %d of application %s", k.ID, app)
		if k.Label != "" {
			summary += fmt.Sprintf(" (label %q)", k.Label)
		}
		return &proposal{Kind: "revoke_key", Summary: summary + ": apps using it stop working", Method: "DELETE",
			Path: fmt.Sprintf("/applications/%s/keys/%d", url.PathEscape(app), k.ID), Danger: true}, nil

	case "propose_create_user":
		email, err := argString(a, "email")
		email = strings.ToLower(strings.TrimSpace(email))
		if err != nil || !strings.Contains(email, "@") {
			return nil, errors.New("give the new user's email")
		}
		role, err := argRole(a)
		if err != nil {
			return nil, err
		}
		if _, err := s.store.UserByEmail(email); err == nil {
			return nil, errors.New("a user with that email exists")
		}
		return &proposal{Kind: "create_user", Summary: fmt.Sprintf("Create dashboard user %s as %s", email, role), Method: "POST",
			Path: "/users", Body: map[string]string{"email": email, "role": role}, NeedsPassword: true, Danger: true}, nil // even a viewer sees every application

	case "propose_set_role", "propose_disable_user":
		u, err := s.findUser(a)
		if err != nil {
			return nil, err
		}
		if u.DisabledAt != nil {
			return nil, errors.New("that user is disabled")
		}
		if call.Name == "propose_disable_user" {
			return &proposal{Kind: "disable_user", Summary: "Disable dashboard user " + u.Email + ": they can no longer log in",
				Method: "POST", Path: fmt.Sprintf("/users/%d/disable", u.ID), Danger: true}, nil
		}
		role, err := argRole(a)
		if err != nil {
			return nil, err
		}
		if u.Role == role {
			return nil, fmt.Errorf("%s is already %s", u.Email, role)
		}
		return &proposal{Kind: "set_role", Summary: fmt.Sprintf("Make %s %s (now %s)", u.Email, an(role), u.Role),
			Method: "POST", Path: fmt.Sprintf("/users/%d/role", u.ID), Body: map[string]string{"role": role}, Danger: role == "owner"}, nil
	}
	return nil, fmt.Errorf("no tool named %q", call.Name)
}

func an(role string) string {
	if role == "owner" {
		return "an owner"
	}
	return "a viewer"
}

// jobAction are the proposals any caller who may change things can make;
// the rest need the admin.
var jobAction = map[string]bool{
	"propose_pause_job": true, "propose_resume_job": true, "propose_run_job": true,
	"propose_delete_job": true, "propose_clear_history": true,
}

func (s *Server) findKey(app string, id int64) (store.Key, error) {
	a, err := s.store.AppByName(app)
	if err != nil {
		return store.Key{}, fmt.Errorf("no application named %q", app)
	}
	keys, err := s.store.Keys(a.ID)
	if err != nil {
		return store.Key{}, err
	}
	for _, k := range keys {
		if k.ID == id {
			if k.RevokedAt != nil {
				return store.Key{}, fmt.Errorf("key %d is already revoked", id)
			}
			return k, nil
		}
	}
	return store.Key{}, fmt.Errorf("application %s has no key %d", app, id)
}

// keysTool is the list_keys tool: no prefixes or hashes.
func (s *Server) keysTool(a map[string]any) (any, error) {
	app, err := argString(a, "app")
	if err != nil {
		return nil, err
	}
	ap, err := s.store.AppByName(app)
	if err != nil {
		return nil, fmt.Errorf("no application named %q", app)
	}
	keys, err := s.store.Keys(ap.ID)
	if err != nil {
		return nil, err
	}
	type row struct {
		ID         int64      `json:"id"`
		Label      string     `json:"label,omitempty"`
		CreatedAt  time.Time  `json:"createdAt"`
		LastUsedAt *time.Time `json:"lastUsedAt,omitempty"`
		Revoked    bool       `json:"revoked"`
	}
	out := make([]row, 0, len(keys))
	for _, k := range keys {
		out = append(out, row{ID: k.ID, Label: k.Label, CreatedAt: k.CreatedAt, LastUsedAt: k.LastUsedAt, Revoked: k.RevokedAt != nil})
	}
	return firstRows(out, 50), nil
}
