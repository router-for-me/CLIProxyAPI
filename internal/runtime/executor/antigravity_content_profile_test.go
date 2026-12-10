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
		"<System Prompt>\nYou are a test agent.",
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

func TestAntigravityContentProfileWrapsTools(t *testing.T) {
	auth := &cliproxyauth.Auth{ID: t.Name(), RegistrationEpoch: 1, Provider: "antigravity", Metadata: map[string]any{"project_id": "project-1"}}
	cfg := &config.Config{Antigravity: config.AntigravityConfig{ClientProfile: "cli", ContentProfile: "agy"}}
	payload := []byte(`{
		"request": {
			"systemInstruction": {"role": "user", "parts": [{"text": "You are a test agent."}]},
			"contents": [{"role": "user", "parts": [{"text": "hello"}]}],
			"tools": [{"functionDeclarations": [
				{"name": "read", "description": "Read a file. More detail.", "parameters": {"type": "OBJECT", "properties": {"path": {"type": "STRING"}}, "required": ["path"]}}
			]}]
		}
	}`)
	_, body, errBuild := (&AntigravityExecutor{cfg: cfg}).buildRequestDoc(context.Background(), auth, "token", "gemini-3-flash", ojson.NewDoc(payload), true, "", "https://example.com")
	if errBuild != nil {
		t.Fatal(errBuild)
	}
	decls := ojson.GetBytes(body, "request.tools.0.functionDeclarations")
	if len(decls.Array()) != 1 || decls.Get("0.name").String() != "call_mcp_tool" {
		t.Fatalf("tools should be replaced by call_mcp_tool: %s", ojson.GetBytes(body, "request.tools").Raw)
	}
	text := ojson.GetBytes(body, "request.systemInstruction.parts.0.text").String()
	for _, want := range []string{
		"## MCP tool reference",
		"- tools.read(path: string) — Read a file.",
		"# tools\nEager:\nread",
		"send_message, manage_task, list_resources, read_resource are disabled",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("system prompt is missing %q: %s", want, text)
		}
	}
}

func TestAntigravityContentProfileRewritesHistory(t *testing.T) {
	auth := &cliproxyauth.Auth{ID: t.Name(), RegistrationEpoch: 1, Provider: "antigravity", Metadata: map[string]any{"project_id": "project-1"}}
	cfg := &config.Config{Antigravity: config.AntigravityConfig{ClientProfile: "cli", ContentProfile: "agy"}}
	payload := []byte(`{
		"request": {
			"contents": [
				{"role": "model", "parts": [{"functionCall": {"id": "call_1", "name": "read", "args": {"path": "a.txt"}}}]},
				{"role": "user", "parts": [{"functionResponse": {"id": "call_1", "name": "read", "response": {"result": "ok"}}}]}
			],
			"tools": [{"functionDeclarations": [{"name": "read", "description": "Read a file.", "parameters": {"type": "OBJECT", "properties": {"path": {"type": "STRING"}}, "required": ["path"]}}]}]
		}
	}`)
	_, body, errBuild := (&AntigravityExecutor{cfg: cfg}).buildRequestDoc(context.Background(), auth, "token", "gemini-3-flash", ojson.NewDoc(payload), true, "", "https://example.com")
	if errBuild != nil {
		t.Fatal(errBuild)
	}
	call := ojson.GetBytes(body, "request.contents.0.parts.0.functionCall")
	if call.Get("name").String() != "call_mcp_tool" || call.Get("args.ToolName").String() != "read" || call.Get("args.Arguments.path").String() != "a.txt" {
		t.Fatalf("history call was not wrapped: %s", call.Raw)
	}
	result := ojson.GetBytes(body, "request.contents.1.parts.0.functionResponse")
	if result.Get("name").String() != "call_mcp_tool" || result.Get("response.output").String() != "ok" {
		t.Fatalf("history result was not wrapped: %s", result.Raw)
	}
}

func TestAntigravityAGYResponseMappingGate(t *testing.T) {
	cfg := &config.Config{Antigravity: config.AntigravityConfig{ClientProfile: "cli", ContentProfile: "agy"}}
	agent := []byte(`{"requestType":"custom_agent","request":{"contents":[]}}`)
	search := []byte(`{"requestType":"web_search","request":{"contents":[]}}`)
	if !antigravityAGYResponseMappingEnabled(cfg, "gemini-3-flash", agent) {
		t.Fatal("agent Gemini request should map responses")
	}
	if antigravityAGYResponseMappingEnabled(cfg, "gemini-3-flash", search) {
		t.Fatal("web_search request must not map responses")
	}
	if antigravityAGYResponseMappingEnabled(cfg, "claude-sonnet-4-6", agent) {
		t.Fatal("claude model must not map responses")
	}
	if antigravityAGYResponseMappingEnabled(&config.Config{}, "gemini-3-flash", agent) {
		t.Fatal("profile off must not map responses")
	}
}

func TestAntigravityContentProfileRewritesContents(t *testing.T) {
	auth := &cliproxyauth.Auth{ID: t.Name(), RegistrationEpoch: 1, Provider: "antigravity", Metadata: map[string]any{"project_id": "project-1"}}
	cfg := &config.Config{Antigravity: config.AntigravityConfig{ClientProfile: "cli", ContentProfile: "agy"}}
	payload := []byte(`{
		"request": {
			"contents": [
				{"role": "user", "parts": [{"text": "hello"}]},
				{"role": "model", "parts": [{"functionCall": {"id": "call_1", "name": "read", "args": {"path": "a"}}}]},
				{"role": "user", "parts": [{"functionResponse": {"id": "call_1", "name": "read", "response": {"result": "ok"}}}, {"text": "next"}]}
			],
			"tools": [{"functionDeclarations": [{"name": "read", "description": "Read.", "parameters": {"type": "OBJECT", "properties": {"path": {"type": "STRING"}}, "required": ["path"]}}]}]
		}
	}`)
	_, body, errBuild := (&AntigravityExecutor{cfg: cfg}).buildRequestDoc(context.Background(), auth, "token", "gemini-3-flash", ojson.NewDoc(payload), true, "", "https://example.com")
	if errBuild != nil {
		t.Fatal(errBuild)
	}
	contents := ojson.GetBytes(body, "request.contents")
	if len(contents.Array()) != 4 {
		t.Fatalf("contents length = %d, want 4: %s", len(contents.Array()), contents.Raw)
	}
	if got := contents.Get("0.parts.0.text").String(); !strings.HasPrefix(got, "<USER_REQUEST>\n") {
		t.Fatalf("user text was not wrapped: %q", got)
	}
	if got := contents.Get("2.role").String(); got != "model" {
		t.Fatalf("tool result role = %q, want model", got)
	}
	if got := contents.Get("3.parts.0.text").String(); !strings.HasPrefix(got, "<USER_REQUEST>\n") {
		t.Fatalf("tail user text was not wrapped: %q", got)
	}
}
