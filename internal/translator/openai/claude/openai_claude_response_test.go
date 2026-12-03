package claude

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

type sseEvent struct {
	Type    string
	Payload string
}

func runStream(t *testing.T, originalReq string, chunks ...string) []sseEvent {
	t.Helper()

	var paramAny any
	var emitted [][]byte
	for _, chunk := range chunks {
		emitted = append(emitted, ConvertOpenAIResponseToClaude(
			context.Background(),
			"",
			[]byte(originalReq),
			nil,
			[]byte("data: "+chunk),
			&paramAny,
		)...)
	}
	emitted = append(emitted, ConvertOpenAIResponseToClaude(
		context.Background(),
		"",
		[]byte(originalReq),
		nil,
		[]byte("data: [DONE]"),
		&paramAny,
	)...)

	var events []sseEvent
	for _, raw := range emitted {
		s := string(raw)
		if !strings.HasPrefix(s, "event: ") {
			continue
		}
		nl := strings.Index(s, "\n")
		if nl < 0 {
			continue
		}
		typ := strings.TrimPrefix(s[:nl], "event: ")
		rest := s[nl+1:]
		if !strings.HasPrefix(rest, "data: ") {
			continue
		}
		payload := strings.TrimRight(strings.TrimPrefix(rest, "data: "), "\n")
		events = append(events, sseEvent{Type: typ, Payload: payload})
	}
	return events
}

func countByType(events []sseEvent, typ string) int {
	n := 0
	for _, e := range events {
		if e.Type == typ {
			n++
		}
	}
	return n
}

func toolUseStarts(events []sseEvent) []sseEvent {
	var out []sseEvent
	for _, e := range events {
		if e.Type != "content_block_start" {
			continue
		}
		if ojson.Get(e.Payload, "content_block.type").String() == "tool_use" {
			out = append(out, e)
		}
	}
	return out
}

func blockIndices(events []sseEvent) []int64 {
	var idx []int64
	for _, e := range events {
		if e.Type == "content_block_start" {
			idx = append(idx, ojson.Get(e.Payload, "index").Int())
		}
	}
	return idx
}

func lastStopReason(events []sseEvent) string {
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Type == "message_delta" {
			return ojson.Get(events[i].Payload, "delta.stop_reason").String()
		}
	}
	return ""
}

const streamReq = `{"stream":true}`

func TestStreaming_LateUsageOnlyDoesNotEmitAfterMessageStop(t *testing.T) {
	events := runStream(t, streamReq,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"content":"hello"},"finish_reason":null}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`,
		`{"id":"c1","model":"m","choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1}}`,
	)

	if got := countByType(events, "message_delta"); got != 1 {
		t.Fatalf("expected exactly one message_delta, got %d (events=%+v)", got, events)
	}
	if got := countByType(events, "message_stop"); got != 1 {
		t.Fatalf("expected exactly one message_stop, got %d (events=%+v)", got, events)
	}
	if len(events) == 0 || events[len(events)-1].Type != "message_stop" {
		t.Fatalf("message_stop must be the last semantic event (events=%+v)", events)
	}
}

func TestStreaming_SplitUsageFinishReasonThenTrailingUsageChunk_PreservesCachedTokens(t *testing.T) {
	tests := []struct {
		name         string
		firstChunks  []string
		finishChunk  string
		wantStopType string
	}{
		{
			name: "text content with stop finish_reason",
			firstChunks: []string{
				`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"hello"},"finish_reason":null}]}`,
			},
			finishChunk:  `{"id":"c1","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":140025,"completion_tokens":741,"total_tokens":140766,"prompt_tokens_details":{}}}`,
			wantStopType: "end_turn",
		},
		{
			name: "tool call with tool_calls finish_reason",
			firstChunks: []string{
				`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"a.txt\"}"}}]},"finish_reason":null}]}`,
			},
			finishChunk:  `{"id":"c1","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":140025,"completion_tokens":741,"total_tokens":140766,"prompt_tokens_details":{}}}`,
			wantStopType: "tool_use",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			trailingUsageChunk := `{"id":"c1","model":"m","choices":[],"usage":{"prompt_tokens":140025,"completion_tokens":741,"total_tokens":140766,"prompt_tokens_details":{"cached_tokens":139136}}}`
			allChunks := append(append([]string{}, tt.firstChunks...), tt.finishChunk, trailingUsageChunk)

			events := runStream(t, streamReq, allChunks...)

			if got := countByType(events, "message_delta"); got != 1 {
				t.Fatalf("expected exactly one message_delta, got %d (events=%+v)", got, events)
			}
			if got := countByType(events, "message_stop"); got != 1 {
				t.Fatalf("expected exactly one message_stop, got %d (events=%+v)", got, events)
			}
			if len(events) == 0 || events[len(events)-1].Type != "message_stop" {
				t.Fatalf("message_stop must be the last semantic event (events=%+v)", events)
			}

			var deltaPayload string
			for _, e := range events {
				if e.Type == "message_delta" {
					deltaPayload = e.Payload
					break
				}
			}
			if deltaPayload == "" {
				t.Fatalf("missing message_delta event in %+v", events)
			}

			if gotStop := ojson.Get(deltaPayload, "delta.stop_reason").String(); gotStop != tt.wantStopType {
				t.Fatalf("stop_reason = %q, want %q", gotStop, tt.wantStopType)
			}

			cached := ojson.Get(deltaPayload, "usage.cache_read_input_tokens").Int()
			if cached != 139136 {
				t.Fatalf("expected cache_read_input_tokens = 139136, got %d (payload=%s)", cached, deltaPayload)
			}

			input := ojson.Get(deltaPayload, "usage.input_tokens").Int()
			if input != 889 {
				t.Fatalf("expected deducted input_tokens = 889, got %d (payload=%s)", input, deltaPayload)
			}

			output := ojson.Get(deltaPayload, "usage.output_tokens").Int()
			if output != 741 {
				t.Fatalf("expected output_tokens = 741, got %d (payload=%s)", output, deltaPayload)
			}
		})
	}
}

func TestConvertOpenAIResponseToClaude_StreamIgnoresNullToolNameDelta(t *testing.T) {
	originalRequest := []byte(streamReq)
	var param any

	firstChunks := ConvertOpenAIResponseToClaude(
		context.Background(),
		"test-model",
		originalRequest,
		nil,
		[]byte(`data: {"id":"chatcmpl_1","model":"test-model","created":1,"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"read_file","arguments":""}}]},"finish_reason":null}]}`),
		&param,
	)
	firstOutput := bytes.Join(firstChunks, nil)
	if !bytes.Contains(firstOutput, []byte(`"name":"read_file"`)) {
		t.Fatalf("expected first chunk to start read_file tool block, got %s", string(firstOutput))
	}

	secondChunks := ConvertOpenAIResponseToClaude(
		context.Background(),
		"test-model",
		originalRequest,
		nil,
		[]byte(`data: {"id":"chatcmpl_1","model":"test-model","created":1,"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":null,"arguments":"{\"path\":\"/tmp/a\"}"}}]},"finish_reason":null}]}`),
		&param,
	)
	secondOutput := bytes.Join(secondChunks, nil)
	if bytes.Contains(secondOutput, []byte(`content_block_start`)) {
		t.Fatalf("did not expect null tool name delta to start a new content block, got %s", string(secondOutput))
	}
	if bytes.Contains(secondOutput, []byte(`"name":""`)) {
		t.Fatalf("did not expect null tool name delta to emit an empty tool name, got %s", string(secondOutput))
	}
}

func TestStreamingTool_EmptyNameThroughout(t *testing.T) {
	events := runStream(t, streamReq,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_a","function":{"name":"","arguments":""}}]}}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"","arguments":"{\"x\":1}"}}]}}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
	)

	starts := toolUseStarts(events)
	if len(starts) != 1 {
		t.Fatalf("expected one tool_use content_block_start with synthetic name, got %d (events=%+v)", len(starts), events)
	}
	if name := ojson.Get(starts[0].Payload, "content_block.name").String(); name != "tool_0" {
		t.Fatalf("announced tool name = %q, want %q", name, "tool_0")
	}
	if id := ojson.Get(starts[0].Payload, "content_block.id").String(); id != "call_a" {
		t.Fatalf("announced tool id = %q, want %q", id, "call_a")
	}
	if got := countByType(events, "content_block_delta"); got != 1 {
		t.Fatalf("expected one content_block_delta for accumulated args, got %d", got)
	}
	if got := countByType(events, "content_block_stop"); got != 1 {
		t.Fatalf("expected one content_block_stop, got %d", got)
	}
	if got := lastStopReason(events); got != "tool_use" {
		t.Fatalf("stop_reason = %q, want %q", got, "tool_use")
	}
}

func TestStreamingTool_NullName(t *testing.T) {
	events := runStream(t, streamReq,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_a","function":{"name":null,"arguments":""}}]}}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
	)
	starts := toolUseStarts(events)
	if len(starts) != 1 {
		t.Fatalf("null name with id should belated-emit synthetic tool name; got %d", len(starts))
	}
	if name := ojson.Get(starts[0].Payload, "content_block.name").String(); name != "tool_0" {
		t.Fatalf("announced tool name = %q, want %q", name, "tool_0")
	}
	if id := ojson.Get(starts[0].Payload, "content_block.id").String(); id != "call_a" {
		t.Fatalf("announced tool id = %q, want %q", id, "call_a")
	}
	if got := countByType(events, "content_block_stop"); got != 1 {
		t.Fatalf("expected one content_block_stop, got %d", got)
	}
	if got := lastStopReason(events); got != "tool_use" {
		t.Fatalf("stop_reason = %q, want %q", got, "tool_use")
	}
}

func TestStreamingTool_NonStringName(t *testing.T) {
	events := runStream(t, streamReq,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_a","function":{"name":123,"arguments":""}}]}}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
	)
	starts := toolUseStarts(events)
	if len(starts) != 1 {
		t.Fatalf("non-string name with id should belated-emit synthetic tool name; got %d", len(starts))
	}
	if name := ojson.Get(starts[0].Payload, "content_block.name").String(); name != "tool_0" {
		t.Fatalf("announced tool name = %q, want %q", name, "tool_0")
	}
}

func TestStreamingTool_RepeatedName(t *testing.T) {
	events := runStream(t, streamReq,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_a","function":{"name":"do_it","arguments":""}}]}}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"do_it","arguments":"{\"x\""}}]}}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"do_it","arguments":":1}"}}]}}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
	)

	starts := toolUseStarts(events)
	if len(starts) != 1 {
		t.Fatalf("expected exactly one tool_use start, got %d", len(starts))
	}
	if name := ojson.Get(starts[0].Payload, "content_block.name").String(); name != "do_it" {
		t.Fatalf("announced tool name = %q, want %q", name, "do_it")
	}
	if got := countByType(events, "content_block_stop"); got != 1 {
		t.Fatalf("expected exactly one content_block_stop, got %d", got)
	}
}

