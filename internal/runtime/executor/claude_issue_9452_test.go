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
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func assertClaudeIssue9452StatusCode(t *testing.T, label string, err error, wantCode int) {
	t.Helper()
	if wantCode == 0 {
		if err != nil {
			t.Fatalf("%s: unexpected error = %v", label, err)
		}
		return
	}
	if err == nil {
		t.Fatalf("%s: err = nil, want HTTP %d", label, wantCode)
	}
	type statusCoder interface{ StatusCode() int }
	sc, ok := err.(statusCoder)
	if !ok {
		t.Fatalf("%s: err %T (%v) does not expose StatusCode(), want HTTP %d", label, err, err, wantCode)
	}
	if sc.StatusCode() != wantCode {
		t.Fatalf("%s: StatusCode() = %d, want %d (err=%v)", label, sc.StatusCode(), wantCode, err)
	}
}

func buildClaudeIssue9452SSEResponse(msgID, text, stopReason string) string {
	var deltaJSON string
	if stopReason == "refusal" {
		deltaJSON = `{"type":"message_delta","delta":{"stop_reason":"refusal","stop_details":{"type":"refusal"}},"usage":{"output_tokens":1}}`
	} else {
		deltaJSON = fmt.Sprintf(`{"type":"message_delta","delta":{"stop_reason":%q},"usage":{"output_tokens":1}}`, stopReason)
	}
	return fmt.Sprintf(
		"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":%q,\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-opus-5-6\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n"+
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n"+
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":%q}}\n\n"+
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n"+
			"event: message_delta\ndata: %s\n\n"+
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
		msgID, text, deltaJSON,
	)
}

func TestClaudeIssue9452_IdenticalRepliesRefusedResponseAndIdenticalRetry(t *testing.T) {
	const first = `{"role":"user","content":"Suggest a name."}`
	const second = first + `,{"role":"assistant","content":"Alpha"},{"role":"user","content":"Explain it."}`
	const third = second + `,{"role":"assistant","content":"Alpha"},{"role":"user","content":"Continue."}`
	const thirdBeta = second + `,{"role":"assistant","content":"Beta"},{"role":"user","content":"Continue."}`

	type step struct {
		id           string
		messages     string
		replyText    string
		stopReason   string
		wantPrev     string
		wantCounters string
		samePromptAs int // 1-based step index whose cc_prompt_id must match, or 0
	}

	cases := []struct {
		name      string
		sessionID string
		stream    bool
		steps     []step
	}{
		{
			name: "identical_replies_execute",
			steps: []step{
				{id: "A1", messages: first, replyText: "Alpha", stopReason: "end_turn", wantPrev: "", wantCounters: "1/1"},
				{id: "A2", messages: second, replyText: "Alpha", stopReason: "end_turn", wantPrev: "A1", wantCounters: "2/2"},
				{id: "B1", messages: first, replyText: "Alpha", stopReason: "end_turn", wantPrev: "", wantCounters: "1/1"},
				{id: "B2", messages: second, replyText: "Alpha", stopReason: "end_turn", wantPrev: "", wantCounters: "2/2", samePromptAs: 2},
				{id: "B3", messages: third, replyText: "Done", stopReason: "end_turn", wantPrev: "", wantCounters: "1/1"},
			},
		},
		{
			name:   "identical_replies_stream",
			stream: true,
			steps: []step{
				{id: "A1", messages: first, replyText: "Alpha", stopReason: "end_turn", wantPrev: "", wantCounters: "1/1"},
				{id: "A2", messages: second, replyText: "Alpha", stopReason: "end_turn", wantPrev: "A1", wantCounters: "2/2"},
				{id: "B1", messages: first, replyText: "Alpha", stopReason: "end_turn", wantPrev: "", wantCounters: "1/1"},
				{id: "B2", messages: second, replyText: "Alpha", stopReason: "end_turn", wantPrev: "", wantCounters: "2/2", samePromptAs: 2},
				{id: "B3", messages: third, replyText: "Done", stopReason: "end_turn", wantPrev: "", wantCounters: "1/1"},
			},
		},
		{
			name: "identical_replies_then_distinct_B2_reanchors",
			steps: []step{
				{id: "A1", messages: first, replyText: "Alpha", stopReason: "end_turn", wantPrev: "", wantCounters: "1/1"},
				{id: "A2", messages: second, replyText: "Alpha", stopReason: "end_turn", wantPrev: "A1", wantCounters: "2/2"},
				{id: "B1", messages: first, replyText: "Alpha", stopReason: "end_turn", wantPrev: "", wantCounters: "1/1"},
				{id: "B2", messages: second, replyText: "Beta", stopReason: "end_turn", wantPrev: "", wantCounters: "2/2", samePromptAs: 2},
				{id: "A3", messages: third, replyText: "DoneA", stopReason: "end_turn", wantPrev: "A2", wantCounters: "3/3"},
				{id: "B3", messages: thirdBeta, replyText: "DoneB", stopReason: "end_turn", wantPrev: "B2", wantCounters: "3/3"},
			},
		},
		{
			name:      "refused_response_explicit_session_execute",
			sessionID: "chat-1",
			steps: []step{
				{id: "A1", messages: first, replyText: "Alpha", stopReason: "end_turn", wantPrev: "", wantCounters: "1/1"},
				{id: "A2", messages: second, replyText: "Alpha", stopReason: "refusal", wantPrev: "A1", wantCounters: "2/2"},
				{id: "A3", messages: third, replyText: "Alpha", stopReason: "end_turn", wantPrev: "A1", wantCounters: "2/2"},
			},
		},
		{
			name:      "refused_response_explicit_session_stream",
			sessionID: "chat-1-stream",
			stream:    true,
			steps: []step{
				{id: "A1", messages: first, replyText: "Alpha", stopReason: "end_turn", wantPrev: "", wantCounters: "1/1"},
				{id: "A2", messages: second, replyText: "Alpha", stopReason: "refusal", wantPrev: "A1", wantCounters: "2/2"},
				{id: "A3", messages: third, replyText: "Alpha", stopReason: "end_turn", wantPrev: "A1", wantCounters: "2/2"},
			},
		},
		{
			name: "refused_response_headerless_execute",
			steps: []step{
				{id: "A1", messages: first, replyText: "Alpha", stopReason: "end_turn", wantPrev: "", wantCounters: "1/1"},
				{id: "A2refused", messages: second, replyText: "Alpha", stopReason: "refusal", wantPrev: "A1", wantCounters: "2/2"},
				{id: "A2ok", messages: second, replyText: "Alpha", stopReason: "end_turn", wantPrev: "A1", wantCounters: "2/2"},
				{id: "A3", messages: third, replyText: "Alpha", stopReason: "end_turn", wantPrev: "A2ok", wantCounters: "3/3"},
			},
		},
		{
			name: "identical_retry_execute",
			steps: []step{
				{id: "A1", messages: first, replyText: "Alpha", stopReason: "end_turn", wantPrev: "", wantCounters: "1/1"},
				{id: "A2", messages: second, replyText: "Alpha", stopReason: "end_turn", wantPrev: "A1", wantCounters: "2/2"},
				{id: "A2retry", messages: second, replyText: "Alpha", stopReason: "end_turn", wantPrev: "A1", wantCounters: "2/2", samePromptAs: 2},
				{id: "A3", messages: third, replyText: "Alpha", stopReason: "end_turn", wantPrev: "A2retry", wantCounters: "3/3"},
			},
		},
		{
			name:   "identical_retry_stream",
			stream: true,
			steps: []step{
				{id: "A1", messages: first, replyText: "Alpha", stopReason: "end_turn", wantPrev: "", wantCounters: "1/1"},
				{id: "A2", messages: second, replyText: "Alpha", stopReason: "end_turn", wantPrev: "A1", wantCounters: "2/2"},
				{id: "A2retry", messages: second, replyText: "Alpha", stopReason: "end_turn", wantPrev: "A1", wantCounters: "2/2", samePromptAs: 2},
				{id: "A3", messages: third, replyText: "Alpha", stopReason: "end_turn", wantPrev: "A2retry", wantCounters: "3/3"},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			helps.ResetClaudeDiagnosticsForTest()
			t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

			auth := directClaudeOAuthAuth()
			auth.ID = "oauth-9452-" + tc.name + "-" + uuid.NewString()
			auth.Attributes["base_url"] = "https://api.anthropic.com"
			client := NewClaudeExecutor(&config.Config{})

			promptIDs := make([]string, 0, len(tc.steps))
			for idx, s := range tc.steps {
				var sent []byte
				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(roundTripperFunc(func(r *http.Request) (*http.Response, error) {
					var errRead error
					if sent, errRead = io.ReadAll(r.Body); errRead != nil {
						return nil, errRead
					}
					if tc.stream {
						sse := buildClaudeIssue9452SSEResponse("msg_"+s.id, s.replyText, s.stopReason)
						return &http.Response{
							StatusCode: http.StatusOK,
							Request:    r,
							Body:       io.NopCloser(strings.NewReader(sse)),
							Header: http.Header{
								"Content-Type": {"text/event-stream"},
								"Request-Id":   {"req_" + s.id},
							},
						}, nil
					}
					body := fmt.Sprintf(
						`{"id":"msg_%s","type":"message","role":"assistant","model":"claude-opus-5-6","content":[{"type":"text","text":%q}],"stop_reason":%q,"stop_details":{"type":%q},"usage":{"input_tokens":1,"output_tokens":1}}`,
						s.id, s.replyText, s.stopReason, s.stopReason,
					)
					return &http.Response{
						StatusCode: http.StatusOK,
						Request:    r,
						Body:       io.NopCloser(strings.NewReader(body)),
						Header: http.Header{
							"Content-Type": {"application/json"},
							"Request-Id":   {"req_" + s.id},
						},
					}, nil
				})))

				payload := []byte(`{"model":"claude-opus-5-6","max_tokens":64,"messages":[` + s.messages + `]}`)
				headers := http.Header{"User-Agent": {"custom-client/1.0"}}
				if tc.sessionID != "" {
					headers.Set("X-Session-Id", tc.sessionID)
				}
				req, opts := cliproxysession.Enrich(
					cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: payload},
					cliproxyexecutor.Options{
						SourceFormat:    sdktranslator.FormatClaude,
						OriginalRequest: payload,
						Headers:         headers,
						Stream:          tc.stream,
					},
				)

				var errExec error
				if tc.stream {
					var res *cliproxyexecutor.StreamResult
					res, errExec = client.ExecuteStream(ctx, auth, req, opts)
					if errExec == nil && res != nil && res.Chunks != nil {
						for chunk := range res.Chunks {
							if chunk.Err != nil && errExec == nil {
								errExec = chunk.Err
							}
						}
					}
				} else {
					_, errExec = client.Execute(ctx, auth, req, opts)
				}
				wantStatus := 0
				if s.stopReason == "refusal" {
					wantStatus = http.StatusBadRequest
				}
				assertClaudeIssue9452StatusCode(t, s.id, errExec, wantStatus)

				billing := ojson.GetBytes(sent, "system.0.text").String()
				gotReq := extractClaudeBillingTagValue(billing, "cc_prev_req")
				wantReq := ""
				if s.wantPrev != "" {
					wantReq = "req_" + s.wantPrev
				}
				if gotReq != wantReq {
					t.Errorf("%s: cc_prev_req = %q, want %q (billing=%q)", s.id, gotReq, wantReq, billing)
				}

				gotMsgRes := ojson.GetBytes(sent, "diagnostics.previous_message_id")
				if s.wantPrev == "" {
					if gotMsgRes.Type != ojson.Null {
						t.Errorf("%s: diagnostics.previous_message_id = %s, want null", s.id, gotMsgRes.Raw)
					}
				} else if gotMsgRes.String() != "msg_"+s.wantPrev {
					t.Errorf("%s: diagnostics.previous_message_id = %q, want %q", s.id, gotMsgRes.String(), "msg_"+s.wantPrev)
				}

				gotCounters := extractClaudeBillingTagValue(billing, "cc_prompt_index") + "/" + extractClaudeBillingTagValue(billing, "cc_turn_index")
				if s.wantCounters != "" && gotCounters != s.wantCounters {
					t.Errorf("%s: counters = %q, want %q (billing=%q)", s.id, gotCounters, s.wantCounters, billing)
				}

				pid := extractClaudeBillingTagValue(billing, "cc_prompt_id")
				if !helps.IsValidClaudePromptID(pid) {
					t.Errorf("%s: invalid cc_prompt_id = %q (billing=%q)", s.id, pid, billing)
				}
				promptIDs = append(promptIDs, pid)
				if s.samePromptAs > 0 {
					wantPID := promptIDs[s.samePromptAs-1]
					if pid != wantPID {
						t.Errorf("%s (step %d): cc_prompt_id = %q, want preserved %q from step %d", s.id, idx+1, pid, wantPID, s.samePromptAs)
					}
				}
			}
		})
	}
}

