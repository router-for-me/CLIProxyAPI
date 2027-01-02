package executor

import (
	"bytes"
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
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestClaudeIssue9386_CloakedTwoTurnConversationWithToolCalls(t *testing.T) {
	helps.ResetClaudeDiagnosticsForTest()
	t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

	for _, tc := range []struct {
		name      string
		sessionID string
		stream    bool
	}{
		{name: "with X-Session-Id execute", sessionID: "sess-9386-exec-" + uuid.NewString(), stream: false},
		{name: "with X-Session-Id stream", sessionID: "sess-9386-stream-" + uuid.NewString(), stream: true},
		{name: "headerless derived session execute", sessionID: "", stream: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var capturedHeaders []http.Header
			var capturedBodies [][]byte
			call := 0
			transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				bodyBytes, errRead := io.ReadAll(req.Body)
				if errRead != nil {
					return nil, errRead
				}
				capturedBodies = append(capturedBodies, bodyBytes)
				capturedHeaders = append(capturedHeaders, req.Header.Clone())
				call++
				reqID := fmt.Sprintf("req_9386_%d", call)
				msgID := fmt.Sprintf("msg_9386_%d", call)
				if tc.stream {
					sse := fmt.Sprintf(
						"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"%s\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-opus-5-6\",\"content\":[],\"usage\":{\"input_tokens\":10,\"output_tokens\":1}}}\n\n"+
							"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n"+
							"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
						msgID,
					)
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"text/event-stream"}, "request-id": {reqID}},
						Body:       io.NopCloser(strings.NewReader(sse)),
						Request:    req,
					}, nil
				}
				contentJSON := `[{"type":"text","text":"ok"}]`
				switch call {
				case 1:
					contentJSON = `[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"cmd":"pwd"}}]`
				case 2:
					contentJSON = `[{"type":"text","text":"You are in /tmp."}]`
				case 3:
					contentJSON = `[{"type":"tool_use","id":"toolu_2","name":"Bash","input":{"cmd":"ls"}}]`
				}
				respBody := fmt.Sprintf(`{"id":"%s","type":"message","model":"claude-opus-5-6","role":"assistant","content":%s,"usage":{"input_tokens":10,"output_tokens":2}}`, msgID, contentJSON)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}, "request-id": {reqID}},
					Body:       io.NopCloser(strings.NewReader(respBody)),
					Request:    req,
				}, nil
			})

			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
			auth := directClaudeOAuthAuth()
			auth.ID = "oauth-9386-" + uuid.NewString()
			auth.Attributes["base_url"] = "https://api.anthropic.com"

			headers := http.Header{"User-Agent": {"custom-client/1.0"}}
			if tc.sessionID != "" {
				headers.Set("X-Session-Id", tc.sessionID)
			}

			step1 := []byte(`{"model":"claude-opus-5-6","max_tokens":64,"system":[{"type":"text","text":"Helpful assistant."}],"messages":[{"role":"user","content":"turn 1 human prompt"}]}`)
			step2 := []byte(`{"model":"claude-opus-5-6","max_tokens":64,"system":[{"type":"text","text":"Helpful assistant."}],"messages":[{"role":"user","content":"turn 1 human prompt"},{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"cmd":"pwd"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"/tmp"}]}]}`)
			step3 := []byte(`{"model":"claude-opus-5-6","max_tokens":64,"system":[{"type":"text","text":"Helpful assistant."}],"messages":[{"role":"user","content":"turn 1 human prompt"},{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"cmd":"pwd"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"/tmp"}]},{"role":"assistant","content":"You are in /tmp."},{"role":"user","content":"turn 2 human prompt"}]}`)
			step4 := []byte(`{"model":"claude-opus-5-6","max_tokens":64,"system":[{"type":"text","text":"Helpful assistant."}],"messages":[{"role":"user","content":"turn 1 human prompt"},{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"cmd":"pwd"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"/tmp"}]},{"role":"assistant","content":"You are in /tmp."},{"role":"user","content":"turn 2 human prompt"},{"role":"assistant","content":[{"type":"tool_use","id":"toolu_2","name":"Bash","input":{"cmd":"ls"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_2","content":"a.txt"}]}]}`)

			exec := NewClaudeExecutor(&config.Config{})
			send := func(payload []byte) {
				t.Helper()
				opts := cliproxyexecutor.Options{
					SourceFormat:    sdktranslator.FormatClaude,
					OriginalRequest: payload,
					Headers:         headers.Clone(),
					Stream:          tc.stream,
				}
				if tc.stream {
					res, errStream := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: payload}, opts)
					if errStream != nil {
						t.Fatalf("ExecuteStream() error = %v", errStream)
					}
					for chunk := range res.Chunks {
						if chunk.Err != nil {
							t.Fatalf("ExecuteStream() chunk error = %v", chunk.Err)
						}
					}
					return
				}
				if _, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: payload}, opts); errExec != nil {
					t.Fatalf("Execute() error = %v", errExec)
				}
			}

			send(step1)
			send(step2)
			send(step3)
			send(step4)

			if len(capturedBodies) != 4 {
				t.Fatalf("captured %d requests, want 4", len(capturedBodies))
			}

			// Step 1: Turn 1 human prompt -> P/T=1/1, pid-1, prev_req=-, diag=null, cc_exact_input=true
			b1 := ojson.GetBytes(capturedBodies[0], "system.0.text").String()
			pid1 := extractClaudeBillingTagValue(b1, "cc_prompt_id")
			if !helps.IsValidClaudePromptID(pid1) {
				t.Fatalf("step 1 invalid cc_prompt_id=%q (billing=%q)", pid1, b1)
			}
			if got := helps.HeaderValueCaseInsensitive(capturedHeaders[0], "X-Claude-Code-Prompt-Id"); got != pid1 {
				t.Errorf("step 1 X-Claude-Code-Prompt-Id = %q, want %q", got, pid1)
			}
			if got := extractClaudeBillingTagValue(b1, "cc_prev_req"); got != "" {
				t.Errorf("step 1 cc_prev_req = %q, want empty (billing=%q)", got, b1)
			}
			if got := ojson.GetBytes(capturedBodies[0], "diagnostics.previous_message_id"); !got.Exists() || got.Type != ojson.Null {
				t.Errorf("step 1 diagnostics.previous_message_id = %s (exists=%v), want null", got.Raw, got.Exists())
			}
			if got := extractClaudeBillingTagValue(b1, "cc_prompt_index"); got != "1" {
				t.Errorf("step 1 cc_prompt_index = %q, want 1 (billing=%q)", got, b1)
			}
			if got := extractClaudeBillingTagValue(b1, "cc_turn_index"); got != "1" {
				t.Errorf("step 1 cc_turn_index = %q, want 1 (billing=%q)", got, b1)
			}
			if !strings.HasSuffix(b1, " cc_exact_input=true;") {
				t.Errorf("step 1 billing = %q, want suffix %q", b1, " cc_exact_input=true;")
			}

			// Step 2: Turn 1 tool_result -> P/T=1/1, pid-1, prev_req=req_9386_1, diag=msg_9386_1, cc_exact_input=true
			b2 := ojson.GetBytes(capturedBodies[1], "system.0.text").String()
			if got := extractClaudeBillingTagValue(b2, "cc_prompt_id"); got != pid1 {
				t.Errorf("step 2 cc_prompt_id = %q, want %q (billing=%q)", got, pid1, b2)
			}
			if got := helps.HeaderValueCaseInsensitive(capturedHeaders[1], "X-Claude-Code-Prompt-Id"); got != pid1 {
				t.Errorf("step 2 X-Claude-Code-Prompt-Id = %q, want %q", got, pid1)
			}
			if got := extractClaudeBillingTagValue(b2, "cc_prev_req"); got != "req_9386_1" {
				t.Errorf("step 2 cc_prev_req = %q, want req_9386_1 (billing=%q)", got, b2)
			}
			if got := ojson.GetBytes(capturedBodies[1], "diagnostics.previous_message_id").String(); got != "msg_9386_1" {
				t.Errorf("step 2 diagnostics.previous_message_id = %q, want msg_9386_1", got)
			}
			if got := extractClaudeBillingTagValue(b2, "cc_prompt_index"); got != "1" {
				t.Errorf("step 2 cc_prompt_index = %q, want 1 (billing=%q)", got, b2)
			}
			if got := extractClaudeBillingTagValue(b2, "cc_turn_index"); got != "1" {
				t.Errorf("step 2 cc_turn_index = %q, want 1 (billing=%q)", got, b2)
			}
			if !strings.HasSuffix(b2, " cc_exact_input=true;") {
				t.Errorf("step 2 billing = %q, want suffix %q", b2, " cc_exact_input=true;")
			}

			// Step 3: Turn 2 human prompt -> P/T=2/2, pid-2 != pid-1, prev_req=req_9386_2, diag=msg_9386_2, cc_exact_input=true
			b3 := ojson.GetBytes(capturedBodies[2], "system.0.text").String()
			pid2 := extractClaudeBillingTagValue(b3, "cc_prompt_id")
			if !helps.IsValidClaudePromptID(pid2) || pid2 == pid1 {
				t.Fatalf("step 3 cc_prompt_id = %q, want fresh valid UUID != %q (billing=%q)", pid2, pid1, b3)
			}
			if got := helps.HeaderValueCaseInsensitive(capturedHeaders[2], "X-Claude-Code-Prompt-Id"); got != pid2 {
				t.Errorf("step 3 X-Claude-Code-Prompt-Id = %q, want %q", got, pid2)
			}
			if got := extractClaudeBillingTagValue(b3, "cc_prev_req"); got != "req_9386_2" {
				t.Errorf("step 3 cc_prev_req = %q, want req_9386_2 (billing=%q)", got, b3)
			}
			if got := ojson.GetBytes(capturedBodies[2], "diagnostics.previous_message_id").String(); got != "msg_9386_2" {
				t.Errorf("step 3 diagnostics.previous_message_id = %q, want msg_9386_2", got)
			}
			if got := extractClaudeBillingTagValue(b3, "cc_prompt_index"); got != "2" {
				t.Errorf("step 3 cc_prompt_index = %q, want 2 (billing=%q)", got, b3)
			}
			if got := extractClaudeBillingTagValue(b3, "cc_turn_index"); got != "2" {
				t.Errorf("step 3 cc_turn_index = %q, want 2 (billing=%q)", got, b3)
			}
			if !strings.HasSuffix(b3, " cc_exact_input=true;") {
				t.Errorf("step 3 billing = %q, want suffix %q", b3, " cc_exact_input=true;")
			}

			// Step 4: Turn 2 tool_result -> P/T=2/2, pid-2, prev_req=req_9386_3, diag=msg_9386_3, cc_exact_input=true
			b4 := ojson.GetBytes(capturedBodies[3], "system.0.text").String()
			if got := extractClaudeBillingTagValue(b4, "cc_prompt_id"); got != pid2 {
				t.Errorf("step 4 cc_prompt_id = %q, want %q (billing=%q)", got, pid2, b4)
			}
			if got := helps.HeaderValueCaseInsensitive(capturedHeaders[3], "X-Claude-Code-Prompt-Id"); got != pid2 {
				t.Errorf("step 4 X-Claude-Code-Prompt-Id = %q, want %q", got, pid2)
			}
			if got := extractClaudeBillingTagValue(b4, "cc_prev_req"); got != "req_9386_3" {
				t.Errorf("step 4 cc_prev_req = %q, want req_9386_3 (billing=%q)", got, b4)
			}
			if got := ojson.GetBytes(capturedBodies[3], "diagnostics.previous_message_id").String(); got != "msg_9386_3" {
				t.Errorf("step 4 diagnostics.previous_message_id = %q, want msg_9386_3", got)
			}
			if got := extractClaudeBillingTagValue(b4, "cc_prompt_index"); got != "2" {
				t.Errorf("step 4 cc_prompt_index = %q, want 2 (billing=%q)", got, b4)
			}
			if got := extractClaudeBillingTagValue(b4, "cc_turn_index"); got != "2" {
				t.Errorf("step 4 cc_turn_index = %q, want 2 (billing=%q)", got, b4)
			}
			if !strings.HasSuffix(b4, " cc_exact_input=true;") {
				t.Errorf("step 4 billing = %q, want suffix %q", b4, " cc_exact_input=true;")
			}
		})
	}
}

