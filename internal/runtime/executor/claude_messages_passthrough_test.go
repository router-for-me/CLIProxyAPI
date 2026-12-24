package executor

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func directClaudeMessagesContext() context.Context {
	return context.Background()
}

func directClaudeOAuthAuth() *cliproxyauth.Auth {
	return &cliproxyauth.Auth{
		Attributes: map[string]string{
			"api_key": "sk-ant-oat-direct-messages-test",
		},
		Metadata: claudeOAuthTestMetadata(),
	}
}

func TestApplyClaudeCloak_DirectMessagesPreservesCallerBody(t *testing.T) {
	payload := []byte(`{"model":"claude-opus-5-5","system":[{"type":"text","text":"caller system"}],"thinking":{"type":"adaptive","display":"summarized"},"tools":[{"name":"caller_tool"}],"messages":[{"role":"user","content":"hello"}]}`)

	authNever := directClaudeOAuthAuth()
	authNever.Attributes["cloak_mode"] = "never"
	got, cloaked, err := applyCloaking(directClaudeMessagesContext(), &config.Config{}, authNever, payload, "sk-ant-oat-direct-messages-test", false, true)
	if err != nil {
		t.Fatalf("applyCloaking() error = %v", err)
	}
	if cloaked {
		t.Fatal("applyCloaking() cloaked = true, want direct Messages passthrough when cloak_mode is never")
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("direct Messages body changed: got %s, want %s", got, payload)
	}
}

func TestApplyClaudeHeaders_DirectMessagesPreservesCallerFingerprint(t *testing.T) {
	ctx := directClaudeMessagesContext()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.anthropic.com/v1/messages?beta=true", nil)
	if err != nil {
		t.Fatal(err)
	}
	incoming := http.Header{
		"User-Agent":     {"pi (darwin; arm64)"},
		"Anthropic-Beta": {"caller-beta-2099-01-01"},
	}
	body := []byte(`{"model":"claude-opus-5-5","thinking":{"type":"adaptive","display":"summarized"}}`)

	if err := applyClaudeHeaders(req, directClaudeAPIKeyAuth(), "sk-ant-api03-direct-messages-test", false, nil, body, &config.Config{}, incoming, false); err != nil {
		t.Fatalf("applyClaudeHeaders() error = %v", err)
	}
	if got := req.Header.Get("User-Agent"); got != incoming.Get("User-Agent") {
		t.Fatalf("User-Agent = %q, want caller value %q", got, incoming.Get("User-Agent"))
	}
	if got := req.Header.Get("Anthropic-Beta"); got != incoming.Get("Anthropic-Beta") {
		t.Fatalf("Anthropic-Beta = %q, want caller value %q", got, incoming.Get("Anthropic-Beta"))
	}
	if got := req.Header.Get("X-App"); got != "" {
		t.Fatalf("X-App = %q, want absent in direct Messages caller-owned API key mode", got)
	}
}

func TestClaudeExecutor_DirectMessagesOfficialUpstreamPreservesCallerShape(t *testing.T) {
	var seenBody []byte
	var seenHeaders http.Header
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		seenBody, _ = io.ReadAll(req.Body)
		seenHeaders = req.Header.Clone()
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"id":"msg_direct","type":"message","model":"claude-opus-5-5","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`)),
			Request:    req,
		}, nil
	})
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	incoming := http.Header{
		"User-Agent":     {"pi (darwin; arm64)"},
		"Anthropic-Beta": {"caller-beta-2099-01-01"},
	}
	auth := directClaudeAPIKeyAuth()
	auth.Attributes["base_url"] = "https://api.anthropic.com"
	payload := []byte(`{"model":"claude-opus-5-5","system":[{"type":"text","text":"caller system","cache_control":{"type":"ephemeral"}}],"thinking":{"type":"adaptive","display":"summarized"},"tools":[{"name":"caller_tool","description":"caller tool","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"hello"}],"max_tokens":32}`)

	_, err := NewClaudeExecutor(&config.Config{}).Execute(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-5-5", Payload: payload}, cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatClaude,
		Headers:      incoming,
	})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if got := seenHeaders.Get("User-Agent"); got != incoming.Get("User-Agent") {
		t.Fatalf("User-Agent = %q, want %q; headers=%v", got, incoming.Get("User-Agent"), seenHeaders)
	}
	if got := helps.HeaderValueCaseInsensitive(seenHeaders, "Anthropic-Beta"); got != incoming.Get("Anthropic-Beta") {
		t.Fatalf("Anthropic-Beta = %q, want %q; headers=%v", got, incoming.Get("Anthropic-Beta"), seenHeaders)
	}
	if got := ojson.GetBytes(seenBody, "system.#").Int(); got != 1 {
		t.Fatalf("system block count = %d, want the caller block only", got)
	}
	if ojson.GetBytes(seenBody, "system.#(text==\"You are Claude Code, Anthropic's official CLI for Claude.\")").Exists() {
		t.Fatal("direct Messages request gained the CLI identity system block")
	}
	if got := ojson.GetBytes(seenBody, "thinking.display").String(); got != "summarized" {
		t.Fatalf("thinking.display = %q, want summarized", got)
	}
	if got := ojson.GetBytes(seenBody, "tools.0.name").String(); got != "caller_tool" {
		t.Fatalf("tool name = %q, want caller_tool", got)
	}
	if ojson.GetBytes(seenBody, "messages.0.content.0.cache_control").Exists() {
		t.Fatal("direct Messages request gained a synthetic cache breakpoint")
	}
}

