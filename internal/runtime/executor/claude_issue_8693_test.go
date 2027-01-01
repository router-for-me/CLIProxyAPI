package executor

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func extractBillingTagValueFor8693(billing, key string) string {
	needle := key + "="
	idx := strings.Index(billing, needle)
	if idx < 0 {
		return ""
	}
	val := billing[idx+len(needle):]
	if end := strings.IndexByte(val, ';'); end >= 0 {
		val = val[:end]
	}
	return strings.TrimSpace(val)
}

func assertBetaSubsequenceOrder(t *testing.T, betasHeader string, wantOrder []string) {
	t.Helper()
	parts := strings.Split(betasHeader, ",")
	indexOf := make(map[string]int, len(parts))
	for i, part := range parts {
		part = strings.TrimSpace(part)
		if part != "" {
			indexOf[part] = i
		}
	}
	prevIdx := -1
	prevBeta := ""
	for _, want := range wantOrder {
		idx, ok := indexOf[want]
		if !ok {
			t.Fatalf("Anthropic-Beta = %q, missing %q", betasHeader, want)
		}
		if idx <= prevIdx {
			t.Fatalf("Anthropic-Beta = %q, %q (idx %d) must appear after %q (idx %d)", betasHeader, want, idx, prevBeta, prevIdx)
		}
		prevIdx = idx
		prevBeta = want
	}
}

func TestClaudeExecutor_CloakedSDKCLIFirstPartySignals_Issue8693(t *testing.T) {
	helps.ResetClaudeDiagnosticsForTest()
	t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

	for _, stream := range []bool{false, true} {
		mode := "execute"
		if stream {
			mode = "stream"
		}
		t.Run(mode, func(t *testing.T) {
			var seenHeaders http.Header
			var seenBody []byte
			transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				seenBody, _ = io.ReadAll(req.Body)
				seenHeaders = req.Header.Clone()
				if stream {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"text/event-stream"}, "request-id": {"req_8693_cloaked_stream"}},
						Body: io.NopCloser(strings.NewReader(
							"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_8693_cloaked_s\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-opus-5-5\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
						)),
						Request: req,
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}, "request-id": {"req_8693_cloaked_exec"}},
					Body:       io.NopCloser(strings.NewReader(`{"id":"msg_8693_cloaked","type":"message","model":"claude-opus-5-5","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`)),
					Request:    req,
				}, nil
			})

			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
			auth := directClaudeOAuthAuth()
			auth.ID = "oauth-8693-cloaked-" + mode + "-" + uuid.NewString()
			auth.Attributes["base_url"] = "https://api.anthropic.com"
			auth.Attributes["cloak_entrypoint"] = "sdk-cli"

			payload := []byte(`{"model":"claude-opus-5-5","system":[{"type":"text","text":"caller prompt"}],"messages":[{"role":"user","content":"hello"}],"max_tokens":64}`)
			opts := cliproxyexecutor.Options{
				SourceFormat: sdktranslator.FormatClaude,
				Headers:      http.Header{"User-Agent": {"curl/8.7.1"}},
				Metadata:     map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: "sess-8693-cloaked-" + mode + "-" + uuid.NewString()},
			}
			exec := NewClaudeExecutor(&config.Config{})
			if stream {
				res, errStream := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-5-5", Payload: payload}, opts)
				if errStream != nil {
					t.Fatalf("ExecuteStream() error = %v", errStream)
				}
				for chunk := range res.Chunks {
					if chunk.Err != nil {
						t.Fatalf("stream chunk error = %v", chunk.Err)
					}
				}
			} else {
				if _, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-5-5", Payload: payload}, opts); errExec != nil {
					t.Fatalf("Execute() error = %v", errExec)
				}
			}

			billing := ojson.GetBytes(seenBody, "system.0.text").String()
			promptID := extractBillingTagValueFor8693(billing, "cc_prompt_id")
			if !helps.IsValidClaudePromptID(promptID) {
				t.Fatalf("billing = %q, want valid cc_prompt_id", billing)
			}
			if got := extractBillingTagValueFor8693(billing, "cc_entrypoint"); got != "sdk-cli" {
				t.Errorf("cc_entrypoint = %q, want sdk-cli (billing=%q)", got, billing)
			}
			if got := extractBillingTagValueFor8693(billing, "cc_turn_origin"); got != "sdk" {
				t.Errorf("cc_turn_origin = %q, want sdk (billing=%q)", got, billing)
			}
			if got := extractBillingTagValueFor8693(billing, "cc_prompt_index"); got != "1" {
				t.Errorf("cc_prompt_index = %q, want 1 (billing=%q)", got, billing)
			}
			if got := extractBillingTagValueFor8693(billing, "cc_turn_index"); got != "1" {
				t.Errorf("cc_turn_index = %q, want 1 (billing=%q)", got, billing)
			}
			if got := extractBillingTagValueFor8693(billing, "cc_exact_input"); got != "true" {
				t.Errorf("cc_exact_input = %q, want true (billing=%q)", got, billing)
			}
			if !ojson.GetBytes(seenBody, "diagnostics").IsObject() {
				t.Errorf("diagnostics missing from cloaked body: %s", seenBody)
			}

			if got := helps.HeaderValueCaseInsensitive(seenHeaders, "X-Claude-Code-Request-Class"); got != "main" {
				t.Errorf("X-Claude-Code-Request-Class = %q, want main", got)
			}
			if got := helps.HeaderValueCaseInsensitive(seenHeaders, "X-Claude-Code-Prompt-Id"); got != promptID {
				t.Errorf("X-Claude-Code-Prompt-Id = %q, want %q (matching billing cc_prompt_id)", got, promptID)
			}
			if got := helps.HeaderValueCaseInsensitive(seenHeaders, "X-Claude-Code-Sandy-Plover"); got != "[]" {
				t.Errorf("X-Claude-Code-Sandy-Plover = %q, want []", got)
			}

			betas := helps.HeaderValueCaseInsensitive(seenHeaders, "Anthropic-Beta")
			assertBetaSubsequenceOrder(t, betas, []string{
				"claude-code-20250219",
				"oauth-2025-04-20",
				"interleaved-thinking-2025-05-14",
				"context-management-2025-06-27",
				"prompt-caching-scope-2026-01-05",
				"per-turn-control-2026-07-01",
				"mid-conversation-tool-changes-2026-07-01",
				"tool-provenance-2026-10-26",
				"thinking-token-count-2026-05-13",
				"mid-conversation-system-clear-at-2026-08-21",
				"effort-2025-11-24",
				"thinking-binding-controls-2026-08-01",
				"extended-cache-ttl-2025-04-11",
				"cache-diagnosis-2026-04-07",
			})
		})
	}
}