func TestStreamingTool_MixedEmptyNameAndValid(t *testing.T) {
	events := runStream(t, streamReq,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[
			{"index":0,"id":"call_empty","function":{"name":"","arguments":""}},
			{"index":1,"id":"call_real","function":{"name":"do_it","arguments":""}}
		]}}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"tool_calls":[
			{"index":1,"function":{"arguments":"{}"}}
		]}}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
	)

	starts := toolUseStarts(events)
	if len(starts) != 2 {
		t.Fatalf("expected two tool_use starts (valid mid-stream + synthetic empty-name), got %d", len(starts))
	}
	// Valid name+id is emitted mid-stream first; empty-name is belated at finish.
	if name := ojson.Get(starts[0].Payload, "content_block.name").String(); name != "do_it" {
		t.Fatalf("first tool name = %q, want %q", name, "do_it")
	}
	if name := ojson.Get(starts[1].Payload, "content_block.name").String(); name != "tool_0" {
		t.Fatalf("second tool name = %q, want %q", name, "tool_0")
	}
	if got := countByType(events, "content_block_stop"); got != 2 {
		t.Fatalf("expected two content_block_stop events, got %d", got)
	}

	indices := blockIndices(events)
	if len(indices) < 2 || indices[0] != 0 || indices[1] != 1 {
		t.Fatalf("content_block_start indices must be [0,1], got %v", indices)
	}
}

func TestStreamingTool_EmptyNameWithoutSignalIsSuppressed(t *testing.T) {
	events := runStream(t, streamReq,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"function":{"name":"","arguments":""}}]}}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
	)
	if got := len(toolUseStarts(events)); got != 0 {
		t.Fatalf("empty name without id/args must stay suppressed; got %d", got)
	}
	if got := lastStopReason(events); got == "tool_use" {
		t.Fatalf("stop_reason must not be tool_use when zero tool_use blocks were emitted; got %q", got)
	}
}

func TestStreamingTool_EmptyIDDeferStart(t *testing.T) {
	events := runStream(t, streamReq,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"","function":{"name":"do_it","arguments":""}}]}}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_real","function":{"arguments":"{}"}}]}}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
	)

	starts := toolUseStarts(events)
	if len(starts) != 1 {
		t.Fatalf("expected exactly one tool_use start once id arrived, got %d", len(starts))
	}
	if id := ojson.Get(starts[0].Payload, "content_block.id").String(); id != "call_real" {
		t.Fatalf("announced tool id = %q, want %q", id, "call_real")
	}
}

func TestStreamingTool_IDInDeltaWithoutFunction(t *testing.T) {
	events := runStream(t, streamReq,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"function":{"name":"do_it"}}]}}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_real"}]}}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{}"}}]}}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
	)

	starts := toolUseStarts(events)
	if len(starts) != 1 {
		t.Fatalf("expected exactly one tool_use start when id arrives in a function-less delta, got %d", len(starts))
	}
	if id := ojson.Get(starts[0].Payload, "content_block.id").String(); id != "call_real" {
		t.Fatalf("announced tool id = %q, want %q", id, "call_real")
	}
	if name := ojson.Get(starts[0].Payload, "content_block.name").String(); name != "do_it" {
		t.Fatalf("announced tool name = %q, want %q", name, "do_it")
	}
	if got := countByType(events, "content_block_stop"); got != 1 {
		t.Fatalf("expected exactly one content_block_stop, got %d", got)
	}
}

func TestStreamingTool_StopReasonWithEmittedTool(t *testing.T) {
	events := runStream(t, streamReq,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_a","function":{"name":"do_it","arguments":"{}"}}]}}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`,
	)
	if got := lastStopReason(events); got != "tool_use" {
		t.Fatalf("stop_reason = %q, want %q", got, "tool_use")
	}
}

func TestStreamingTool_StopReasonWhenIDNeverArrives(t *testing.T) {
	events := runStream(t, streamReq,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"function":{"name":"do_it","arguments":""}}]}}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{}"}}]}}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
	)

	starts := toolUseStarts(events)
	if len(starts) != 1 {
		t.Fatalf("expected one belated tool_use start with synthetic id, got %d", len(starts))
	}
	id := ojson.Get(starts[0].Payload, "content_block.id").String()
	if !strings.HasPrefix(id, "toolu_") {
		t.Fatalf("synthetic id should match toolu_<nanos>_<n>, got %q", id)
	}
	if name := ojson.Get(starts[0].Payload, "content_block.name").String(); name != "do_it" {
		t.Fatalf("announced tool name = %q, want %q", name, "do_it")
	}
	if got := lastStopReason(events); got != "tool_use" {
		t.Fatalf("stop_reason = %q, want %q", got, "tool_use")
	}
}

func TestStreamingTool_BelatedStartsUseOpenAIToolIndexOrder(t *testing.T) {
	events := runStream(t, streamReq,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[
			{"index":2,"function":{"name":"third_tool","arguments":"{}"}},
			{"index":0,"function":{"name":"first_tool","arguments":"{}"}},
			{"index":1,"function":{"name":"second_tool","arguments":"{}"}}
		]}}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
	)

	starts := toolUseStarts(events)
	if len(starts) != 3 {
		t.Fatalf("expected three belated tool_use starts, got %d", len(starts))
	}

	wantNames := []string{"first_tool", "second_tool", "third_tool"}
	for i, wantName := range wantNames {
		if name := ojson.Get(starts[i].Payload, "content_block.name").String(); name != wantName {
			t.Fatalf("tool_use start %d name = %q, want %q (starts=%+v)", i, name, wantName, starts)
		}
		if blockIndex := ojson.Get(starts[i].Payload, "index").Int(); blockIndex != int64(i) {
			t.Fatalf("tool_use start %d block index = %d, want %d", i, blockIndex, i)
		}
	}
}

func TestStreamingTool_LateIDAfterFinalization(t *testing.T) {
	events := runStream(t, streamReq,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"function":{"name":"do_it"}}]}}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_late"}]}}]}`,
	)

	starts := toolUseStarts(events)
	if len(starts) != 1 {
		t.Fatalf("expected one belated tool_use start, got %d", len(starts))
	}

	var sawMessageStop bool
	for _, e := range events {
		if e.Type == "message_stop" {
			sawMessageStop = true
			continue
		}
		if sawMessageStop {
			switch e.Type {
			case "content_block_start", "content_block_delta", "content_block_stop":
				t.Fatalf("event %q emitted after message_stop (events=%+v)", e.Type, events)
			}
		}
	}
}

func TestStreamingTool_StopReasonMixedEmptyNameAndValid(t *testing.T) {
	events := runStream(t, streamReq,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[
			{"index":0,"id":"call_empty","function":{"name":"","arguments":""}},
			{"index":1,"id":"call_real","function":{"name":"do_it","arguments":"{}"}}
		]}}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
	)
	if got := lastStopReason(events); got != "tool_use" {
		t.Fatalf("stop_reason = %q, want %q", got, "tool_use")
	}
	if got := len(toolUseStarts(events)); got != 2 {
		t.Fatalf("expected two tool_use starts, got %d", got)
	}
}

func TestStreamingTool_EmptyNameArgsOnlyNoID(t *testing.T) {
	events := runStream(t, streamReq,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"function":{"name":"","arguments":"{\"q\":\"x\"}"}}]}}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
	)
	starts := toolUseStarts(events)
	if len(starts) != 1 {
		t.Fatalf("expected one belated tool_use start for empty-name args-only call, got %d", len(starts))
	}
	if name := ojson.Get(starts[0].Payload, "content_block.name").String(); name != "tool_0" {
		t.Fatalf("announced tool name = %q, want %q", name, "tool_0")
	}
	id := ojson.Get(starts[0].Payload, "content_block.id").String()
	if !strings.HasPrefix(id, "toolu_") {
		t.Fatalf("synthetic id should match toolu_<nanos>_<n>, got %q", id)
	}
	if got := lastStopReason(events); got != "tool_use" {
		t.Fatalf("stop_reason = %q, want %q", got, "tool_use")
	}
}

func TestStreamingTool_OmittedFinishReasonEmitsMessageDeltaOnDone(t *testing.T) {
	events := runStream(t, streamReq,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","function":{"name":"get_weather","arguments":"{\"loc\":\"Paris\"}"}}]},"finish_reason":null}]}`,
	)

	if got := countByType(events, "message_delta"); got != 1 {
		t.Fatalf("expected exactly one message_delta, got %d (events=%+v)", got, events)
	}
	if got := lastStopReason(events); got != "tool_use" {
		t.Fatalf("stop_reason = %q, want %q", got, "tool_use")
	}
	if got := countByType(events, "message_stop"); got != 1 {
		t.Fatalf("expected exactly one message_stop, got %d (events=%+v)", got, events)
	}
	if len(events) < 2 || events[len(events)-2].Type != "message_delta" || events[len(events)-1].Type != "message_stop" {
		t.Fatalf("expected message_delta followed by message_stop at end (events=%+v)", events)
	}
}

func TestStreamingText_OmittedFinishReasonEmitsEndTurnOnDone(t *testing.T) {
	events := runStream(t, streamReq,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"hello world"},"finish_reason":null}]}`,
	)

	if got := countByType(events, "message_delta"); got != 1 {
		t.Fatalf("expected exactly one message_delta, got %d (events=%+v)", got, events)
	}
	if got := lastStopReason(events); got != "end_turn" {
		t.Fatalf("stop_reason = %q, want %q", got, "end_turn")
	}
	if got := countByType(events, "message_stop"); got != 1 {
		t.Fatalf("expected exactly one message_stop, got %d (events=%+v)", got, events)
	}
}

func TestStreamingTool_UsageWithoutFinishReasonEmitsMessageDelta(t *testing.T) {
	events := runStream(t, streamReq,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","function":{"name":"get_weather","arguments":"{\"loc\":\"Paris\"}"}}]},"finish_reason":null}]}`,
		`{"id":"c1","model":"m","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5}}`,
	)

	if got := countByType(events, "message_delta"); got != 1 {
		t.Fatalf("expected exactly one message_delta, got %d (events=%+v)", got, events)
	}
	if got := lastStopReason(events); got != "tool_use" {
		t.Fatalf("stop_reason = %q, want %q", got, "tool_use")
	}
	var deltaEvent *sseEvent
	for _, e := range events {
		if e.Type == "message_delta" {
			deltaEvent = &e
			break
		}
	}
	if deltaEvent == nil {
		t.Fatalf("missing message_delta event")
	}
	if input := ojson.Get(deltaEvent.Payload, "usage.input_tokens").Int(); input != 10 {
		t.Fatalf("input_tokens = %d, want 10", input)
	}
	if output := ojson.Get(deltaEvent.Payload, "usage.output_tokens").Int(); output != 5 {
		t.Fatalf("output_tokens = %d, want 5", output)
	}
	if got := countByType(events, "message_stop"); got != 1 {
		t.Fatalf("expected exactly one message_stop, got %d (events=%+v)", got, events)
	}
}