func TestClaudeMinNativeVersionPreservesInteractiveRequests(t *testing.T) {
	cfg, err := config.ParseConfigBytes([]byte(`upstream:
  claude:
    header-defaults:
      user-agent: "claude-cli/2.1.352 (external, cli)"
      min-native-version: "2.1.321"
    cloak:
      entrypoint: "sdk-cli"
      system-prompt-prefix: "cloak only"
      cache-ttl: "5m"
`))
	if err != nil {
		t.Fatal(err)
	}
	const clientUA = "claude-cli/2.1.351 (external, cli)"
	for _, method := range []string{"Execute", "ExecuteStream", "CountTokens"} {
		t.Run(method, func(t *testing.T) {
			doc := ojson.NewDocString(`{"model":"claude-sonnet-4-6","system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.351.abc; cc_entrypoint=cli;"},{"type":"text","text":"native instructions","cache_control":{"type":"ephemeral","ttl":"1h"}}],"messages":[{"role":"user","content":"hello"}]}`)
			if method != "CountTokens" {
				if errSet := doc.Set("metadata.user_id", claudeNativeHelperUserID); errSet != nil {
					t.Fatal(errSet)
				}
			}
			req := cliproxyexecutor.Request{Model: "claude-sonnet-4-6", Payload: doc.Bytes()}
			opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, Headers: buildIssue8671NativeHeaders(clientUA)}
			auth := directClaudeOAuthAuth()
			auth.ID = "issue-9273-" + method
			body, headers := captureClaudeIssue7000(t, NewClaudeExecutor(cfg), auth, req, opts, method)
			if got := headers.Get("User-Agent"); got != clientUA {
				t.Errorf("User-Agent = %q, want %q", got, clientUA)
			}
			system := ojson.GetBytes(body, "system").Array()
			if method != "CountTokens" {
				if len(system) != 2 || extractClaudeBillingTagValue(system[0].Get("text").String(), "cc_entrypoint") != "cli" {
					t.Fatalf("expected native CLI billing and caller instructions, got %s", ojson.GetBytes(body, "system").Raw)
				}
				system = system[1:]
			}
			if len(system) != 1 || system[0].Get("text").String() != "native instructions" {
				t.Fatalf("native system prompt was rewritten: %s", ojson.GetBytes(body, "system").Raw)
			}
			if countCacheControls(body) != 1 || system[0].Get("cache_control.ttl").String() != "1h" {
				t.Errorf("expected only the caller's 1h cache marker, got %s", body)
			}
		})
	}
}

