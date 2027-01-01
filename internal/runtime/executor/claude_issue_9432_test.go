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

func buildClaudeTextSSEResponse(msgID, text string) string {
	half := len(text) / 2
	part1 := text[:half]
	part2 := text[half:]
	return fmt.Sprintf(
		"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":%q,\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-opus-5-6\",\"content\":[],\"usage\":{\"input_tokens\":10,\"output_tokens\":1}}}\n\n"+
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n"+
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":%q}}\n\n"+
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":%q}}\n\n"+
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n"+
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n"+
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
		msgID, part1, part2,
	)
}

func runClaudeIssue9432Step(
	t *testing.T,
	ctx context.Context,
	exec *ClaudeExecutor,
	authID string,
	payload []byte,
	sourceFormat sdktranslator.Format,
	stream bool,
	enrich bool,
) {
	t.Helper()
	auth := directClaudeOAuthAuth()
	auth.ID = authID
	auth.Attributes["base_url"] = "https://api.anthropic.com"

	req := cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: payload}
	opts := cliproxyexecutor.Options{
		SourceFormat:    sourceFormat,
		OriginalRequest: payload,
		Headers:         http.Header{"User-Agent": {"curl/8.7.1"}},
		Stream:          stream,
	}
	if enrich {
		req, opts = cliproxysession.Enrich(req, opts)
	}
	if stream {
		res, errStream := exec.ExecuteStream(ctx, auth, req, opts)
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		if res != nil && res.Chunks != nil {
			for chunk := range res.Chunks {
				if chunk.Err != nil {
					t.Fatalf("ExecuteStream() chunk error = %v", chunk.Err)
				}
			}
		}
		return
	}
	if _, errExec := exec.Execute(ctx, auth, req, opts); errExec != nil {
		t.Fatalf("Execute() error = %v", errExec)
	}
}

func TestClaudeIssue9432_HeaderlessIdenticalOpeningDistinctRepliesDisambiguated(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stream bool
		enrich bool
	}{
		{name: "execute_enriched", stream: false, enrich: true},
		{name: "stream_enriched", stream: true, enrich: true},
		{name: "execute_direct", stream: false, enrich: false},
		{name: "stream_direct", stream: true, enrich: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			helps.ResetClaudeDiagnosticsForTest()
			t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

			type mockReply struct {
				msgID string
				reqID string
				text  string
			}
			replies := []mockReply{
				{msgID: "msg_A1", reqID: "req_A1", text: "Alpha"},
				{msgID: "msg_B1", reqID: "req_B1", text: "Beta"},
				{msgID: "msg_A2", reqID: "req_A2", text: "Alpha is the first letter."},
				{msgID: "msg_B2", reqID: "req_B2", text: "Beta is the second letter."},
				{msgID: "msg_A3", reqID: "req_A3", text: "More about Alpha."},
				{msgID: "msg_B3", reqID: "req_B3", text: "More about Beta."},
				{msgID: "msg_A2_retry", reqID: "req_A2_retry", text: "Alpha retry."},
			}

			var capturedBodies [][]byte
			call := 0
			transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				bodyBytes, errRead := io.ReadAll(req.Body)
				if errRead != nil {
					return nil, errRead
				}
				capturedBodies = append(capturedBodies, bodyBytes)
				reply := replies[call]
				call++
				if tc.stream {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header: http.Header{
							"Content-Type": {"text/event-stream"},
							"request-id":   {reply.reqID},
						},
						Body:    io.NopCloser(strings.NewReader(buildClaudeTextSSEResponse(reply.msgID, reply.text))),
						Request: req,
					}, nil
				}
				respBody := fmt.Sprintf(`{"id":%q,"type":"message","model":"claude-opus-5-6","role":"assistant","content":[{"type":"text","text":%q}],"usage":{"input_tokens":10,"output_tokens":2}}`, reply.msgID, reply.text)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header: http.Header{
						"Content-Type": {"application/json"},
						"request-id":   {reply.reqID},
					},
					Body:    io.NopCloser(strings.NewReader(respBody)),
					Request: req,
				}, nil
			})

			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
			exec := NewClaudeExecutor(&config.Config{})
			authID := "oauth-9432-distinct-" + uuid.NewString()

			reqA1 := []byte(`{"model":"claude-opus-5-6","max_tokens":64,"system":"Be concise.","messages":[{"role":"user","content":"Suggest a name."}]}`)
			reqB1 := []byte(`{"model":"claude-opus-5-6","max_tokens":64,"system":"Be concise.","messages":[{"role":"user","content":"Suggest a name."}]}`)
			reqA2 := []byte(`{"model":"claude-opus-5-6","max_tokens":64,"system":"Be concise.","messages":[{"role":"user","content":"Suggest a name."},{"role":"assistant","content":"Alpha"},{"role":"user","content":"Explain Alpha."}]}`)
			reqB2 := []byte(`{"model":"claude-opus-5-6","max_tokens":64,"system":"Be concise.","messages":[{"role":"user","content":"Suggest a name."},{"role":"assistant","content":"Beta"},{"role":"user","content":"Explain Beta."}]}`)
			reqA3 := []byte(`{"model":"claude-opus-5-6","max_tokens":64,"system":"Be concise.","messages":[{"role":"user","content":"Suggest a name."},{"role":"assistant","content":"Alpha"},{"role":"user","content":"Explain Alpha."},{"role":"assistant","content":[{"type":"text","text":"Alpha is the first letter.","cache_control":{"type":"ephemeral"}}]},{"role":"user","content":"Give an example."}]}`)
			reqB3 := []byte(`{"model":"claude-opus-5-6","max_tokens":64,"system":"Be concise.","messages":[{"role":"user","content":"Suggest a name."},{"role":"assistant","content":"Beta"},{"role":"user","content":"Explain Beta."},{"role":"assistant","content":"Beta is the second letter."},{"role":"user","content":"Give an example."}]}`)

			// Order: A1, B1, A2, B2, A3, B3, A2(replay)
			for _, payload := range [][]byte{reqA1, reqB1, reqA2, reqB2, reqA3, reqB3, reqA2} {
				runClaudeIssue9432Step(t, ctx, exec, authID, payload, sdktranslator.FormatClaude, tc.stream, tc.enrich)
			}

			bA1 := ojson.GetBytes(capturedBodies[0], "system.0.text").String()
			bB1 := ojson.GetBytes(capturedBodies[1], "system.0.text").String()
			bA2 := ojson.GetBytes(capturedBodies[2], "system.0.text").String()
			bB2 := ojson.GetBytes(capturedBodies[3], "system.0.text").String()
			bA3 := ojson.GetBytes(capturedBodies[4], "system.0.text").String()
			bB3 := ojson.GetBytes(capturedBodies[5], "system.0.text").String()

			if extractClaudeBillingTagValue(bA1, "cc_prev_req") != "" || extractClaudeBillingTagValue(bB1, "cc_prev_req") != "" {
				t.Fatalf("turn 1 of A/B must omit cc_prev_req: A1=%q B1=%q", bA1, bB1)
			}
			if got := extractClaudeBillingTagValue(bA2, "cc_prev_req"); got != "req_A1" {
				t.Fatalf("A2 cc_prev_req = %q, want req_A1 (billing=%q)", got, bA2)
			}
			if got := ojson.GetBytes(capturedBodies[2], "diagnostics.previous_message_id").String(); got != "msg_A1" {
				t.Fatalf("A2 diagnostics.previous_message_id = %q, want msg_A1", got)
			}
			if extractClaudeBillingTagValue(bA2, "cc_prompt_index") != "2" || extractClaudeBillingTagValue(bA2, "cc_turn_index") != "2" {
				t.Fatalf("A2 counters unexpected: %q", bA2)
			}
			if got := extractClaudeBillingTagValue(bB2, "cc_prev_req"); got != "req_B1" {
				t.Fatalf("B2 cc_prev_req = %q, want req_B1 (billing=%q)", got, bB2)
			}
			if got := ojson.GetBytes(capturedBodies[3], "diagnostics.previous_message_id").String(); got != "msg_B1" {
				t.Fatalf("B2 diagnostics.previous_message_id = %q, want msg_B1", got)
			}
			if extractClaudeBillingTagValue(bB2, "cc_prompt_index") != "2" || extractClaudeBillingTagValue(bB2, "cc_turn_index") != "2" {
				t.Fatalf("B2 counters unexpected: %q", bB2)
			}
			pidA2 := extractClaudeBillingTagValue(bA2, "cc_prompt_id")
			pidB2 := extractClaudeBillingTagValue(bB2, "cc_prompt_id")
			if pidA2 == "" || pidB2 == "" || pidA2 == pidB2 {
				t.Fatalf("A2/B2 cc_prompt_id must be distinct non-empty UUIDs: A2=%q B2=%q", pidA2, pidB2)
			}
			if got := extractClaudeBillingTagValue(bA3, "cc_prev_req"); got != "req_A2" {
				t.Fatalf("A3 cc_prev_req = %q, want req_A2 (billing=%q)", got, bA3)
			}
			if got := ojson.GetBytes(capturedBodies[4], "diagnostics.previous_message_id").String(); got != "msg_A2" {
				t.Fatalf("A3 diagnostics.previous_message_id = %q, want msg_A2", got)
			}
			if extractClaudeBillingTagValue(bA3, "cc_prompt_index") != "3" || extractClaudeBillingTagValue(bA3, "cc_turn_index") != "3" {
				t.Fatalf("A3 counters unexpected: %q", bA3)
			}
			if got := extractClaudeBillingTagValue(bB3, "cc_prev_req"); got != "req_B2" {
				t.Fatalf("B3 cc_prev_req = %q, want req_B2 (billing=%q)", got, bB3)
			}
			if got := ojson.GetBytes(capturedBodies[5], "diagnostics.previous_message_id").String(); got != "msg_B2" {
				t.Fatalf("B3 diagnostics.previous_message_id = %q, want msg_B2", got)
			}
			if extractClaudeBillingTagValue(bB3, "cc_prompt_index") != "3" || extractClaudeBillingTagValue(bB3, "cc_turn_index") != "3" {
				t.Fatalf("B3 counters unexpected: %q", bB3)
			}
			if !bytes.Equal(capturedBodies[2], capturedBodies[6]) {
				t.Fatalf("replayed A2 after interleaved turns differed:\nA2:     %s\nReplay: %s", capturedBodies[2], capturedBodies[6])
			}
		})
	}
}