func TestClaudeIssue9386_PassthroughCountersAndExactInputPreservation(t *testing.T) {
	helps.ResetClaudeDiagnosticsForTest()
	t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

	var capturedBodies [][]byte
	call := 0
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		bodyBytes, errRead := io.ReadAll(req.Body)
		if errRead != nil {
			return nil, errRead
		}
		capturedBodies = append(capturedBodies, bodyBytes)
		call++
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}, "request-id": {fmt.Sprintf("req_9386_pt_%d", call)}},
			Body:       io.NopCloser(strings.NewReader(fmt.Sprintf(`{"id":"msg_9386_pt_%d","type":"message","model":"claude-opus-5-6","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`, call))),
			Request:    req,
		}, nil
	})

	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	auth := directClaudeOAuthAuth()
	auth.ID = "oauth-9386-pt-" + uuid.NewString()
	auth.Attributes["base_url"] = "https://api.anthropic.com"

	sessionID := uuid.NewString()
	fp := computeFingerprint("hello native 9386", "2.1.354")
	userID := `{"device_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","account_uuid":"11111111-2222-4333-8444-555555555555","session_id":"` + sessionID + `"}`
	headers := http.Header{
		"User-Agent":     {"claude-cli/2.1.354 (external, cli)"},
		"X-App":          {"cli"},
		"Anthropic-Beta": {"claude-code-20250219,interleaved-thinking-2025-05-14,context-management-2025-06-27"},
		"Anthropic-Dangerous-Direct-Browser-Access": {"true"},
		"X-Claude-Code-Session-Id":                  {sessionID},
		"X-Stainless-Package-Version":               {"0.128.0"},
		"X-Stainless-Runtime-Version":               {"v26.12.1"},
		"X-Stainless-Os":                            {"MacOS"},
		"X-Stainless-Arch":                          {"arm64"},
	}

	buildNative := func(billingSuffix, messagesJSON string) []byte {
		return []byte(`{"model":"claude-opus-5-6","max_tokens":64,"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.354.` + fp + `; cc_entrypoint=cli;` + billingSuffix + `"},{"type":"text","text":"` + claudeCodeCLIIdentity + `","cache_control":{"type":"ephemeral"}}],"messages":` + messagesJSON + `,"metadata":{"user_id":"` + strings.ReplaceAll(userID, `"`, `\"`) + `"}}`)
	}

	exec := NewClaudeExecutor(&config.Config{})
	steps := [][]byte{
		buildNative("", `[{"role":"user","content":"hello native 9386"}]`),
		buildNative("", `[{"role":"user","content":"hello native 9386"},{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"ok"}]}]`),
		buildNative("", `[{"role":"user","content":"hello native 9386"},{"role":"assistant","content":"done"},{"role":"user","content":"second native turn"}]`),
		buildNative(" cc_exact_input=false;", `[{"role":"user","content":"hello native 9386"},{"role":"assistant","content":"done"},{"role":"user","content":"second native turn"},{"role":"assistant","content":[{"type":"tool_use","id":"toolu_2","name":"Bash","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_2","content":"ok"}]}]`),
	}

	for idx, payload := range steps {
		if _, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: payload}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatClaude,
			OriginalRequest: payload,
			Headers:         headers.Clone(),
		}); errExec != nil {
			t.Fatalf("step %d Execute() error = %v", idx+1, errExec)
		}
	}

	wantCounters := [][2]string{{"1", "1"}, {"1", "1"}, {"2", "2"}, {"2", "2"}}
	wantExact := []string{"true", "true", "true", "false"}
	for idx, body := range capturedBodies {
		billing := ojson.GetBytes(body, "system.0.text").String()
		if got := extractClaudeBillingTagValue(billing, "cc_prompt_index"); got != wantCounters[idx][0] {
			t.Errorf("step %d cc_prompt_index = %q, want %q (billing=%q)", idx+1, got, wantCounters[idx][0], billing)
		}
		if got := extractClaudeBillingTagValue(billing, "cc_turn_index"); got != wantCounters[idx][1] {
			t.Errorf("step %d cc_turn_index = %q, want %q (billing=%q)", idx+1, got, wantCounters[idx][1], billing)
		}
		if got := extractClaudeBillingTagValue(billing, "cc_exact_input"); got != wantExact[idx] {
			t.Errorf("step %d cc_exact_input = %q, want %q (billing=%q)", idx+1, got, wantExact[idx], billing)
		}
	}
}

