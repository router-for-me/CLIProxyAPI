package executor

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const (
	// Verbatim native Claude Code 2.1.321 interactive-mode (cli, OAuth) anthropic-beta capture from #8842.
	claudeIssue8842NativeInteractiveBetas = "claude-code-20250219,oauth-2025-04-20,interleaved-thinking-2025-05-14," +
		"context-management-2025-06-27,prompt-caching-scope-2026-01-05,per-turn-control-2026-07-01," +
		"mid-conversation-tool-changes-2026-07-01,tool-provenance-2026-10-26,thinking-token-count-2026-05-13," +
		"advanced-tool-use-2025-11-20,mid-conversation-system-clear-at-2026-08-21,effort-2025-11-24," +
		"thinking-binding-controls-2026-08-01,thinking-display-updates-2026-08-18," +
		"extended-cache-ttl-2025-04-11,cache-diagnosis-2026-04-07"

	// Verbatim native Claude Code 2.1.321 print-mode (sdk-cli, OAuth) anthropic-beta capture from #8842.
	claudeIssue8842NativePrintBetas = "claude-code-20250219,oauth-2025-04-20,interleaved-thinking-2025-05-14," +
		"context-management-2025-06-27,prompt-caching-scope-2026-01-05,per-turn-control-2026-07-01," +
		"mid-conversation-tool-changes-2026-07-01,tool-provenance-2026-10-26,thinking-token-count-2026-05-13," +
		"mid-conversation-system-clear-at-2026-08-21,effort-2025-11-24,thinking-binding-controls-2026-08-01," +
		"extended-cache-ttl-2025-04-11,cache-diagnosis-2026-04-07"
)

func indexOfHeaderName(names []string, target string) int {
	for idx, name := range names {
		if name == target {
			return idx
		}
	}
	return -1
}