func TestClaudeExecutor_AnthropicEmptyTextBlocks(t *testing.T) {
	const model = "claude-haiku-5-5"
	const history = `[{"role":"user","content":"Say hello."},{"role":"assistant","content":[{"type":"text","text":""}]},{"role":"user","content":"Try again."}]`
	const payload = `{"model":"claude-haiku-5-5","max_tokens":8,"messages":` + history + `}`
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude}
	for _, method := range []string{"Execute", "ExecuteStream", "CountTokens"} {
		t.Run(method, func(t *testing.T) {
			req := cliproxyexecutor.Request{Model: model, Payload: []byte(payload)}
			body, _ := captureClaudeIssue7000(t, NewClaudeExecutor(&config.Config{}), directClaudeAPIKeyAuth(), req, opts, method)
			messages := ojson.GetBytes(body, "messages")
			last := messages.Get("1.content")
			if last.IsArray() { // Automatic cache control can wrap the last user string.
				last = last.Get("0.text")
			}
			if messages.Get("#").Int() != 2 || messages.Get("0.content").String() != "Say hello." || messages.Get("1.role").String() != "user" || last.String() != "Try again." {
				t.Fatalf("want only the two user turns, got %s", messages.Raw)
			}
		})
		t.Run(method+"/payload override stays final", func(t *testing.T) {
			cfg := &config.Config{Payload: config.PayloadConfig{Override: []config.PayloadRule{{
				Models: []config.PayloadModelRule{{Name: model, Match: []map[string]any{{"messages.1.role": "user"}}}},
				Params: map[string]any{"messages.1.content": []any{map[string]any{"type": "text", "text": ""}}},
			}}}}
			req := cliproxyexecutor.Request{Model: model, Payload: []byte(payload)}
			body, _ := captureClaudeIssue7000(t, NewClaudeExecutor(cfg), directClaudeAPIKeyAuth(), req, opts, method)
			if ojson.GetBytes(body, "messages.#").Int() != 2 || ojson.GetBytes(body, "messages.1.content.0.text").Raw != `""` {
				t.Fatalf("payload rule did not apply to cleaned history or was overwritten: %s", body)
			}
		})
	}

	t.Run("mixed content", func(t *testing.T) {
		const keep = `{"type":"thinking","thinking":"plan","signature":"` + preservedThinkingTestSignature + `"},{"type":"text","text":"  "},{"type":"tool_use","id":"call_1","name":"lookup","input":{"text":""}}`
		const mixed = `{"model":"claude-haiku-5-5","max_tokens":8,"messages":[
			{"role":"user","content":[{"type":"text","text":""},{"type":"text","text":"hello","cache_control":{"type":"ephemeral"}}]},
			{"role":"assistant","content":[{"type":"text","text":""},` + keep + `,{"type":"text","text":""}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","content":"ok"}]}]}`
		req := cliproxyexecutor.Request{Model: model, Payload: []byte(mixed)}
		body, _ := captureClaudeIssue7000(t, NewClaudeExecutor(&config.Config{}), directClaudeAPIKeyAuth(), req, opts, "Execute")
		want := ojson.Parse(`[{"role":"user","content":[{"type":"text","text":"hello","cache_control":{"type":"ephemeral"}}]},
			{"role":"assistant","content":[` + keep + `]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","content":"ok"}]}]`)
		if got := ojson.GetBytes(body, "messages"); !reflect.DeepEqual(got.Value(), want.Value()) {
			t.Fatalf("mixed content = %s, want %s", got.Raw, want.Raw)
		}
	})

	t.Run("translated content", func(t *testing.T) {
		req := cliproxyexecutor.Request{Model: model, Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":""},{"text":"hello"}]}]}`)}
		body, _ := captureClaudeIssue7000(t, NewClaudeExecutor(&config.Config{}), directClaudeAPIKeyAuth(), req, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini}, "Execute")
		if ojson.GetBytes(body, "messages.0.content.#").Int() != 1 || ojson.GetBytes(body, "messages.0.content.0.text").String() != "hello" {
			t.Fatalf("translated content = %s", ojson.GetBytes(body, "messages").Raw)
		}
	})

	t.Run("third-party gateway", func(t *testing.T) {
		auth := directClaudeAPIKeyAuth()
		auth.Attributes["base_url"] = "https://gateway.example.com"
		req := cliproxyexecutor.Request{Model: model, Payload: []byte(payload)}
		body, _ := captureClaudeIssue7000(t, NewClaudeExecutor(&config.Config{}), auth, req, opts, "Execute")
		if got := ojson.GetBytes(body, "messages"); got.Get("#").Int() != 3 || got.Get("1.content.0.text").Raw != `""` {
			t.Fatalf("gateway history changed: %s", got.Raw)
		}
	})
}

func directClaudeAPIKeyAuth() *cliproxyauth.Auth {
	return &cliproxyauth.Auth{
		Attributes: map[string]string{
			"api_key": "sk-ant-api03-direct-messages-test",
		},
	}
}

func TestApplyClaudeHeaders_DirectMessagesAPIKeyPreservesExactCallerBetas(t *testing.T) {
	ctx := directClaudeMessagesContext()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.anthropic.com/v1/messages?beta=true", nil)
	if err != nil {
		t.Fatal(err)
	}
	incoming := http.Header{
		"User-Agent":     {"pi (darwin; arm64)"},
		"Anthropic-Beta": {"caller-beta-2099-01-01"},
	}
	body := []byte(`{"model":"claude-opus-5-5","thinking":{"type":"adaptive","display":"summarized"}}`)

	if err := applyClaudeHeaders(req, directClaudeAPIKeyAuth(), "sk-ant-api03-direct-messages-test", false, nil, body, &config.Config{}, incoming, false); err != nil {
		t.Fatalf("applyClaudeHeaders() error = %v", err)
	}
	if got := req.Header.Get("Anthropic-Beta"); got != "caller-beta-2099-01-01" {
		t.Fatalf("Anthropic-Beta = %q, want caller value %q (no oauth beta for api key)", got, "caller-beta-2099-01-01")
	}
}