func TestClaudeIssue9386_ResolveContinuityTagsBytesDocParity(t *testing.T) {
	helps.ResetClaudeDiagnosticsForTest()
	t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

	authA := directClaudeOAuthAuth()
	authA.ID = "oauth-9386-bytes-" + uuid.NewString()
	authB := directClaudeOAuthAuth()
	authB.ID = "oauth-9386-doc-" + uuid.NewString()
	headers := http.Header{"X-Session-Id": {"sess-9386-parity"}}

	step1 := []byte(`{"model":"claude-opus-5-6","messages":[{"role":"user","content":"hello"}]}`)
	step2 := []byte(`{"model":"claude-opus-5-6","messages":[{"role":"user","content":"hello"},{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}]}`)
	step3 := []byte(`{"model":"claude-opus-5-6","messages":[{"role":"user","content":"hello"},{"role":"assistant","content":"ok"},{"role":"user","content":"turn 2"}]}`)

	// Step 1
	prevBytes1, pidBytes1, ctxBytes1, okBytes1 := resolveClaudeContinuityTags(context.Background(), nil, authA, headers, step1, false, "", "")
	prevDoc1, pidDoc1, ctxDoc1, okDoc1 := resolveClaudeContinuityTagsDoc(context.Background(), nil, authB, headers, ojson.NewDoc(step1), false, "", "")
	if !okBytes1 || !okDoc1 {
		t.Fatalf("step 1 ok = (%v, %v), want (true, true)", okBytes1, okDoc1)
	}
	if prevBytes1 != "" || prevDoc1 != "" || ctxBytes1.PromptIndex != 1 || ctxBytes1.TurnIndex != 1 || ctxDoc1.PromptIndex != 1 || ctxDoc1.TurnIndex != 1 {
		t.Fatalf("step 1 mismatch: bytes=(%q,%d/%d) doc=(%q,%d/%d)", prevBytes1, ctxBytes1.PromptIndex, ctxBytes1.TurnIndex, prevDoc1, ctxDoc1.PromptIndex, ctxDoc1.TurnIndex)
	}
	helps.CommitClaudeContinuityWithCounters(ctxBytes1.Key, ctxBytes1.Sequence, "msg_1", "req_1", pidBytes1, ctxBytes1.PromptIndex, ctxBytes1.TurnIndex)
	helps.CommitClaudeContinuityWithCounters(ctxDoc1.Key, ctxDoc1.Sequence, "msg_1", "req_1", pidDoc1, ctxDoc1.PromptIndex, ctxDoc1.TurnIndex)

	// Step 2 (tool_result)
	prevBytes2, pidBytes2, ctxBytes2, _ := resolveClaudeContinuityTags(context.Background(), nil, authA, headers, step2, false, "", "")
	prevDoc2, pidDoc2, ctxDoc2, _ := resolveClaudeContinuityTagsDoc(context.Background(), nil, authB, headers, ojson.NewDoc(step2), false, "", "")
	if prevBytes2 != "req_1" || prevDoc2 != "req_1" || ctxBytes2.PreviousMessageID != "msg_1" || ctxDoc2.PreviousMessageID != "msg_1" {
		t.Fatalf("step 2 chain mismatch: bytes=(%q,%q) doc=(%q,%q)", prevBytes2, ctxBytes2.PreviousMessageID, prevDoc2, ctxDoc2.PreviousMessageID)
	}
	if pidBytes2 != pidBytes1 || pidDoc2 != pidDoc1 || ctxBytes2.PromptIndex != 1 || ctxBytes2.TurnIndex != 1 || ctxDoc2.PromptIndex != 1 || ctxDoc2.TurnIndex != 1 {
		t.Fatalf("step 2 prompt/counter mismatch: bytes=(%q,%d/%d) doc=(%q,%d/%d)", pidBytes2, ctxBytes2.PromptIndex, ctxBytes2.TurnIndex, pidDoc2, ctxDoc2.PromptIndex, ctxDoc2.TurnIndex)
	}
	helps.CommitClaudeContinuityWithCounters(ctxBytes2.Key, ctxBytes2.Sequence, "msg_2", "req_2", pidBytes2, ctxBytes2.PromptIndex, ctxBytes2.TurnIndex)
	helps.CommitClaudeContinuityWithCounters(ctxDoc2.Key, ctxDoc2.Sequence, "msg_2", "req_2", pidDoc2, ctxDoc2.PromptIndex, ctxDoc2.TurnIndex)

	// Step 3 (Turn 2 human prompt)
	prevBytes3, pidBytes3, ctxBytes3, _ := resolveClaudeContinuityTags(context.Background(), nil, authA, headers, step3, false, "", "")
	prevDoc3, pidDoc3, ctxDoc3, _ := resolveClaudeContinuityTagsDoc(context.Background(), nil, authB, headers, ojson.NewDoc(step3), false, "", "")
	if prevBytes3 != "req_2" || prevDoc3 != "req_2" || ctxBytes3.PreviousMessageID != "msg_2" || ctxDoc3.PreviousMessageID != "msg_2" {
		t.Fatalf("step 3 chain mismatch: bytes=(%q,%q) doc=(%q,%q)", prevBytes3, ctxBytes3.PreviousMessageID, prevDoc3, ctxDoc3.PreviousMessageID)
	}
	if pidBytes3 == pidBytes1 || pidDoc3 == pidDoc1 || ctxBytes3.PromptIndex != 2 || ctxBytes3.TurnIndex != 2 || ctxDoc3.PromptIndex != 2 || ctxDoc3.TurnIndex != 2 {
		t.Fatalf("step 3 prompt/counter mismatch: bytes=(%q,%d/%d) doc=(%q,%d/%d)", pidBytes3, ctxBytes3.PromptIndex, ctxBytes3.TurnIndex, pidDoc3, ctxDoc3.PromptIndex, ctxDoc3.TurnIndex)
	}
}