func TestStreamingTool_PerChunkUsagePreservesToolArguments(t *testing.T) {
	events := runStream(t, streamReq,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"Skill","arguments":""}}]},"finish_reason":null}],"usage":{"prompt_tokens":191,"completion_tokens":5}}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"function":{"arguments":"{\"skill\": \"stop-s"}}]},"finish_reason":null}],"usage":{"prompt_tokens":191,"completion_tokens":10}}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"function":{"arguments":"lop\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":191,"completion_tokens":15}}`,
	)

	starts := toolUseStarts(events)
	if len(starts) != 1 {
		t.Fatalf("expected one tool_use start, got %d (starts=%+v)", len(starts), starts)
	}
	if name := ojson.Get(starts[0].Payload, "content_block.name").String(); name != "Skill" {
		t.Fatalf("tool name = %q, want %q", name, "Skill")
	}
	if id := ojson.Get(starts[0].Payload, "content_block.id").String(); id != "call_1" {
		t.Fatalf("tool id = %q, want %q", id, "call_1")
	}

	var deltas []sseEvent
	for _, e := range events {
		if e.Type == "content_block_delta" && ojson.Get(e.Payload, "delta.type").String() == "input_json_delta" {
			deltas = append(deltas, e)
		}
	}
	if len(deltas) == 0 {
		t.Fatalf("expected at least one input_json_delta, got none (events=%+v)", events)
	}

	var mergedArgs strings.Builder
	for _, d := range deltas {
		mergedArgs.WriteString(ojson.Get(d.Payload, "delta.partial_json").String())
	}
	if merged := mergedArgs.String(); merged != `{"skill": "stop-slop"}` {
		t.Fatalf("merged arguments = %q, want %q", merged, `{"skill": "stop-slop"}`)
	}

	if got := countByType(events, "message_delta"); got != 1 {
		t.Fatalf("expected exactly one message_delta, got %d (events=%+v)", got, events)
	}
	if got := lastStopReason(events); got != "tool_use" {
		t.Fatalf("stop_reason = %q, want %q", got, "tool_use")
	}
	if got := countByType(events, "message_stop"); got != 1 {
		t.Fatalf("expected exactly one message_stop, got %d (events=%+v)", got, events)
	}

	var deltaEvent *sseEvent
	for _, e := range events {
		if e.Type == "message_delta" {
			deltaEvent = &e
			break
		}
	}
	if deltaEvent == nil {
		t.Fatalf("missing message_delta event")
	}
	if input := ojson.Get(deltaEvent.Payload, "usage.input_tokens").Int(); input != 191 {
		t.Fatalf("input_tokens = %d, want 191", input)
	}
	if output := ojson.Get(deltaEvent.Payload, "usage.output_tokens").Int(); output != 15 {
		t.Fatalf("output_tokens = %d, want 15", output)
	}
}

func TestStreamingTool_PerChunkUsageOmittedFinishReasonPreservesToolArguments(t *testing.T) {
	events := runStream(t, streamReq,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"Skill","arguments":""}}]},"finish_reason":null}],"usage":{"prompt_tokens":191,"completion_tokens":5}}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"function":{"arguments":"{\"skill\": \"stop-s"}}]},"finish_reason":null}],"usage":{"prompt_tokens":191,"completion_tokens":10}}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"function":{"arguments":"lop\"}"}}]},"finish_reason":null}],"usage":{"prompt_tokens":191,"completion_tokens":15}}`,
	)

	starts := toolUseStarts(events)
	if len(starts) != 1 {
		t.Fatalf("expected one tool_use start, got %d (starts=%+v)", len(starts), starts)
	}
	if name := ojson.Get(starts[0].Payload, "content_block.name").String(); name != "Skill" {
		t.Fatalf("tool name = %q, want %q", name, "Skill")
	}

	var deltas []sseEvent
	for _, e := range events {
		if e.Type == "content_block_delta" && ojson.Get(e.Payload, "delta.type").String() == "input_json_delta" {
			deltas = append(deltas, e)
		}
	}
	if len(deltas) == 0 {
		t.Fatalf("expected at least one input_json_delta, got none (events=%+v)", events)
	}

	var mergedArgs strings.Builder
	for _, d := range deltas {
		mergedArgs.WriteString(ojson.Get(d.Payload, "delta.partial_json").String())
	}
	if merged := mergedArgs.String(); merged != `{"skill": "stop-slop"}` {
		t.Fatalf("merged arguments = %q, want %q", merged, `{"skill": "stop-slop"}`)
	}

	if got := countByType(events, "message_delta"); got != 1 {
		t.Fatalf("expected exactly one message_delta, got %d (events=%+v)", got, events)
	}
	if got := lastStopReason(events); got != "tool_use" {
		t.Fatalf("stop_reason = %q, want %q", got, "tool_use")
	}
	if got := countByType(events, "message_stop"); got != 1 {
		t.Fatalf("expected exactly one message_stop, got %d (events=%+v)", got, events)
	}

	var deltaEvent *sseEvent
	for _, e := range events {
		if e.Type == "message_delta" {
			deltaEvent = &e
			break
		}
	}
	if deltaEvent == nil {
		t.Fatalf("missing message_delta event")
	}
	if input := ojson.Get(deltaEvent.Payload, "usage.input_tokens").Int(); input != 191 {
		t.Fatalf("input_tokens = %d, want 191", input)
	}
	if output := ojson.Get(deltaEvent.Payload, "usage.output_tokens").Int(); output != 15 {
		t.Fatalf("output_tokens = %d, want 15", output)
	}
}

func TestStreamingTool_OmittedToolCallIndexPreservesParallelCalls(t *testing.T) {
	events := runStream(t, streamReq,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[
			{"id":"call_weather","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Paris\"}"}},
			{"id":"call_time","type":"function","function":{"name":"get_time","arguments":"{\"tz\":\"UTC\"}"}}
		]},"finish_reason":"tool_calls"}]}`,
	)

	starts := toolUseStarts(events)
	if len(starts) != 2 {
		t.Fatalf("expected two tool_use starts, got %d (starts=%+v)", len(starts), starts)
	}

	if id := ojson.Get(starts[0].Payload, "content_block.id").String(); id != "call_weather" {
		t.Fatalf("first tool id = %q, want %q", id, "call_weather")
	}
	if name := ojson.Get(starts[0].Payload, "content_block.name").String(); name != "get_weather" {
		t.Fatalf("first tool name = %q, want %q", name, "get_weather")
	}
	if id := ojson.Get(starts[1].Payload, "content_block.id").String(); id != "call_time" {
		t.Fatalf("second tool id = %q, want %q", id, "call_time")
	}
	if name := ojson.Get(starts[1].Payload, "content_block.name").String(); name != "get_time" {
		t.Fatalf("second tool name = %q, want %q", name, "get_time")
	}

	var deltas []sseEvent
	for _, e := range events {
		if e.Type == "content_block_delta" && ojson.Get(e.Payload, "delta.type").String() == "input_json_delta" {
			deltas = append(deltas, e)
		}
	}
	if len(deltas) != 2 {
		t.Fatalf("expected two input_json_delta events, got %d (deltas=%+v)", len(deltas), deltas)
	}

	firstJSON := ojson.Get(deltas[0].Payload, "delta.partial_json").String()
	secondJSON := ojson.Get(deltas[1].Payload, "delta.partial_json").String()

	if !ojson.Valid(firstJSON) {
		t.Fatalf("first input_json_delta is not valid JSON: %q", firstJSON)
	}
	if !ojson.Valid(secondJSON) {
		t.Fatalf("second input_json_delta is not valid JSON: %q", secondJSON)
	}

	if gotCity := ojson.Get(firstJSON, "city").String(); gotCity != "Paris" {
		t.Fatalf("first tool args city = %q, want %q", gotCity, "Paris")
	}
	if gotTz := ojson.Get(secondJSON, "tz").String(); gotTz != "UTC" {
		t.Fatalf("second tool args tz = %q, want %q", gotTz, "UTC")
	}

	if got := countByType(events, "content_block_stop"); got != 2 {
		t.Fatalf("expected two content_block_stop events, got %d", got)
	}
	if got := lastStopReason(events); got != "tool_use" {
		t.Fatalf("stop_reason = %q, want %q", got, "tool_use")
	}
}

func TestStreamingUsage_PreservesCacheWriteTokens(t *testing.T) {
	tests := []struct {
		name                 string
		usageJSON            string
		wantInputTokens      int64
		wantOutputTokens     int64
		wantCacheReadTokens  int64
		wantCacheWriteTokens int64
	}{
		{
			name:                 "cache_write_tokens field",
			usageJSON:            `{"prompt_tokens":1000,"completion_tokens":200,"prompt_tokens_details":{"cached_tokens":800,"cache_write_tokens":150}}`,
			wantInputTokens:      50,
			wantOutputTokens:     200,
			wantCacheReadTokens:  800,
			wantCacheWriteTokens: 150,
		},
		{
			name:                 "cache_creation_tokens alias",
			usageJSON:            `{"prompt_tokens":1000,"completion_tokens":200,"prompt_tokens_details":{"cached_tokens":800,"cache_creation_tokens":150}}`,
			wantInputTokens:      50,
			wantOutputTokens:     200,
			wantCacheReadTokens:  800,
			wantCacheWriteTokens: 150,
		},
		{
			name:                 "cached_tokens greater than prompt_tokens clamps input_tokens to zero",
			usageJSON:            `{"prompt_tokens":500,"completion_tokens":100,"prompt_tokens_details":{"cached_tokens":800,"cache_write_tokens":50}}`,
			wantInputTokens:      0,
			wantOutputTokens:     100,
			wantCacheReadTokens:  800,
			wantCacheWriteTokens: 50,
		},
		{
			name:                 "zero cache_write_tokens does not emit cache_creation_input_tokens",
			usageJSON:            `{"prompt_tokens":1000,"completion_tokens":200,"prompt_tokens_details":{"cached_tokens":800,"cache_write_tokens":0}}`,
			wantInputTokens:      200,
			wantOutputTokens:     200,
			wantCacheReadTokens:  800,
			wantCacheWriteTokens: 0,
		},
		{
			name:                 "cache_write_tokens only deducts from input_tokens",
			usageJSON:            `{"prompt_tokens":4022,"completion_tokens":462,"prompt_tokens_details":{"cached_tokens":0,"cache_write_tokens":4019}}`,
			wantInputTokens:      3,
			wantOutputTokens:     462,
			wantCacheReadTokens:  0,
			wantCacheWriteTokens: 4019,
		},
		{
			name:                 "combined cached and cache_write greater than prompt_tokens clamps to zero",
			usageJSON:            `{"prompt_tokens":500,"completion_tokens":100,"prompt_tokens_details":{"cached_tokens":300,"cache_write_tokens":300}}`,
			wantInputTokens:      0,
			wantOutputTokens:     100,
			wantCacheReadTokens:  300,
			wantCacheWriteTokens: 300,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			events := runStream(t, streamReq,
				`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"hello"}}]}`,
				`{"id":"c1","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
				fmt.Sprintf(`{"id":"c1","model":"m","choices":[],"usage":%s}`, tt.usageJSON),
			)

			var deltaEvent *sseEvent
			for _, e := range events {
				if e.Type == "message_delta" {
					deltaEvent = &e
					break
				}
			}
			if deltaEvent == nil {
				t.Fatalf("missing message_delta event")
			}
			if input := ojson.Get(deltaEvent.Payload, "usage.input_tokens").Int(); input != tt.wantInputTokens {
				t.Fatalf("input_tokens = %d, want %d", input, tt.wantInputTokens)
			}
			if output := ojson.Get(deltaEvent.Payload, "usage.output_tokens").Int(); output != tt.wantOutputTokens {
				t.Fatalf("output_tokens = %d, want %d", output, tt.wantOutputTokens)
			}
			if cacheRead := ojson.Get(deltaEvent.Payload, "usage.cache_read_input_tokens").Int(); cacheRead != tt.wantCacheReadTokens {
				t.Fatalf("cache_read_input_tokens = %d, want %d", cacheRead, tt.wantCacheReadTokens)
			}
			if tt.wantCacheWriteTokens == 0 {
				if ojson.Get(deltaEvent.Payload, "usage.cache_creation_input_tokens").Exists() {
					t.Fatalf("cache_creation_input_tokens should not be emitted when zero; got %v", ojson.Get(deltaEvent.Payload, "usage.cache_creation_input_tokens").Raw)
				}
			} else if cacheWrite := ojson.Get(deltaEvent.Payload, "usage.cache_creation_input_tokens").Int(); cacheWrite != tt.wantCacheWriteTokens {
				t.Fatalf("cache_creation_input_tokens = %d, want %d", cacheWrite, tt.wantCacheWriteTokens)
			}
		})
	}
}