func TestClaudeExecutor_PassthroughRestoresFirstPartySignalsAndContinuity_Issue8693(t *testing.T) {
	helps.ResetClaudeDiagnosticsForTest()
	t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

	for _, tc := range []struct {
		name           string
		entrypoint     string
		wantTurnOrigin string
		identity       string
		stream         bool
	}{
		{
			name:           "sdk-cli execute",
			entrypoint:     "sdk-cli",
			wantTurnOrigin: "sdk",
			identity:       claudeCodeSDKCLIIdentity,
			stream:         false,
		},
		{
			name:           "interactive cli stream",
			entrypoint:     "cli",
			wantTurnOrigin: "human",
			identity:       claudeCodeCLIIdentity,
			stream:         true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var capturedHeaders []http.Header
			var capturedBodies [][]byte
			call := 0
			transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				bodyBytes, _ := io.ReadAll(req.Body)
				capturedBodies = append(capturedBodies, bodyBytes)
				capturedHeaders = append(capturedHeaders, req.Header.Clone())
				call++
				reqID := fmt.Sprintf("req_8693_pt_%d", call)
				msgID := fmt.Sprintf("msg_8693_pt_%d", call)
				if tc.stream {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"text/event-stream"}, "request-id": {reqID}},
						Body: io.NopCloser(strings.NewReader(
							"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"" + msgID + "\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-opus-5-5\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
						)),
						Request: req,
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}, "request-id": {reqID}},
					Body:       io.NopCloser(strings.NewReader(`{"id":"` + msgID + `","type":"message","model":"claude-opus-5-5","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`)),
					Request:    req,
				}, nil
			})

			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
			sessionID := uuid.NewString()
			auth := directClaudeOAuthAuth()
			auth.ID = "oauth-8693-pt-" + uuid.NewString()
			auth.Attributes["base_url"] = "https://api.anthropic.com"

			// Slim request shape produced by real Claude Code 2.1.351 when
			// ANTHROPIC_BASE_URL points to a proxy instead of api.anthropic.com:
			// - omits X-Claude-Code-Request-Class / -Prompt-Id / -Sandy-Plover
			// - omits the 5 first-party betas
			// - omits cc_prompt_id / cc_turn_origin / cc_prompt_index / cc_turn_index
			// - omits diagnostics
			slimBetas := "claude-code-20250219,interleaved-thinking-2025-05-14,context-management-2025-06-27,per-turn-control-2026-07-01,mid-conversation-tool-changes-2026-07-01,thinking-token-count-2026-05-13,effort-2025-11-24"
			if tc.entrypoint == "cli" {
				slimBetas = "claude-code-20250219,interleaved-thinking-2025-05-14,redact-thinking-2026-02-12,context-management-2025-06-27,per-turn-control-2026-07-01,mid-conversation-tool-changes-2026-07-01,thinking-token-count-2026-05-13,effort-2025-11-24"
			}
			incoming := http.Header{
				"User-Agent":     {"claude-cli/2.1.351 (external, " + tc.entrypoint + ")"},
				"X-App":          {"cli"},
				"Anthropic-Beta": {slimBetas},
				"Anthropic-Dangerous-Direct-Browser-Access": {"true"},
				"X-Claude-Code-Session-Id":                  {sessionID},
				"X-Stainless-Package-Version":               {"0.128.0"},
				"X-Stainless-Runtime-Version":               {"v26.12.1"},
				"X-Stainless-Os":                            {"MacOS"},
				"X-Stainless-Arch":                          {"arm64"},
			}
			fp := computeFingerprint("first prompt", "2.1.351")
			userID := `{"device_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","account_uuid":"11111111-2222-4333-8444-555555555555","session_id":"` + sessionID + `"}`
			// For interactive CLI passthrough, mirror the real 3-block system layout
			// reported in the #8693 follow-up comment (billing; cached identity;
			// single cached merged prompt). Splitting the merged prompt block into
			// 4 blocks is intentionally deferred until raw split boundaries are
			// available; passthrough keeps the caller's 3-block layout intact while
			// completing all deterministic first-party signals.
			const mergedInteractivePrompt = "You are an interactive agent helping with software engineering tasks."
			buildPayload := func(messagesJSON string) []byte {
				billing := "x-anthropic-billing-header: cc_version=2.1.351." + fp + "; cc_entrypoint=" + tc.entrypoint + ";"
				systemJSON := `[{"type":"text","text":"` + billing + `"},{"type":"text","text":"` + tc.identity + `","cache_control":{"type":"ephemeral"}}]`
				if tc.entrypoint == config.ClaudeCloakEntrypointCLI {
					systemJSON = `[{"type":"text","text":"` + billing + `"},{"type":"text","text":"` + tc.identity + `","cache_control":{"type":"ephemeral"}},{"type":"text","text":"` + mergedInteractivePrompt + `","cache_control":{"type":"ephemeral"}}]`
				}
				return []byte(
					`{"model":"claude-opus-5-5","max_tokens":64,"system":` + systemJSON + `,"messages":` + messagesJSON + `,"metadata":{"user_id":"` + strings.ReplaceAll(userID, `"`, `\"`) + `"}}`,
				)
			}

			turn1 := buildPayload(`[{"role":"user","content":"first prompt"}]`)
			if det := helps.DetectClaudeCodeRequest(incoming, turn1, false); !det.Confirmed {
				t.Fatal("fixture must be detected as confirmed native Claude Code")
			}

			turn1Tool := buildPayload(`[{"role":"user","content":"first prompt"},{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"ok"}]}]`)
			turn2 := buildPayload(`[{"role":"user","content":"first prompt"},{"role":"assistant","content":"done"},{"role":"user","content":"second prompt"}]`)

			exec := NewClaudeExecutor(&config.Config{})
			// Deliberately omit ExecutionSessionMetadataKey: plain HTTP /v1/messages
			// passthrough provides only native X-Claude-Code-Session-Id / metadata.user_id.session_id.
			opts := cliproxyexecutor.Options{
				SourceFormat: sdktranslator.FormatClaude,
				Headers:      incoming,
			}
			send := func(payload []byte) {
				if tc.stream {
					res, errStream := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-5-5", Payload: payload}, opts)
					if errStream != nil {
						t.Fatalf("ExecuteStream() error = %v", errStream)
					}
					for chunk := range res.Chunks {
						if chunk.Err != nil {
							t.Fatalf("stream chunk error = %v", chunk.Err)
						}
					}
					return
				}
				if _, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-5-5", Payload: payload}, opts); errExec != nil {
					t.Fatalf("Execute() error = %v", errExec)
				}
			}

			send(turn1)
			send(turn1Tool)
			send(turn2)

			if len(capturedBodies) != 3 {
				t.Fatalf("captured %d requests, want 3", len(capturedBodies))
			}

			// Turn 1 assertions
			b1 := ojson.GetBytes(capturedBodies[0], "system.0.text").String()
			p1 := extractBillingTagValueFor8693(b1, "cc_prompt_id")
			if !helps.IsValidClaudePromptID(p1) {
				t.Fatalf("turn 1 billing missing valid cc_prompt_id: %q", b1)
			}
			if got := extractBillingTagValueFor8693(b1, "cc_turn_origin"); got != tc.wantTurnOrigin {
				t.Errorf("turn 1 cc_turn_origin = %q, want %q (billing=%q)", got, tc.wantTurnOrigin, b1)
			}
			if got := extractBillingTagValueFor8693(b1, "cc_prompt_index"); got != "1" {
				t.Errorf("turn 1 cc_prompt_index = %q, want 1 (billing=%q)", got, b1)
			}
			if got := extractBillingTagValueFor8693(b1, "cc_turn_index"); got != "1" {
				t.Errorf("turn 1 cc_turn_index = %q, want 1 (billing=%q)", got, b1)
			}
			if got := extractBillingTagValueFor8693(b1, "cc_exact_input"); got != "true" {
				t.Errorf("turn 1 cc_exact_input = %q, want true (billing=%q)", got, b1)
			}
			if got := ojson.GetBytes(capturedBodies[0], "diagnostics.previous_message_id"); !got.Exists() || got.Type != ojson.Null {
				t.Errorf("turn 1 diagnostics.previous_message_id = %q (exists=%v), want null", got.Raw, got.Exists())
			}
			if tc.entrypoint == config.ClaudeCloakEntrypointCLI {
				if gotBlocks := len(ojson.GetBytes(capturedBodies[0], "system").Array()); gotBlocks != 3 {
					t.Errorf("interactive turn 1 system block count = %d, want 3", gotBlocks)
				}
				if gotMerged := ojson.GetBytes(capturedBodies[0], "system.2.text").String(); gotMerged != mergedInteractivePrompt {
					t.Errorf("interactive turn 1 system.2.text = %q, want %q", gotMerged, mergedInteractivePrompt)
				}
			}
			if got := helps.HeaderValueCaseInsensitive(capturedHeaders[0], "X-Claude-Code-Request-Class"); got != "main" {
				t.Errorf("turn 1 X-Claude-Code-Request-Class = %q, want main", got)
			}
			if got := helps.HeaderValueCaseInsensitive(capturedHeaders[0], "X-Claude-Code-Prompt-Id"); got != p1 {
				t.Errorf("turn 1 X-Claude-Code-Prompt-Id = %q, want %q", got, p1)
			}
			if got := helps.HeaderValueCaseInsensitive(capturedHeaders[0], "X-Claude-Code-Sandy-Plover"); got != "[]" {
				t.Errorf("turn 1 X-Claude-Code-Sandy-Plover = %q, want []", got)
			}
			wantBetas := []string{
				"claude-code-20250219",
				"oauth-2025-04-20",
				"interleaved-thinking-2025-05-14",
				"context-management-2025-06-27",
				"prompt-caching-scope-2026-01-05",
				"per-turn-control-2026-07-01",
				"mid-conversation-tool-changes-2026-07-01",
				"tool-provenance-2026-10-26",
				"thinking-token-count-2026-05-13",
				"mid-conversation-system-clear-at-2026-08-21",
				"effort-2025-11-24",
				"thinking-binding-controls-2026-08-01",
				"extended-cache-ttl-2025-04-11",
				"cache-diagnosis-2026-04-07",
			}
			assertBetaSubsequenceOrder(t, helps.HeaderValueCaseInsensitive(capturedHeaders[0], "Anthropic-Beta"), wantBetas)

			// Turn 1.1 tool continuation: same cc_prompt_id, prompt_index=1, turn_index=1, diagnostics chains msg_8693_pt_1
			b1Tool := ojson.GetBytes(capturedBodies[1], "system.0.text").String()
			if got := extractBillingTagValueFor8693(b1Tool, "cc_prompt_id"); got != p1 {
				t.Errorf("tool continuation cc_prompt_id = %q, want reused %q (billing=%q)", got, p1, b1Tool)
			}
			if got := extractBillingTagValueFor8693(b1Tool, "cc_prompt_index"); got != "1" {
				t.Errorf("tool continuation cc_prompt_index = %q, want 1 (billing=%q)", got, b1Tool)
			}
			if got := extractBillingTagValueFor8693(b1Tool, "cc_turn_index"); got != "1" {
				t.Errorf("tool continuation cc_turn_index = %q, want 1 (billing=%q)", got, b1Tool)
			}
			if got := extractBillingTagValueFor8693(b1Tool, "cc_exact_input"); got != "true" {
				t.Errorf("tool continuation cc_exact_input = %q, want true (billing=%q)", got, b1Tool)
			}
			if got := ojson.GetBytes(capturedBodies[1], "diagnostics.previous_message_id").String(); got != "msg_8693_pt_1" {
				t.Errorf("tool continuation diagnostics.previous_message_id = %q, want msg_8693_pt_1", got)
			}
			if got := helps.HeaderValueCaseInsensitive(capturedHeaders[1], "X-Claude-Code-Prompt-Id"); got != p1 {
				t.Errorf("tool continuation X-Claude-Code-Prompt-Id = %q, want %q", got, p1)
			}

			// Turn 2 new user prompt: fresh cc_prompt_id, prompt_index=2, turn_index=2, diagnostics chains msg_8693_pt_2
			b2 := ojson.GetBytes(capturedBodies[2], "system.0.text").String()
			p2 := extractBillingTagValueFor8693(b2, "cc_prompt_id")
			if !helps.IsValidClaudePromptID(p2) || p2 == p1 {
				t.Fatalf("turn 2 cc_prompt_id = %q, want fresh UUID distinct from %q (billing=%q)", p2, p1, b2)
			}
			if got := extractBillingTagValueFor8693(b2, "cc_prompt_index"); got != "2" {
				t.Errorf("turn 2 cc_prompt_index = %q, want 2 (billing=%q)", got, b2)
			}
			if got := extractBillingTagValueFor8693(b2, "cc_turn_index"); got != "2" {
				t.Errorf("turn 2 cc_turn_index = %q, want 2 (billing=%q)", got, b2)
			}
			if got := extractBillingTagValueFor8693(b2, "cc_exact_input"); got != "true" {
				t.Errorf("turn 2 cc_exact_input = %q, want true (billing=%q)", got, b2)
			}
			if got := ojson.GetBytes(capturedBodies[2], "diagnostics.previous_message_id").String(); got != "msg_8693_pt_2" {
				t.Errorf("turn 2 diagnostics.previous_message_id = %q, want msg_8693_pt_2", got)
			}
			if got := helps.HeaderValueCaseInsensitive(capturedHeaders[2], "X-Claude-Code-Prompt-Id"); got != p2 {
				t.Errorf("turn 2 X-Claude-Code-Prompt-Id = %q, want %q", got, p2)
			}
		})
	}
}

