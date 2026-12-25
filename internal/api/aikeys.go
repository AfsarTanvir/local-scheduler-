package api

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/AfsarTanvir/local-scheduler-/internal/ai"
	"github.com/AfsarTanvir/local-scheduler-/internal/keybox"
	"github.com/AfsarTanvir/local-scheduler-/internal/store"
)

// Dashboard users can save their own key for an AI provider, and the
// assistant then uses it for their questions only. A key is stored
// encrypted and never sent back: not to its owner, not to an owner of the
// dashboard, not to a log.

// UserAI holds what users' own AI keys need. No clear key is kept: a key is
// decrypted for each question and forgotten with it.
type UserAI struct {
	box       *keybox.Box
	baseURLs  map[string]string // per provider; missing: the provider's own
	perMinute int               // requests a minute, per key

	mu     sync.Mutex
	limits map[[32]byte]*keyLimit // by hash of provider and key
}

type keyLimit struct {
	*ai.Limiter
	lastUsed time.Time
}

// keyLimitIdle is how long an unused limiter is kept: longer than any
// question takes and than the minute it counts over.
const keyLimitIdle = 10 * time.Minute

// NewUserAI turns users' own keys on. baseURLs replaces a provider's own
// address; perMinute limits the requests made with one key (0: no limit).
func NewUserAI(box *keybox.Box, baseURLs map[string]string, perMinute int) *UserAI {
	return &UserAI{box: box, baseURLs: baseURLs, perMinute: perMinute, limits: map[[32]byte]*keyLimit{}}
}

func aiKeyOwner(userID int64, provider string) string {
	return fmt.Sprintf("user:%d:%s", userID, provider)
}

// provider returns the provider for a saved key.
func (u *UserAI) provider(k store.AIKey, now time.Time) (ai.Provider, error) {
	key, err := u.box.Open(k.Sealed, aiKeyOwner(k.UserID, k.Provider))
	if err != nil {
		return nil, err
	}
	p, err := ai.New(ai.Config{Provider: k.Provider, APIKey: key, Model: k.Model, BaseURL: u.baseURLs[k.Provider]})
	if err != nil {
		return nil, err
	}
	return u.limiter(k.Provider, key, now).Limit(p), nil
}

// limiter returns the one limiter of a key, whoever saved it.
func (u *UserAI) limiter(provider, key string, now time.Time) *ai.Limiter {
	id := sha256.Sum256([]byte(provider + "\x00" + key))
	u.mu.Lock()
	defer u.mu.Unlock()
	for i, l := range u.limits {
		if now.Sub(l.lastUsed) > keyLimitIdle {
			delete(u.limits, i)
		}
	}
	l := u.limits[id]
	if l == nil {
		l = &keyLimit{Limiter: ai.NewLimiter(u.perMinute)}
		u.limits[id] = l
	}
	l.lastUsed = now
	return l.Limiter
}

var (
	errAssistantOff = errors.New("the assistant is off: set AI_PROVIDER, AI_API_KEY and AI_MODEL, or AI_KEYS_SECRET for users' own keys")
	errNotShared    = errors.New("the server's AI key is not shared: log in and use your own key, or set AI_SHARE_KEY=true")
	errNeedsKey     = errors.New("add your own AI key first")
)

// serverAI reports whether the caller may use the server's own AI key. It
// belongs to whoever runs the server: the admin key and keyless local use
// always may; dashboard users and application keys only when it is shared.
func (s *Server) serverAI(c caller) bool {
	return s.AI != nil && (s.ShareAI || (c.admin && c.userID == 0))
}

// canUseAssistant reports whether to show the caller the assistant: it
// works, or would after they add a key.
func (s *Server) canUseAssistant(c caller) bool {
	return s.serverAI(c) || (s.UserAI != nil && c.userID != 0)
}

// providerFor picks whose key answers the caller's question: their own if
// they saved one, else the server's if they may use it. A saved key that
// does not work is an error, never a reason to use the server's.
func (s *Server) providerFor(c caller) (p ai.Provider, own bool, err error) {
	if s.UserAI != nil && c.userID != 0 {
		k, err := s.store.AIKey(c.userID)
		if err == nil {
			p, err := s.UserAI.provider(k, time.Now())
			return p, true, err
		}
		if !errors.Is(err, store.ErrNoAIKey) {
			return nil, false, err
		}
		if !s.serverAI(c) {
			return nil, false, errNeedsKey
		}
	}
	if s.serverAI(c) {
		return s.AI, false, nil
	}
	if s.AI == nil {
		return nil, false, errAssistantOff
	}
	return nil, false, errNotShared
}

func writeProviderError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errAssistantOff), errors.Is(err, errNotShared):
		writeError(w, http.StatusServiceUnavailable, "assistant_off", err.Error())
	case errors.Is(err, errNeedsKey), errors.Is(err, store.ErrNoAIKey):
		writeError(w, http.StatusConflict, "ai_key_missing", errNeedsKey.Error())
	case errors.Is(err, keybox.ErrOpen):
		writeError(w, http.StatusConflict, "ai_key_unreadable", "your saved AI key can no longer be read (the server's secret changed); enter it again")
	default:
		slog.Error("assistant: no AI provider", "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "cannot use the AI provider; see the server log")
	}
}

// userOnly lets only logged-in dashboard users through, and only when
// users' own keys are on.
func (s *Server) userOnly(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if callerOf(r).userID == 0 {
			writeError(w, http.StatusForbidden, "forbidden", "only a logged-in dashboard user has an AI key of their own")
			return
		}
		if s.UserAI == nil {
			writeError(w, http.StatusServiceUnavailable, "ai_keys_off", "users' own AI keys are off: set AI_KEYS_SECRET on the server")
			return
		}
		next(w, r)
	}
}

