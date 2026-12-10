package executor

import (
	"context"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func antigravityCLIProfilePayload() []byte {
	return []byte(`{
		"request": {
			"contents": [
				{"role": "user", "parts": [{"text": "<USER_REQUEST>\nReply only OK.\n</USER_REQUEST>"}]}
			],
			"systemInstruction": {"role": "user", "parts": [{"text": "<System Prompt>\nYou are a minimal agent.\n</System Prompt>"}]},
			"tools": [{"functionDeclarations": [{"name": "call_mcp_tool", "description": "Call a lazy-loaded MCP tool.", "parameters": {"type": "OBJECT", "properties": {"ServerName": {"type": "STRING"}}, "required": ["ServerName"]}}]}],
			"generationConfig": {"maxOutputTokens": 262144, "thinkingConfig": {"includeThoughts": true, "thinkingLevel": "HIGH"}}
		}
	}`)
}

func TestAntigravityCLIClientProfileMatchesCLIEnvelope(t *testing.T) {
	auth := &cliproxyauth.Auth{ID: t.Name(), Provider: "antigravity", Metadata: map[string]any{"project_id": "aicode-consumers"}}
	cliproxyauth.StoreAntigravityModelEnums(context.Background(), auth, map[string]string{"gemini-4-neon-high": "MODEL_PLACEHOLDER_M532"})
	e := &AntigravityExecutor{cfg: &config.Config{Antigravity: config.AntigravityConfig{ClientProfile: "cli"}}}
	req, body, errBuild := e.buildRequestDoc(context.Background(), auth, "token", "gemini-4-neon-high", ojson.NewDoc(antigravityCLIProfilePayload()), true, "", "https://daily-cloudcode-pa.googleapis.com")
	if errBuild != nil {
		t.Fatal(errBuild)
	}

	wantUA := "antigravity/cli/1.5.28 (aidev_client; os_type=" + runtime.GOOS + "; arch=" + runtime.GOARCH + "; cl=1040625269; auth_method=consumer)"
	if got := req.Header.Get("User-Agent"); got != wantUA {
		t.Fatalf("User-Agent = %q, want %q", got, wantUA)
	}
	if got := ojson.GetBytes(body, "userAgent").String(); got != "antigravity" {
		t.Fatalf("userAgent = %q, want antigravity", got)
	}
	if got := ojson.GetBytes(body, "requestType").String(); got != "custom_agent" {
		t.Fatalf("requestType = %q, want custom_agent", got)
	}
	requestID := ojson.GetBytes(body, "requestId").String()
	segments := strings.Split(requestID, "/")
	if len(segments) != 5 || segments[0] != "custom_agent" || segments[4] != "1" {
		t.Fatalf("requestId = %q, want custom_agent/<cascade>/<ms>/<trajectory>/1", requestID)
	}
	labels := ojson.GetBytes(body, "request.labels")
	for key, want := range map[string]string{
		"cascade_id":               segments[1],
		"root_cascade_id":          segments[1],
		"trajectory_id":            segments[3],
		"request_id":               segments[3] + "-0",
		"last_step_index":          "0",
		"trajectory_source":        "CORTEX_TRAJECTORY_SOURCE_CLI",
		"used_claude":              "false",
		"used_claude_conservative": "false",
		"used_non_gemini_model":    "false",
	} {
		if got := labels.Get(key).Str; got != want {
			t.Errorf("label %s = %q, want %q", key, got, want)
		}
	}
	sessionID := ojson.GetBytes(body, "request.sessionId").String()
	if parsed, errParse := strconv.ParseInt(sessionID, 10, 64); errParse != nil || parsed < 0 {
		t.Fatalf("sessionId = %q, want a positive signed 64-bit decimal", sessionID)
	}
	if got := ojson.GetBytes(body, "request.generationConfig.maxOutputTokens").Int(); got != 262144 {
		t.Fatalf("maxOutputTokens = %d, want 262144", got)
	}
	if got := ojson.GetBytes(body, "request.generationConfig.thinkingConfig.thinkingLevel").String(); got != "HIGH" {
		t.Fatalf("thinkingLevel = %q, want HIGH", got)
	}
	if got := ojson.GetBytes(body, "request.generationConfig.thinkingConfig.includeThoughts"); got.Type != ojson.True {
		t.Fatalf("includeThoughts = %s, want true", got.Raw)
	}
	// Label key order is part of the native wire format.
	raw := string(body)
	order := []string{"\"cascade_id\"", "\"last_step_index\"", "\"model_enum\"", "\"request_id\"", "\"root_cascade_id\"", "\"trajectory_id\"", "\"trajectory_source\"", "\"used_claude\"", "\"used_claude_conservative\"", "\"used_non_gemini_model\""}
	last := -1
	for _, key := range order {
		idx := strings.Index(raw, key)
		if idx < 0 {
			t.Fatalf("label %s missing from payload: %s", key, raw)
		}
		if idx < last {
			t.Fatalf("label %s is out of wire order: %s", key, raw)
		}
		last = idx
	}
}

func TestAntigravityHubClientProfileIsUnchanged(t *testing.T) {
	auth := &cliproxyauth.Auth{ID: t.Name(), Provider: "antigravity", Metadata: map[string]any{"project_id": "aicode-consumers"}}
	e := &AntigravityExecutor{cfg: &config.Config{Antigravity: config.AntigravityConfig{ClientProfile: "hub"}}}
	req, body, errBuild := e.buildRequestDoc(context.Background(), auth, "token", "gemini-3-flash", ojson.NewDoc(antigravityCLIProfilePayload()), true, "", "https://daily-cloudcode-pa.googleapis.com")
	if errBuild != nil {
		t.Fatal(errBuild)
	}
	if got := req.Header.Get("User-Agent"); !strings.HasPrefix(got, "antigravity/hub/") {
		t.Fatalf("User-Agent = %q, want the Hub family", got)
	}
	if got := ojson.GetBytes(body, "requestType").String(); got != "agent" {
		t.Fatalf("requestType = %q, want agent", got)
	}
	if got := ojson.GetBytes(body, "request.labels.trajectory_source"); got.Exists() {
		t.Fatalf("hub profile must not add trajectory_source: %s", got.Raw)
	}
	if got := ojson.GetBytes(body, "request.generationConfig.maxOutputTokens"); got.Exists() {
		t.Fatalf("hub profile keeps stripping maxOutputTokens for non-Claude models: %s", got.Raw)
	}
}

func TestAntigravityExplicitHubUserAgentKeepsHubEnvelope(t *testing.T) {
	auth := &cliproxyauth.Auth{ID: t.Name(), Provider: "antigravity", Metadata: map[string]any{"project_id": "aicode-consumers"}}
	auth.Attributes = map[string]string{"user_agent": "antigravity/hub/2.37.0 (aidev_client; os_type=darwin; arch=arm64; cl=1033035865)"}
	e := &AntigravityExecutor{cfg: &config.Config{Antigravity: config.AntigravityConfig{ClientProfile: "cli"}}}
	req, body, errBuild := e.buildRequestDoc(context.Background(), auth, "token", "gemini-3-flash", ojson.NewDoc(antigravityCLIProfilePayload()), true, "", "https://daily-cloudcode-pa.googleapis.com")
	if errBuild != nil {
		t.Fatal(errBuild)
	}
	if got := req.Header.Get("User-Agent"); got != auth.Attributes["user_agent"] {
		t.Fatalf("User-Agent = %q, want the explicit credential UA", got)
	}
	if got := ojson.GetBytes(body, "requestType").String(); got != "agent" {
		t.Fatalf("requestType = %q, want agent", got)
	}
	if got := ojson.GetBytes(body, "request.labels.trajectory_source"); got.Exists() {
		t.Fatalf("explicit Hub UA must not add trajectory_source: %s", got.Raw)
	}
}

func TestAntigravityCLIProfileSessionIDOnlyFollowUpKeepsCascade(t *testing.T) {
	auth := &cliproxyauth.Auth{ID: t.Name(), Provider: "antigravity", Metadata: map[string]any{"project_id": "project-1"}}
	e := &AntigravityExecutor{cfg: &config.Config{Antigravity: config.AntigravityConfig{ClientProfile: "cli"}}}
	firstPayload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"first"}]}]}}`)
	_, firstBody, errFirst := e.buildRequestDoc(context.Background(), auth, "token", "gemini-4-neon-high", ojson.NewDoc(firstPayload), true, "", "https://example.com")
	if errFirst != nil {
		t.Fatal(errFirst)
	}
	first := ojson.GetBytes(firstBody, "request.labels")
	cascade := first.Get("cascade_id").String()
	trajectory := first.Get("trajectory_id").String()
	sessionID := ojson.GetBytes(firstBody, "request.sessionId").String()
	if cascade == "" || trajectory == "" || sessionID == "" {
		t.Fatalf("first request is missing session identity: %s", firstBody)
	}
	if _, errParse := strconv.ParseInt(sessionID, 10, 64); errParse != nil {
		t.Fatalf("sessionId = %q, want a decimal", sessionID)
	}

	secondPayload := []byte(`{"request":{"sessionId":"` + sessionID + `","contents":[{"role":"user","parts":[{"text":"second"}]}]}}`)
	_, secondBody, errSecond := e.buildRequestDoc(context.Background(), auth, "token", "gemini-4-neon-high", ojson.NewDoc(secondPayload), true, "", "https://example.com")
	if errSecond != nil {
		t.Fatal(errSecond)
	}
	second := ojson.GetBytes(secondBody, "request.labels")
	if got := second.Get("cascade_id").String(); got != cascade {
		t.Fatalf("session-ID-only follow-up cascade = %q, want %q", got, cascade)
	}
	if got := second.Get("trajectory_id").String(); got != trajectory {
		t.Fatalf("session-ID-only follow-up trajectory = %q, want %q", got, trajectory)
	}
}

func TestResolveLoadCodeAssistUserAgentFollowsCLIProfile(t *testing.T) {
	cfg := &config.Config{Antigravity: config.AntigravityConfig{ClientProfile: "cli", UserAgentPlatform: "linux/amd64"}}
	got := resolveLoadCodeAssistUserAgent(nil, cfg)
	want := "antigravity/cli/1.5.28 (aidev_client; os_type=linux; arch=amd64; cl=1040625269; auth_method=consumer)"
	if got != want {
		t.Fatalf("loadCodeAssist UA with CLI profile = %q, want %q", got, want)
	}
	hub := &config.Config{Antigravity: config.AntigravityConfig{ClientProfile: "hub", UserAgentPlatform: "linux/amd64"}}
	if got := resolveLoadCodeAssistUserAgent(nil, hub); !strings.HasPrefix(got, "antigravity/hub/") {
		t.Fatalf("loadCodeAssist UA with Hub profile = %q, want the Hub family", got)
	}
}
