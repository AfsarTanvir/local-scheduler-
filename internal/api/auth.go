package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/AfsarTanvir/local-scheduler-/internal/store"
)

// Who is calling. Every request to a protected route carries one:
//
//   - the admin (the API_KEY from the environment, or anyone when the API
//     is open): sees every application; its own jobs go to "default".
//   - an application key: sees only the jobs of its own application.
type caller struct {
	admin   bool
	keyless bool   // let in without a key (open API or LOCAL_DEV)
	prefix  string // the application key's prefix, for the audit log
	appID   int64  // the application new jobs, codes and schedules belong to
	app     string // its name
	keyID   int64  // 0 for the admin
	viewer  bool   // a dashboard viewer: may only read
	user    string // dashboard user's email
	userID  int64
	cookie  bool // authenticated by session cookie
}

type callerKey struct{}

func callerOf(r *http.Request) caller {
	c, _ := r.Context().Value(callerKey{}).(caller)
	return c
}

// keyPrefix starts every application key, so a leaked key is easy to
// recognize (secret scanners, logs).
const keyPrefix = "lsk_"

// prefixLen is how much of a key is stored in clear to find it: "lsk_" and 16 hex characters.
const prefixLen = len(keyPrefix) + 16

// newKey returns a new application key and the part of it that is stored in clear.
func newKey() (key, prefix string) {
	b := make([]byte, 32)
	rand.Read(b)
	h := hex.EncodeToString(b)
	prefix = keyPrefix + h[:16]
	return prefix + "_" + h[16:], prefix
}

// isLoopback reports whether ip is this machine (127.0.0.0/8 or ::1).
func isLoopback(ip string) bool {
	p := net.ParseIP(ip)
	return p != nil && p.IsLoopback()
}

// localDevRoutes are the routes LOCAL_DEV opens to requests without a key,
// from this machine only.
var localDevRoutes = map[string]bool{
	"POST /schedules":          true,
	"DELETE /schedules/{name}": true,
}

// viewerRoutes are the only changes a viewer may send: they concern the
// viewer's own login, password and AI key, or, for the assistant, only read.
// setPassword checks itself that it is the viewer's own.
var viewerRoutes = map[string]bool{
	"POST /logout":              true,
	"POST /assistant":           true,
	"PUT /me/ai-key":            true,
	"DELETE /me/ai-key":         true,
	"POST /me/ai-key/test":      true,
	"POST /users/{id}/password": true,
}

// maybeCrossSite reports whether r is a change that a browser may have sent
// for another website. Browsers name the sender (Origin, Sec-Fetch-Site);
// programs do not. Another site cannot add csrfHeader without the server
// agreeing (CORS), and the dashboard always sends it. Origin is not compared
// with Host, which a proxy may have rewritten.
func maybeCrossSite(r *http.Request) bool {
	return r.Method != http.MethodGet && r.Method != http.MethodHead && r.Header.Get(csrfHeader) == "" &&
		(r.Header.Get("Origin") != "" || r.Header.Get("Sec-Fetch-Site") != "")
}