func TestApplyClaudeHeaders_DirectMessagesOAuthInjectsOAuthBetaWhenEmpty(t *testing.T) {
	ctx := directClaudeMessagesContext()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.anthropic.com/v1/messages?beta=true", nil)
	if err != nil {
		t.Fatal(err)
	}
	incoming := http.Header{
		"User-Agent": {"pi (darwin; arm64)"},
	}
	body := []byte(`{"model":"claude-opus-5-5","thinking":{"type":"adaptive","display":"summarized"}}`)

	auth := directClaudeOAuthAuth()
	if err := applyClaudeHeaders(req, auth, "sk-ant-oat-direct-messages-test", false, nil, body, &config.Config{}, incoming, false); err != nil {
		t.Fatalf("applyClaudeHeaders() error = %v", err)
	}
	betas := req.Header.Get("Anthropic-Beta")
	if !strings.Contains(betas, "oauth-2025-04-20") || !strings.Contains(betas, "claude-code-20250219") {
		t.Fatalf("Anthropic-Beta = %q, want oauth-2025-04-20 and claude-code-20250219 for OAuth", betas)
	}
}

func TestClaudeExecutor_PreserveCallerFingerprintAlignsSessionIDWithBody(t *testing.T) {
	var seenBody []byte
	var seenHeaders http.Header
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		seenBody, _ = io.ReadAll(req.Body)
		seenHeaders = req.Header.Clone()
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"id":"msg_direct","type":"message","model":"claude-opus-5-5","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`)),
			Request:    req,
		}, nil
	})
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	incoming := http.Header{
		"User-Agent":                  {"pi (darwin; arm64)"},
		"X-Claude-Code-Session-Id":    {"forged-session-a"},
		"X-Claude-Code-Request-Class": {"forged-class"},
	}
	auth := directClaudeOAuthAuth()
	auth.Attributes["base_url"] = "https://api.anthropic.com"
	payload := []byte(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"hello"}],"max_tokens":32}`)

	_, err := NewClaudeExecutor(&config.Config{}).Execute(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-5-5", Payload: payload}, cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatClaude,
		Headers:      incoming,
	})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	headerSession := seenHeaders.Get("X-Claude-Code-Session-Id")
	if headerSession == "forged-session-a" {
		t.Fatalf("X-Claude-Code-Session-Id forwarded forged unconfirmed session %q", headerSession)
	}
	if headerSession == "" {
		t.Fatal("X-Claude-Code-Session-Id is empty, want authoritative session ID")
	}

	// Verify header session matches session_id embedded in metadata.user_id:
	rawUserID := ojson.GetBytes(seenBody, "metadata.user_id").String()
	bodySession := ojson.Get(rawUserID, "session_id").String()
	if bodySession == "" {
		t.Fatalf("metadata.user_id has no session_id: %s", rawUserID)
	}
	if headerSession != bodySession {
		t.Fatalf("header session %q != body session %q", headerSession, bodySession)
	}

	// Verify unconfirmed caller's forged X-Claude-Code-Request-Class was not leaked
	// and was replaced with the authoritative first-party default:
	if got := helps.HeaderValueCaseInsensitive(seenHeaders, "X-Claude-Code-Request-Class"); got != "main" {
		t.Fatalf("X-Claude-Code-Request-Class = %q, want authoritative %q for unconfirmed caller", got, "main")
	}
}

func TestApplyClaudeCloakThinkingDisplay(t *testing.T) {
	tests := []struct {
		name  string
		body  string
		model string
		want  string
	}{
		{name: "opus adaptive", model: "claude-opus-5-5", body: `{"model":"claude-opus-5-5","thinking":{"type":"adaptive"}}`, want: "updates"},
		{name: "fable enabled", model: "claude-fable-5-1", body: `{"model":"claude-fable-5-1","thinking":{"type":"enabled"}}`, want: "updates"},
		{name: "sonnet adaptive", model: "claude-sonnet-5", body: `{"model":"claude-sonnet-5","thinking":{"type":"adaptive"}}`, want: "updates"},
		{name: "explicit summarized", model: "claude-opus-5-5", body: `{"model":"claude-opus-5-5","thinking":{"type":"adaptive","display":"summarized"}}`, want: "summarized"},
		{name: "explicit omitted", model: "claude-sonnet-5", body: `{"model":"claude-sonnet-5","thinking":{"type":"adaptive","display":"omitted"}}`, want: "omitted"},
		{name: "disabled", model: "claude-opus-5-5", body: `{"model":"claude-opus-5-5","thinking":{"type":"disabled"}}`, want: ""},
		{name: "legacy model", model: "claude-opus-4-6", body: `{"model":"claude-opus-4-6","thinking":{"type":"adaptive"}}`, want: ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := applyClaudeCloakThinkingDisplay([]byte(test.body), false)
			if display := ojson.GetBytes(got, "thinking.display").String(); display != test.want {
				t.Fatalf("model=%s thinking.display = %q, want %q; body=%s", test.model, display, test.want, got)
			}
		})
	}
}