func TestClaudeIssue9452_ExecuteUpstreamStreamRefusalAndTranslationFailureDoNotCommit(t *testing.T) {
	t.Run("openai_nonstream_upstream_sse_refusal", func(t *testing.T) {
		helps.ResetClaudeDiagnosticsForTest()
		t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

		auth := directClaudeOAuthAuth()
		auth.ID = "oauth-9452-oa-refusal-" + uuid.NewString()
		auth.Attributes["base_url"] = "https://api.anthropic.com"
		client := NewClaudeExecutor(&config.Config{})

		const first = `{"role":"user","content":"Suggest a name."}`
		const second = first + `,{"role":"assistant","content":"Alpha"},{"role":"user","content":"Explain it."}`
		const third = second + `,{"role":"assistant","content":"Alpha"},{"role":"user","content":"Continue."}`

		steps := []struct {
			id         string
			messages   string
			stopReason string
			wantPrev   string
		}{
			{id: "A1", messages: first, stopReason: "end_turn", wantPrev: ""},
			{id: "A2", messages: second, stopReason: "refusal", wantPrev: "A1"},
			{id: "A3", messages: third, stopReason: "end_turn", wantPrev: "A1"},
		}

		for _, s := range steps {
			var sent []byte
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				var errRead error
				if sent, errRead = io.ReadAll(r.Body); errRead != nil {
					return nil, errRead
				}
				sse := buildClaudeIssue9452SSEResponse("msg_"+s.id, "Alpha", s.stopReason)
				return &http.Response{
					StatusCode: http.StatusOK,
					Request:    r,
					Body:       io.NopCloser(strings.NewReader(sse)),
					Header: http.Header{
						"Content-Type": {"text/event-stream"},
						"Request-Id":   {"req_" + s.id},
					},
				}, nil
			})))

			payload := []byte(`{"model":"claude-opus-5-6","messages":[` + s.messages + `]}`)
			req, opts := cliproxysession.Enrich(
				cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: payload},
				cliproxyexecutor.Options{
					SourceFormat:    sdktranslator.FormatOpenAI,
					OriginalRequest: payload,
					Headers: http.Header{
						"User-Agent":   {"custom-client/1.0"},
						"X-Session-Id": {"chat-oa-refusal"},
					},
				},
			)
			_, errExec := client.Execute(ctx, auth, req, opts)
			wantStatus := 0
			if s.stopReason == "refusal" {
				wantStatus = http.StatusBadRequest
			}
			assertClaudeIssue9452StatusCode(t, s.id, errExec, wantStatus)

			billing := ojson.GetBytes(sent, "system.0.text").String()
			gotReq := extractClaudeBillingTagValue(billing, "cc_prev_req")
			wantReq := ""
			if s.wantPrev != "" {
				wantReq = "req_" + s.wantPrev
			}
			if gotReq != wantReq {
				t.Errorf("%s: cc_prev_req = %q, want %q (billing=%q)", s.id, gotReq, wantReq, billing)
			}
			gotMsg := ojson.GetBytes(sent, "diagnostics.previous_message_id")
			if s.wantPrev == "" {
				if gotMsg.Type != ojson.Null {
					t.Errorf("%s: diagnostics.previous_message_id = %s, want null", s.id, gotMsg.Raw)
				}
			} else if gotMsg.String() != "msg_"+s.wantPrev {
				t.Errorf("%s: diagnostics.previous_message_id = %q, want %q", s.id, gotMsg.String(), "msg_"+s.wantPrev)
			}
		}
	})

	t.Run("openai_responses_nonstream_apply_patch_translation_502", func(t *testing.T) {
		helps.ResetClaudeDiagnosticsForTest()
		t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

		auth := directClaudeOAuthAuth()
		auth.ID = "oauth-9452-resp-502-" + uuid.NewString()
		auth.Attributes["base_url"] = "https://api.anthropic.com"
		client := NewClaudeExecutor(&config.Config{})

		const patchTools = `"tools":[{"type":"custom","name":"apply_patch","description":"Apply a patch."}]`
		steps := []struct {
			id        string
			input     string
			failPatch bool
			wantPrev  string
		}{
			{id: "A1", input: `"Suggest a name."`, failPatch: false, wantPrev: ""},
			{id: "A2", input: `"Patch file."`, failPatch: true, wantPrev: "A1"},
			{id: "A3", input: `"Continue."`, failPatch: false, wantPrev: "A1"},
		}

		for _, s := range steps {
			var sent []byte
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				var errRead error
				if sent, errRead = io.ReadAll(r.Body); errRead != nil {
					return nil, errRead
				}
				var sse string
				if s.failPatch {
					toolName := ojson.GetBytes(sent, "tools.0.name").String()
					if toolName == "" {
						toolName = "apply_patch"
					}
					// Invalid apply_patch input (number instead of string) causes TranslateNonStream
					// to record an ApplyPatchTranslationError and Execute to return HTTP 502.
					sse = fmt.Sprintf(
						"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_%s\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-opus-5-6\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n"+
							"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_bad\",\"name\":%q,\"input\":{}}}\n\n"+
							"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"input\\\":12}\"}}\n\n"+
							"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n"+
							"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":1}}\n\n"+
							"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
						s.id, toolName,
					)
				} else {
					sse = buildClaudeIssue9452SSEResponse("msg_"+s.id, "Alpha", "end_turn")
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Request:    r,
					Body:       io.NopCloser(strings.NewReader(sse)),
					Header: http.Header{
						"Content-Type": {"text/event-stream"},
						"Request-Id":   {"req_" + s.id},
					},
				}, nil
			})))

			payload := []byte(`{"model":"claude-opus-5-6",` + patchTools + `,"input":` + s.input + `}`)
			req, opts := cliproxysession.Enrich(
				cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: payload},
				cliproxyexecutor.Options{
					SourceFormat:    sdktranslator.FormatOpenAIResponse,
					OriginalRequest: payload,
					Headers: http.Header{
						"User-Agent":   {"custom-client/1.0"},
						"X-Session-Id": {"chat-resp-502"},
					},
				},
			)
			_, errExec := client.Execute(ctx, auth, req, opts)
			wantStatus := 0
			if s.failPatch {
				wantStatus = http.StatusBadGateway
			}
			assertClaudeIssue9452StatusCode(t, s.id, errExec, wantStatus)

			billing := ojson.GetBytes(sent, "system.0.text").String()
			gotReq := extractClaudeBillingTagValue(billing, "cc_prev_req")
			wantReq := ""
			if s.wantPrev != "" {
				wantReq = "req_" + s.wantPrev
			}
			if gotReq != wantReq {
				t.Errorf("%s: cc_prev_req = %q, want %q (billing=%q)", s.id, gotReq, wantReq, billing)
			}
			gotMsg := ojson.GetBytes(sent, "diagnostics.previous_message_id")
			if s.wantPrev == "" {
				if gotMsg.Type != ojson.Null {
					t.Errorf("%s: diagnostics.previous_message_id = %s, want null", s.id, gotMsg.Raw)
				}
			} else if gotMsg.String() != "msg_"+s.wantPrev {
				t.Errorf("%s: diagnostics.previous_message_id = %q, want %q", s.id, gotMsg.String(), "msg_"+s.wantPrev)
			}
		}
	})
}

func TestClaudeIssue9452_HeaderlessOlderAssistantThinkingStrippedPreservesContinuity(t *testing.T) {
	t.Run("history_hash_ignores_stripped_thinking_and_redacted_thinking", func(t *testing.T) {
		withThinking := ojson.Parse(`[
			{"role":"user","content":"Check weather."},
			{"role":"assistant","content":[{"type":"thinking","thinking":"step 1","signature":"sig1"},{"type":"redacted_thinking","data":"opaque"},{"type":"tool_use","id":"toolu_1","name":"lookup","input":{"city":"Paris","unit":"c"}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"20C"}]}
		]`)
		strippedOnNextTurn := ojson.Parse(`[
			{"role":"user","content":"Check weather."},
			{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"lookup","input":{"unit":"c","city":"Paris"}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"20C"}]},
			{"role":"assistant","content":[{"type":"thinking","thinking":"step 2","signature":"sig2"},{"type":"text","text":"It is 20C."}]},
			{"role":"user","content":"Thanks."}
		]`)
		reqHash2, _, _ := claudeContinuityHistoryHashesFromParts("", withThinking)
		_, parentHash3, _ := claudeContinuityHistoryHashesFromParts("", strippedOnNextTurn)
		if reqHash2 == "" || reqHash2 != parentHash3 {
			t.Fatalf("stripped older thinking broke parent hash match: reqHash2=%q parentHash3=%q", reqHash2, parentHash3)
		}
	})

	for _, stream := range []bool{false, true} {
		name := "execute"
		if stream {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			helps.ResetClaudeDiagnosticsForTest()
			t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

			auth := directClaudeOAuthAuth()
			auth.ID = "oauth-9452-think-" + name + "-" + uuid.NewString()
			auth.Attributes["base_url"] = "https://api.anthropic.com"
			client := NewClaudeExecutor(&config.Config{})

			turn1 := []byte(`{"model":"claude-opus-5-6","max_tokens":64,"system":"Be concise.","messages":[{"role":"user","content":"Question 1"}]}`)
			// Turn 2 keeps the thinking block on assistant turn 1.
			turn2 := []byte(`{"model":"claude-opus-5-6","max_tokens":64,"system":"Be concise.","messages":[{"role":"user","content":"Question 1"},{"role":"assistant","content":[{"type":"thinking","thinking":"step one","signature":"sig1"},{"type":"text","text":"Answer 1"}]},{"role":"user","content":"Question 2"}]}`)
			// Turn 3 strips the thinking block from older assistant turn 1 while keeping thinking on assistant turn 2.
			turn3 := []byte(`{"model":"claude-opus-5-6","max_tokens":64,"system":"Be concise.","messages":[{"role":"user","content":"Question 1"},{"role":"assistant","content":"Answer 1"},{"role":"user","content":"Question 2"},{"role":"assistant","content":[{"type":"thinking","thinking":"step two","signature":"sig2"},{"type":"text","text":"Answer 2"}]},{"role":"user","content":"Question 3"}]}`)

			steps := []struct {
				id           string
				payload      []byte
				replyThink   string
				replyText    string
				wantPrev     string
				wantCounters string
			}{
				{id: "T1", payload: turn1, replyThink: "step one", replyText: "Answer 1", wantPrev: "", wantCounters: "1/1"},
				{id: "T2", payload: turn2, replyThink: "step two", replyText: "Answer 2", wantPrev: "T1", wantCounters: "2/2"},
				{id: "T3", payload: turn3, replyThink: "step three", replyText: "Answer 3", wantPrev: "T2", wantCounters: "3/3"},
			}

			for _, s := range steps {
				var sent []byte
				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(roundTripperFunc(func(r *http.Request) (*http.Response, error) {
					var errRead error
					if sent, errRead = io.ReadAll(r.Body); errRead != nil {
						return nil, errRead
					}
					if stream {
						sse := fmt.Sprintf(
							"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_%s\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-opus-5-6\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n"+
								"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\"}}\n\n"+
								"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":%q}}\n\n"+
								"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n"+
								"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n"+
								"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"text_delta\",\"text\":%q}}\n\n"+
								"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":1}\n\n"+
								"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\n"+
								"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
							s.id, s.replyThink, s.replyText,
						)
						return &http.Response{
							StatusCode: http.StatusOK,
							Request:    r,
							Body:       io.NopCloser(strings.NewReader(sse)),
							Header: http.Header{
								"Content-Type": {"text/event-stream"},
								"Request-Id":   {"req_" + s.id},
							},
						}, nil
					}
					body := fmt.Sprintf(
						`{"id":"msg_%s","type":"message","role":"assistant","model":"claude-opus-5-6","content":[{"type":"thinking","thinking":%q,"signature":"sig"},{"type":"text","text":%q}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`,
						s.id, s.replyThink, s.replyText,
					)
					return &http.Response{
						StatusCode: http.StatusOK,
						Request:    r,
						Body:       io.NopCloser(strings.NewReader(body)),
						Header: http.Header{
							"Content-Type": {"application/json"},
							"Request-Id":   {"req_" + s.id},
						},
					}, nil
				})))

				req, opts := cliproxysession.Enrich(
					cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: s.payload},
					cliproxyexecutor.Options{
						SourceFormat:    sdktranslator.FormatClaude,
						OriginalRequest: s.payload,
						Headers:         http.Header{"User-Agent": {"custom-client/1.0"}},
						Stream:          stream,
					},
				)
				if stream {
					res, errStream := client.ExecuteStream(ctx, auth, req, opts)
					if errStream != nil {
						t.Fatalf("%s: ExecuteStream error = %v", s.id, errStream)
					}
					for chunk := range res.Chunks {
						if chunk.Err != nil {
							t.Fatalf("%s: ExecuteStream chunk error = %v", s.id, chunk.Err)
						}
					}
				} else if _, errExec := client.Execute(ctx, auth, req, opts); errExec != nil {
					t.Fatalf("%s: Execute error = %v", s.id, errExec)
				}

				billing := ojson.GetBytes(sent, "system.0.text").String()
				gotReq := extractClaudeBillingTagValue(billing, "cc_prev_req")
				wantReq := ""
				if s.wantPrev != "" {
					wantReq = "req_" + s.wantPrev
				}
				if gotReq != wantReq {
					t.Errorf("%s: cc_prev_req = %q, want %q (billing=%q)", s.id, gotReq, wantReq, billing)
				}
				gotMsg := ojson.GetBytes(sent, "diagnostics.previous_message_id")
				if s.wantPrev == "" {
					if gotMsg.Type != ojson.Null {
						t.Errorf("%s: diagnostics.previous_message_id = %s, want null", s.id, gotMsg.Raw)
					}
				} else if gotMsg.String() != "msg_"+s.wantPrev {
					t.Errorf("%s: diagnostics.previous_message_id = %q, want %q", s.id, gotMsg.String(), "msg_"+s.wantPrev)
				}
				gotCounters := extractClaudeBillingTagValue(billing, "cc_prompt_index") + "/" + extractClaudeBillingTagValue(billing, "cc_turn_index")
				if gotCounters != s.wantCounters {
					t.Errorf("%s: counters = %q, want %q (billing=%q)", s.id, gotCounters, s.wantCounters, billing)
				}
			}
		})
	}
}