func TestClaudeIssue9386_ExactInputOmittedOnProbeSubagentAndCustomGateway(t *testing.T) {
	helps.ResetClaudeDiagnosticsForTest()
	t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

	var seenBody []byte
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		var errRead error
		seenBody, errRead = io.ReadAll(req.Body)
		if errRead != nil {
			return nil, errRead
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}, "request-id": {"req_9386_boundary"}},
			Body:       io.NopCloser(strings.NewReader(`{"id":"msg_9386_boundary","type":"message","model":"claude-opus-5-6","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`)),
			Request:    req,
		}, nil
	})
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	exec := NewClaudeExecutor(&config.Config{})

	t.Run("probe", func(t *testing.T) {
		auth := directClaudeOAuthAuth()
		auth.ID = "oauth-9386-probe-" + uuid.NewString()
		auth.Attributes["base_url"] = "https://api.anthropic.com"
		payload := []byte(`{"model":"claude-haiku-4-5-20251001","max_tokens":1,"messages":[{"role":"user","content":"quota"}]}`)
		if _, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{Model: "claude-haiku-4-5-20251001", Payload: payload}, cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatClaude,
		}); errExec != nil {
			t.Fatalf("Execute(probe) error = %v", errExec)
		}
		billing := ojson.GetBytes(seenBody, "system.0.text").String()
		if strings.Contains(billing, "cc_exact_input=") {
			t.Errorf("probe billing must omit cc_exact_input, got %q", billing)
		}
	})

	t.Run("subagent", func(t *testing.T) {
		auth := directClaudeOAuthAuth()
		auth.ID = "oauth-9386-subagent-" + uuid.NewString()
		auth.Attributes["base_url"] = "https://api.anthropic.com"
		payload := []byte(`{"model":"claude-opus-5-6","max_tokens":64,"messages":[{"role":"user","content":"subagent task"}]}`)
		if _, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: payload}, cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatClaude,
			Headers:      http.Header{"X-Claude-Code-Agent-Id": {"subagent-9386"}},
		}); errExec != nil {
			t.Fatalf("Execute(subagent) error = %v", errExec)
		}
		billing := ojson.GetBytes(seenBody, "system.0.text").String()
		if !strings.Contains(billing, "cc_is_subagent=true;") || strings.Contains(billing, "cc_exact_input=") {
			t.Errorf("subagent billing must include cc_is_subagent=true and omit cc_exact_input, got %q", billing)
		}
	})

	t.Run("custom gateway", func(t *testing.T) {
		auth := directClaudeOAuthAuth()
		auth.ID = "oauth-9386-gw-" + uuid.NewString()
		auth.Attributes["base_url"] = "https://gateway.example.com"
		payload := []byte(`{"model":"claude-opus-5-6","max_tokens":64,"messages":[{"role":"user","content":"hello gateway"}]}`)
		if _, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: payload}, cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatClaude,
		}); errExec != nil {
			t.Fatalf("Execute(custom gateway) error = %v", errExec)
		}
		billing := ojson.GetBytes(seenBody, "system.0.text").String()
		if strings.Contains(billing, "cc_exact_input=") {
			t.Errorf("custom gateway billing must omit cc_exact_input, got %q", billing)
		}
	})
}