func TestNonStreamingUsage_PreservesCacheWriteTokens(t *testing.T) {
	tests := []struct {
		name                 string
		usageJSON            string
		wantInputTokens      int64
		wantOutputTokens     int64
		wantCacheReadTokens  int64
		wantCacheWriteTokens int64
	}{
		{
			name:                 "cache_write_tokens field",
			usageJSON:            `{"prompt_tokens":1000,"completion_tokens":200,"prompt_tokens_details":{"cached_tokens":800,"cache_write_tokens":150}}`,
			wantInputTokens:      50,
			wantOutputTokens:     200,
			wantCacheReadTokens:  800,
			wantCacheWriteTokens: 150,
		},
		{
			name:                 "cache_creation_tokens alias",
			usageJSON:            `{"prompt_tokens":1000,"completion_tokens":200,"prompt_tokens_details":{"cached_tokens":800,"cache_creation_tokens":150}}`,
			wantInputTokens:      50,
			wantOutputTokens:     200,
			wantCacheReadTokens:  800,
			wantCacheWriteTokens: 150,
		},
		{
			name:                 "cached_tokens greater than prompt_tokens clamps input_tokens to zero",
			usageJSON:            `{"prompt_tokens":500,"completion_tokens":100,"prompt_tokens_details":{"cached_tokens":800,"cache_write_tokens":50}}`,
			wantInputTokens:      0,
			wantOutputTokens:     100,
			wantCacheReadTokens:  800,
			wantCacheWriteTokens: 50,
		},
		{
			name:                 "zero cache_write_tokens does not emit cache_creation_input_tokens",
			usageJSON:            `{"prompt_tokens":1000,"completion_tokens":200,"prompt_tokens_details":{"cached_tokens":800,"cache_write_tokens":0}}`,
			wantInputTokens:      200,
			wantOutputTokens:     200,
			wantCacheReadTokens:  800,
			wantCacheWriteTokens: 0,
		},
		{
			name:                 "cache_write_tokens only deducts from input_tokens",
			usageJSON:            `{"prompt_tokens":4022,"completion_tokens":462,"prompt_tokens_details":{"cached_tokens":0,"cache_write_tokens":4019}}`,
			wantInputTokens:      3,
			wantOutputTokens:     462,
			wantCacheReadTokens:  0,
			wantCacheWriteTokens: 4019,
		},
		{
			name:                 "combined cached and cache_write greater than prompt_tokens clamps to zero",
			usageJSON:            `{"prompt_tokens":500,"completion_tokens":100,"prompt_tokens_details":{"cached_tokens":300,"cache_write_tokens":300}}`,
			wantInputTokens:      0,
			wantOutputTokens:     100,
			wantCacheReadTokens:  300,
			wantCacheWriteTokens: 300,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rawJSON := []byte(fmt.Sprintf(`{
				"id":"chatcmpl-123",
				"object":"chat.completion",
				"created":1677652288,
				"model":"gpt-5.4",
				"choices":[{"index":0,"message":{"role":"assistant","content":"Hello world"},"finish_reason":"stop"}],
				"usage":%s
			}`, tt.usageJSON))

			ctx := context.Background()
			reqJSON := []byte(`{"model":"claude-3-5-sonnet-20241022","messages":[{"role":"user","content":"Hello"}]}`)

			out := ConvertOpenAIResponseToClaudeNonStream(ctx, "", reqJSON, reqJSON, rawJSON, nil)
			parsed := util.ParseGJSONBytesNoCopy(out)

			usage := parsed.Get("usage")
			if got := usage.Get("input_tokens").Int(); got != tt.wantInputTokens {
				t.Fatalf("input_tokens = %d, want %d", got, tt.wantInputTokens)
			}
			if got := usage.Get("output_tokens").Int(); got != tt.wantOutputTokens {
				t.Fatalf("output_tokens = %d, want %d", got, tt.wantOutputTokens)
			}
			if got := usage.Get("cache_read_input_tokens").Int(); got != tt.wantCacheReadTokens {
				t.Fatalf("cache_read_input_tokens = %d, want %d", got, tt.wantCacheReadTokens)
			}
			if tt.wantCacheWriteTokens == 0 {
				if usage.Get("cache_creation_input_tokens").Exists() {
					t.Fatalf("cache_creation_input_tokens should not be emitted when zero; got %v", usage.Get("cache_creation_input_tokens").Raw)
				}
			} else if got := usage.Get("cache_creation_input_tokens").Int(); got != tt.wantCacheWriteTokens {
				t.Fatalf("cache_creation_input_tokens = %d, want %d", got, tt.wantCacheWriteTokens)
			}
		})
	}
}

func assertSequentialContentBlocks(t *testing.T, events []sseEvent) {
	t.Helper()
	activeBlockIndex := int64(-1)
	for _, e := range events {
		switch e.Type {
		case "content_block_start":
			if activeBlockIndex != -1 {
				t.Fatalf("content_block_start emitted for index %d while block %d is still open (events=%+v)",
					ojson.Get(e.Payload, "index").Int(), activeBlockIndex, events)
			}
			activeBlockIndex = ojson.Get(e.Payload, "index").Int()
		case "content_block_delta":
			idx := ojson.Get(e.Payload, "index").Int()
			if activeBlockIndex == -1 {
				t.Fatalf("content_block_delta emitted for index %d but no block is open (events=%+v)", idx, events)
			}
			if idx != activeBlockIndex {
				t.Fatalf("content_block_delta emitted for index %d but active block is %d (events=%+v)", idx, activeBlockIndex, events)
			}
		case "content_block_stop":
			idx := ojson.Get(e.Payload, "index").Int()
			if activeBlockIndex == -1 {
				t.Fatalf("content_block_stop emitted for index %d but no block is open (events=%+v)", idx, events)
			}
			if idx != activeBlockIndex {
				t.Fatalf("content_block_stop emitted for index %d but active block is %d (events=%+v)", idx, activeBlockIndex, events)
			}
			activeBlockIndex = -1
		}
	}
	if activeBlockIndex != -1 {
		t.Fatalf("stream ended with unclosed block %d (events=%+v)", activeBlockIndex, events)
	}
}

func TestStreaming_InterleavedContentAndToolUse_StrictSequentialBlocks(t *testing.T) {
	events := runStream(t, streamReq,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"Bash","arguments":"{\"command\":"}}]},"finish_reason":null}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"content":"\n"},"finish_reason":null}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"ls\"}"}}]},"finish_reason":null}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
	)

	assertSequentialContentBlocks(t, events)

	// Ensure tool call arguments were preserved and complete
	var toolDeltas []sseEvent
	for _, e := range events {
		if e.Type == "content_block_delta" && ojson.Get(e.Payload, "delta.type").String() == "input_json_delta" {
			toolDeltas = append(toolDeltas, e)
		}
	}
	if len(toolDeltas) != 1 {
		t.Fatalf("expected 1 tool input_json_delta, got %d", len(toolDeltas))
	}
	partialJSON := ojson.Get(toolDeltas[0].Payload, "delta.partial_json").String()
	if gotCmd := ojson.Get(partialJSON, "command").String(); gotCmd != "ls" {
		t.Fatalf("expected command 'ls', got %q", gotCmd)
	}
}

func TestStreaming_ParallelToolCalls_StrictSequentialBlocks(t *testing.T) {
	events := runStream(t, streamReq,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[
			{"index":0,"id":"call_1","type":"function","function":{"name":"Bash","arguments":"{\"command\":\"ls\"}"}},
			{"index":1,"id":"call_2","type":"function","function":{"name":"Read","arguments":"{\"path\":\"/tmp\"}"}}
		]},"finish_reason":"tool_calls"}]}`,
	)

	assertSequentialContentBlocks(t, events)

	starts := toolUseStarts(events)
	if len(starts) != 2 {
		t.Fatalf("expected 2 tool_use starts, got %d", len(starts))
	}
	if id := ojson.Get(starts[0].Payload, "content_block.id").String(); id != "call_1" {
		t.Fatalf("first tool id = %q, want %q", id, "call_1")
	}
	if name := ojson.Get(starts[0].Payload, "content_block.name").String(); name != "Bash" {
		t.Fatalf("first tool name = %q, want %q", name, "Bash")
	}
	if id := ojson.Get(starts[1].Payload, "content_block.id").String(); id != "call_2" {
		t.Fatalf("second tool id = %q, want %q", id, "call_2")
	}
	if name := ojson.Get(starts[1].Payload, "content_block.name").String(); name != "Read" {
		t.Fatalf("second tool name = %q, want %q", name, "Read")
	}

	var toolDeltas []sseEvent
	for _, e := range events {
		if e.Type == "content_block_delta" && ojson.Get(e.Payload, "delta.type").String() == "input_json_delta" {
			toolDeltas = append(toolDeltas, e)
		}
	}
	if len(toolDeltas) != 2 {
		t.Fatalf("expected 2 tool input_json_delta, got %d", len(toolDeltas))
	}
	if cmd := ojson.Get(ojson.Get(toolDeltas[0].Payload, "delta.partial_json").String(), "command").String(); cmd != "ls" {
		t.Fatalf("first tool cmd = %q, want 'ls'", cmd)
	}
	if path := ojson.Get(ojson.Get(toolDeltas[1].Payload, "delta.partial_json").String(), "path").String(); path != "/tmp" {
		t.Fatalf("second tool path = %q, want '/tmp'", path)
	}
}

func TestStreaming_InterleavedTextAndThinkingPreservesOrder(t *testing.T) {
	events := runStream(t, streamReq,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"Bash","arguments":"{\"command\":"}}]},"finish_reason":null}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"content":"Note A: "},"finish_reason":null}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"content":"running check"},"finish_reason":null}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"reasoning_content":"Thinking about safety"},"finish_reason":null}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"content":"Note B: done"},"finish_reason":null}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"pwd\"}"}}]},"finish_reason":null}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
	)

	assertSequentialContentBlocks(t, events)

	// Block sequence should be:
	// 0: tool_use (Bash, command: "pwd")
	// 1: text ("Note A: running check")
	// 2: thinking ("Thinking about safety")
	// 3: text ("Note B: done")
	var blockStarts []string
	for _, e := range events {
		if e.Type == "content_block_start" {
			blockStarts = append(blockStarts, ojson.Get(e.Payload, "content_block.type").String())
		}
	}
	expectedStarts := []string{"tool_use", "text", "thinking", "text"}
	if len(blockStarts) != len(expectedStarts) {
		t.Fatalf("expected block starts %v, got %v", expectedStarts, blockStarts)
	}
	for i, want := range expectedStarts {
		if blockStarts[i] != want {
			t.Fatalf("block %d type = %q, want %q", i, blockStarts[i], want)
		}
	}

	// Verify text and thinking contents
	var textDeltas []string
	var thinkingDeltas []string
	var toolDelta string
	for _, e := range events {
		if e.Type == "content_block_delta" {
			dt := ojson.Get(e.Payload, "delta.type").String()
			switch dt {
			case "text_delta":
				textDeltas = append(textDeltas, ojson.Get(e.Payload, "delta.text").String())
			case "thinking_delta":
				thinkingDeltas = append(thinkingDeltas, ojson.Get(e.Payload, "delta.thinking").String())
			case "input_json_delta":
				toolDelta = ojson.Get(e.Payload, "delta.partial_json").String()
			}
		}
	}

	if gotCmd := ojson.Get(toolDelta, "command").String(); gotCmd != "pwd" {
		t.Fatalf("tool command = %q, want 'pwd'", gotCmd)
	}
	if len(textDeltas) != 2 || textDeltas[0] != "Note A: running check" || textDeltas[1] != "Note B: done" {
		t.Fatalf("unexpected text deltas: %v", textDeltas)
	}
	if len(thinkingDeltas) != 1 || thinkingDeltas[0] != "Thinking about safety" {
		t.Fatalf("unexpected thinking deltas: %v", thinkingDeltas)
	}
}

func TestStreamingTool_FinishReasonLengthEmitsMaxTokensStopReason(t *testing.T) {
	events := runStream(t, streamReq,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"write_file","arguments":"{\"path\":\"/tmp/test.txt\",\"content\":\"hello"}}]},"finish_reason":null}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"length"}],"usage":{"prompt_tokens":10,"completion_tokens":400}}`,
	)

	if got := lastStopReason(events); got != "max_tokens" {
		t.Fatalf("stop_reason = %q, want %q", got, "max_tokens")
	}
}

