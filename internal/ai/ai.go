// Package ai talks to a language model provider for the dashboard's
// assistant. The scheduler works without it: it is on only when a provider
// and key are set. Providers are called over plain HTTP, no SDKs.
//
// Only names and numbers are meant to reach a provider. What the tools send
// back is decided by the caller (the assistant), never by the model.
package ai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Role of a message in a conversation.
type Role string

const (
	RoleUser  Role = "user"  // the person asking
	RoleModel Role = "model" // the model's reply, text and/or tool calls
	RoleTool  Role = "tool"  // results of the model's tool calls
)

// Message is one turn. A model turn has Text and/or Calls; a tool turn has
// Results. Raw is the provider's own copy of a model turn, sent back as is on
// the next request (the providers sign or encrypt the model's thinking and check it).
type Message struct {
	Role    Role
	Text    string
	Calls   []Call
	Results []Result
	Raw     json.RawMessage
}

// Call is the model asking to run a tool.
type Call struct {
	ID   string // provider's call id; may be empty
	Name string
	Args map[string]any
}

// Result is the answer to a Call. Exactly one of Value or Error is set.
type Result struct {
	CallID string
	Name   string
	Value  any
	Error  string
}

// Tool is something the model may ask to run. Parameters is a JSON Schema
// object ({"type":"object","properties":{...}}); nil for a tool without any.
type Tool struct {
	Name        string
	Description string
	Parameters  map[string]any
}

// Request is one call to the model.
type Request struct {
	System   string
	Messages []Message
	Tools    []Tool
}

// Provider is a model API.
type Provider interface {
	// Name is the provider's name, for logs and the dashboard.
	Name() string
	// Send asks the model for its next turn.
	Send(ctx context.Context, req Request) (Message, error)
}

// Errors a provider may return, wrapped with details.
var (
	ErrRateLimited = errors.New("the AI provider's rate limit was reached; try again later")
	ErrAuth        = errors.New("the AI provider refused the key")
	ErrBilling     = errors.New("the AI provider reports a billing problem with the key's account")
	ErrRefused     = errors.New("the AI provider refused to answer")
	ErrModel       = errors.New("the AI provider does not know this model; check the model id")
	ErrRequest     = errors.New("the AI provider refused the request")
	ErrBusy        = errors.New("the AI provider is busy; try again in a minute")
)

// Providers are the names New accepts.
var Providers = []string{"gemini", "claude", "openai"}

// DefaultTimeout ends a request whose caller set no deadline. It must not be
// shorter than the time a question has: one slow turn may use all of that.
const DefaultTimeout = 3 * time.Minute

// Config picks a provider. Provider "" means off.
type Config struct {
	Provider string // one of Providers
	APIKey   string
	Model    string
	BaseURL  string        // for tests; empty means the provider's own
	Timeout  time.Duration // per request; 0 means DefaultTimeout
}

// New returns the configured provider, nil when none is set.
func New(c Config) (Provider, error) {
	name := strings.ToLower(c.Provider)
	var base, models string
	switch name {
	case "", "off", "none":
		return nil, nil
	case "gemini":
		base, models = "https://generativelanguage.googleapis.com/v1beta", "Google AI Studio's model list"
		// Google's model list names models "models/<id>"; the URL wants the id.
		c.Model = strings.TrimPrefix(c.Model, "models/")
	case "claude":
		base, models = "https://api.anthropic.com", "Anthropic's model list"
	case "openai":
		base, models = "https://api.openai.com/v1", "OpenAI's model list"
	default:
		return nil, fmt.Errorf("unknown AI_PROVIDER %q (supported: %s)", c.Provider, strings.Join(Providers, ", "))
	}
	if c.APIKey == "" {
		return nil, fmt.Errorf("AI_PROVIDER=%s needs AI_API_KEY", name)
	}
	if c.Model == "" {
		return nil, fmt.Errorf("AI_PROVIDER=%s needs AI_MODEL, a model id from %s", name, models)
	}
	if c.BaseURL != "" {
		base = c.BaseURL
	}
	if err := CheckBaseURL(base); err != nil {
		return nil, err
	}
	base = strings.TrimRight(base, "/")
	if c.Timeout == 0 {
		c.Timeout = DefaultTimeout
	}
	client := &http.Client{Timeout: c.Timeout, CheckRedirect: noRedirect}
	switch name {
	case "claude":
		return &Claude{key: c.APIKey, model: c.Model, base: base, client: client}, nil
	case "openai":
		return &OpenAI{key: c.APIKey, model: c.Model, base: base, client: client}, nil
	}
	return &Gemini{key: c.APIKey, model: c.Model, base: base, client: client}, nil
}

// noRedirect stops the client following redirects: Go would resend the
// key header to wherever the redirect points, plain http included.
func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// CheckBaseURL refuses plain http except to this machine: the key is sent
// with every request.
func CheckBaseURL(base string) error {
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return fmt.Errorf("AI_BASE_URL %q is not a URL", base)
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		if ip := net.ParseIP(u.Hostname()); u.Hostname() == "localhost" || (ip != nil && ip.IsLoopback()) {
			return nil
		}
	}
	return fmt.Errorf("AI_BASE_URL must use https (plain http only to this machine), got %q", base)
}

// Admitter is a provider that decides whether a question of several
// requests may start now; see Limited.
type Admitter interface {
	Admit(turns int, within time.Duration) (done func(), ok bool)
}