// requireKey finds out who is calling and lets the request through if it may.
//
// With "Authorization: Bearer <key>" the key must be the admin key or a
// valid application key; a wrong key is always refused. Without the header
// the request counts as the admin only when the API is open: no API_KEY,
// or LOCAL_DEV=true for the localDevRoutes (apps that call a local
// scheduler without a key).
func (s *Server) requireKey(next http.HandlerFunc) http.HandlerFunc {
	var adminHash [32]byte
	if s.apiKey != "" {
		adminHash = sha256.Sum256([]byte(s.apiKey))
	}
	open := s.apiKey == "" || s.LocalDev
	return func(w http.ResponseWriter, r *http.Request) {
		c, err := s.authenticate(r, adminHash, open)
		// With an API_KEY set, LOCAL_DEV lets requests without a key or login
		// in only for named schedules, the one thing keyless apps need. Jobs,
		// keys, users and the dashboard still need a key or a login.
		// Only from this machine: on a network address, every request
		// needs a key or a login.
		if err == nil && c.keyless && s.apiKey != "" && (!localDevRoutes[r.Pattern] || !isLoopback(clientIP(r))) {
			err = errBadKey
		}
		// Limit per key and per dashboard user, so none can use up the
		// limit of another; per address for keyless and refused requests, so
		// guessing keys is slow too.
		who := "ip:" + clientIP(r)
		if err == nil && c.keyID != 0 {
			who = "key:" + strconv.FormatInt(c.keyID, 10)
		} else if err == nil && c.userID != 0 {
			who = "user:" + strconv.FormatInt(c.userID, 10)
		} else if err == nil && !c.keyless {
			who = "admin"
		}
		if ok, wait := s.limiter.allow(who, time.Now()); !ok {
			tooMany(w, wait)
			return
		}
		// Without a key or a login, any site open in a browser on this
		// machine could otherwise make changes as the admin.
		if err == nil && c.keyless && maybeCrossSite(r) {
			writeError(w, http.StatusForbidden, "csrf", "send the header "+csrfHeader+" with changes made from a browser")
			return
		}
		if err == nil && c.cookie && r.Method != http.MethodGet && r.Method != http.MethodHead {
			// A cookie is sent by the browser on its own; a custom header is
			// not, cross-site, without the server agreeing (CORS). So
			// requiring one stops other sites from making changes with it.
			if r.Header.Get(csrfHeader) == "" {
				writeError(w, http.StatusForbidden, "csrf", "send the header "+csrfHeader+" with changes made with a session cookie")
				return
			}
			// By route, not by path: a path holds names that users choose.
			if c.viewer && !viewerRoutes[r.Pattern] {
				writeError(w, http.StatusForbidden, "forbidden", "viewers can only look")
				return
			}
		}
		if err != nil {
			w.Header().Set("WWW-Authenticate", `Bearer realm="local-scheduler"`)
			writeError(w, http.StatusUnauthorized, "unauthorized", err.Error())
			return
		}
		ctx := context.WithValue(r.Context(), callerKey{}, c)
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			next(w, r.WithContext(ctx))
			return
		}
		// Changes are written to the audit log, with the answer's status.
		// Handlers that know which application a change is about (a job of
		// another application, changed by the admin) set it in note.
		note := &auditNote{appID: c.appID}
		if c.admin && !defaultAppRoutes[r.Pattern] {
			note.appID = 0 // managing users, for example, is not about "default"
		}
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next(rec, r.WithContext(context.WithValue(ctx, auditKey{}, note)))
		s.audit(r, c, note, rec.status)
	}
}

// defaultAppRoutes are the changes the admin makes in the default
// application unless the handler says otherwise. Keys of that application
// can read them in the audit log.
var defaultAppRoutes = map[string]bool{
	"POST /jobs":               true,
	"PUT /codes/{code}":        true,
	"DELETE /codes/{code}":     true,
	"POST /schedules":          true,
	"DELETE /schedules/{name}": true,
}

type auditKey struct{}

// auditNote is what a handler adds to its audit entry.
type auditNote struct {
	appID  int64  // 0: about no application, or about all
	target string // instead of the path
}

// auditApp records which application the change is about.
func auditApp(r *http.Request, appID int64) {
	if n, ok := r.Context().Value(auditKey{}).(*auditNote); ok {
		n.appID = appID
	}
}