func TestStreamingTool_TruncatedArgumentsWithoutFinishReasonEmitsMaxTokens(t *testing.T) {
	events := runStream(t, streamReq,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"write_file","arguments":"{\"path\":\"/tmp/test.txt\",\"content\":\"hello"}}]},"finish_reason":null}]}`,
	)

	if got := lastStopReason(events); got != "max_tokens" {
		t.Fatalf("stop_reason = %q, want %q", got, "max_tokens")
	}
}

func TestStreamingTool_ValidArgumentsWithStopReasonEmitsToolUse(t *testing.T) {
	events := runStream(t, streamReq,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"write_file","arguments":"{\"path\":\"/tmp/test.txt\"}"}}]},"finish_reason":null}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":20}}`,
	)

	if got := lastStopReason(events); got != "tool_use" {
		t.Fatalf("stop_reason = %q, want %q", got, "tool_use")
	}
}

func TestStreamingTool_TruncatedArgumentsWithStopReasonEmitsMaxTokens(t *testing.T) {
	events := runStream(t, streamReq,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"write_file","arguments":"{\"path\":\"/tmp/test.txt\""}}]},"finish_reason":null}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":20}}`,
	)

	if got := lastStopReason(events); got != "max_tokens" {
		t.Fatalf("stop_reason = %q, want %q", got, "max_tokens")
	}
}

func TestStreamingTool_EmptyArgumentsWithToolCallsEmitsToolUse(t *testing.T) {
	events := runStream(t, streamReq,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"get_time","arguments":""}}]},"finish_reason":null}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":10}}`,
	)

	if got := lastStopReason(events); got != "tool_use" {
		t.Fatalf("stop_reason = %q, want %q", got, "tool_use")
	}
}

func TestStreamingTool_WhitespaceOnlyArgumentsWithoutFinishReasonEmitsMaxTokens(t *testing.T) {
	events := runStream(t, streamReq,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"write_file","arguments":" \n\t"}}]},"finish_reason":null}]}`,
	)

	if got := lastStopReason(events); got != "max_tokens" {
		t.Fatalf("stop_reason = %q, want %q", got, "max_tokens")
	}
}

func TestStreamingTool_ContentFilterWithToolCallEmitsEndTurn(t *testing.T) {
	events := runStream(t, streamReq,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"write_file","arguments":"{\"path\":\"/tmp/test.txt\"}"}}]},"finish_reason":null}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"content_filter"}],"usage":{"prompt_tokens":10,"completion_tokens":20}}`,
	)

	if got := lastStopReason(events); got != "end_turn" {
		t.Fatalf("stop_reason = %q, want %q", got, "end_turn")
	}
}

func TestStreamingTool_ParallelCallsOneTruncatedEmitsMaxTokens(t *testing.T) {
	events := runStream(t, streamReq,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"write_file","arguments":"{\"path\":\"/tmp/a\"}"}},{"index":1,"id":"call_2","type":"function","function":{"name":"write_file","arguments":"{\"path\":\"/tmp/b"}}]},"finish_reason":null}]}`,
	)

	if got := lastStopReason(events); got != "max_tokens" {
		t.Fatalf("stop_reason = %q, want %q", got, "max_tokens")
	}
}

func TestStreamingTool_MultiChunkTruncatedWithTrailingUsageEmitsMaxTokens(t *testing.T) {
	events := runStream(t, streamReq,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"write_file","arguments":"{\"path\":\"/tmp/a\","}}]},"finish_reason":null}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"function":{"arguments":"\"content\":\"incompl"}}]},"finish_reason":null}]}`,
		`{"id":"c1","model":"m","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":400}}`,
	)

	if got := lastStopReason(events); got != "max_tokens" {
		t.Fatalf("stop_reason = %q, want %q", got, "max_tokens")
	}
}

func TestStreaming_ReasoningFieldEmitsThinkingDelta(t *testing.T) {
	events := runStream(t, streamReq,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"reasoning":"I am thinking","reasoning_details":[{"type":"reasoning.text","text":"I am thinking"}]},"finish_reason":null}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"content":"Hello"},"finish_reason":null}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
	)

	var thinkingDeltas []string
	for _, e := range events {
		if e.Type == "content_block_delta" && ojson.Get(e.Payload, "delta.type").String() == "thinking_delta" {
			thinkingDeltas = append(thinkingDeltas, ojson.Get(e.Payload, "delta.thinking").String())
		}
	}
	if len(thinkingDeltas) != 1 || thinkingDeltas[0] != "I am thinking" {
		t.Fatalf("expected 1 thinking delta 'I am thinking', got %v", thinkingDeltas)
	}
}

func TestStreaming_ReasoningContentStillPreferred(t *testing.T) {
	events := runStream(t, streamReq,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"reasoning_content":"primary reasoning","reasoning":"fallback reasoning"},"finish_reason":null}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
	)

	var thinkingDeltas []string
	for _, e := range events {
		if e.Type == "content_block_delta" && ojson.Get(e.Payload, "delta.type").String() == "thinking_delta" {
			thinkingDeltas = append(thinkingDeltas, ojson.Get(e.Payload, "delta.thinking").String())
		}
	}
	if len(thinkingDeltas) != 1 || thinkingDeltas[0] != "primary reasoning" {
		t.Fatalf("expected reasoning_content to take precedence, got %v", thinkingDeltas)
	}
}

func TestStreaming_ReasoningDetailsOnlyEmitsThinkingDelta(t *testing.T) {
	events := runStream(t, streamReq,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"reasoning_details":[{"type":"reasoning.text","text":"Only details thinking"}]},"finish_reason":null}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"content":"Answer"},"finish_reason":null}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
	)

	var thinkingDeltas []string
	for _, e := range events {
		if e.Type == "content_block_delta" && ojson.Get(e.Payload, "delta.type").String() == "thinking_delta" {
			thinkingDeltas = append(thinkingDeltas, ojson.Get(e.Payload, "delta.thinking").String())
		}
	}
	if len(thinkingDeltas) != 1 || thinkingDeltas[0] != "Only details thinking" {
		t.Fatalf("expected 1 thinking delta 'Only details thinking', got %v", thinkingDeltas)
	}
}

func TestStreaming_EmptyReasoningContentFallsBackToReasoning(t *testing.T) {
	events := runStream(t, streamReq,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"reasoning_content":"","reasoning":"fallback from empty"},"finish_reason":null}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"reasoning_content":null,"reasoning":"fallback from null"},"finish_reason":null}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
	)

	var thinkingDeltas []string
	for _, e := range events {
		if e.Type == "content_block_delta" && ojson.Get(e.Payload, "delta.type").String() == "thinking_delta" {
			thinkingDeltas = append(thinkingDeltas, ojson.Get(e.Payload, "delta.thinking").String())
		}
	}
	if len(thinkingDeltas) != 2 || thinkingDeltas[0] != "fallback from empty" || thinkingDeltas[1] != "fallback from null" {
		t.Fatalf("expected 2 thinking deltas from fallback, got %v", thinkingDeltas)
	}
}

func TestNonStream_ReasoningFieldEmitsThinkingBlock(t *testing.T) {
	rawJSON := []byte(`{"id":"chatcmpl-1","object":"chat.completion","model":"deepseek","choices":[{"index":0,"message":{"role":"assistant","content":"Done","reasoning":"Thought process"},"finish_reason":"stop"}]}`)

	// Test ConvertOpenAIResponseToClaudeNonStream
	out := ConvertOpenAIResponseToClaudeNonStream(context.Background(), "", nil, nil, rawJSON, nil)
	content := ojson.GetBytesNoCopy(out, "content").Array()
	var thinkingTexts []string
	for _, block := range content {
		if block.Get("type").String() == "thinking" {
			thinkingTexts = append(thinkingTexts, block.Get("thinking").String())
		}
	}
	if len(thinkingTexts) != 1 || thinkingTexts[0] != "Thought process" {
		t.Fatalf("expected non-stream content to contain thinking block 'Thought process', got %v (output: %s)", thinkingTexts, string(out))
	}

	// Test convertOpenAINonStreamingToAnthropic (via ConvertOpenAIResponseToClaude with non-stream payload)
	var paramAny any
	emitted := ConvertOpenAIResponseToClaude(context.Background(), "", []byte(`{"stream":false}`), nil, append([]byte("data: "), rawJSON...), &paramAny)
	if len(emitted) == 0 {
		t.Fatalf("expected non-empty emitted for non-chunk json")
	}
	thinkingTexts = nil
	for _, block := range ojson.GetBytesNoCopy(emitted[0], "content").Array() {
		if block.Get("type").String() == "thinking" {
			thinkingTexts = append(thinkingTexts, block.Get("thinking").String())
		}
	}
	if len(thinkingTexts) != 1 || thinkingTexts[0] != "Thought process" {
		t.Fatalf("expected convertOpenAINonStreamingToAnthropic to contain thinking block, got %v", thinkingTexts)
	}
}