func TestClaudeIssue9452_HistoryHashPreservesCitationsAndToolMetadata(t *testing.T) {
	chatA := ojson.Parse(`[
		{"role":"user","content":"Summarize."},
		{"role":"assistant","content":[{"type":"thinking","thinking":"t1"},{"type":"text","text":"Fact","citations":[{"type":"char_location","cited_text":"source A"}]}]},
		{"role":"user","content":"Next."}
	]`)
	chatAStripped := ojson.Parse(`[
		{"role":"user","content":"Summarize."},
		{"role":"assistant","content":[{"type":"text","text":"Fact","citations":[{"type":"char_location","cited_text":"source A"}]}]},
		{"role":"user","content":"Next."}
	]`)
	chatB := ojson.Parse(`[
		{"role":"user","content":"Summarize."},
		{"role":"assistant","content":[{"type":"text","text":"Fact","citations":[{"type":"char_location","cited_text":"source B"}]}]},
		{"role":"user","content":"Next."}
	]`)

	hashA, _, _ := claudeContinuityHistoryHashesFromParts("", chatA)
	hashAStripped, _, _ := claudeContinuityHistoryHashesFromParts("", chatAStripped)
	hashB, _, _ := claudeContinuityHistoryHashesFromParts("", chatB)

	if hashA == "" || hashA != hashAStripped {
		t.Fatalf("stripped thinking with identical citations should preserve request hash: A=%q stripped=%q", hashA, hashAStripped)
	}
	if hashA == hashB {
		t.Fatalf("distinct assistant citations must produce distinct request hashes: A=%q B=%q", hashA, hashB)
	}
}

func TestClaudeIssue9452_StreamingApplyPatchFailureDoesNotCommitContinuity(t *testing.T) {
	for _, tc := range []struct {
		name      string
		mode      string
		wantError int
	}{
		{name: "incomplete_prefix_fails_at_message_stop", mode: "message_stop", wantError: http.StatusBadGateway},
		{name: "incomplete_prefix_fails_at_eof", mode: "eof", wantError: http.StatusBadGateway},
		{name: "incomplete_prefix_followed_by_sse_refusal_returns_400", mode: "refusal", wantError: http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			helps.ResetClaudeDiagnosticsForTest()
			t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

			auth := directClaudeOAuthAuth()
			auth.ID = "oauth-9452-stream-patch-" + tc.mode + "-" + uuid.NewString()
			auth.Attributes["base_url"] = "https://api.anthropic.com"
			client := NewClaudeExecutor(&config.Config{})

			const patchTools = `"tools":[{"type":"custom","name":"apply_patch","description":"Apply a patch."}]`
			steps := []struct {
				id        string
				input     string
				failPatch bool
				wantPrev  string
			}{
				{id: "A1", input: `"Suggest a name."`, failPatch: false, wantPrev: ""},
				{id: "A2", input: `"Patch file."`, failPatch: true, wantPrev: "A1"},
				{id: "A3", input: `"Continue."`, failPatch: false, wantPrev: "A1"},
			}

			for _, s := range steps {
				var sent []byte
				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(roundTripperFunc(func(r *http.Request) (*http.Response, error) {
					var errRead error
					if sent, errRead = io.ReadAll(r.Body); errRead != nil {
						return nil, errRead
					}
					var sse string
					if s.failPatch {
						toolName := ojson.GetBytes(sent, "tools.0.name").String()
						if toolName == "" {
							toolName = "apply_patch"
						}
						// Valid but unclosed JSON string prefix stays valid through content_block_delta
						// and only fails on terminal message_stop or EOF finalization.
						base := fmt.Sprintf(
							"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_%s\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-opus-5-6\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n"+
								"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_bad\",\"name\":%q,\"input\":{}}}\n\n"+
								"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"input\\\":\\\"*** Begin Patch\"}}\n\n",
							s.id, toolName,
						)
						switch tc.mode {
						case "message_stop":
							sse = base +
								"event: message_delta\ndata: " + `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":1}}` + "\n\n" +
								"event: message_stop\ndata: " + `{"type":"message_stop"}` + "\n\n"
						case "eof":
							sse = base
						case "refusal":
							sse = base +
								"event: message_delta\ndata: " + `{"type":"message_delta","delta":{"stop_reason":"refusal","stop_details":{"type":"refusal"}},"usage":{"output_tokens":1}}` + "\n\n" +
								"event: message_stop\ndata: " + `{"type":"message_stop"}` + "\n\n"
						}
					} else {
						sse = buildClaudeIssue9452SSEResponse("msg_"+s.id, "Alpha", "end_turn")
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Request:    r,
						Body:       io.NopCloser(strings.NewReader(sse)),
						Header: http.Header{
							"Content-Type": {"text/event-stream"},
							"Request-Id":   {"req_" + s.id},
						},
					}, nil
				})))

				payload := []byte(`{"model":"claude-opus-5-6",` + patchTools + `,"input":` + s.input + `}`)
				req, opts := cliproxysession.Enrich(
					cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: payload},
					cliproxyexecutor.Options{
						SourceFormat:    sdktranslator.FormatOpenAIResponse,
						OriginalRequest: payload,
						Stream:          true,
						Headers: http.Header{
							"User-Agent":   {"custom-client/1.0"},
							"X-Session-Id": {"chat-resp-stream-" + tc.mode},
						},
					},
				)
				res, errStream := client.ExecuteStream(ctx, auth, req, opts)
				if errStream != nil {
					t.Fatalf("%s: ExecuteStream error = %v", s.id, errStream)
				}
				var chunkErr error
				var chunkPayload strings.Builder
				for chunk := range res.Chunks {
					if len(chunk.Payload) > 0 {
						chunkPayload.Write(chunk.Payload)
					}
					if chunk.Err != nil {
						chunkErr = chunk.Err
					}
				}
				wantStatus := 0
				if s.failPatch {
					wantStatus = tc.wantError
				}
				assertClaudeIssue9452StatusCode(t, s.id, chunkErr, wantStatus)
				if s.failPatch {
					gotPayload := chunkPayload.String()
					if tc.mode == "refusal" {
						if strings.Contains(gotPayload, "response.failed") || strings.Contains(gotPayload, "invalid_tool_arguments") {
							t.Errorf("%s: refusal stream must not emit apply_patch failure frame, got payload=%s", s.id, gotPayload)
						}
					} else if !strings.Contains(gotPayload, "response.failed") {
						t.Errorf("%s: apply_patch failure mode %q expected response.failed payload, got=%s", s.id, tc.mode, gotPayload)
					}
				}

				billing := ojson.GetBytes(sent, "system.0.text").String()
				gotReq := extractClaudeBillingTagValue(billing, "cc_prev_req")
				wantReq := ""
				if s.wantPrev != "" {
					wantReq = "req_" + s.wantPrev
				}
				if gotReq != wantReq {
					t.Errorf("%s: cc_prev_req = %q, want %q (billing=%q)", s.id, gotReq, wantReq, billing)
				}
				gotMsg := ojson.GetBytes(sent, "diagnostics.previous_message_id")
				if s.wantPrev == "" {
					if gotMsg.Type != ojson.Null {
						t.Errorf("%s: diagnostics.previous_message_id = %s, want null", s.id, gotMsg.Raw)
					}
				} else if gotMsg.String() != "msg_"+s.wantPrev {
					t.Errorf("%s: diagnostics.previous_message_id = %q, want %q", s.id, gotMsg.String(), "msg_"+s.wantPrev)
				}
			}
		})
	}
}

