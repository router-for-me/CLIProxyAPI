package executor

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// claudeCode2341GlobalScopePayload has the shape Claude Code 2.1.341 sends
// through the T3 MITM: tools without cache_control, then billing and SDK
// identity system blocks without cache_control, then the caller prompt with a
// 1h global-scoped breakpoint, a 1h block, and a mid-conversation system turn.
const claudeCode2341GlobalScopePayload = `{
	"model": "claude-opus-5-5",
	"messages": [
		{"role":"user","content":[{"type":"text","text":"<system-reminder>context</system-reminder>"},{"type":"text","text":"say hi"}]},
		{"role":"system","content":[{"type":"text","text":"# Environment\nYou have been invoked in a scratch directory.","cache_control":{"type":"ephemeral","ttl":"1h"}}]}
	],
	"system": [
		{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.341.373; cc_entrypoint=t3-code; cch=00000;"},
		{"type":"text","text":"You are a Claude agent, built on Anthropic's Claude Agent SDK."},
		{"type":"text","text":"\nYou are an agent working with the user toward their goals.","cache_control":{"type":"ephemeral","ttl":"1h","scope":"global"}},
		{"type":"text","text":"Use they/them when pronouns are unknown.","cache_control":{"type":"ephemeral","ttl":"1h"}}
	],
	"tools": [
		{"name":"Bash","description":"Executes a bash command.","input_schema":{"type":"object","properties":{"command":{"type":"string"}},"required":["command"]}},
		{"name":"Read","description":"Reads a file.","input_schema":{"type":"object","properties":{"file_path":{"type":"string"}},"required":["file_path"]}}
	],
	"thinking": {"type":"adaptive","display":"omitted"},
	"context_management": {"edits":[{"type":"clear_thinking_20251015","keep":"all"}]},
	"output_config": {"effort":"medium"},
	"max_tokens": 128000,
	"stream": true
}`

func claudeCode2341Headers() http.Header {
	return http.Header{
		"User-Agent":               {"claude-cli/2.1.341 (external, t3-code, agent-sdk/0.3.321)"},
		"X-App":                    {"cli"},
		"X-Claude-Code-Session-Id": {"bb72a970-76ae-446e-a162-78d04c19eb24"},
		"Anthropic-Version":        {"2023-06-01"},
		"Anthropic-Beta":           {"claude-code-20250219,oauth-2025-04-20,interleaved-thinking-2025-05-14,context-management-2025-06-27,prompt-caching-scope-2026-01-05,extended-cache-ttl-2025-04-11"},
	}
}

func sendClaudeCode2341Request(t *testing.T, cloakMode string) []byte {
	t.Helper()
	var seenBody []byte
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		seenBody, _ = io.ReadAll(req.Body)
		sse := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_scope\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-opus-5-5\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n" +
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(sse)), Request: req}, nil
	})
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	attrs := map[string]string{"base_url": "https://api.anthropic.com"}
	if cloakMode != "" {
		attrs["cloak_mode"] = cloakMode
	}
	auth := &cliproxyauth.Auth{
		ID:         "claude-scope-" + cloakMode,
		Provider:   "claude",
		Attributes: attrs,
		Metadata: map[string]any{
			"access_token": "sk-ant-oat01-scope-test",
			"account_uuid": "11111111-2222-4333-8444-555555555555",
			"device_id":    "0000000000000000000000000000000000000000000000000000000000000000",
		},
	}
	payload := []byte(claudeCode2341GlobalScopePayload)
	res, err := NewClaudeExecutor(&config.Config{}).ExecuteStream(ctx, auth,
		cliproxyexecutor.Request{Model: "claude-opus-5-5", Payload: payload},
		cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, OriginalRequest: payload, Headers: claudeCode2341Headers(), Stream: true})
	if err != nil {
		t.Fatalf("ExecuteStream() error = %v", err)
	}
	for chunk := range res.Chunks {
		if chunk.Err != nil {
			t.Fatalf("stream chunk error = %v", chunk.Err)
		}
	}
	if len(seenBody) == 0 {
		t.Fatal("upstream body was not captured")
	}
	return seenBody
}

// claudeGlobalScopeViolation returns the path of the first global-scoped
// breakpoint that follows a narrower one, which Anthropic rejects with 400
// `cache_control.scope: "global" is only valid when every preceding block is
// also globally scoped`.
func claudeGlobalScopeViolation(body []byte) (string, bool) {
	doc := ojson.NewDoc(body)
	seenNarrower := false
	violation := ""
	forEachClaudeCacheControlPathDoc(doc, func(path string, cc ojson.Result) bool {
		if !isValidClaudeCacheControl(cc) {
			return true
		}
		if cc.Get("scope").String() != "global" {
			seenNarrower = true
			return true
		}
		if seenNarrower {
			violation = path
			return false
		}
		return true
	})
	return violation, violation != ""
}

func TestClaudeCode2341GlobalScopeStaysValidAfterCloaking(t *testing.T) {
	for _, cloak := range []string{"", "auto", "always"} {
		t.Run("cloak="+cloak, func(t *testing.T) {
			body := sendClaudeCode2341Request(t, cloak)
			if path, bad := claudeGlobalScopeViolation(body); bad {
				t.Fatalf("global scope at %s follows a narrower breakpoint; Anthropic rejects this with 400\nbody=%s", path, body)
			}
		})
	}
}

func TestClaudeCode2341GlobalScopeKeptWhenValid(t *testing.T) {
	body := sendClaudeCode2341Request(t, "never")
	if got := ojson.GetBytes(body, "system.2.cache_control.scope").String(); got != "global" {
		t.Fatalf("uncloaked system.2 scope = %q, want global kept; body=%s", got, body)
	}
	if path, bad := claudeGlobalScopeViolation(body); bad {
		t.Fatalf("global scope at %s follows a narrower breakpoint; body=%s", path, body)
	}
}

func TestNormalizeCacheControlScopeDropsGlobalAfterNarrowerBreakpoint(t *testing.T) {
	doc := ojson.NewDoc([]byte(`{
		"tools":[{"name":"Bash","cache_control":{"type":"ephemeral"}}],
		"system":[
			{"type":"text","text":"a","cache_control":{"type":"ephemeral","ttl":"1h","scope":"global"}},
			{"type":"text","text":"b","cache_control":{"type":"ephemeral","ttl":"1h"}}
		]
	}`))
	if !normalizeCacheControlScopeDoc(doc) {
		t.Fatal("expected the global scope after the tool breakpoint to be dropped")
	}
	body := doc.Bytes()
	if ojson.GetBytes(body, "system.0.cache_control.scope").Exists() {
		t.Fatalf("system.0 kept global scope after a tool breakpoint: %s", body)
	}
	if got := ojson.GetBytes(body, "system.0.cache_control.ttl").String(); got != "1h" {
		t.Fatalf("system.0 ttl = %q, want 1h kept: %s", got, body)
	}

	leading := ojson.NewDoc([]byte(`{"system":[{"type":"text","text":"a"},{"type":"text","text":"b","cache_control":{"type":"ephemeral","scope":"global"}}]}`))
	if normalizeCacheControlScopeDoc(leading) {
		t.Fatalf("a global breakpoint with no narrower one before it must stay: %s", leading.Bytes())
	}
}
