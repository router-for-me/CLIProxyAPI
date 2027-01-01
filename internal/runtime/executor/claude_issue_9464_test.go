package executor

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	cliproxyusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func parseOpenAIChatStreamEcho(t *testing.T, sse []byte) string {
	t.Helper()
	var content strings.Builder
	type streamedCall struct {
		id   string
		name string
		args strings.Builder
	}
	calls := make(map[int]*streamedCall)
	for _, line := range strings.Split(string(sse), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line == "[DONE]" {
			continue
		}
		data := line
		if strings.HasPrefix(data, "data:") {
			data = strings.TrimSpace(strings.TrimPrefix(data, "data:"))
		}
		if data == "" || data == "[DONE]" || !strings.HasPrefix(data, "{") {
			continue
		}
		delta := ojson.Get(data, "choices.0.delta")
		if !delta.Exists() {
			continue
		}
		if text := delta.Get("content"); text.Exists() && text.Type == ojson.String {
			content.WriteString(text.String())
		}
		if tcs := delta.Get("tool_calls"); tcs.IsArray() {
			tcs.ForEach(func(_, tc ojson.Result) bool {
				idx := int(tc.Get("index").Int())
				entry := calls[idx]
				if entry == nil {
					entry = &streamedCall{}
					calls[idx] = entry
				}
				if id := tc.Get("id").String(); id != "" {
					entry.id = id
				}
				if name := tc.Get("function.name").String(); name != "" {
					entry.name = name
				}
				if args := tc.Get("function.arguments"); args.Exists() && args.Type == ojson.String {
					entry.args.WriteString(args.String())
				}
				return true
			})
		}
	}
	msgDoc := ojson.NewDocString(`{"role":"assistant"}`)
	if content.Len() > 0 {
		_ = msgDoc.Set("content", content.String())
	} else {
		_ = msgDoc.Set("content", nil)
	}
	if len(calls) > 0 {
		idxs := make([]int, 0, len(calls))
		for idx := range calls {
			idxs = append(idxs, idx)
		}
		sort.Ints(idxs)
		var items [][]byte
		for _, idx := range idxs {
			call := calls[idx]
			callDoc := ojson.NewDocString(`{"id":"","type":"function","function":{"name":"","arguments":""}}`)
			_ = callDoc.Set("id", call.id)
			_ = callDoc.Set("function.name", call.name)
			_ = callDoc.Set("function.arguments", call.args.String())
			items = append(items, callDoc.Bytes())
		}
		_ = msgDoc.SetRawBytes("tool_calls", common.JoinRawArray(items))
	}
	return msgDoc.String()
}

func parseOpenAIResponsesStreamEcho(t *testing.T, sse []byte) string {
	t.Helper()
	for _, line := range strings.Split(string(sse), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}
		if ojson.Get(data, "type").String() == "response.completed" {
			out := strings.TrimSpace(ojson.Get(data, "response.output").Raw)
			if strings.HasPrefix(out, "[") && strings.HasSuffix(out, "]") {
				return strings.TrimSuffix(strings.TrimPrefix(out, "["), "]")
			}
			return out
		}
	}
	t.Fatalf("response.completed event not found in OpenAI Responses stream: %s", string(sse))
	return ""
}

func parseInteractionsStreamEcho(t *testing.T, sse []byte) string {
	t.Helper()
	type streamedStep struct {
		stepType string
		text     strings.Builder
	}
	steps := make(map[int]*streamedStep)
	for _, line := range strings.Split(string(sse), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}
		eventType := ojson.Get(data, "event_type").String()
		switch eventType {
		case "step.start":
			idx := int(ojson.Get(data, "index").Int())
			steps[idx] = &streamedStep{stepType: ojson.Get(data, "step.type").String()}
		case "step.delta":
			idx := int(ojson.Get(data, "index").Int())
			st := steps[idx]
			if st == nil {
				continue
			}
			if txt := ojson.Get(data, "delta.text"); txt.Exists() {
				st.text.WriteString(txt.String())
			} else if txt := ojson.Get(data, "delta.content.text"); txt.Exists() {
				st.text.WriteString(txt.String())
			}
		}
	}
	if len(steps) == 0 {
		t.Fatalf("no steps found in Interactions stream: %s", string(sse))
	}
	idxs := make([]int, 0, len(steps))
	for idx := range steps {
		idxs = append(idxs, idx)
	}
	sort.Ints(idxs)
	var rawSteps [][]byte
	for _, idx := range idxs {
		st := steps[idx]
		stepDoc := ojson.NewDocString(`{"type":"","content":[{"type":"text","text":""}]}`)
		_ = stepDoc.Set("type", st.stepType)
		_ = stepDoc.Set("content.0.text", st.text.String())
		rawSteps = append(rawSteps, stepDoc.Bytes())
	}
	arr := string(common.JoinRawArray(rawSteps))
	return strings.TrimSuffix(strings.TrimPrefix(arr, "["), "]")
}

func assertPrevMsgNull(t *testing.T, label string, sent []byte) {
	t.Helper()
	gotMsg := ojson.GetBytes(sent, "diagnostics.previous_message_id")
	if !gotMsg.Exists() || gotMsg.Type != ojson.Null {
		t.Errorf("%s: diagnostics.previous_message_id = exists:%v raw:%s, want explicit null", label, gotMsg.Exists(), gotMsg.Raw)
	}
}

