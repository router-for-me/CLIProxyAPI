package executor

import (
	"context"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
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

func TestAntigravityContentProfileUsesStableSessionIDs(t *testing.T) {
	auth := &cliproxyauth.Auth{ID: t.Name(), RegistrationEpoch: 1, Provider: "antigravity", Metadata: map[string]any{"project_id": "project-1"}}
	cfg := &config.Config{Antigravity: config.AntigravityConfig{ClientProfile: "cli", ContentProfile: "agy"}}
	firstPayload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"first"}]}]}}`)
	_, firstBody, errFirst := (&AntigravityExecutor{cfg: cfg}).buildRequestDoc(context.Background(), auth, "token", "gemini-3-flash", ojson.NewDoc(firstPayload), true, "", "https://example.com")
	if errFirst != nil {
		t.Fatal(errFirst)
	}
	first := ojson.GetBytes(firstBody, "request.labels")
	sessionID := ojson.GetBytes(firstBody, "request.sessionId").String()
	secondPayload := []byte(`{"request":{"sessionId":"` + sessionID + `","contents":[{"role":"user","parts":[{"text":"second"}]}]}}`)
	_, secondBody, errSecond := (&AntigravityExecutor{cfg: cfg}).buildRequestDoc(context.Background(), auth, "token", "gemini-3-flash", ojson.NewDoc(secondPayload), true, "", "https://example.com")
	if errSecond != nil {
		t.Fatal(errSecond)
	}
	second := ojson.GetBytes(secondBody, "request.labels")
	if got := second.Get("cascade_id").String(); got != first.Get("cascade_id").String() {
		t.Fatalf("content-profile follow-up cascade = %q, want %q", got, first.Get("cascade_id").String())
	}
	if got := second.Get("trajectory_id").String(); got != first.Get("trajectory_id").String() {
		t.Fatalf("content-profile follow-up trajectory = %q, want %q", got, first.Get("trajectory_id").String())
	}
}

func TestAntigravityContentProfilePrefersDerivedSession(t *testing.T) {
	auth := &cliproxyauth.Auth{ID: t.Name(), RegistrationEpoch: 1, Provider: "antigravity", Metadata: map[string]any{"project_id": "project-1"}}
	cfg := &config.Config{Antigravity: config.AntigravityConfig{ClientProfile: "cli", ContentProfile: "agy"}}
	build := func(bodySessionID, derived string) ojson.Result {
		payload := []byte(`{"request":{"sessionId":"` + bodySessionID + `","contents":[{"role":"user","parts":[{"text":"hello"}]}]}}`)
		_, body, errBuild := (&AntigravityExecutor{cfg: cfg}).buildRequestDoc(context.Background(), auth, "token", "gemini-3-flash", ojson.NewDoc(payload), true, "", "https://example.com", derived)
		if errBuild != nil {
			t.Fatal(errBuild)
		}
		return ojson.GetBytes(body, "request.labels")
	}
	a := build("shared-body", "canonical-a")
	b := build("shared-body", "canonical-b")
	if a.Get("cascade_id").String() == b.Get("cascade_id").String() {
		t.Fatalf("different canonical sessions share a cascade: %s", a.Get("cascade_id").String())
	}
	c := build("other-body", "canonical-a")
	if c.Get("cascade_id").String() != a.Get("cascade_id").String() {
		t.Fatalf("canonical session should win over the body session: %q vs %q", a.Get("cascade_id").String(), c.Get("cascade_id").String())
	}
}

func TestAntigravityContentProfileKeepsWireSessionThroughEnrichment(t *testing.T) {
	auth := &cliproxyauth.Auth{ID: t.Name(), RegistrationEpoch: 1, Provider: "antigravity", Metadata: map[string]any{"project_id": "project-1"}}
	cfg := &config.Config{Antigravity: config.AntigravityConfig{ClientProfile: "cli", ContentProfile: "agy"}}
	firstPayload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"first"}]}]}}`)
	_, firstBody, errFirst := (&AntigravityExecutor{cfg: cfg}).buildRequestDoc(context.Background(), auth, "token", "gemini-3-flash", ojson.NewDoc(firstPayload), true, "", "https://example.com")
	if errFirst != nil {
		t.Fatal(errFirst)
	}
	first := ojson.GetBytes(firstBody, "request.labels")
	wire := ojson.GetBytes(firstBody, "request.sessionId").String()
	secondPayload := []byte(`{"request":{"sessionId":"` + wire + `","contents":[{"role":"user","parts":[{"text":"second"}]}]}}`)
	info, okInfo := cliproxysession.ExtractSessionInfo(nil, secondPayload, nil)
	if !okInfo || info.SessionID == "" {
		t.Fatalf("could not derive the enriched canonical session from the follow-up")
	}
	derived := helps.AntigravitySessionIDForCanonicalSession(auth.ID, cliproxysession.BoundSessionIdentity(info.SessionID))
	_, secondBody, errSecond := (&AntigravityExecutor{cfg: cfg}).buildRequestDoc(context.Background(), auth, "token", "gemini-3-flash", ojson.NewDoc(secondPayload), true, "", "https://example.com", derived)
	if errSecond != nil {
		t.Fatal(errSecond)
	}
	second := ojson.GetBytes(secondBody, "request.labels")
	if got := second.Get("cascade_id").String(); got != first.Get("cascade_id").String() {
		t.Fatalf("enriched follow-up cascade = %q, want %q (wire %s)", got, first.Get("cascade_id").String(), wire)
	}
	if got := second.Get("trajectory_id").String(); got != first.Get("trajectory_id").String() {
		t.Fatalf("enriched follow-up trajectory = %q, want %q", got, first.Get("trajectory_id").String())
	}
}