func TestClaudeWireHeaders_Issue8842_LowercaseAndOrder(t *testing.T) {
	helps.ResetClaudeDiagnosticsForTest()
	t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

	sessionID := "77777777-8888-4999-8aaa-bbbbbbbbbbbb"
	userID := fmt.Sprintf(`{"device_id":"%s","account_uuid":"%s","session_id":"%s"}`, strings.Repeat("c", 64), "88888888-9999-4aaa-8bbb-cccccccccccc", sessionID)
	escapedUserID := strings.ReplaceAll(userID, `"`, `\"`)
	fp := computeFingerprint("hello wire 8842", "2.1.321")
	nativePayload := []byte(`{"model":"claude-opus-5-5","max_tokens":64,"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.321.` + fp + `; cc_entrypoint=sdk-cli;"},{"type":"text","text":"` + claudeCodeSDKCLIIdentity + `","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"hello wire 8842"}],"metadata":{"user_id":"` + escapedUserID + `"}}`)

	cases := []struct {
		name            string
		baseURL         string
		cloakEntrypoint string
		incomingHeaders http.Header
		payload         []byte
		wantLowercase   bool
	}{
		{
			name:            "cloaked sdk-cli direct anthropic",
			baseURL:         "https://api.anthropic.com",
			cloakEntrypoint: "sdk-cli",
			incomingHeaders: http.Header{"User-Agent": {"curl/8.7.1"}},
			payload:         []byte(`{"model":"claude-opus-5-5","system":[{"type":"text","text":"caller prompt"}],"messages":[{"role":"user","content":"hello wire 8842"}],"max_tokens":64}`),
			wantLowercase:   true,
		},
		{
			name:    "passthrough native sdk-cli direct anthropic",
			baseURL: "https://api.anthropic.com",
			incomingHeaders: http.Header{
				"User-Agent":        {"claude-cli/2.1.321 (external, sdk-cli)"},
				"Anthropic-Beta":    {"claude-code-20250219,interleaved-thinking-2025-05-14,context-management-2025-06-27,per-turn-control-2026-07-01,mid-conversation-tool-changes-2026-07-01,thinking-token-count-2026-05-13,effort-2025-11-24"},
				"Anthropic-Version": {"2023-06-01"},
				"Anthropic-Dangerous-Direct-Browser-Access": {"true"},
				"X-App":                    {"cli"},
				"X-Claude-Code-Session-Id": {sessionID},
				"X-Stainless-Os":           {"MacOS"},
				"X-Stainless-Arch":         {"arm64"},
			},
			payload:       nativePayload,
			wantLowercase: true,
		},
		{
			name:    "third-party gateway keeps canonical header casing",
			baseURL: "https://api.moonshot.cn",
			incomingHeaders: http.Header{
				"User-Agent":        {"claude-cli/2.1.321 (external, sdk-cli)"},
				"Anthropic-Beta":    {"claude-code-20250219,interleaved-thinking-2025-05-14,context-management-2025-06-27"},
				"Anthropic-Version": {"2023-06-01"},
				"Anthropic-Dangerous-Direct-Browser-Access": {"true"},
				"X-App":                       {"cli"},
				"X-Claude-Code-Session-Id":    {sessionID},
				"X-Claude-Code-Prompt-Id":     {"11111111-2222-4333-8444-555555555555"},
				"X-Claude-Code-Request-Class": {"main"},
				"X-Claude-Code-Sandy-Plover":  {"[]"},
				"X-Stainless-Os":              {"MacOS"},
				"X-Stainless-Arch":            {"arm64"},
			},
			payload:       nativePayload,
			wantLowercase: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var wireNames []string
			transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				reqCopy := req.Clone(req.Context())
				reqCopy.Body = http.NoBody
				reqCopy.ContentLength = 0
				wireNames = serializedHeaderNames(t, reqCopy)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}, "request-id": {"req_8842_wire"}},
					Body:       io.NopCloser(strings.NewReader(`{"id":"msg_8842","type":"message","model":"claude-opus-5-5","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`)),
					Request:    req,
				}, nil
			})

			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
			auth := directClaudeOAuthAuth()
			auth.ID = "oauth-8842-" + uuid.NewString()
			auth.Attributes["base_url"] = tc.baseURL
			if tc.cloakEntrypoint != "" {
				auth.Attributes["cloak_entrypoint"] = tc.cloakEntrypoint
			}

			opts := cliproxyexecutor.Options{
				SourceFormat: sdktranslator.FormatClaude,
				Headers:      tc.incomingHeaders,
				Metadata:     map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: "sess-8842-" + uuid.NewString()},
			}
			if _, errExec := NewClaudeExecutor(&config.Config{}).Execute(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-5-5", Payload: tc.payload}, opts); errExec != nil {
				t.Fatalf("Execute() error = %v", errExec)
			}

			if !tc.wantLowercase {
				for _, canonical := range []string{"X-Claude-Code-Prompt-Id", "X-Claude-Code-Request-Class", "X-Claude-Code-Sandy-Plover"} {
					if idx := indexOfHeaderName(wireNames, canonical); idx < 0 {
						t.Fatalf("third-party gateway missing canonical wire header %q in %v", canonical, wireNames)
					}
				}
				for _, lower := range []string{"x-claude-code-prompt-id", "x-claude-code-request-class", "x-claude-code-sandy-plover"} {
					if idx := indexOfHeaderName(wireNames, lower); idx >= 0 {
						t.Fatalf("third-party gateway leaked lowercase wire header %q in %v", lower, wireNames)
					}
				}
				return
			}

			for _, canonical := range []string{"X-Claude-Code-Prompt-Id", "X-Claude-Code-Request-Class", "X-Claude-Code-Sandy-Plover"} {
				if idx := indexOfHeaderName(wireNames, canonical); idx >= 0 {
					t.Fatalf("wire headers still contain canonical %q: %v", canonical, wireNames)
				}
			}

			xAppIdx := indexOfHeaderName(wireNames, "x-app")
			promptIdx := indexOfHeaderName(wireNames, "x-claude-code-prompt-id")
			classIdx := indexOfHeaderName(wireNames, "x-claude-code-request-class")
			ploverIdx := indexOfHeaderName(wireNames, "x-claude-code-sandy-plover")
			clientReqIdx := indexOfHeaderName(wireNames, "x-client-request-id")
			sessionIdx := indexOfHeaderName(wireNames, "X-Claude-Code-Session-Id")
			stainlessIdx := indexOfHeaderName(wireNames, "X-Stainless-Arch")

			if sessionIdx < 0 || stainlessIdx < 0 || sessionIdx > stainlessIdx {
				t.Fatalf("X-Claude-Code-Session-Id must remain Title-Case ahead of X-Stainless-Arch: %v", wireNames)
			}
			if xAppIdx < 0 || promptIdx < 0 || classIdx < 0 || ploverIdx < 0 || clientReqIdx < 0 {
				t.Fatalf("missing expected lowercase wire headers in %v", wireNames)
			}
			if !(xAppIdx < promptIdx && promptIdx < classIdx && classIdx < ploverIdx && ploverIdx < clientReqIdx) {
				t.Fatalf("expected x-app < x-claude-code-prompt-id < x-claude-code-request-class < x-claude-code-sandy-plover < x-client-request-id, got %v", wireNames)
			}
		})
	}
}

