package ai

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

// TestLive calls the real API with one tool round trip. It runs only
// with AI_LIVE_KEY and AI_LIVE_MODEL set, so normal runs never call a provider:
//
//	AI_LIVE_PROVIDER=claude AI_LIVE_KEY=... AI_LIVE_MODEL=... go test -run Live ./internal/ai
func TestLive(t *testing.T) {
	key, model := os.Getenv("AI_LIVE_KEY"), os.Getenv("AI_LIVE_MODEL")
	if key == "" || model == "" {
		t.Skip("AI_LIVE_KEY and AI_LIVE_MODEL not set")
	}
	provider := os.Getenv("AI_LIVE_PROVIDER")
	if provider == "" {
		provider = "gemini"
	}
	p, err := New(Config{Provider: provider, APIKey: key, Model: model, Timeout: 90 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	tools := []Tool{{Name: "job_count", Description: "How many jobs an application has.",
		Parameters: map[string]any{"type": "object", "properties": map[string]any{
			"app": map[string]any{"type": "string", "description": "application name"}}, "required": []string{"app"}}}}
	msgs := []Message{{Role: RoleUser, Text: "How many jobs does application billing have? Use the tool."}}
	ctx := context.Background()
	m, err := p.Send(ctx, Request{System: "Answer in one short sentence.", Messages: msgs, Tools: tools})
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Calls) != 1 || m.Calls[0].Name != "job_count" || m.Calls[0].Args["app"] != "billing" {
		t.Fatalf("expected a job_count call for billing, got %+v", m)
	}
	msgs = append(msgs, m, Message{Role: RoleTool, Results: []Result{{CallID: m.Calls[0].ID, Name: "job_count", Value: 42}}})
	m, err = p.Send(ctx, Request{System: "Answer in one short sentence.", Messages: msgs, Tools: tools})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("answer: %s", m.Text)
	if !strings.Contains(m.Text, "42") {
		t.Fatalf("answer does not use the tool result: %q", m.Text)
	}
}