func TestClaudeIssue9432_HeaderlessIdenticalOpeningAmbiguousRepliesOmitWrongLinks(t *testing.T) {
	for _, tc := range []struct {
		name      string
		replyText string
		a2Reply   string
		b2Reply   string
		stream    bool
	}{
		{
			name:      "mock_ok_non_matching_replies_execute",
			replyText: "ok",
			a2Reply:   "Alpha reply",
			b2Reply:   "Beta reply",
			stream:    false,
		},
		{
			name:      "identical_replies_execute",
			replyText: "Alpha",
			a2Reply:   "Alpha",
			b2Reply:   "Alpha",
			stream:    false,
		},
		{
			name:      "identical_replies_stream",
			replyText: "Alpha",
			a2Reply:   "Alpha",
			b2Reply:   "Alpha",
			stream:    true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
				msgID := fmt.Sprintf("msg_amb_%d", call)
				reqID := fmt.Sprintf("req_amb_%d", call)
				text := tc.replyText
				if call == 3 {
					text = "Alpha follow-up reply"
				} else if call == 4 {
					text = "Beta follow-up reply"
				}
				if tc.stream {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"text/event-stream"}, "request-id": {reqID}},
						Body:       io.NopCloser(strings.NewReader(buildClaudeTextSSEResponse(msgID, text))),
						Request:    req,
					}, nil
				}
				respBody := fmt.Sprintf(`{"id":%q,"type":"message","model":"claude-opus-5-6","role":"assistant","content":[{"type":"text","text":%q}],"usage":{"input_tokens":10,"output_tokens":2}}`, msgID, text)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}, "request-id": {reqID}},
					Body:       io.NopCloser(strings.NewReader(respBody)),
					Request:    req,
				}, nil
			})

			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
			exec := NewClaudeExecutor(&config.Config{})
			authID := "oauth-9432-ambig-" + uuid.NewString()

			sharedPrompt := strings.Repeat("Shared workspace preamble context block with identical opening instructions. ", 2) + "Task Alpha: inspect parser.go"
			reqA1 := []byte(fmt.Sprintf(`{"model":"claude-opus-5-6","max_tokens":64,"system":"Shared system prompt","messages":[{"role":"user","content":%q}]}`, sharedPrompt))
			reqB1 := reqA1
			reqA2 := []byte(fmt.Sprintf(`{"model":"claude-opus-5-6","max_tokens":64,"system":"Shared system prompt","messages":[{"role":"user","content":%q},{"role":"assistant","content":%q},{"role":"user","content":"Follow-up Alpha"}]}`, sharedPrompt, tc.a2Reply))
			reqB2 := []byte(fmt.Sprintf(`{"model":"claude-opus-5-6","max_tokens":64,"system":"Shared system prompt","messages":[{"role":"user","content":%q},{"role":"assistant","content":%q},{"role":"user","content":"Follow-up Beta"}]}`, sharedPrompt, tc.b2Reply))
			reqA3 := []byte(fmt.Sprintf(`{"model":"claude-opus-5-6","max_tokens":64,"system":"Shared system prompt","messages":[{"role":"user","content":%q},{"role":"assistant","content":%q},{"role":"user","content":"Follow-up Alpha"},{"role":"assistant","content":"Alpha follow-up reply"},{"role":"user","content":"Turn 3 Alpha"}]}`, sharedPrompt, tc.a2Reply))
			reqB3 := []byte(fmt.Sprintf(`{"model":"claude-opus-5-6","max_tokens":64,"system":"Shared system prompt","messages":[{"role":"user","content":%q},{"role":"assistant","content":%q},{"role":"user","content":"Follow-up Beta"},{"role":"assistant","content":"Beta follow-up reply"},{"role":"user","content":"Turn 3 Beta"}]}`, sharedPrompt, tc.b2Reply))

			for _, payload := range [][]byte{reqA1, reqB1, reqA2, reqB2, reqA3, reqB3} {
				runClaudeIssue9432Step(t, ctx, exec, authID, payload, sdktranslator.FormatClaude, tc.stream, true)
			}

			bA1 := ojson.GetBytes(capturedBodies[0], "system.0.text").String()
			bA2 := ojson.GetBytes(capturedBodies[2], "system.0.text").String()
			bB2 := ojson.GetBytes(capturedBodies[3], "system.0.text").String()
			bA3 := ojson.GetBytes(capturedBodies[4], "system.0.text").String()
			bB3 := ojson.GetBytes(capturedBodies[5], "system.0.text").String()

			if got := extractClaudeBillingTagValue(bA2, "cc_prev_req"); got != "" {
				t.Fatalf("ambiguous A2 cc_prev_req = %q, want omitted (billing=%q)", got, bA2)
			}
			if got := ojson.GetBytes(capturedBodies[2], "diagnostics.previous_message_id"); got.Type != ojson.Null {
				t.Fatalf("ambiguous A2 diagnostics.previous_message_id = %s, want null", got.Raw)
			}
			if extractClaudeBillingTagValue(bA2, "cc_prompt_index") != "1" || extractClaudeBillingTagValue(bA2, "cc_turn_index") != "1" {
				t.Fatalf("ambiguous A2 counters unexpected: %q", bA2)
			}
			if got := extractClaudeBillingTagValue(bB2, "cc_prev_req"); got != "" {
				t.Fatalf("ambiguous B2 cc_prev_req = %q, want omitted (must not inherit A2/A1; billing=%q)", got, bB2)
			}
			if got := ojson.GetBytes(capturedBodies[3], "diagnostics.previous_message_id"); got.Type != ojson.Null {
				t.Fatalf("ambiguous B2 diagnostics.previous_message_id = %s, want null", got.Raw)
			}
			if extractClaudeBillingTagValue(bB2, "cc_prompt_index") != "1" || extractClaudeBillingTagValue(bB2, "cc_turn_index") != "1" {
				t.Fatalf("ambiguous B2 counters unexpected: %q", bB2)
			}
			pidA1 := extractClaudeBillingTagValue(bA1, "cc_prompt_id")
			pidA2 := extractClaudeBillingTagValue(bA2, "cc_prompt_id")
			pidB2 := extractClaudeBillingTagValue(bB2, "cc_prompt_id")
			if pidA2 == pidA1 || pidB2 == pidA1 || pidA2 == pidB2 {
				t.Fatalf("ambiguous diverged branches must receive distinct cc_prompt_id: A1=%q A2=%q B2=%q", pidA1, pidA2, pidB2)
			}
			if got := extractClaudeBillingTagValue(bA3, "cc_prev_req"); got != "req_amb_3" {
				t.Fatalf("A3 cc_prev_req = %q, want req_amb_3 (billing=%q)", got, bA3)
			}
			if got := ojson.GetBytes(capturedBodies[4], "diagnostics.previous_message_id").String(); got != "msg_amb_3" {
				t.Fatalf("A3 diagnostics.previous_message_id = %q, want msg_amb_3", got)
			}
			if extractClaudeBillingTagValue(bA3, "cc_prompt_index") != "2" || extractClaudeBillingTagValue(bA3, "cc_turn_index") != "2" {
				t.Fatalf("A3 counters unexpected: %q", bA3)
			}
			if got := extractClaudeBillingTagValue(bB3, "cc_prev_req"); got != "req_amb_4" {
				t.Fatalf("B3 cc_prev_req = %q, want req_amb_4 (billing=%q)", got, bB3)
			}
			if got := ojson.GetBytes(capturedBodies[5], "diagnostics.previous_message_id").String(); got != "msg_amb_4" {
				t.Fatalf("B3 diagnostics.previous_message_id = %q, want msg_amb_4", got)
			}
			if extractClaudeBillingTagValue(bB3, "cc_prompt_index") != "2" || extractClaudeBillingTagValue(bB3, "cc_turn_index") != "2" {
				t.Fatalf("B3 counters unexpected: %q", bB3)
			}
		})
	}
}