func TestClaudeAnthropicBetaOrder_Issue8842_Native21321Captures(t *testing.T) {
	helps.ResetClaudeDiagnosticsForTest()
	t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

	t.Run("cloaked interactive 16-beta verbatim order", func(t *testing.T) {
		body := []byte(`{"model":"claude-opus-5-5","max_tokens":64,"thinking":{"type":"adaptive","display":"updates"},"output_config":{"effort":"medium"},"tools":[{"name":"Read","input_schema":{"type":"object"}},{"name":"DeferredTool","input_schema":{"type":"object"},"defer_loading":true}],"diagnostics":{"previous_message_id":null},"messages":[{"role":"user","content":"hi"}]}`)
		got := claudeCodeCLIBetasForEntrypoint(body, nil, true, config.ClaudeCloakEntrypointCLI)
		if got != claudeIssue8842NativeInteractiveBetas {
			t.Fatalf("cloaked interactive betas mismatch\n got: %s\nwant: %s", got, claudeIssue8842NativeInteractiveBetas)
		}
	})

	t.Run("cloaked print sdk-cli 14-beta verbatim order", func(t *testing.T) {
		body := []byte(`{"model":"claude-opus-5-5","max_tokens":64,"output_config":{"effort":"medium"},"diagnostics":{"previous_message_id":null},"messages":[{"role":"user","content":"hi"}]}`)
		got := claudeCodeCLIBetasForEntrypoint(body, nil, true, config.ClaudeCloakEntrypointSDKCLI)
		if got != claudeIssue8842NativePrintBetas {
			t.Fatalf("cloaked print betas mismatch\n got: %s\nwant: %s", got, claudeIssue8842NativePrintBetas)
		}
	})

	sessionID := "99999999-aaaa-4bbb-8ccc-dddddddddddd"
	userID := fmt.Sprintf(`{"device_id":"%s","account_uuid":"%s","session_id":"%s"}`, strings.Repeat("d", 64), "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee", sessionID)
	escapedUserID := strings.ReplaceAll(userID, `"`, `\"`)
	fp := computeFingerprint("hello beta 8842", "2.1.321")

	passthroughCases := []struct {
		name          string
		entrypoint    string
		identity      string
		incomingBetas string
		extraJSON     string
		wantBetas     string
	}{
		{
			name:       "passthrough interactive 16-beta verbatim order",
			entrypoint: config.ClaudeCloakEntrypointCLI,
			identity:   claudeCodeCLIIdentity,
			// Native Claude Code drops prompt-caching-scope, tool-provenance, mid-conversation-system-clear-at,
			// thinking-binding-controls, extended-cache-ttl, and cache-diagnosis when routed through a proxy.
			incomingBetas: "claude-code-20250219,interleaved-thinking-2025-05-14,context-management-2025-06-27,per-turn-control-2026-07-01,mid-conversation-tool-changes-2026-07-01,thinking-token-count-2026-05-13,advanced-tool-use-2025-11-20,effort-2025-11-24,thinking-display-updates-2026-08-18",
			extraJSON:     `,"thinking":{"type":"adaptive","display":"updates"},"output_config":{"effort":"medium"},"tools":[{"name":"Read","input_schema":{"type":"object"}},{"name":"DeferredTool","input_schema":{"type":"object"},"defer_loading":true}]`,
			wantBetas:     claudeIssue8842NativeInteractiveBetas,
		},
		{
			name:          "passthrough print sdk-cli 14-beta verbatim order",
			entrypoint:    config.ClaudeCloakEntrypointSDKCLI,
			identity:      claudeCodeSDKCLIIdentity,
			incomingBetas: "claude-code-20250219,interleaved-thinking-2025-05-14,context-management-2025-06-27,per-turn-control-2026-07-01,mid-conversation-tool-changes-2026-07-01,thinking-token-count-2026-05-13,effort-2025-11-24",
			extraJSON:     `,"output_config":{"effort":"medium"}`,
			wantBetas:     claudeIssue8842NativePrintBetas,
		},
	}

	for _, tc := range passthroughCases {
		t.Run(tc.name, func(t *testing.T) {
			var seenHeaders http.Header
			transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				seenHeaders = req.Header.Clone()
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}, "request-id": {"req_8842_beta"}},
					Body:       io.NopCloser(strings.NewReader(`{"id":"msg_8842_beta","type":"message","model":"claude-opus-5-5","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`)),
					Request:    req,
				}, nil
			})

			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
			auth := directClaudeOAuthAuth()
			auth.ID = "oauth-8842-beta-" + uuid.NewString()
			auth.Attributes["base_url"] = "https://api.anthropic.com"

			payload := []byte(`{"model":"claude-opus-5-5","max_tokens":64` + tc.extraJSON + `,"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.321.` + fp + `; cc_entrypoint=` + tc.entrypoint + `;"},{"type":"text","text":"` + tc.identity + `","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"hello beta 8842"}],"metadata":{"user_id":"` + escapedUserID + `"}}`)
			incoming := http.Header{
				"User-Agent":        {"claude-cli/2.1.321 (external, " + tc.entrypoint + ")"},
				"Anthropic-Beta":    {tc.incomingBetas},
				"Anthropic-Version": {"2023-06-01"},
				"Anthropic-Dangerous-Direct-Browser-Access": {"true"},
				"X-App":                    {"cli"},
				"X-Claude-Code-Session-Id": {sessionID},
				"X-Stainless-Os":           {"MacOS"},
				"X-Stainless-Arch":         {"arm64"},
			}
			opts := cliproxyexecutor.Options{
				SourceFormat: sdktranslator.FormatClaude,
				Headers:      incoming,
			}
			if _, errExec := NewClaudeExecutor(&config.Config{}).Execute(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-5-5", Payload: payload}, opts); errExec != nil {
				t.Fatalf("Execute() error = %v", errExec)
			}

			gotBetas := helps.HeaderValueCaseInsensitive(seenHeaders, "Anthropic-Beta")
			if gotBetas != tc.wantBetas {
				t.Fatalf("passthrough betas mismatch\n got: %s\nwant: %s", gotBetas, tc.wantBetas)
			}
		})
	}
}