func TestClaudeIssue9452_StreamingNestedOAuthToolReferenceRestoredBeforeHashing(t *testing.T) {
	helps.ResetClaudeDiagnosticsForTest()
	t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

	auth := directClaudeOAuthAuth()
	auth.ID = "oauth-9452-nested-toolref-" + uuid.NewString()
	auth.Attributes["base_url"] = "https://api.anthropic.com"
	client := NewClaudeExecutor(&config.Config{})

	const toolsJSON = `"tools":[{"name":"custom_lookup","description":"Lookup item","input_schema":{"type":"object","properties":{}}}]`
	turn1Payload := []byte(`{"model":"claude-opus-5-6","max_tokens":64,` + toolsJSON + `,"messages":[{"role":"user","content":"Find tools."}]}`)
	// Turn 2 echoes the client-facing restored tool_reference name ("custom_lookup").
	turn2Payload := []byte(`{"model":"claude-opus-5-6","max_tokens":64,` + toolsJSON + `,"messages":[{"role":"user","content":"Find tools."},{"role":"assistant","content":[{"type":"tool_search_tool_result","tool_use_id":"srvtoolu_1","content":{"type":"tool_search_tool_search_result","tool_references":[{"type":"tool_reference","tool_name":"custom_lookup"}]}}]},{"role":"user","content":"Use it."}]}`)

	var sent1, sent2 []byte
	ctx1 := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		var errRead error
		if sent1, errRead = io.ReadAll(r.Body); errRead != nil {
			return nil, errRead
		}
		aliasedName := ojson.GetBytes(sent1, "tools.0.name").String()
		if aliasedName == "" || aliasedName == "custom_lookup" {
			t.Fatalf("expected OAuth tool alias for custom_lookup, got %q", aliasedName)
		}
		sse := fmt.Sprintf(
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_T1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-opus-5-6\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n"+
				"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_search_tool_result\",\"tool_use_id\":\"srvtoolu_1\",\"content\":{\"type\":\"tool_search_tool_search_result\",\"tool_references\":[{\"type\":\"tool_reference\",\"tool_name\":%q}]}}}\n\n"+
				"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n"+
				"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\n"+
				"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
			aliasedName,
		)
		return &http.Response{
			StatusCode: http.StatusOK,
			Request:    r,
			Body:       io.NopCloser(strings.NewReader(sse)),
			Header: http.Header{
				"Content-Type": {"text/event-stream"},
				"Request-Id":   {"req_T1"},
			},
		}, nil
	})))

	req1, opts1 := cliproxysession.Enrich(
		cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: turn1Payload},
		cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatClaude,
			OriginalRequest: turn1Payload,
			Stream:          true,
			Headers:         http.Header{"User-Agent": {"custom-client/1.0"}},
		},
	)
	res1, errStream1 := client.ExecuteStream(ctx1, auth, req1, opts1)
	if errStream1 != nil {
		t.Fatalf("T1 ExecuteStream error = %v", errStream1)
	}
	for chunk := range res1.Chunks {
		if chunk.Err != nil {
			t.Fatalf("T1 chunk error = %v", chunk.Err)
		}
	}

	ctx2 := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		var errRead error
		if sent2, errRead = io.ReadAll(r.Body); errRead != nil {
			return nil, errRead
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Request:    r,
			Body:       io.NopCloser(strings.NewReader(buildClaudeIssue9452SSEResponse("msg_T2", "Done.", "end_turn"))),
			Header: http.Header{
				"Content-Type": {"text/event-stream"},
				"Request-Id":   {"req_T2"},
			},
		}, nil
	})))

	req2, opts2 := cliproxysession.Enrich(
		cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: turn2Payload},
		cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatClaude,
			OriginalRequest: turn2Payload,
			Stream:          true,
			Headers:         http.Header{"User-Agent": {"custom-client/1.0"}},
		},
	)
	res2, errStream2 := client.ExecuteStream(ctx2, auth, req2, opts2)
	if errStream2 != nil {
		t.Fatalf("T2 ExecuteStream error = %v", errStream2)
	}
	for chunk := range res2.Chunks {
		if chunk.Err != nil {
			t.Fatalf("T2 chunk error = %v", chunk.Err)
		}
	}

	billing2 := ojson.GetBytes(sent2, "system.0.text").String()
	if gotReq := extractClaudeBillingTagValue(billing2, "cc_prev_req"); gotReq != "req_T1" {
		t.Errorf("T2 cc_prev_req = %q, want req_T1 (billing=%q)", gotReq, billing2)
	}
	if gotMsg := ojson.GetBytes(sent2, "diagnostics.previous_message_id").String(); gotMsg != "msg_T1" {
		t.Errorf("T2 diagnostics.previous_message_id = %q, want msg_T1", gotMsg)
	}
}

func TestClaudeIssue9452_PayloadConfigSyncsSentPredecessorOnReplay(t *testing.T) {
	helps.ResetClaudeDiagnosticsForTest()
	t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

	auth := directClaudeOAuthAuth()
	auth.ID = "oauth-9452-payload-sync-" + uuid.NewString()
	auth.Attributes["base_url"] = "https://api.anthropic.com"

	// Payload filter removes diagnostics.previous_message_id on the wire for Turn 2,
	// and then we verify the stored replay snapshot reflects the filtered wire value.
	cfgFiltered := &config.Config{
		Payload: config.PayloadConfig{
			Filter: []config.PayloadFilterRule{
				{
					Models: []config.PayloadModelRule{{Name: "claude-*", Protocol: "claude"}},
					Params: []string{"diagnostics.previous_message_id"},
				},
			},
		},
	}
	clientFiltered := NewClaudeExecutor(cfgFiltered)
	clientPlain := NewClaudeExecutor(&config.Config{})

	turn1 := []byte(`{"model":"claude-opus-5-6","max_tokens":64,"messages":[{"role":"user","content":"Start."}]}`)
	turn2 := []byte(`{"model":"claude-opus-5-6","max_tokens":64,"messages":[{"role":"user","content":"Start."},{"role":"assistant","content":"Reply 1"},{"role":"user","content":"Next."}]}`)

	runTurn := func(client *ClaudeExecutor, payload []byte, msgID, reqID, reply string) []byte {
		var sent []byte
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			var errRead error
			if sent, errRead = io.ReadAll(r.Body); errRead != nil {
				return nil, errRead
			}
			body := fmt.Sprintf(
				`{"id":%q,"type":"message","role":"assistant","model":"claude-opus-5-6","content":[{"type":"text","text":%q}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`,
				msgID, reply,
			)
			return &http.Response{
				StatusCode: http.StatusOK,
				Request:    r,
				Body:       io.NopCloser(strings.NewReader(body)),
				Header: http.Header{
					"Content-Type": {"application/json"},
					"Request-Id":   {reqID},
				},
			}, nil
		})))
		req, opts := cliproxysession.Enrich(
			cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: payload},
			cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatClaude,
				OriginalRequest: payload,
				Headers:         http.Header{"User-Agent": {"custom-client/1.0"}},
			},
		)
		if _, errExec := client.Execute(ctx, auth, req, opts); errExec != nil {
			t.Fatalf("%s Execute error = %v", msgID, errExec)
		}
		return sent
	}

	// T1 commits normally under plain config.
	_ = runTurn(clientPlain, turn1, "msg_T1", "req_T1", "Reply 1")

	// T2 runs with payload filter stripping diagnostics.previous_message_id.
	sentT2 := runTurn(clientFiltered, turn2, "msg_T2", "req_T2", "Reply 2")
	if ojson.GetBytes(sentT2, "diagnostics.previous_message_id").Exists() {
		t.Fatalf("T2 expected payload filter to strip diagnostics.previous_message_id, got %s", ojson.GetBytes(sentT2, "diagnostics").Raw)
	}
	if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentT2, "system.0.text").String(), "cc_prev_req"); gotReq != "req_T1" {
		t.Fatalf("T2 cc_prev_req = %q, want req_T1", gotReq)
	}

	// T2 replay runs under plain config: because T2 actually sent empty previous_message_id
	// and req_T1, the replayed snapshot must preserve empty previous_message_id and req_T1.
	sentT2Replay := runTurn(clientPlain, turn2, "msg_T2r", "req_T2r", "Reply 2")
	if gotMsg := ojson.GetBytes(sentT2Replay, "diagnostics.previous_message_id"); gotMsg.Type != ojson.Null {
		t.Fatalf("T2 replay diagnostics.previous_message_id = %s, want null matching filtered T2 wire body", gotMsg.Raw)
	}
	if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentT2Replay, "system.0.text").String(), "cc_prev_req"); gotReq != "req_T1" {
		t.Fatalf("T2 replay cc_prev_req = %q, want req_T1", gotReq)
	}
}

func TestClaudeIssue9452_StreamingCommitsContinuityBeforeTerminalChunkDelivery(t *testing.T) {
	for _, tc := range []struct {
		name           string
		sourceFormat   sdktranslator.Format
		turn1Payload   []byte
		turn2Payload   []byte
		terminalMarker string
	}{
		{
			name:           "claude_native",
			sourceFormat:   sdktranslator.FormatClaude,
			turn1Payload:   []byte(`{"model":"claude-opus-5-6","max_tokens":64,"messages":[{"role":"user","content":"Hi"}]}`),
			turn2Payload:   []byte(`{"model":"claude-opus-5-6","max_tokens":64,"messages":[{"role":"user","content":"Hi"},{"role":"assistant","content":"Hello!"},{"role":"user","content":"Again"}]}`),
			terminalMarker: "stop_reason",
		},
		{
			name:           "openai_responses",
			sourceFormat:   sdktranslator.FormatOpenAIResponse,
			turn1Payload:   []byte(`{"model":"claude-opus-5-6","input":"Hi"}`),
			turn2Payload:   []byte(`{"model":"claude-opus-5-6","input":[{"role":"user","content":"Hi"},{"role":"assistant","content":"Hello!"},{"role":"user","content":"Again"}]}`),
			terminalMarker: "response.completed",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			helps.ResetClaudeDiagnosticsForTest()
			t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

			auth := directClaudeOAuthAuth()
			auth.ID = "oauth-9452-order-" + tc.name + "-" + uuid.NewString()
			auth.Attributes["base_url"] = "https://api.anthropic.com"
			client := NewClaudeExecutor(&config.Config{})

			ctx1 := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Request:    r,
					Body:       io.NopCloser(strings.NewReader(buildClaudeIssue9452SSEResponse("msg_T1", "Hello!", "end_turn"))),
					Header: http.Header{
						"Content-Type": {"text/event-stream"},
						"Request-Id":   {"req_T1"},
					},
				}, nil
			})))

			req1, opts1 := cliproxysession.Enrich(
				cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: tc.turn1Payload},
				cliproxyexecutor.Options{
					SourceFormat:    tc.sourceFormat,
					OriginalRequest: tc.turn1Payload,
					Stream:          true,
					Headers:         http.Header{"User-Agent": {"custom-client/1.0"}},
				},
			)
			res1, errStream1 := client.ExecuteStream(ctx1, auth, req1, opts1)
			if errStream1 != nil {
				t.Fatalf("T1 ExecuteStream error = %v", errStream1)
			}

			// Immediately fire Turn 2 the moment the terminal chunk arrives (without waiting for channel close).
			var sent2 []byte
			firedTurn2 := false
			for chunk := range res1.Chunks {
				if chunk.Err != nil {
					t.Fatalf("T1 chunk error = %v", chunk.Err)
				}
				if !firedTurn2 && strings.Contains(string(chunk.Payload), tc.terminalMarker) {
					firedTurn2 = true
					ctx2 := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(roundTripperFunc(func(r *http.Request) (*http.Response, error) {
						var errRead error
						if sent2, errRead = io.ReadAll(r.Body); errRead != nil {
							return nil, errRead
						}
						return &http.Response{
							StatusCode: http.StatusOK,
							Request:    r,
							Body:       io.NopCloser(strings.NewReader(buildClaudeIssue9452SSEResponse("msg_T2", "Next", "end_turn"))),
							Header: http.Header{
								"Content-Type": {"text/event-stream"},
								"Request-Id":   {"req_T2"},
							},
						}, nil
					})))
					req2, opts2 := cliproxysession.Enrich(
						cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: tc.turn2Payload},
						cliproxyexecutor.Options{
							SourceFormat:    tc.sourceFormat,
							OriginalRequest: tc.turn2Payload,
							Stream:          true,
							Headers:         http.Header{"User-Agent": {"custom-client/1.0"}},
						},
					)
					res2, errStream2 := client.ExecuteStream(ctx2, auth, req2, opts2)
					if errStream2 != nil {
						t.Fatalf("T2 ExecuteStream error = %v", errStream2)
					}
					for c2 := range res2.Chunks {
						if c2.Err != nil {
							t.Fatalf("T2 chunk error = %v", c2.Err)
						}
					}
				}
			}
			if !firedTurn2 {
				t.Fatalf("never observed terminal marker %q in T1 stream", tc.terminalMarker)
			}
			billing2 := ojson.GetBytes(sent2, "system.0.text").String()
			if gotReq := extractClaudeBillingTagValue(billing2, "cc_prev_req"); gotReq != "req_T1" {
				t.Errorf("T2 cc_prev_req = %q, want req_T1 (billing=%q)", gotReq, billing2)
			}
			if gotMsg := ojson.GetBytes(sent2, "diagnostics.previous_message_id").String(); gotMsg != "msg_T1" {
				t.Errorf("T2 diagnostics.previous_message_id = %q, want msg_T1", gotMsg)
			}
		})
	}
}

