package executor

import (
	"context"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func antigravityContentProfilePayload() []byte {
	return []byte(`{
		"request": {
			"systemInstruction": {"role": "user", "parts": [{"text": "You are a test agent."}]},
			"contents": [{"role": "user", "parts": [{"text": "hello"}]}]
		}
	}`)
}

func TestAntigravityContentProfileRendersAGYSystemPrompt(t *testing.T) {
	auth := &cliproxyauth.Auth{ID: t.Name(), Provider: "antigravity", Metadata: map[string]any{"project_id": "project-1"}}
	e := &AntigravityExecutor{cfg: &config.Config{Antigravity: config.AntigravityConfig{ClientProfile: "cli", ContentProfile: "agy"}}}
	_, body, errBuild := e.buildRequestDoc(context.Background(), auth, "token", "gemini-3-flash", ojson.NewDoc(antigravityContentProfilePayload()), true, "", "https://example.com")
	if errBuild != nil {
		t.Fatal(errBuild)
	}
	text := ojson.GetBytes(body, "request.systemInstruction.parts.0.text").String()
	for _, want := range []string{
		"<System Prompt>\nYou are a test agent.\n</System Prompt>",
		"<mcp_servers>",
		"<communication_style>",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("system prompt is missing %q: %s", want, text)
		}
	}
	if strings.Contains(text, "<user_information>") {
		t.Fatalf("system prompt must not include <user_information>: %s", text)
	}
}

func TestAntigravityContentProfileOffKeepsSystemPrompt(t *testing.T) {
	auth := &cliproxyauth.Auth{ID: t.Name(), Provider: "antigravity", Metadata: map[string]any{"project_id": "project-1"}}
	e := &AntigravityExecutor{}
	_, body, errBuild := e.buildRequestDoc(context.Background(), auth, "token", "gemini-3-flash", ojson.NewDoc(antigravityContentProfilePayload()), true, "", "https://example.com")
	if errBuild != nil {
		t.Fatal(errBuild)
	}
	if got := ojson.GetBytes(body, "request.systemInstruction.parts.0.text").String(); got != "You are a test agent." {
		t.Fatalf("system prompt changed without the content profile: %q", got)
	}
}

func TestAntigravityContentProfileSkipsContinuation(t *testing.T) {
	auth := &cliproxyauth.Auth{ID: t.Name(), Provider: "antigravity", Metadata: map[string]any{"project_id": "project-1"}}
	e := &AntigravityExecutor{cfg: &config.Config{Antigravity: config.AntigravityConfig{ClientProfile: "cli", ContentProfile: "agy"}}}
	payload := []byte(`{
		"request": {
			"continuationToken": "token-1",
			"systemInstruction": {"role": "user", "parts": [{"text": "You are a test agent."}]},
			"contents": [{"role": "user", "parts": [{"text": "hello"}]}]
		}
	}`)
	_, body, errBuild := e.buildRequestDoc(context.Background(), auth, "token", "gemini-3-flash", ojson.NewDoc(payload), true, "", "https://example.com")
	if errBuild != nil {
		t.Fatal(errBuild)
	}
	if got := ojson.GetBytes(body, "request.systemInstruction.parts.0.text").String(); got != "You are a test agent." {
		t.Fatalf("continuation request system prompt changed: %q", got)
	}
}

func TestAntigravityContentProfileSkipsClaudeModels(t *testing.T) {
	auth := &cliproxyauth.Auth{ID: t.Name(), Provider: "antigravity", Metadata: map[string]any{"project_id": "project-1"}}
	e := &AntigravityExecutor{cfg: &config.Config{Antigravity: config.AntigravityConfig{ClientProfile: "cli", ContentProfile: "agy"}}}
	_, body, errBuild := e.buildRequestDoc(context.Background(), auth, "token", "claude-sonnet-4-6", ojson.NewDoc(antigravityContentProfilePayload()), true, "", "https://example.com")
	if errBuild != nil {
		t.Fatal(errBuild)
	}
	if got := ojson.GetBytes(body, "request.systemInstruction.parts.0.text").String(); got != "You are a test agent." {
		t.Fatalf("claude model system prompt changed: %q", got)
	}
}