func TestExtractOpenAIUsage(t *testing.T) {
	tests := []struct {
		name                 string
		rawUsage             string
		wantInputTokens      int64
		wantOutputTokens     int64
		wantCachedTokens     int64
		wantCacheWriteTokens int64
	}{
		{
			name:                 "nil / absent usage",
			rawUsage:             "",
			wantInputTokens:      0,
			wantOutputTokens:     0,
			wantCachedTokens:     0,
			wantCacheWriteTokens: 0,
		},
		{
			name:                 "null usage",
			rawUsage:             "null",
			wantInputTokens:      0,
			wantOutputTokens:     0,
			wantCachedTokens:     0,
			wantCacheWriteTokens: 0,
		},
		{
			name:                 "only prompt and completion tokens without cache details",
			rawUsage:             `{"prompt_tokens":100,"completion_tokens":50}`,
			wantInputTokens:      100,
			wantOutputTokens:     50,
			wantCachedTokens:     0,
			wantCacheWriteTokens: 0,
		},
		{
			name:                 "deducts cache_read_tokens only",
			rawUsage:             `{"prompt_tokens":100,"completion_tokens":50,"prompt_tokens_details":{"cached_tokens":30}}`,
			wantInputTokens:      70,
			wantOutputTokens:     50,
			wantCachedTokens:     30,
			wantCacheWriteTokens: 0,
		},
		{
			name:                 "deducts cache_write_tokens only (issue 5956)",
			rawUsage:             `{"prompt_tokens":4022,"completion_tokens":462,"prompt_tokens_details":{"cache_write_tokens":4019}}`,
			wantInputTokens:      3,
			wantOutputTokens:     462,
			wantCachedTokens:     0,
			wantCacheWriteTokens: 4019,
		},
		{
			name:                 "deducts cache_creation_tokens alias only",
			rawUsage:             `{"prompt_tokens":4022,"completion_tokens":462,"prompt_tokens_details":{"cache_creation_tokens":4019}}`,
			wantInputTokens:      3,
			wantOutputTokens:     462,
			wantCachedTokens:     0,
			wantCacheWriteTokens: 4019,
		},
		{
			name:                 "deducts both cached_tokens and cache_write_tokens",
			rawUsage:             `{"prompt_tokens":1000,"completion_tokens":200,"prompt_tokens_details":{"cached_tokens":800,"cache_write_tokens":150}}`,
			wantInputTokens:      50,
			wantOutputTokens:     200,
			wantCachedTokens:     800,
			wantCacheWriteTokens: 150,
		},
		{
			name:                 "clamps input_tokens to zero when cache exceeds prompt",
			rawUsage:             `{"prompt_tokens":500,"completion_tokens":100,"prompt_tokens_details":{"cached_tokens":300,"cache_write_tokens":300}}`,
			wantInputTokens:      0,
			wantOutputTokens:     100,
			wantCachedTokens:     300,
			wantCacheWriteTokens: 300,
		},
		{
			name:                 "handles negative cache numbers safely without corrupting input",
			rawUsage:             `{"prompt_tokens":100,"completion_tokens":50,"prompt_tokens_details":{"cached_tokens":-10,"cache_write_tokens":-5}}`,
			wantInputTokens:      100,
			wantOutputTokens:     50,
			wantCachedTokens:     -10,
			wantCacheWriteTokens: 0,
		},
		{
			name:                 "clamps raw negative prompt_tokens to zero",
			rawUsage:             `{"prompt_tokens":-10,"completion_tokens":50}`,
			wantInputTokens:      0,
			wantOutputTokens:     50,
			wantCachedTokens:     0,
			wantCacheWriteTokens: 0,
		},
		{
			name:                 "negative cache_write_tokens falls back to cache_creation_tokens alias",
			rawUsage:             `{"prompt_tokens":100,"completion_tokens":50,"prompt_tokens_details":{"cache_write_tokens":-1,"cache_creation_tokens":40}}`,
			wantInputTokens:      60,
			wantOutputTokens:     50,
			wantCachedTokens:     0,
			wantCacheWriteTokens: 40,
		},
		{
			name:                 "prevents int64 overflow when cached_tokens and cache_write_tokens are huge",
			rawUsage:             `{"prompt_tokens":100,"completion_tokens":50,"prompt_tokens_details":{"cached_tokens":9223372036854775800,"cache_write_tokens":100}}`,
			wantInputTokens:      0,
			wantOutputTokens:     50,
			wantCachedTokens:     9223372036854775800,
			wantCacheWriteTokens: 100,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			usage := ojson.Parse(tt.rawUsage)
			input, output, cached, cacheWrite := extractOpenAIUsage(usage)
			if input != tt.wantInputTokens {
				t.Fatalf("input_tokens = %d, want %d", input, tt.wantInputTokens)
			}
			if output != tt.wantOutputTokens {
				t.Fatalf("output_tokens = %d, want %d", output, tt.wantOutputTokens)
			}
			if cached != tt.wantCachedTokens {
				t.Fatalf("cached_tokens = %d, want %d", cached, tt.wantCachedTokens)
			}
			if cacheWrite != tt.wantCacheWriteTokens {
				t.Fatalf("cache_write_tokens = %d, want %d", cacheWrite, tt.wantCacheWriteTokens)
			}
		})
	}
}

const streamFlagTestChunk = `data: {"id":"chatcmpl_1","model":"test-model","created":1,"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":null}]}`

func TestConvertOpenAIResponseToClaude_StreamFlagResolvedOncePerStream(t *testing.T) {
	var param any
	first := ConvertOpenAIResponseToClaude(context.Background(), "test-model", []byte(`{"model":"m","stream":true}`), nil, []byte(streamFlagTestChunk), &param)
	if !bytes.Contains(bytes.Join(first, nil), []byte("content_block_delta")) {
		t.Fatalf("expected streaming events on first chunk, got %q", bytes.Join(first, nil))
	}

	// An empty original request on subsequent chunks would parse as non-streaming if re-read.
	second := ConvertOpenAIResponseToClaude(context.Background(), "test-model", nil, nil, []byte(streamFlagTestChunk), &param)
	if !bytes.Contains(bytes.Join(second, nil), []byte("content_block_delta")) {
		t.Fatalf("expected cached stream flag to be reused on subsequent chunks, got %q", bytes.Join(second, nil))
	}
}

func TestConvertOpenAIResponseToClaude_ToolNameMapResolvedOnceWhenNoTools(t *testing.T) {
	var param any
	first := ConvertOpenAIResponseToClaude(context.Background(), "test-model", []byte(`{"model":"m","stream":true}`), nil, []byte(streamFlagTestChunk), &param)
	if !bytes.Contains(bytes.Join(first, nil), []byte("content_block_delta")) {
		t.Fatalf("expected streaming events on first chunk, got %q", bytes.Join(first, nil))
	}

	// Even when the first chunk resolved ToolNameMap to nil (no tools in request),
	// later chunks must not re-parse originalRequestRawJSON to rebuild ToolNameMap.
	toolChunk := `data: {"id":"chatcmpl_1","model":"test-model","created":1,"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"bash","arguments":"{}"}}]},"finish_reason":null}]}`
	laterReqWithTools := []byte(`{"model":"m","stream":true,"tools":[{"name":"Bash"}]}`)
	second := ConvertOpenAIResponseToClaude(context.Background(), "test-model", laterReqWithTools, nil, []byte(toolChunk), &param)
	joined := bytes.Join(second, nil)
	if !bytes.Contains(joined, []byte(`"name":"bash"`)) {
		t.Fatalf("expected cached nil ToolNameMap to be reused without re-parsing originalRequestRawJSON, got %q", joined)
	}
}

func TestConvertOpenAIResponseToClaude_NonStreamingRequestStaysNonStreaming(t *testing.T) {
	for _, original := range []string{`{"model":"m"}`, `{"model":"m","stream":false}`} {
		var param any
		out := ConvertOpenAIResponseToClaude(context.Background(), "test-model", []byte(original), nil, []byte(streamFlagTestChunk), &param)
		joined := bytes.Join(out, nil)
		if len(out) != 1 || ojson.GetBytesNoCopy(joined, "type").String() != "message" {
			t.Fatalf("request %s expected a single non-streaming message payload, got %q", original, joined)
		}
		if bytes.Contains(joined, []byte("content_block_delta")) {
			t.Fatalf("request %s must not produce streaming events, got %q", original, joined)
		}

		// Subsequent call with stream:true must still use the cached non-streaming decision.
		second := ConvertOpenAIResponseToClaude(context.Background(), "test-model", []byte(`{"model":"m","stream":true}`), nil, []byte(streamFlagTestChunk), &param)
		secondJoined := bytes.Join(second, nil)
		if len(second) != 1 || ojson.GetBytesNoCopy(secondJoined, "type").String() != "message" || bytes.Contains(secondJoined, []byte("content_block_delta")) {
			t.Fatalf("request %s expected cached non-streaming flag on second call, got %q", original, secondJoined)
		}
	}
}

func BenchmarkConvertOpenAIResponseToClaude_LargeOriginalRequest(b *testing.B) {
	var sb strings.Builder
	sb.WriteString(`{"model":"m","tools":[`)
	for i := 0; i < 60; i++ {
		if i > 0 {
			sb.WriteByte(',')
		}
		fmt.Fprintf(&sb, `{"name":"tool_%d","description":%q,"input_schema":{"type":"object","properties":{"a":{"type":"string"}}}}`, i, strings.Repeat("x", 5000))
	}
	sb.WriteString(`],"stream":true}`)
	original := []byte(sb.String())
	chunk := []byte(streamFlagTestChunk)

	var param any
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ConvertOpenAIResponseToClaude(context.Background(), "test-model", original, nil, chunk, &param)
	}
}

func TestNonStreamingTool_StopReasonWithFinishReason(t *testing.T) {
	tests := []struct {
		name         string
		payload      string
		wantStopType string
	}{
		{
			name:         "tool_calls with finish_reason stop maps to tool_use",
			payload:      `{"id":"c1","model":"gemini-3.5-flash","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Paris\"}"}}]}}]}`,
			wantStopType: "tool_use",
		},
		{
			name:         "tool_calls with finish_reason null maps to tool_use",
			payload:      `{"id":"c1","model":"gemini-3.5-flash","choices":[{"index":0,"finish_reason":null,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Paris\"}"}}]}}]}`,
			wantStopType: "tool_use",
		},
		{
			name:         "tool_calls with omitted finish_reason maps to tool_use",
			payload:      `{"id":"c1","model":"gemini-3.5-flash","choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Paris\"}"}}]}}]}`,
			wantStopType: "tool_use",
		},
		{
			name:         "tool_calls with finish_reason length stays max_tokens",
			payload:      `{"id":"c1","model":"gemini-3.5-flash","choices":[{"index":0,"finish_reason":"length","message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Paris\"}"}}]}}]}`,
			wantStopType: "max_tokens",
		},
		{
			name:         "tool_calls with finish_reason content_filter stays end_turn",
			payload:      `{"id":"c1","model":"gemini-3.5-flash","choices":[{"index":0,"finish_reason":"content_filter","message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Paris\"}"}}]}}]}`,
			wantStopType: "end_turn",
		},
		{
			name:         "empty tool_calls array with finish_reason stop stays end_turn",
			payload:      `{"id":"c1","model":"gemini-3.5-flash","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"Done","tool_calls":[]}}]}`,
			wantStopType: "end_turn",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := ConvertOpenAIResponseToClaudeNonStream(context.Background(), "", nil, nil, []byte(tt.payload), nil)
			if got := ojson.GetBytesNoCopy(out, "stop_reason").String(); got != tt.wantStopType {
				t.Fatalf("ConvertOpenAIResponseToClaudeNonStream stop_reason = %q, want %q (out=%s)", got, tt.wantStopType, string(out))
			}

			var paramAny any
			emitted := ConvertOpenAIResponseToClaude(context.Background(), "", []byte(`{"stream":false}`), nil, []byte("data: "+tt.payload), &paramAny)
			if len(emitted) != 1 {
				t.Fatalf("expected 1 non-streaming chunk, got %d", len(emitted))
			}
			if got := ojson.GetBytesNoCopy(emitted[0], "stop_reason").String(); got != tt.wantStopType {
				t.Fatalf("convertOpenAINonStreamingToAnthropic stop_reason = %q, want %q (out=%s)", got, tt.wantStopType, string(emitted[0]))
			}
		})
	}
}

