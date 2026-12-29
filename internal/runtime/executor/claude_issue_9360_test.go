package executor

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func executeClaudeCapture9360(
	t *testing.T,
	cfg *config.Config,
	auth *cliproxyauth.Auth,
	model string,
	payload []byte,
	opts cliproxyexecutor.Options,
	stream bool,
) []byte {
	t.Helper()
	var seenBody []byte
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		var errRead error
		seenBody, errRead = io.ReadAll(req.Body)
		if errRead != nil {
			t.Fatalf("read upstream body: %v", errRead)
		}
		if ojson.GetBytes(seenBody, "stream").Bool() {
			sse := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_9360_s\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"" + model + "\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\n" +
				"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\n" +
				"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/event-stream"}, "request-id": {"req_9360_s"}},
				Body:       io.NopCloser(strings.NewReader(sse)),
				Request:    req,
			}, nil
		}
		respBody := `{"id":"msg_9360","type":"message","model":"` + model + `","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}, "request-id": {"req_9360"}},
			Body:       io.NopCloser(strings.NewReader(respBody)),
			Request:    req,
		}, nil
	})

	execCtx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	req := cliproxyexecutor.Request{Model: model, Payload: payload}
	exec := NewClaudeExecutor(cfg)
	if stream {
		opts.Stream = true
		res, errStream := exec.ExecuteStream(execCtx, auth, req, opts)
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		for chunk := range res.Chunks {
			if chunk.Err != nil {
				t.Fatalf("stream chunk error = %v", chunk.Err)
			}
		}
	} else {
		if _, errExec := exec.Execute(execCtx, auth, req, opts); errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
	}
	return seenBody
}

func assertValidClaudeCCH9360(t *testing.T, body []byte) {
	t.Helper()
	offset, ok := claudeBillingCCHDigitsOffset(body)
	if !ok {
		t.Fatalf("expected Claude billing header cch= signature in body, found none: %s", string(body))
	}
	gotCCH := string(body[offset : offset+claudeCCHLength])
	resigned, errSign := signAnthropicMessagesBody(body)
	if errSign != nil {
		t.Fatalf("signAnthropicMessagesBody() error = %v", errSign)
	}
	if !bytes.Equal(resigned, body) {
		t.Errorf("CCH signature mismatch after key ordering (got cch=%s):\ngot:  %s\nwant: %s", gotCCH, string(body), string(resigned))
	}
}

func TestClaudeIssue9360_CloakedTopLevelKeyOrderMatchesNativeAcrossEntrypoints(t *testing.T) {
	helps.ResetClaudeDiagnosticsForTest()
	t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

	const model = "claude-sonnet-5-5"
	sdkCLICfg := &config.Config{
		Claude: config.ClaudeConfig{
			Cloak: config.ClaudeCloakDefaults{
				Entrypoint: config.ClaudeCloakEntrypointSDKCLI,
			},
		},
	}

	cases := []struct {
		name         string
		cfg          *config.Config
		sourceFormat sdktranslator.Format
		payload      func(stream bool) []byte
		wantKeys     []string
	}{
		{
			name:         "sdk-cli direct messages minimal",
			cfg:          sdkCLICfg,
			sourceFormat: sdktranslator.FormatClaude,
			payload: func(stream bool) []byte {
				if stream {
					return []byte(`{"model":"claude-sonnet-5-5","max_tokens":64,"system":"be concise","messages":[{"role":"user","content":"hello 9360"}],"stream":true}`)
				}
				return []byte(`{"model":"claude-sonnet-5-5","max_tokens":64,"system":"be concise","messages":[{"role":"user","content":"hello 9360"}]}`)
			},
			wantKeys: []string{"model", "messages", "system", "tools", "metadata", "max_tokens", "diagnostics", "stream"},
		},
		{
			name:         "sdk-cli direct messages full native keys scrambled",
			cfg:          sdkCLICfg,
			sourceFormat: sdktranslator.FormatClaude,
			payload: func(stream bool) []byte {
				streamLit := "false"
				if stream {
					streamLit = "true"
				}
				return []byte(`{"stream":` + streamLit + `,"output_config":{"effort":"low"},"max_tokens":64,"context_management":{"edits":[{"type":"clear_thinking_20251015","keep":"all"}]},"thinking":{"type":"adaptive"},"system":"be concise","messages":[{"role":"user","content":"hello 9360"}],"model":"claude-sonnet-5-5"}`)
			},
			wantKeys: []string{"model", "messages", "system", "tools", "metadata", "max_tokens", "thinking", "context_management", "output_config", "diagnostics", "stream"},
		},
		{
			name:         "sdk-cli openai chat completions",
			cfg:          sdkCLICfg,
			sourceFormat: sdktranslator.FormatOpenAI,
			payload: func(bool) []byte {
				return []byte(`{"model":"claude-sonnet-5-5","max_tokens":64,"messages":[{"role":"system","content":"be concise"},{"role":"user","content":"hello 9360"}]}`)
			},
			wantKeys: []string{"model", "messages", "system", "tools", "metadata", "max_tokens", "diagnostics", "stream"},
		},
		{
			name:         "sdk-cli openai responses",
			cfg:          sdkCLICfg,
			sourceFormat: sdktranslator.FormatOpenAIResponse,
			payload: func(bool) []byte {
				return []byte(`{"model":"claude-sonnet-5-5","instructions":"be concise","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello 9360"}]}]}`)
			},
			wantKeys: []string{"model", "messages", "system", "tools", "metadata", "max_tokens", "diagnostics", "stream"},
		},
		{
			name:         "sdk-cli gemini translated",
			cfg:          sdkCLICfg,
			sourceFormat: sdktranslator.FormatGemini,
			payload: func(bool) []byte {
				return []byte(`{"systemInstruction":{"parts":[{"text":"be concise"}]},"contents":[{"role":"user","parts":[{"text":"hello 9360"}]}]}`)
			},
			wantKeys: []string{"model", "messages", "system", "tools", "metadata", "max_tokens", "diagnostics", "stream"},
		},
		{
			name:         "default cli cloak with extra fields keeps relative extra order before diagnostics and stream",
			cfg:          &config.Config{},
			sourceFormat: sdktranslator.FormatClaude,
			payload: func(stream bool) []byte {
				if stream {
					return []byte(`{"model":"claude-sonnet-5-5","stop_sequences":["END"],"max_tokens":64,"tool_choice":{"type":"auto","disable_parallel_tool_use":false},"tools":[{"name":"echo","description":"echo","input_schema":{"type":"object"}}],"system":"be concise","messages":[{"role":"user","content":"hello 9360"}],"stream":true}`)
				}
				return []byte(`{"model":"claude-sonnet-5-5","stop_sequences":["END"],"max_tokens":64,"tool_choice":{"type":"auto","disable_parallel_tool_use":false},"tools":[{"name":"echo","description":"echo","input_schema":{"type":"object"}}],"system":"be concise","messages":[{"role":"user","content":"hello 9360"}]}`)
			},
			wantKeys: []string{"model", "messages", "system", "tools", "metadata", "max_tokens", "stop_sequences", "tool_choice", "diagnostics", "stream"},
		},
	}

	for _, stream := range []bool{false, true} {
		mode := "execute"
		if stream {
			mode = "stream"
		}
		for _, tc := range cases {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				auth := directClaudeOAuthAuth()
				auth.ID = "oauth-9360-" + mode + "-" + uuid.NewString()
				auth.Attributes["base_url"] = "https://api.anthropic.com"

				opts := cliproxyexecutor.Options{
					SourceFormat: tc.sourceFormat,
					Headers:      http.Header{"User-Agent": {"curl/8.7.1"}},
					Metadata:     map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: "sess-9360-" + uuid.NewString()},
				}

				seenBody := executeClaudeCapture9360(t, tc.cfg, auth, model, tc.payload(stream), opts, stream)
				gotKeys := topLevelJSONKeys(t, seenBody)
				if !slices.Equal(gotKeys, tc.wantKeys) {
					t.Errorf("top-level key order mismatch:\n got: %v\nwant: %v\nbody: %s", gotKeys, tc.wantKeys, string(seenBody))
				}
				assertValidClaudeCCH9360(t, seenBody)
			})
		}
	}

	t.Run("stream/sdk-cli omits absent stream key instead of synthesizing it", func(t *testing.T) {
		auth := directClaudeOAuthAuth()
		auth.ID = "oauth-9360-stream-absent-" + uuid.NewString()
		auth.Attributes["base_url"] = "https://api.anthropic.com"

		opts := cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatClaude,
			Headers:      http.Header{"User-Agent": {"curl/8.7.1"}},
			Metadata:     map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: "sess-9360-" + uuid.NewString()},
		}

		payload := []byte(`{"model":"claude-sonnet-5-5","max_tokens":64,"system":"be concise","messages":[{"role":"user","content":"hello 9360"}]}`)
		seenBody := executeClaudeCapture9360(t, sdkCLICfg, auth, model, payload, opts, true)
		gotKeys := topLevelJSONKeys(t, seenBody)
		wantKeys := []string{"model", "messages", "system", "tools", "metadata", "max_tokens", "diagnostics"}
		if !slices.Equal(gotKeys, wantKeys) {
			t.Fatalf("top-level key order mismatch:\n got: %v\nwant: %v\nbody: %s", gotKeys, wantKeys, string(seenBody))
		}
		assertValidClaudeCCH9360(t, seenBody)
	})
}

func TestClaudeIssue9360_PassthroughKeepsClientOrderAndPlacesDiagnosticsBeforeStream(t *testing.T) {
	helps.ResetClaudeDiagnosticsForTest()
	t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

	const model = "claude-sonnet-5-5"
	sdkCLICfg := &config.Config{
		Claude: config.ClaudeConfig{
			Cloak: config.ClaudeCloakDefaults{
				Entrypoint: config.ClaudeCloakEntrypointSDKCLI,
			},
		},
	}

	buildNativeHeaders := func(entrypoint, sessionID string) http.Header {
		betas := "claude-code-20250219,interleaved-thinking-2025-05-14,context-management-2025-06-27,per-turn-control-2026-07-01,mid-conversation-tool-changes-2026-07-01,thinking-token-count-2026-05-13,effort-2025-11-24"
		return http.Header{
			"User-Agent":     {"claude-cli/2.1.354 (external, " + entrypoint + ")"},
			"X-App":          {"cli"},
			"Anthropic-Beta": {betas},
			"Anthropic-Dangerous-Direct-Browser-Access": {"true"},
			"X-Claude-Code-Session-Id":                  {sessionID},
			"X-Stainless-Package-Version":               {"0.128.0"},
			"X-Stainless-Runtime-Version":               {"v26.12.1"},
			"X-Stainless-Os":                            {"MacOS"},
			"X-Stainless-Arch":                          {"arm64"},
		}
	}

	buildNativePayload := func(entrypoint, sessionID string, includeDiagnostics, streamVal bool, customOrder bool) []byte {
		fp := computeFingerprint("hello native 9360", "2.1.354")
		identity := claudeCodeSDKCLIIdentity
		if entrypoint == config.ClaudeCloakEntrypointCLI {
			identity = claudeCodeCLIIdentity
		}
		billing := "x-anthropic-billing-header: cc_version=2.1.354." + fp + "; cc_entrypoint=" + entrypoint + ";"
		userID := `{"device_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","account_uuid":"11111111-2222-4333-8444-555555555555","session_id":"` + sessionID + `"}`
		escapedUserID := strings.ReplaceAll(userID, `"`, `\"`)
		streamLit := "false"
		if streamVal {
			streamLit = "true"
		}
		diagPart := ""
		if includeDiagnostics {
			diagPart = `"diagnostics":{"previous_message_id":null},`
		}
		if customOrder {
			return []byte(`{"model":"` + model + `","max_tokens":64,"messages":[{"role":"user","content":"hello native 9360"}],"system":[{"type":"text","text":"` + billing + `"},{"type":"text","text":"` + identity + `","cache_control":{"type":"ephemeral"}}],"tools":[],"metadata":{"user_id":"` + escapedUserID + `"},"output_config":{"effort":"low"},` + diagPart + `"stream":` + streamLit + `}`)
		}
		return []byte(`{"model":"` + model + `","messages":[{"role":"user","content":"hello native 9360"}],"system":[{"type":"text","text":"` + billing + `"},{"type":"text","text":"` + identity + `","cache_control":{"type":"ephemeral"}}],"tools":[],"metadata":{"user_id":"` + escapedUserID + `"},"max_tokens":64,"thinking":{"type":"adaptive"},"context_management":{"edits":[{"type":"clear_thinking_20251015","keep":"all"}]},"output_config":{"effort":"low"},` + diagPart + `"stream":` + streamLit + `}`)
	}

	for _, stream := range []bool{false, true} {
		mode := "execute"
		if stream {
			mode = "stream"
		}

		t.Run(mode+"/native passthrough missing diagnostics inserts diagnostics before stream", func(t *testing.T) {
			sessionID := uuid.NewString()
			incoming := buildNativeHeaders(config.ClaudeCloakEntrypointSDKCLI, sessionID)
			payload := buildNativePayload(config.ClaudeCloakEntrypointSDKCLI, sessionID, false, stream, false)
			if det := helps.DetectClaudeCodeRequest(incoming, payload, false); !det.Confirmed {
				t.Fatal("fixture must be detected as confirmed native Claude Code")
			}

			auth := directClaudeOAuthAuth()
			auth.ID = "oauth-9360-pt-" + uuid.NewString()
			auth.Attributes["base_url"] = "https://api.anthropic.com"

			seenBody := executeClaudeCapture9360(t, sdkCLICfg, auth, model, payload, cliproxyexecutor.Options{
				SourceFormat: sdktranslator.FormatClaude,
				Headers:      incoming,
			}, stream)

			gotKeys := topLevelJSONKeys(t, seenBody)
			wantKeys := []string{"model", "messages", "system", "tools", "metadata", "max_tokens", "thinking", "context_management", "output_config", "diagnostics", "stream"}
			if !slices.Equal(gotKeys, wantKeys) {
				t.Errorf("passthrough key order mismatch:\n got: %v\nwant: %v\nbody: %s", gotKeys, wantKeys, string(seenBody))
			}
			assertValidClaudeCCH9360(t, seenBody)
		})

		t.Run(mode+"/native passthrough preserves client custom order while inserting diagnostics before stream", func(t *testing.T) {
			sessionID := uuid.NewString()
			incoming := buildNativeHeaders(config.ClaudeCloakEntrypointSDKCLI, sessionID)
			payload := buildNativePayload(config.ClaudeCloakEntrypointSDKCLI, sessionID, false, stream, true)
			if det := helps.DetectClaudeCodeRequest(incoming, payload, false); !det.Confirmed {
				t.Fatal("fixture must be detected as confirmed native Claude Code")
			}

			auth := directClaudeOAuthAuth()
			auth.ID = "oauth-9360-pt-custom-" + uuid.NewString()
			auth.Attributes["base_url"] = "https://api.anthropic.com"

			seenBody := executeClaudeCapture9360(t, sdkCLICfg, auth, model, payload, cliproxyexecutor.Options{
				SourceFormat: sdktranslator.FormatClaude,
				Headers:      incoming,
			}, stream)

			gotKeys := topLevelJSONKeys(t, seenBody)
			wantKeys := []string{"model", "max_tokens", "messages", "system", "tools", "metadata", "output_config", "diagnostics", "stream"}
			if !slices.Equal(gotKeys, wantKeys) {
				t.Errorf("passthrough unexpectedly reordered client keys:\n got: %v\nwant: %v\nbody: %s", gotKeys, wantKeys, string(seenBody))
			}
			assertValidClaudeCCH9360(t, seenBody)
		})

		t.Run(mode+"/native passthrough with existing diagnostics keeps diagnostics before stream", func(t *testing.T) {
			sessionID := uuid.NewString()
			incoming := buildNativeHeaders(config.ClaudeCloakEntrypointSDKCLI, sessionID)
			payload := buildNativePayload(config.ClaudeCloakEntrypointSDKCLI, sessionID, true, stream, false)
			if det := helps.DetectClaudeCodeRequest(incoming, payload, false); !det.Confirmed {
				t.Fatal("fixture must be detected as confirmed native Claude Code")
			}

			auth := directClaudeOAuthAuth()
			auth.ID = "oauth-9360-pt-existing-" + uuid.NewString()
			auth.Attributes["base_url"] = "https://api.anthropic.com"

			seenBody := executeClaudeCapture9360(t, sdkCLICfg, auth, model, payload, cliproxyexecutor.Options{
				SourceFormat: sdktranslator.FormatClaude,
				Headers:      incoming,
			}, stream)

			gotKeys := topLevelJSONKeys(t, seenBody)
			wantKeys := []string{"model", "messages", "system", "tools", "metadata", "max_tokens", "thinking", "context_management", "output_config", "diagnostics", "stream"}
			if !slices.Equal(gotKeys, wantKeys) {
				t.Errorf("passthrough with existing diagnostics key order mismatch:\n got: %v\nwant: %v\nbody: %s", gotKeys, wantKeys, string(seenBody))
			}
		})

		t.Run(mode+"/uncloaked direct api key keeps caller key order", func(t *testing.T) {
			auth := directClaudeAPIKeyAuth()
			auth.ID = "api-9360-uncloaked-" + uuid.NewString()
			auth.Attributes["base_url"] = "https://api.anthropic.com"

			streamLit := "false"
			if stream {
				streamLit = "true"
			}
			payload := []byte(`{"model":"` + model + `","max_tokens":64,"system":"be concise","messages":[{"role":"user","content":"hello"}],"stream":` + streamLit + `}`)
			seenBody := executeClaudeCapture9360(t, &config.Config{}, auth, model, payload, cliproxyexecutor.Options{
				SourceFormat: sdktranslator.FormatClaude,
				Headers:      http.Header{"User-Agent": {"pi (darwin; arm64)"}},
			}, stream)

			gotKeys := topLevelJSONKeys(t, seenBody)
			wantKeys := []string{"model", "max_tokens", "system", "messages", "stream"}
			if !slices.Equal(gotKeys, wantKeys) {
				t.Errorf("uncloaked request key order changed:\n got: %v\nwant: %v\nbody: %s", gotKeys, wantKeys, string(seenBody))
			}
		})
	}
}