func TestClaudeIssue9432_HeaderlessDivergedBranchAfterSingleTurn1(t *testing.T) {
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
		respBody := fmt.Sprintf(`{"id":"msg_br_%d","type":"message","model":"claude-opus-5-6","role":"assistant","content":[{"type":"text","text":"Reply %d"}],"usage":{"input_tokens":10,"output_tokens":2}}`, call, call)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}, "request-id": {fmt.Sprintf("req_br_%d", call)}},
			Body:       io.NopCloser(strings.NewReader(respBody)),
			Request:    req,
		}, nil
	})

	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	exec := NewClaudeExecutor(&config.Config{})
	authID := "oauth-9432-branch-" + uuid.NewString()

	turn1 := []byte(`{"model":"claude-opus-5-6","max_tokens":64,"system":"Be concise.","messages":[{"role":"user","content":"Start."}]}`)
	branchA2 := []byte(`{"model":"claude-opus-5-6","max_tokens":64,"system":"Be concise.","messages":[{"role":"user","content":"Start."},{"role":"assistant","content":"Reply 1"},{"role":"user","content":"Go left."}]}`)
	branchB2 := []byte(`{"model":"claude-opus-5-6","max_tokens":64,"system":"Be concise.","messages":[{"role":"user","content":"Start."},{"role":"assistant","content":"Reply 1"},{"role":"user","content":"Go right."}]}`)
	branchA3 := []byte(`{"model":"claude-opus-5-6","max_tokens":64,"system":"Be concise.","messages":[{"role":"user","content":"Start."},{"role":"assistant","content":"Reply 1"},{"role":"user","content":"Go left."},{"role":"assistant","content":"Reply 2"},{"role":"user","content":"Further left."}]}`)
	branchB3 := []byte(`{"model":"claude-opus-5-6","max_tokens":64,"system":"Be concise.","messages":[{"role":"user","content":"Start."},{"role":"assistant","content":"Reply 1"},{"role":"user","content":"Go right."},{"role":"assistant","content":"Reply 3"},{"role":"user","content":"Further right."}]}`)

	for _, payload := range [][]byte{turn1, branchA2, branchB2, branchA3, branchB3} {
		runClaudeIssue9432Step(t, ctx, exec, authID, payload, sdktranslator.FormatClaude, false, true)
	}

	for _, idx := range []int{1, 2} {
		b := ojson.GetBytes(capturedBodies[idx], "system.0.text").String()
		if got := extractClaudeBillingTagValue(b, "cc_prev_req"); got != "req_br_1" {
			t.Fatalf("call %d cc_prev_req = %q, want req_br_1 (billing=%q)", idx+1, got, b)
		}
		if got := ojson.GetBytes(capturedBodies[idx], "diagnostics.previous_message_id").String(); got != "msg_br_1" {
			t.Fatalf("call %d diagnostics.previous_message_id = %q, want msg_br_1", idx+1, got)
		}
		if extractClaudeBillingTagValue(b, "cc_prompt_index") != "2" || extractClaudeBillingTagValue(b, "cc_turn_index") != "2" {
			t.Fatalf("call %d counters unexpected: %q", idx+1, b)
		}
	}
	bA3 := ojson.GetBytes(capturedBodies[3], "system.0.text").String()
	bB3 := ojson.GetBytes(capturedBodies[4], "system.0.text").String()
	if got := extractClaudeBillingTagValue(bA3, "cc_prev_req"); got != "req_br_2" {
		t.Fatalf("branchA3 cc_prev_req = %q, want req_br_2 (billing=%q)", got, bA3)
	}
	if got := ojson.GetBytes(capturedBodies[3], "diagnostics.previous_message_id").String(); got != "msg_br_2" {
		t.Fatalf("branchA3 diagnostics.previous_message_id = %q, want msg_br_2", got)
	}
	if extractClaudeBillingTagValue(bA3, "cc_prompt_index") != "3" || extractClaudeBillingTagValue(bA3, "cc_turn_index") != "3" {
		t.Fatalf("branchA3 counters unexpected: %q", bA3)
	}
	if got := extractClaudeBillingTagValue(bB3, "cc_prev_req"); got != "req_br_3" {
		t.Fatalf("branchB3 cc_prev_req = %q, want req_br_3 (billing=%q)", got, bB3)
	}
	if got := ojson.GetBytes(capturedBodies[4], "diagnostics.previous_message_id").String(); got != "msg_br_3" {
		t.Fatalf("branchB3 diagnostics.previous_message_id = %q, want msg_br_3", got)
	}
	if extractClaudeBillingTagValue(bB3, "cc_prompt_index") != "3" || extractClaudeBillingTagValue(bB3, "cc_turn_index") != "3" {
		t.Fatalf("branchB3 counters unexpected: %q", bB3)
	}
}