func TestStreamingTool_OmittedToolCallIndexSeparateChunksPreservesParallelCalls(t *testing.T) {
	events := runStream(t, streamReq,
		`{"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"id":"call_paris","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Paris\"}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"id":"call_tokyo","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Tokyo\"}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":"stop"}]}`,
	)

	assertSequentialContentBlocks(t, events)

	starts := toolUseStarts(events)
	if len(starts) != 2 {
		t.Fatalf("expected two tool_use starts, got %d (starts=%+v)", len(starts), starts)
	}
	if id := ojson.Get(starts[0].Payload, "content_block.id").String(); id != "call_paris" {
		t.Fatalf("first tool id = %q, want %q", id, "call_paris")
	}
	if name := ojson.Get(starts[0].Payload, "content_block.name").String(); name != "get_weather" {
		t.Fatalf("first tool name = %q, want %q", name, "get_weather")
	}
	if id := ojson.Get(starts[1].Payload, "content_block.id").String(); id != "call_tokyo" {
		t.Fatalf("second tool id = %q, want %q", id, "call_tokyo")
	}
	if name := ojson.Get(starts[1].Payload, "content_block.name").String(); name != "get_weather" {
		t.Fatalf("second tool name = %q, want %q", name, "get_weather")
	}

	var deltas []sseEvent
	for _, e := range events {
		if e.Type == "content_block_delta" && ojson.Get(e.Payload, "delta.type").String() == "input_json_delta" {
			deltas = append(deltas, e)
		}
	}
	if len(deltas) != 2 {
		t.Fatalf("expected two input_json_delta events, got %d (deltas=%+v)", len(deltas), deltas)
	}

	firstJSON := ojson.Get(deltas[0].Payload, "delta.partial_json").String()
	secondJSON := ojson.Get(deltas[1].Payload, "delta.partial_json").String()
	if gotCity := ojson.Get(firstJSON, "city").String(); gotCity != "Paris" {
		t.Fatalf("first tool args city = %q, want %q (json=%q)", gotCity, "Paris", firstJSON)
	}
	if gotCity := ojson.Get(secondJSON, "city").String(); gotCity != "Tokyo" {
		t.Fatalf("second tool args city = %q, want %q (json=%q)", gotCity, "Tokyo", secondJSON)
	}

	if got := countByType(events, "content_block_stop"); got != 2 {
		t.Fatalf("expected two content_block_stop events, got %d", got)
	}
	if got := lastStopReason(events); got != "tool_use" {
		t.Fatalf("stop_reason = %q, want %q", got, "tool_use")
	}
}