// auditTarget records what the change was about when the path does not say it.
func auditTarget(r *http.Request, target string) {
	if n, ok := r.Context().Value(auditKey{}).(*auditNote); ok {
		n.target = target
	}
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

// audit records a change. Refused requests (4xx) are recorded too: a key
// trying other applications' jobs is worth seeing.
// actorOf names the caller in the audit log.
func actorOf(c caller) string {
	switch {
	case c.user != "":
		return "user:" + c.user
	case c.keyID != 0:
		return "key:" + c.prefix
	case c.keyless:
		return "local-dev"
	}
	return "admin"
}

func (s *Server) audit(r *http.Request, c caller, note *auditNote, status int) {
	actor := actorOf(c)
	// A change the assistant proposed and the asker confirmed: the request
	// carries the token handed out with that proposal. It grants nothing;
	// it only labels the entry. A failed try leaves the token for the next.
	if status < 400 && s.tokens.use(r.Header.Get("X-Assistant-Proposal"), actor, r.Method, r.URL.RequestURI(), time.Now()) {
		actor = "ai:" + actor
	}
	action := r.Method + " " + r.URL.Path
	if _, pattern, ok := strings.Cut(r.Pattern, " "); ok {
		action = r.Method + " " + pattern
	}
	e := store.AuditEntry{At: time.Now(), AppID: note.appID, KeyID: c.keyID, Actor: actor,
		Action: action, Target: r.URL.Path, Status: status}
	if note.target != "" {
		e.Target = note.target
	}
	if err := s.store.AddAudit(e); err != nil {
		slog.Error("could not write audit log", "err", err, "action", action)
	}
}

var errBadKey = errors.New("missing or wrong API key; send the header Authorization: Bearer <key>")

func (s *Server) authenticate(r *http.Request, adminHash [32]byte, open bool) (caller, error) {
	admin := caller{admin: true, appID: store.DefaultAppID, app: "default"}
	header := r.Header.Get("Authorization")
	if header == "" {
		if c, ok := s.sessionCaller(r); ok {
			return c, nil
		}
		if open {
			admin.keyless = true
			return admin, nil
		}
		return caller{}, errBadKey
	}
	// The scheme name is case-insensitive (RFC 7235): "bearer" works too.
	scheme, key, _ := strings.Cut(header, " ")
	if !strings.EqualFold(scheme, "Bearer") || key == "" {
		return caller{}, errBadKey
	}
	got := sha256.Sum256([]byte(key))
	// Compare hashes, not the strings: equal-length inputs make the
	// constant-time compare hide the key's length too.
	if s.apiKey != "" && subtle.ConstantTimeCompare(got[:], adminHash[:]) == 1 {
		return admin, nil
	}
	if !strings.HasPrefix(key, keyPrefix) || len(key) < prefixLen {
		return caller{}, errBadKey
	}
	k, err := s.store.KeyByPrefix(key[:prefixLen])
	if err != nil || k.RevokedAt != nil || subtle.ConstantTimeCompare(got[:], k.Hash) != 1 {
		return caller{}, errBadKey
	}
	if err := s.store.TouchKey(k.ID, time.Now()); err != nil {
		slog.Warn("could not record key use", "key", k.Prefix, "err", err)
	}
	return caller{appID: k.AppID, app: k.App, keyID: k.ID, prefix: k.Prefix}, nil
}

// adminOnly refuses application keys.
func adminOnly(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !callerOf(r).admin {
			writeError(w, http.StatusForbidden, "forbidden", "only the admin key can do this")
			return
		}
		next(w, r)
	}
}

var appNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

