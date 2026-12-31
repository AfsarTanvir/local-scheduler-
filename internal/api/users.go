package api

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/mail"
	"strconv"
	"strings"
	"time"

	"github.com/AfsarTanvir/local-scheduler-/internal/store"
)

// Dashboard users log in with email and password and get a session
// cookie. The cookie works on the same routes as a key: an owner acts as
// the admin, a viewer may only read.

const (
	sessionCookie   = "ls_session"
	sessionTTL      = 12 * time.Hour
	minPasswordLen  = 12
	pbkdf2Iter      = 600_000 // OWASP's 2023 figure for PBKDF2-HMAC-SHA256
	saltLen         = 16
	keyLen          = 32
	csrfHeader      = "X-Requested-By"
	loginsPerMinute = 10
)

// HashPassword returns "pbkdf2-sha256$<iterations>$<salt>$<hash>".
func HashPassword(password string) (string, error) {
	salt := make([]byte, saltLen)
	rand.Read(salt)
	key, err := pbkdf2.Key(sha256.New, password, salt, pbkdf2Iter, keyLen)
	if err != nil {
		return "", err
	}
	return formatHash(salt, key), nil
}

func formatHash(salt, key []byte) string {
	enc := base64.RawStdEncoding
	return fmt.Sprintf("pbkdf2-sha256$%d$%s$%s", pbkdf2Iter, enc.EncodeToString(salt), enc.EncodeToString(key))
}

// checkPassword reports whether password matches hash.
func checkPassword(hash, password string) bool {
	parts := strings.Split(hash, "$")
	if len(parts) != 4 || parts[0] != "pbkdf2-sha256" {
		return false
	}
	iter, err := strconv.Atoi(parts[1])
	enc := base64.RawStdEncoding
	salt, err1 := enc.DecodeString(parts[2])
	want, err2 := enc.DecodeString(parts[3])
	if err != nil || err1 != nil || err2 != nil || iter < 1 {
		return false
	}
	got, err := pbkdf2.Key(sha256.New, password, salt, iter, len(want))
	return err == nil && subtle.ConstantTimeCompare(got, want) == 1
}

// dummyHash is checked when the email is unknown, so a login takes as long
// whether or not the user exists. It has the shape and cost of a real hash
// but an all-zero salt and key, so making it takes no hashing at startup.
var dummyHash = formatHash(make([]byte, saltLen), make([]byte, keyLen))

func validRole(role string) bool { return role == "owner" || role == "viewer" }

// EnsureOwner creates an owner with this email and password if there is
// no user with this email yet. Used at startup (ADMIN_EMAIL, ADMIN_PASSWORD).
func EnsureOwner(st store.Store, email, password string) (bool, error) {
	if _, err := st.UserByEmail(email); err == nil {
		return false, nil
	} else if !errors.Is(err, store.ErrUserNotFound) {
		return false, err
	}
	if err := checkNewUser(email, password); err != nil {
		return false, err
	}
	hash, err := HashPassword(password)
	if err != nil {
		return false, err
	}
	_, err = st.CreateUser(store.User{Email: email, PasswordHash: hash, Role: "owner", CreatedAt: time.Now()})
	return err == nil, err
}

func checkNewUser(email, password string) error {
	if a, err := mail.ParseAddress(email); err != nil || a.Address != email {
		return errors.New("email must be a plain address like name@example.com")
	}
	if len(password) < minPasswordLen {
		return fmt.Errorf("password must be at least %d characters", minPasswordLen)
	}
	return nil
}

func hashToken(token string) []byte {
	h := sha256.Sum256([]byte(token))
	return h[:]
}

