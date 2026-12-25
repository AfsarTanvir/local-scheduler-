package ai

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// OpenAI calls the Responses API with function calling. Nothing is stored
// there for later turns (store: false), so each request carries the whole
// conversation. Reasoning effort is left at each model's default.
type OpenAI struct {
	key, model, base string
	client           *http.Client
}

// openaiMaxTokens is room for one turn, the model's reasoning included.
const openaiMaxTokens = 25000

func (o *OpenAI) Name() string { return "openai" }

type oText struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type oCall struct {
	Type      string `json:"type"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"` // JSON
}

type oOutput struct {
	Type   string `json:"type"`
	CallID string `json:"call_id"`
	Output string `json:"output"` // JSON
}

type oTool struct {
	Type        string         `json:"type"`
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
	// Strict mode needs every parameter to be required; ours are mostly
	// optional. Left out, the API would try strict mode.
	Strict bool `json:"strict"`
}

type oRequest struct {
	Model           string            `json:"model"`
	Instructions    string            `json:"instructions,omitempty"`
	Input           []json.RawMessage `json:"input"`
	Tools           []oTool           `json:"tools,omitempty"`
	MaxOutputTokens int               `json:"max_output_tokens"`
	Store           bool              `json:"store"`
}

type oError struct {
	Type    string `json:"type"`
	Code    any    `json:"code"` // a string or null
	Message string `json:"message"`
}

type oReply struct {
	Status            string            `json:"status"`
	Output            []json.RawMessage `json:"output"`
	IncompleteDetails *struct {
		Reason string `json:"reason"`
	} `json:"incomplete_details"`
	Error *oError `json:"error"`
}