func (s *Server) createApp(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string `json:"name"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if !appNameRE.MatchString(req.Name) {
		writeError(w, http.StatusBadRequest, "invalid_name",
			"name must be 1 to 63 lowercase letters, digits, - or _, starting with a letter or digit")
		return
	}
	a, err := s.store.CreateApp(req.Name, time.Now())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	auditApp(r, a.ID)
	w.Header().Set("Location", "/applications/"+a.Name)
	writeJSON(w, http.StatusCreated, a)
}

func (s *Server) listApps(w http.ResponseWriter, r *http.Request) {
	apps, err := s.store.ListApps()
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, apps)
}

// appParam returns the application named in the path, or writes 404.
func (s *Server) appParam(w http.ResponseWriter, r *http.Request) (store.App, bool) {
	a, err := s.store.AppByName(r.PathValue("app"))
	if err != nil {
		writeStoreError(w, err)
		return store.App{}, false
	}
	auditApp(r, a.ID)
	return a, true
}

func (s *Server) deleteApp(w http.ResponseWriter, r *http.Request) {
	a, ok := s.appParam(w, r)
	if !ok {
		return
	}
	if a.ID == store.DefaultAppID {
		writeError(w, http.StatusBadRequest, "default_app", "the default application cannot be deleted")
		return
	}
	if err := s.store.DeleteApp(a.ID); err != nil {
		writeStoreError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// createKey makes a new key. The key is in the response only this once.
func (s *Server) createKey(w http.ResponseWriter, r *http.Request) {
	a, ok := s.appParam(w, r)
	if !ok {
		return
	}
	var req struct {
		Label string `json:"label"`
	}
	if r.ContentLength != 0 && !decodeJSON(w, r, &req) {
		return
	}
	if len(req.Label) > 100 {
		writeError(w, http.StatusBadRequest, "invalid_label", "label must be at most 100 characters")
		return
	}
	key, prefix := newKey()
	hash := sha256.Sum256([]byte(key))
	k, err := s.store.AddKey(store.Key{AppID: a.ID, Prefix: prefix, Hash: hash[:], Label: req.Label, CreatedAt: time.Now()})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	k.App = a.Name
	type newKeyResponse struct {
		store.Key
		Secret string `json:"key"` // the whole key; shown only now
	}
	writeJSON(w, http.StatusCreated, newKeyResponse{k, key})
}

func (s *Server) listKeys(w http.ResponseWriter, r *http.Request) {
	a, ok := s.appParam(w, r)
	if !ok {
		return
	}
	keys, err := s.store.Keys(a.ID)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, keys)
}

// revokeKey stops a key from working. It stays listed, with revokedAt.
func (s *Server) revokeKey(w http.ResponseWriter, r *http.Request) {
	a, ok := s.appParam(w, r)
	if !ok {
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeStoreError(w, store.ErrKeyNotFound)
		return
	}
	if err := s.store.RevokeKey(a.ID, id, time.Now()); err != nil {
		writeStoreError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// rotateGrace is how long the previous signing secret still signs after a
// rotation: time to deploy the new secret to the receiver.
const rotateGrace = 24 * time.Hour

// writeSecrets answers with an application's signing secrets.
func (s *Server) writeSecrets(w http.ResponseWriter, appID int64, app string) {
	secrets, err := s.store.SigningSecrets(appID, time.Now())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	resp := map[string]any{"app": app, "secret": secrets[0]}
	if len(secrets) > 1 {
		resp["previousSecret"] = secrets[1]
	}
	writeJSON(w, http.StatusOK, resp)
}

// getSecret shows an application's signing secret (admin).
func (s *Server) getSecret(w http.ResponseWriter, r *http.Request) {
	if a, ok := s.appParam(w, r); ok {
		s.writeSecrets(w, a.ID, a.Name)
	}
}

// mySecret shows the signing secret of the caller's own application, so an
// app can set up its receiver with only its key.
func (s *Server) mySecret(w http.ResponseWriter, r *http.Request) {
	c := callerOf(r)
	s.writeSecrets(w, c.appID, c.app)
}

// rotateSecret makes a new signing secret (admin). The old one keeps
// signing, next to the new one, for rotateGrace.
func (s *Server) rotateSecret(w http.ResponseWriter, r *http.Request) {
	a, ok := s.appParam(w, r)
	if !ok {
		return
	}
	if _, err := s.store.RotateSecret(a.ID, time.Now(), rotateGrace); err != nil {
		writeStoreError(w, err)
		return
	}
	s.writeSecrets(w, a.ID, a.Name)
}