func TestClaudeIssue9452_StreamingDirectJSONRefusalDoesNotCommitContinuity(t *testing.T) {
	for _, tc := range []struct {
		name         string
		sourceFormat sdktranslator.Format
		makePayload  func(userText string) []byte
	}{
		{
			name:         "claude_native",
			sourceFormat: sdktranslator.FormatClaude,
			makePayload: func(userText string) []byte {
				return []byte(fmt.Sprintf(`{"model":"claude-opus-5-6","max_tokens":64,"messages":[{"role":"user","content":%q}]}`, userText))
			},
		},
		{
			name:         "openai_chat",
			sourceFormat: sdktranslator.FormatOpenAI,
			makePayload: func(userText string) []byte {
				return []byte(fmt.Sprintf(`{"model":"claude-opus-5-6","messages":[{"role":"user","content":%q}]}`, userText))
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			helps.ResetClaudeDiagnosticsForTest()
			t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

			auth := directClaudeOAuthAuth()
			auth.ID = "oauth-9452-direct-refusal-" + tc.name + "-" + uuid.NewString()
			auth.Attributes["base_url"] = "https://api.anthropic.com"
			client := NewClaudeExecutor(&config.Config{})

			steps := []struct {
				id      string
				prompt  string
				refused bool
				want    string
			}{
				{id: "A1", prompt: "Hello", refused: false, want: ""},
				{id: "A2", prompt: "Blocked", refused: true, want: "A1"},
				{id: "A3", prompt: "Continue", refused: false, want: "A1"},
			}

			for _, s := range steps {
				var sent []byte
				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(roundTripperFunc(func(r *http.Request) (*http.Response, error) {
					var errRead error
					if sent, errRead = io.ReadAll(r.Body); errRead != nil {
						return nil, errRead
					}
					var body string
					if s.refused {
						// Direct JSON refusal payload (no SSE "data:" prefix).
						body = fmt.Sprintf(`{"id":"msg_%s","type":"message","role":"assistant","model":"claude-opus-5-6","content":[{"type":"text","text":"Cannot help."}],"stop_reason":"refusal","stop_details":{"type":"refusal"},"usage":{"input_tokens":1,"output_tokens":1}}`, s.id)
					} else {
						body = buildClaudeIssue9452SSEResponse("msg_"+s.id, "OK", "end_turn")
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Request:    r,
						Body:       io.NopCloser(strings.NewReader(body)),
						Header: http.Header{
							"Content-Type": {"text/event-stream"},
							"Request-Id":   {"req_" + s.id},
						},
					}, nil
				})))

				payload := tc.makePayload(s.prompt)
				req, opts := cliproxysession.Enrich(
					cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: payload},
					cliproxyexecutor.Options{
						SourceFormat:    tc.sourceFormat,
						OriginalRequest: payload,
						Stream:          true,
						Headers: http.Header{
							"User-Agent":   {"custom-client/1.0"},
							"X-Session-Id": {"chat-direct-refusal-" + tc.name},
						},
					},
				)
				res, errStream := client.ExecuteStream(ctx, auth, req, opts)
				if errStream != nil {
					t.Fatalf("%s: ExecuteStream error = %v", s.id, errStream)
				}
				var chunkErr error
				for chunk := range res.Chunks {
					if chunk.Err != nil {
						chunkErr = chunk.Err
					}
				}
				wantStatus := 0
				if s.refused {
					wantStatus = http.StatusBadRequest
				}
				assertClaudeIssue9452StatusCode(t, s.id, chunkErr, wantStatus)

				billing := ojson.GetBytes(sent, "system.0.text").String()
				gotReq := extractClaudeBillingTagValue(billing, "cc_prev_req")
				wantReq := ""
				if s.want != "" {
					wantReq = "req_" + s.want
				}
				if gotReq != wantReq {
					t.Errorf("%s: cc_prev_req = %q, want %q", s.id, gotReq, wantReq)
				}
				gotMsg := ojson.GetBytes(sent, "diagnostics.previous_message_id")
				if s.want == "" {
					if gotMsg.Type != ojson.Null {
						t.Errorf("%s: diagnostics.previous_message_id = %s, want null", s.id, gotMsg.Raw)
					}
				} else if gotMsg.String() != "msg_"+s.want {
					t.Errorf("%s: diagnostics.previous_message_id = %q, want %q", s.id, gotMsg.String(), "msg_"+s.want)
				}
			}
		})
	}
}

func TestClaudeIssue9452_LargeOpenAIResponsesStreamDoesNotHitPendingBufferCap(t *testing.T) {
	helps.ResetClaudeDiagnosticsForTest()
	t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

	auth := directClaudeOAuthAuth()
	auth.ID = "oauth-9452-large-resp-" + uuid.NewString()
	auth.Attributes["base_url"] = "https://api.anthropic.com"
	client := NewClaudeExecutor(&config.Config{})

	// A 320 KiB response expands past 1 MiB across output_text.done, content_part.done,
	// output_item.done, and response.completed in OpenAI Responses translation.
	largeText := strings.Repeat("A", 320*1024)
	var sseBuilder strings.Builder
	sseBuilder.WriteString("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_L1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-opus-5-6\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n")
	sseBuilder.WriteString("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
	for off := 0; off < len(largeText); off += 32 * 1024 {
		end := off + 32*1024
		if end > len(largeText) {
			end = len(largeText)
		}
		sseBuilder.WriteString(fmt.Sprintf("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":%q}}\n\n", largeText[off:end]))
	}
	sseBuilder.WriteString("event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
	sseBuilder.WriteString("event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1000}}\n\n")
	sseBuilder.WriteString("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")

	ctx1 := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Request:    r,
			Body:       io.NopCloser(strings.NewReader(sseBuilder.String())),
			Header: http.Header{
				"Content-Type": {"text/event-stream"},
				"Request-Id":   {"req_L1"},
			},
		}, nil
	})))

	turn1 := []byte(`{"model":"claude-opus-5-6","input":"Generate large text"}`)
	req1, opts1 := cliproxysession.Enrich(
		cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: turn1},
		cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatOpenAIResponse,
			OriginalRequest: turn1,
			Stream:          true,
			Headers: http.Header{
				"User-Agent":   {"custom-client/1.0"},
				"X-Session-Id": {"chat-large-resp"},
			},
		},
	)
	res1, errStream1 := client.ExecuteStream(ctx1, auth, req1, opts1)
	if errStream1 != nil {
		t.Fatalf("L1 ExecuteStream error = %v", errStream1)
	}
	sawCompleted := false
	totalBytes := 0
	for chunk := range res1.Chunks {
		if chunk.Err != nil {
			t.Fatalf("L1 chunk error = %v", chunk.Err)
		}
		totalBytes += len(chunk.Payload)
		if strings.Contains(string(chunk.Payload), "response.completed") {
			sawCompleted = true
		}
	}
	if !sawCompleted || totalBytes <= 1<<20 {
		t.Fatalf("expected large completed stream >1 MiB, sawCompleted=%v totalBytes=%d", sawCompleted, totalBytes)
	}

	// Turn 2 must observe committed continuity from L1.
	var sent2 []byte
	ctx2 := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		var errRead error
		if sent2, errRead = io.ReadAll(r.Body); errRead != nil {
			return nil, errRead
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Request:    r,
			Body:       io.NopCloser(strings.NewReader(buildClaudeIssue9452SSEResponse("msg_L2", "Short", "end_turn"))),
			Header: http.Header{
				"Content-Type": {"text/event-stream"},
				"Request-Id":   {"req_L2"},
			},
		}, nil
	})))
	turn2 := []byte(`{"model":"claude-opus-5-6","input":"Follow up"}`)
	req2, opts2 := cliproxysession.Enrich(
		cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: turn2},
		cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatOpenAIResponse,
			OriginalRequest: turn2,
			Stream:          true,
			Headers: http.Header{
				"User-Agent":   {"custom-client/1.0"},
				"X-Session-Id": {"chat-large-resp"},
			},
		},
	)
	res2, errStream2 := client.ExecuteStream(ctx2, auth, req2, opts2)
	if errStream2 != nil {
		t.Fatalf("L2 ExecuteStream error = %v", errStream2)
	}
	for chunk := range res2.Chunks {
		if chunk.Err != nil {
			t.Fatalf("L2 chunk error = %v", chunk.Err)
		}
	}
	billing2 := ojson.GetBytes(sent2, "system.0.text").String()
	if gotReq := extractClaudeBillingTagValue(billing2, "cc_prev_req"); gotReq != "req_L1" {
		t.Errorf("L2 cc_prev_req = %q, want req_L1", gotReq)
	}
	if gotMsg := ojson.GetBytes(sent2, "diagnostics.previous_message_id").String(); gotMsg != "msg_L1" {
		t.Errorf("L2 diagnostics.previous_message_id = %q, want msg_L1", gotMsg)
	}
}

func TestClaudeIssue9452_StreamingMessageStartAndDirectJSONOAuthToolAliasesRestored(t *testing.T) {
	for _, mode := range []string{"message_start_content", "direct_json_message", "multiline_direct_json_message"} {
		t.Run(mode, func(t *testing.T) {
			helps.ResetClaudeDiagnosticsForTest()
			t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

			auth := directClaudeOAuthAuth()
			auth.ID = "oauth-9452-alias-parity-" + mode + "-" + uuid.NewString()
			auth.Attributes["base_url"] = "https://api.anthropic.com"
			client := NewClaudeExecutor(&config.Config{})

			const toolsJSON = `"tools":[{"name":"custom_lookup","description":"Lookup item","input_schema":{"type":"object","properties":{}}}]`
			turn1Payload := []byte(`{"model":"claude-opus-5-6","max_tokens":64,` + toolsJSON + `,"messages":[{"role":"user","content":"Run lookup."}]}`)
			turn2Payload := []byte(`{"model":"claude-opus-5-6","max_tokens":64,` + toolsJSON + `,"messages":[{"role":"user","content":"Run lookup."},{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"custom_lookup","input":{"q":"go"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"ok"}]}]}`)

			var sent1, sent2 []byte
			ctx1 := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				var errRead error
				if sent1, errRead = io.ReadAll(r.Body); errRead != nil {
					return nil, errRead
				}
				aliasedName := ojson.GetBytes(sent1, "tools.0.name").String()
				if aliasedName == "" || aliasedName == "custom_lookup" {
					t.Fatalf("expected OAuth tool alias for custom_lookup, got %q", aliasedName)
				}
				var body string
				if mode == "message_start_content" {
					body = fmt.Sprintf(
						"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_T1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-opus-5-6\",\"content\":[{\"type\":\"tool_use\",\"id\":\"toolu_1\",\"name\":%q,\"input\":{\"q\":\"go\"}}],\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n"+
							"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":1}}\n\n"+
							"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
						aliasedName,
					)
				} else if mode == "multiline_direct_json_message" {
					body = fmt.Sprintf(
						"{\n"+
							`  "id": "msg_T1",`+"\n"+
							`  "type": "message",`+"\n"+
							`  "role": "assistant",`+"\n"+
							`  "model": "claude-opus-5-6",`+"\n"+
							`  "content": [{`+"\n"+
							`    "type": "tool_use",`+"\n"+
							`    "id": "toolu_1",`+"\n"+
							`    "name": %q,`+"\n"+
							`    "input": {"q": "go"}`+"\n"+
							`  }],`+"\n"+
							`  "stop_reason": "tool_use",`+"\n"+
							`  "usage": {"input_tokens": 1, "output_tokens": 1}`+"\n"+
							"}\n",
						aliasedName,
					)
				} else {
					body = fmt.Sprintf(
						`{"id":"msg_T1","type":"message","role":"assistant","model":"claude-opus-5-6","content":[{"type":"tool_use","id":"toolu_1","name":%q,"input":{"q":"go"}}],"stop_reason":"tool_use","usage":{"input_tokens":1,"output_tokens":1}}`,
						aliasedName,
					)
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Request:    r,
					Body:       io.NopCloser(strings.NewReader(body)),
					Header: http.Header{
						"Content-Type": {"text/event-stream"},
						"Request-Id":   {"req_T1"},
					},
				}, nil
			})))

			req1, opts1 := cliproxysession.Enrich(
				cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: turn1Payload},
				cliproxyexecutor.Options{
					SourceFormat:    sdktranslator.FormatClaude,
					OriginalRequest: turn1Payload,
					Stream:          true,
					Headers:         http.Header{"User-Agent": {"custom-client/1.0"}},
				},
			)
			res1, errStream1 := client.ExecuteStream(ctx1, auth, req1, opts1)
			if errStream1 != nil {
				t.Fatalf("T1 ExecuteStream error = %v", errStream1)
			}
			var clientOut strings.Builder
			for chunk := range res1.Chunks {
				if chunk.Err != nil {
					t.Fatalf("T1 chunk error = %v", chunk.Err)
				}
				clientOut.Write(chunk.Payload)
			}
			if !strings.Contains(clientOut.String(), `"custom_lookup"`) {
				t.Fatalf("T1 client output did not restore custom_lookup: %s", clientOut.String())
			}

			ctx2 := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				var errRead error
				if sent2, errRead = io.ReadAll(r.Body); errRead != nil {
					return nil, errRead
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Request:    r,
					Body:       io.NopCloser(strings.NewReader(buildClaudeIssue9452SSEResponse("msg_T2", "Done.", "end_turn"))),
					Header: http.Header{
						"Content-Type": {"text/event-stream"},
						"Request-Id":   {"req_T2"},
					},
				}, nil
			})))
			req2, opts2 := cliproxysession.Enrich(
				cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: turn2Payload},
				cliproxyexecutor.Options{
					SourceFormat:    sdktranslator.FormatClaude,
					OriginalRequest: turn2Payload,
					Stream:          true,
					Headers:         http.Header{"User-Agent": {"custom-client/1.0"}},
				},
			)
			res2, errStream2 := client.ExecuteStream(ctx2, auth, req2, opts2)
			if errStream2 != nil {
				t.Fatalf("T2 ExecuteStream error = %v", errStream2)
			}
			for chunk := range res2.Chunks {
				if chunk.Err != nil {
					t.Fatalf("T2 chunk error = %v", chunk.Err)
				}
			}
			billing2 := ojson.GetBytes(sent2, "system.0.text").String()
			if gotReq := extractClaudeBillingTagValue(billing2, "cc_prev_req"); gotReq != "req_T1" {
				t.Errorf("T2 cc_prev_req = %q, want req_T1", gotReq)
			}
			if gotMsg := ojson.GetBytes(sent2, "diagnostics.previous_message_id").String(); gotMsg != "msg_T1" {
				t.Errorf("T2 diagnostics.previous_message_id = %q, want msg_T1", gotMsg)
			}
		})
	}
}