func (o *OpenAI) Send(ctx context.Context, req Request) (Message, error) {
	body := oRequest{Model: o.model, Instructions: req.System, MaxOutputTokens: openaiMaxTokens}
	for _, m := range req.Messages {
		items, err := openaiItems(m)
		if err != nil {
			return Message{}, err
		}
		body.Input = append(body.Input, items...)
	}
	for _, t := range req.Tools {
		schema := t.Parameters
		if schema == nil {
			schema = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		body.Tools = append(body.Tools, oTool{Type: "function", Name: t.Name, Description: t.Description, Parameters: schema})
	}
	b, err := json.Marshal(body)
	if err != nil {
		return Message{}, err
	}
	status, raw, err := postJSON(ctx, o.client, "openai", o.base+"/responses", map[string]string{"Authorization": "Bearer " + o.key}, b)
	if err != nil {
		return Message{}, err
	}
	if status != http.StatusOK {
		// Not an oReply: here "status" is a number.
		var e struct {
			Error oError `json:"error"`
		}
		if json.Unmarshal(raw, &e) != nil || e.Error.Message == "" {
			e.Error.Message = http.StatusText(status)
		}
		return Message{}, o.error(status, e.Error)
	}
	var reply oReply
	if err := json.Unmarshal(raw, &reply); err != nil {
		return Message{}, fmt.Errorf("openai: bad reply: %w", err)
	}
	return o.message(reply)
}

// openaiItems returns the input items of one message.
func openaiItems(m Message) (items []json.RawMessage, err error) {
	add := func(item any) {
		b, e := json.Marshal(item)
		if e != nil {
			err = e
		}
		items = append(items, b)
	}
	switch m.Role {
	case RoleUser:
		add(oText{"user", m.Text})
	case RoleModel:
		// Send the model's own items back unchanged: its encrypted reasoning
		// is checked, and needed to go on after a tool call.
		if len(m.Raw) > 0 && json.Unmarshal(m.Raw, &items) == nil {
			return items, nil
		}
		items = nil
		if m.Text != "" {
			add(oText{"assistant", m.Text})
		}
		for _, call := range m.Calls {
			args := []byte("{}")
			if call.Args != nil {
				if args, err = json.Marshal(call.Args); err != nil {
					return nil, err
				}
			}
			add(oCall{"function_call", call.ID, call.Name, string(args)})
		}
	case RoleTool:
		for _, r := range m.Results {
			v := r.Value
			if r.Error != "" { // there is no field for a failed call
				v = map[string]string{"error": r.Error}
			}
			out, e := json.Marshal(v)
			if e != nil {
				return nil, e
			}
			add(oOutput{"function_call_output", r.CallID, string(out)})
		}
	default:
		return nil, fmt.Errorf("unknown role %q", m.Role)
	}
	return items, err
}

func (o *OpenAI) error(status int, e oError) error {
	// Error texts can end up in a log or an answer; some name the key.
	msg := strings.ReplaceAll(e.Message, o.key, "[key]")
	code, _ := e.Code.(string)
	switch {
	case code == "model_not_found":
		return fmt.Errorf("%w (%s)", ErrModel, msg)
	case status == http.StatusUnauthorized, status == http.StatusForbidden:
		return ErrAuth // without the text: it shows part of the key
	case status == http.StatusNotFound:
		return fmt.Errorf("%w (%s)", ErrModel, msg)
	case status == http.StatusTooManyRequests:
		// Also the status for an account without credit or over its spend
		// limit, where trying again later does not help.
		if e.Type == "insufficient_quota" || code == "insufficient_quota" || code == "credit_balance_exhausted" ||
			strings.HasSuffix(code, "_spend_limit_exceeded") || strings.HasSuffix(code, "_usage_limit_exceeded") {
			return ErrBilling
		}
		// Without the text here too: it can name the organization the key
		// belongs to.
		return ErrRateLimited
	case status == http.StatusServiceUnavailable:
		return ErrBusy
	}
	return fmt.Errorf("openai: %d %s", status, msg)
}

func (o *OpenAI) message(r oReply) (Message, error) {
	// Tools run only after a completed turn: another can hold half a call.
	switch r.Status {
	case "completed":
	case "incomplete":
		reason := "no reason given"
		if r.IncompleteDetails != nil && r.IncompleteDetails.Reason != "" {
			reason = r.IncompleteDetails.Reason
		}
		if reason == "content_filter" {
			return Message{}, fmt.Errorf("%w (%s)", ErrRefused, reason)
		}
		// Half an answer could read as a whole one: say so instead.
		return Message{}, fmt.Errorf("openai: the answer was cut off (%s)", reason)
	default:
		msg := ""
		if r.Error != nil {
			msg = strings.ReplaceAll(r.Error.Message, o.key, "[key]")
		}
		return Message{}, fmt.Errorf("openai: unexpected status %q %s", r.Status, msg)
	}
	out := Message{Role: RoleModel}
	out.Raw, _ = json.Marshal(r.Output)
	var commentary string
	for _, raw := range r.Output {
		var item struct {
			Type      string `json:"type"`
			Phase     string `json:"phase"`
			CallID    string `json:"call_id"`
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
			Content   []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		}
		if err := json.Unmarshal(raw, &item); err != nil {
			return Message{}, fmt.Errorf("openai: bad reply: %w", err)
		}
		switch item.Type { // others, such as reasoning, are not part of the answer
		case "message":
			for _, c := range item.Content {
				switch {
				case c.Type == "refusal":
					return Message{}, ErrRefused
				case c.Type == "output_text" && item.Phase == "commentary":
					commentary += c.Text // said on the way to the answer
				case c.Type == "output_text":
					out.Text += c.Text
				}
			}
		case "function_call":
			call := Call{ID: item.CallID, Name: item.Name}
			if item.Arguments != "" {
				if err := json.Unmarshal([]byte(item.Arguments), &call.Args); err != nil {
					return Message{}, fmt.Errorf("openai: bad tool call: %w", err)
				}
			}
			out.Calls = append(out.Calls, call)
		}
	}
	if out.Text == "" {
		out.Text = commentary
	}
	if out.Text == "" && len(out.Calls) == 0 {
		return Message{}, fmt.Errorf("openai: empty answer")
	}
	return out, nil
}