func TestClaudeIssue9386_HeaderlessInterleavedSamePrefixIsolated(t *testing.T) {
	helps.ResetClaudeDiagnosticsForTest()
	t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

	var capturedBodies [][]byte
	call := 0
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		body, errRead := io.ReadAll(req.Body)
		if errRead != nil {
			return nil, errRead
		}
		capturedBodies = append(capturedBodies, body)
		call++
		replyText := "ok"
		switch call {
		case 1:
			replyText = "Alpha reply"
		case 2:
			replyText = "Beta reply"
		}
		respBody := fmt.Sprintf(`{"id":"msg_hl_%d","type":"message","model":"claude-opus-5-6","role":"assistant","content":[{"type":"text","text":%q}],"usage":{"input_tokens":10,"output_tokens":2}}`, call, replyText)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header: http.Header{
				"Content-Type": {"application/json"},
				"request-id":   {fmt.Sprintf("req_hl_%d", call)},
			},
			Body:    io.NopCloser(strings.NewReader(respBody)),
			Request: req,
		}, nil
	})

	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	exec := NewClaudeExecutor(&config.Config{})
	auth := directClaudeOAuthAuth()
	auth.ID = "oauth-9386-interleaved-" + uuid.NewString()
	auth.Attributes["base_url"] = "https://api.anthropic.com"

	// Both conversations share an identical >100-byte opening prefix and system prompt.
	sharedPrefix := strings.Repeat("Shared workspace preamble context block with identical opening instructions. ", 2)
	promptA1 := sharedPrefix + "Task Alpha: inspect parser.go"
	promptB1 := sharedPrefix + "Task Beta: inspect router.go"

	payloads := [][]byte{
		// 0: Conv A turn 1 -> msg_hl_1 / req_hl_1
		[]byte(fmt.Sprintf(`{"model":"claude-opus-5-6","max_tokens":64,"system":"Shared system prompt","messages":[{"role":"user","content":%q}]}`, promptA1)),
		// 1: Conv B turn 1 -> msg_hl_2 / req_hl_2
		[]byte(fmt.Sprintf(`{"model":"claude-opus-5-6","max_tokens":64,"system":"Shared system prompt","messages":[{"role":"user","content":%q}]}`, promptB1)),
		// 2: Conv A turn 2 -> must chain msg_hl_1 / req_hl_1 (NOT msg_hl_2 / req_hl_2)
		[]byte(fmt.Sprintf(`{"model":"claude-opus-5-6","max_tokens":64,"system":"Shared system prompt","messages":[{"role":"user","content":%q},{"role":"assistant","content":"Alpha reply"},{"role":"user","content":"Follow-up Alpha"}]}`, promptA1)),
		// 3: Conv B turn 2 -> must chain msg_hl_2 / req_hl_2 (NOT msg_hl_3 / req_hl_3)
		[]byte(fmt.Sprintf(`{"model":"claude-opus-5-6","max_tokens":64,"system":"Shared system prompt","messages":[{"role":"user","content":%q},{"role":"assistant","content":"Beta reply"},{"role":"user","content":"Follow-up Beta"}]}`, promptB1)),
	}
	opts := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatClaude,
		Headers:      http.Header{"User-Agent": {"curl/8.7.1"}},
	}
	for i, payload := range payloads {
		if _, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: payload}, opts); errExec != nil {
			t.Fatalf("call %d Execute error = %v", i+1, errExec)
		}
	}

	bA1 := ojson.GetBytes(capturedBodies[0], "system.0.text").String()
	bB1 := ojson.GetBytes(capturedBodies[1], "system.0.text").String()
	bA2 := ojson.GetBytes(capturedBodies[2], "system.0.text").String()
	bB2 := ojson.GetBytes(capturedBodies[3], "system.0.text").String()

	if extractClaudeBillingTagValue(bA1, "cc_prev_req") != "" || extractClaudeBillingTagValue(bB1, "cc_prev_req") != "" {
		t.Fatalf("turn 1 of A/B must omit cc_prev_req: A1=%q B1=%q", bA1, bB1)
	}
	if got := extractClaudeBillingTagValue(bA2, "cc_prev_req"); got != "req_hl_1" {
		t.Fatalf("conv A turn 2 cc_prev_req = %q, want req_hl_1 (cross-conversation leak? billing=%q)", got, bA2)
	}
	if got := ojson.GetBytes(capturedBodies[2], "diagnostics.previous_message_id").String(); got != "msg_hl_1" {
		t.Fatalf("conv A turn 2 diagnostics.previous_message_id = %q, want msg_hl_1", got)
	}
	if extractClaudeBillingTagValue(bA2, "cc_prompt_index") != "2" || extractClaudeBillingTagValue(bA2, "cc_turn_index") != "2" {
		t.Fatalf("conv A turn 2 counters unexpected: %q", bA2)
	}
	if got := extractClaudeBillingTagValue(bB2, "cc_prev_req"); got != "req_hl_2" {
		t.Fatalf("conv B turn 2 cc_prev_req = %q, want req_hl_2 (cross-conversation leak? billing=%q)", got, bB2)
	}
	if got := ojson.GetBytes(capturedBodies[3], "diagnostics.previous_message_id").String(); got != "msg_hl_2" {
		t.Fatalf("conv B turn 2 diagnostics.previous_message_id = %q, want msg_hl_2", got)
	}
	if extractClaudeBillingTagValue(bB2, "cc_prompt_index") != "2" || extractClaudeBillingTagValue(bB2, "cc_turn_index") != "2" {
		t.Fatalf("conv B turn 2 counters unexpected: %q", bB2)
	}
}