func TestClaudeIssue9432_HeaderlessIdenticalOpeningToolUseAndThinkingDisambiguation(t *testing.T) {
	for _, stream := range []bool{false, true} {
		name := "execute"
		if stream {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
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
				aliasedName := ojson.GetBytes(bodyBytes, "tools.0.name").String()
				if aliasedName == "" {
					aliasedName = "lookup_city"
				}
				msgID := fmt.Sprintf("msg_tool_%d", call)
				reqID := fmt.Sprintf("req_tool_%d", call)
				toolID := fmt.Sprintf("toolu_%d", call)
				city := "Paris"
				if call == 2 {
					city = "Tokyo"
				}
				if stream {
					var sse string
					if call <= 2 {
						sse = fmt.Sprintf(
							"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":%q,\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-opus-5-6\",\"content\":[],\"usage\":{\"input_tokens\":10,\"output_tokens\":1}}}\n\n"+
								"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\"}}\n\n"+
								"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"checking city\"}}\n\n"+
								"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n"+
								"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":%q,\"name\":%q,\"input\":{}}}\n\n"+
								"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"unit\\\":\\\"c\\\",\\\"city\\\":\\\"%s\\\"}\"}}\n\n"+
								"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":1}\n\n"+
								"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":2}}\n\n"+
								"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
							msgID, toolID, aliasedName, city,
						)
					} else {
						sse = buildClaudeTextSSEResponse(msgID, "Done "+city)
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"text/event-stream"}, "request-id": {reqID}},
						Body:       io.NopCloser(strings.NewReader(sse)),
						Request:    req,
					}, nil
				}
				var respBody string
				if call <= 2 {
					respBody = fmt.Sprintf(`{"id":%q,"type":"message","model":"claude-opus-5-6","role":"assistant","content":[{"type":"thinking","thinking":"checking city","signature":"sig1"},{"type":"tool_use","id":%q,"name":%q,"input":{"unit":"c","city":%q}}],"usage":{"input_tokens":10,"output_tokens":2}}`, msgID, toolID, aliasedName, city)
				} else {
					respBody = fmt.Sprintf(`{"id":%q,"type":"message","model":"claude-opus-5-6","role":"assistant","content":[{"type":"text","text":"Done"}],"usage":{"input_tokens":10,"output_tokens":2}}`, msgID)
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}, "request-id": {reqID}},
					Body:       io.NopCloser(strings.NewReader(respBody)),
					Request:    req,
				}, nil
			})

			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
			exec := NewClaudeExecutor(&config.Config{})
			authID := "oauth-9432-tool-" + uuid.NewString()

			toolsJSON := `[{"name":"lookup_city","description":"Look up city weather","input_schema":{"type":"object","properties":{"city":{"type":"string"},"unit":{"type":"string"}}}}]`
			turn1 := []byte(fmt.Sprintf(`{"model":"claude-opus-5-6","max_tokens":64,"tools":%s,"messages":[{"role":"user","content":"Check weather."}]}`, toolsJSON))
			toolResA := []byte(fmt.Sprintf(`{"model":"claude-opus-5-6","max_tokens":64,"tools":%s,"messages":[{"role":"user","content":"Check weather."},{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"lookup_city","input":{"city":"Paris","unit":"c"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"20C"}]}]}`, toolsJSON))
			toolResB := []byte(fmt.Sprintf(`{"model":"claude-opus-5-6","max_tokens":64,"tools":%s,"messages":[{"role":"user","content":"Check weather."},{"role":"assistant","content":[{"type":"tool_use","id":"toolu_2","name":"lookup_city","input":{"city":"Tokyo","unit":"c"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_2","content":"25C"}]}]}`, toolsJSON))

			for _, payload := range [][]byte{turn1, turn1, toolResA, toolResB} {
				runClaudeIssue9432Step(t, ctx, exec, authID, payload, sdktranslator.FormatClaude, stream, true)
			}

			bA1 := ojson.GetBytes(capturedBodies[0], "system.0.text").String()
			bA2 := ojson.GetBytes(capturedBodies[2], "system.0.text").String()
			bB2 := ojson.GetBytes(capturedBodies[3], "system.0.text").String()
			pid1 := extractClaudeBillingTagValue(bA1, "cc_prompt_id")

			if got := extractClaudeBillingTagValue(bA2, "cc_prev_req"); got != "req_tool_1" {
				t.Fatalf("toolResA cc_prev_req = %q, want req_tool_1 (billing=%q)", got, bA2)
			}
			if got := ojson.GetBytes(capturedBodies[2], "diagnostics.previous_message_id").String(); got != "msg_tool_1" {
				t.Fatalf("toolResA diagnostics.previous_message_id = %q, want msg_tool_1", got)
			}
			if extractClaudeBillingTagValue(bA2, "cc_prompt_id") != pid1 ||
				extractClaudeBillingTagValue(bA2, "cc_prompt_index") != "1" ||
				extractClaudeBillingTagValue(bA2, "cc_turn_index") != "1" {
				t.Fatalf("toolResA prompt/counters unexpected: %q", bA2)
			}
			if got := extractClaudeBillingTagValue(bB2, "cc_prev_req"); got != "req_tool_2" {
				t.Fatalf("toolResB cc_prev_req = %q, want req_tool_2 (billing=%q)", got, bB2)
			}
			if got := ojson.GetBytes(capturedBodies[3], "diagnostics.previous_message_id").String(); got != "msg_tool_2" {
				t.Fatalf("toolResB diagnostics.previous_message_id = %q, want msg_tool_2", got)
			}
			if extractClaudeBillingTagValue(bB2, "cc_prompt_id") != pid1 ||
				extractClaudeBillingTagValue(bB2, "cc_prompt_index") != "1" ||
				extractClaudeBillingTagValue(bB2, "cc_turn_index") != "1" {
				t.Fatalf("toolResB prompt/counters unexpected: %q", bB2)
			}
		})
	}
}

