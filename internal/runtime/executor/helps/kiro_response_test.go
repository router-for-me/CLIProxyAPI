package helps

import (
	"bytes"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

type kiroSSEEvent struct {
	name string
	data ojson.Result
}

func parseKiroSSE(t *testing.T, chunks [][]byte) []kiroSSEEvent {
	t.Helper()
	var out []kiroSSEEvent
	for _, chunk := range chunks {
		if !bytes.HasSuffix(chunk, []byte("\n\n")) {
			t.Fatalf("event not terminated by blank line: %q", chunk)
		}
		lines := strings.Split(strings.TrimSpace(string(chunk)), "\n")
		if len(lines) != 2 || !strings.HasPrefix(lines[0], "event: ") || !strings.HasPrefix(lines[1], "data: ") {
			t.Fatalf("malformed SSE event %q", chunk)
		}
		data := strings.TrimPrefix(lines[1], "data: ")
		if !ojson.Valid(data) {
			t.Fatalf("invalid JSON in %q", chunk)
		}
		out = append(out, kiroSSEEvent{name: strings.TrimPrefix(lines[0], "event: "), data: ojson.Parse(data)})
	}
	return out
}

func runKiroConverter(t *testing.T, events []KiroEvent) (*KiroClaudeConverter, []kiroSSEEvent) {
	t.Helper()
	conv := NewKiroClaudeConverter("claude-sonnet-5", 42)
	chunks := conv.Start()
	for _, ev := range events {
		out, err := conv.Handle(ev)
		if err != nil {
			t.Fatal(err)
		}
		chunks = append(chunks, out...)
	}
	chunks = append(chunks, conv.Finish(func(s string) int64 { return int64(len(s)) })...)
	return conv, parseKiroSSE(t, chunks)
}

func kev(eventType, payload string) KiroEvent {
	return KiroEvent{EventType: eventType, MessageType: "event", Payload: []byte(payload)}
}

func TestKiroConverterThinkingTextAndToolUse(t *testing.T) {
	conv, events := runKiroConverter(t, []KiroEvent{
		kev("reasoningContentEvent", `{"text":"Let me "}`),
		kev("reasoningContentEvent", `{"text":"think."}`),
		kev("reasoningContentEvent", `{"signature":"sig-1"}`),
		kev("assistantResponseEvent", `{"content":"I'll read it."}`),
		kev("toolUseEvent", `{"toolUseId":"tu1","name":"read_file","input":"{\"pa"}`),
		kev("toolUseEvent", `{"toolUseId":"tu1","name":"read_file","input":"th\":\"a.txt\"}"}`),
		kev("toolUseEvent", `{"toolUseId":"tu1","name":"read_file","stop":true}`),
		kev("toolUseEvent", `{"toolUseId":"tu2","name":"list","stop":true}`),
		kev("metadataEvent", `{"tokenUsage":{"uncachedInputTokens":100,"outputTokens":20,"cacheReadInputTokens":7,"totalTokens":127}}`),
		kev("meteringEvent", `{"usage":0.25,"unit":"credit"}`),
	})

	var seq []string
	for _, ev := range events {
		label := ev.name
		if idx := ev.data.Get("index"); idx.Exists() {
			label += "#" + idx.String()
		}
		if typ := ev.data.Get("content_block.type"); typ.Exists() {
			label += ":" + typ.String()
		}
		if typ := ev.data.Get("delta.type"); typ.Exists() && ev.name == "content_block_delta" {
			label += ":" + typ.String()
		}
		seq = append(seq, label)
	}
	want := []string{
		"message_start",
		"content_block_start#0:thinking", "content_block_delta#0:thinking_delta", "content_block_delta#0:thinking_delta", "content_block_delta#0:signature_delta", "content_block_stop#0",
		"content_block_start#1:text", "content_block_delta#1:text_delta", "content_block_stop#1",
		"content_block_start#2:tool_use", "content_block_delta#2:input_json_delta", "content_block_delta#2:input_json_delta", "content_block_stop#2",
		"content_block_start#3:tool_use", "content_block_delta#3:input_json_delta", "content_block_stop#3",
		"message_delta", "message_stop",
	}
	if strings.Join(seq, "\n") != strings.Join(want, "\n") {
		t.Fatalf("event sequence:\n%s\nwant:\n%s", strings.Join(seq, "\n"), strings.Join(want, "\n"))
	}
	if got := events[0].data.Get("message.usage.input_tokens").Int(); got != 42 {
		t.Fatalf("message_start input_tokens = %d", got)
	}
	if got := events[9].data.Get("content_block.id").String(); got != "tu1" {
		t.Fatalf("tool id = %q", got)
	}
	if got := events[14].data.Get("delta.partial_json").String(); got != "{}" {
		t.Fatalf("empty tool input delta = %q", got)
	}
	delta := events[len(events)-2].data
	if delta.Get("delta.stop_reason").String() != "tool_use" || delta.Get("usage.output_tokens").Int() != 20 || delta.Get("usage.input_tokens").Int() != 100 || delta.Get("usage.cache_read_input_tokens").Int() != 7 {
		t.Fatalf("message_delta = %s", delta.Raw)
	}

	msg, err := conv.Message()
	if err != nil {
		t.Fatal(err)
	}
	root := ojson.ParseBytes(msg)
	checks := map[string]string{
		"content.0.type":       "thinking",
		"content.0.thinking":   "Let me think.",
		"content.0.signature":  "sig-1",
		"content.1.text":       "I'll read it.",
		"content.2.type":       "tool_use",
		"content.2.input.path": "a.txt",
		"content.3.name":       "list",
		"stop_reason":          "tool_use",
		"usage.input_tokens":   "100",
	}
	for path, want := range checks {
		if got := root.Get(path).String(); got != want {
			t.Fatalf("message %s = %q, want %q\n%s", path, got, want, msg)
		}
	}
	if !root.Get("content.3.input").IsObject() {
		t.Fatalf("empty tool input should be {}: %s", msg)
	}
}

func TestKiroConverterEstimatesUsageAndStopReason(t *testing.T) {
	conv, events := runKiroConverter(t, []KiroEvent{
		kev("assistantResponseEvent", `{"content":"abc"}`),
		kev("assistantResponseEvent", `{"content":"de"}`),
		kev("metadataEvent", `{"stopReason":"MAX_TOKENS"}`),
	})
	delta := events[len(events)-2].data
	if delta.Get("delta.stop_reason").String() != "max_tokens" || delta.Get("usage.output_tokens").Int() != 5 || delta.Get("usage.input_tokens").Int() != 42 {
		t.Fatalf("message_delta = %s", delta.Raw)
	}
	if u := conv.Usage(); u.Reported || u.OutputTokens != 5 {
		t.Fatalf("usage = %+v", u)
	}
	msg, _ := conv.Message()
	if got := ojson.GetBytes(msg, "content.0.text").String(); got != "abcde" {
		t.Fatalf("text = %q", got)
	}
}

func TestKiroConverterStreamErrors(t *testing.T) {
	for _, ev := range []KiroEvent{
		kev("invalidStateEvent", `{"reason":"INVALID","message":"bad state"}`),
		kev("throttlingError", `{"message":"slow"}`),
		{MessageType: "error", ErrorCode: "InternalFailure", ErrorMessage: "boom"},
	} {
		if _, err := NewKiroClaudeConverter("m", 0).Handle(ev); err == nil {
			t.Fatalf("event %+v produced no error", ev)
		}
	}
	_, err := NewKiroClaudeConverter("m", 0).Handle(kev("throttlingError", `{"message":"slow"}`))
	if upstream, ok := err.(*KiroUpstreamError); !ok || upstream.Type != "ThrottlingException" {
		t.Fatalf("throttling error = %#v", err)
	}
}

func TestKiroConverterRedactedThinking(t *testing.T) {
	conv, events := runKiroConverter(t, []KiroEvent{
		kev("reasoningContentEvent", `{"redactedContent":"b64data"}`),
		kev("assistantResponseEvent", `{"content":"ok"}`),
	})
	if events[1].data.Get("content_block.type").String() != "redacted_thinking" || events[1].data.Get("content_block.data").String() != "b64data" {
		t.Fatalf("redacted start = %s", events[1].data.Raw)
	}
	msg, _ := conv.Message()
	if got := ojson.GetBytes(msg, "content.1.text").String(); got != "ok" {
		t.Fatalf("message = %s", msg)
	}
}