func TestClaudeIssue9386_ExplicitSessionHeaderDifferentSingleMessageTurns(t *testing.T) {
	helps.ResetClaudeDiagnosticsForTest()
	t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

	var capturedBodies [][]byte
	call := 0
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		body, errRead := io.ReadAll(req.Body)
		if errRead != nil {
			return nil, errRead
		}
		capturedBodies = append(capturedBodies, body)
		call++
		respBody := fmt.Sprintf(`{"id":"msg_xsess_%d","type":"message","model":"claude-opus-5-6","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":10,"output_tokens":2}}`, call)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header: http.Header{
				"Content-Type": {"application/json"},
				"request-id":   {fmt.Sprintf("req_xsess_%d", call)},
			},
			Body:    io.NopCloser(strings.NewReader(respBody)),
			Request: req,
		}, nil
	})

	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	exec := NewClaudeExecutor(&config.Config{})
	auth := directClaudeOAuthAuth()
	auth.ID = "oauth-9386-xsess-" + uuid.NewString()
	auth.Attributes["base_url"] = "https://api.anthropic.com"
	opts := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatClaude,
		Headers: http.Header{
			"User-Agent":   {"curl/8.7.1"},
			"X-Session-Id": {"explicit-sess-" + uuid.NewString()},
		},
	}

	p1 := []byte(`{"model":"claude-opus-5-6","max_tokens":64,"messages":[{"role":"user","content":"first standalone prompt"}]}`)
	p2 := []byte(`{"model":"claude-opus-5-6","max_tokens":64,"messages":[{"role":"user","content":"second standalone prompt"}]}`)

	for i, payload := range [][]byte{p1, p1, p2} {
		if _, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: payload}, opts); errExec != nil {
			t.Fatalf("call %d Execute error = %v", i+1, errExec)
		}
	}

	// Call 1 and Call 2 (identical repeat) must be 100% byte-identical (#5730).
	if !bytes.Equal(capturedBodies[0], capturedBodies[1]) {
		t.Fatalf("identical single-turn repeat on X-Session-Id differed:\n1: %s\n2: %s", capturedBodies[0], capturedBodies[1])
	}
	b1 := ojson.GetBytes(capturedBodies[0], "system.0.text").String()
	b3 := ojson.GetBytes(capturedBodies[2], "system.0.text").String()
	pid1 := extractClaudeBillingTagValue(b1, "cc_prompt_id")
	pid3 := extractClaudeBillingTagValue(b3, "cc_prompt_id")

	// Call 3 (distinct prompt on same explicit X-Session-Id) must chain and advance to 2/2.
	if pid3 == "" || pid3 == pid1 {
		t.Fatalf("distinct turn on X-Session-Id cc_prompt_id = %q, want fresh UUID != %q", pid3, pid1)
	}
	if got := extractClaudeBillingTagValue(b3, "cc_prev_req"); got != "req_xsess_2" {
		t.Fatalf("turn 2 cc_prev_req = %q, want req_xsess_2 (billing=%q)", got, b3)
	}
	if got := ojson.GetBytes(capturedBodies[2], "diagnostics.previous_message_id").String(); got != "msg_xsess_2" {
		t.Fatalf("turn 2 diagnostics.previous_message_id = %q, want msg_xsess_2", got)
	}
	if extractClaudeBillingTagValue(b3, "cc_prompt_index") != "2" || extractClaudeBillingTagValue(b3, "cc_turn_index") != "2" || extractClaudeBillingTagValue(b3, "cc_exact_input") != "true" {
		t.Fatalf("turn 2 billing counters/exact_input unexpected: %q", b3)
	}
}