func TestStreamingTool_OmittedToolCallIndexSeparateChunksWithFragmentedArgs(t *testing.T) {
	events := runStream(t, streamReq,
		`{"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"id":"call_paris","type":"function","function":{"name":"get_weather","arguments":"{\"city\":"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"function":{"arguments":"\"Paris\"}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"id":"call_tokyo","type":"function","function":{"name":"get_weather","arguments":"{\"city\":"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"function":{"arguments":"\"Tokyo\"}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
	)

	assertSequentialContentBlocks(t, events)

	starts := toolUseStarts(events)
	if len(starts) != 2 {
		t.Fatalf("expected two tool_use starts, got %d (starts=%+v)", len(starts), starts)
	}
	if id := ojson.Get(starts[0].Payload, "content_block.id").String(); id != "call_paris" {
		t.Fatalf("first tool id = %q, want %q", id, "call_paris")
	}
	if id := ojson.Get(starts[1].Payload, "content_block.id").String(); id != "call_tokyo" {
		t.Fatalf("second tool id = %q, want %q", id, "call_tokyo")
	}

	var deltas []sseEvent
	for _, e := range events {
		if e.Type == "content_block_delta" && ojson.Get(e.Payload, "delta.type").String() == "input_json_delta" {
			deltas = append(deltas, e)
		}
	}
	if len(deltas) != 2 {
		t.Fatalf("expected two input_json_delta events, got %d (deltas=%+v)", len(deltas), deltas)
	}
	if gotCity := ojson.Get(ojson.Get(deltas[0].Payload, "delta.partial_json").String(), "city").String(); gotCity != "Paris" {
		t.Fatalf("first tool args city = %q, want %q", gotCity, "Paris")
	}
	if gotCity := ojson.Get(ojson.Get(deltas[1].Payload, "delta.partial_json").String(), "city").String(); gotCity != "Tokyo" {
		t.Fatalf("second tool args city = %q, want %q", gotCity, "Tokyo")
	}
	if got := lastStopReason(events); got != "tool_use" {
		t.Fatalf("stop_reason = %q, want %q", got, "tool_use")
	}
}

func TestStreaming_DeltaContentTypedPartsArrayEmitsThinkingAndTextBlocks(t *testing.T) {
	events := runStream(t, streamReq,
		`{"choices":[{"index":0,"delta":{"index":0,"content":[{"type":"thinking","thinking":[{"type":"text","text":"The"}],"closed":true}]},"finish_reason":null}]}`,
		`{"choices":[{"index":0,"delta":{"index":0,"content":[{"type":"thinking","thinking":[{"type":"text","text":" done."}],"closed":true},{"type":"text","text":"hello"}]},"finish_reason":null}]}`,
		`{"choices":[{"index":0,"delta":{"index":0,"content":""},"finish_reason":"stop"}],"usage":{"prompt_tokens":19,"total_tokens":57,"completion_tokens":38,"completion_tokens_details":{"reasoning_tokens":35}}}`,
	)

	assertSequentialContentBlocks(t, events)

	var blockStarts []string
	var thinkingDeltas []string
	var textDeltas []string
	for _, e := range events {
		switch e.Type {
		case "content_block_start":
			blockStarts = append(blockStarts, ojson.Get(e.Payload, "content_block.type").String())
		case "content_block_delta":
			switch ojson.Get(e.Payload, "delta.type").String() {
			case "thinking_delta":
				thinkingDeltas = append(thinkingDeltas, ojson.Get(e.Payload, "delta.thinking").String())
			case "text_delta":
				textDeltas = append(textDeltas, ojson.Get(e.Payload, "delta.text").String())
			}
		}
	}

	if len(blockStarts) != 2 || blockStarts[0] != "thinking" || blockStarts[1] != "text" {
		t.Fatalf("expected block starts [thinking, text], got %v (events=%+v)", blockStarts, events)
	}
	if len(thinkingDeltas) != 2 || thinkingDeltas[0] != "The" || thinkingDeltas[1] != " done." {
		t.Fatalf("expected thinking deltas [The,  done.], got %v", thinkingDeltas)
	}
	if len(textDeltas) != 1 || textDeltas[0] != "hello" {
		t.Fatalf("expected text deltas [hello], got %v", textDeltas)
	}
}

func TestStreaming_DeltaContentTypedPartsArrayPlainThinkingAndUnknownPassthrough(t *testing.T) {
	events := runStream(t, streamReq,
		`{"choices":[{"index":0,"delta":{"content":[]},"finish_reason":null}]}`,
		`{"choices":[{"index":0,"delta":{"content":[{"type":"thinking","thinking":"step 1"},{"type":"reasoning","text":" step 2"},{"type":"text","text":"answer: "},{"type":"custom_part","payload":"raw"}]},"finish_reason":null}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
	)

	assertSequentialContentBlocks(t, events)

	var thinkingDeltas []string
	var textDeltas []string
	for _, e := range events {
		if e.Type == "content_block_delta" {
			switch ojson.Get(e.Payload, "delta.type").String() {
			case "thinking_delta":
				thinkingDeltas = append(thinkingDeltas, ojson.Get(e.Payload, "delta.thinking").String())
			case "text_delta":
				textDeltas = append(textDeltas, ojson.Get(e.Payload, "delta.text").String())
			}
		}
	}

	if got := strings.Join(thinkingDeltas, ""); got != "step 1 step 2" {
		t.Fatalf("thinking text = %q, want %q (deltas=%v)", got, "step 1 step 2", thinkingDeltas)
	}
	if len(textDeltas) != 2 || textDeltas[0] != "answer: " || textDeltas[1] != `{"type":"custom_part","payload":"raw"}` {
		t.Fatalf("unexpected text deltas: %v", textDeltas)
	}
}

func TestNonStream_ContentPartsArrayThinkingAndBlockOrder(t *testing.T) {
	contentPartsResp := []byte(`{"id":"chatcmpl-1","object":"chat.completion","model":"zai-glm-5-3","choices":[{"index":0,"message":{"role":"assistant","content":[{"type":"thinking","thinking":[{"type":"text","text":"First "},{"type":"text","text":"thought."}],"closed":true},{"type":"text","text":"hello"}]},"finish_reason":"stop"}]}`)

	out := ConvertOpenAIResponseToClaudeNonStream(context.Background(), "", nil, nil, contentPartsResp, nil)
	blocks := ojson.GetBytesNoCopy(out, "content").Array()
	if len(blocks) != 2 {
		t.Fatalf("ConvertOpenAIResponseToClaudeNonStream expected 2 blocks, got %d (out=%s)", len(blocks), string(out))
	}
	if blocks[0].Get("type").String() != "thinking" || blocks[0].Get("thinking").String() != "First thought." {
		t.Fatalf("block[0] = %s, want thinking 'First thought.'", blocks[0].Raw)
	}
	if blocks[1].Get("type").String() != "text" || blocks[1].Get("text").String() != "hello" {
		t.Fatalf("block[1] = %s, want text 'hello'", blocks[1].Raw)
	}

	var paramAny any
	emitted := ConvertOpenAIResponseToClaude(context.Background(), "", []byte(`{"stream":false}`), nil, append([]byte("data: "), contentPartsResp...), &paramAny)
	if len(emitted) != 1 {
		t.Fatalf("expected 1 non-stream response from ConvertOpenAIResponseToClaude, got %d", len(emitted))
	}
	emittedBlocks := ojson.GetBytesNoCopy(emitted[0], "content").Array()
	if len(emittedBlocks) != 2 || emittedBlocks[0].Get("type").String() != "thinking" || emittedBlocks[0].Get("thinking").String() != "First thought." || emittedBlocks[1].Get("type").String() != "text" || emittedBlocks[1].Get("text").String() != "hello" {
		t.Fatalf("convertOpenAINonStreamingToAnthropic blocks = %s, want [thinking, text]", string(emitted[0]))
	}

	// Verify top-level reasoning_content + string message.content emits [thinking, text] order
	topLevelReasoningResp := []byte(`{"id":"chatcmpl-2","object":"chat.completion","model":"deepseek","choices":[{"index":0,"message":{"role":"assistant","content":"Final answer","reasoning_content":"Step by step"},"finish_reason":"stop"}]}`)
	outTopLevel := ConvertOpenAIResponseToClaudeNonStream(context.Background(), "", nil, nil, topLevelReasoningResp, nil)
	topBlocks := ojson.GetBytesNoCopy(outTopLevel, "content").Array()
	if len(topBlocks) != 2 || topBlocks[0].Get("type").String() != "thinking" || topBlocks[0].Get("thinking").String() != "Step by step" || topBlocks[1].Get("type").String() != "text" || topBlocks[1].Get("text").String() != "Final answer" {
		t.Fatalf("ConvertOpenAIResponseToClaudeNonStream block order = %s, want [thinking, text]", string(outTopLevel))
	}
}

func TestStreaming_WhitespaceReasoningNeverOpensThinkingBlock(t *testing.T) {
	toolCall := `{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"Read","arguments":"{}"}}]}`
	tests := []struct {
		name   string
		deltas []string
		want   []string
	}{
		{"whitespace only then text", []string{`{"reasoning_content":" "}`, `{"content":"Hi"}`}, []string{"text:Hi"}},
		{"whitespace inside a thought", []string{`{"reasoning_content":"a"}`, `{"reasoning_content":"\n\n"}`, `{"reasoning_content":"b"}`}, []string{"thinking:a\n\nb"}},
		{"whitespace after text closed the thought", []string{`{"reasoning_content":"a"}`, `{"content":"x"}`, `{"reasoning_content":" "}`, `{"content":"y"}`}, []string{"thinking:a", "text:xy"}},
		{"whitespace only while a tool call is open", []string{toolCall, `{"reasoning_content":" "}`}, []string{"tool_use:"}},
		{"whitespace inside a thought while a tool call is open", []string{toolCall, `{"reasoning_content":"a"}`, `{"reasoning_content":" "}`, `{"reasoning_content":"b"}`}, []string{"tool_use:", "thinking:a b"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var chunks []string
			for _, delta := range tt.deltas {
				chunks = append(chunks, `{"id":"c1","model":"m","choices":[{"index":0,"delta":`+delta+`,"finish_reason":null}]}`)
			}
			chunks = append(chunks, `{"id":"c1","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`)
			events := runStream(t, streamReq, chunks...)
			assertSequentialContentBlocks(t, events)

			var got []string
			for _, e := range events {
				switch e.Type {
				case "content_block_start":
					got = append(got, ojson.Get(e.Payload, "content_block.type").String()+":")
				case "content_block_delta":
					got[len(got)-1] += ojson.Get(e.Payload, "delta.thinking").String() + ojson.Get(e.Payload, "delta.text").String()
				}
			}
			if fmt.Sprintf("%q", got) != fmt.Sprintf("%q", tt.want) {
				t.Fatalf("blocks = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestNonStream_WhitespaceReasoningNeverOpensThinkingBlock(t *testing.T) {
	tests := []struct {
		name    string
		message string
		want    []string
	}{
		{"whitespace only reasoning_content", `{"role":"assistant","content":"Hi","reasoning_content":" "}`, []string{"text:Hi"}},
		{"whitespace only thinking part", `{"role":"assistant","content":[{"type":"thinking","thinking":" "},{"type":"text","text":"Hi"}]}`, []string{"text:Hi"}},
		{"whitespace inside thinking parts", `{"role":"assistant","content":[{"type":"thinking","thinking":"a"},{"type":"thinking","thinking":" "},{"type":"thinking","thinking":"b"},{"type":"text","text":"Hi"}]}`, []string{"thinking:a b", "text:Hi"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := []byte(`{"id":"c1","model":"m","choices":[{"index":0,"message":` + tt.message + `,"finish_reason":"stop"}]}`)
			var paramAny any
			outputs := [][]byte{
				ConvertOpenAIResponseToClaudeNonStream(context.Background(), "", nil, nil, resp, nil),
				ConvertOpenAIResponseToClaude(context.Background(), "", []byte(`{"stream":false}`), nil, append([]byte("data: "), resp...), &paramAny)[0],
			}
			for i, out := range outputs {
				var got []string
				for _, block := range ojson.GetBytesNoCopy(out, "content").Array() {
					got = append(got, block.Get("type").String()+":"+block.Get("thinking").String()+block.Get("text").String())
				}
				if fmt.Sprintf("%q", got) != fmt.Sprintf("%q", tt.want) {
					t.Fatalf("outputs[%d] blocks = %q, want %q (out=%s)", i, got, tt.want, out)
				}
			}
		})
	}
}

func parseTranslatedSSEEvents(emitted [][]byte) []sseEvent {
	var events []sseEvent
	for _, raw := range emitted {
		s := string(raw)
		if !strings.HasPrefix(s, "event: ") {
			continue
		}
		nl := strings.Index(s, "\n")
		if nl < 0 {
			continue
		}
		typ := strings.TrimPrefix(s[:nl], "event: ")
		rest := s[nl+1:]
		if !strings.HasPrefix(rest, "data: ") {
			continue
		}
		payload := strings.TrimRight(strings.TrimPrefix(rest, "data: "), "\n")
		events = append(events, sseEvent{Type: typ, Payload: payload})
	}
	return events
}

func TestStreaming_UsageOnlyChunkBeforeFinishDoesNotEndMessage(t *testing.T) {
	var paramAny any
	var emitted [][]byte
	feed := func(chunk string) []sseEvent {
		out := ConvertOpenAIResponseToClaude(
			context.Background(),
			"",
			[]byte(streamReq),
			nil,
			[]byte("data: "+chunk),
			&paramAny,
		)
		emitted = append(emitted, out...)
		return parseTranslatedSSEEvents(out)
	}

	feed(`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"hello"},"finish_reason":null}]}`)
	midUsageEvents := feed(`{"id":"c1","model":"m","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`)
	if len(midUsageEvents) != 0 {
		t.Fatalf("mid-stream usage-only chunk emitted events before finish_reason or [DONE]: %+v", midUsageEvents)
	}

	feed(`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"content":" world"},"finish_reason":"stop"}]}`)
	feed("[DONE]")

	events := parseTranslatedSSEEvents(emitted)
	assertSequentialContentBlocks(t, events)

	var text strings.Builder
	textBlockStarts := 0
	for _, e := range events {
		if e.Type == "content_block_start" && ojson.Get(e.Payload, "content_block.type").String() == "text" {
			textBlockStarts++
		}
		if e.Type == "content_block_delta" && ojson.Get(e.Payload, "delta.type").String() == "text_delta" {
			text.WriteString(ojson.Get(e.Payload, "delta.text").String())
		}
	}
	if textBlockStarts != 1 {
		t.Fatalf("expected 1 text content block, got %d (events=%+v)", textBlockStarts, events)
	}
	if got := text.String(); got != "hello world" {
		t.Fatalf("text = %q, want %q", got, "hello world")
	}
	if got := countByType(events, "message_delta"); got != 1 {
		t.Fatalf("expected exactly one message_delta, got %d (events=%+v)", got, events)
	}
	if got := countByType(events, "message_stop"); got != 1 {
		t.Fatalf("expected exactly one message_stop, got %d (events=%+v)", got, events)
	}
	if len(events) < 2 || events[len(events)-2].Type != "message_delta" || events[len(events)-1].Type != "message_stop" {
		t.Fatalf("expected message_delta followed by message_stop at end (events=%+v)", events)
	}
	if got := lastStopReason(events); got != "end_turn" {
		t.Fatalf("stop_reason = %q, want %q", got, "end_turn")
	}
	deltaPayload := events[len(events)-2].Payload
	if got := ojson.Get(deltaPayload, "usage.input_tokens").Int(); got != 10 {
		t.Fatalf("input_tokens = %d, want 10 (payload=%s)", got, deltaPayload)
	}
	if got := ojson.Get(deltaPayload, "usage.output_tokens").Int(); got != 5 {
		t.Fatalf("output_tokens = %d, want 5 (payload=%s)", got, deltaPayload)
	}
}

func TestStreaming_UsageOnlyChunkBeforeFinishThenTrailingUsageUsesFinalUsage(t *testing.T) {
	var paramAny any
	var emitted [][]byte
	feed := func(chunk string) []sseEvent {
		out := ConvertOpenAIResponseToClaude(
			context.Background(),
			"",
			[]byte(streamReq),
			nil,
			[]byte("data: "+chunk),
			&paramAny,
		)
		emitted = append(emitted, out...)
		return parseTranslatedSSEEvents(out)
	}

	feed(`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"hello"},"finish_reason":null}]}`)
	if midEvents := feed(`{"id":"c1","model":"m","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5}}`); len(midEvents) != 0 {
		t.Fatalf("mid-stream usage-only chunk emitted premature events: %+v", midEvents)
	}
	feed(`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"content":" world"},"finish_reason":"stop"}]}`)
	trailingEvents := feed(`{"id":"c1","model":"m","choices":[],"usage":{"prompt_tokens":100,"completion_tokens":20,"prompt_tokens_details":{"cached_tokens":60}}}`)
	if countByType(trailingEvents, "message_delta") != 1 || countByType(trailingEvents, "message_stop") != 1 {
		t.Fatalf("expected trailing usage chunk after finish_reason to emit message_delta and message_stop, got %+v", trailingEvents)
	}
	if doneEvents := feed("[DONE]"); len(doneEvents) != 0 {
		t.Fatalf("expected [DONE] after trailing usage chunk to emit nothing, got %+v", doneEvents)
	}

	events := parseTranslatedSSEEvents(emitted)
	assertSequentialContentBlocks(t, events)
	if got := countByType(events, "message_delta"); got != 1 {
		t.Fatalf("expected 1 message_delta, got %d", got)
	}
	if got := countByType(events, "message_stop"); got != 1 || events[len(events)-1].Type != "message_stop" {
		t.Fatalf("expected single trailing message_stop, got events=%+v", events)
	}
	deltaPayload := events[len(events)-2].Payload
	if got := ojson.Get(deltaPayload, "usage.input_tokens").Int(); got != 40 {
		t.Fatalf("input_tokens = %d, want 40 (payload=%s)", got, deltaPayload)
	}
	if got := ojson.Get(deltaPayload, "usage.output_tokens").Int(); got != 20 {
		t.Fatalf("output_tokens = %d, want 20 (payload=%s)", got, deltaPayload)
	}
	if got := ojson.Get(deltaPayload, "usage.cache_read_input_tokens").Int(); got != 60 {
		t.Fatalf("cache_read_input_tokens = %d, want 60 (payload=%s)", got, deltaPayload)
	}
}

func TestStreaming_UsageOnlyChunkBeforeToolCallPreservesToolCall(t *testing.T) {
	var paramAny any
	var emitted [][]byte
	feed := func(chunk string) []sseEvent {
		out := ConvertOpenAIResponseToClaude(
			context.Background(),
			"",
			[]byte(streamReq),
			nil,
			[]byte("data: "+chunk),
			&paramAny,
		)
		emitted = append(emitted, out...)
		return parseTranslatedSSEEvents(out)
	}

	feed(`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"Checking..."},"finish_reason":null}]}`)
	if midEvents := feed(`{"id":"c1","model":"m","choices":[],"usage":{"prompt_tokens":12,"completion_tokens":3}}`); len(midEvents) != 0 {
		t.Fatalf("mid-stream usage-only chunk emitted premature events: %+v", midEvents)
	}
	feed(`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"a.txt\"}"}}]},"finish_reason":null}]}`)
	feed(`{"id":"c1","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`)
	feed("[DONE]")

	events := parseTranslatedSSEEvents(emitted)
	assertSequentialContentBlocks(t, events)
	if starts := toolUseStarts(events); len(starts) != 1 {
		t.Fatalf("expected 1 tool_use block after mid-stream usage chunk, got %d (events=%+v)", len(starts), events)
	}
	if got := lastStopReason(events); got != "tool_use" {
		t.Fatalf("stop_reason = %q, want %q", got, "tool_use")
	}
	if got := countByType(events, "message_stop"); got != 1 || events[len(events)-1].Type != "message_stop" {
		t.Fatalf("expected single trailing message_stop, got events=%+v", events)
	}
}

func TestStreaming_UsageOnlyChunkAfterFinishReasonEndsMessageOnce(t *testing.T) {
	var paramAny any
	var emitted [][]byte
	feed := func(chunk string) []sseEvent {
		out := ConvertOpenAIResponseToClaude(
			context.Background(),
			"",
			[]byte(streamReq),
			nil,
			[]byte("data: "+chunk),
			&paramAny,
		)
		emitted = append(emitted, out...)
		return parseTranslatedSSEEvents(out)
	}

	feed(`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"hello"},"finish_reason":null}]}`)
	feed(`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"content":" world"},"finish_reason":"stop"}]}`)
	trailingEvents := feed(`{"id":"c1","model":"m","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5}}`)
	if countByType(trailingEvents, "message_delta") != 1 || countByType(trailingEvents, "message_stop") != 1 {
		t.Fatalf("expected trailing usage chunk after finish_reason to emit message_delta and message_stop, got %+v", trailingEvents)
	}
	if doneEvents := feed("[DONE]"); len(doneEvents) != 0 {
		t.Fatalf("expected [DONE] after trailing usage chunk to emit nothing, got %+v", doneEvents)
	}

	events := parseTranslatedSSEEvents(emitted)
	assertSequentialContentBlocks(t, events)
	if got := countByType(events, "message_stop"); got != 1 || events[len(events)-1].Type != "message_stop" {
		t.Fatalf("expected single trailing message_stop, got events=%+v", events)
	}
}
