package interactions

import (
	"bytes"
	"context"
	"fmt"
	"testing"

	"github.com/MoeForge/moego/ojson"
	executorhelps "github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
)

func TestConvertInteractionsRequestToClaudeWithToolMessagesDirect(t *testing.T) {
	out, _ := ConvertInteractionsRequestToClaude("claude-test", []byte(`{"model":"claude-test","system_instruction":"be brief","input":[{"type":"user_input","content":[{"type":"text","text":"hi"}]},{"type":"function_call","name":"lookup","call_id":"toolu_1","arguments":{"q":"x"}},{"type":"function_result","name":"lookup","call_id":"toolu_1","result":{"ok":true}}]}`), false)
	if got := ojson.GetBytesNoCopy(out, "system").String(); got != "be brief" {
		t.Fatalf("system = %q, want be brief. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "messages.0.content.0.text").String(); got != "hi" {
		t.Fatalf("messages.0.content.0.text = %q, want hi. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "messages.1.content.0.type").String(); got != "tool_use" {
		t.Fatalf("messages.1.content.0.type = %q, want tool_use. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "messages.2.content.0.type").String(); got != "tool_result" {
		t.Fatalf("messages.2.content.0.type = %q, want tool_result. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "messages.2.content.0.tool_use_id").String(); got != "toolu_1" {
		t.Fatalf("tool_use_id = %q, want toolu_1. Output: %s", got, string(out))
	}
}

func TestConvertInteractionsRequestToClaudePropagatesIsError(t *testing.T) {
	out, _ := ConvertInteractionsRequestToClaude("claude-test", []byte(`{"model":"claude-test","input":[{"type":"function_result","name":"lookup","call_id":"toolu_err","result":"command failed","is_error":true}]}`), false)
	if got := ojson.GetBytesNoCopy(out, "messages.0.content.0.type").String(); got != "tool_result" {
		t.Fatalf("content type = %q, want tool_result. Output: %s", got, string(out))
	}
	if !ojson.GetBytesNoCopy(out, "messages.0.content.0.is_error").Bool() {
		t.Fatalf("expected is_error = true. Output: %s", string(out))
	}
}

func TestConvertInteractionsRequestToClaudeGroupsConsecutiveRoleTurns(t *testing.T) {
	raw := []byte(`{
		"input":[
			{"type":"thought","content":[{"type":"thinking","thinking":"reason"}]},
			{"type":"model_output","content":[{"type":"text","text":"answer"}]},
			{"type":"function_call","name":"first","call_id":"call_1","arguments":{}},
			{"type":"function_call","name":"second","call_id":"call_2","arguments":{}},
			{"type":"function_result","call_id":"call_1","result":{"value":"one"}},
			{"type":"function_result","call_id":"call_2","result":{"value":"two"}}
		]
	}`)
	out, _ := ConvertInteractionsRequestToClaude("claude-test", raw, false)
	messages := ojson.GetBytesNoCopy(out, "messages").Array()
	if len(messages) != 2 {
		t.Fatalf("message count = %d, want 2. Output: %s", len(messages), string(out))
	}
	assistantContent := messages[0].Get("content").Array()
	wantAssistantTypes := []string{"thinking", "text", "tool_use", "tool_use"}
	if len(assistantContent) != len(wantAssistantTypes) {
		t.Fatalf("assistant content count = %d, want %d. Output: %s", len(assistantContent), len(wantAssistantTypes), string(out))
	}
	for i, wantType := range wantAssistantTypes {
		if got := assistantContent[i].Get("type").String(); got != wantType {
			t.Fatalf("assistant content[%d].type = %q, want %q", i, got, wantType)
		}
	}
	userContent := messages[1].Get("content").Array()
	if len(userContent) != 2 {
		t.Fatalf("user content count = %d, want 2. Output: %s", len(userContent), string(out))
	}
	for i, wantID := range []string{"call_1", "call_2"} {
		if got := userContent[i].Get("tool_use_id").String(); got != wantID {
			t.Fatalf("user content[%d].tool_use_id = %q, want %q", i, got, wantID)
		}
	}
}

func TestConvertInteractionsRequestToClaudeDoesNotMergeAcrossRoleChanges(t *testing.T) {
	raw := []byte(`{
		"input":[
			{"type":"model_output","content":"first assistant"},
			{"type":"user_input","content":"user reply"},
			{"type":"model_output","content":"second assistant"}
		]
	}`)
	out, _ := ConvertInteractionsRequestToClaude("claude-test", raw, false)
	messages := ojson.GetBytesNoCopy(out, "messages").Array()
	if len(messages) != 3 {
		t.Fatalf("message count = %d, want 3. Output: %s", len(messages), string(out))
	}
	for i, wantRole := range []string{"assistant", "user", "assistant"} {
		if got := messages[i].Get("role").String(); got != wantRole {
			t.Fatalf("messages[%d].role = %q, want %q", i, got, wantRole)
		}
	}
}

func TestConvertInteractionsRequestToClaudeStringInputDirect(t *testing.T) {
	out, _ := ConvertInteractionsRequestToClaude("claude-test", []byte(`{"model":"claude-test","input":"hello"}`), false)
	if got := ojson.GetBytesNoCopy(out, "messages.0.role").String(); got != "user" {
		t.Fatalf("messages.0.role = %q, want user. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "messages.0.content.0.text").String(); got != "hello" {
		t.Fatalf("messages.0.content.0.text = %q, want hello. Output: %s", got, string(out))
	}
}

func TestConvertInteractionsRequestToClaudeMapsGenerationConfigToolsAndStreamDirect(t *testing.T) {
	out, _ := ConvertInteractionsRequestToClaude("claude-test", []byte(`{"model":"claude-test","stream":true,"input":[{"type":"user_input","content":[{"type":"text","text":"hi"}]}],"tools":[{"type":"function","name":"lookup","description":"Lookup data","parameters":{"type":"object","properties":{"q":{"type":"string"}}}}],"generation_config":{"max_output_tokens":99,"top_p":0.7,"stop_sequences":["END"],"tool_choice":{"type":"function","name":"lookup"},"thinking_level":"high"}}`), false)
	if !ojson.GetBytesNoCopy(out, "stream").Bool() {
		t.Fatalf("stream should be true when request body asks for stream. Output: %s", string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "max_tokens").Int(); got != 99 {
		t.Fatalf("max_tokens = %d, want 99. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "tools.0.input_schema.properties.q.type").String(); got != "string" {
		t.Fatalf("tool schema type = %q, want string. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "tool_choice.name").String(); got != "lookup" {
		t.Fatalf("tool_choice.name = %q, want lookup. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "thinking.type").String(); got == "" {
		t.Fatalf("thinking config was not mapped. Output: %s", string(out))
	}
}

func TestConvertInteractionsRequestToClaudeAcceptsImageContent(t *testing.T) {
	out, _ := ConvertInteractionsRequestToClaude("claude-test", []byte(`{"model":"claude-test","input":[{"type":"user_input","content":[{"type":"image","mime_type":"image/png","data":"aGVsbG8="}]}]}`), false)
	if got := ojson.GetBytesNoCopy(out, "messages.0.content.0.type").String(); got != "image" {
		t.Fatalf("content type = %q, want image. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "messages.0.content.0.source.media_type").String(); got != "image/png" {
		t.Fatalf("media_type = %q, want image/png. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "messages.0.content.0.source.data").String(); got != "aGVsbG8=" {
		t.Fatalf("data = %q, want aGVsbG8=. Output: %s", got, string(out))
	}
}

func TestConvertInteractionsRequestToClaudePreservesNonImageMediaContent(t *testing.T) {
	out, _ := ConvertInteractionsRequestToClaude("claude-test", []byte(`{"model":"claude-test","input":[{"type":"thought","content":[{"type":"audio","mime_type":"audio/wav","data":"UklGRg=="},{"type":"video","mime_type":"video/mp4","data":"AAAAIGZ0eXA="},{"type":"document","mime_type":"application/pdf","data":"JVBERi0="}]}]}`), false)

	if got := ojson.GetBytesNoCopy(out, "messages.0.role").String(); got != "assistant" {
		t.Fatalf("messages.0.role = %q, want assistant. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "messages.0.content.0.type").String(); got != "text" {
		t.Fatalf("audio fallback type = %q, want text. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "messages.0.content.1.type").String(); got != "text" {
		t.Fatalf("video fallback type = %q, want text. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "messages.0.content.2.type").String(); got != "document" {
		t.Fatalf("document content type = %q, want document. Output: %s", got, string(out))
	}
	if ojson.GetBytesNoCopy(out, "messages.0.content.#(type==\"image\")").Exists() {
		t.Fatalf("non-image media must not be converted to image. Output: %s", string(out))
	}
}

func TestConvertClaudeResponseToInteractionsNonStream(t *testing.T) {
	raw := []byte(`{"id":"msg_1","model":"claude-test","content":[{"type":"thinking","thinking":"reasoning"},{"type":"text","text":"ok"},{"type":"tool_use","id":"toolu_1","name":"lookup","input":{"q":"x"}}],"usage":{"input_tokens":3,"output_tokens":2,"cache_read_input_tokens":1,"cache_creation_input_tokens":4,"thinking_tokens":5}}`)
	out := ConvertClaudeResponseToInteractionsNonStream(context.Background(), "claude-test", nil, nil, raw, nil)
	if got := ojson.GetBytesNoCopy(out, "steps.0.type").String(); got != "thought" {
		t.Fatalf("steps.0.type = %q, want thought. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "steps.1.content.0.text").String(); got != "ok" {
		t.Fatalf("steps.1.content.0.text = %q, want ok. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "steps.2.call_id").String(); got != "toolu_1" {
		t.Fatalf("steps.2.call_id = %q, want toolu_1. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "usage.total_tokens").Int(); got != 5 {
		t.Fatalf("usage.total_tokens = %d, want 5. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "usage.total_cached_tokens").Int(); got != 5 {
		t.Fatalf("usage.total_cached_tokens = %d, want 5. Output: %s", got, string(out))
	}
}

func TestConvertClaudeSSEToInteractionsNonStream(t *testing.T) {
	raw := []byte(`data: {"type":"message_start","message":{"id":"msg_1","model":"claude-test","usage":{"input_tokens":3,"output_tokens":0}}}
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}
data: {"type":"content_block_stop","index":0}
data: {"type":"message_delta","usage":{"output_tokens":2}}`)
	out := ConvertClaudeResponseToInteractionsNonStream(context.Background(), "claude-test", nil, nil, raw, nil)
	if got := ojson.GetBytesNoCopy(out, "steps.0.content.0.text").String(); got != "ok" {
		t.Fatalf("steps.0.content.0.text = %q, want ok. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "usage.total_tokens").Int(); got != 5 {
		t.Fatalf("usage.total_tokens = %d, want 5. Output: %s", got, string(out))
	}
}

func TestConvertClaudeResponseToInteractionsStreamMergesUsageAndStatus(t *testing.T) {
	var param any
	var events [][]byte
	for _, raw := range [][]byte{
		[]byte(`data: {"type":"message_start","message":{"id":"msg_1","model":"claude-test","usage":{"input_tokens":3,"output_tokens":0}}}`),
		[]byte(`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`),
		[]byte(`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}`),
		[]byte(`data: {"type":"content_block_stop","index":0}`),
		[]byte(`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`),
	} {
		events = append(events, ConvertClaudeResponseToInteractions(context.Background(), "claude-test", nil, nil, raw, &param)...)
	}
	if payload := findClaudeInteractionsEventPayload(events, "interaction.status_update"); len(payload) == 0 {
		t.Fatalf("interaction.status_update event not found: %q", events)
	}
	payload := findClaudeInteractionsEventPayload(events, "interaction.completed")
	if got := ojson.GetBytesNoCopy(payload, "interaction.usage.total_input_tokens").Int(); got != 3 {
		t.Fatalf("total_input_tokens = %d, want 3. Payload: %s", got, string(payload))
	}
	if got := ojson.GetBytesNoCopy(payload, "interaction.usage.total_output_tokens").Int(); got != 2 {
		t.Fatalf("total_output_tokens = %d, want 2. Payload: %s", got, string(payload))
	}
	if got := ojson.GetBytesNoCopy(payload, "interaction.usage.total_tokens").Int(); got != 5 {
		t.Fatalf("total_tokens = %d, want 5. Payload: %s", got, string(payload))
	}
}

func TestConvertClaudeResponseToInteractionsStream(t *testing.T) {
	var param any
	events := ConvertClaudeResponseToInteractions(context.Background(), "claude-test", nil, nil, []byte(`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}`), &param)
	payload := findClaudeInteractionsEventPayload(events, "step.delta")
	if len(payload) == 0 {
		t.Fatalf("step.delta event not found: %q", events)
	}
	if got := ojson.GetBytesNoCopy(payload, "delta.text").String(); got != "ok" {
		t.Fatalf("delta.text = %q, want ok. Payload: %s", got, string(payload))
	}
}

func TestConvertClaudeResponseToInteractionsWaitsForStreamStopReason(t *testing.T) {
	var param any
	usageEvents := ConvertClaudeResponseToInteractions(context.Background(), "claude-test", nil, nil, []byte(`data: {"type":"message_delta","usage":{"output_tokens":2}}`), &param)
	if payload := findClaudeInteractionsEventPayload(usageEvents, "interaction.completed"); len(payload) != 0 {
		t.Fatalf("interaction.completed emitted before stop reason. Payload: %s", payload)
	}

	terminalEvents := ConvertClaudeResponseToInteractions(context.Background(), "claude-test", nil, nil, []byte(`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"}}`), &param)
	payload := findClaudeInteractionsEventPayload(terminalEvents, "interaction.completed")
	if got := ojson.GetBytesNoCopy(payload, "interaction.status").String(); got != "requires_action" {
		t.Fatalf("interaction.status = %q, want requires_action. Payload: %s", got, payload)
	}
}

func TestConvertClaudeResponseToInteractionsMapsStopReasonToStatus(t *testing.T) {
	for _, tt := range []struct {
		stopReason string
		wantStatus string
	}{
		{stopReason: "tool_use", wantStatus: "requires_action"},
		{stopReason: "max_tokens", wantStatus: "incomplete"},
		{stopReason: "end_turn", wantStatus: "completed"},
	} {
		t.Run(tt.stopReason+"/non-stream-native", func(t *testing.T) {
			raw := []byte(fmt.Sprintf(`{"id":"msg_1","model":"claude-test","content":[],"stop_reason":%q}`, tt.stopReason))
			out := ConvertClaudeResponseToInteractionsNonStream(context.Background(), "claude-test", nil, nil, raw, nil)
			if got := ojson.GetBytesNoCopy(out, "status").String(); got != tt.wantStatus {
				t.Fatalf("status = %q, want %q. Output: %s", got, tt.wantStatus, out)
			}
		})

		t.Run(tt.stopReason+"/non-stream-sse", func(t *testing.T) {
			raw := []byte(fmt.Sprintf(`data: {"type":"message_delta","delta":{"stop_reason":%q}}`, tt.stopReason))
			out := ConvertClaudeResponseToInteractionsNonStream(context.Background(), "claude-test", nil, nil, raw, nil)
			if got := ojson.GetBytesNoCopy(out, "status").String(); got != tt.wantStatus {
				t.Fatalf("status = %q, want %q. Output: %s", got, tt.wantStatus, out)
			}
		})

		t.Run(tt.stopReason+"/stream", func(t *testing.T) {
			var param any
			raw := []byte(fmt.Sprintf(`data: {"type":"message_delta","delta":{"stop_reason":%q}}`, tt.stopReason))
			events := ConvertClaudeResponseToInteractions(context.Background(), "claude-test", nil, nil, raw, &param)
			payload := findClaudeInteractionsEventPayload(events, "interaction.completed")
			if got := ojson.GetBytesNoCopy(payload, "interaction.status").String(); got != tt.wantStatus {
				t.Fatalf("interaction.status = %q, want %q. Payload: %s", got, tt.wantStatus, payload)
			}
		})
	}
}

func findClaudeInteractionsEventPayload(events [][]byte, eventType string) []byte {
	prefix := []byte("data:")
	for _, event := range events {
		for _, line := range bytes.Split(event, []byte("\n")) {
			line = bytes.TrimSpace(line)
			if !bytes.HasPrefix(line, prefix) {
				continue
			}
			payload := bytes.TrimSpace(line[len(prefix):])
			if ojson.GetBytesNoCopy(payload, "event_type").String() == eventType || ojson.GetBytesNoCopy(payload, "type").String() == eventType {
				return payload
			}
		}
	}
	return nil
}

func TestConvertInteractionsRequestToClaude_OfficialToolChoice(t *testing.T) {
	declaredTools := `[{"type":"function","name":"alpha","parameters":{"type":"object"}},{"type":"function","name":"beta","parameters":{"type":"object"}},{"type":"function","name":"gamma","parameters":{"type":"object"}}]`
	cases := []struct {
		name           string
		toolChoice     string
		wantToolChoice string
		wantTools      []string
	}{
		{name: "none", toolChoice: `"none"`, wantToolChoice: `{"type":"none"}`, wantTools: []string{"alpha", "beta", "gamma"}},
		{name: "validated degrades to auto", toolChoice: `"validated"`, wantToolChoice: `{"type":"auto"}`, wantTools: []string{"alpha", "beta", "gamma"}},
		{name: "single any maps to forced tool and narrows tools", toolChoice: `{"allowed_tools":{"mode":"any","tools":["beta"]}}`, wantToolChoice: `{"type":"tool","name":"beta"}`, wantTools: []string{"beta"}},
		{name: "single auto filters tools and does not force", toolChoice: `{"allowed_tools":{"mode":"auto","tools":["beta"]}}`, wantToolChoice: `{"type":"auto"}`, wantTools: []string{"beta"}},
		{name: "multi any filters tools and sets any", toolChoice: `{"allowed_tools":{"mode":"any","tools":["alpha","gamma"]}}`, wantToolChoice: `{"type":"any"}`, wantTools: []string{"alpha", "gamma"}},
		{name: "multi validated filters tools and sets auto", toolChoice: `{"allowed_tools":{"mode":"validated","tools":["alpha","gamma"]}}`, wantToolChoice: `{"type":"auto"}`, wantTools: []string{"alpha", "gamma"}},
		{name: "zero matches fails closed to none", toolChoice: `{"allowed_tools":{"mode":"auto","tools":["missing"]}}`, wantToolChoice: `{"type":"none"}`, wantTools: nil},
		{name: "single any missing fails closed to none", toolChoice: `{"allowed_tools":{"mode":"any","tools":["missing"]}}`, wantToolChoice: `{"type":"none"}`, wantTools: nil},
	}
	t.Run("single any fails closed when declared input tools produce no convertible Claude tools", func(t *testing.T) {
		raw := []byte(`{"model":"claude-test","input":"hi","tools":[{"type":"google_search"}],"generation_config":{"tool_choice":{"allowed_tools":{"mode":"any","tools":["missing"]}}}}`)
		out, err := ConvertInteractionsRequestToClaude("claude-test", raw, false)
		if err != nil {
			t.Fatalf("ConvertInteractionsRequestToClaude error: %v", err)
		}
		if got := ojson.GetBytesNoCopy(out, "tool_choice").Raw; got != `{"type":"none"}` {
			t.Fatalf("tool_choice = %s, want none. Output: %s", got, string(out))
		}
	})
	t.Run("single any preserves whitelist after Claude 5.5 tool_choice downgrade", func(t *testing.T) {
		raw := []byte(`{"model":"claude-opus-5-5","input":"hi","tools":` + declaredTools + `,"generation_config":{"tool_choice":{"allowed_tools":{"mode":"any","tools":["beta"]}}}}`)
		out, err := ConvertInteractionsRequestToClaude("claude-opus-5-5", raw, false)
		if err != nil {
			t.Fatalf("ConvertInteractionsRequestToClaude error: %v", err)
		}
		downgraded := executorhelps.NormalizeClaudeToolChoice("claude", "claude-opus-5-5", out)
		if got := ojson.GetBytesNoCopy(downgraded, "tool_choice").Raw; got != `{"type":"auto"}` {
			t.Fatalf("downgraded tool_choice = %s, want auto. Output: %s", got, string(downgraded))
		}
		toolsArr := ojson.GetBytesNoCopy(downgraded, "tools").Array()
		if len(toolsArr) != 1 || toolsArr[0].Get("name").String() != "beta" {
			t.Fatalf("downgraded tools = %v, want only [beta]. Output: %s", toolsArr, string(downgraded))
		}
	})
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte(`{"model":"claude-test","input":"hi","tools":` + declaredTools + `,"generation_config":{"tool_choice":` + tc.toolChoice + `}}`)
			out, err := ConvertInteractionsRequestToClaude("claude-test", raw, false)
			if err != nil {
				t.Fatalf("ConvertInteractionsRequestToClaude error: %v", err)
			}
			if got := ojson.GetBytesNoCopy(out, "tool_choice").Raw; got != tc.wantToolChoice {
				t.Fatalf("tool_choice = %s, want %s. Output: %s", got, tc.wantToolChoice, string(out))
			}
			var gotTools []string
			for _, item := range ojson.GetBytesNoCopy(out, "tools").Array() {
				gotTools = append(gotTools, item.Get("name").String())
			}
			if len(gotTools) != len(tc.wantTools) {
				t.Fatalf("tools = %v, want %v. Output: %s", gotTools, tc.wantTools, string(out))
			}
			for i := range tc.wantTools {
				if gotTools[i] != tc.wantTools[i] {
					t.Fatalf("tools[%d] = %q, want %q", i, gotTools[i], tc.wantTools[i])
				}
			}
		})
	}
}

func TestConvertInteractionsRequestToClaude_ThoughtStepTextBecomesThinkingBlock(t *testing.T) {
	t.Run("content_text_roundtrip", func(t *testing.T) {
		raw := []byte(`{"model":"claude-test","input":[{"type":"user_input","content":[{"type":"text","text":"Think."}]},{"type":"thought","content":[{"type":"text","text":"notes"}]},{"type":"model_output","content":[{"type":"text","text":"Alpha"}]},{"type":"user_input","content":[{"type":"text","text":"Next."}]}]}`)
		out, err := ConvertInteractionsRequestToClaude("claude-test", raw, false)
		if err != nil {
			t.Fatalf("ConvertInteractionsRequestToClaude error: %v", err)
		}
		if got := ojson.GetBytesNoCopy(out, "messages.1.content.0.type").String(); got != "thinking" {
			t.Fatalf("messages[1].content[0].type = %q, want thinking. Output: %s", got, string(out))
		}
		if got := ojson.GetBytesNoCopy(out, "messages.1.content.0.thinking").String(); got != "notes" {
			t.Fatalf("messages[1].content[0].thinking = %q, want notes. Output: %s", got, string(out))
		}
		if got := ojson.GetBytesNoCopy(out, "messages.1.content.1.type").String(); got != "text" {
			t.Fatalf("messages[1].content[1].type = %q, want text. Output: %s", got, string(out))
		}
		if got := ojson.GetBytesNoCopy(out, "messages.1.content.1.text").String(); got != "Alpha" {
			t.Fatalf("messages[1].content[1].text = %q, want Alpha. Output: %s", got, string(out))
		}
	})

	t.Run("summary_text_roundtrip", func(t *testing.T) {
		raw := []byte(`{"model":"claude-test","input":[{"type":"user_input","content":[{"type":"text","text":"Think."}]},{"type":"thought","summary":[{"type":"text","text":"summary notes"}]},{"type":"model_output","content":[{"type":"text","text":"Alpha"}]},{"type":"user_input","content":[{"type":"text","text":"Next."}]}]}`)
		out, err := ConvertInteractionsRequestToClaude("claude-test", raw, false)
		if err != nil {
			t.Fatalf("ConvertInteractionsRequestToClaude error: %v", err)
		}
		if got := ojson.GetBytesNoCopy(out, "messages.1.content.0.type").String(); got != "thinking" {
			t.Fatalf("messages[1].content[0].type = %q, want thinking. Output: %s", got, string(out))
		}
		if got := ojson.GetBytesNoCopy(out, "messages.1.content.0.thinking").String(); got != "summary notes" {
			t.Fatalf("messages[1].content[0].thinking = %q, want summary notes. Output: %s", got, string(out))
		}
	})

	t.Run("user_role_thought_stays_text", func(t *testing.T) {
		raw := []byte(`{"model":"claude-test","input":[{"type":"thought","role":"user","content":[{"type":"text","text":"hi"}]}]}`)
		out, err := ConvertInteractionsRequestToClaude("claude-test", raw, false)
		if err != nil {
			t.Fatalf("ConvertInteractionsRequestToClaude error: %v", err)
		}
		if got := ojson.GetBytesNoCopy(out, "messages.0.content.0.type").String(); got != "text" {
			t.Fatalf("messages[0].content[0].type = %q, want text. Output: %s", got, string(out))
		}
	})

	t.Run("full_response_wrapper_derives_assistant_role_from_nested_steps", func(t *testing.T) {
		raw := []byte(`{"model":"claude-test","input":[{"type":"user_input","content":[{"type":"text","text":"Think."}]},{"id":"msg_1","object":"interaction","status":"completed","steps":[{"type":"thought","content":[{"type":"text","text":"notes"}]},{"type":"model_output","content":[{"type":"text","text":"Alpha"}]}]},{"type":"user_input","content":[{"type":"text","text":"Next."}]}]}`)
		out, err := ConvertInteractionsRequestToClaude("claude-test", raw, false)
		if err != nil {
			t.Fatalf("ConvertInteractionsRequestToClaude error: %v", err)
		}
		if got := ojson.GetBytesNoCopy(out, "messages.1.role").String(); got != "assistant" {
			t.Fatalf("messages[1].role = %q, want assistant. Output: %s", got, string(out))
		}
		if got := ojson.GetBytesNoCopy(out, "messages.1.content.0.type").String(); got != "thinking" {
			t.Fatalf("messages[1].content[0].type = %q, want thinking. Output: %s", got, string(out))
		}
		if got := ojson.GetBytesNoCopy(out, "messages.1.content.0.thinking").String(); got != "notes" {
			t.Fatalf("messages[1].content[0].thinking = %q, want notes. Output: %s", got, string(out))
		}
		if got := ojson.GetBytesNoCopy(out, "messages.1.content.1.type").String(); got != "text" {
			t.Fatalf("messages[1].content[1].type = %q, want text. Output: %s", got, string(out))
		}
		if got := ojson.GetBytesNoCopy(out, "messages.1.content.1.text").String(); got != "Alpha" {
			t.Fatalf("messages[1].content[1].text = %q, want Alpha. Output: %s", got, string(out))
		}
	})

	t.Run("explicit_user_wrapper_keeps_user_role", func(t *testing.T) {
		raw := []byte(`{"model":"claude-test","input":[{"role":"user","steps":[{"type":"thought","content":[{"type":"text","text":"hi"}]}]}]}`)
		out, err := ConvertInteractionsRequestToClaude("claude-test", raw, false)
		if err != nil {
			t.Fatalf("ConvertInteractionsRequestToClaude error: %v", err)
		}
		if got := ojson.GetBytesNoCopy(out, "messages.0.role").String(); got != "user" {
			t.Fatalf("messages[0].role = %q, want user. Output: %s", got, string(out))
		}
		if got := ojson.GetBytesNoCopy(out, "messages.0.content.0.type").String(); got != "text" {
			t.Fatalf("messages[0].content[0].type = %q, want text. Output: %s", got, string(out))
		}
	})

	t.Run("thought_empty_content_falls_back_to_summary", func(t *testing.T) {
		raw := []byte(`{"model":"claude-test","input":[{"type":"user_input","content":[{"type":"text","text":"Think."}]},{"type":"thought","content":[],"summary":[{"type":"text","text":"fallback notes"}]},{"type":"model_output","content":[{"type":"text","text":"Done."}]},{"type":"user_input","content":[{"type":"text","text":"Next."}]}]}`)
		out, err := ConvertInteractionsRequestToClaude("claude-test", raw, false)
		if err != nil {
			t.Fatalf("ConvertInteractionsRequestToClaude error: %v", err)
		}
		if got := ojson.GetBytesNoCopy(out, "messages.1.content.0.type").String(); got != "thinking" {
			t.Fatalf("messages[1].content[0].type = %q, want thinking. Output: %s", got, string(out))
		}
		if got := ojson.GetBytesNoCopy(out, "messages.1.content.0.thinking").String(); got != "fallback notes" {
			t.Fatalf("messages[1].content[0].thinking = %q, want fallback notes. Output: %s", got, string(out))
		}
	})

	t.Run("thought_empty_string_and_blank_text_content_fall_back_to_summary", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			raw  string
			want string
		}{
			{
				name: "empty_string",
				raw:  `{"model":"claude-test","input":[{"type":"user_input","content":[{"type":"text","text":"Think."}]},{"type":"thought","content":"","summary":[{"type":"text","text":"summary from empty string"}]},{"type":"model_output","content":[{"type":"text","text":"Done."}]}]}`,
				want: "summary from empty string",
			},
			{
				name: "empty_text_part",
				raw:  `{"model":"claude-test","input":[{"type":"user_input","content":[{"type":"text","text":"Think."}]},{"type":"thought","content":[{"type":"text","text":""}],"summary":[{"type":"text","text":"summary from empty part"}]},{"type":"model_output","content":[{"type":"text","text":"Done."}]}]}`,
				want: "summary from empty part",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				out, err := ConvertInteractionsRequestToClaude("claude-test", []byte(tc.raw), false)
				if err != nil {
					t.Fatalf("ConvertInteractionsRequestToClaude error: %v", err)
				}
				if got := ojson.GetBytesNoCopy(out, "messages.1.content.0.type").String(); got != "thinking" {
					t.Fatalf("messages[1].content[0].type = %q, want thinking. Output: %s", got, string(out))
				}
				if got := ojson.GetBytesNoCopy(out, "messages.1.content.0.thinking").String(); got != tc.want {
					t.Fatalf("messages[1].content[0].thinking = %q, want %q. Output: %s", got, tc.want, string(out))
				}
			})
		}
	})

	t.Run("thought_summary_custom_text_type_stays_thinking", func(t *testing.T) {
		raw := []byte(`{"model":"claude-test","input":[{"type":"user_input","content":[{"type":"text","text":"Think."}]},{"type":"thought","summary":[{"type":"summary_text","text":"custom summary"}]},{"type":"model_output","content":[{"type":"text","text":"Done."}]}]}`)
		out, err := ConvertInteractionsRequestToClaude("claude-test", raw, false)
		if err != nil {
			t.Fatalf("ConvertInteractionsRequestToClaude error: %v", err)
		}
		if got := ojson.GetBytesNoCopy(out, "messages.1.content.0.type").String(); got != "thinking" {
			t.Fatalf("messages[1].content[0].type = %q, want thinking. Output: %s", got, string(out))
		}
		if got := ojson.GetBytesNoCopy(out, "messages.1.content.0.thinking").String(); got != "custom summary" {
			t.Fatalf("messages[1].content[0].thinking = %q, want custom summary. Output: %s", got, string(out))
		}
	})
}