func TestClaudeIssue9386_HeaderlessThreadCreateContinueLinksContinuity(t *testing.T) {
	helps.ResetClaudeDiagnosticsForTest()
	t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

	var capturedBodies [][]byte
	call := 0
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		body, errRead := io.ReadAll(req.Body)
		if errRead != nil {
			return nil, errRead
		}
		capturedBodies = append(capturedBodies, body)
		call++
		respBody := fmt.Sprintf(`{"id":"msg_thr_%d","type":"message","model":"claude-opus-5-6","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":10,"output_tokens":2}}`, call)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header: http.Header{
				"Content-Type": {"application/json"},
				"request-id":   {fmt.Sprintf("req_thr_%d", call)},
			},
			Body:    io.NopCloser(strings.NewReader(respBody)),
			Request: req,
		}, nil
	})

	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	exec := NewClaudeExecutor(&config.Config{})
	auth := directClaudeOAuthAuth()
	auth.ID = "oauth-9386-thread-" + uuid.NewString()
	auth.Attributes["base_url"] = "https://api.anthropic.com"
	opts := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatClaude,
		Headers:      http.Header{"User-Agent": {"curl/8.7.1"}},
	}

	turn1 := []byte(`{"model":"claude-opus-5-6","max_tokens":64,"thread":{"type":"create"},"messages":[{"role":"user","content":"first thread prompt"}]}`)
	turn2 := []byte(`{"model":"claude-opus-5-6","max_tokens":64,"thread":{"type":"continue","previous_message_id":"msg_thr_1"},"messages":[{"role":"user","content":"second thread prompt"}]}`)
	turn3 := []byte(`{"model":"claude-opus-5-6","max_tokens":64,"thread":{"type":"continue","previous_message_id":"msg_thr_3"},"messages":[{"role":"user","content":"third thread prompt"}]}`)

	for i, payload := range [][]byte{turn1, turn2, turn2, turn3} {
		if _, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: payload}, opts); errExec != nil {
			t.Fatalf("step %d Execute error = %v", i+1, errExec)
		}
	}

	b1 := ojson.GetBytes(capturedBodies[0], "system.0.text").String()
	b2 := ojson.GetBytes(capturedBodies[1], "system.0.text").String()
	b3 := ojson.GetBytes(capturedBodies[3], "system.0.text").String()
	pid1 := extractClaudeBillingTagValue(b1, "cc_prompt_id")
	pid2 := extractClaudeBillingTagValue(b2, "cc_prompt_id")
	pid3 := extractClaudeBillingTagValue(b3, "cc_prompt_id")

	if extractClaudeBillingTagValue(b1, "cc_prompt_index") != "1" || extractClaudeBillingTagValue(b1, "cc_turn_index") != "1" || extractClaudeBillingTagValue(b1, "cc_prev_req") != "" {
		t.Fatalf("thread create billing unexpected: %q", b1)
	}
	if pid2 == "" || pid2 == pid1 || extractClaudeBillingTagValue(b2, "cc_prev_req") != "req_thr_1" ||
		extractClaudeBillingTagValue(b2, "cc_prompt_index") != "2" || extractClaudeBillingTagValue(b2, "cc_turn_index") != "2" {
		t.Fatalf("thread continue turn 2 billing unexpected: %q", b2)
	}
	if got := ojson.GetBytes(capturedBodies[1], "diagnostics.previous_message_id").String(); got != "msg_thr_1" {
		t.Fatalf("thread continue turn 2 diagnostics.previous_message_id = %q, want msg_thr_1", got)
	}
	if !bytes.Equal(capturedBodies[1], capturedBodies[2]) {
		t.Fatalf("thread continue turn 2 replay differed:\n1: %s\n2: %s", capturedBodies[1], capturedBodies[2])
	}
	if pid3 == "" || pid3 == pid2 || extractClaudeBillingTagValue(b3, "cc_prev_req") != "req_thr_3" ||
		extractClaudeBillingTagValue(b3, "cc_prompt_index") != "3" || extractClaudeBillingTagValue(b3, "cc_turn_index") != "3" {
		t.Fatalf("thread continue turn 3 billing unexpected: %q", b3)
	}
	if got := ojson.GetBytes(capturedBodies[3], "diagnostics.previous_message_id").String(); got != "msg_thr_3" {
		t.Fatalf("thread continue turn 3 diagnostics.previous_message_id = %q, want msg_thr_3", got)
	}

	// Also verify create -> msg_1, repeated create -> msg_2, then continue(msg_1)
	// preserves the original msg_1 / req_1 mapping and links to Turn 1.
	helps.ResetClaudeDiagnosticsForTest()
	capturedBodies = nil
	call = 0
	for i, payload := range [][]byte{turn1, turn1, turn2} {
		if _, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: payload}, opts); errExec != nil {
			t.Fatalf("create-replay step %d Execute error = %v", i+1, errExec)
		}
	}
	if !bytes.Equal(capturedBodies[0], capturedBodies[1]) {
		t.Fatalf("repeated thread create differed:\n1: %s\n2: %s", capturedBodies[0], capturedBodies[1])
	}
	bCont := ojson.GetBytes(capturedBodies[2], "system.0.text").String()
	if got := extractClaudeBillingTagValue(bCont, "cc_prev_req"); got != "req_thr_1" {
		t.Fatalf("continue(msg_thr_1) after create replay cc_prev_req = %q, want req_thr_1 (billing=%q)", got, bCont)
	}
	if got := ojson.GetBytes(capturedBodies[2], "diagnostics.previous_message_id").String(); got != "msg_thr_1" {
		t.Fatalf("continue(msg_thr_1) after create replay diagnostics.previous_message_id = %q, want msg_thr_1", got)
	}
	if extractClaudeBillingTagValue(bCont, "cc_prompt_index") != "2" || extractClaudeBillingTagValue(bCont, "cc_turn_index") != "2" {
		t.Fatalf("continue(msg_thr_1) after create replay counters unexpected: %q", bCont)
	}
}