func TestClaudeIssue9432_HeaderlessTranslatedOpenAIExecuteAndStream(t *testing.T) {
	for _, stream := range []bool{false, true} {
		name := "openai_execute_upstream_stream"
		if stream {
			name = "openai_stream_translated"
		}
		t.Run(name, func(t *testing.T) {
			helps.ResetClaudeDiagnosticsForTest()
			t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

			replies := []struct {
				msgID string
				reqID string
				text  string
			}{
				{msgID: "msg_oa_A1", reqID: "req_oa_A1", text: "Alpha"},
				{msgID: "msg_oa_B1", reqID: "req_oa_B1", text: "Beta"},
				{msgID: "msg_oa_A2", reqID: "req_oa_A2", text: "Alpha details"},
				{msgID: "msg_oa_B2", reqID: "req_oa_B2", text: "Beta details"},
			}
			var capturedBodies [][]byte
			call := 0
			transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				bodyBytes, errRead := io.ReadAll(req.Body)
				if errRead != nil {
					return nil, errRead
				}
				capturedBodies = append(capturedBodies, bodyBytes)
				reply := replies[call]
				call++
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"text/event-stream"}, "request-id": {reply.reqID}},
					Body:       io.NopCloser(strings.NewReader(buildClaudeTextSSEResponse(reply.msgID, reply.text))),
					Request:    req,
				}, nil
			})

			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
			exec := NewClaudeExecutor(&config.Config{})
			authID := "oauth-9432-openai-" + uuid.NewString()

			req1 := []byte(`{"model":"claude-opus-5-6","messages":[{"role":"system","content":"Be concise."},{"role":"user","content":"Suggest a name."}]}`)
			reqA2 := []byte(`{"model":"claude-opus-5-6","messages":[{"role":"system","content":"Be concise."},{"role":"user","content":"Suggest a name."},{"role":"assistant","content":"Alpha"},{"role":"user","content":"Explain Alpha."}]}`)
			reqB2 := []byte(`{"model":"claude-opus-5-6","messages":[{"role":"system","content":"Be concise."},{"role":"user","content":"Suggest a name."},{"role":"assistant","content":"Beta"},{"role":"user","content":"Explain Beta."}]}`)

			for _, payload := range [][]byte{req1, req1, reqA2, reqB2} {
				runClaudeIssue9432Step(t, ctx, exec, authID, payload, sdktranslator.FormatOpenAI, stream, true)
			}

			bA2 := ojson.GetBytes(capturedBodies[2], "system.0.text").String()
			bB2 := ojson.GetBytes(capturedBodies[3], "system.0.text").String()
			if got := extractClaudeBillingTagValue(bA2, "cc_prev_req"); got != "req_oa_A1" {
				t.Fatalf("OpenAI A2 cc_prev_req = %q, want req_oa_A1 (billing=%q)", got, bA2)
			}
			if got := ojson.GetBytes(capturedBodies[2], "diagnostics.previous_message_id").String(); got != "msg_oa_A1" {
				t.Fatalf("OpenAI A2 diagnostics.previous_message_id = %q, want msg_oa_A1", got)
			}
			if got := extractClaudeBillingTagValue(bB2, "cc_prev_req"); got != "req_oa_B1" {
				t.Fatalf("OpenAI B2 cc_prev_req = %q, want req_oa_B1 (billing=%q)", got, bB2)
			}
			if got := ojson.GetBytes(capturedBodies[3], "diagnostics.previous_message_id").String(); got != "msg_oa_B1" {
				t.Fatalf("OpenAI B2 diagnostics.previous_message_id = %q, want msg_oa_B1", got)
			}
		})
	}
}