func TestClaudeIssue9452_DistinctCitationRetryDoesNotCrossLinkTurn3(t *testing.T) {
	for _, stream := range []bool{false, true} {
		name := "execute"
		if stream {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			helps.ResetClaudeDiagnosticsForTest()
			t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

			auth := directClaudeOAuthAuth()
			auth.ID = "oauth-9452-citation-retry-" + name + "-" + uuid.NewString()
			auth.Attributes["base_url"] = "https://api.anthropic.com"
			client := NewClaudeExecutor(&config.Config{})

			turn1 := []byte(`{"model":"claude-opus-5-6","max_tokens":64,"messages":[{"role":"user","content":"Ask 1"}]}`)
			turn2 := []byte(`{"model":"claude-opus-5-6","max_tokens":64,"messages":[{"role":"user","content":"Ask 1"},{"role":"assistant","content":"Reply 1"},{"role":"user","content":"Cite fact"}]}`)
			turn3 := []byte(`{"model":"claude-opus-5-6","max_tokens":64,"messages":[{"role":"user","content":"Ask 1"},{"role":"assistant","content":"Reply 1"},{"role":"user","content":"Cite fact"},{"role":"assistant","content":[{"type":"text","text":"Fact","citations":[{"type":"char_location","document_index":0,"cited_text":"doc A"}]}]},{"role":"user","content":"Explain."}]}`)

			runStep := func(id string, payload []byte, replyText, citationDoc string) []byte {
				var sent []byte
				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(roundTripperFunc(func(r *http.Request) (*http.Response, error) {
					var errRead error
					if sent, errRead = io.ReadAll(r.Body); errRead != nil {
						return nil, errRead
					}
					if stream {
						citDelta := ""
						if citationDoc != "" {
							citDelta = fmt.Sprintf("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"citations_delta\",\"citation\":{\"type\":\"char_location\",\"document_index\":0,\"cited_text\":%q}}}\n\n", citationDoc)
						}
						sse := fmt.Sprintf(
							"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_%s\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-opus-5-6\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n"+
								"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n"+
								"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":%q}}\n\n"+
								"%s"+
								"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n"+
								"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\n"+
								"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
							id, replyText, citDelta,
						)
						return &http.Response{
							StatusCode: http.StatusOK,
							Request:    r,
							Body:       io.NopCloser(strings.NewReader(sse)),
							Header: http.Header{
								"Content-Type": {"text/event-stream"},
								"Request-Id":   {"req_" + id},
							},
						}, nil
					}
					var body string
					if citationDoc != "" {
						body = fmt.Sprintf(`{"id":"msg_%s","type":"message","role":"assistant","model":"claude-opus-5-6","content":[{"type":"text","text":%q,"citations":[{"type":"char_location","document_index":0,"cited_text":%q}]}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`, id, replyText, citationDoc)
					} else {
						body = fmt.Sprintf(`{"id":"msg_%s","type":"message","role":"assistant","model":"claude-opus-5-6","content":[{"type":"text","text":%q}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`, id, replyText)
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Request:    r,
						Body:       io.NopCloser(strings.NewReader(body)),
						Header: http.Header{
							"Content-Type": {"application/json"},
							"Request-Id":   {"req_" + id},
						},
					}, nil
				})))
				req, opts := cliproxysession.Enrich(
					cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: payload},
					cliproxyexecutor.Options{
						SourceFormat:    sdktranslator.FormatClaude,
						OriginalRequest: payload,
						Stream:          stream,
						Headers:         http.Header{"User-Agent": {"custom-client/1.0"}},
					},
				)
				if stream {
					res, errStream := client.ExecuteStream(ctx, auth, req, opts)
					if errStream != nil {
						t.Fatalf("%s ExecuteStream error = %v", id, errStream)
					}
					for chunk := range res.Chunks {
						if chunk.Err != nil {
							t.Fatalf("%s chunk error = %v", id, chunk.Err)
						}
					}
				} else if _, errExec := client.Execute(ctx, auth, req, opts); errExec != nil {
					t.Fatalf("%s Execute error = %v", id, errExec)
				}
				return sent
			}

			_ = runStep("A1", turn1, "Reply 1", "")
			_ = runStep("A2_docA", turn2, "Fact", "doc A")
			// Retry on A2 with identical text "Fact" but different citation "doc B".
			_ = runStep("A2_docB", turn2, "Fact", "doc B")
			// A3 echoes "doc A"; native Claude Messages detail matching uniquely links to A2_docA
			// and never cross-links to msg_A2_docB.
			sentA3 := runStep("A3", turn3, "Explained", "")

			billing3 := ojson.GetBytes(sentA3, "system.0.text").String()
			if gotReq := extractClaudeBillingTagValue(billing3, "cc_prev_req"); gotReq != "req_A2_docA" {
				t.Errorf("A3 cc_prev_req = %q, want req_A2_docA (must not cross-link to doc B)", gotReq)
			}
			if gotMsg := ojson.GetBytes(sentA3, "diagnostics.previous_message_id").String(); gotMsg != "msg_A2_docA" {
				t.Errorf("A3 diagnostics.previous_message_id = %q, want msg_A2_docA", gotMsg)
			}
		})
	}
}

func TestClaudeIssue9452_StreamingTranslatedEmptyDirectJSONReturns502AndDoesNotCommit(t *testing.T) {
	for _, tc := range []struct {
		name         string
		sourceFormat sdktranslator.Format
		makePayload  func(userText string) []byte
	}{
		{
			name:         "openai_chat",
			sourceFormat: sdktranslator.FormatOpenAI,
			makePayload: func(userText string) []byte {
				return []byte(fmt.Sprintf(`{"model":"claude-opus-5-6","messages":[{"role":"user","content":%q}]}`, userText))
			},
		},
		{
			name:         "openai_responses",
			sourceFormat: sdktranslator.FormatOpenAIResponse,
			makePayload: func(userText string) []byte {
				return []byte(fmt.Sprintf(`{"model":"claude-opus-5-6","input":%q}`, userText))
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			helps.ResetClaudeDiagnosticsForTest()
			t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

			auth := directClaudeOAuthAuth()
			auth.ID = "oauth-9452-empty-direct-" + tc.name + "-" + uuid.NewString()
			auth.Attributes["base_url"] = "https://api.anthropic.com"
			client := NewClaudeExecutor(&config.Config{})

			steps := []struct {
				id         string
				prompt     string
				directJSON bool
				wantPrev   string
			}{
				{id: "A1", prompt: "First", directJSON: false, wantPrev: ""},
				{id: "A2", prompt: "Unexpected direct JSON", directJSON: true, wantPrev: "A1"},
				{id: "A3", prompt: "Follow up", directJSON: false, wantPrev: "A1"},
			}

			for _, s := range steps {
				var sent []byte
				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(roundTripperFunc(func(r *http.Request) (*http.Response, error) {
					var errRead error
					if sent, errRead = io.ReadAll(r.Body); errRead != nil {
						return nil, errRead
					}
					var body string
					if s.directJSON {
						body = fmt.Sprintf(`{"id":"msg_%s","type":"message","role":"assistant","model":"claude-opus-5-6","content":[{"type":"text","text":"Unparsed"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`, s.id)
					} else {
						body = buildClaudeIssue9452SSEResponse("msg_"+s.id, "OK", "end_turn")
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Request:    r,
						Body:       io.NopCloser(strings.NewReader(body)),
						Header: http.Header{
							"Content-Type": {"text/event-stream"},
							"Request-Id":   {"req_" + s.id},
						},
					}, nil
				})))

				payload := tc.makePayload(s.prompt)
				req, opts := cliproxysession.Enrich(
					cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: payload},
					cliproxyexecutor.Options{
						SourceFormat:    tc.sourceFormat,
						OriginalRequest: payload,
						Stream:          true,
						Headers: http.Header{
							"User-Agent":   {"custom-client/1.0"},
							"X-Session-Id": {"chat-empty-direct-" + tc.name},
						},
					},
				)
				res, errStream := client.ExecuteStream(ctx, auth, req, opts)
				if errStream != nil {
					t.Fatalf("%s: ExecuteStream error = %v", s.id, errStream)
				}
				var chunkErr error
				for chunk := range res.Chunks {
					if chunk.Err != nil {
						chunkErr = chunk.Err
					}
				}
				wantStatus := 0
				if s.directJSON {
					wantStatus = http.StatusBadGateway
				}
				assertClaudeIssue9452StatusCode(t, s.id, chunkErr, wantStatus)

				billing := ojson.GetBytes(sent, "system.0.text").String()
				gotReq := extractClaudeBillingTagValue(billing, "cc_prev_req")
				wantReq := ""
				if s.wantPrev != "" {
					wantReq = "req_" + s.wantPrev
				}
				if gotReq != wantReq {
					t.Errorf("%s: cc_prev_req = %q, want %q", s.id, gotReq, wantReq)
				}
				gotMsg := ojson.GetBytes(sent, "diagnostics.previous_message_id")
				if s.wantPrev == "" {
					if gotMsg.Type != ojson.Null {
						t.Errorf("%s: diagnostics.previous_message_id = %s, want null", s.id, gotMsg.Raw)
					}
				} else if gotMsg.String() != "msg_"+s.wantPrev {
					t.Errorf("%s: diagnostics.previous_message_id = %q, want %q", s.id, gotMsg.String(), "msg_"+s.wantPrev)
				}
			}
		})
	}
}