type aiKeyView struct {
	Provider  string    `json:"provider"`
	Model     string    `json:"model"`
	Last4     string    `json:"last4"`
	UpdatedAt time.Time `json:"updatedAt"`
	Readable  bool      `json:"readable"` // false: the server's secret changed, enter the key again
}

func (s *Server) writeAIKey(w http.ResponseWriter, c caller) {
	out := struct {
		Key       *aiKeyView `json:"key"`       // null: none saved
		ServerKey bool       `json:"serverKey"` // without a key of their own, the server's is used
		Providers []string   `json:"providers"`
	}{ServerKey: s.serverAI(c), Providers: ai.Providers}
	k, err := s.store.AIKey(c.userID)
	switch {
	case err == nil:
		_, openErr := s.UserAI.box.Open(k.Sealed, aiKeyOwner(k.UserID, k.Provider))
		out.Key = &aiKeyView{k.Provider, k.Model, k.Last4, k.UpdatedAt, openErr == nil}
	case !errors.Is(err, store.ErrNoAIKey):
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) getAIKey(w http.ResponseWriter, r *http.Request) { s.writeAIKey(w, callerOf(r)) }

var (
	// A model id becomes part of Gemini's URL.
	aiModelRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)
	// OpenAI's fine-tuned models have colons, and go in the request's body.
	openaiModelRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,199}$`)
	// At least 20 characters, so showing the last 4 gives nothing away.
	aiKeyRE = regexp.MustCompile(`^[!-~]{20,500}$`)
)

// putAIKey saves the caller's key. Without "key" the saved one is kept, to
// change only the model.
func (s *Server) putAIKey(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Provider string `json:"provider"`
		Model    string `json:"model"`
		Key      string `json:"key"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	bad := func(msg string) { writeError(w, http.StatusBadRequest, "invalid_ai_key", msg) }
	in.Model = strings.TrimPrefix(strings.TrimSpace(in.Model), "models/")
	in.Key = strings.TrimSpace(in.Key)
	if !slices.Contains(ai.Providers, in.Provider) {
		bad("provider must be one of: " + strings.Join(ai.Providers, ", "))
		return
	}
	modelRE := aiModelRE
	if in.Provider == "openai" {
		modelRE = openaiModelRE
	}
	if !modelRE.MatchString(in.Model) {
		bad("model must be a model id from the provider's list, without spaces or slashes")
		return
	}
	c := callerOf(r)
	old, err := s.store.AIKey(c.userID)
	hadKey := err == nil
	if err != nil && !errors.Is(err, store.ErrNoAIKey) {
		writeStoreError(w, err)
		return
	}
	switch {
	case in.Key != "":
		if !aiKeyRE.MatchString(in.Key) {
			bad("that does not look like an API key: 20 to 500 characters without spaces")
			return
		}
		err = s.store.PutAIKey(store.AIKey{UserID: c.userID, Provider: in.Provider, Model: in.Model, UpdatedAt: time.Now(),
			Sealed: s.UserAI.box.Seal(in.Key, aiKeyOwner(c.userID, in.Provider)), Last4: in.Key[len(in.Key)-4:]})
	case hadKey && old.Provider == in.Provider:
		err = s.store.SetAIModel(old, in.Model, time.Now())
	default:
		bad("key is required")
		return
	}
	if errors.Is(err, store.ErrNoAIKey) {
		writeError(w, http.StatusConflict, "ai_key_missing", "your AI key was changed or deleted meanwhile; reload the page")
		return
	}
	if err != nil {
		writeStoreError(w, err)
		return
	}
	s.writeAIKey(w, c)
}

func (s *Server) deleteAIKey(w http.ResponseWriter, r *http.Request) {
	if err := s.store.DeleteAIKey(callerOf(r).userID); err != nil {
		if errors.Is(err, store.ErrNoAIKey) {
			writeError(w, http.StatusNotFound, "not_found", err.Error())
			return
		}
		writeStoreError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// testAIKey sends the provider one short request with the caller's saved
// key, with the tools and prompt of a real question: a model that cannot
// take those fails here, not at the first question. Tests have a limit of their own, so trying a key does not use up
// the questions.
func (s *Server) testAIKey(w http.ResponseWriter, r *http.Request) {
	c := callerOf(r)
	k, err := s.store.AIKey(c.userID)
	var p ai.Provider
	if err == nil {
		p, err = s.UserAI.provider(k, time.Now())
	}
	if err != nil {
		writeProviderError(w, err)
		return
	}
	if !s.allowAI(w, c, "tests") {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	req := assistantRequest(c, time.UTC)
	req.Messages = []ai.Message{{Role: ai.RoleUser, Text: "Reply with the word ok."}}
	if _, err := p.Send(ctx, req); err != nil {
		writeAIError(w, err, true)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// allowAI counts one of the caller's "questions" or "tests" against its
// limit; it answers the request itself when they are over it.
func (s *Server) allowAI(w http.ResponseWriter, c caller, what string) bool {
	ok, wait := s.aiLimiter.allow(what+" "+actorOf(c), time.Now())
	if !ok {
		w.Header().Set("Retry-After", fmt.Sprint(int(wait.Seconds())+1))
		writeError(w, http.StatusTooManyRequests, "rate_limited", fmt.Sprintf("at most %d %s a minute", assistantPerMin, what))
	}
	return ok
}
