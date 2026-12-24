package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// Gemini calls Google's generateContent REST API with function calling.
type Gemini struct {
	key, model, base string
	client           *http.Client
	retryWait        time.Duration // before the one retry after a 503
}

func (g *Gemini) Name() string { return "gemini" }

type gPart struct {
	Text             string     `json:"text,omitempty"`
	FunctionCall     *gCall     `json:"functionCall,omitempty"`
	FunctionResponse *gResponse `json:"functionResponse,omitempty"`
	ThoughtSignature string     `json:"thoughtSignature,omitempty"`
	Thought          bool       `json:"thought,omitempty"`
}

type gCall struct {
	ID   string         `json:"id,omitempty"`
	Name string         `json:"name"`
	Args map[string]any `json:"args,omitempty"`
}

type gResponse struct {
	ID       string         `json:"id,omitempty"`
	Name     string         `json:"name"`
	Response map[string]any `json:"response"`
}

type gContent struct {
	Role  string            `json:"role,omitempty"`
	Parts []json.RawMessage `json:"parts"`
}

type gDecl struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters,omitempty"`
}

type gRequest struct {
	SystemInstruction *gContent  `json:"systemInstruction,omitempty"`
	Contents          []gContent `json:"contents"`
	Tools             []struct {
		FunctionDeclarations []gDecl `json:"functionDeclarations"`
	} `json:"tools,omitempty"`
}

type gReply struct {
	Candidates []struct {
		Content      gContent `json:"content"`
		FinishReason string   `json:"finishReason"`
	} `json:"candidates"`
	PromptFeedback *struct {
		BlockReason string `json:"blockReason"`
	} `json:"promptFeedback"`
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Status  string `json:"status"`
	} `json:"error"`
}

func part(p gPart) json.RawMessage {
	b, _ := json.Marshal(p)
	return b
}