func TestClaudeIssue9432_ResolveContinuityTagsBytesDocParityAndPayloadBarrier(t *testing.T) {
	t.Run("bytes_doc_parity_headerless_lineage", func(t *testing.T) {
		helps.ResetClaudeDiagnosticsForTest()
		t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

		authBytes := directClaudeOAuthAuth()
		authBytes.ID = "oauth-9432-bytes-" + uuid.NewString()
		authDoc := directClaudeOAuthAuth()
		authDoc.ID = "oauth-9432-doc-" + uuid.NewString()
		headers := http.Header{"User-Agent": {"curl/8.7.1"}}

		turn1 := []byte(`{"model":"claude-opus-5-6","system":"Be concise.","messages":[{"role":"user","content":"Suggest a name."}]}`)
		turnA2 := []byte(`{"model":"claude-opus-5-6","system":"Be concise.","messages":[{"role":"user","content":"Suggest a name."},{"role":"assistant","content":"Alpha"},{"role":"user","content":"Explain Alpha."}]}`)
		turnB2 := []byte(`{"model":"claude-opus-5-6","system":"Be concise.","messages":[{"role":"user","content":"Suggest a name."},{"role":"assistant","content":"Beta"},{"role":"user","content":"Explain Beta."}]}`)

		commitPair := func(cCtx helps.ClaudeContinuityContext, msgID, reqID, respText string) {
			respHash := helps.ClaudeContinuityAssistantContentHash(ojson.Parse(fmt.Sprintf("%q", respText)), nil)
			helps.CommitClaudeContinuityWithRequest(helps.ClaudeContinuityCommitOptions{
				Key:                   cCtx.Key,
				Sequence:              cCtx.Sequence,
				MessageID:             msgID,
				RequestID:             reqID,
				PromptID:              cCtx.PromptID,
				PromptIndex:           cCtx.PromptIndex,
				TurnIndex:             cCtx.TurnIndex,
				CommitCounters:        true,
				CommitMessageID:       true,
				RequestHash:           cCtx.RequestHash,
				ResponseContentHash:   respHash,
				MatchHistoryLineage:   cCtx.MatchHistoryLineage,
				SentPreviousMessageID: cCtx.PreviousMessageID,
				SentPreviousRequestID: cCtx.PreviousRequestID,
				IsReplay:              cCtx.IsReplay,
				ReplayBaseSequence:    cCtx.ReplayBaseSequence,
			})
		}

		_, _, ctxBytesA1, _ := resolveClaudeContinuityTags(context.Background(), nil, authBytes, headers, turn1, false, "", "")
		_, _, ctxDocA1, _ := resolveClaudeContinuityTagsDoc(context.Background(), nil, authDoc, headers, ojson.NewDoc(turn1), false, "", "")
		commitPair(ctxBytesA1, "msg_A1", "req_A1", "Alpha")
		commitPair(ctxDocA1, "msg_A1", "req_A1", "Alpha")

		_, _, ctxBytesB1, _ := resolveClaudeContinuityTags(context.Background(), nil, authBytes, headers, turn1, false, "", "")
		_, _, ctxDocB1, _ := resolveClaudeContinuityTagsDoc(context.Background(), nil, authDoc, headers, ojson.NewDoc(turn1), false, "", "")
		commitPair(ctxBytesB1, "msg_B1", "req_B1", "Beta")
		commitPair(ctxDocB1, "msg_B1", "req_B1", "Beta")

		prevBytesA2, _, ctxBytesA2, _ := resolveClaudeContinuityTags(context.Background(), nil, authBytes, headers, turnA2, false, "", "")
		prevDocA2, _, ctxDocA2, _ := resolveClaudeContinuityTagsDoc(context.Background(), nil, authDoc, headers, ojson.NewDoc(turnA2), false, "", "")
		if prevBytesA2 != "req_A1" || prevDocA2 != "req_A1" || ctxBytesA2.PreviousMessageID != "msg_A1" || ctxDocA2.PreviousMessageID != "msg_A1" {
			t.Fatalf("A2 bytes/doc mismatch: bytes=(%q,%q) doc=(%q,%q)", prevBytesA2, ctxBytesA2.PreviousMessageID, prevDocA2, ctxDocA2.PreviousMessageID)
		}
		commitPair(ctxBytesA2, "msg_A2", "req_A2", "Alpha detail")
		commitPair(ctxDocA2, "msg_A2", "req_A2", "Alpha detail")

		prevBytesB2, _, ctxBytesB2, _ := resolveClaudeContinuityTags(context.Background(), nil, authBytes, headers, turnB2, false, "", "")
		prevDocB2, _, ctxDocB2, _ := resolveClaudeContinuityTagsDoc(context.Background(), nil, authDoc, headers, ojson.NewDoc(turnB2), false, "", "")
		if prevBytesB2 != "req_B1" || prevDocB2 != "req_B1" || ctxBytesB2.PreviousMessageID != "msg_B1" || ctxDocB2.PreviousMessageID != "msg_B1" ||
			ctxBytesB2.PromptIndex != 2 || ctxDocB2.PromptIndex != 2 {
			t.Fatalf("B2 bytes/doc mismatch: bytes=(%q,%q,%d/%d) doc=(%q,%q,%d/%d)", prevBytesB2, ctxBytesB2.PreviousMessageID, ctxBytesB2.PromptIndex, ctxBytesB2.TurnIndex, prevDocB2, ctxDocB2.PreviousMessageID, ctxDocB2.PromptIndex, ctxDocB2.TurnIndex)
		}
	})

	t.Run("payload_filter_final_barrier_preserved", func(t *testing.T) {
		helps.ResetClaudeDiagnosticsForTest()
		t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

		replies := []struct {
			msgID string
			reqID string
			text  string
		}{
			{msgID: "msg_pf_A1", reqID: "req_pf_A1", text: "Alpha"},
			{msgID: "msg_pf_B1", reqID: "req_pf_B1", text: "Beta"},
			{msgID: "msg_pf_A2", reqID: "req_pf_A2", text: "Alpha info"},
			{msgID: "msg_pf_B2", reqID: "req_pf_B2", text: "Beta info"},
		}
		var capturedBodies [][]byte
		call := 0
		transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			bodyBytes, errRead := io.ReadAll(req.Body)
			if errRead != nil {
				return nil, errRead
			}
			capturedBodies = append(capturedBodies, bodyBytes)
			reply := replies[call]
			call++
			respBody := fmt.Sprintf(`{"id":%q,"type":"message","model":"claude-opus-5-6","role":"assistant","content":[{"type":"text","text":%q}],"usage":{"input_tokens":10,"output_tokens":2}}`, reply.msgID, reply.text)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}, "request-id": {reply.reqID}},
				Body:       io.NopCloser(strings.NewReader(respBody)),
				Request:    req,
			}, nil
		})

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
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
		exec := NewClaudeExecutor(cfg)
		authID := "oauth-9432-barrier-" + uuid.NewString()

		turn1 := []byte(`{"model":"claude-opus-5-6","max_tokens":64,"system":"Be concise.","messages":[{"role":"user","content":"Suggest a name."}]}`)
		turnA2 := []byte(`{"model":"claude-opus-5-6","max_tokens":64,"system":"Be concise.","messages":[{"role":"user","content":"Suggest a name."},{"role":"assistant","content":"Alpha"},{"role":"user","content":"Explain Alpha."}]}`)
		turnB2 := []byte(`{"model":"claude-opus-5-6","max_tokens":64,"system":"Be concise.","messages":[{"role":"user","content":"Suggest a name."},{"role":"assistant","content":"Beta"},{"role":"user","content":"Explain Beta."}]}`)

		for _, payload := range [][]byte{turn1, turn1, turnA2, turnB2} {
			runClaudeIssue9432Step(t, ctx, exec, authID, payload, sdktranslator.FormatClaude, false, true)
		}

		for i, body := range capturedBodies {
			if ojson.GetBytes(body, "diagnostics").Exists() {
				t.Fatalf("call %d diagnostics survived payload filter rule: %s", i+1, body)
			}
		}
		bA2 := ojson.GetBytes(capturedBodies[2], "system.0.text").String()
		bB2 := ojson.GetBytes(capturedBodies[3], "system.0.text").String()
		if got := extractClaudeBillingTagValue(bA2, "cc_prev_req"); got != "req_pf_A1" {
			t.Fatalf("filtered A2 cc_prev_req = %q, want req_pf_A1 (billing=%q)", got, bA2)
		}
		if got := extractClaudeBillingTagValue(bB2, "cc_prev_req"); got != "req_pf_B1" {
			t.Fatalf("filtered B2 cc_prev_req = %q, want req_pf_B1 (billing=%q)", got, bB2)
		}
	})
}

