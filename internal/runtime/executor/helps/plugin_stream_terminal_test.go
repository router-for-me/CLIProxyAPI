package helps

import "testing"

func TestIsPluginExecutorTerminalChunk(t *testing.T) {
	cases := []struct {
		name  string
		chunk string
		want  bool
	}{
		{name: "done_sse", chunk: "data: [DONE]\n\n", want: true},
		{name: "done_bare", chunk: "[DONE]", want: true},
		{name: "responses_completed", chunk: "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r1\"}}\n\n", want: true},
		{name: "responses_incomplete", chunk: "data: {\"type\":\"response.incomplete\"}\n", want: true},
		{name: "responses_done", chunk: "{\"type\":\"response.done\"}", want: true},
		{name: "claude_message_stop", chunk: "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n", want: true},
		{name: "gemini_finish_reason", chunk: "data: {\"candidates\":[{\"finishReason\":\"STOP\"}]}\n", want: true},
		{name: "gemini_wrapped_finish_reason", chunk: "data: {\"response\":{\"candidates\":[{\"finishReason\":\"STOP\"}]}}\n", want: true},
		{name: "openai_finish_reason", chunk: "data: {\"choices\":[{\"finish_reason\":\"stop\"}]}\n", want: true},
		{name: "interaction_type", chunk: "data: {\"type\":\"interaction.completed\"}\n", want: true},
		{name: "interaction_event_type", chunk: "data: {\"event_type\":\"interaction.done\"}\n", want: true},
		{name: "interaction_status", chunk: "data: {\"interaction\":{\"status\":\"completed\"}}\n", want: true},
		{name: "non_terminal_delta", chunk: "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\n", want: false},
		{name: "empty_finish_reason", chunk: "data: {\"choices\":[{\"finish_reason\":\"\"}]}\n", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsPluginExecutorTerminalChunk([]byte(tc.chunk)); got != tc.want {
				t.Fatalf("IsPluginExecutorTerminalChunk(%q) = %v, want %v", tc.chunk, got, tc.want)
			}
		})
	}
}

func TestObservePluginExecutorTerminalChunkAcrossSplitBoundary(t *testing.T) {
	var buf []byte
	if ObservePluginExecutorTerminalChunk([]byte("data: {\"type\":\"response."), &buf) {
		t.Fatal("partial prefix must not match terminal")
	}
	if !ObservePluginExecutorTerminalChunk([]byte("completed\",\"response\":{\"id\":\"r1\"}}\n"), &buf) {
		t.Fatal("second half completing terminal JSON line must match terminal")
	}
}