func TestClaudeIssue9452_StreamingApplyPatchDirectJSONRefusalReturns400AndDoesNotCommit(t *testing.T) {
	helps.ResetClaudeDiagnosticsForTest()
	t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

	auth := directClaudeOAuthAuth()
	auth.ID = "oauth-9452-patch-refusal-" + uuid.NewString()
	auth.Attributes["base_url"] = "https://api.anthropic.com"
	client := NewClaudeExecutor(&config.Config{})

	const patchTools = `"tools":[{"type":"custom","name":"apply_patch","description":"Apply a patch."}]`
	steps := []struct {
		id       string
		input    string
		refused  bool
		wantPrev string
	}{
		{id: "A1", input: `"Hello"`, refused: false, wantPrev: ""},
		{id: "A2", input: `"Refused patch"`, refused: true, wantPrev: "A1"},
		{id: "A3", input: `"Continue"`, refused: false, wantPrev: "A1"},
	}

	for _, s := range steps {
		var sent []byte
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			var errRead error
			if sent, errRead = io.ReadAll(r.Body); errRead != nil {
				return nil, errRead
			}
			var body string
			if s.refused {
				body = fmt.Sprintf(`{"id":"msg_%s","type":"message","role":"assistant","model":"claude-opus-5-6","content":[{"type":"text","text":"Policy refusal."}],"stop_reason":"refusal","stop_details":{"type":"refusal"},"usage":{"input_tokens":1,"output_tokens":1}}`, s.id)
			} else {
				body = buildClaudeIssue9452SSEResponse("msg_"+s.id, "OK", "end_turn")
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Request:    r,
				Body:       io.NopCloser(strings.NewReader(body)),
				Header: http.Header{
					"Content-Type": {"text/event-stream"},
					"Request-Id":   {"req_" + s.id},
				},
			}, nil
		})))

		payload := []byte(`{"model":"claude-opus-5-6",` + patchTools + `,"input":` + s.input + `}`)
		req, opts := cliproxysession.Enrich(
			cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: payload},
			cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatOpenAIResponse,
				OriginalRequest: payload,
				Stream:          true,
				Headers: http.Header{
					"User-Agent":   {"custom-client/1.0"},
					"X-Session-Id": {"chat-patch-direct-refusal"},
				},
			},
		)
		res, errStream := client.ExecuteStream(ctx, auth, req, opts)
		if errStream != nil {
			t.Fatalf("%s: ExecuteStream error = %v", s.id, errStream)
		}
		var chunkErr error
		for chunk := range res.Chunks {
			if chunk.Err != nil {
				chunkErr = chunk.Err
			}
		}
		wantStatus := 0
		if s.refused {
			wantStatus = http.StatusBadRequest
		}
		assertClaudeIssue9452StatusCode(t, s.id, chunkErr, wantStatus)

		billing := ojson.GetBytes(sent, "system.0.text").String()
		gotReq := extractClaudeBillingTagValue(billing, "cc_prev_req")
		wantReq := ""
		if s.wantPrev != "" {
			wantReq = "req_" + s.wantPrev
		}
		if gotReq != wantReq {
			t.Errorf("%s: cc_prev_req = %q, want %q", s.id, gotReq, wantReq)
		}
		gotMsg := ojson.GetBytes(sent, "diagnostics.previous_message_id")
		if s.wantPrev == "" {
			if gotMsg.Type != ojson.Null {
				t.Errorf("%s: diagnostics.previous_message_id = %s, want null", s.id, gotMsg.Raw)
			}
		} else if gotMsg.String() != "msg_"+s.wantPrev {
			t.Errorf("%s: diagnostics.previous_message_id = %q, want %q", s.id, gotMsg.String(), "msg_"+s.wantPrev)
		}
	}
}

func TestClaudeIssue9452_MultiLineSSEOAuthToolAliasRestoredBeforeHashing(t *testing.T) {
	helps.ResetClaudeDiagnosticsForTest()
	t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

	auth := directClaudeOAuthAuth()
	auth.ID = "oauth-9452-multiline-alias-" + uuid.NewString()
	auth.Attributes["base_url"] = "https://api.anthropic.com"
	client := NewClaudeExecutor(&config.Config{})

	const toolsJSON = `"tools":[{"name":"custom_lookup","description":"Lookup item","input_schema":{"type":"object","properties":{}}}]`
	turn1Payload := []byte(`{"model":"claude-opus-5-6","max_tokens":64,` + toolsJSON + `,"messages":[{"role":"user","content":"Find item."}]}`)
	turn2Payload := []byte(`{"model":"claude-opus-5-6","max_tokens":64,` + toolsJSON + `,"messages":[{"role":"user","content":"Find item."},{"role":"assistant","content":[{"type":"tool_use","id":"toolu_ml","name":"custom_lookup","input":{"q":"go"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_ml","content":"found"}]}]}`)

	var sent1, sent2 []byte
	ctx1 := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		var errRead error
		if sent1, errRead = io.ReadAll(r.Body); errRead != nil {
			return nil, errRead
		}
		aliasedName := ojson.GetBytes(sent1, "tools.0.name").String()
		if aliasedName == "" || aliasedName == "custom_lookup" {
			t.Fatalf("expected OAuth tool alias for custom_lookup, got %q", aliasedName)
		}
		sse := fmt.Sprintf(
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_ML1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-opus-5-6\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n"+
				"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\n"+
				"data: \"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_ml\",\"name\":%q,\"input\":{\"q\":\"go\"}}}\n\n"+
				"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n"+
				"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":1}}\n\n"+
				"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
			aliasedName,
		)
		return &http.Response{
			StatusCode: http.StatusOK,
			Request:    r,
			Body:       io.NopCloser(strings.NewReader(sse)),
			Header: http.Header{
				"Content-Type": {"text/event-stream"},
				"Request-Id":   {"req_ML1"},
			},
		}, nil
	})))

	req1, opts1 := cliproxysession.Enrich(
		cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: turn1Payload},
		cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatClaude,
			OriginalRequest: turn1Payload,
			Stream:          true,
			Headers:         http.Header{"User-Agent": {"custom-client/1.0"}},
		},
	)
	res1, errStream1 := client.ExecuteStream(ctx1, auth, req1, opts1)
	if errStream1 != nil {
		t.Fatalf("ML1 ExecuteStream error = %v", errStream1)
	}
	var out1 strings.Builder
	for chunk := range res1.Chunks {
		if chunk.Err != nil {
			t.Fatalf("ML1 chunk error = %v", chunk.Err)
		}
		out1.Write(chunk.Payload)
	}
	if !strings.Contains(out1.String(), `"custom_lookup"`) {
		t.Fatalf("ML1 client output did not restore multi-line SSE custom_lookup: %s", out1.String())
	}

	ctx2 := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		var errRead error
		if sent2, errRead = io.ReadAll(r.Body); errRead != nil {
			return nil, errRead
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Request:    r,
			Body:       io.NopCloser(strings.NewReader(buildClaudeIssue9452SSEResponse("msg_ML2", "Done.", "end_turn"))),
			Header: http.Header{
				"Content-Type": {"text/event-stream"},
				"Request-Id":   {"req_ML2"},
			},
		}, nil
	})))
	req2, opts2 := cliproxysession.Enrich(
		cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: turn2Payload},
		cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatClaude,
			OriginalRequest: turn2Payload,
			Stream:          true,
			Headers:         http.Header{"User-Agent": {"custom-client/1.0"}},
		},
	)
	res2, errStream2 := client.ExecuteStream(ctx2, auth, req2, opts2)
	if errStream2 != nil {
		t.Fatalf("ML2 ExecuteStream error = %v", errStream2)
	}
	for chunk := range res2.Chunks {
		if chunk.Err != nil {
			t.Fatalf("ML2 chunk error = %v", chunk.Err)
		}
	}
	billing2 := ojson.GetBytes(sent2, "system.0.text").String()
	if gotReq := extractClaudeBillingTagValue(billing2, "cc_prev_req"); gotReq != "req_ML1" {
		t.Errorf("ML2 cc_prev_req = %q, want req_ML1", gotReq)
	}
	if gotMsg := ojson.GetBytes(sent2, "diagnostics.previous_message_id").String(); gotMsg != "msg_ML1" {
		t.Errorf("ML2 diagnostics.previous_message_id = %q, want msg_ML1", gotMsg)
	}
}

func TestClaudeIssue9452_MultiLineSSEPreservesNestedMessageToolInputVerbatim(t *testing.T) {
	for _, tc := range []struct {
		name   string
		format sdktranslator.Format
	}{
		{name: "native_claude", format: sdktranslator.FormatClaude},
		{name: "translated_openai", format: sdktranslator.FormatOpenAI},
	} {
		t.Run(tc.name, func(t *testing.T) {
			helps.ResetClaudeDiagnosticsForTest()
			t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

			auth := directClaudeOAuthAuth()
			auth.ID = "oauth-9452-nested-msg-" + tc.name + "-" + uuid.NewString()
			auth.Attributes["base_url"] = "https://api.anthropic.com"
			client := NewClaudeExecutor(&config.Config{})

			var aliasedName string
			var sent1, sent2 []byte
			ctx1 := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				var errRead error
				if sent1, errRead = io.ReadAll(r.Body); errRead != nil {
					return nil, errRead
				}
				aliasedName = ojson.GetBytes(sent1, "tools.0.name").String()
				if aliasedName == "" || aliasedName == "custom_lookup" {
					t.Fatalf("expected OAuth tool alias for custom_lookup, got %q", aliasedName)
				}
				sse := fmt.Sprintf(
					"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_N1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-opus-5-6\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n"+
						"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_n1\",\"name\":%q,\"input\":{\"nested\":\n"+
						"data: {\"type\":\"message\",\"content\":[{\"type\":\"tool_use\",\"id\":\"inner_1\",\"name\":%q,\"input\":{}}]}\n"+
						"data: }}}\n\n"+
						"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n"+
						"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":1}}\n\n"+
						"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
					aliasedName, aliasedName,
				)
				return &http.Response{
					StatusCode: http.StatusOK,
					Request:    r,
					Body:       io.NopCloser(strings.NewReader(sse)),
					Header: http.Header{
						"Content-Type": {"text/event-stream"},
						"Request-Id":   {"req_N1"},
					},
				}, nil
			})))

			var turn1Payload []byte
			if tc.format == sdktranslator.FormatClaude {
				turn1Payload = []byte(`{"model":"claude-opus-5-6","max_tokens":64,"tools":[{"name":"custom_lookup","description":"Lookup item","input_schema":{"type":"object","properties":{}}}],"messages":[{"role":"user","content":"Inspect nested payload."}]}`)
			} else {
				turn1Payload = []byte(`{"model":"claude-opus-5-6","stream":true,"tools":[{"type":"function","function":{"name":"custom_lookup","description":"Lookup item","parameters":{"type":"object","properties":{}}}}],"messages":[{"role":"user","content":"Inspect nested payload."}]}`)
			}
			req1, opts1 := cliproxysession.Enrich(
				cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: turn1Payload},
				cliproxyexecutor.Options{
					SourceFormat:    tc.format,
					OriginalRequest: turn1Payload,
					Stream:          true,
					Headers:         http.Header{"User-Agent": {"custom-client/1.0"}},
				},
			)
			res1, errStream1 := client.ExecuteStream(ctx1, auth, req1, opts1)
			if errStream1 != nil {
				t.Fatalf("N1 ExecuteStream error = %v", errStream1)
			}
			var out1 strings.Builder
			for chunk := range res1.Chunks {
				if chunk.Err != nil {
					t.Fatalf("N1 chunk error = %v", chunk.Err)
				}
				out1.Write(chunk.Payload)
			}
			outputText := out1.String()
			if !strings.Contains(outputText, `"name":"custom_lookup"`) {
				t.Fatalf("N1 output missing exact restored outer tool name custom_lookup: %s", outputText)
			}
			if tc.format == sdktranslator.FormatClaude {
				var foundStart bool
				for _, ev := range strings.Split(outputText, "\n\n") {
					if !strings.Contains(ev, "content_block_start") {
						continue
					}
					var dataParts []string
					for _, ln := range strings.Split(ev, "\n") {
						if strings.HasPrefix(ln, "data:") {
							dataParts = append(dataParts, strings.TrimSpace(strings.TrimPrefix(ln, "data:")))
						}
					}
					joined := strings.Join(dataParts, "\n")
					foundStart = true
					if gotOuter := ojson.Get(joined, "content_block.name").String(); gotOuter != "custom_lookup" {
						t.Fatalf("N1 content_block.name = %q, want custom_lookup (raw=%s)", gotOuter, joined)
					}
					if gotNested := ojson.Get(joined, "content_block.input.nested.content.0.name").String(); gotNested != aliasedName {
						t.Fatalf("N1 nested tool_use.input alias = %q, want verbatim %q (raw=%s)", gotNested, aliasedName, joined)
					}
				}
				if !foundStart {
					t.Fatalf("N1 missing content_block_start event in output: %s", outputText)
				}
			}
			// Guard directly that an SSE data: line with type:"message" is never treated as a raw non-SSE message.
			sseMessageLine := []byte(fmt.Sprintf(`data: {"type":"message","content":[{"type":"tool_use","id":"inner_1","name":%q,"input":{}}]}`, aliasedName))
			untouchedLine, errUntouched := reverseRemapOAuthToolNamesFromStreamLine(sseMessageLine, map[string]string{aliasedName: "custom_lookup"})
			if errUntouched != nil {
				t.Fatalf("reverseRemapOAuthToolNamesFromStreamLine error = %v", errUntouched)
			}
			if string(untouchedLine) != string(sseMessageLine) {
				t.Fatalf("SSE data: message line should remain untouched, got %s", untouchedLine)
			}

			// Replay the exact tool_use (restored outer name + verbatim nested input) and verify continuity links.
			ctx2 := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				var errRead error
				if sent2, errRead = io.ReadAll(r.Body); errRead != nil {
					return nil, errRead
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Request:    r,
					Body:       io.NopCloser(strings.NewReader(buildClaudeIssue9452SSEResponse("msg_N2", "Done.", "end_turn"))),
					Header: http.Header{
						"Content-Type": {"text/event-stream"},
						"Request-Id":   {"req_N2"},
					},
				}, nil
			})))
			var turn2Payload []byte
			if tc.format == sdktranslator.FormatClaude {
				turn2Payload = []byte(fmt.Sprintf(`{"model":"claude-opus-5-6","max_tokens":64,"tools":[{"name":"custom_lookup","description":"Lookup item","input_schema":{"type":"object","properties":{}}}],"messages":[{"role":"user","content":"Inspect nested payload."},{"role":"assistant","content":[{"type":"tool_use","id":"toolu_n1","name":"custom_lookup","input":{"nested":{"type":"message","content":[{"type":"tool_use","id":"inner_1","name":%q,"input":{}}]}}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_n1","content":"ok"}]}]}`, aliasedName))
			} else {
				argsJSON := fmt.Sprintf(`{"nested":{"type":"message","content":[{"type":"tool_use","id":"inner_1","name":%q,"input":{}}]}}`, aliasedName)
				turn2Payload = []byte(fmt.Sprintf(`{"model":"claude-opus-5-6","stream":true,"tools":[{"type":"function","function":{"name":"custom_lookup","description":"Lookup item","parameters":{"type":"object","properties":{}}}}],"messages":[{"role":"user","content":"Inspect nested payload."},{"role":"assistant","tool_calls":[{"id":"toolu_n1","type":"function","function":{"name":"custom_lookup","arguments":%q}}]},{"role":"tool","tool_call_id":"toolu_n1","content":"ok"}]}`, argsJSON))
			}
			req2, opts2 := cliproxysession.Enrich(
				cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: turn2Payload},
				cliproxyexecutor.Options{
					SourceFormat:    tc.format,
					OriginalRequest: turn2Payload,
					Stream:          true,
					Headers:         http.Header{"User-Agent": {"custom-client/1.0"}},
				},
			)
			res2, errStream2 := client.ExecuteStream(ctx2, auth, req2, opts2)
			if errStream2 != nil {
				t.Fatalf("N2 ExecuteStream error = %v", errStream2)
			}
			for chunk := range res2.Chunks {
				if chunk.Err != nil {
					t.Fatalf("N2 chunk error = %v", chunk.Err)
				}
			}
			billing2 := ojson.GetBytes(sent2, "system.0.text").String()
			if gotReq := extractClaudeBillingTagValue(billing2, "cc_prev_req"); gotReq != "req_N1" {
				t.Errorf("N2 cc_prev_req = %q, want req_N1", gotReq)
			}
			if gotMsg := ojson.GetBytes(sent2, "diagnostics.previous_message_id").String(); gotMsg != "msg_N1" {
				t.Errorf("N2 diagnostics.previous_message_id = %q, want msg_N1", gotMsg)
			}
		})
	}
}