func (g *Gemini) Send(ctx context.Context, req Request) (Message, error) {
	var body gRequest
	if req.System != "" {
		body.SystemInstruction = &gContent{Parts: []json.RawMessage{part(gPart{Text: req.System})}}
	}
	for _, m := range req.Messages {
		switch m.Role {
		case RoleUser:
			body.Contents = append(body.Contents, gContent{Role: "user", Parts: []json.RawMessage{part(gPart{Text: m.Text})}})
		case RoleModel:
			// Send the model's own parts back unchanged: they carry thought
			// signatures that Gemini checks.
			if len(m.Raw) > 0 {
				var c gContent
				if err := json.Unmarshal(m.Raw, &c); err == nil {
					c.Role = "model"
					body.Contents = append(body.Contents, c)
					continue
				}
			}
			c := gContent{Role: "model"}
			if m.Text != "" {
				c.Parts = append(c.Parts, part(gPart{Text: m.Text}))
			}
			for _, call := range m.Calls {
				c.Parts = append(c.Parts, part(gPart{FunctionCall: &gCall{ID: call.ID, Name: call.Name, Args: call.Args}}))
			}
			body.Contents = append(body.Contents, c)
		case RoleTool:
			c := gContent{Role: "user"}
			for _, r := range m.Results {
				resp := map[string]any{"result": r.Value}
				if r.Error != "" {
					resp = map[string]any{"error": r.Error}
				}
				c.Parts = append(c.Parts, part(gPart{FunctionResponse: &gResponse{ID: r.CallID, Name: r.Name, Response: resp}}))
			}
			body.Contents = append(body.Contents, c)
		default:
			return Message{}, fmt.Errorf("unknown role %q", m.Role)
		}
	}
	if len(req.Tools) > 0 {
		body.Tools = make([]struct {
			FunctionDeclarations []gDecl `json:"functionDeclarations"`
		}, 1)
		for _, t := range req.Tools {
			body.Tools[0].FunctionDeclarations = append(body.Tools[0].FunctionDeclarations,
				gDecl{Name: t.Name, Description: t.Description, Parameters: t.Parameters})
		}
	}
	b, err := json.Marshal(body)
	if err != nil {
		return Message{}, err
	}
	// A 503 (overloaded) is often gone a moment later: try once more.
	status, raw, err := g.post(ctx, b)
	if err == nil && status == http.StatusServiceUnavailable {
		select {
		case <-ctx.Done():
			return Message{}, ctx.Err()
		case <-time.After(g.retryWait):
		}
		status, raw, err = g.post(ctx, b)
	}
	if err != nil {
		return Message{}, err
	}
	var reply gReply
	jsonErr := json.Unmarshal(raw, &reply)
	if status != http.StatusOK {
		msg := http.StatusText(status)
		if jsonErr == nil && reply.Error != nil && reply.Error.Message != "" {
			msg = reply.Error.Message
		}
		switch status {
		case http.StatusServiceUnavailable:
			return Message{}, fmt.Errorf("%w: %s", ErrBusy, msg)
		case http.StatusTooManyRequests:
			return Message{}, fmt.Errorf("%w: %s", ErrRateLimited, msg)
		case http.StatusUnauthorized, http.StatusForbidden:
			return Message{}, fmt.Errorf("%w: %s", ErrAuth, msg)
		}
		if status == http.StatusBadRequest && reply.Error != nil && reply.Error.Status == "INVALID_ARGUMENT" &&
			bytes.Contains(bytes.ToLower(raw), []byte("api key")) {
			return Message{}, fmt.Errorf("%w: %s", ErrAuth, msg)
		}
		return Message{}, fmt.Errorf("gemini: %d %s", status, msg)
	}
	if jsonErr != nil {
		return Message{}, fmt.Errorf("gemini: bad reply: %w", jsonErr)
	}
	if reply.PromptFeedback != nil && reply.PromptFeedback.BlockReason != "" {
		return Message{}, fmt.Errorf("%w (%s)", ErrRefused, reply.PromptFeedback.BlockReason)
	}
	if len(reply.Candidates) == 0 {
		return Message{}, fmt.Errorf("gemini: no answer")
	}
	cand := reply.Candidates[0]
	switch cand.FinishReason {
	case "SAFETY", "PROHIBITED_CONTENT", "BLOCKLIST", "SPII", "RECITATION":
		return Message{}, fmt.Errorf("%w (%s)", ErrRefused, cand.FinishReason)
	case "MAX_TOKENS":
		// Half an answer could read as a whole one: say so instead.
		return Message{}, fmt.Errorf("gemini: the answer was cut off (MAX_TOKENS)")
	case "MALFORMED_FUNCTION_CALL", "UNEXPECTED_TOOL_CALL", "MISSING_THOUGHT_SIGNATURE":
		return Message{}, fmt.Errorf("gemini: bad tool call (%s)", cand.FinishReason)
	}
	out := Message{Role: RoleModel}
	out.Raw, _ = json.Marshal(gContent{Role: "model", Parts: cand.Content.Parts})
	for _, p := range cand.Content.Parts {
		var gp gPart
		if err := json.Unmarshal(p, &gp); err != nil {
			continue
		}
		switch {
		case gp.FunctionCall != nil:
			out.Calls = append(out.Calls, Call{ID: gp.FunctionCall.ID, Name: gp.FunctionCall.Name, Args: gp.FunctionCall.Args})
		case gp.Thought:
			// thinking summaries are not part of the answer
		case gp.Text != "":
			out.Text += gp.Text
		}
	}
	if out.Text == "" && len(out.Calls) == 0 {
		return Message{}, fmt.Errorf("gemini: empty answer (finish reason %s)", cand.FinishReason)
	}
	return out, nil
}

// post sends one request and returns the status and body.
func (g *Gemini) post(ctx context.Context, body []byte) (int, []byte, error) {
	u := g.base + "/models/" + url.PathEscape(g.model) + ":generateContent"
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	hr.Header.Set("Content-Type", "application/json")
	hr.Header.Set("x-goog-api-key", g.key) // a header, so the key never shows up in URLs or logs
	res, err := g.client.Do(hr)
	if err != nil {
		return 0, nil, fmt.Errorf("gemini: %w", err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if err != nil {
		return 0, nil, fmt.Errorf("gemini: %w", err)
	}
	return res.StatusCode, raw, nil
}
