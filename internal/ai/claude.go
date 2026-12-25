package ai

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// Claude calls Anthropic's Messages API with tool use. Thinking and effort
// are left at each model's default, as not every model takes the same ones.
type Claude struct {
	key, model, base string
	client           *http.Client
}

const (
	claudeVersion = "2026-10-21"
	// claudeMaxTokens is room for one turn, the model's thinking included.
	claudeMaxTokens = 16000
)

func (c *Claude) Name() string { return "claude" }

type cMessage struct {
	Role    string            `json:"role"`
	Content []json.RawMessage `json:"content"`
}

type cText struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type cToolUse struct {
	Type  string         `json:"type"`
	ID    string         `json:"id"`
	Name  string         `json:"name"`
	Input map[string]any `json:"input"`
}

type cToolResult struct {
	Type      string `json:"type"`
	ToolUseID string `json:"tool_use_id"`
	Content   string `json:"content"`
	IsError   bool   `json:"is_error,omitempty"`
}

type cTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"input_schema"`
}

type cRequest struct {
	Model     string     `json:"model"`
	MaxTokens int        `json:"max_tokens"`
	System    string     `json:"system,omitempty"`
	Messages  []cMessage `json:"messages"`
	Tools     []cTool    `json:"tools,omitempty"`
}

type cReply struct {
	Content     []json.RawMessage `json:"content"`
	StopReason  string            `json:"stop_reason"`
	StopDetails *struct {
		Category string `json:"category"`
	} `json:"stop_details"`
	Error *struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

func (c *Claude) Send(ctx context.Context, req Request) (Message, error) {
	body := cRequest{Model: c.model, MaxTokens: claudeMaxTokens, System: req.System}
	for _, m := range req.Messages {
		msg, err := claudeMessage(m)
		if err != nil {
			return Message{}, err
		}
		body.Messages = append(body.Messages, msg)
	}
	for _, t := range req.Tools {
		schema := t.Parameters
		if schema == nil { // required, even for a tool without parameters
			schema = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		body.Tools = append(body.Tools, cTool{Name: t.Name, Description: t.Description, InputSchema: schema})
	}
	b, err := json.Marshal(body)
	if err != nil {
		return Message{}, err
	}
	status, raw, err := postJSON(ctx, c.client, "claude", c.base+"/v1/messages",
		map[string]string{"x-api-key": c.key, "anthropic-version": claudeVersion}, b)
	if err != nil {
		return Message{}, err
	}
	var reply cReply
	jsonErr := json.Unmarshal(raw, &reply)
	if status != http.StatusOK {
		msg := http.StatusText(status)
		if jsonErr == nil && reply.Error != nil && reply.Error.Message != "" {
			msg = reply.Error.Message
		}
		return Message{}, claudeError(status, strings.ReplaceAll(msg, c.key, "[key]"))
	}
	if jsonErr != nil {
		return Message{}, fmt.Errorf("claude: bad reply: %w", jsonErr)
	}
	return reply.message()
}

func claudeMessage(m Message) (cMessage, error) {
	out := cMessage{Role: "user"}
	add := func(block any) error {
		b, err := json.Marshal(block)
		out.Content = append(out.Content, b)
		return err
	}
	switch m.Role {
	case RoleUser:
		return out, add(cText{"text", m.Text})
	case RoleModel:
		out.Role = "assistant"
		// Send the model's own blocks back unchanged: its thinking blocks
		// are signed, and a changed one is refused.
		if len(m.Raw) > 0 && json.Unmarshal(m.Raw, &out.Content) == nil {
			return out, nil
		}
		out.Content = nil
		if m.Text != "" {
			if err := add(cText{"text", m.Text}); err != nil {
				return out, err
			}
		}
		for _, call := range m.Calls {
			input := call.Args
			if input == nil {
				input = map[string]any{}
			}
			if err := add(cToolUse{"tool_use", call.ID, call.Name, input}); err != nil {
				return out, err
			}
		}
		return out, nil
	case RoleTool:
		// All results of one turn go in one message.
		for _, r := range m.Results {
			res := cToolResult{Type: "tool_result", ToolUseID: r.CallID, Content: r.Error, IsError: r.Error != ""}
			if !res.IsError {
				v, err := json.Marshal(r.Value)
				if err != nil {
					return out, err
				}
				res.Content = string(v)
			}
			if err := add(res); err != nil {
				return out, err
			}
		}
		return out, nil
	}
	return out, fmt.Errorf("unknown role %q", m.Role)
}

func claudeError(status int, msg string) error {
	// An account without credit can also be told so in a plain 400, with
	// nothing but the text to know it by.
	if status == http.StatusBadRequest && strings.Contains(strings.ToLower(msg), "credit balance") {
		status = http.StatusPaymentRequired
	}
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return fmt.Errorf("%w: %s", ErrAuth, msg)
	case http.StatusPaymentRequired:
		return fmt.Errorf("%w: %s", ErrBilling, msg)
	case http.StatusNotFound:
		return fmt.Errorf("%w (%s)", ErrModel, msg)
	case http.StatusBadRequest:
		return fmt.Errorf("%w: %s", ErrRequest, msg)
	case http.StatusTooManyRequests:
		return fmt.Errorf("%w: %s", ErrRateLimited, msg)
	case http.StatusServiceUnavailable, 529: // 529: overloaded
		return fmt.Errorf("%w: %s", ErrBusy, msg)
	}
	return fmt.Errorf("claude: %d %s", status, msg)
}

func (r cReply) message() (Message, error) {
	// Tools run only after a turn that ended with "tool_use": a turn that
	// was cut off or refused can hold half a call.
	switch r.StopReason {
	case "end_turn", "stop_sequence", "tool_use":
	case "refusal":
		category := "no reason given"
		if r.StopDetails != nil && r.StopDetails.Category != "" {
			category = r.StopDetails.Category
		}
		return Message{}, fmt.Errorf("%w (%s)", ErrRefused, category)
	case "max_tokens", "model_context_window_exceeded":
		// Half an answer could read as a whole one: say so instead.
		return Message{}, fmt.Errorf("claude: the answer was cut off (%s)", r.StopReason)
	default:
		return Message{}, fmt.Errorf("claude: unexpected stop reason %q", r.StopReason)
	}
	out := Message{Role: RoleModel}
	out.Raw, _ = json.Marshal(r.Content)
	for _, raw := range r.Content {
		var b struct {
			Type  string         `json:"type"`
			Text  string         `json:"text"`
			ID    string         `json:"id"`
			Name  string         `json:"name"`
			Input map[string]any `json:"input"`
		}
		if err := json.Unmarshal(raw, &b); err != nil {
			return Message{}, fmt.Errorf("claude: bad reply: %w", err)
		}
		switch b.Type { // others, such as thinking, are not part of the answer
		case "text":
			out.Text += b.Text
		case "tool_use":
			if r.StopReason == "tool_use" {
				out.Calls = append(out.Calls, Call{ID: b.ID, Name: b.Name, Args: b.Input})
			}
		}
	}
	if out.Text == "" && len(out.Calls) == 0 {
		return Message{}, fmt.Errorf("claude: empty answer (stop reason %s)", r.StopReason)
	}
	return out, nil
}