func TestClaudeIssue9386_EnrichedDerivedSessionLongSystemPromptIsolated(t *testing.T) {
	helps.ResetClaudeDiagnosticsForTest()
	t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

	var capturedBodies [][]byte
	call := 0
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		body, errRead := io.ReadAll(req.Body)
		if errRead != nil {
			return nil, errRead
		}
		capturedBodies = append(capturedBodies, body)
		call++
		replyText := "ok"
		switch call {
		case 1:
			replyText = "Alpha done"
		case 2:
			replyText = "Beta done"
		}
		respBody := fmt.Sprintf(`{"id":"msg_enr_%d","type":"message","model":"claude-opus-5-6","role":"assistant","content":[{"type":"text","text":%q}],"usage":{"input_tokens":10,"output_tokens":2}}`, call, replyText)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header: http.Header{
				"Content-Type": {"application/json"},
				"request-id":   {fmt.Sprintf("req_enr_%d", call)},
			},
			Body:    io.NopCloser(strings.NewReader(respBody)),
			Request: req,
		}, nil
	})

	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	exec := NewClaudeExecutor(&config.Config{})
	auth := directClaudeOAuthAuth()
	auth.ID = "oauth-9386-enriched-" + uuid.NewString()
	auth.Attributes["base_url"] = "https://api.anthropic.com"

	// System prompts share an identical >50-rune prefix (matching session.Enrich's
	// instructionRuneLimit truncation) and identical first user message.
	sharedSysPrefix := "You are an expert software engineering assistant working inside a monorepo. "
	sysA := sharedSysPrefix + "Project Alpha rules: Go backend services."
	sysB := sharedSysPrefix + "Project Beta rules: Rust kernel drivers."

	payloads := [][]byte{
		[]byte(fmt.Sprintf(`{"model":"claude-opus-5-6","max_tokens":64,"system":%q,"messages":[{"role":"user","content":"Review the architecture"}]}`, sysA)),
		[]byte(fmt.Sprintf(`{"model":"claude-opus-5-6","max_tokens":64,"system":%q,"messages":[{"role":"user","content":"Review the architecture"}]}`, sysB)),
		[]byte(fmt.Sprintf(`{"model":"claude-opus-5-6","max_tokens":64,"system":%q,"messages":[{"role":"user","content":"Review the architecture"},{"role":"assistant","content":"Alpha done"},{"role":"user","content":"Next Alpha"}]}`, sysA)),
		[]byte(fmt.Sprintf(`{"model":"claude-opus-5-6","max_tokens":64,"system":%q,"messages":[{"role":"user","content":"Review the architecture"},{"role":"assistant","content":"Beta done"},{"role":"user","content":"Next Beta"}]}`, sysB)),
	}

	for i, payload := range payloads {
		req := cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: payload}
		opts := cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatClaude,
			OriginalRequest: payload,
			Headers:         http.Header{"User-Agent": {"curl/8.7.1"}},
		}
		req, opts = cliproxysession.Enrich(req, opts)
		if derived, _ := opts.Metadata[cliproxyexecutor.DerivedSessionIDMetadataKey].(string); derived == "" {
			t.Fatalf("step %d expected session.Enrich to populate derived session metadata", i+1)
		}
		if _, errExec := exec.Execute(ctx, auth, req, opts); errExec != nil {
			t.Fatalf("step %d Execute error = %v", i+1, errExec)
		}
	}

	bA2 := ojson.GetBytes(capturedBodies[2], "system.0.text").String()
	bB2 := ojson.GetBytes(capturedBodies[3], "system.0.text").String()
	if got := extractClaudeBillingTagValue(bA2, "cc_prev_req"); got != "req_enr_1" {
		t.Fatalf("enriched conv A turn 2 cc_prev_req = %q, want req_enr_1 (billing=%q)", got, bA2)
	}
	if got := ojson.GetBytes(capturedBodies[2], "diagnostics.previous_message_id").String(); got != "msg_enr_1" {
		t.Fatalf("enriched conv A turn 2 diagnostics.previous_message_id = %q, want msg_enr_1", got)
	}
	if got := extractClaudeBillingTagValue(bB2, "cc_prev_req"); got != "req_enr_2" {
		t.Fatalf("enriched conv B turn 2 cc_prev_req = %q, want req_enr_2 (billing=%q)", got, bB2)
	}
	if got := ojson.GetBytes(capturedBodies[3], "diagnostics.previous_message_id").String(); got != "msg_enr_2" {
		t.Fatalf("enriched conv B turn 2 diagnostics.previous_message_id = %q, want msg_enr_2", got)
	}
}

func TestClaudeIssue9386_SemanticDocumentFieldsNotMisclassifiedAsReplay(t *testing.T) {
	helps.ResetClaudeDiagnosticsForTest()
	t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

	var capturedBodies [][]byte
	call := 0
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		body, errRead := io.ReadAll(req.Body)
		if errRead != nil {
			return nil, errRead
		}
		capturedBodies = append(capturedBodies, body)
		call++
		respBody := fmt.Sprintf(`{"id":"msg_doc_%d","type":"message","model":"claude-opus-5-6","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":10,"output_tokens":2}}`, call)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header: http.Header{
				"Content-Type": {"application/json"},
				"request-id":   {fmt.Sprintf("req_doc_%d", call)},
			},
			Body:    io.NopCloser(strings.NewReader(respBody)),
			Request: req,
		}, nil
	})

	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	exec := NewClaudeExecutor(&config.Config{})
	auth := directClaudeOAuthAuth()
	auth.ID = "oauth-9386-doc-" + uuid.NewString()
	auth.Attributes["base_url"] = "https://api.anthropic.com"
	opts := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatClaude,
		Headers: http.Header{
			"User-Agent":   {"curl/8.7.1"},
			"X-Session-Id": {"doc-sess-" + uuid.NewString()},
		},
	}

	doc1 := []byte(`{"model":"claude-opus-5-6","max_tokens":64,"messages":[{"role":"user","content":[{"type":"document","title":"Spec v1","context":"Initial draft","source":{"type":"text","media_type":"text/plain","data":"body"}}]}]}`)
	doc2 := []byte(`{"model":"claude-opus-5-6","max_tokens":64,"messages":[{"role":"user","content":[{"type":"document","title":"Spec v2","context":"Revised draft","source":{"type":"text","media_type":"text/plain","data":"body"}}]}]}`)

	for i, payload := range [][]byte{doc1, doc2} {
		if _, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: payload}, opts); errExec != nil {
			t.Fatalf("call %d Execute error = %v", i+1, errExec)
		}
	}

	b1 := ojson.GetBytes(capturedBodies[0], "system.0.text").String()
	b2 := ojson.GetBytes(capturedBodies[1], "system.0.text").String()
	pid1 := extractClaudeBillingTagValue(b1, "cc_prompt_id")
	pid2 := extractClaudeBillingTagValue(b2, "cc_prompt_id")
	if pid2 == "" || pid2 == pid1 {
		t.Fatalf("document with different title/context misclassified as replay: pid1=%q pid2=%q", pid1, pid2)
	}
	if got := extractClaudeBillingTagValue(b2, "cc_prev_req"); got != "req_doc_1" {
		t.Fatalf("call 2 cc_prev_req = %q, want req_doc_1 (billing=%q)", got, b2)
	}
	if extractClaudeBillingTagValue(b2, "cc_prompt_index") != "2" || extractClaudeBillingTagValue(b2, "cc_turn_index") != "2" {
		t.Fatalf("call 2 counters unexpected: %q", b2)
	}
}