func TestClaudeExecutor_FirstPartySignalBoundaries_Issue8693(t *testing.T) {
	helps.ResetClaudeDiagnosticsForTest()
	t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

	t.Run("passthrough respects inject-diagnostics false and omits cache-diagnosis", func(t *testing.T) {
		var seenBody []byte
		var seenHeaders http.Header
		transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			seenBody, _ = io.ReadAll(req.Body)
			seenHeaders = req.Header.Clone()
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"id":"msg_nodiag","type":"message","model":"claude-opus-5-5","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`)),
				Request:    req,
			}, nil
		})
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
		sessionID := uuid.NewString()
		auth := directClaudeOAuthAuth()
		auth.ID = "oauth-8693-nodiag-" + uuid.NewString()
		auth.Attributes["base_url"] = "https://api.anthropic.com"

		fp := computeFingerprint("hello", "2.1.351")
		userID := `{"device_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","account_uuid":"11111111-2222-4333-8444-555555555555","session_id":"` + sessionID + `"}`
		payload := []byte(`{"model":"claude-opus-5-5","max_tokens":64,"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.351.` + fp + `; cc_entrypoint=cli;"},{"type":"text","text":"` + claudeCodeCLIIdentity + `","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"hello"}],"metadata":{"user_id":"` + strings.ReplaceAll(userID, `"`, `\"`) + `"}}`)
		incoming := http.Header{
			"User-Agent":     {"claude-cli/2.1.351 (external, cli)"},
			"X-App":          {"cli"},
			"Anthropic-Beta": {"claude-code-20250219,interleaved-thinking-2025-05-14,context-management-2025-06-27,per-turn-control-2026-07-01,mid-conversation-tool-changes-2026-07-01,thinking-token-count-2026-05-13,effort-2025-11-24"},
			"Anthropic-Dangerous-Direct-Browser-Access": {"true"},
			"X-Claude-Code-Session-Id":                  {sessionID},
			"X-Stainless-Package-Version":               {"0.128.0"},
			"X-Stainless-Runtime-Version":               {"v26.12.1"},
			"X-Stainless-Os":                            {"MacOS"},
			"X-Stainless-Arch":                          {"arm64"},
		}
		injectOff := false
		cfg := &config.Config{ClaudeHeaderDefaults: config.ClaudeHeaderDefaults{InjectDiagnostics: &injectOff}}
		if _, errExec := NewClaudeExecutor(cfg).Execute(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-5-5", Payload: payload}, cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatClaude,
			Headers:      incoming,
		}); errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
		if ojson.GetBytes(seenBody, "diagnostics").Exists() {
			t.Errorf("diagnostics injected despite inject-diagnostics=false: %s", seenBody)
		}
		if betas := helps.HeaderValueCaseInsensitive(seenHeaders, "Anthropic-Beta"); strings.Contains(betas, claudeCacheDiagnosisBeta) {
			t.Errorf("Anthropic-Beta = %q, must omit %s when diagnostics disabled", betas, claudeCacheDiagnosisBeta)
		}
	})

	t.Run("payload config filtering diagnostics keeps billing turn continuity across turns", func(t *testing.T) {
		var seenBodies [][]byte
		var seenHeaders []http.Header
		reqIndex := 0
		transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			reqIndex++
			bodyBytes, errRead := io.ReadAll(req.Body)
			if errRead != nil {
				return nil, errRead
			}
			seenBodies = append(seenBodies, bodyBytes)
			seenHeaders = append(seenHeaders, req.Header.Clone())
			return &http.Response{
				StatusCode: http.StatusOK,
				Header: func() http.Header {
					h := http.Header{"Content-Type": {"application/json"}}
					// Omit Request-Id on turn 2 to prove billing continuity relies on
					// committed session state even when diagnostics is filtered and no
					// request-id header is returned.
					if reqIndex != 2 {
						h.Set("Request-Id", fmt.Sprintf("req_barrier_%d", reqIndex))
					}
					return h
				}(),
				Body:    io.NopCloser(strings.NewReader(fmt.Sprintf(`{"id":"msg_barrier_%d","type":"message","model":"claude-opus-5-5","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`, reqIndex))),
				Request: req,
			}, nil
		})
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
		sessionID := uuid.NewString()
		auth := directClaudeOAuthAuth()
		auth.ID = "oauth-8693-barrier-" + uuid.NewString()
		auth.Attributes["base_url"] = "https://api.anthropic.com"

		fp := computeFingerprint("hello", "2.1.351")
		userID := `{"device_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","account_uuid":"11111111-2222-4333-8444-555555555555","session_id":"` + sessionID + `"}`
		buildTurn := func(messagesJSON string) []byte {
			return []byte(`{"model":"claude-opus-5-5","max_tokens":64,"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.351.` + fp + `; cc_entrypoint=cli;"},{"type":"text","text":"` + claudeCodeCLIIdentity + `","cache_control":{"type":"ephemeral"}}],"messages":` + messagesJSON + `,"metadata":{"user_id":"` + strings.ReplaceAll(userID, `"`, `\"`) + `"}}`)
		}
		incoming := http.Header{
			"User-Agent":     {"claude-cli/2.1.351 (external, cli)"},
			"X-App":          {"cli"},
			"Anthropic-Beta": {"claude-code-20250219,interleaved-thinking-2025-05-14,context-management-2025-06-27"},
			"Anthropic-Dangerous-Direct-Browser-Access": {"true"},
			"X-Claude-Code-Session-Id":                  {sessionID},
			"X-Stainless-Package-Version":               {"0.128.0"},
			"X-Stainless-Runtime-Version":               {"v26.12.1"},
			"X-Stainless-Os":                            {"MacOS"},
			"X-Stainless-Arch":                          {"arm64"},
		}
		cfg := &config.Config{
			Payload: config.PayloadConfig{
				Filter: []config.PayloadFilterRule{
					{
						Models: []config.PayloadModelRule{{Name: "claude-*", Protocol: "claude"}},
						Params: []string{"diagnostics"},
					},
				},
			},
		}
		exec := NewClaudeExecutor(cfg)
		turns := [][]byte{
			buildTurn(`[{"role":"user","content":"hello"}]`),
			buildTurn(`[{"role":"user","content":"hello"},{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"ok"}]}]`),
			buildTurn(`[{"role":"user","content":"hello"},{"role":"assistant","content":"done"},{"role":"user","content":"follow up"}]`),
		}
		for i, turnPayload := range turns {
			if _, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-5-5", Payload: turnPayload}, cliproxyexecutor.Options{
				SourceFormat: sdktranslator.FormatClaude,
				Headers:      incoming,
			}); errExec != nil {
				t.Fatalf("turn %d Execute() error = %v", i+1, errExec)
			}
			if ojson.GetBytes(seenBodies[i], "diagnostics").Exists() {
				t.Errorf("turn %d diagnostics survived payload filter rule: %s", i+1, seenBodies[i])
			}
			if betas := helps.HeaderValueCaseInsensitive(seenHeaders[i], "Anthropic-Beta"); strings.Contains(betas, claudeCacheDiagnosisBeta) {
				t.Errorf("turn %d Anthropic-Beta = %q, must omit %s after diagnostics filtered", i+1, betas, claudeCacheDiagnosisBeta)
			}
		}
		b1 := ojson.GetBytes(seenBodies[0], "system.0.text").String()
		b2 := ojson.GetBytes(seenBodies[1], "system.0.text").String()
		b3 := ojson.GetBytes(seenBodies[2], "system.0.text").String()
		p1 := extractBillingTagValueFor8693(b1, "cc_prompt_id")
		if !helps.IsValidClaudePromptID(p1) || extractBillingTagValueFor8693(b1, "cc_prompt_index") != "1" || extractBillingTagValueFor8693(b1, "cc_turn_index") != "1" || extractBillingTagValueFor8693(b1, "cc_exact_input") != "true" {
			t.Fatalf("turn 1 billing = %q, want valid prompt_id + 1/1 + cc_exact_input=true", b1)
		}
		if extractBillingTagValueFor8693(b2, "cc_prompt_id") != p1 ||
			extractBillingTagValueFor8693(b2, "cc_prompt_index") != "1" ||
			extractBillingTagValueFor8693(b2, "cc_turn_index") != "1" ||
			extractBillingTagValueFor8693(b2, "cc_exact_input") != "true" ||
			extractBillingTagValueFor8693(b2, "cc_prev_req") != "req_barrier_1" {
			t.Fatalf("turn 2 tool continuation billing = %q, want prompt_id=%q 1/1 cc_exact_input=true prev_req=req_barrier_1", b2, p1)
		}
		p3 := extractBillingTagValueFor8693(b3, "cc_prompt_id")
		if !helps.IsValidClaudePromptID(p3) || p3 == p1 ||
			extractBillingTagValueFor8693(b3, "cc_prompt_index") != "2" ||
			extractBillingTagValueFor8693(b3, "cc_turn_index") != "2" ||
			extractBillingTagValueFor8693(b3, "cc_exact_input") != "true" {
			t.Fatalf("turn 3 next user prompt billing = %q, want fresh prompt_id (!=%q) and 2/2 + cc_exact_input=true even without request-id header", b3, p1)
		}
	})

	t.Run("custom gateway does not synthesize first-party headers, turn counters, or passthrough beta/diagnostics additions", func(t *testing.T) {
		var seenHeaders http.Header
		var seenBody []byte
		transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			seenHeaders = req.Header.Clone()
			seenBody, _ = io.ReadAll(req.Body)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"id":"msg_gw","type":"message","model":"claude-opus-5-5","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`)),
				Request:    req,
			}, nil
		})
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))

		// 1) Cloaked OAuth request to custom gateway must omit first-party
		// X-Claude-Code-* headers and turn counters.
		auth := directClaudeOAuthAuth()
		auth.ID = "oauth-8693-gw-" + uuid.NewString()
		auth.Attributes["base_url"] = "https://gateway.example.com"
		payload := []byte(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"hello"}],"max_tokens":64}`)
		if _, errExec := NewClaudeExecutor(&config.Config{}).Execute(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-5-5", Payload: payload}, cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatClaude,
			Headers:      http.Header{"User-Agent": {"curl/8.7.1"}},
		}); errExec != nil {
			t.Fatalf("Execute(cloaked gw) error = %v", errExec)
		}
		for _, hdr := range []string{"X-Claude-Code-Request-Class", "X-Claude-Code-Prompt-Id", "X-Claude-Code-Sandy-Plover"} {
			if got := helps.HeaderValueCaseInsensitive(seenHeaders, hdr); got != "" {
				t.Errorf("custom gateway cloaked unexpectedly sent %s = %q", hdr, got)
			}
		}
		billing := ojson.GetBytes(seenBody, "system.0.text").String()
		if strings.Contains(billing, "cc_prompt_index=") || strings.Contains(billing, "cc_turn_index=") || strings.Contains(billing, "cc_exact_input=") {
			t.Errorf("custom gateway cloaked billing should not include turn counters or cc_exact_input: %q", billing)
		}

		// 2) Confirmed Claude Code passthrough to custom gateway must not merge
		// first-party-only betas, inject diagnostics, or add turn headers/counters.
		sessionID := uuid.NewString()
		fp := computeFingerprint("hello gw", "2.1.351")
		userID := `{"device_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","account_uuid":"11111111-2222-4333-8444-555555555555","session_id":"` + sessionID + `"}`
		ptPayload := []byte(`{"model":"claude-opus-5-5","max_tokens":64,"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.351.` + fp + `; cc_entrypoint=cli;"},{"type":"text","text":"` + claudeCodeCLIIdentity + `","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"hello gw"}],"metadata":{"user_id":"` + strings.ReplaceAll(userID, `"`, `\"`) + `"}}`)
		ptHeaders := http.Header{
			"User-Agent":     {"claude-cli/2.1.351 (external, cli)"},
			"X-App":          {"cli"},
			"Anthropic-Beta": {"claude-code-20250219,interleaved-thinking-2025-05-14,context-management-2025-06-27"},
			"Anthropic-Dangerous-Direct-Browser-Access": {"true"},
			"X-Claude-Code-Session-Id":                  {sessionID},
			"X-Stainless-Package-Version":               {"0.128.0"},
			"X-Stainless-Runtime-Version":               {"v26.12.1"},
			"X-Stainless-Os":                            {"MacOS"},
			"X-Stainless-Arch":                          {"arm64"},
		}
		if _, errExec := NewClaudeExecutor(&config.Config{}).Execute(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-5-5", Payload: ptPayload}, cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatClaude,
			Headers:      ptHeaders,
		}); errExec != nil {
			t.Fatalf("Execute(passthrough gw) error = %v", errExec)
		}
		for _, hdr := range []string{"X-Claude-Code-Request-Class", "X-Claude-Code-Prompt-Id", "X-Claude-Code-Sandy-Plover"} {
			if got := helps.HeaderValueCaseInsensitive(seenHeaders, hdr); got != "" {
				t.Errorf("custom gateway passthrough unexpectedly sent %s = %q", hdr, got)
			}
		}
		betas := helps.HeaderValueCaseInsensitive(seenHeaders, "Anthropic-Beta")
		for _, forbidden := range []string{claudeToolProvenanceBeta, claudeThinkingBindingBeta, claudeCacheDiagnosisBeta, "mid-conversation-system-clear-at-2026-08-21"} {
			if strings.Contains(betas, forbidden) {
				t.Errorf("custom gateway passthrough Anthropic-Beta = %q, must not merge %s", betas, forbidden)
			}
		}
		if ojson.GetBytes(seenBody, "diagnostics").Exists() {
			t.Errorf("custom gateway passthrough unexpectedly injected diagnostics: %s", seenBody)
		}
		ptBilling := ojson.GetBytes(seenBody, "system.0.text").String()
		if strings.Contains(ptBilling, "cc_prompt_index=") || strings.Contains(ptBilling, "cc_turn_index=") || strings.Contains(ptBilling, "cc_exact_input=") {
			t.Errorf("custom gateway passthrough billing should not include turn counters or cc_exact_input: %q", ptBilling)
		}
	})

	t.Run("passthrough with thread preserves caller capabilities and first-party beta order", func(t *testing.T) {
		var seenHeaders http.Header
		var seenBody []byte
		transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			seenHeaders = req.Header.Clone()
			var errRead error
			seenBody, errRead = io.ReadAll(req.Body)
			if errRead != nil {
				return nil, errRead
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"id":"msg_thread","type":"message","model":"claude-opus-5-5","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`)),
				Request:    req,
			}, nil
		})
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
		sessionID := uuid.NewString()
		auth := directClaudeOAuthAuth()
		auth.ID = "oauth-8693-thread-" + uuid.NewString()
		auth.Attributes["base_url"] = "https://api.anthropic.com"

		fp := computeFingerprint("hello thread", "2.1.351")
		userID := `{"device_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","account_uuid":"11111111-2222-4333-8444-555555555555","session_id":"` + sessionID + `"}`
		payload := []byte(`{"model":"claude-opus-5-5","max_tokens":64,"thread":{"type":"create"},"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.351.` + fp + `; cc_entrypoint=cli;"},{"type":"text","text":"` + claudeCodeCLIIdentity + `","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"hello thread"}],"metadata":{"user_id":"` + strings.ReplaceAll(userID, `"`, `\"`) + `"}}`)
		incoming := http.Header{
			"User-Agent":     {"claude-cli/2.1.351 (external, cli)"},
			"X-App":          {"cli"},
			"Anthropic-Beta": {"claude-code-20250219,interleaved-thinking-2025-05-14,redact-thinking-2026-02-12,context-management-2025-06-27,per-turn-control-2026-07-01,mid-conversation-tool-changes-2026-07-01,thinking-token-count-2026-05-13,effort-2025-11-24,message-threads-2026-08-12,custom-thread-cap-2026-09-01"},
			"Anthropic-Dangerous-Direct-Browser-Access": {"true"},
			"X-Claude-Code-Session-Id":                  {sessionID},
			"X-Stainless-Package-Version":               {"0.128.0"},
			"X-Stainless-Runtime-Version":               {"v26.12.1"},
			"X-Stainless-Os":                            {"MacOS"},
			"X-Stainless-Arch":                          {"arm64"},
		}
		if _, errExec := NewClaudeExecutor(&config.Config{}).Execute(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-5-5", Payload: payload}, cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatClaude,
			Headers:      incoming,
		}); errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
		gotBetas := helps.HeaderValueCaseInsensitive(seenHeaders, "Anthropic-Beta")
		assertBetaSubsequenceOrder(t, gotBetas, []string{
			"claude-code-20250219",
			"oauth-2025-04-20",
			"interleaved-thinking-2025-05-14",
			"redact-thinking-2026-02-12",
			"context-management-2025-06-27",
			"prompt-caching-scope-2026-01-05",
			"per-turn-control-2026-07-01",
			"mid-conversation-tool-changes-2026-07-01",
			"tool-provenance-2026-10-26",
			"thinking-token-count-2026-05-13",
			"mid-conversation-system-clear-at-2026-08-21",
			"effort-2025-11-24",
			"thinking-binding-controls-2026-08-01",
			"extended-cache-ttl-2025-04-11",
			"cache-diagnosis-2026-04-07",
			"message-threads-2026-08-12",
			"custom-thread-cap-2026-09-01",
		})

		// Also verify that a thread create turn whose final upstream body actually
		// keeps thinking.type=disabled (using claude-sonnet-4-6, which allows
		// disabling thinking) preserves caller-declared effort/thinking-display-updates
		// capabilities ahead of extended-cache-ttl, cache-diagnosis, and message-threads.
		disabledPayload := []byte(`{"model":"claude-sonnet-4-6","max_tokens":64,"thread":{"type":"create"},"thinking":{"type":"disabled"},"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.351.` + fp + `; cc_entrypoint=cli;"},{"type":"text","text":"` + claudeCodeCLIIdentity + `","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"hello thread"}],"metadata":{"user_id":"` + strings.ReplaceAll(userID, `"`, `\"`) + `"}}`)
		disabledIncoming := incoming.Clone()
		disabledIncoming.Set("Anthropic-Beta", "claude-code-20250219,interleaved-thinking-2025-05-14,context-management-2025-06-27,thinking-token-count-2026-05-13,effort-2025-11-24,thinking-display-updates-2026-08-18,message-threads-2026-08-12,custom-thread-cap-2026-09-01")
		if _, errExec := NewClaudeExecutor(&config.Config{}).Execute(ctx, auth, cliproxyexecutor.Request{Model: "claude-sonnet-4-6", Payload: disabledPayload}, cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatClaude,
			Headers:      disabledIncoming,
		}); errExec != nil {
			t.Fatalf("Execute(disabled-thinking thread) error = %v", errExec)
		}
		if gotThinkingType := ojson.GetBytes(seenBody, "thinking.type").String(); gotThinkingType != "disabled" {
			t.Fatalf("final upstream thinking.type = %q, want disabled (body=%s)", gotThinkingType, seenBody)
		}
		gotDisabledBetas := helps.HeaderValueCaseInsensitive(seenHeaders, "Anthropic-Beta")
		wantDisabledOrder := []string{
			"claude-code-20250219",
			"oauth-2025-04-20",
			"interleaved-thinking-2025-05-14",
			"context-management-2025-06-27",
			"prompt-caching-scope-2026-01-05",
			"tool-provenance-2026-10-26",
			"thinking-token-count-2026-05-13",
			"effort-2025-11-24",
			"thinking-display-updates-2026-08-18",
			"extended-cache-ttl-2025-04-11",
			"cache-diagnosis-2026-04-07",
			"message-threads-2026-08-12",
			"custom-thread-cap-2026-09-01",
		}
		assertBetaSubsequenceOrder(t, gotDisabledBetas, wantDisabledOrder)

		// Repeat with effort and thinking-display-updates declared in the JSON
		// body's "betas" array instead of the Anthropic-Beta header; relative
		// first-party ordering must remain identical.
		bodyDeclaredPayload := []byte(`{"model":"claude-sonnet-4-6","max_tokens":64,"thread":{"type":"create"},"thinking":{"type":"disabled"},"betas":["effort-2025-11-24","thinking-display-updates-2026-08-18"],"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.351.` + fp + `; cc_entrypoint=cli;"},{"type":"text","text":"` + claudeCodeCLIIdentity + `","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"hello thread"}],"metadata":{"user_id":"` + strings.ReplaceAll(userID, `"`, `\"`) + `"}}`)
		bodyDeclaredIncoming := incoming.Clone()
		bodyDeclaredIncoming.Set("Anthropic-Beta", "claude-code-20250219,interleaved-thinking-2025-05-14,context-management-2025-06-27,thinking-token-count-2026-05-13,message-threads-2026-08-12,custom-thread-cap-2026-09-01")
		if _, errExec := NewClaudeExecutor(&config.Config{}).Execute(ctx, auth, cliproxyexecutor.Request{Model: "claude-sonnet-4-6", Payload: bodyDeclaredPayload}, cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatClaude,
			Headers:      bodyDeclaredIncoming,
		}); errExec != nil {
			t.Fatalf("Execute(body-betas disabled-thinking thread) error = %v", errExec)
		}
		if gotThinkingType := ojson.GetBytes(seenBody, "thinking.type").String(); gotThinkingType != "disabled" {
			t.Fatalf("body-betas final upstream thinking.type = %q, want disabled (body=%s)", gotThinkingType, seenBody)
		}
		gotBodyDeclaredBetas := helps.HeaderValueCaseInsensitive(seenHeaders, "Anthropic-Beta")
		assertBetaSubsequenceOrder(t, gotBodyDeclaredBetas, wantDisabledOrder)
	})

	t.Run("count_tokens and quota probe omit first-party turn headers", func(t *testing.T) {
		var seenHeaders http.Header
		transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			seenHeaders = req.Header.Clone()
			if strings.HasSuffix(req.URL.Path, "/count_tokens") {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"input_tokens":10}`)),
					Request:    req,
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"id":"msg_probe","type":"message","model":"claude-haiku-4-5-20251001","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`)),
				Request:    req,
			}, nil
		})
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
		auth := directClaudeOAuthAuth()
		auth.ID = "oauth-8693-probe-" + uuid.NewString()
		auth.Attributes["base_url"] = "https://api.anthropic.com"
		exec := NewClaudeExecutor(&config.Config{})

		// count_tokens
		if _, errCount := exec.CountTokens(ctx, auth, cliproxyexecutor.Request{
			Model:   "claude-opus-5-5",
			Payload: []byte(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"hello"}]}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude}); errCount != nil {
			t.Fatalf("CountTokens() error = %v", errCount)
		}
		for _, hdr := range []string{"X-Claude-Code-Request-Class", "X-Claude-Code-Prompt-Id", "X-Claude-Code-Sandy-Plover"} {
			if got := helps.HeaderValueCaseInsensitive(seenHeaders, hdr); got != "" {
				t.Errorf("count_tokens unexpectedly sent %s = %q", hdr, got)
			}
		}

		// quota probe (max_tokens: 1)
		if _, errProbe := exec.Execute(ctx, auth, cliproxyexecutor.Request{
			Model:   "claude-haiku-4-5-20251001",
			Payload: []byte(`{"model":"claude-haiku-4-5-20251001","max_tokens":1,"messages":[{"role":"user","content":"quota"}]}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude}); errProbe != nil {
			t.Fatalf("Execute(probe) error = %v", errProbe)
		}
		for _, hdr := range []string{"X-Claude-Code-Request-Class", "X-Claude-Code-Prompt-Id", "X-Claude-Code-Sandy-Plover"} {
			if got := helps.HeaderValueCaseInsensitive(seenHeaders, hdr); got != "" {
				t.Errorf("quota probe unexpectedly sent %s = %q", hdr, got)
			}
		}
	})
}