func TestClaudeIssue9464_HeaderlessContinuityGaps(t *testing.T) {
	sendCustom := func(t *testing.T, client *ClaudeExecutor, authID string, sourceFormat, responseFormat sdktranslator.Format, stream bool, payload, id, content, stopReason string, sseOverride string) ([]byte, []byte) {
		t.Helper()
		if stopReason == "" {
			stopReason = "end_turn"
		}
		var sent []byte
		ctx := cliproxyusage.WithAPIKey(context.Background(), "sk-test-9464")
		ctx = context.WithValue(ctx, "cliproxy.roundtripper", http.RoundTripper(roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			var errRead error
			if sent, errRead = io.ReadAll(r.Body); errRead != nil {
				return nil, errRead
			}
			body := `{"id":"msg_` + id + `","type":"message","role":"assistant","model":"claude-opus-5-6","content":` + content + `,"stop_reason":"` + stopReason + `","usage":{"input_tokens":1,"output_tokens":1}}`
			mime := "application/json"
			if sseOverride != "" {
				mime, body = "text/event-stream", sseOverride
			} else if stream || (responseFormat != "" && responseFormat != sdktranslator.FormatClaude) || (responseFormat == "" && sourceFormat != sdktranslator.FormatClaude) {
				wire, _ := common.ClaudeMessagesJSONToSSE([]byte(body))
				if strings.Contains(string(wire), `"citations_delta"`) {
					var cleaned strings.Builder
					for _, line := range strings.Split(string(wire), "\n") {
						if strings.HasPrefix(line, "data: ") && strings.Contains(line, `"content_block_start"`) {
							payloadDoc := ojson.NewDocString(strings.TrimPrefix(line, "data: "))
							_ = payloadDoc.Delete("content_block.citations")
							line = "data: " + payloadDoc.String()
						}
						cleaned.WriteString(line)
						cleaned.WriteByte('\n')
					}
					wire = []byte(strings.TrimSuffix(cleaned.String(), "\n"))
				}
				mime, body = "text/event-stream", string(wire)
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Request:    r,
				Body:       io.NopCloser(strings.NewReader(body)),
				Header: http.Header{
					"Content-Type": {mime},
					"Request-Id":   {"req_" + id},
				},
			}, nil
		})))
		auth := directClaudeOAuthAuth()
		auth.ID = authID
		auth.Attributes["base_url"] = "https://api.anthropic.com"
		req, opts := cliproxysession.Enrich(
			cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: []byte(payload)},
			cliproxyexecutor.Options{
				SourceFormat:    sourceFormat,
				ResponseFormat:  responseFormat,
				OriginalRequest: []byte(payload),
				Stream:          stream,
				Headers:         http.Header{"User-Agent": {"custom-client/1.0"}},
			},
		)
		if stream {
			res, errStream := client.ExecuteStream(ctx, auth, req, opts)
			if errStream != nil {
				t.Fatalf("ExecuteStream(%s) error = %v", id, errStream)
			}
			var out []byte
			for chunk := range res.Chunks {
				if chunk.Err != nil {
					t.Fatalf("ExecuteStream(%s) chunk error = %v", id, chunk.Err)
				}
				out = append(out, chunk.Payload...)
				out = append(out, '\n')
			}
			return out, sent
		}
		resp, errExec := client.Execute(ctx, auth, req, opts)
		if errExec != nil {
			t.Fatalf("Execute(%s) error = %v", id, errExec)
		}
		return resp.Payload, sent
	}

	send := func(t *testing.T, client *ClaudeExecutor, authID string, format sdktranslator.Format, stream bool, payload, id, content, stopReason string) ([]byte, []byte) {
		t.Helper()
		return sendCustom(t, client, authID, format, "", stream, payload, id, content, stopReason, "")
	}

	const okText = `[{"type":"text","text":"ok"}]`

	t.Run("translated_roundtrip_echoes", func(t *testing.T) {
		webSearchDeltaSSE := strings.Join([]string{
			`data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-6","content":[],"usage":{"input_tokens":1,"output_tokens":0}}}`,
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"server_tool_use","id":"srvtoolu_1","name":"web_search","input":{}}}`,
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"query\":\"examples\"}"}}`,
			`data: {"type":"content_block_stop","index":0}`,
			`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`,
			`data: {"type":"message_stop"}`,
		}, "\n\n") + "\n\n"

		for _, tc := range []struct {
			name                 string
			format               sdktranslator.Format
			list, output         string
			first, content, next string
			stopReason           string
			sseOverride          string
			fullWrapper          bool
		}{
			{
				name:    "openai_chat_text_around_tool_call",
				format:  sdktranslator.FormatOpenAI,
				list:    "messages",
				output:  "choices.0.message",
				first:   `{"role":"user","content":"Look it up."}`,
				content: `[{"type":"text","text":"Look "},{"type":"tool_use","id":"call_1","name":"lookup","input":{}},{"type":"text","text":"up"}]`,
				next:    `{"role":"tool","tool_call_id":"call_1","content":"done"}`,
			},
			{
				name:    "openai_chat_initial_block_start_text_around_tool_use",
				format:  sdktranslator.FormatOpenAI,
				list:    "messages",
				output:  "choices.0.message",
				first:   `{"role":"user","content":"Look it up."}`,
				content: `[{"type":"text","text":"Look "},{"type":"tool_use","id":"call_1","name":"lookup","input":{"q":"go"}},{"type":"text","text":"up"}]`,
				next:    `{"role":"tool","tool_call_id":"call_1","content":"done"}`,
				sseOverride: strings.Join([]string{
					`data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-6","content":[],"usage":{"input_tokens":1,"output_tokens":0}}}`,
					`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":"Look "}}`,
					`data: {"type":"content_block_stop","index":0}`,
					`data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"call_1","name":"lookup","input":{"q":"go"}}}`,
					`data: {"type":"content_block_stop","index":1}`,
					`data: {"type":"content_block_start","index":2,"content_block":{"type":"text","text":"up"}}`,
					`data: {"type":"content_block_stop","index":2}`,
					`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":1}}`,
					`data: {"type":"message_stop"}`,
				}, "\n\n") + "\n\n",
			},
			{
				name:    "openai_chat_tool_use_initial_input_without_deltas",
				format:  sdktranslator.FormatOpenAI,
				list:    "messages",
				output:  "choices.0.message",
				first:   `{"role":"user","content":"Search Go."}`,
				content: `[{"type":"tool_use","id":"call_init","name":"lookup","input":{"q":"go"}}]`,
				next:    `{"role":"tool","tool_call_id":"call_init","content":"done"}`,
				sseOverride: strings.Join([]string{
					`data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-6","content":[],"usage":{"input_tokens":1,"output_tokens":0}}}`,
					`data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"call_init","name":"lookup","input":{"q":"go"}}}`,
					`data: {"type":"content_block_stop","index":0}`,
					`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":1}}`,
					`data: {"type":"message_stop"}`,
				}, "\n\n") + "\n\n",
			},
			{
				name:    "openai_chat_cited_text_echoed_plain",
				format:  sdktranslator.FormatOpenAI,
				list:    "messages",
				output:  "choices.0.message",
				first:   `{"role":"user","content":"Cite."}`,
				content: `[{"type":"text","text":"Fact","citations":[{"type":"char_location","document_index":0,"cited_text":"doc A"}]}]`,
				next:    `{"role":"user","content":"Next."}`,
			},
			{
				name:    "openai_responses_web_search_without_result_initial_input",
				format:  sdktranslator.FormatOpenAIResponse,
				list:    "input",
				output:  "output",
				first:   `{"role":"user","content":"Search."}`,
				content: `[{"type":"server_tool_use","id":"srvtoolu_1","name":"web_search","input":{"query":"examples"}}]`,
				next:    `{"role":"user","content":"Next."}`,
			},
			{
				name:        "openai_responses_web_search_without_result_delta_input",
				format:      sdktranslator.FormatOpenAIResponse,
				list:        "input",
				output:      "output",
				first:       `{"role":"user","content":"Search."}`,
				content:     `[{"type":"server_tool_use","id":"srvtoolu_1","name":"web_search","input":{"query":"examples"}}]`,
				next:        `{"role":"user","content":"Next."}`,
				sseOverride: webSearchDeltaSSE,
			},
			{
				name:    "interactions_thinking_block",
				format:  sdktranslator.FormatInteractions,
				list:    "input",
				output:  "steps",
				first:   `{"type":"user_input","content":[{"type":"text","text":"Think."}]}`,
				content: `[{"type":"thinking","thinking":"notes","signature":"sig"},{"type":"text","text":"Alpha"}]`,
				next:    `{"type":"user_input","content":[{"type":"text","text":"Next."}]}`,
			},
			{
				name:        "interactions_thinking_full_response_wrapper",
				format:      sdktranslator.FormatInteractions,
				list:        "input",
				output:      "steps",
				first:       `{"type":"user_input","content":[{"type":"text","text":"Think."}]}`,
				content:     `[{"type":"thinking","thinking":"notes","signature":"sig"},{"type":"text","text":"Alpha"}]`,
				next:        `{"type":"user_input","content":[{"type":"text","text":"Next."}]}`,
				fullWrapper: true,
			},
		} {
			for _, stream := range []bool{false, true} {
				if tc.fullWrapper && stream {
					continue
				}
				mode := "execute"
				if stream {
					mode = "stream"
				}
				t.Run(tc.name+"/"+mode, func(t *testing.T) {
					helps.ResetClaudeDiagnosticsForTest()
					t.Cleanup(helps.ResetClaudeDiagnosticsForTest)
					client := NewClaudeExecutor(&config.Config{})
					authID := "oauth-9464-" + tc.name + "-" + mode + "-" + uuid.NewString()
					buildReq := func(items string) string {
						return `{"model":"claude-opus-5-6","` + tc.list + `":[` + items + `]}`
					}
					resp1, _ := sendCustom(t, client, authID, tc.format, "", stream, buildReq(tc.first), "1", tc.content, tc.stopReason, tc.sseOverride)
					var echo string
					if tc.fullWrapper {
						echo = strings.TrimSpace(string(resp1))
					} else if stream {
						switch tc.format {
						case sdktranslator.FormatOpenAI:
							echo = parseOpenAIChatStreamEcho(t, resp1)
						case sdktranslator.FormatOpenAIResponse:
							echo = parseOpenAIResponsesStreamEcho(t, resp1)
						case sdktranslator.FormatInteractions:
							echo = parseInteractionsStreamEcho(t, resp1)
						}
					} else {
						echo = strings.TrimSpace(ojson.GetBytes(resp1, tc.output).Raw)
						if strings.HasPrefix(echo, "[") {
							echo = strings.TrimSuffix(strings.TrimPrefix(echo, "["), "]")
						}
					}
					_, sent2 := send(t, client, authID, tc.format, stream, buildReq(tc.first+","+echo+","+tc.next), "2", okText, "")
					gotPrevReq := extractClaudeBillingTagValue(ojson.GetBytes(sent2, "system.0.text").String(), "cc_prev_req")
					if gotPrevReq != "req_1" {
						t.Errorf("cc_prev_req = %q, want req_1 after echoing %s", gotPrevReq, echo)
					}
					if gotPrevMsg := ojson.GetBytes(sent2, "diagnostics.previous_message_id").String(); gotPrevMsg != "msg_1" {
						t.Errorf("diagnostics.previous_message_id = %q, want msg_1", gotPrevMsg)
					}
				})
			}
		}

		t.Run("interactions_thinking_only_turn_merges_adjacent_users_on_upstream", func(t *testing.T) {
			helps.ResetClaudeDiagnosticsForTest()
			t.Cleanup(helps.ResetClaudeDiagnosticsForTest)
			client := NewClaudeExecutor(&config.Config{})
			authID := "oauth-9464-interactions-thinking-only-" + uuid.NewString()
			r1 := `{"model":"claude-opus-5-6","input":[{"type":"user_input","content":[{"type":"text","text":"Think only."}]}]}`
			resp1, _ := send(t, client, authID, sdktranslator.FormatInteractions, false, r1, "1", `[{"type":"thinking","thinking":"solo plan"}]`, "max_tokens")
			stepsRaw := strings.TrimSpace(ojson.GetBytes(resp1, "steps").Raw)
			r2 := `{"model":"claude-opus-5-6","input":[{"type":"user_input","content":[{"type":"text","text":"Think only."}]},` + strings.TrimPrefix(strings.TrimSuffix(stepsRaw, "]"), "[") + `,{"type":"user_input","content":[{"type":"text","text":"Continue."}]}]}`
			_, sent2 := send(t, client, authID, sdktranslator.FormatInteractions, false, r2, "2", okText, "end_turn")
			if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sent2, "system.0.text").String(), "cc_prev_req"); gotReq != "req_1" {
				t.Errorf("thinking-only interactions turn: cc_prev_req = %q, want req_1", gotReq)
			}
			if gotMsg := ojson.GetBytes(sent2, "diagnostics.previous_message_id").String(); gotMsg != "msg_1" {
				t.Errorf("thinking-only interactions turn: previous_message_id = %q, want msg_1", gotMsg)
			}
			msgs := ojson.GetBytes(sent2, "messages").Array()
			for idx := 1; idx < len(msgs); idx++ {
				if msgs[idx].Get("role").String() == msgs[idx-1].Get("role").String() {
					t.Fatalf("adjacent same-role messages sent upstream after stripping unsigned thinking: %s", ojson.GetBytes(sent2, "messages").Raw)
				}
			}
			for idx, msg := range msgs {
				for _, blk := range msg.Get("content").Array() {
					if blk.Get("type").String() == "thinking" && blk.Get("signature").String() == "" {
						t.Fatalf("unsigned thinking block leaked upstream in messages[%d]: %s", idx, blk.Raw)
					}
				}
			}
		})
	})

	t.Run("openai_responses_pause_turn_continuation_without_new_user", func(t *testing.T) {
		for _, stream := range []bool{false, true} {
			mode := "execute"
			if stream {
				mode = "stream"
			}
			t.Run(mode, func(t *testing.T) {
				helps.ResetClaudeDiagnosticsForTest()
				t.Cleanup(helps.ResetClaudeDiagnosticsForTest)
				client := NewClaudeExecutor(&config.Config{})
				authID := "oauth-9464-pause-cont-" + mode + "-" + uuid.NewString()
				buildReq := func(items string) string {
					return `{"model":"claude-opus-5-6","input":[` + items + `]}`
				}
				extractOut := func(resp []byte) string {
					if stream {
						return parseOpenAIResponsesStreamEcho(t, resp)
					}
					out := strings.TrimSpace(ojson.GetBytes(resp, "output").Raw)
					return strings.TrimSuffix(strings.TrimPrefix(out, "["), "]")
				}

				// Chained pause_turn -> pause_turn -> end_turn -> user follow-up:
				// Turn 1: [user1] -> server_tool_use(p1) [pause_turn]
				// Turn 2: [user1, echo1] -> result(p1) + server_tool_use(p2) [pause_turn]
				// Turn 3: [user1, echo1, echo2] -> result(p2) + text("Done.") [end_turn]
				// Turn 4: [user1, echo1, echo2, echo3, user2] -> links to req_3 / msg_3.
				user1 := `{"role":"user","content":"Search."}`
				paused1 := `[{"type":"server_tool_use","id":"srvtoolu_p1","name":"web_search","input":{"query":"first"}}]`
				resp1, _ := send(t, client, authID, sdktranslator.FormatOpenAIResponse, stream, buildReq(user1), "1", paused1, "pause_turn")
				echo1 := extractOut(resp1)

				paused2 := `[{"type":"web_search_tool_result","tool_use_id":"srvtoolu_p1","content":[{"type":"web_search_result","url":"https://example.com/1","title":"One","encrypted_content":"enc1"}]},{"type":"server_tool_use","id":"srvtoolu_p2","name":"web_search","input":{"query":"second"}}]`
				resp2, sent2 := send(t, client, authID, sdktranslator.FormatOpenAIResponse, stream, buildReq(user1+","+echo1), "2", paused2, "pause_turn")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sent2, "system.0.text").String(), "cc_prev_req"); gotReq != "req_1" {
					t.Errorf("pause turn 2: cc_prev_req = %q, want req_1 (echo=%s)", gotReq, echo1)
				}
				if gotMsg := ojson.GetBytes(sent2, "diagnostics.previous_message_id").String(); gotMsg != "msg_1" {
					t.Errorf("pause turn 2: previous_message_id = %q, want msg_1", gotMsg)
				}
				echo2 := extractOut(resp2)

				finalReply := `[{"type":"web_search_tool_result","tool_use_id":"srvtoolu_p2","content":[{"type":"web_search_result","url":"https://example.com/2","title":"Two","encrypted_content":"enc2"}]},{"type":"text","text":"Done."}]`
				resp3, sent3 := send(t, client, authID, sdktranslator.FormatOpenAIResponse, stream, buildReq(user1+","+echo1+","+echo2), "3", finalReply, "end_turn")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sent3, "system.0.text").String(), "cc_prev_req"); gotReq != "req_2" {
					t.Errorf("chained pause turn 3: cc_prev_req = %q, want req_2", gotReq)
				}
				if gotMsg := ojson.GetBytes(sent3, "diagnostics.previous_message_id").String(); gotMsg != "msg_2" {
					t.Errorf("chained pause turn 3: previous_message_id = %q, want msg_2", gotMsg)
				}
				echo3 := extractOut(resp3)

				user2 := `{"role":"user","content":"Follow up."}`
				_, sent4 := send(t, client, authID, sdktranslator.FormatOpenAIResponse, stream, buildReq(user1+","+echo1+","+echo2+","+echo3+","+user2), "4", okText, "end_turn")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sent4, "system.0.text").String(), "cc_prev_req"); gotReq != "req_3" {
					t.Errorf("post-pause follow-up turn 4: cc_prev_req = %q, want req_3", gotReq)
				}
				if gotMsg := ojson.GetBytes(sent4, "diagnostics.previous_message_id").String(); gotMsg != "msg_3" {
					t.Errorf("post-pause follow-up turn 4: previous_message_id = %q, want msg_3", gotMsg)
				}

				// Pause_turn after a completed search (trailing web_search_tool_result) in both 2-msg and 4-msg histories.
				authIDCompleted := "oauth-9464-pause-completed-" + mode + "-" + uuid.NewString()
				completedSearch := `[{"type":"server_tool_use","id":"srvtoolu_c1","name":"web_search","input":{"query":"done search"}},{"type":"web_search_tool_result","tool_use_id":"srvtoolu_c1","content":[{"type":"web_search_result","url":"https://example.com/c","title":"C","encrypted_content":"encc"}]}]`
				rc1, _ := send(t, client, authIDCompleted, sdktranslator.FormatOpenAIResponse, stream, buildReq(user1), "c1", completedSearch, "pause_turn")
				ec1 := extractOut(rc1)
				rc2, sentC2 := send(t, client, authIDCompleted, sdktranslator.FormatOpenAIResponse, stream, buildReq(user1+","+ec1), "c2", `[{"type":"text","text":"Synthesized."}]`, "end_turn")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentC2, "system.0.text").String(), "cc_prev_req"); gotReq != "req_c1" {
					t.Errorf("completed-search pause turn 2: cc_prev_req = %q, want req_c1", gotReq)
				}
				if gotMsg := ojson.GetBytes(sentC2, "diagnostics.previous_message_id").String(); gotMsg != "msg_c1" {
					t.Errorf("completed-search pause turn 2: previous_message_id = %q, want msg_c1", gotMsg)
				}
				ec2 := extractOut(rc2)
				// 4-msg history where Turn 3 also pauses after a completed search.
				completedSearch2 := `[{"type":"server_tool_use","id":"srvtoolu_c2","name":"web_search","input":{"query":"second done"}},{"type":"web_search_tool_result","tool_use_id":"srvtoolu_c2","content":[{"type":"web_search_result","url":"https://example.com/c2","title":"C2","encrypted_content":"encc2"}]}]`
				rc3, sentC3 := send(t, client, authIDCompleted, sdktranslator.FormatOpenAIResponse, stream, buildReq(user1+","+ec1+","+ec2+","+user2), "c3", completedSearch2, "pause_turn")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentC3, "system.0.text").String(), "cc_prev_req"); gotReq != "req_c2" {
					t.Errorf("post completed-search pause turn 3: cc_prev_req = %q, want req_c2", gotReq)
				}
				ec3 := extractOut(rc3)
				_, sentC4 := send(t, client, authIDCompleted, sdktranslator.FormatOpenAIResponse, stream, buildReq(user1+","+ec1+","+ec2+","+user2+","+ec3), "c4", okText, "end_turn")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentC4, "system.0.text").String(), "cc_prev_req"); gotReq != "req_c3" {
					t.Errorf("4-msg completed-search pause continuation: cc_prev_req = %q, want req_c3", gotReq)
				}
				if gotMsg := ojson.GetBytes(sentC4, "diagnostics.previous_message_id").String(); gotMsg != "msg_c3" {
					t.Errorf("4-msg completed-search pause continuation: previous_message_id = %q, want msg_c3", gotMsg)
				}

				// Real empty web_search_tool_result on Turn 2 continuation: Turn 3 follow-up
				// must link to Turn 2 (req_e2 / msg_e2), not fall back to Turn 1 (req_e1 / msg_e1).
				authIDEmpty := "oauth-9464-pause-empty-res-" + mode + "-" + uuid.NewString()
				re1, _ := send(t, client, authIDEmpty, sdktranslator.FormatOpenAIResponse, stream, buildReq(user1), "e1", paused1, "pause_turn")
				ee1 := extractOut(re1)
				emptyResultReply := `[{"type":"web_search_tool_result","tool_use_id":"srvtoolu_p1","content":[]}]`
				re2, sentE2 := send(t, client, authIDEmpty, sdktranslator.FormatOpenAIResponse, stream, buildReq(user1+","+ee1), "e2", emptyResultReply, "end_turn")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentE2, "system.0.text").String(), "cc_prev_req"); gotReq != "req_e1" {
					t.Errorf("empty-result pause turn 2: cc_prev_req = %q, want req_e1", gotReq)
				}
				ee2 := extractOut(re2)
				_, sentE3 := send(t, client, authIDEmpty, sdktranslator.FormatOpenAIResponse, stream, buildReq(user1+","+ee1+","+ee2+","+user2), "e3", okText, "end_turn")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentE3, "system.0.text").String(), "cc_prev_req"); gotReq != "req_e2" {
					t.Errorf("empty-result pause turn 3: cc_prev_req = %q, want req_e2", gotReq)
				}
				if gotMsg := ojson.GetBytes(sentE3, "diagnostics.previous_message_id").String(); gotMsg != "msg_e2" {
					t.Errorf("empty-result pause turn 3: previous_message_id = %q, want msg_e2", gotMsg)
				}
				// Branching directly from Turn 1's paused output with the EXACT SAME user2 text
				// ([user1, ee1, user2]) without Turn 2's completed item synthesizes an empty
				// web_search_tool_result and must neither inherit Turn 2 nor collide with Turn 3's
				// request hash — it must link cleanly back to Turn 1 (req_e1 / msg_e1).
				_, sentEBranch := send(t, client, authIDEmpty, sdktranslator.FormatOpenAIResponse, stream, buildReq(user1+","+ee1+","+user2), "ebranch", okText, "end_turn")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentEBranch, "system.0.text").String(), "cc_prev_req"); gotReq != "req_e1" {
					t.Errorf("same-user branch from paused turn 1 after empty turn 2: cc_prev_req = %q, want req_e1", gotReq)
				}
				if gotMsg := ojson.GetBytes(sentEBranch, "diagnostics.previous_message_id").String(); gotMsg != "msg_e1" {
					t.Errorf("same-user branch from paused turn 1 after empty turn 2: previous_message_id = %q, want msg_e1", gotMsg)
				}

				// Pause continuation with mixed result-backed search + empty search + citation:
				// Turn 3 continuation candidate must still verify pre-strip citation IDX_P1 vs IDX_P2.
				authIDPauseCit := "oauth-9464-pause-cit-" + mode + "-" + uuid.NewString()
				rpc1, _ := send(t, client, authIDPauseCit, sdktranslator.FormatOpenAIResponse, stream, buildReq(user1), "pc1", paused1, "pause_turn")
				epc1 := extractOut(rpc1)
				pauseMixedReply := `[{"type":"web_search_tool_result","tool_use_id":"srvtoolu_p1","content":[{"type":"web_search_result","url":"https://example.com/p1","title":"P1","encrypted_content":"ENC_P1"}]},{"type":"server_tool_use","id":"srvtoolu_p2","name":"web_search","input":{"query":"second"}},{"type":"web_search_tool_result","tool_use_id":"srvtoolu_p2","content":[]},{"type":"text","text":"Paused combined.","citations":[{"type":"web_search_result_location","url":"https://example.com/p1","title":"P1","cited_text":"Paused combined.","encrypted_index":"IDX_P1"}]}]`
				rpc2, _ := send(t, client, authIDPauseCit, sdktranslator.FormatOpenAIResponse, stream, buildReq(user1+","+epc1), "pc2", pauseMixedReply, "end_turn")
				epc2 := extractOut(rpc2)
				_, sentPC3Same := send(t, client, authIDPauseCit, sdktranslator.FormatOpenAIResponse, stream, buildReq(user1+","+epc1+","+epc2+","+user2), "pc3same", okText, "end_turn")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentPC3Same, "system.0.text").String(), "cc_prev_req"); gotReq != "req_pc2" {
					t.Errorf("pause continuation mixed citation exact IDX_P1: cc_prev_req = %q, want req_pc2", gotReq)
				}
				mutatedPC2 := strings.Replace(epc2, "IDX_P1", "IDX_P2", 1)
				_, sentPC3Diff := send(t, client, authIDPauseCit, sdktranslator.FormatOpenAIResponse, stream, buildReq(user1+","+epc1+","+mutatedPC2+","+user2), "pc3diff", okText, "end_turn")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentPC3Diff, "system.0.text").String(), "cc_prev_req"); gotReq != "" {
					t.Errorf("pause continuation mixed citation mutated IDX_P2: cc_prev_req = %q, want omitted", gotReq)
				}
				assertPrevMsgNull(t, "pause continuation mixed citation mutated IDX_P2", sentPC3Diff)

				// Pause Turn 1 has a completed search + cited text + second paused search;
				// Turn 2 continuation returns an empty search result + final text.
				// Turn 3 strips Turn 1's citation due to Turn 2's empty search result, yet
				// the continuation candidate prefix must hash pre-strip blocks so Turn 3
				// still matches Turn 2's saved history hash.
				authIDPausePre := "oauth-9464-pause-prefix-cit-" + mode + "-" + uuid.NewString()
				pausePrefix1 := `[{"type":"server_tool_use","id":"srvtoolu_pp1","name":"web_search","input":{"query":"first"}},{"type":"web_search_tool_result","tool_use_id":"srvtoolu_pp1","content":[{"type":"web_search_result","url":"https://example.com/pp1","title":"PP1","encrypted_content":"ENC_PP1"}]},{"type":"text","text":"First hit.","citations":[{"type":"web_search_result_location","url":"https://example.com/pp1","title":"PP1","cited_text":"First hit.","encrypted_index":"IDX_PP1"}]},{"type":"server_tool_use","id":"srvtoolu_pp2","name":"web_search","input":{"query":"second"}}]`
				pausePrefix2 := `[{"type":"web_search_tool_result","tool_use_id":"srvtoolu_pp2","content":[]},{"type":"text","text":"Second done."}]`
				rpp1, _ := send(t, client, authIDPausePre, sdktranslator.FormatOpenAIResponse, stream, buildReq(user1), "pp1", pausePrefix1, "pause_turn")
				epp1 := extractOut(rpp1)
				rpp2, _ := send(t, client, authIDPausePre, sdktranslator.FormatOpenAIResponse, stream, buildReq(user1+","+epp1), "pp2", pausePrefix2, "end_turn")
				epp2 := extractOut(rpp2)
				_, sentPP3 := send(t, client, authIDPausePre, sdktranslator.FormatOpenAIResponse, stream, buildReq(user1+","+epp1+","+epp2+","+user2), "pp3", okText, "end_turn")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentPP3, "system.0.text").String(), "cc_prev_req"); gotReq != "req_pp2" {
					t.Errorf("pause continuation prefix pre-strip citation: cc_prev_req = %q, want req_pp2", gotReq)
				}
				if gotMsg := ojson.GetBytes(sentPP3, "diagnostics.previous_message_id").String(); gotMsg != "msg_pp2" {
					t.Errorf("pause continuation prefix pre-strip citation: previous_message_id = %q, want msg_pp2", gotMsg)
				}

				// Reusing the same web_search tool_use_id across turns (Turn 1 real empty result,
				// Turn 2 paused in_progress + user branch synthesizing empty result) must scope
				// synthesized markers by assistant ordinal so Turn 1's history hash is untouched.
				authIDReuse := "oauth-9464-reuse-ws-id-" + mode + "-" + uuid.NewString()
				reuseRealEmpty := `[{"type":"server_tool_use","id":"srvtoolu_reuse","name":"web_search","input":{"query":"first"}},{"type":"web_search_tool_result","tool_use_id":"srvtoolu_reuse","content":[]},{"type":"text","text":"No hits."}]`
				reusePaused := `[{"type":"server_tool_use","id":"srvtoolu_reuse","name":"web_search","input":{"query":"second"}}]`
				rru1, _ := send(t, client, authIDReuse, sdktranslator.FormatOpenAIResponse, stream, buildReq(user1), "ru1", reuseRealEmpty, "end_turn")
				eru1 := extractOut(rru1)
				rru2, _ := send(t, client, authIDReuse, sdktranslator.FormatOpenAIResponse, stream, buildReq(user1+","+eru1+","+user2), "ru2", reusePaused, "pause_turn")
				eru2 := extractOut(rru2)
				user3 := `{"role":"user","content":"Third."}`
				_, sentRU3 := send(t, client, authIDReuse, sdktranslator.FormatOpenAIResponse, stream, buildReq(user1+","+eru1+","+user2+","+eru2+","+user3), "ru3", okText, "end_turn")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentRU3, "system.0.text").String(), "cc_prev_req"); gotReq != "req_ru2" {
					t.Errorf("reused ws id across turns: cc_prev_req = %q, want req_ru2", gotReq)
				}
				if gotMsg := ojson.GetBytes(sentRU3, "diagnostics.previous_message_id").String(); gotMsg != "msg_ru2" {
					t.Errorf("reused ws id across turns: previous_message_id = %q, want msg_ru2", gotMsg)
				}

				// Finding 1 (search cache hit on paused branch): with WebSearchResultCache
				// enabled, T1 pauses on srvtoolu_p1, T2 returns non-empty search results
				// (cached under srvtoolu_p1), and branching directly from T1's in_progress
				// call + user2 fills results from cache yet MUST still link to T1 (not T2).
				cacheCfg := &config.Config{}
				cacheCfg.Client.Codex.WebSearchResultCache.Enabled = true
				cacheClient := NewClaudeExecutor(cacheCfg)
				authIDCacheBranch := "oauth-9464-pause-cache-branch-" + mode + "-" + uuid.NewString()
				winMeta := `"client_metadata":{"x-codex-window-id":"win-9464-` + mode + `"}`
				buildCacheReq := func(items string) string {
					return `{"model":"claude-opus-5-6",` + winMeta + `,"input":[` + items + `]}`
				}
				rcb1, _ := send(t, cacheClient, authIDCacheBranch, sdktranslator.FormatOpenAIResponse, stream, buildCacheReq(user1), "cb1", paused1, "pause_turn")
				ecb1 := extractOut(rcb1)
				nonEmptySearchRes := `[{"type":"web_search_tool_result","tool_use_id":"srvtoolu_p1","content":[{"type":"web_search_result","url":"https://example.com/hit","title":"Hit","encrypted_content":"ENC_HIT"}]}]`
				rcb2, sentCB2 := send(t, cacheClient, authIDCacheBranch, sdktranslator.FormatOpenAIResponse, stream, buildCacheReq(user1+","+ecb1), "cb2", nonEmptySearchRes, "end_turn")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentCB2, "system.0.text").String(), "cc_prev_req"); gotReq != "req_cb1" {
					t.Errorf("cached search pause turn 2: cc_prev_req = %q, want req_cb1", gotReq)
				}
				ecb2 := extractOut(rcb2)
				// Branching directly from T1's paused output with a new user turn hits the
				// search cache for srvtoolu_p1, yet must link to T1 (req_cb1 / msg_cb1), NOT T2.
				_, sentCBBranch := send(t, cacheClient, authIDCacheBranch, sdktranslator.FormatOpenAIResponse, stream, buildCacheReq(user1+","+ecb1+","+user2), "cbbranch", okText, "end_turn")
				if gotURL := ojson.GetBytes(sentCBBranch, "messages.1.content.1.content.0.url").String(); gotURL != "https://example.com/hit" {
					t.Fatalf("expected search cache backfill on paused branch, got messages[1].content[1]=%s", ojson.GetBytes(sentCBBranch, "messages.1.content.1").Raw)
				}
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentCBBranch, "system.0.text").String(), "cc_prev_req"); gotReq != "req_cb1" {
					t.Errorf("cached search branch off paused T1: cc_prev_req = %q, want req_cb1", gotReq)
				}
				if gotMsg := ojson.GetBytes(sentCBBranch, "diagnostics.previous_message_id").String(); gotMsg != "msg_cb1" {
					t.Errorf("cached search branch off paused T1: previous_message_id = %q, want msg_cb1", gotMsg)
				}
				// Normal T3 echoing T1 + T2's completed result + user2 still links cleanly to T2.
				_, sentCB3 := send(t, cacheClient, authIDCacheBranch, sdktranslator.FormatOpenAIResponse, stream, buildCacheReq(user1+","+ecb1+","+ecb2+","+user2), "cb3", okText, "end_turn")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentCB3, "system.0.text").String(), "cc_prev_req"); gotReq != "req_cb2" {
					t.Errorf("cached search normal T3 after T2: cc_prev_req = %q, want req_cb2", gotReq)
				}

				// Chained pause + cache backfill on the second paused search: T1 pauses on A,
				// T2 returns A's results + pauses on B, T3 returns & caches B's results;
				// branching directly from T2 + user2 backfills B from cache yet must still
				// link to T2 (req_cp2 / msg_cp2) via ComputeSuffix skipping synthesized B.
				authIDChainedCache := "oauth-9464-chained-cache-branch-" + mode + "-" + uuid.NewString()
				winMetaChain := `"client_metadata":{"x-codex-window-id":"win-9464-chain-` + mode + `"}`
				buildChainCacheReq := func(items string) string {
					return `{"model":"claude-opus-5-6",` + winMetaChain + `,"input":[` + items + `]}`
				}
				chainP1 := `[{"type":"server_tool_use","id":"srvtoolu_cp1","name":"web_search","input":{"query":"first"}}]`
				chainP2 := `[{"type":"web_search_tool_result","tool_use_id":"srvtoolu_cp1","content":[{"type":"web_search_result","url":"https://example.com/cp1","title":"CP1","encrypted_content":"ENC_CP1"}]},{"type":"server_tool_use","id":"srvtoolu_cp2","name":"web_search","input":{"query":"second"}}]`
				chainP3 := `[{"type":"web_search_tool_result","tool_use_id":"srvtoolu_cp2","content":[{"type":"web_search_result","url":"https://example.com/cp2","title":"CP2","encrypted_content":"ENC_CP2"}]}]`
				rcp1, _ := send(t, cacheClient, authIDChainedCache, sdktranslator.FormatOpenAIResponse, stream, buildChainCacheReq(user1), "cp1", chainP1, "pause_turn")
				ecp1 := extractOut(rcp1)
				rcp2, _ := send(t, cacheClient, authIDChainedCache, sdktranslator.FormatOpenAIResponse, stream, buildChainCacheReq(user1+","+ecp1), "cp2", chainP2, "pause_turn")
				ecp2 := extractOut(rcp2)
				send(t, cacheClient, authIDChainedCache, sdktranslator.FormatOpenAIResponse, stream, buildChainCacheReq(user1+","+ecp1+","+ecp2), "cp3", chainP3, "end_turn")
				_, sentCPBranch := send(t, cacheClient, authIDChainedCache, sdktranslator.FormatOpenAIResponse, stream, buildChainCacheReq(user1+","+ecp1+","+ecp2+","+user2), "cpbranch", okText, "end_turn")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentCPBranch, "system.0.text").String(), "cc_prev_req"); gotReq != "req_cp2" {
					t.Errorf("chained pause cache-backfilled branch from T2: cc_prev_req = %q, want req_cp2", gotReq)
				}
				if gotMsg := ojson.GetBytes(sentCPBranch, "diagnostics.previous_message_id").String(); gotMsg != "msg_cp2" {
					t.Errorf("chained pause cache-backfilled branch from T2: previous_message_id = %q, want msg_cp2", gotMsg)
				}

				// Deferred web_search across client tool_result: T1 returns paused search S +
				// client tool_use X; T2 supplies X's tool_result and receives S's result + text;
				// T3 echoes all items (translator relocates S past X's tool_result) and must
				// still link cleanly to T2 (req_d2 / msg_d2), and T4 to T3 (req_d3 / msg_d3).
				authIDDeferred := "oauth-9464-deferred-ws-" + mode + "-" + uuid.NewString()
				deferredT1Reply := `[{"type":"server_tool_use","id":"srvtoolu_def","name":"web_search","input":{"query":"deferred query"}},{"type":"tool_use","id":"call_exec","name":"exec","input":{"cmd":"ls"}}]`
				deferredT2Reply := `[{"type":"web_search_tool_result","tool_use_id":"srvtoolu_def","content":[{"type":"web_search_result","url":"https://example.com/def","title":"Def","encrypted_content":"ENC_DEF"}]},{"type":"text","text":"Deferred answer."}]`
				toolDef := `"tools":[{"type":"function","name":"exec","parameters":{"type":"object","properties":{"cmd":{"type":"string"}}}}]`
				buildDeferredReq := func(items string) string {
					return `{"model":"claude-opus-5-6",` + toolDef + `,"input":[` + items + `]}`
				}
				rd1, _ := send(t, client, authIDDeferred, sdktranslator.FormatOpenAIResponse, stream, buildDeferredReq(user1), "d1", deferredT1Reply, "tool_use")
				ed1 := extractOut(rd1)
				execOut := `{"type":"function_call_output","call_id":"call_exec","output":"ok"}`
				rd2, sentD2 := send(t, client, authIDDeferred, sdktranslator.FormatOpenAIResponse, stream, buildDeferredReq(user1+","+ed1+","+execOut), "d2", deferredT2Reply, "end_turn")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentD2, "system.0.text").String(), "cc_prev_req"); gotReq != "req_d1" {
					t.Errorf("deferred search T2: cc_prev_req = %q, want req_d1", gotReq)
				}
				ed2 := extractOut(rd2)
				rd3, sentD3 := send(t, client, authIDDeferred, sdktranslator.FormatOpenAIResponse, stream, buildDeferredReq(user1+","+ed1+","+execOut+","+ed2+","+user2), "d3", okText, "end_turn")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentD3, "system.0.text").String(), "cc_prev_req"); gotReq != "req_d2" {
					t.Errorf("deferred search T3 across tool_result: cc_prev_req = %q, want req_d2", gotReq)
				}
				if gotMsg := ojson.GetBytes(sentD3, "diagnostics.previous_message_id").String(); gotMsg != "msg_d2" {
					t.Errorf("deferred search T3 across tool_result: previous_message_id = %q, want msg_d2", gotMsg)
				}
				ed3 := extractOut(rd3)
				_, sentD4 := send(t, client, authIDDeferred, sdktranslator.FormatOpenAIResponse, stream, buildDeferredReq(user1+","+ed1+","+execOut+","+ed2+","+user2+","+ed3+","+user3), "d4", okText, "end_turn")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentD4, "system.0.text").String(), "cc_prev_req"); gotReq != "req_d3" {
					t.Errorf("deferred search T4 after T3: cc_prev_req = %q, want req_d3", gotReq)
				}
				// Tampering the completed web_search_call's action.query in T3 must
				// prevent the deferred candidate from matching T2.
				tamperedED2 := strings.Replace(ed2, `"query":""`, `"query":"tampered query"`, 1)
				if tamperedED2 == ed2 {
					t.Fatalf("expected empty query in deferred continuation ed2, got: %s", ed2)
				}
				_, sentD3Tampered := send(t, client, authIDDeferred, sdktranslator.FormatOpenAIResponse, stream, buildDeferredReq(user1+","+ed1+","+execOut+","+tamperedED2+","+user2), "d3tamper", okText, "end_turn")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentD3Tampered, "system.0.text").String(), "cc_prev_req"); gotReq != "" {
					t.Errorf("deferred search T3 with tampered query: cc_prev_req = %q, want omitted", gotReq)
				}
				assertPrevMsgNull(t, "deferred search T3 with tampered query", sentD3Tampered)

				// Pre-strip citation detail hash with cache-backfilled synthesized search:
				// T1 pauses on search A + has real empty search B + cited text C (after A);
				// T2 caches A's results; branching from T1 + user2 backfills A from cache
				// and strips C's citation due to empty B, yet pre-strip detailHash must
				// pass synthForMsg so responsesVisibleIdx matches T1 (req_cs1 / msg_cs1).
				authIDCacheStrip := "oauth-9464-cache-synth-strip-" + mode + "-" + uuid.NewString()
				winMetaCS := `"client_metadata":{"x-codex-window-id":"win-9464-cs-` + mode + `"}`
				buildCSReq := func(items string) string {
					return `{"model":"claude-opus-5-6",` + winMetaCS + `,"input":[` + items + `]}`
				}
				csT1Reply := `[{"type":"server_tool_use","id":"srvtoolu_csa","name":"web_search","input":{"query":"qa"}},{"type":"server_tool_use","id":"srvtoolu_csb","name":"web_search","input":{"query":"qb"}},{"type":"web_search_tool_result","tool_use_id":"srvtoolu_csb","content":[]},{"type":"text","text":"Cited after synth.","citations":[{"type":"web_search_result_location","url":"https://example.com/cs","title":"CS","cited_text":"Cited after synth.","encrypted_index":"IDX_CS1"}]}]`
				csT2CacheReply := `[{"type":"web_search_tool_result","tool_use_id":"srvtoolu_csa","content":[{"type":"web_search_result","url":"https://example.com/csa","title":"CSA","encrypted_content":"ENC_CSA"}]}]`
				rcs1, _ := send(t, cacheClient, authIDCacheStrip, sdktranslator.FormatOpenAIResponse, stream, buildCSReq(user1), "cs1", csT1Reply, "pause_turn")
				ecs1 := extractOut(rcs1)
				_, sentCS2 := send(t, cacheClient, authIDCacheStrip, sdktranslator.FormatOpenAIResponse, stream, buildCSReq(user1+","+ecs1), "cs2", csT2CacheReply, "end_turn")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentCS2, "system.0.text").String(), "cc_prev_req"); gotReq != "req_cs1" {
					t.Errorf("cache-backfilled T2 continuation after trailing cited text with unresolved search: cc_prev_req = %q, want req_cs1", gotReq)
				}
				if gotMsg := ojson.GetBytes(sentCS2, "diagnostics.previous_message_id").String(); gotMsg != "msg_cs1" {
					t.Errorf("cache-backfilled T2 continuation after trailing cited text with unresolved search: previous_message_id = %q, want msg_cs1", gotMsg)
				}
				_, sentCSBranch := send(t, cacheClient, authIDCacheStrip, sdktranslator.FormatOpenAIResponse, stream, buildCSReq(user1+","+ecs1+","+user2), "csbranch", okText, "end_turn")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentCSBranch, "system.0.text").String(), "cc_prev_req"); gotReq != "req_cs1" {
					t.Errorf("cache-backfilled synthesized search + stripped citation branch: cc_prev_req = %q, want req_cs1", gotReq)
				}
				if gotMsg := ojson.GetBytes(sentCSBranch, "diagnostics.previous_message_id").String(); gotMsg != "msg_cs1" {
					t.Errorf("cache-backfilled synthesized search + stripped citation branch: previous_message_id = %q, want msg_cs1", gotMsg)
				}

				// Same-message deferred search reordering: T1 returns [useA, useB, resB]
				// paused; T2 returns [resA, text]; T3 echoes all items (reordered to
				// [useB, resB, useA, resA, text] in one assistant message) and must still
				// reconstruct T2's [useA, useB, resB] prefix and link to req_sm2 / msg_sm2.
				authIDSameMsgMove := "oauth-9464-same-msg-deferred-" + mode + "-" + uuid.NewString()
				smT1Reply := `[{"type":"server_tool_use","id":"srvtoolu_sma","name":"web_search","input":{"query":"first open"}},{"type":"server_tool_use","id":"srvtoolu_smb","name":"web_search","input":{"query":"second done"}},{"type":"web_search_tool_result","tool_use_id":"srvtoolu_smb","content":[{"type":"web_search_result","url":"https://example.com/smb","title":"SMB","encrypted_content":"ENC_SMB"}]}]`
				smT2Reply := `[{"type":"web_search_tool_result","tool_use_id":"srvtoolu_sma","content":[{"type":"web_search_result","url":"https://example.com/sma","title":"SMA","encrypted_content":"ENC_SMA"}]},{"type":"text","text":"Reordered answer."}]`
				rsm1, _ := send(t, client, authIDSameMsgMove, sdktranslator.FormatOpenAIResponse, stream, buildReq(user1), "sm1", smT1Reply, "pause_turn")
				esm1 := extractOut(rsm1)
				rsm2, sentSM2 := send(t, client, authIDSameMsgMove, sdktranslator.FormatOpenAIResponse, stream, buildReq(user1+","+esm1), "sm2", smT2Reply, "end_turn")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentSM2, "system.0.text").String(), "cc_prev_req"); gotReq != "req_sm1" {
					t.Errorf("same-message deferred search T2: cc_prev_req = %q, want req_sm1", gotReq)
				}
				esm2 := extractOut(rsm2)
				_, sentSM3 := send(t, client, authIDSameMsgMove, sdktranslator.FormatOpenAIResponse, stream, buildReq(user1+","+esm1+","+esm2+","+user2), "sm3", okText, "end_turn")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentSM3, "system.0.text").String(), "cc_prev_req"); gotReq != "req_sm2" {
					t.Errorf("same-message deferred search T3 reordered: cc_prev_req = %q, want req_sm2", gotReq)
				}
				if gotMsg := ojson.GetBytes(sentSM3, "diagnostics.previous_message_id").String(); gotMsg != "msg_sm2" {
					t.Errorf("same-message deferred search T3 reordered: previous_message_id = %q, want msg_sm2", gotMsg)
				}

				// Finding 1: prepending a conflicting-query paused item for the same search ID
				// in a same-offset folded chain must be rejected (not match T2).
				authIDQueryConf := "oauth-9464-ws-query-conflict-" + mode + "-" + uuid.NewString()
				qcP1 := `[{"type":"server_tool_use","id":"srvtoolu_qc","name":"web_search","input":{"query":"go"}}]`
				qcP2 := `[{"type":"web_search_tool_result","tool_use_id":"srvtoolu_qc","content":[{"type":"web_search_result","url":"https://example.com/qc","title":"QC","encrypted_content":"ENC_QC"}]},{"type":"text","text":"QC answer."}]`
				rqc1, _ := send(t, client, authIDQueryConf, sdktranslator.FormatOpenAIResponse, stream, buildReq(user1), "qc1", qcP1, "pause_turn")
				eqc1 := extractOut(rqc1)
				rqc2, _ := send(t, client, authIDQueryConf, sdktranslator.FormatOpenAIResponse, stream, buildReq(user1+","+eqc1), "qc2", qcP2, "end_turn")
				eqc2 := extractOut(rqc2)
				conflictingPrefix := `{"id":"ws_srvtoolu_qc","type":"web_search_call","status":"in_progress","action":{"type":"search","query":"other"}}`
				_, sentQC3 := send(t, client, authIDQueryConf, sdktranslator.FormatOpenAIResponse, stream, buildReq(user1+","+conflictingPrefix+","+eqc1+","+eqc2+","+user2), "qc3", okText, "end_turn")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentQC3, "system.0.text").String(), "cc_prev_req"); gotReq != "" {
					t.Errorf("conflicting paused query in folded chain: cc_prev_req = %q, want omitted", gotReq)
				}
				assertPrevMsgNull(t, "conflicting paused query in folded chain", sentQC3)

				// Finding 2: same-message reorder where T2 emitted text BEFORE the continuation
				// search result (T1=[useA] paused, T2=[text, resA] -> T3=[text, useA, resA]).
				authIDTextBeforeRes := "oauth-9464-text-before-res-" + mode + "-" + uuid.NewString()
				tbrP1 := `[{"type":"server_tool_use","id":"srvtoolu_tbr","name":"web_search","input":{"query":"tbr"}}]`
				tbrP2 := `[{"type":"text","text":"Prelude."},{"type":"web_search_tool_result","tool_use_id":"srvtoolu_tbr","content":[{"type":"web_search_result","url":"https://example.com/tbr","title":"TBR","encrypted_content":"ENC_TBR"}]}]`
				rtbr1, _ := send(t, client, authIDTextBeforeRes, sdktranslator.FormatOpenAIResponse, stream, buildReq(user1), "tbr1", tbrP1, "pause_turn")
				etbr1 := extractOut(rtbr1)
				rtbr2, _ := send(t, client, authIDTextBeforeRes, sdktranslator.FormatOpenAIResponse, stream, buildReq(user1+","+etbr1), "tbr2", tbrP2, "end_turn")
				etbr2 := extractOut(rtbr2)
				_, sentTBR3 := send(t, client, authIDTextBeforeRes, sdktranslator.FormatOpenAIResponse, stream, buildReq(user1+","+etbr1+","+etbr2+","+user2), "tbr3", okText, "end_turn")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentTBR3, "system.0.text").String(), "cc_prev_req"); gotReq != "req_tbr2" {
					t.Errorf("text-before-result same-message reorder T3: cc_prev_req = %q, want req_tbr2", gotReq)
				}
				if gotMsg := ojson.GetBytes(sentTBR3, "diagnostics.previous_message_id").String(); gotMsg != "msg_tbr2" {
					t.Errorf("text-before-result same-message reorder T3: previous_message_id = %q, want msg_tbr2", gotMsg)
				}

				// Finding 3: interleaved non-adjacent [useA, useB, resA, resB, citedText]
				// folds into [web_search(A,resA), web_search(B,resB), msg(citedText)] on
				// Responses echo; exact echo must link and mutated citation must be rejected.
				authIDInterleaved := "oauth-9464-interleaved-ws-" + mode + "-" + uuid.NewString()
				interleavedReply := `[{"type":"server_tool_use","id":"srvtoolu_ila","name":"web_search","input":{"query":"alpha"}},{"type":"server_tool_use","id":"srvtoolu_ilb","name":"web_search","input":{"query":"beta"}},{"type":"web_search_tool_result","tool_use_id":"srvtoolu_ila","content":[{"type":"web_search_result","url":"https://example.com/ila","title":"ILA","encrypted_content":"ENC_ILA"}]},{"type":"web_search_tool_result","tool_use_id":"srvtoolu_ilb","content":[{"type":"web_search_result","url":"https://example.com/ilb","title":"ILB","encrypted_content":"ENC_ILB"}]},{"type":"text","text":"Interleaved.","citations":[{"type":"web_search_result_location","url":"https://example.com/ila","title":"ILA","cited_text":"Interleaved.","encrypted_index":"IDX_IL1"}]}]`
				ril1, _ := send(t, client, authIDInterleaved, sdktranslator.FormatOpenAIResponse, stream, buildReq(user1), "il1", interleavedReply, "end_turn")
				eil1 := extractOut(ril1)
				_, sentIL2 := send(t, client, authIDInterleaved, sdktranslator.FormatOpenAIResponse, stream, buildReq(user1+","+eil1+","+user2), "il2", okText, "end_turn")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentIL2, "system.0.text").String(), "cc_prev_req"); gotReq != "req_il1" {
					t.Errorf("interleaved [useA,useB,resA,resB] exact echo: cc_prev_req = %q, want req_il1", gotReq)
				}
				if gotMsg := ojson.GetBytes(sentIL2, "diagnostics.previous_message_id").String(); gotMsg != "msg_il1" {
					t.Errorf("interleaved [useA,useB,resA,resB] exact echo: previous_message_id = %q, want msg_il1", gotMsg)
				}
				mutatedIL := strings.Replace(eil1, "IDX_IL1", "IDX_IL2", 1)
				_, sentIL2Diff := send(t, client, authIDInterleaved, sdktranslator.FormatOpenAIResponse, stream, buildReq(user1+","+mutatedIL+","+user2), "il2diff", okText, "end_turn")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentIL2Diff, "system.0.text").String(), "cc_prev_req"); gotReq != "" {
					t.Errorf("interleaved [useA,useB,resA,resB] mutated citation: cc_prev_req = %q, want omitted", gotReq)
				}
				assertPrevMsgNull(t, "interleaved [useA,useB,resA,resB] mutated citation", sentIL2Diff)

				// Finding 4: multiple deferred searches completing in reverse order across
				// a client tool_result (T1=[useA, useB, toolX], T2=[resB, resA, text]).
				authIDRevDef := "oauth-9464-rev-deferred-ws-" + mode + "-" + uuid.NewString()
				revDefT1 := `[{"type":"server_tool_use","id":"srvtoolu_rda","name":"web_search","input":{"query":"first"}},{"type":"server_tool_use","id":"srvtoolu_rdb","name":"web_search","input":{"query":"second"}},{"type":"tool_use","id":"call_exec","name":"exec","input":{"cmd":"ls"}}]`
				revDefT2 := `[{"type":"web_search_tool_result","tool_use_id":"srvtoolu_rdb","content":[{"type":"web_search_result","url":"https://example.com/rdb","title":"RDB","encrypted_content":"ENC_RDB"}]},{"type":"web_search_tool_result","tool_use_id":"srvtoolu_rda","content":[{"type":"web_search_result","url":"https://example.com/rda","title":"RDA","encrypted_content":"ENC_RDA"}]},{"type":"text","text":"Reversed done."}]`
				rrd1, _ := send(t, client, authIDRevDef, sdktranslator.FormatOpenAIResponse, stream, buildDeferredReq(user1), "rd1", revDefT1, "tool_use")
				erd1 := extractOut(rrd1)
				rrd2, _ := send(t, client, authIDRevDef, sdktranslator.FormatOpenAIResponse, stream, buildDeferredReq(user1+","+erd1+","+execOut), "rd2", revDefT2, "end_turn")
				erd2 := extractOut(rrd2)
				_, sentRD3 := send(t, client, authIDRevDef, sdktranslator.FormatOpenAIResponse, stream, buildDeferredReq(user1+","+erd1+","+execOut+","+erd2+","+user2), "rd3", okText, "end_turn")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentRD3, "system.0.text").String(), "cc_prev_req"); gotReq != "req_rd2" {
					t.Errorf("reverse-order multi deferred search T3: cc_prev_req = %q, want req_rd2", gotReq)
				}
				if gotMsg := ojson.GetBytes(sentRD3, "diagnostics.previous_message_id").String(); gotMsg != "msg_rd2" {
					t.Errorf("reverse-order multi deferred search T3: previous_message_id = %q, want msg_rd2", gotMsg)
				}

				// Finding 5: cache backfill on a reused search ID where T2 returned only
				// server_tool_use (end_turn, no result); T3 backfills T1's cached result
				// yet must still link to T2 via fallback candidate.
				authIDCacheReuse := "oauth-9464-cache-reuse-endturn-" + mode + "-" + uuid.NewString()
				winMetaCR := `"client_metadata":{"x-codex-window-id":"win-9464-cr-` + mode + `"}`
				buildCRReq := func(items string) string {
					return `{"model":"claude-opus-5-6",` + winMetaCR + `,"input":[` + items + `]}`
				}
				crT1 := `[{"type":"server_tool_use","id":"srvtoolu_rc","name":"web_search","input":{"query":"q1"}},{"type":"web_search_tool_result","tool_use_id":"srvtoolu_rc","content":[{"type":"web_search_result","url":"https://example.com/rc1","title":"RC1","encrypted_content":"ENC_RC1"}]},{"type":"text","text":"First."}]`
				crT2 := `[{"type":"server_tool_use","id":"srvtoolu_rc","name":"web_search","input":{"query":"q2"}}]`
				rcr1, _ := send(t, cacheClient, authIDCacheReuse, sdktranslator.FormatOpenAIResponse, stream, buildCRReq(user1), "cr1", crT1, "end_turn")
				ecr1 := extractOut(rcr1)
				rcr2, _ := send(t, cacheClient, authIDCacheReuse, sdktranslator.FormatOpenAIResponse, stream, buildCRReq(user1+","+ecr1+","+user2), "cr2", crT2, "end_turn")
				ecr2 := extractOut(rcr2)
				_, sentCR3 := send(t, cacheClient, authIDCacheReuse, sdktranslator.FormatOpenAIResponse, stream, buildCRReq(user1+","+ecr1+","+user2+","+ecr2+","+user3), "cr3", okText, "end_turn")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentCR3, "system.0.text").String(), "cc_prev_req"); gotReq != "req_cr2" {
					t.Errorf("cache-backfilled completed search without result T3: cc_prev_req = %q, want req_cr2", gotReq)
				}
				if gotMsg := ojson.GetBytes(sentCR3, "diagnostics.previous_message_id").String(); gotMsg != "msg_cr2" {
					t.Errorf("cache-backfilled completed search without result T3: previous_message_id = %q, want msg_cr2", gotMsg)
				}
				// If a retry of T2 also returned [use(q2), res(RC1)] on the same parent node,
				// an echo omitting inline results matches both primary (with backfilled RC1)
				// and fallback (no result) -> must be treated as ambiguous and omit prev link.
				crT2WithRes := `[{"type":"server_tool_use","id":"srvtoolu_rc","name":"web_search","input":{"query":"q2"}},{"type":"web_search_tool_result","tool_use_id":"srvtoolu_rc","content":[{"type":"web_search_result","url":"https://example.com/rc1","title":"RC1","encrypted_content":"ENC_RC1"}]}]`
				_, _ = send(t, cacheClient, authIDCacheReuse, sdktranslator.FormatOpenAIResponse, stream, buildCRReq(user1+","+ecr1+","+user2), "cr2b", crT2WithRes, "end_turn")
				_, sentCR3Amb := send(t, cacheClient, authIDCacheReuse, sdktranslator.FormatOpenAIResponse, stream, buildCRReq(user1+","+ecr1+","+user2+","+ecr2+","+user3), "cr3amb", okText, "end_turn")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentCR3Amb, "system.0.text").String(), "cc_prev_req"); gotReq != "" {
					t.Errorf("cache-backfilled ambiguous primary+fallback T3: cc_prev_req = %q, want omitted", gotReq)
				}
				assertPrevMsgNull(t, "cache-backfilled ambiguous primary+fallback T3", sentCR3Amb)

				// Round-14 Finding 1: cross-message deferred search reconstruction must
				// preserve ws_query_conflict on earlier assistant turns so injecting a
				// conflicting paused query before search A in T1 cannot falsely link T3 to T2.
				authIDCrossConf := "oauth-9464-cross-conflict-" + mode + "-" + uuid.NewString()
				ccT1 := `[{"type":"server_tool_use","id":"srvtoolu_cca","name":"web_search","input":{"query":"alpha"}},{"type":"web_search_tool_result","tool_use_id":"srvtoolu_cca","content":[{"type":"web_search_result","url":"https://example.com/cca","title":"CCA","encrypted_content":"ENC_CCA"}]},{"type":"server_tool_use","id":"srvtoolu_ccb","name":"web_search","input":{"query":"beta"}},{"type":"tool_use","id":"call_exec","name":"exec","input":{"cmd":"ls"}}]`
				ccT2 := `[{"type":"web_search_tool_result","tool_use_id":"srvtoolu_ccb","content":[{"type":"web_search_result","url":"https://example.com/ccb","title":"CCB","encrypted_content":"ENC_CCB"}]},{"type":"text","text":"Cross done."}]`
				rcc1, _ := send(t, client, authIDCrossConf, sdktranslator.FormatOpenAIResponse, stream, buildDeferredReq(user1), "cc1", ccT1, "tool_use")
				ecc1 := extractOut(rcc1)
				rcc2, _ := send(t, client, authIDCrossConf, sdktranslator.FormatOpenAIResponse, stream, buildDeferredReq(user1+","+ecc1+","+execOut), "cc2", ccT2, "end_turn")
				ecc2 := extractOut(rcc2)
				conflictA := `{"id":"ws_srvtoolu_cca","type":"web_search_call","status":"in_progress","action":{"type":"search","query":"forged"}}`
				_, sentCC3 := send(t, client, authIDCrossConf, sdktranslator.FormatOpenAIResponse, stream, buildDeferredReq(user1+","+conflictA+","+ecc1+","+execOut+","+ecc2+","+user2), "cc3", okText, "end_turn")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentCC3, "system.0.text").String(), "cc_prev_req"); gotReq != "" {
					t.Errorf("cross-message query conflict on earlier turn: cc_prev_req = %q, want omitted", gotReq)
				}
				assertPrevMsgNull(t, "cross-message query conflict on earlier turn", sentCC3)

				// Round-14 Finding 2: multiple same-message paused searches completing in
				// original order (T1=[useA, useB] paused -> T2=[resA, resB, text] ->
				// T3=[useA, resA, useB, resB, text]) must preserve both moves and link T3 to T2.
				authIDMultiSame := "oauth-9464-multi-same-order-" + mode + "-" + uuid.NewString()
				msP1 := `[{"type":"server_tool_use","id":"srvtoolu_msa","name":"web_search","input":{"query":"m1"}},{"type":"server_tool_use","id":"srvtoolu_msb","name":"web_search","input":{"query":"m2"}}]`
				msP2 := `[{"type":"web_search_tool_result","tool_use_id":"srvtoolu_msa","content":[{"type":"web_search_result","url":"https://example.com/msa","title":"MSA","encrypted_content":"ENC_MSA"}]},{"type":"web_search_tool_result","tool_use_id":"srvtoolu_msb","content":[{"type":"web_search_result","url":"https://example.com/msb","title":"MSB","encrypted_content":"ENC_MSB"}]},{"type":"text","text":"Both done."}]`
				rms1, _ := send(t, client, authIDMultiSame, sdktranslator.FormatOpenAIResponse, stream, buildReq(user1), "ms1", msP1, "pause_turn")
				ems1 := extractOut(rms1)
				rms2, _ := send(t, client, authIDMultiSame, sdktranslator.FormatOpenAIResponse, stream, buildReq(user1+","+ems1), "ms2", msP2, "end_turn")
				ems2 := extractOut(rms2)
				_, sentMS3 := send(t, client, authIDMultiSame, sdktranslator.FormatOpenAIResponse, stream, buildReq(user1+","+ems1+","+ems2+","+user2), "ms3", okText, "end_turn")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentMS3, "system.0.text").String(), "cc_prev_req"); gotReq != "req_ms2" {
					t.Errorf("multi same-message paused searches in original order T3: cc_prev_req = %q, want req_ms2", gotReq)
				}
				if gotMsg := ojson.GetBytes(sentMS3, "diagnostics.previous_message_id").String(); gotMsg != "msg_ms2" {
					t.Errorf("multi same-message paused searches in original order T3: previous_message_id = %q, want msg_ms2", gotMsg)
				}

				// Round-14 Finding 3: earlier assistant history hash must remain stable
				// when a later turn caches results under an ID that T1 emitted without results.
				authIDCacheDrift := "oauth-9464-cache-drift-" + mode + "-" + uuid.NewString()
				winMetaCD := `"client_metadata":{"x-codex-window-id":"win-9464-cd-` + mode + `"}`
				buildCDReq := func(items string) string {
					return `{"model":"claude-opus-5-6",` + winMetaCD + `,"input":[` + items + `]}`
				}
				cdT1 := `[{"type":"server_tool_use","id":"srvtoolu_cd","name":"web_search","input":{"query":"q1"}}]`
				cdT2 := `[{"type":"server_tool_use","id":"srvtoolu_cd","name":"web_search","input":{"query":"q2"}},{"type":"web_search_tool_result","tool_use_id":"srvtoolu_cd","content":[{"type":"web_search_result","url":"https://example.com/cd2","title":"CD2","encrypted_content":"ENC_CD2"}]},{"type":"text","text":"Second."}]`
				rcd1, _ := send(t, cacheClient, authIDCacheDrift, sdktranslator.FormatOpenAIResponse, stream, buildCDReq(user1), "cd1", cdT1, "end_turn")
				ecd1 := extractOut(rcd1)
				rcd2, _ := send(t, cacheClient, authIDCacheDrift, sdktranslator.FormatOpenAIResponse, stream, buildCDReq(user1+","+ecd1+","+user2), "cd2", cdT2, "end_turn")
				ecd2 := extractOut(rcd2)
				_, sentCD3 := send(t, cacheClient, authIDCacheDrift, sdktranslator.FormatOpenAIResponse, stream, buildCDReq(user1+","+ecd1+","+user2+","+ecd2+","+user3), "cd3", okText, "end_turn")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentCD3, "system.0.text").String(), "cc_prev_req"); gotReq != "req_cd2" {
					t.Errorf("earlier turn cache backfill drift T3: cc_prev_req = %q, want req_cd2", gotReq)
				}
				if gotMsg := ojson.GetBytes(sentCD3, "diagnostics.previous_message_id").String(); gotMsg != "msg_cd2" {
					t.Errorf("earlier turn cache backfill drift T3: previous_message_id = %q, want msg_cd2", gotMsg)
				}

				// Round-14 Finding 4: pause_turn continuation whose suffix ends with a
				// cache-backfilled search without results (T0 caches B; T1=[useA] paused;
				// T2=[resA, useB] end_turn; T3 echoes T1+T2 with B backfilled from cache).
				authIDContFB := "oauth-9464-cont-fallback-" + mode + "-" + uuid.NewString()
				winMetaCF := `"client_metadata":{"x-codex-window-id":"win-9464-cf-` + mode + `"}`
				buildCFReq := func(items string) string {
					return `{"model":"claude-opus-5-6",` + winMetaCF + `,"input":[` + items + `]}`
				}
				cfSeed := `[{"type":"server_tool_use","id":"srvtoolu_cfb","name":"web_search","input":{"query":"old_b"}},{"type":"web_search_tool_result","tool_use_id":"srvtoolu_cfb","content":[{"type":"web_search_result","url":"https://example.com/cfb","title":"CFB","encrypted_content":"ENC_CFB"}]},{"type":"text","text":"Seed."}]`
				cfP1 := `[{"type":"server_tool_use","id":"srvtoolu_cfa","name":"web_search","input":{"query":"a"}}]`
				cfP2 := `[{"type":"web_search_tool_result","tool_use_id":"srvtoolu_cfa","content":[{"type":"web_search_result","url":"https://example.com/cfa","title":"CFA","encrypted_content":"ENC_CFA"}]},{"type":"server_tool_use","id":"srvtoolu_cfb","name":"web_search","input":{"query":"new_b"}}]`
				rcf0, _ := send(t, cacheClient, authIDContFB, sdktranslator.FormatOpenAIResponse, stream, buildCFReq(user1), "cf0", cfSeed, "end_turn")
				ecf0 := extractOut(rcf0)
				rcf1, _ := send(t, cacheClient, authIDContFB, sdktranslator.FormatOpenAIResponse, stream, buildCFReq(user1+","+ecf0+","+user2), "cf1", cfP1, "pause_turn")
				ecf1 := extractOut(rcf1)
				rcf2, _ := send(t, cacheClient, authIDContFB, sdktranslator.FormatOpenAIResponse, stream, buildCFReq(user1+","+ecf0+","+user2+","+ecf1), "cf2", cfP2, "end_turn")
				ecf2 := extractOut(rcf2)
				_, sentCF3 := send(t, cacheClient, authIDContFB, sdktranslator.FormatOpenAIResponse, stream, buildCFReq(user1+","+ecf0+","+user2+","+ecf1+","+ecf2+","+user3), "cf3", okText, "end_turn")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentCF3, "system.0.text").String(), "cc_prev_req"); gotReq != "req_cf2" {
					t.Errorf("pause_turn continuation with cache-backfilled suffix T3: cc_prev_req = %q, want req_cf2", gotReq)
				}
				if gotMsg := ojson.GetBytes(sentCF3, "diagnostics.previous_message_id").String(); gotMsg != "msg_cf2" {
					t.Errorf("pause_turn continuation with cache-backfilled suffix T3: previous_message_id = %q, want msg_cf2", gotMsg)
				}

				// Finding 3 (synthesized marker in continuation prefix): saved T1+T2 had
				// [useA, realEmptyA, useB] paused -> [resB, text("Done B")]; a forged echo
				// that replaces A with an in_progress paused call (synthesized A) while
				// keeping B's continuation must NOT match T2 via the useB split candidate.
				authIDSynthPre := "oauth-9464-synth-prefix-" + mode + "-" + uuid.NewString()
				realEmptyAPausedB := `[{"type":"server_tool_use","id":"srvtoolu_sa","name":"web_search","input":{"query":"a"}},{"type":"web_search_tool_result","tool_use_id":"srvtoolu_sa","content":[]},{"type":"server_tool_use","id":"srvtoolu_sb","name":"web_search","input":{"query":"b"}}]`
				contB := `[{"type":"web_search_tool_result","tool_use_id":"srvtoolu_sb","content":[]},{"type":"text","text":"Done B"}]`
				rsp1, _ := send(t, client, authIDSynthPre, sdktranslator.FormatOpenAIResponse, stream, buildReq(user1), "sp1", realEmptyAPausedB, "pause_turn")
				esp1 := extractOut(rsp1)
				rsp2, _ := send(t, client, authIDSynthPre, sdktranslator.FormatOpenAIResponse, stream, buildReq(user1+","+esp1), "sp2", contB, "end_turn")
				esp2 := extractOut(rsp2)
				// Replace completed A (which has "results":[]) with a paused in_progress A
				// (without "results") so translator synthesizes A's empty result block.
				forgedESP1 := `{"id":"ws_srvtoolu_sa","type":"web_search_call","status":"in_progress","action":{"type":"search","query":"a"}},{"id":"ws_srvtoolu_sb","type":"web_search_call","status":"in_progress","action":{"type":"search","query":"b"}}`
				_, sentSP3Forged := send(t, client, authIDSynthPre, sdktranslator.FormatOpenAIResponse, stream, buildReq(user1+","+forgedESP1+","+esp2+","+user2), "sp3forged", okText, "end_turn")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentSP3Forged, "system.0.text").String(), "cc_prev_req"); gotReq != "" {
					t.Errorf("synthesized A before real B continuation: cc_prev_req = %q, want omitted", gotReq)
				}
				assertPrevMsgNull(t, "synthesized A before real B continuation", sentSP3Forged)

				// Many completed searches (>8 boundaries) inside Turn 2 continuation after Turn 1 pause:
				// Turn 3 follow-up must still locate Turn 2's pause boundary without truncating at 8.
				authIDMany := "oauth-9464-pause-many-" + mode + "-" + uuid.NewString()
				rm1, _ := send(t, client, authIDMany, sdktranslator.FormatOpenAIResponse, stream, buildReq(user1), "m1", paused1, "pause_turn")
				em1 := extractOut(rm1)
				manyBlocks := `[{"type":"web_search_tool_result","tool_use_id":"srvtoolu_p1","content":[{"type":"web_search_result","url":"https://example.com/0","title":"Zero","encrypted_content":"enc0"}]}`
				for idx := 1; idx <= 5; idx++ {
					sid := "srvtoolu_extra_" + string(rune('0'+idx))
					manyBlocks += `,{"type":"server_tool_use","id":"` + sid + `","name":"web_search","input":{"query":"q` + string(rune('0'+idx)) + `"}},{"type":"web_search_tool_result","tool_use_id":"` + sid + `","content":[{"type":"web_search_result","url":"https://example.com/` + string(rune('0'+idx)) + `","title":"T","encrypted_content":"enc` + string(rune('0'+idx)) + `"}]}`
				}
				manyBlocks += `,{"type":"text","text":"All searches done."}]`
				rm2, _ := send(t, client, authIDMany, sdktranslator.FormatOpenAIResponse, stream, buildReq(user1+","+em1), "m2", manyBlocks, "end_turn")
				em2 := extractOut(rm2)
				_, sentM3 := send(t, client, authIDMany, sdktranslator.FormatOpenAIResponse, stream, buildReq(user1+","+em1+","+em2+","+user2), "m3", okText, "end_turn")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentM3, "system.0.text").String(), "cc_prev_req"); gotReq != "req_m2" {
					t.Errorf("many-search pause turn 3: cc_prev_req = %q, want req_m2", gotReq)
				}
				if gotMsg := ojson.GetBytes(sentM3, "diagnostics.previous_message_id").String(); gotMsg != "msg_m2" {
					t.Errorf("many-search pause turn 3: previous_message_id = %q, want msg_m2", gotMsg)
				}
			})
		}
	})

	t.Run("openai_chat_extra_image_in_echo_does_not_match_plain_reply", func(t *testing.T) {
		helps.ResetClaudeDiagnosticsForTest()
		t.Cleanup(helps.ResetClaudeDiagnosticsForTest)
		client := NewClaudeExecutor(&config.Config{})
		authID := "oauth-9464-chat-extra-img-" + uuid.NewString()
		turn1 := `{"model":"claude-opus-5-6","messages":[{"role":"user","content":"Say fact."}]}`
		send(t, client, authID, sdktranslator.FormatOpenAI, false, turn1, "1", `[{"type":"text","text":"Fact"}]`, "")

		turn2WithImage := `{"model":"claude-opus-5-6","messages":[{"role":"user","content":"Say fact."},{"role":"assistant","content":[{"type":"text","text":"Fact"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}]},{"role":"user","content":"Next."}]}`
		_, sent2 := send(t, client, authID, sdktranslator.FormatOpenAI, false, turn2WithImage, "2", okText, "")
		if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sent2, "system.0.text").String(), "cc_prev_req"); gotReq != "" {
			t.Errorf("extra assistant image in OpenAI Chat echo: cc_prev_req = %q, want omitted", gotReq)
		}
		assertPrevMsgNull(t, "extra assistant image", sent2)

		// Dropped OpenAI Chat assistant parts (refusal content part or top-level refusal)
		// must also prevent falsely matching the plain-text reply "Fact".
		refusalPartReq := `{"model":"claude-opus-5-6","messages":[{"role":"user","content":"Say fact."},{"role":"assistant","content":[{"type":"text","text":"Fact"},{"type":"refusal","refusal":"Declined"}]},{"role":"user","content":"Next."}]}`
		_, sentRefPart := send(t, client, authID, sdktranslator.FormatOpenAI, false, refusalPartReq, "2refpart", okText, "")
		if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentRefPart, "system.0.text").String(), "cc_prev_req"); gotReq != "" {
			t.Errorf("OpenAI Chat dropped refusal content part: cc_prev_req = %q, want omitted", gotReq)
		}
		assertPrevMsgNull(t, "OpenAI Chat dropped refusal content part", sentRefPart)

		refusalFieldReq := `{"model":"claude-opus-5-6","messages":[{"role":"user","content":"Say fact."},{"role":"assistant","content":"Fact","refusal":"Declined"},{"role":"user","content":"Next."}]}`
		_, sentRefField := send(t, client, authID, sdktranslator.FormatOpenAI, false, refusalFieldReq, "2reffield", okText, "")
		if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentRefField, "system.0.text").String(), "cc_prev_req"); gotReq != "" {
			t.Errorf("OpenAI Chat dropped top-level refusal: cc_prev_req = %q, want omitted", gotReq)
		}
		assertPrevMsgNull(t, "OpenAI Chat dropped top-level refusal", sentRefField)

		// Legitimate Turn 2 followed by a Turn 3 that injects a dropped refusal into
		// the OLDER Turn 1 assistant message must change parentRequestHash and NOT inherit Turn 2.
		legitTurn2 := `{"model":"claude-opus-5-6","messages":[{"role":"user","content":"Say fact."},{"role":"assistant","content":"Fact"},{"role":"user","content":"Next."}]}`
		_, sentLegit2 := send(t, client, authID, sdktranslator.FormatOpenAI, false, legitTurn2, "2legit", okText, "")
		if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentLegit2, "system.0.text").String(), "cc_prev_req"); gotReq != "req_1" {
			t.Errorf("OpenAI Chat legitimate Turn 2 after refused probes: cc_prev_req = %q, want req_1", gotReq)
		}
		mutatedOlderTurn3 := `{"model":"claude-opus-5-6","messages":[{"role":"user","content":"Say fact."},{"role":"assistant","content":"Fact","refusal":"Tampered"},{"role":"user","content":"Next."},{"role":"assistant","content":"ok"},{"role":"user","content":"Final."}]}`
		_, sentOlder3 := send(t, client, authID, sdktranslator.FormatOpenAI, false, mutatedOlderTurn3, "3tamper", okText, "")
		if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentOlder3, "system.0.text").String(), "cc_prev_req"); gotReq != "" {
			t.Errorf("OpenAI Chat tampered older assistant refusal: cc_prev_req = %q, want omitted", gotReq)
		}
		assertPrevMsgNull(t, "OpenAI Chat tampered older assistant refusal", sentOlder3)

		// Empty user message between two assistant messages is dropped by
		// ClaudeMessageAccumulator, merging them into one assistant message; dropped
		// refusal on the second assistant message must attach to assistant 0 (not 1).
		authIDMerge := "oauth-9464-chat-empty-user-merge-" + uuid.NewString()
		send(t, client, authIDMerge, sdktranslator.FormatOpenAI, false, `{"model":"claude-opus-5-6","messages":[{"role":"user","content":"Say ab."}]}`, "m1", `[{"type":"text","text":"ab"}]`, "")
		mergedRefusalReq := `{"model":"claude-opus-5-6","messages":[{"role":"user","content":"Say ab."},{"role":"assistant","content":"a"},{"role":"user","content":""},{"role":"assistant","content":"b","refusal":"Declined"},{"role":"user","content":"Next."}]}`
		_, sentMergedRef := send(t, client, authIDMerge, sdktranslator.FormatOpenAI, false, mergedRefusalReq, "m2", okText, "")
		if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentMergedRef, "system.0.text").String(), "cc_prev_req"); gotReq != "" {
			t.Errorf("OpenAI Chat empty-user merged assistant refusal: cc_prev_req = %q, want omitted", gotReq)
		}
		assertPrevMsgNull(t, "OpenAI Chat empty-user merged assistant refusal", sentMergedRef)

		// Non-compat reasoning_content-only assistant message emits zero Claude blocks
		// and must not shift the ordinal of a following assistant message with refusal.
		authIDRC := "oauth-9464-chat-rc-ordinal-" + uuid.NewString()
		send(t, client, authIDRC, sdktranslator.FormatOpenAI, false, `{"model":"claude-opus-5-6","messages":[{"role":"user","content":"Start."}]}`, "rc1", `[{"type":"text","text":"Plain"}]`, "")
		rcRefusalReq := `{"model":"claude-opus-5-6","messages":[{"role":"user","content":"Start."},{"role":"assistant","content":null,"reasoning_content":"hidden"},{"role":"user","content":""},{"role":"assistant","content":"Plain","refusal":"Blocked"},{"role":"user","content":"Next."}]}`
		_, sentRCRef := send(t, client, authIDRC, sdktranslator.FormatOpenAI, false, rcRefusalReq, "rc2", okText, "")
		if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentRCRef, "system.0.text").String(), "cc_prev_req"); gotReq != "" {
			t.Errorf("OpenAI Chat non-compat reasoning_content ordinal shift: cc_prev_req = %q, want omitted", gotReq)
		}
		assertPrevMsgNull(t, "OpenAI Chat non-compat reasoning_content ordinal shift", sentRCRef)

		// Standalone refusal-only assistant message (emitting zero Claude blocks)
		// must be hashed at its non-system position so a full replay matches its
		// parentRequestHash while a history omitting the refusal does NOT match.
		authIDOrphan := "oauth-9464-chat-orphan-refusal-" + uuid.NewString()
		orphanTurn1 := `{"model":"claude-opus-5-6","messages":[{"role":"user","content":"Hi"},{"role":"assistant","content":null,"refusal":"Policy"},{"role":"user","content":"Explain."}]}`
		send(t, client, authIDOrphan, sdktranslator.FormatOpenAI, false, orphanTurn1, "o1", okText, "")
		orphanTurn2Same := `{"model":"claude-opus-5-6","messages":[{"role":"user","content":"Hi"},{"role":"assistant","content":null,"refusal":"Policy"},{"role":"user","content":"Explain."},{"role":"assistant","content":"ok"},{"role":"user","content":"More."}]}`
		_, sentOrphanSame := send(t, client, authIDOrphan, sdktranslator.FormatOpenAI, false, orphanTurn2Same, "o2same", okText, "")
		if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentOrphanSame, "system.0.text").String(), "cc_prev_req"); gotReq != "req_o1" {
			t.Errorf("OpenAI Chat orphan refusal exact replay: cc_prev_req = %q, want req_o1", gotReq)
		}
		if gotMsg := ojson.GetBytes(sentOrphanSame, "diagnostics.previous_message_id").String(); gotMsg != "msg_o1" {
			t.Errorf("OpenAI Chat orphan refusal exact replay: previous_message_id = %q, want msg_o1", gotMsg)
		}
		orphanTurn2Missing := `{"model":"claude-opus-5-6","messages":[{"role":"user","content":"Hi"},{"role":"user","content":"Explain."},{"role":"assistant","content":"ok"},{"role":"user","content":"More."}]}`
		_, sentOrphanMissing := send(t, client, authIDOrphan, sdktranslator.FormatOpenAI, false, orphanTurn2Missing, "o2miss", okText, "")
		if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentOrphanMissing, "system.0.text").String(), "cc_prev_req"); gotReq != "" {
			t.Errorf("OpenAI Chat orphan refusal omitted history: cc_prev_req = %q, want omitted", gotReq)
		}
		assertPrevMsgNull(t, "OpenAI Chat orphan refusal omitted history", sentOrphanMissing)

		// Finding 1: a dropped refusal-only assistant message AFTER an earlier assistant
		// reply ([U1, A1, U2, refusal-only, U3]) is the true latest assistant turn, so
		// the request must NOT inherit A1's predecessor IDs.
		authIDTrailingOrphan := "oauth-9464-chat-trailing-orphan-" + uuid.NewString()
		send(t, client, authIDTrailingOrphan, sdktranslator.FormatOpenAI, false, `{"model":"claude-opus-5-6","messages":[{"role":"user","content":"U1"}]}`, "to1", `[{"type":"text","text":"A1"}]`, "")
		trailingOrphanReq := `{"model":"claude-opus-5-6","messages":[{"role":"user","content":"U1"},{"role":"assistant","content":"A1"},{"role":"user","content":"U2"},{"role":"assistant","content":null,"refusal":"Blocked"},{"role":"user","content":"U3"}]}`
		_, sentTrailingOrphan := send(t, client, authIDTrailingOrphan, sdktranslator.FormatOpenAI, false, trailingOrphanReq, "to2", okText, "")
		if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentTrailingOrphan, "system.0.text").String(), "cc_prev_req"); gotReq != "" {
			t.Errorf("OpenAI Chat dropped latest assistant refusal must not inherit A1: cc_prev_req = %q, want omitted", gotReq)
		}
		assertPrevMsgNull(t, "OpenAI Chat dropped latest assistant refusal", sentTrailingOrphan)

		// Finding 2: orphan refusal at different positions inside merged user turns
		// ([U1, refusal, U2, U3] vs [U1, U2, refusal, U3]) must produce distinct hashes
		// and never cross-link.
		authIDOrphanPos := "oauth-9464-chat-orphan-pos-" + uuid.NewString()
		posTurn1 := `{"model":"claude-opus-5-6","messages":[{"role":"user","content":"U1"},{"role":"assistant","content":null,"refusal":"R"},{"role":"user","content":"U2"},{"role":"user","content":"U3"}]}`
		send(t, client, authIDOrphanPos, sdktranslator.FormatOpenAI, false, posTurn1, "op1", okText, "")
		posTurn2Shifted := `{"model":"claude-opus-5-6","messages":[{"role":"user","content":"U1"},{"role":"user","content":"U2"},{"role":"assistant","content":null,"refusal":"R"},{"role":"user","content":"U3"},{"role":"assistant","content":"ok"},{"role":"user","content":"U4"}]}`
		_, sentPosShifted := send(t, client, authIDOrphanPos, sdktranslator.FormatOpenAI, false, posTurn2Shifted, "op2shift", okText, "")
		if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentPosShifted, "system.0.text").String(), "cc_prev_req"); gotReq != "" {
			t.Errorf("OpenAI Chat shifted orphan position inside merged user turn: cc_prev_req = %q, want omitted", gotReq)
		}
		assertPrevMsgNull(t, "OpenAI Chat shifted orphan position inside merged user turn", sentPosShifted)

		// Finding 4: attached dropped refusal at different offsets inside merged
		// assistant turns ([A("a"), A(refusal:"R"), A("b")] vs [A("a"), A("b"), A(refusal:"R")])
		// must produce distinct history hashes and never cross-link.
		authIDAssistPos := "oauth-9464-chat-assist-ref-pos-" + uuid.NewString()
		assistPosTurn1 := `{"model":"claude-opus-5-6","messages":[{"role":"user","content":"U1"},{"role":"assistant","content":"a"},{"role":"assistant","content":null,"refusal":"R"},{"role":"assistant","content":"b"},{"role":"user","content":"U2"}]}`
		send(t, client, authIDAssistPos, sdktranslator.FormatOpenAI, false, assistPosTurn1, "ap1", okText, "")
		assistPosTurn2Shifted := `{"model":"claude-opus-5-6","messages":[{"role":"user","content":"U1"},{"role":"assistant","content":"a"},{"role":"assistant","content":"b"},{"role":"assistant","content":null,"refusal":"R"},{"role":"user","content":"U2"},{"role":"assistant","content":"ok"},{"role":"user","content":"U3"}]}`
		_, sentAssistPosShifted := send(t, client, authIDAssistPos, sdktranslator.FormatOpenAI, false, assistPosTurn2Shifted, "ap2shift", okText, "")
		if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentAssistPosShifted, "system.0.text").String(), "cc_prev_req"); gotReq != "" {
			t.Errorf("OpenAI Chat shifted attached refusal inside merged assistant turn: cc_prev_req = %q, want omitted", gotReq)
		}
		assertPrevMsgNull(t, "OpenAI Chat shifted attached refusal inside merged assistant turn", sentAssistPosShifted)
		assistPosTurn2Same := `{"model":"claude-opus-5-6","messages":[{"role":"user","content":"U1"},{"role":"assistant","content":"a"},{"role":"assistant","content":null,"refusal":"R"},{"role":"assistant","content":"b"},{"role":"user","content":"U2"},{"role":"assistant","content":"ok"},{"role":"user","content":"U3"}]}`
		_, sentAssistPosSame := send(t, client, authIDAssistPos, sdktranslator.FormatOpenAI, false, assistPosTurn2Same, "ap2same", okText, "")
		if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentAssistPosSame, "system.0.text").String(), "cc_prev_req"); gotReq != "req_ap1" {
			t.Errorf("OpenAI Chat exact attached refusal replay: cc_prev_req = %q, want req_ap1", gotReq)
		}

		// Intra-message dropped refusal part position ([text("a"), refusal("R"), text("b")]
		// vs [text("a"), text("b"), refusal("R")]) must produce distinct hashes and never cross-link.
		authIDIntraPart := "oauth-9464-chat-intra-part-pos-" + uuid.NewString()
		intraTurn1 := `{"model":"claude-opus-5-6","messages":[{"role":"user","content":"U1"},{"role":"assistant","content":[{"type":"text","text":"a"},{"type":"refusal","refusal":"R"},{"type":"text","text":"b"}]},{"role":"user","content":"U2"}]}`
		send(t, client, authIDIntraPart, sdktranslator.FormatOpenAI, false, intraTurn1, "ip1", okText, "")
		intraTurn2Shifted := `{"model":"claude-opus-5-6","messages":[{"role":"user","content":"U1"},{"role":"assistant","content":[{"type":"text","text":"a"},{"type":"text","text":"b"},{"type":"refusal","refusal":"R"}]},{"role":"user","content":"U2"},{"role":"assistant","content":"ok"},{"role":"user","content":"U3"}]}`
		_, sentIntraShifted := send(t, client, authIDIntraPart, sdktranslator.FormatOpenAI, false, intraTurn2Shifted, "ip2shift", okText, "")
		if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentIntraShifted, "system.0.text").String(), "cc_prev_req"); gotReq != "" {
			t.Errorf("OpenAI Chat shifted intra-message refusal part: cc_prev_req = %q, want omitted", gotReq)
		}
		assertPrevMsgNull(t, "OpenAI Chat shifted intra-message refusal part", sentIntraShifted)
		intraTurn2Same := `{"model":"claude-opus-5-6","messages":[{"role":"user","content":"U1"},{"role":"assistant","content":[{"type":"text","text":"a"},{"type":"refusal","refusal":"R"},{"type":"text","text":"b"}]},{"role":"user","content":"U2"},{"role":"assistant","content":"ok"},{"role":"user","content":"U3"}]}`
		_, sentIntraSame := send(t, client, authIDIntraPart, sdktranslator.FormatOpenAI, false, intraTurn2Same, "ip2same", okText, "")
		if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentIntraSame, "system.0.text").String(), "cc_prev_req"); gotReq != "req_ip1" {
			t.Errorf("OpenAI Chat exact intra-message refusal part replay: cc_prev_req = %q, want req_ip1", gotReq)
		}

		// Same BlockOffset=1 & PartOffset=2 & merged text "abc", different text split
		// ([text("a"), refusal("R"), text("bc")] vs [text("ab"), refusal("R"), text("c")]):
		// TextOffset (1 vs 2) must prevent cross-linking.
		authIDTextSplit := "oauth-9464-chat-text-offset-split-" + uuid.NewString()
		splitTurn1 := `{"model":"claude-opus-5-6","messages":[{"role":"user","content":"U1"},{"role":"assistant","content":[{"type":"text","text":"a"},{"type":"refusal","refusal":"R"},{"type":"text","text":"bc"}]},{"role":"user","content":"U2"}]}`
		send(t, client, authIDTextSplit, sdktranslator.FormatOpenAI, false, splitTurn1, "ts1", okText, "")
		splitTurn2Moved := `{"model":"claude-opus-5-6","messages":[{"role":"user","content":"U1"},{"role":"assistant","content":[{"type":"text","text":"ab"},{"type":"refusal","refusal":"R"},{"type":"text","text":"c"}]},{"role":"user","content":"U2"},{"role":"assistant","content":"ok"},{"role":"user","content":"U3"}]}`
		_, sentSplitMoved := send(t, client, authIDTextSplit, sdktranslator.FormatOpenAI, false, splitTurn2Moved, "ts2move", okText, "")
		if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentSplitMoved, "system.0.text").String(), "cc_prev_req"); gotReq != "" {
			t.Errorf("OpenAI Chat moved refusal text-byte offset: cc_prev_req = %q, want omitted", gotReq)
		}
		assertPrevMsgNull(t, "OpenAI Chat moved refusal text-byte offset", sentSplitMoved)
		splitTurn2Same := `{"model":"claude-opus-5-6","messages":[{"role":"user","content":"U1"},{"role":"assistant","content":[{"type":"text","text":"a"},{"type":"refusal","refusal":"R"},{"type":"text","text":"bc"}]},{"role":"user","content":"U2"},{"role":"assistant","content":"ok"},{"role":"user","content":"U3"}]}`
		_, sentSplitSame := send(t, client, authIDTextSplit, sdktranslator.FormatOpenAI, false, splitTurn2Same, "ts2same", okText, "")
		if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentSplitSame, "system.0.text").String(), "cc_prev_req"); gotReq != "req_ts1" {
			t.Errorf("OpenAI Chat exact refusal text-byte offset replay: cc_prev_req = %q, want req_ts1", gotReq)
		}

		// Merged consecutive assistant messages with refusal at start of 2nd message:
		// A("a") + A([refusal("R"), text("bc")]) vs A("ab") + A([refusal("R"), text("c")])
		// both merge to "abc", so absolute merged TextOffset (1 vs 2) must distinguish them.
		authIDMergedSplit := "oauth-9464-chat-merged-abs-offset-" + uuid.NewString()
		msTurn1 := `{"model":"claude-opus-5-6","messages":[{"role":"user","content":"U1"},{"role":"assistant","content":"a"},{"role":"assistant","content":[{"type":"refusal","refusal":"R"},{"type":"text","text":"bc"}]},{"role":"user","content":"U2"}]}`
		send(t, client, authIDMergedSplit, sdktranslator.FormatOpenAI, false, msTurn1, "ms1", okText, "")
		msTurn2Shifted := `{"model":"claude-opus-5-6","messages":[{"role":"user","content":"U1"},{"role":"assistant","content":"ab"},{"role":"assistant","content":[{"type":"refusal","refusal":"R"},{"type":"text","text":"c"}]},{"role":"user","content":"U2"},{"role":"assistant","content":"ok"},{"role":"user","content":"U3"}]}`
		_, sentMSShifted := send(t, client, authIDMergedSplit, sdktranslator.FormatOpenAI, false, msTurn2Shifted, "ms2shift", okText, "")
		if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentMSShifted, "system.0.text").String(), "cc_prev_req"); gotReq != "" {
			t.Errorf("OpenAI Chat merged assistant refusal moved across message boundary: cc_prev_req = %q, want omitted", gotReq)
		}
		assertPrevMsgNull(t, "OpenAI Chat merged assistant refusal moved across message boundary", sentMSShifted)
		msTurn2Same := `{"model":"claude-opus-5-6","messages":[{"role":"user","content":"U1"},{"role":"assistant","content":"a"},{"role":"assistant","content":[{"type":"refusal","refusal":"R"},{"type":"text","text":"bc"}]},{"role":"user","content":"U2"},{"role":"assistant","content":"ok"},{"role":"user","content":"U3"}]}`
		_, sentMSSame := send(t, client, authIDMergedSplit, sdktranslator.FormatOpenAI, false, msTurn2Same, "ms2same", okText, "")
		if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentMSSame, "system.0.text").String(), "cc_prev_req"); gotReq != "req_ms1" {
			t.Errorf("OpenAI Chat merged assistant exact refusal replay: cc_prev_req = %q, want req_ms1", gotReq)
		}
	})

	t.Run("source_and_response_format_mismatch_preserves_tool_use_lineage", func(t *testing.T) {
		for _, stream := range []bool{false, true} {
			mode := "execute"
			if stream {
				mode = "stream"
			}
			t.Run(mode, func(t *testing.T) {
				helps.ResetClaudeDiagnosticsForTest()
				t.Cleanup(helps.ResetClaudeDiagnosticsForTest)
				client := NewClaudeExecutor(&config.Config{})
				authID := "oauth-9464-cross-fmt-" + mode + "-" + uuid.NewString()
				turn1 := `{"model":"claude-opus-5-6","messages":[{"role":"user","content":"Call tool."}]}`
				toolContent := `[{"type":"text","text":"Look "},{"type":"tool_use","id":"call_1","name":"lookup","input":{"q":"go"}},{"type":"text","text":"up"}]`
				sendCustom(t, client, authID, sdktranslator.FormatOpenAI, sdktranslator.FormatClaude, stream, turn1, "1", toolContent, "tool_use", "")

				turn2 := `{"model":"claude-opus-5-6","messages":[{"role":"user","content":"Call tool."},{"role":"assistant","content":"Look up","tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{\"q\":\"go\"}"}}]},{"role":"tool","tool_call_id":"call_1","content":"done"}]}`
				_, sent2 := sendCustom(t, client, authID, sdktranslator.FormatOpenAI, sdktranslator.FormatClaude, stream, turn2, "2", okText, "end_turn", "")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sent2, "system.0.text").String(), "cc_prev_req"); gotReq != "req_1" {
					t.Errorf("OpenAI->Claude cross-format tool_use: cc_prev_req = %q, want req_1", gotReq)
				}
				if gotMsg := ojson.GetBytes(sent2, "diagnostics.previous_message_id").String(); gotMsg != "msg_1" {
					t.Errorf("OpenAI->Claude cross-format tool_use: previous_message_id = %q, want msg_1", gotMsg)
				}

				// SourceFormat=OpenAIResponse, ResponseFormat=OpenAI: Turn 1 leaves as OpenAI Chat
				// (merging text around tool_use), Turn 2 echoes merged text + function_call via Responses.
				authIDRespChat := "oauth-9464-resp-chat-" + mode + "-" + uuid.NewString()
				rTurn1 := `{"model":"claude-opus-5-6","input":[{"role":"user","content":"Call tool."}]}`
				sendCustom(t, client, authIDRespChat, sdktranslator.FormatOpenAIResponse, sdktranslator.FormatOpenAI, stream, rTurn1, "r1", toolContent, "tool_use", "")
				rTurn2 := `{"model":"claude-opus-5-6","input":[{"role":"user","content":"Call tool."},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Look up"}]},{"type":"function_call","call_id":"call_1","name":"lookup","arguments":"{\"q\":\"go\"}"},{"type":"function_call_output","call_id":"call_1","output":"done"}]}`
				_, sentR2 := sendCustom(t, client, authIDRespChat, sdktranslator.FormatOpenAIResponse, sdktranslator.FormatOpenAI, stream, rTurn2, "r2", okText, "end_turn", "")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentR2, "system.0.text").String(), "cc_prev_req"); gotReq != "req_r1" {
					t.Errorf("Responses->OpenAI cross-format tool_use: cc_prev_req = %q, want req_r1", gotReq)
				}
				if gotMsg := ojson.GetBytes(sentR2, "diagnostics.previous_message_id").String(); gotMsg != "msg_r1" {
					t.Errorf("Responses->OpenAI cross-format tool_use: previous_message_id = %q, want msg_r1", gotMsg)
				}

				// Turn 1 Claude->Claude returns citation doc A; Turn 2 Claude->OpenAI echoes doc B:
				// changing Turn 2's desired response format must NOT disable detail checking on lookup.
				authIDCitCross := "oauth-9464-cit-cross-" + mode + "-" + uuid.NewString()
				cTurn1 := `{"model":"claude-opus-5-6","max_tokens":64,"messages":[{"role":"user","content":"Cite."}]}`
				docA := `[{"type":"text","text":"Fact","citations":[{"type":"char_location","document_index":0,"cited_text":"doc A"}]}]`
				docB := `[{"type":"text","text":"Fact","citations":[{"type":"char_location","document_index":0,"cited_text":"doc B"}]}]`
				sendCustom(t, client, authIDCitCross, sdktranslator.FormatClaude, sdktranslator.FormatClaude, stream, cTurn1, "cA", docA, "end_turn", "")
				cTurn2 := `{"model":"claude-opus-5-6","max_tokens":64,"messages":[{"role":"user","content":"Cite."},{"role":"assistant","content":` + docB + `},{"role":"user","content":"Next."}]}`
				_, sentC2 := sendCustom(t, client, authIDCitCross, sdktranslator.FormatClaude, sdktranslator.FormatOpenAI, stream, cTurn2, "cB", okText, "end_turn", "")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentC2, "system.0.text").String(), "cc_prev_req"); gotReq != "" {
					t.Errorf("Claude->OpenAI mismatched citation: cc_prev_req = %q, want omitted", gotReq)
				}
				assertPrevMsgNull(t, "Claude->OpenAI mismatched citation", sentC2)

				// Turn 1 Claude->OpenAIResponse returns citation doc A; Turn 2 Claude->Claude echoes
				// explicit conflicting citation doc B: must NOT bypass detail conflict check.
				authIDRespCit := "oauth-9464-resp-cit-conflict-" + mode + "-" + uuid.NewString()
				sendCustom(t, client, authIDRespCit, sdktranslator.FormatClaude, sdktranslator.FormatOpenAIResponse, stream, cTurn1, "rcA", docA, "end_turn", "")
				_, sentRC2 := sendCustom(t, client, authIDRespCit, sdktranslator.FormatClaude, sdktranslator.FormatClaude, stream, cTurn2, "rcB", okText, "end_turn", "")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentRC2, "system.0.text").String(), "cc_prev_req"); gotReq != "" {
					t.Errorf("Claude/Responses->Claude conflicting citation: cc_prev_req = %q, want omitted", gotReq)
				}
				assertPrevMsgNull(t, "Claude/Responses->Claude conflicting citation", sentRC2)

				// Turn 2 identical retry with changed ResponseFormat (Claude -> OpenAI) for plain "ok"
				// must still deduplicate in place so Turn 3 retry keeps req_p2 / msg_p2.
				authIDRetryFmt := "oauth-9464-retry-respfmt-" + mode + "-" + uuid.NewString()
				const nextTurn = `,{"role":"assistant","content":"ok"},{"role":"user","content":"Continue."}`
				pTurn1 := `{"model":"claude-opus-5-6","max_tokens":64,"messages":[{"role":"user","content":"Start."}]}`
				pTurn2 := `{"model":"claude-opus-5-6","max_tokens":64,"messages":[{"role":"user","content":"Start."}` + nextTurn + `]}`
				pTurn3 := `{"model":"claude-opus-5-6","max_tokens":64,"messages":[{"role":"user","content":"Start."}` + nextTurn + nextTurn + `]}`
				sendCustom(t, client, authIDRetryFmt, sdktranslator.FormatClaude, sdktranslator.FormatClaude, stream, pTurn1, "p1", okText, "end_turn", "")
				sendCustom(t, client, authIDRetryFmt, sdktranslator.FormatClaude, sdktranslator.FormatClaude, stream, pTurn2, "p2", okText, "end_turn", "")
				sendCustom(t, client, authIDRetryFmt, sdktranslator.FormatClaude, sdktranslator.FormatClaude, stream, pTurn3, "p3", okText, "end_turn", "")
				// Retry Turn 2 with ResponseFormat switched to OpenAI.
				sendCustom(t, client, authIDRetryFmt, sdktranslator.FormatClaude, sdktranslator.FormatOpenAI, stream, pTurn2, "p2retry", okText, "end_turn", "")
				_, sentP3Retry := sendCustom(t, client, authIDRetryFmt, sdktranslator.FormatClaude, sdktranslator.FormatClaude, stream, pTurn3, "p3retry", okText, "end_turn", "")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentP3Retry, "system.0.text").String(), "cc_prev_req"); gotReq != "req_p2" {
					t.Errorf("Turn 3 retry after cross-format parent retry: cc_prev_req = %q, want req_p2", gotReq)
				}
				if gotMsg := ojson.GetBytes(sentP3Retry, "diagnostics.previous_message_id").String(); gotMsg != "msg_p2" {
					t.Errorf("Turn 3 retry after cross-format parent retry: previous_message_id = %q, want msg_p2", gotMsg)
				}

				// Cited parent reply retried across ResponseFormat (Claude -> OpenAIResponse) with
				// identical text + citation must deduplicate in place so Turn 3 retry keeps req_cf2 / msg_cf2.
				authIDCitedRetryFmt := "oauth-9464-cited-retry-respfmt-" + mode + "-" + uuid.NewString()
				cfTurn1 := `{"model":"claude-opus-5-6","max_tokens":64,"messages":[{"role":"user","content":"Cite it."}]}`
				cfTurn2 := `{"model":"claude-opus-5-6","max_tokens":64,"messages":[{"role":"user","content":"Cite it."},{"role":"assistant","content":"ok"},{"role":"user","content":"Source please."}]}`
				cfTurn3 := `{"model":"claude-opus-5-6","max_tokens":64,"messages":[{"role":"user","content":"Cite it."},{"role":"assistant","content":"ok"},{"role":"user","content":"Source please."},{"role":"assistant","content":` + docA + `},{"role":"user","content":"Confirm."}]}`
				sendCustom(t, client, authIDCitedRetryFmt, sdktranslator.FormatClaude, sdktranslator.FormatClaude, stream, cfTurn1, "cf1", okText, "end_turn", "")
				sendCustom(t, client, authIDCitedRetryFmt, sdktranslator.FormatClaude, sdktranslator.FormatClaude, stream, cfTurn2, "cf2", docA, "end_turn", "")
				sendCustom(t, client, authIDCitedRetryFmt, sdktranslator.FormatClaude, sdktranslator.FormatClaude, stream, cfTurn3, "cf3", okText, "end_turn", "")
				sendCustom(t, client, authIDCitedRetryFmt, sdktranslator.FormatClaude, sdktranslator.FormatOpenAIResponse, stream, cfTurn2, "cf2retry", docA, "end_turn", "")
				_, sentCF3Retry := sendCustom(t, client, authIDCitedRetryFmt, sdktranslator.FormatClaude, sdktranslator.FormatClaude, stream, cfTurn3, "cf3retry", okText, "end_turn", "")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentCF3Retry, "system.0.text").String(), "cc_prev_req"); gotReq != "req_cf2" {
					t.Errorf("Turn 3 retry after cited cross-format parent retry: cc_prev_req = %q, want req_cf2", gotReq)
				}
				if gotMsg := ojson.GetBytes(sentCF3Retry, "diagnostics.previous_message_id").String(); gotMsg != "msg_cf2" {
					t.Errorf("Turn 3 retry after cited cross-format parent retry: previous_message_id = %q, want msg_cf2", gotMsg)
				}

				// Responses requests that preserve explicit annotations (with encrypted_index)
				// must match identical citations and reject conflicting citations (IDX_B vs IDX_A).
				authIDRespAnnot := "oauth-9464-resp-annot-cit-" + mode + "-" + uuid.NewString()
				respCitedContent := `[{"type":"server_tool_use","id":"srvtoolu_c1","name":"web_search","input":{"query":"fact"}},{"type":"web_search_tool_result","tool_use_id":"srvtoolu_c1","content":[{"type":"web_search_result","url":"https://example.com/a","title":"A","encrypted_content":"ENC_A"}]},{"type":"text","text":"Cited answer.","citations":[{"type":"web_search_result_location","url":"https://example.com/a","title":"A","cited_text":"Cited answer.","encrypted_index":"IDX_A"}]}]`
				respUser1 := `{"type":"message","role":"user","content":[{"type":"input_text","text":"Search cited fact."}]}`
				respUser2 := `{"type":"message","role":"user","content":[{"type":"input_text","text":"Follow up."}]}`
				rAnn1, _ := send(t, client, authIDRespAnnot, sdktranslator.FormatOpenAIResponse, stream, `{"model":"claude-opus-5-6","input":[`+respUser1+`]}`, "ra1", respCitedContent, "end_turn")
				var annEcho string
				if stream {
					annEcho = parseOpenAIResponsesStreamEcho(t, rAnn1)
				} else {
					out := strings.TrimSpace(ojson.GetBytes(rAnn1, "output").Raw)
					annEcho = strings.TrimSuffix(strings.TrimPrefix(out, "["), "]")
				}
				// Same citation IDX_A matches req_ra1 / msg_ra1.
				_, sentRA2Same := send(t, client, authIDRespAnnot, sdktranslator.FormatOpenAIResponse, stream, `{"model":"claude-opus-5-6","input":[`+respUser1+`,`+annEcho+`,`+respUser2+`]}`, "ra2same", okText, "end_turn")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentRA2Same, "system.0.text").String(), "cc_prev_req"); gotReq != "req_ra1" {
					t.Errorf("Responses matching citation IDX_A: cc_prev_req = %q, want req_ra1", gotReq)
				}
				if gotMsg := ojson.GetBytes(sentRA2Same, "diagnostics.previous_message_id").String(); gotMsg != "msg_ra1" {
					t.Errorf("Responses matching citation IDX_A: previous_message_id = %q, want msg_ra1", gotMsg)
				}
				// Mutated explicit citation IDX_B must NOT match req_ra1 / msg_ra1.
				mutatedEcho := strings.Replace(annEcho, "IDX_A", "IDX_B", 1)
				if mutatedEcho == annEcho {
					t.Fatalf("expected Responses output to preserve encrypted_index IDX_A, got: %s", annEcho)
				}
				_, sentRA2Diff := send(t, client, authIDRespAnnot, sdktranslator.FormatOpenAIResponse, stream, `{"model":"claude-opus-5-6","input":[`+respUser1+`,`+mutatedEcho+`,`+respUser2+`]}`, "ra2diff", okText, "end_turn")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentRA2Diff, "system.0.text").String(), "cc_prev_req"); gotReq != "" {
					t.Errorf("Responses conflicting citation IDX_B: cc_prev_req = %q, want omitted", gotReq)
				}
				assertPrevMsgNull(t, "Responses conflicting citation IDX_B", sentRA2Diff)

				// Adjacent text blocks merged by Responses ([text("Intro "), text("Fact.", citations:[IDX_M1])]
				// -> "Intro Fact." + annotations:[IDX_M1]) must still match verbatim on Responses echo,
				// while mutating IDX_M1 -> IDX_M2 must still be rejected.
				authIDRespMerge := "oauth-9464-resp-merge-cit-" + mode + "-" + uuid.NewString()
				respMergedContent := `[{"type":"server_tool_use","id":"srvtoolu_m1","name":"web_search","input":{"query":"merge"}},{"type":"web_search_tool_result","tool_use_id":"srvtoolu_m1","content":[{"type":"web_search_result","url":"https://example.com/m","title":"M","encrypted_content":"ENC_M"}]},{"type":"text","text":"Intro "},{"type":"text","text":"Fact.","citations":[{"type":"web_search_result_location","url":"https://example.com/m","title":"M","cited_text":"Fact.","encrypted_index":"IDX_M1"}]}]`
				rM1, _ := send(t, client, authIDRespMerge, sdktranslator.FormatOpenAIResponse, stream, `{"model":"claude-opus-5-6","input":[`+respUser1+`]}`, "rm1", respMergedContent, "end_turn")
				var mergeEcho string
				if stream {
					mergeEcho = parseOpenAIResponsesStreamEcho(t, rM1)
				} else {
					out := strings.TrimSpace(ojson.GetBytes(rM1, "output").Raw)
					mergeEcho = strings.TrimSuffix(strings.TrimPrefix(out, "["), "]")
				}
				_, sentRM2Same := send(t, client, authIDRespMerge, sdktranslator.FormatOpenAIResponse, stream, `{"model":"claude-opus-5-6","input":[`+respUser1+`,`+mergeEcho+`,`+respUser2+`]}`, "rm2same", okText, "end_turn")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentRM2Same, "system.0.text").String(), "cc_prev_req"); gotReq != "req_rm1" {
					t.Errorf("Responses merged cited text exact echo: cc_prev_req = %q, want req_rm1 (echo=%s)", gotReq, mergeEcho)
				}
				if gotMsg := ojson.GetBytes(sentRM2Same, "diagnostics.previous_message_id").String(); gotMsg != "msg_rm1" {
					t.Errorf("Responses merged cited text exact echo: previous_message_id = %q, want msg_rm1", gotMsg)
				}
				mutatedMergeEcho := strings.Replace(mergeEcho, "IDX_M1", "IDX_M2", 1)
				_, sentRM2Diff := send(t, client, authIDRespMerge, sdktranslator.FormatOpenAIResponse, stream, `{"model":"claude-opus-5-6","input":[`+respUser1+`,`+mutatedMergeEcho+`,`+respUser2+`]}`, "rm2diff", okText, "end_turn")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentRM2Diff, "system.0.text").String(), "cc_prev_req"); gotReq != "" {
					t.Errorf("Responses merged cited text mutated IDX_M2: cc_prev_req = %q, want omitted", gotReq)
				}
				assertPrevMsgNull(t, "Responses merged cited text mutated IDX_M2", sentRM2Diff)

				// Mixed turn with one result-backed search + one empty-result search + citation:
				// translator strips citations for Anthropic, but continuity must still verify
				// pre-strip explicit citations (matching IDX_S1, rejecting mutated IDX_S2).
				authIDRespStrip := "oauth-9464-resp-strip-cit-" + mode + "-" + uuid.NewString()
				respMixedContent := `[{"type":"server_tool_use","id":"srvtoolu_s1","name":"web_search","input":{"query":"q1"}},{"type":"web_search_tool_result","tool_use_id":"srvtoolu_s1","content":[{"type":"web_search_result","url":"https://example.com/s1","title":"S1","encrypted_content":"ENC_S1"}]},{"type":"server_tool_use","id":"srvtoolu_s2","name":"web_search","input":{"query":"q2"}},{"type":"web_search_tool_result","tool_use_id":"srvtoolu_s2","content":[]},{"type":"text","text":"Combined.","citations":[{"type":"web_search_result_location","url":"https://example.com/s1","title":"S1","cited_text":"Combined.","encrypted_index":"IDX_S1"}]}]`
				rS1, _ := send(t, client, authIDRespStrip, sdktranslator.FormatOpenAIResponse, stream, `{"model":"claude-opus-5-6","input":[`+respUser1+`]}`, "rs1", respMixedContent, "end_turn")
				var mixedEcho string
				if stream {
					mixedEcho = parseOpenAIResponsesStreamEcho(t, rS1)
				} else {
					out := strings.TrimSpace(ojson.GetBytes(rS1, "output").Raw)
					mixedEcho = strings.TrimSuffix(strings.TrimPrefix(out, "["), "]")
				}
				_, sentRS2Same := send(t, client, authIDRespStrip, sdktranslator.FormatOpenAIResponse, stream, `{"model":"claude-opus-5-6","input":[`+respUser1+`,`+mixedEcho+`,`+respUser2+`]}`, "rs2same", okText, "end_turn")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentRS2Same, "system.0.text").String(), "cc_prev_req"); gotReq != "req_rs1" {
					t.Errorf("Responses pre-strip citation exact IDX_S1: cc_prev_req = %q, want req_rs1", gotReq)
				}
				mutatedMixedEcho := strings.Replace(mixedEcho, "IDX_S1", "IDX_S2", 1)
				_, sentRS2Diff := send(t, client, authIDRespStrip, sdktranslator.FormatOpenAIResponse, stream, `{"model":"claude-opus-5-6","input":[`+respUser1+`,`+mutatedMixedEcho+`,`+respUser2+`]}`, "rs2diff", okText, "end_turn")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentRS2Diff, "system.0.text").String(), "cc_prev_req"); gotReq != "" {
					t.Errorf("Responses pre-strip conflicting citation IDX_S2: cc_prev_req = %q, want omitted", gotReq)
				}
				assertPrevMsgNull(t, "Responses pre-strip conflicting citation IDX_S2", sentRS2Diff)
				// Retrying the original valid IDX_S1 request after the conflicting IDX_S2 request
				// must still preserve req_rs1 / msg_rs1 (IDX_S2 must not collide with IDX_S1's node).
				_, sentRS2Retry := send(t, client, authIDRespStrip, sdktranslator.FormatOpenAIResponse, stream, `{"model":"claude-opus-5-6","input":[`+respUser1+`,`+mixedEcho+`,`+respUser2+`]}`, "rs2retry", okText, "end_turn")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentRS2Retry, "system.0.text").String(), "cc_prev_req"); gotReq != "req_rs1" {
					t.Errorf("Responses valid IDX_S1 retry after IDX_S2 conflict: cc_prev_req = %q, want req_rs1", gotReq)
				}
				if gotMsg := ojson.GetBytes(sentRS2Retry, "diagnostics.previous_message_id").String(); gotMsg != "msg_rs1" {
					t.Errorf("Responses valid IDX_S1 retry after IDX_S2 conflict: previous_message_id = %q, want msg_rs1", gotMsg)
				}

				// Native Claude mixed search turn (result-backed + empty result + citation):
				// RestoreClaudeWebSearchResultsContextDoc strips citations before upstream send,
				// yet continuity must match exact IDX_S1 and reject mutated IDX_S2 (including
				// when Turn 1 used ResponseFormat=OpenAIResponse).
				authIDNativeStrip := "oauth-9464-native-strip-cit-" + mode + "-" + uuid.NewString()
				nativeMixedTurn1 := `{"model":"claude-opus-5-6","max_tokens":64,"messages":[{"role":"user","content":"Native mixed search."}]}`
				nativeMixedTurn2Same := `{"model":"claude-opus-5-6","max_tokens":64,"messages":[{"role":"user","content":"Native mixed search."},{"role":"assistant","content":` + respMixedContent + `},{"role":"user","content":"Next."}]}`
				nativeMixedTurn2Diff := strings.Replace(nativeMixedTurn2Same, "IDX_S1", "IDX_S2", 1)
				sendCustom(t, client, authIDNativeStrip, sdktranslator.FormatClaude, sdktranslator.FormatClaude, stream, nativeMixedTurn1, "ns1", respMixedContent, "end_turn", "")
				_, sentNS2Same := sendCustom(t, client, authIDNativeStrip, sdktranslator.FormatClaude, sdktranslator.FormatClaude, stream, nativeMixedTurn2Same, "ns2same", okText, "end_turn", "")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentNS2Same, "system.0.text").String(), "cc_prev_req"); gotReq != "req_ns1" {
					t.Errorf("Native Claude pre-strip exact IDX_S1: cc_prev_req = %q, want req_ns1", gotReq)
				}
				_, sentNS2Diff := sendCustom(t, client, authIDNativeStrip, sdktranslator.FormatClaude, sdktranslator.FormatClaude, stream, nativeMixedTurn2Diff, "ns2diff", okText, "end_turn", "")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentNS2Diff, "system.0.text").String(), "cc_prev_req"); gotReq != "" {
					t.Errorf("Native Claude pre-strip conflicting IDX_S2: cc_prev_req = %q, want omitted", gotReq)
				}
				assertPrevMsgNull(t, "Native Claude pre-strip conflicting IDX_S2", sentNS2Diff)
				// Valid retry after conflicting IDX_S2 must still preserve req_ns1 / msg_ns1.
				_, sentNS2Retry := sendCustom(t, client, authIDNativeStrip, sdktranslator.FormatClaude, sdktranslator.FormatClaude, stream, nativeMixedTurn2Same, "ns2retry", okText, "end_turn", "")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentNS2Retry, "system.0.text").String(), "cc_prev_req"); gotReq != "req_ns1" {
					t.Errorf("Native Claude valid IDX_S1 retry after IDX_S2 conflict: cc_prev_req = %q, want req_ns1", gotReq)
				}
				// Also when Turn 1 had ResponseFormat=OpenAIResponse, native Claude Turn 2 with IDX_S2 must be rejected.
				authIDNativeStripResp := "oauth-9464-native-strip-resp-" + mode + "-" + uuid.NewString()
				sendCustom(t, client, authIDNativeStripResp, sdktranslator.FormatClaude, sdktranslator.FormatOpenAIResponse, stream, nativeMixedTurn1, "nsr1", respMixedContent, "end_turn", "")
				_, sentNSR2Diff := sendCustom(t, client, authIDNativeStripResp, sdktranslator.FormatClaude, sdktranslator.FormatClaude, stream, nativeMixedTurn2Diff, "nsr2diff", okText, "end_turn", "")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentNSR2Diff, "system.0.text").String(), "cc_prev_req"); gotReq != "" {
					t.Errorf("Native Claude pre-strip IDX_S2 after Responses Turn 1: cc_prev_req = %q, want omitted", gotReq)
				}
				assertPrevMsgNull(t, "Native Claude pre-strip IDX_S2 after Responses Turn 1", sentNSR2Diff)

				// Cross-format parent retry for [text, tool_use, text] (ResponseFormat Claude -> OpenAI)
				// must deduplicate into one response so a Chat child retry keeps req_ct2 / msg_ct2.
				authIDChatToolRetry := "oauth-9464-chat-tool-retry-" + mode + "-" + uuid.NewString()
				ctToolContent := `[{"type":"text","text":"Look "},{"type":"tool_use","id":"call_ct","name":"lookup","input":{"q":"go"}},{"type":"text","text":"up"}]`
				ctTurn1 := `{"model":"claude-opus-5-6","messages":[{"role":"user","content":"Start tool."}]}`
				ctTurn2 := `{"model":"claude-opus-5-6","messages":[{"role":"user","content":"Start tool."},{"role":"assistant","content":"ok"},{"role":"user","content":"Call lookup."}]}`
				ctChatTurn3 := `{"model":"claude-opus-5-6","messages":[{"role":"user","content":"Start tool."},{"role":"assistant","content":"ok"},{"role":"user","content":"Call lookup."},{"role":"assistant","content":"Look up","tool_calls":[{"id":"call_ct","type":"function","function":{"name":"lookup","arguments":"{\"q\":\"go\"}"}}]},{"role":"tool","tool_call_id":"call_ct","content":"done"}]}`
				sendCustom(t, client, authIDChatToolRetry, sdktranslator.FormatOpenAI, sdktranslator.FormatOpenAI, stream, ctTurn1, "ct1", okText, "end_turn", "")
				sendCustom(t, client, authIDChatToolRetry, sdktranslator.FormatOpenAI, sdktranslator.FormatClaude, stream, ctTurn2, "ct2", ctToolContent, "tool_use", "")
				sendCustom(t, client, authIDChatToolRetry, sdktranslator.FormatOpenAI, sdktranslator.FormatOpenAI, stream, ctChatTurn3, "ct3", okText, "end_turn", "")
				// Retry Turn 2 switching ResponseFormat to OpenAI with identical upstream content.
				sendCustom(t, client, authIDChatToolRetry, sdktranslator.FormatOpenAI, sdktranslator.FormatOpenAI, stream, ctTurn2, "ct2retry", ctToolContent, "tool_use", "")
				_, sentCT3Retry := sendCustom(t, client, authIDChatToolRetry, sdktranslator.FormatOpenAI, sdktranslator.FormatOpenAI, stream, ctChatTurn3, "ct3retry", okText, "end_turn", "")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentCT3Retry, "system.0.text").String(), "cc_prev_req"); gotReq != "req_ct2" {
					t.Errorf("Chat Turn 3 retry after cross-format tool parent retry: cc_prev_req = %q, want req_ct2", gotReq)
				}
				if gotMsg := ojson.GetBytes(sentCT3Retry, "diagnostics.previous_message_id").String(); gotMsg != "msg_ct2" {
					t.Errorf("Chat Turn 3 retry after cross-format tool parent retry: previous_message_id = %q, want msg_ct2", gotMsg)
				}
			})
		}
	})

	native := func(messages string) string {
		return `{"model":"claude-opus-5-6","max_tokens":64,"messages":[` + messages + `]}`
	}

	t.Run("claude_messages_retry_after_parent_retry", func(t *testing.T) {
		for _, stream := range []bool{false, true} {
			mode := "execute"
			if stream {
				mode = "stream"
			}
			t.Run(mode, func(t *testing.T) {
				helps.ResetClaudeDiagnosticsForTest()
				t.Cleanup(helps.ResetClaudeDiagnosticsForTest)
				client := NewClaudeExecutor(&config.Config{})
				authID := "oauth-9464-retry-parent-" + mode + "-" + uuid.NewString()
				const nextTurn = `,{"role":"assistant","content":"ok"},{"role":"user","content":"Continue."}`
				turn1 := `{"role":"user","content":"Start."}`
				turn2 := turn1 + nextTurn
				turn3 := turn2 + nextTurn
				turn3Fresh := turn2 + `,{"role":"assistant","content":"ok"},{"role":"user","content":"Branch."}`

				for _, step := range []struct {
					id       string
					messages string
					wantReq  string
					wantMsg  string
				}{
					{id: "1", messages: turn1},
					{id: "2", messages: turn2, wantReq: "req_1", wantMsg: "msg_1"},
					{id: "3", messages: turn3, wantReq: "req_2", wantMsg: "msg_2"},
					{id: "2retry1", messages: turn2, wantReq: "req_1", wantMsg: "msg_1"},
					{id: "2retry2", messages: turn2, wantReq: "req_1", wantMsg: "msg_1"},
					{id: "3retry", messages: turn3, wantReq: "req_2", wantMsg: "msg_2"},
					{id: "3fresh", messages: turn3Fresh, wantReq: "req_2retry2", wantMsg: "msg_2retry2"},
				} {
					_, sent := send(t, client, authID, sdktranslator.FormatClaude, stream, native(step.messages), step.id, okText, "")
					gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sent, "system.0.text").String(), "cc_prev_req")
					if gotReq != step.wantReq {
						t.Errorf("%s: cc_prev_req = %q, want %q", step.id, gotReq, step.wantReq)
					}
					if step.wantMsg == "" {
						assertPrevMsgNull(t, step.id, sent)
					} else if gotMsg := ojson.GetBytes(sent, "diagnostics.previous_message_id").String(); gotMsg != step.wantMsg {
						t.Errorf("%s: diagnostics.previous_message_id = %q, want %q", step.id, gotMsg, step.wantMsg)
					}
				}

				// Filtering ONLY diagnostics.previous_message_id on a replay after a parent
				// identical retry must preserve sentPreviousGroupID so a subsequent replay
				// still keeps cc_prev_req=req_2.
				filterExec := NewClaudeExecutor(&config.Config{
					Payload: config.PayloadConfig{
						Filter: []config.PayloadFilterRule{{
							Models: []config.PayloadModelRule{{Name: "*", Protocol: "claude"}},
							Params: []string{"diagnostics.previous_message_id"},
						}},
					},
				})
				_, sent3Filt1 := send(t, filterExec, authID, sdktranslator.FormatClaude, stream, native(turn3), "3filt1", okText, "")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sent3Filt1, "system.0.text").String(), "cc_prev_req"); gotReq != "req_2" {
					t.Errorf("3filt1 after parent retry: cc_prev_req = %q, want req_2", gotReq)
				}
				_, sent3Filt2 := send(t, filterExec, authID, sdktranslator.FormatClaude, stream, native(turn3), "3filt2", okText, "")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sent3Filt2, "system.0.text").String(), "cc_prev_req"); gotReq != "req_2" {
					t.Errorf("3filt2 after single-field filter commit: cc_prev_req = %q, want req_2", gotReq)
				}

				// Finding 2: retrying parent Turn 2 with a single-field filter (dropping
				// diagnostics.previous_message_id while keeping verified sentPrevGroupID)
				// must deduplicate in place rather than creating a second response group,
				// so a subsequent Turn 3 retry keeps req_2 / msg_2.
				authIDParentFilt := "oauth-9464-parent-filt-dedup-" + mode + "-" + uuid.NewString()
				send(t, client, authIDParentFilt, sdktranslator.FormatClaude, stream, native(turn1), "pf1", okText, "")
				send(t, client, authIDParentFilt, sdktranslator.FormatClaude, stream, native(turn2), "pf2", okText, "")
				send(t, client, authIDParentFilt, sdktranslator.FormatClaude, stream, native(turn3), "pf3", okText, "")
				send(t, filterExec, authIDParentFilt, sdktranslator.FormatClaude, stream, native(turn2), "pf2filt", okText, "")
				_, sentPF3Retry := send(t, client, authIDParentFilt, sdktranslator.FormatClaude, stream, native(turn3), "pf3retry", okText, "")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentPF3Retry, "system.0.text").String(), "cc_prev_req"); gotReq != "req_pf2" {
					t.Errorf("Turn 3 retry after single-field-filtered parent retry: cc_prev_req = %q, want req_pf2", gotReq)
				}
				if gotMsg := ojson.GetBytes(sentPF3Retry, "diagnostics.previous_message_id").String(); gotMsg != "msg_pf2" {
					t.Errorf("Turn 3 retry after single-field-filtered parent retry: previous_message_id = %q, want msg_pf2", gotMsg)
				}

				// Finding 3: with InjectDiagnostics=false, an overlapping parent identical
				// retry that commits while Turn 3 is still in flight must not lose Turn 3's
				// ParentGroupID on commit (otherwise Turn 3's replay would lose cc_prev_req).
				authIDNoDiag := "oauth-9464-nodiag-group-" + mode + "-" + uuid.NewString()
				injectOff := false
				noDiagExec := NewClaudeExecutor(&config.Config{
					ClaudeHeaderDefaults: config.ClaudeHeaderDefaults{
						InjectDiagnostics: &injectOff,
					},
				})
				send(t, noDiagExec, authIDNoDiag, sdktranslator.FormatClaude, stream, native(turn1), "nd1", okText, "")
				send(t, noDiagExec, authIDNoDiag, sdktranslator.FormatClaude, stream, native(turn2), "nd2", okText, "")
				holdTurn3 := make(chan struct{})
				releaseHoldTurn3 := func() {
					select {
					case <-holdTurn3:
					default:
						close(holdTurn3)
					}
				}
				defer releaseHoldTurn3()
				turn3Entered := make(chan struct{})
				nd3ErrCh := make(chan error, 1)
				go func() {
					ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(roundTripperFunc(func(r *http.Request) (*http.Response, error) {
						close(turn3Entered)
						<-holdTurn3
						body := `{"id":"msg_nd3","type":"message","role":"assistant","model":"claude-opus-5-6","content":` + okText + `,"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`
						mime := "application/json"
						if stream {
							wire, _ := common.ClaudeMessagesJSONToSSE([]byte(body))
							mime, body = "text/event-stream", string(wire)
						}
						return &http.Response{
							StatusCode: http.StatusOK,
							Request:    r,
							Body:       io.NopCloser(strings.NewReader(body)),
							Header:     http.Header{"Content-Type": {mime}, "Request-Id": {"req_nd3"}},
						}, nil
					})))
					auth := directClaudeOAuthAuth()
					auth.ID = authIDNoDiag
					auth.Attributes["base_url"] = "https://api.anthropic.com"
					req, opts := cliproxysession.Enrich(
						cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: []byte(native(turn3))},
						cliproxyexecutor.Options{
							SourceFormat:    sdktranslator.FormatClaude,
							OriginalRequest: []byte(native(turn3)),
							Stream:          stream,
							Headers:         http.Header{"User-Agent": {"custom-client/1.0"}},
						},
					)
					if stream {
						sr, errExec := noDiagExec.ExecuteStream(ctx, auth, req, opts)
						if errExec != nil {
							nd3ErrCh <- fmt.Errorf("overlap ExecuteStream(nd3): %w", errExec)
							return
						}
						for ch := range sr.Chunks {
							if ch.Err != nil {
								nd3ErrCh <- fmt.Errorf("overlap stream(nd3): %w", ch.Err)
								return
							}
						}
						nd3ErrCh <- nil
						return
					}
					_, errExec := noDiagExec.Execute(ctx, auth, req, opts)
					nd3ErrCh <- errExec
				}()
				select {
				case <-turn3Entered:
				case errND3 := <-nd3ErrCh:
					t.Fatalf("nd3 exited before entering RoundTripper: %v", errND3)
				}
				// Commit Turn 2 identical retry while Turn 3 is still in flight.
				send(t, noDiagExec, authIDNoDiag, sdktranslator.FormatClaude, stream, native(turn2), "nd2retry", okText, "")
				releaseHoldTurn3()
				if errND3 := <-nd3ErrCh; errND3 != nil {
					t.Fatal(errND3)
				}
				_, sentND3Retry := send(t, noDiagExec, authIDNoDiag, sdktranslator.FormatClaude, stream, native(turn3), "nd3retry", okText, "")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentND3Retry, "system.0.text").String(), "cc_prev_req"); gotReq != "req_nd2" {
					t.Errorf("InjectDiagnostics=false replay after overlapping parent retry: cc_prev_req = %q, want req_nd2", gotReq)
				}
				if ojson.GetBytes(sentND3Retry, "diagnostics").Exists() {
					t.Errorf("InjectDiagnostics=false should omit diagnostics object")
				}
			})
		}
	})

	t.Run("claude_messages_citation_source_matching", func(t *testing.T) {
		for _, stream := range []bool{false, true} {
			mode := "execute"
			if stream {
				mode = "stream"
			}
			t.Run(mode, func(t *testing.T) {
				helps.ResetClaudeDiagnosticsForTest()
				t.Cleanup(helps.ResetClaudeDiagnosticsForTest)
				client := NewClaudeExecutor(&config.Config{})
				authID := "oauth-9464-citations-" + mode + "-" + uuid.NewString()
				cited := func(doc string) string {
					return `[{"type":"text","text":"Fact","citations":[{"type":"char_location","document_index":0,"cited_text":"` + doc + `"}]}]`
				}
				first := `{"role":"user","content":"Cite."}`
				send(t, client, authID, sdktranslator.FormatClaude, stream, native(first), "A", cited("doc A"), "")

				// Different citation source must not link to A.
				_, sentDiff := send(t, client, authID, sdktranslator.FormatClaude, stream, native(first+`,{"role":"assistant","content":`+cited("doc B")+`},{"role":"user","content":"Next."}`), "B2", okText, "")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentDiff, "system.0.text").String(), "cc_prev_req"); gotReq != "" {
					t.Errorf("different citation: cc_prev_req = %q, want omitted", gotReq)
				}
				assertPrevMsgNull(t, "different citation", sentDiff)

				// Matching citation source links cleanly to A.
				_, sentSame := send(t, client, authID, sdktranslator.FormatClaude, stream, native(first+`,{"role":"assistant","content":`+cited("doc A")+`},{"role":"user","content":"Next."}`), "A2", okText, "")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentSame, "system.0.text").String(), "cc_prev_req"); gotReq != "req_A" {
					t.Errorf("matching citation: cc_prev_req = %q, want req_A", gotReq)
				}
				if gotMsg := ojson.GetBytes(sentSame, "diagnostics.previous_message_id").String(); gotMsg != "msg_A" {
					t.Errorf("matching citation: diagnostics.previous_message_id = %q, want msg_A", gotMsg)
				}

				// Merging unrelated uncited text blocks before a cited span preserves lineage
				// on both Turn 2 (direct parent detail match) and Turn 3 (older history prefix hash).
				authID2 := "oauth-9464-citations-split-" + mode + "-" + uuid.NewString()
				splitReply := `[{"type":"text","text":"A"},{"type":"text","text":"B"},{"type":"text","text":"C","citations":[{"type":"char_location","document_index":0,"cited_text":"doc A"}]}]`
				mergedEcho := `[{"type":"text","text":"AB"},{"type":"text","text":"C","citations":[{"type":"char_location","document_index":0,"cited_text":"doc A"}]}]`
				send(t, client, authID2, sdktranslator.FormatClaude, stream, native(first), "S1", splitReply, "")
				// Turn 2 keeps split blocks.
				_, sentSplit := send(t, client, authID2, sdktranslator.FormatClaude, stream, native(first+`,{"role":"assistant","content":`+splitReply+`},{"role":"user","content":"Next."}`), "S2", okText, "")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentSplit, "system.0.text").String(), "cc_prev_req"); gotReq != "req_S1" {
					t.Errorf("split prefix turn 2: cc_prev_req = %q, want req_S1", gotReq)
				}
				// Turn 3 merges Turn 1's uncited prefix in older history while echoing Turn 2's reply.
				_, sentTurn3 := send(t, client, authID2, sdktranslator.FormatClaude, stream, native(first+`,{"role":"assistant","content":`+mergedEcho+`},{"role":"user","content":"Next."},{"role":"assistant","content":"ok"},{"role":"user","content":"More."}`), "S3", okText, "")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentTurn3, "system.0.text").String(), "cc_prev_req"); gotReq != "req_S2" {
					t.Errorf("merged older prefix turn 3: cc_prev_req = %q, want req_S2", gotReq)
				}
				if gotMsg := ojson.GetBytes(sentTurn3, "diagnostics.previous_message_id").String(); gotMsg != "msg_S2" {
					t.Errorf("merged older prefix turn 3: previous_message_id = %q, want msg_S2", gotMsg)
				}
				// Direct Turn 2 with merged uncited prefix also links to S1.
				authID3 := "oauth-9464-citations-merged2-" + mode + "-" + uuid.NewString()
				send(t, client, authID3, sdktranslator.FormatClaude, stream, native(first), "M1", splitReply, "")
				_, sentMerged := send(t, client, authID3, sdktranslator.FormatClaude, stream, native(first+`,{"role":"assistant","content":`+mergedEcho+`},{"role":"user","content":"Next."}`), "M2", okText, "")
				if gotReq := extractClaudeBillingTagValue(ojson.GetBytes(sentMerged, "system.0.text").String(), "cc_prev_req"); gotReq != "req_M1" {
					t.Errorf("merged uncited prefix turn 2: cc_prev_req = %q, want req_M1", gotReq)
				}
				if gotMsg := ojson.GetBytes(sentMerged, "diagnostics.previous_message_id").String(); gotMsg != "msg_M1" {
					t.Errorf("merged uncited prefix turn 2: previous_message_id = %q, want msg_M1", gotMsg)
				}
			})
		}
	})
}