func TestClaudeIssue9452_MultiLineDirectJSONWithBlankLines(t *testing.T) {
	t.Run("native_tool_use", func(t *testing.T) {
		helps.ResetClaudeDiagnosticsForTest()
		t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

		auth := directClaudeOAuthAuth()
		auth.ID = "oauth-9452-blank-json-tool-" + uuid.NewString()
		auth.Attributes["base_url"] = "https://api.anthropic.com"
		client := NewClaudeExecutor(&config.Config{})

		const toolsJSON = `"tools":[{"name":"custom_lookup","description":"Lookup item","input_schema":{"type":"object","properties":{}}}]`
		turn1Payload := []byte(`{"model":"claude-opus-5-6","max_tokens":64,` + toolsJSON + `,"messages":[{"role":"user","content":"Find blank JSON."}]}`)
		turn2Payload := []byte(`{"model":"claude-opus-5-6","max_tokens":64,` + toolsJSON + `,"messages":[{"role":"user","content":"Find blank JSON."},{"role":"assistant","content":[{"type":"tool_use","id":"toolu_b1","name":"custom_lookup","input":{"q":"go"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_b1","content":"ok"}]}]}`)

		var sent1, sent2 []byte
		ctx1 := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			var errRead error
			if sent1, errRead = io.ReadAll(r.Body); errRead != nil {
				return nil, errRead
			}
			aliasedName := ojson.GetBytes(sent1, "tools.0.name").String()
			body := fmt.Sprintf("{\n  \"id\": \"msg_B1\",\n\n  \"type\": \"message\",\n  \"role\": \"assistant\",\n  \"model\": \"claude-opus-5-6\",\n\n  \"content\": [\n    {\"type\": \"tool_use\", \"id\": \"toolu_b1\", \"name\": %q, \"input\": {\"q\": \"go\"}}\n  ],\n  \"stop_reason\": \"tool_use\",\n  \"usage\": {\"input_tokens\": 1, \"output_tokens\": 1}\n}\n", aliasedName)
			return &http.Response{
				StatusCode: http.StatusOK,
				Request:    r,
				Body:       io.NopCloser(strings.NewReader(body)),
				Header: http.Header{
					"Content-Type": {"application/json"},
					"Request-Id":   {"req_B1"},
				},
			}, nil
		})))
		req1, opts1 := cliproxysession.Enrich(
			cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: turn1Payload},
			cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatClaude,
				OriginalRequest: turn1Payload,
				Stream:          true,
				Headers:         http.Header{"User-Agent": {"custom-client/1.0"}},
			},
		)
		res1, errStream1 := client.ExecuteStream(ctx1, auth, req1, opts1)
		if errStream1 != nil {
			t.Fatalf("B1 ExecuteStream error = %v", errStream1)
		}
		var out1 strings.Builder
		for chunk := range res1.Chunks {
			if chunk.Err != nil {
				t.Fatalf("B1 chunk error = %v", chunk.Err)
			}
			out1.Write(chunk.Payload)
		}
		if !strings.Contains(out1.String(), `"custom_lookup"`) {
			t.Fatalf("B1 output did not restore custom_lookup from direct JSON with blank lines: %s", out1.String())
		}

		ctx2 := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			var errRead error
			if sent2, errRead = io.ReadAll(r.Body); errRead != nil {
				return nil, errRead
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Request:    r,
				Body:       io.NopCloser(strings.NewReader(buildClaudeIssue9452SSEResponse("msg_B2", "Done.", "end_turn"))),
				Header: http.Header{
					"Content-Type": {"text/event-stream"},
					"Request-Id":   {"req_B2"},
				},
			}, nil
		})))
		req2, opts2 := cliproxysession.Enrich(
			cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: turn2Payload},
			cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatClaude,
				OriginalRequest: turn2Payload,
				Stream:          true,
				Headers:         http.Header{"User-Agent": {"custom-client/1.0"}},
			},
		)
		res2, errStream2 := client.ExecuteStream(ctx2, auth, req2, opts2)
		if errStream2 != nil {
			t.Fatalf("B2 ExecuteStream error = %v", errStream2)
		}
		for chunk := range res2.Chunks {
			if chunk.Err != nil {
				t.Fatalf("B2 chunk error = %v", chunk.Err)
			}
		}
		billing2 := ojson.GetBytes(sent2, "system.0.text").String()
		if gotReq := extractClaudeBillingTagValue(billing2, "cc_prev_req"); gotReq != "req_B1" {
			t.Errorf("B2 cc_prev_req = %q, want req_B1", gotReq)
		}
		if gotMsg := ojson.GetBytes(sent2, "diagnostics.previous_message_id").String(); gotMsg != "msg_B1" {
			t.Errorf("B2 diagnostics.previous_message_id = %q, want msg_B1", gotMsg)
		}
	})

	for _, tc := range []struct {
		name   string
		format sdktranslator.Format
	}{
		{name: "native_refusal", format: sdktranslator.FormatClaude},
		{name: "translated_refusal", format: sdktranslator.FormatOpenAIResponse},
	} {
		t.Run(tc.name, func(t *testing.T) {
			helps.ResetClaudeDiagnosticsForTest()
			t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

			auth := directClaudeOAuthAuth()
			auth.ID = "oauth-9452-blank-json-refusal-" + tc.name + "-" + uuid.NewString()
			auth.Attributes["base_url"] = "https://api.anthropic.com"
			client := NewClaudeExecutor(&config.Config{})

			runTurn := func(stepID, body string, wantStatus int, wantPrev string) {
				t.Helper()
				var sent []byte
				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(roundTripperFunc(func(r *http.Request) (*http.Response, error) {
					var errRead error
					if sent, errRead = io.ReadAll(r.Body); errRead != nil {
						return nil, errRead
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Request:    r,
						Body:       io.NopCloser(strings.NewReader(body)),
						Header: http.Header{
							"Content-Type": {"application/json"},
							"Request-Id":   {"req_" + stepID},
						},
					}, nil
				})))
				var payload []byte
				if tc.format == sdktranslator.FormatClaude {
					payload = []byte(fmt.Sprintf(`{"model":"claude-opus-5-6","max_tokens":64,"messages":[{"role":"user","content":"Step %s"}]}`, stepID))
				} else {
					payload = []byte(fmt.Sprintf(`{"model":"claude-opus-5-6","input":"Step %s"}`, stepID))
				}
				req, opts := cliproxysession.Enrich(
					cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: payload},
					cliproxyexecutor.Options{
						SourceFormat:    tc.format,
						OriginalRequest: payload,
						Stream:          true,
						Headers: http.Header{
							"User-Agent":   {"custom-client/1.0"},
							"X-Session-Id": {"chat-blank-json-refusal-" + tc.name},
						},
					},
				)
				res, errStream := client.ExecuteStream(ctx, auth, req, opts)
				if errStream != nil {
					t.Fatalf("%s: ExecuteStream error = %v", stepID, errStream)
				}
				var chunkErr error
				for chunk := range res.Chunks {
					if chunk.Err != nil {
						chunkErr = chunk.Err
					}
				}
				assertClaudeIssue9452StatusCode(t, stepID, chunkErr, wantStatus)
				billing := ojson.GetBytes(sent, "system.0.text").String()
				gotReq := extractClaudeBillingTagValue(billing, "cc_prev_req")
				wantReq := ""
				if wantPrev != "" {
					wantReq = "req_" + wantPrev
				}
				if gotReq != wantReq {
					t.Errorf("%s: cc_prev_req = %q, want %q", stepID, gotReq, wantReq)
				}
				gotMsg := ojson.GetBytes(sent, "diagnostics.previous_message_id")
				if wantPrev == "" {
					if gotMsg.Type != ojson.Null {
						t.Errorf("%s: diagnostics.previous_message_id = %s, want null", stepID, gotMsg.Raw)
					}
				} else if gotMsg.String() != "msg_"+wantPrev {
					t.Errorf("%s: diagnostics.previous_message_id = %q, want %q", stepID, gotMsg.String(), "msg_"+wantPrev)
				}
			}

			refusalWithBlanks := "{\n  \"id\": \"msg_R2\",\n\n  \"type\": \"message\",\n  \"role\": \"assistant\",\n  \"model\": \"claude-opus-5-6\",\n\n  \"content\": [{\"type\": \"text\", \"text\": \"Refused.\"}],\n  \"stop_reason\": \"refusal\",\n  \"stop_details\": {\"type\": \"refusal\"},\n  \"usage\": {\"input_tokens\": 1, \"output_tokens\": 1}\n}\n"
			runTurn("R1", buildClaudeIssue9452SSEResponse("msg_R1", "OK", "end_turn"), 0, "")
			runTurn("R2", refusalWithBlanks, http.StatusBadRequest, "R1")
			runTurn("R3", buildClaudeIssue9452SSEResponse("msg_R3", "Still OK", "end_turn"), 0, "R1")
		})
	}
}