func TestClaudeIssue9360_PayloadBarrierPreservedWithCanonicalOrdering(t *testing.T) {
	helps.ResetClaudeDiagnosticsForTest()
	t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

	const model = "claude-sonnet-5-5"
	cfg := &config.Config{
		Claude: config.ClaudeConfig{
			Cloak: config.ClaudeCloakDefaults{
				Entrypoint: config.ClaudeCloakEntrypointSDKCLI,
			},
		},
		Payload: config.PayloadConfig{
			Override: []config.PayloadRule{{
				Models: []config.PayloadModelRule{{Name: model, Protocol: "claude"}},
				Params: map[string]any{
					"output_config.effort": "medium",
					"custom_marker":        "kept",
				},
			}},
			Filter: []config.PayloadFilterRule{{
				Models: []config.PayloadModelRule{{Name: model, Protocol: "claude"}},
				Params: []string{"diagnostics"},
			}},
		},
	}

	for _, stream := range []bool{false, true} {
		mode := "execute"
		if stream {
			mode = "stream"
		}
		t.Run(mode, func(t *testing.T) {
			auth := directClaudeOAuthAuth()
			auth.ID = "oauth-9360-barrier-" + mode + "-" + uuid.NewString()
			auth.Attributes["base_url"] = "https://api.anthropic.com"

			payload := []byte(`{"model":"claude-sonnet-5-5","max_tokens":64,"system":"be concise","messages":[{"role":"user","content":"hello barrier"}]}`)
			if stream {
				payload = []byte(`{"model":"claude-sonnet-5-5","max_tokens":64,"system":"be concise","messages":[{"role":"user","content":"hello barrier"}],"stream":true}`)
			}
			before := helps.PayloadConfigEvaluationCount()
			seenBody := executeClaudeCapture9360(t, cfg, auth, model, payload, cliproxyexecutor.Options{
				SourceFormat: sdktranslator.FormatClaude,
				Headers:      http.Header{"User-Agent": {"curl/8.7.1"}},
			}, stream)

			if delta := helps.PayloadConfigEvaluationCount() - before; delta != 1 {
				t.Fatalf("PayloadConfigEvaluationCount delta = %d, want 1", delta)
			}
			if ojson.GetBytes(seenBody, "diagnostics").Exists() {
				t.Fatalf("filtered diagnostics must not be restored: %s", string(seenBody))
			}
			if got := ojson.GetBytes(seenBody, "output_config.effort").String(); got != "medium" {
				t.Fatalf("output_config.effort = %q, want medium", got)
			}
			if got := ojson.GetBytes(seenBody, "custom_marker").String(); got != "kept" {
				t.Fatalf("custom_marker = %q, want kept", got)
			}
			gotKeys := topLevelJSONKeys(t, seenBody)
			wantKeys := []string{"model", "messages", "system", "tools", "metadata", "max_tokens", "output_config", "custom_marker", "stream"}
			if !slices.Equal(gotKeys, wantKeys) {
				t.Errorf("key order with payload barrier mismatch:\n got: %v\nwant: %v\nbody: %s", gotKeys, wantKeys, string(seenBody))
			}
			assertValidClaudeCCH9360(t, seenBody)
		})
	}
}