func TestClaudeIssue9432_HeaderlessSingleRemainingResponseMismatchNotInherited(t *testing.T) {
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
		reply := "Beta"
		if call == 2 {
			reply = "Alpha follow-up"
		}
		respBody := fmt.Sprintf(`{"id":"msg_single_%d","type":"message","model":"claude-opus-5-6","role":"assistant","content":[{"type":"text","text":%q}],"usage":{"input_tokens":10,"output_tokens":2}}`, call, reply)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header: http.Header{
				"Content-Type": {"application/json"},
				"request-id":   {fmt.Sprintf("req_single_%d", call)},
			},
			Body:    io.NopCloser(strings.NewReader(respBody)),
			Request: req,
		}, nil
	})

	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	exec := NewClaudeExecutor(&config.Config{})
	authID := "oauth-9432-single-mismatch-" + uuid.NewString()

	// Only B1 ("Beta") is in cache (simulating A1 having expired or run elsewhere).
	payloadB1 := []byte(`{"model":"claude-opus-5-6","max_tokens":64,"system":"Shared sys","messages":[{"role":"user","content":"Hello"}]}`)
	payloadA2 := []byte(`{"model":"claude-opus-5-6","max_tokens":64,"system":"Shared sys","messages":[{"role":"user","content":"Hello"},{"role":"assistant","content":"Alpha"},{"role":"user","content":"Explain Alpha."}]}`)

	runClaudeIssue9432Step(t, ctx, exec, authID, payloadB1, sdktranslator.FormatClaude, false, true)
	runClaudeIssue9432Step(t, ctx, exec, authID, payloadA2, sdktranslator.FormatClaude, false, true)

	bB1 := ojson.GetBytes(capturedBodies[0], "system.0.text").String()
	bA2 := ojson.GetBytes(capturedBodies[1], "system.0.text").String()
	if got := extractClaudeBillingTagValue(bA2, "cc_prev_req"); got != "" {
		t.Fatalf("A2 with mismatched assistant content must not inherit B1 req_single_1: got cc_prev_req=%q (%q)", got, bA2)
	}
	if got := ojson.GetBytes(capturedBodies[1], "diagnostics.previous_message_id").String(); got != "" {
		t.Fatalf("A2 with mismatched assistant content must not inherit B1 msg_single_1: got %q", got)
	}
	if extractClaudeBillingTagValue(bA2, "cc_prompt_index") != "1" || extractClaudeBillingTagValue(bA2, "cc_turn_index") != "1" {
		t.Fatalf("A2 mismatched parent expected reset to 1/1, got %q", bA2)
	}
	if extractClaudeBillingTagValue(bA2, "cc_prompt_id") == extractClaudeBillingTagValue(bB1, "cc_prompt_id") {
		t.Fatalf("A2 mismatched parent must not reuse B1 cc_prompt_id: B1=%q A2=%q", bB1, bA2)
	}
}