// sessionCaller returns the caller for a session cookie, if there is a live one.
func (s *Server) sessionCaller(r *http.Request) (caller, bool) {
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" {
		return caller{}, false
	}
	u, err := s.store.SessionUser(hashToken(c.Value), time.Now())
	if err != nil {
		return caller{}, false
	}
	return caller{admin: true, viewer: u.Role == "viewer", appID: store.DefaultAppID, app: "default",
		user: u.Email, userID: u.ID, cookie: true}, true
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	if maybeCrossSite(r) {
		writeError(w, http.StatusForbidden, "csrf", "send the header "+csrfHeader+" to log in from a browser")
		return
	}
	if ok, wait := s.loginLimiter.allow(clientIP(r), time.Now()); !ok {
		tooMany(w, wait)
		return
	}
	var req struct{ Email, Password string }
	if !decodeJSON(w, r, &req) {
		return
	}
	u, err := s.store.UserByEmail(req.Email)
	hash := u.PasswordHash
	if err != nil {
		hash = dummyHash
	}
	if !checkPassword(hash, req.Password) || err != nil || u.DisabledAt != nil {
		s.audit(r, caller{user: req.Email}, &auditNote{}, http.StatusUnauthorized)
		writeError(w, http.StatusUnauthorized, "bad_login", "wrong email or password")
		return
	}
	b := make([]byte, 32)
	rand.Read(b)
	token := hex.EncodeToString(b)
	expires := time.Now().Add(sessionTTL)
	if err := s.store.CreateSession(hashToken(token), u.ID, expires); err != nil {
		writeStoreError(w, err)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: token, Path: "/", Expires: expires,
		HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: r.TLS != nil || s.SecureCookies,
	})
	s.audit(r, caller{user: u.Email, userID: u.ID}, &auditNote{}, http.StatusOK)
	writeJSON(w, http.StatusOK, map[string]any{"email": u.Email, "role": u.Role})
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		s.store.DeleteSession(hashToken(c.Value))
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteStrictMode})
	w.WriteHeader(http.StatusNoContent)
}

// ownerOnly lets only the admin key, keyless local dev or an owner through.
func ownerOnly(next http.HandlerFunc) http.HandlerFunc {
	return adminOnly(func(w http.ResponseWriter, r *http.Request) {
		if callerOf(r).viewer {
			writeError(w, http.StatusForbidden, "forbidden", "viewers cannot do this")
			return
		}
		next(w, r)
	})
}

func (s *Server) listUsers(w http.ResponseWriter, r *http.Request) {
	users, err := s.store.ListUsers()
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, users)
}

func (s *Server) createUser(w http.ResponseWriter, r *http.Request) {
	var req struct{ Email, Password, Role string }
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.Role == "" {
		req.Role = "viewer"
	}
	if err := checkNewUser(req.Email, req.Password); err != nil || !validRole(req.Role) {
		msg := `role must be "owner" or "viewer"`
		if err != nil {
			msg = err.Error()
		}
		writeError(w, http.StatusBadRequest, "invalid_user", msg)
		return
	}
	hash, err := HashPassword(req.Password)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	u, err := s.store.CreateUser(store.User{Email: req.Email, PasswordHash: hash, Role: req.Role, CreatedAt: time.Now()})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, u)
}

func userID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeStoreError(w, store.ErrUserNotFound)
		return 0, false
	}
	return id, true
}

func (s *Server) disableUser(w http.ResponseWriter, r *http.Request) {
	id, ok := userID(w, r)
	if !ok {
		return
	}
	if id == callerOf(r).userID {
		writeError(w, http.StatusBadRequest, "self", "you cannot disable yourself")
		return
	}
	if err := s.store.DisableUser(id, time.Now()); err != nil {
		writeStoreError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// setRole makes a user an owner or a viewer. The last active owner cannot
// be made a viewer, so the dashboard always keeps someone who can manage it.
func (s *Server) setRole(w http.ResponseWriter, r *http.Request) {
	id, ok := userID(w, r)
	if !ok {
		return
	}
	var req struct{ Role string }
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.Role != "owner" && req.Role != "viewer" {
		writeError(w, http.StatusBadRequest, "invalid_role", `role must be "owner" or "viewer"`)
		return
	}
	if err := s.store.SetRole(id, req.Role); err != nil {
		writeStoreError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// setPassword changes a user's password: an owner for anyone, anyone for themselves.
func (s *Server) setPassword(w http.ResponseWriter, r *http.Request) {
	id, ok := userID(w, r)
	if !ok {
		return
	}
	// The admin key, local dev and owners may change anyone's; a user their
	// own. Application keys and viewers may not change others'.
	c := callerOf(r)
	if !(c.admin && !c.viewer) && !(c.userID != 0 && c.userID == id) {
		writeError(w, http.StatusForbidden, "forbidden", "you can only change your own password")
		return
	}
	var req struct{ Password string }
	if !decodeJSON(w, r, &req) {
		return
	}
	if len(req.Password) < minPasswordLen {
		writeError(w, http.StatusBadRequest, "invalid_user", fmt.Sprintf("password must be at least %d characters", minPasswordLen))
		return
	}
	hash, err := HashPassword(req.Password)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if err := s.store.SetPassword(id, hash, c.userID == id); err != nil {
		writeStoreError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// notViewer refuses dashboard viewers.
func notViewer(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if callerOf(r).viewer {
			writeError(w, http.StatusForbidden, "forbidden", "viewers cannot do this")
			return
		}
		next(w, r)
	}
}