func TestClaudeIssue9432_HeaderlessStreamingCommitsBeforeTerminalEvent(t *testing.T) {
	for _, tc := range []struct {
		name            string
		format          sdktranslator.Format
		threadCreate    bool
		terminalSnippet string
	}{
		{
			name:            "native Claude SSE",
			format:          sdktranslator.FormatClaude,
			terminalSnippet: "stop_reason",
		},
		{
			name:            "translated OpenAI SSE",
			format:          sdktranslator.FormatOpenAI,
			terminalSnippet: "finish_reason",
		},
		{
			name:            "headerless thread.create SSE",
			format:          sdktranslator.FormatClaude,
			threadCreate:    true,
			terminalSnippet: "stop_reason",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
				msgID := fmt.Sprintf("msg_term_%d", call)
				reqID := fmt.Sprintf("req_term_%d", call)
				reply := "Beta"
				if call == 2 {
					reply = "Alpha"
				} else if call == 3 {
					reply = "Alpha details"
				}
				if call == 1 || call == 3 {
					respBody := fmt.Sprintf(`{"id":"%s","type":"message","model":"claude-opus-5-6","role":"assistant","content":[{"type":"text","text":%q}],"usage":{"input_tokens":10,"output_tokens":2}}`, msgID, reply)
					return &http.Response{
						StatusCode: http.StatusOK,
						Header: http.Header{
							"Content-Type": {"application/json"},
							"request-id":   {reqID},
						},
						Body:    io.NopCloser(strings.NewReader(respBody)),
						Request: req,
					}, nil
				}
				sse := fmt.Sprintf(
					"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"%s\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-opus-5-6\",\"content\":[],\"usage\":{\"input_tokens\":10,\"output_tokens\":1}}}\n\n"+
						"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n"+
						"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":%q}}\n\n"+
						"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n"+
						"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n"+
						"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
					msgID, reply,
				)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header: http.Header{
						"Content-Type": {"text/event-stream"},
						"request-id":   {reqID},
					},
					Body:    io.NopCloser(strings.NewReader(sse)),
					Request: req,
				}, nil
			})

			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
			exec := NewClaudeExecutor(&config.Config{})
			auth := directClaudeOAuthAuth()
			auth.ID = "oauth-9432-stream-commit-" + uuid.NewString()
			auth.Attributes["base_url"] = "https://api.anthropic.com"

			// 1. Conv B turn 1 commits "Beta" (msg_term_1 / req_term_1) on shared opening "Hello".
			payloadB1 := []byte(`{"model":"claude-opus-5-6","max_tokens":64,"system":"Shared sys","messages":[{"role":"user","content":"Hello"}]}`)
			if _, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: payloadB1}, cliproxyexecutor.Options{
				SourceFormat: sdktranslator.FormatClaude,
				Headers:      http.Header{"User-Agent": {"curl/8.7.1"}},
			}); errExec != nil {
				t.Fatalf("B1 Execute error = %v", errExec)
			}

			// 2. Conv A turn 1 streams "Alpha" (msg_term_2 / req_term_2) on identical opening "Hello".
			var streamPayload []byte
			switch {
			case tc.threadCreate:
				streamPayload = []byte(`{"model":"claude-opus-5-6","max_tokens":64,"stream":true,"thread":{"type":"create"},"system":"Shared sys","messages":[{"role":"user","content":"Hello"}]}`)
			case tc.format == sdktranslator.FormatClaude:
				streamPayload = []byte(`{"model":"claude-opus-5-6","max_tokens":64,"stream":true,"system":"Shared sys","messages":[{"role":"user","content":"Hello"}]}`)
			default:
				streamPayload = []byte(`{"model":"claude-opus-5-6","max_tokens":64,"stream":true,"messages":[{"role":"system","content":"Shared sys"},{"role":"user","content":"Hello"}]}`)
			}
			streamRes, errStream := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: streamPayload}, cliproxyexecutor.Options{
				SourceFormat:    tc.format,
				OriginalRequest: streamPayload,
				Headers:         http.Header{"User-Agent": {"curl/8.7.1"}},
				Stream:          true,
			})
			if errStream != nil {
				t.Fatalf("A1 ExecuteStream error = %v", errStream)
			}

			// 3. Fire Conv A turn 2 IMMEDIATELY upon receiving the first terminal chunk,
			// BEFORE reading the remaining stream chunks or waiting for channel close.
			triggeredA2 := false
			payloadA2 := []byte(`{"model":"claude-opus-5-6","max_tokens":64,"system":"Shared sys","messages":[{"role":"user","content":"Hello"},{"role":"assistant","content":"Alpha"},{"role":"user","content":"Explain Alpha."}]}`)
			for chunk := range streamRes.Chunks {
				if chunk.Err != nil {
					t.Fatalf("A1 stream chunk error = %v", chunk.Err)
				}
				if !triggeredA2 && strings.Contains(string(chunk.Payload), tc.terminalSnippet) {
					if tc.format == sdktranslator.FormatOpenAI && ojson.GetBytes(chunk.Payload, "choices.0.finish_reason").String() == "" {
						continue
					}
					triggeredA2 = true
					if _, errA2 := exec.Execute(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: payloadA2}, cliproxyexecutor.Options{
						SourceFormat: sdktranslator.FormatClaude,
						Headers:      http.Header{"User-Agent": {"curl/8.7.1"}},
					}); errA2 != nil {
						t.Fatalf("A2 Execute error = %v", errA2)
					}
				}
			}
			if !triggeredA2 {
				t.Fatalf("never observed terminal chunk containing %q", tc.terminalSnippet)
			}

			bA2 := ojson.GetBytes(capturedBodies[2], "system.0.text").String()
			if got := extractClaudeBillingTagValue(bA2, "cc_prev_req"); got != "req_term_2" {
				t.Fatalf("A2 triggered on terminal chunk expected cc_prev_req=req_term_2, got %q (%q)", got, bA2)
			}
			if got := ojson.GetBytes(capturedBodies[2], "diagnostics.previous_message_id").String(); got != "msg_term_2" {
				t.Fatalf("A2 triggered on terminal chunk expected previous_message_id=msg_term_2, got %q", got)
			}
			if extractClaudeBillingTagValue(bA2, "cc_prompt_index") != "2" || extractClaudeBillingTagValue(bA2, "cc_turn_index") != "2" {
				t.Fatalf("A2 expected 2/2, got %q", bA2)
			}
		})
	}
}

func TestClaudeIssue9432_HeaderlessStreamingOverBudgetToolInputAbandonsSafely(t *testing.T) {
	helps.ResetClaudeDiagnosticsForTest()
	t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

	var capturedBodies [][]byte
	call := 0
	chunk := strings.Repeat("x", 256*1024)
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		body, errRead := io.ReadAll(req.Body)
		if errRead != nil {
			return nil, errRead
		}
		capturedBodies = append(capturedBodies, body)
		call++
		if call == 1 {
			var sse strings.Builder
			sse.WriteString("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_big_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-opus-5-6\",\"content\":[],\"usage\":{\"input_tokens\":10,\"output_tokens\":1}}}\n\n")
			sse.WriteString("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_big\",\"name\":\"Write\",\"input\":{}}}\n\n")
			sse.WriteString("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"data\\\":\\\"\"}}\n\n")
			for i := 0; i < 34; i++ {
				sse.WriteString(fmt.Sprintf("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":%q}}\n\n", chunk))
			}
			sse.WriteString("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"\\\"}\"}}\n\n")
			sse.WriteString("event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			sse.WriteString("event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":2}}\n\n")
			sse.WriteString("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/event-stream"}, "request-id": {"req_big_1"}},
				Body:       io.NopCloser(strings.NewReader(sse.String())),
				Request:    req,
			}, nil
		}
		respBody := `{"id":"msg_big_2","type":"message","model":"claude-opus-5-6","role":"assistant","content":[{"type":"text","text":"done"}],"usage":{"input_tokens":10,"output_tokens":2}}`
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}, "request-id": {"req_big_2"}},
			Body:       io.NopCloser(strings.NewReader(respBody)),
			Request:    req,
		}, nil
	})

	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	exec := NewClaudeExecutor(&config.Config{})
	authID := "oauth-9432-overbudget-" + uuid.NewString()

	turn1 := []byte(`{"model":"claude-opus-5-6","max_tokens":64,"stream":true,"system":"Shared sys","messages":[{"role":"user","content":"Generate large file."}]}`)
	turn2 := []byte(`{"model":"claude-opus-5-6","max_tokens":64,"system":"Shared sys","messages":[{"role":"user","content":"Generate large file."},{"role":"assistant","content":[{"type":"tool_use","id":"toolu_big","name":"Write","input":{"data":"truncated"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_big","content":"ok"}]}]}`)

	// Stream >8 MiB tool payload: forwarding must succeed cleanly without error.
	runClaudeIssue9432Step(t, ctx, exec, authID, turn1, sdktranslator.FormatClaude, true, true)
	// Follow-up turn must conservatively omit parent link because Turn 1 hash was abandoned.
	runClaudeIssue9432Step(t, ctx, exec, authID, turn2, sdktranslator.FormatClaude, false, true)

	b2 := ojson.GetBytes(capturedBodies[1], "system.0.text").String()
	if got := extractClaudeBillingTagValue(b2, "cc_prev_req"); got != "" {
		t.Fatalf("over-budget abandoned Turn 1 must not unsafely link Turn 2: cc_prev_req=%q (%q)", got, b2)
	}
	if got := ojson.GetBytes(capturedBodies[1], "diagnostics.previous_message_id").String(); got != "" {
		t.Fatalf("over-budget abandoned Turn 1 must omit previous_message_id, got %q", got)
	}
}
