package helps

import (
	"context"
	"testing"
	"time"
)

func TestIsInteractionsTokenEvent(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		payload string
		want    bool
	}{
		{name: "empty", payload: "", want: false},
		{name: "done sentinel", payload: "data: [DONE]", want: false},
		{name: "event header only", payload: "event: step.delta", want: false},
		{name: "done event", payload: `data: {"event_type":"done"}`, want: false},
		{name: "interaction created", payload: `data: {"event_type":"interaction.created","interaction":{"id":"i1","status":"in_progress","model":"gemini-4-neon"}}`, want: false},
		{name: "interaction created with null error", payload: `data: {"event_type":"interaction.created","error":null,"interaction":{"id":"i1","error":null,"status":"in_progress"}}`, want: false},
		{name: "interaction status update", payload: `data: {"event_type":"interaction.status_update","interaction_id":"i1","status":"in_progress"}`, want: false},
		{name: "thought signature delta is metadata", payload: `data: {"event_type":"step.delta","index":0,"delta":{"type":"thought_signature","signature":"sig_abc"}}`, want: false},
		{name: "empty step start", payload: `data: {"event_type":"step.start","index":0,"step":{"type":"model_output"}}`, want: false},
		{name: "empty step stop", payload: `data: {"event_type":"step.stop","index":0}`, want: false},
		{name: "empty text delta", payload: `data: {"event_type":"step.delta","index":0,"delta":{"type":"text","text":""}}`, want: false},
		{name: "text delta", payload: `data: {"event_type":"step.delta","index":0,"delta":{"type":"text","text":"hello"}}`, want: true},
		{name: "nested content text delta", payload: `data: {"event_type":"step.delta","index":0,"delta":{"type":"text","content":{"type":"text","text":"hello"}}}`, want: true},
		{name: "thought summary delta", payload: `data: {"event_type":"step.delta","index":0,"delta":{"type":"thought_summary","content":{"type":"text","text":"thinking"}}}`, want: true},
		{name: "thought delta", payload: `data: {"event_type":"step.delta","index":0,"delta":{"type":"thought","text":"reasoning"}}`, want: true},
		{name: "raw thought delta", payload: `data: {"event_type":"step.delta","index":0,"delta":{"type":"raw_thought","text":"raw"}}`, want: true},
		{name: "arguments delta", payload: `data: {"event_type":"step.delta","index":1,"delta":{"type":"arguments_delta","arguments":"{\"q\":\"x\"}"}}`, want: true},
		{name: "empty arguments delta", payload: `data: {"event_type":"step.delta","index":1,"delta":{"type":"arguments_delta","arguments":""}}`, want: false},
		{name: "unwrapped audio media delta with data", payload: `data: {"event_type":"step.delta","index":0,"delta":{"type":"audio","mime_type":"audio/wav","data":"UklGRg=="}}`, want: true},
		{name: "unwrapped image media delta with data", payload: `data: {"event_type":"step.delta","index":0,"delta":{"type":"image","mime_type":"image/png","data":"iVBORw0KGgo="}}`, want: true},
		{name: "unwrapped media delta with uri", payload: `data: {"event_type":"step.delta","index":0,"delta":{"type":"image","uri":"https://example.com/a.png"}}`, want: true},
		{name: "unwrapped audio media delta with empty data", payload: `data: {"event_type":"step.delta","index":0,"delta":{"type":"audio","mime_type":"audio/wav","data":""}}`, want: false},
		{name: "function call step start with name", payload: `data: {"event_type":"step.start","index":1,"step":{"type":"function_call","id":"c1","name":"lookup"}}`, want: true},
		{name: "function call step start without name", payload: `data: {"event_type":"step.start","index":1,"step":{"type":"function_call","id":"c1"}}`, want: false},
		{name: "step start with initial text content", payload: `data: {"event_type":"step.start","index":0,"step":{"type":"model_output","content":[{"type":"text","text":"hi"}]}}`, want: true},
		{name: "step stop with summary snapshot", payload: `data: {"event_type":"step.stop","index":0,"step":{"type":"thought","summary":[{"type":"text","text":"done thinking"}]}}`, want: true},
		{name: "interaction completed terminal fallback", payload: `data: {"event_type":"interaction.completed","interaction":{"id":"i1","status":"completed"}}`, want: true},
		{name: "finish terminal fallback", payload: `data: {"event_type":"finish","metadata":{"total_usage":{"total_tokens":5}}}`, want: true},
		{name: "error event", payload: `data: {"event_type":"error","error":{"message":"boom"}}`, want: true},
		{name: "response failed event", payload: `data: {"event_type":"response.failed"}`, want: true},
		{name: "interaction failed event", payload: `data: {"event_type":"interaction.failed"}`, want: true},
		{name: "top level non-null error", payload: `{"error":{"code":500,"message":"internal"}}`, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsInteractionsTokenEvent([]byte(tt.payload)); got != tt.want {
				t.Fatalf("IsInteractionsTokenEvent(%q) = %v, want %v", tt.payload, got, tt.want)
			}
		})
	}
}

func TestObserveInteractionsTokenEvent_SequencePreservesTTFTAndUpdatesTerminalModel(t *testing.T) {
	t.Parallel()

	reporter := NewUsageReporter(context.Background(), "gemini", "gemini-4-neon", nil)
	base := time.Now().Add(-100 * time.Millisecond)
	reporter.ttftMu.Lock()
	reporter.ttftStart = base
	reporter.ttftMu.Unlock()

	// 1. Metadata handshake records first-packet fallback and initial model, but does not set TTFT.
	ObserveInteractionsTokenEvent(reporter, []byte(`data: {"event_type":"interaction.created","interaction":{"id":"i1","status":"in_progress","model":"gemini-4-neon-initial"}}`))
	if !reporter.IsFirstPacketSet() {
		t.Fatal("expected firstPacketSet = true after interaction.created")
	}
	if reporter.IsTTFTSet() {
		t.Fatal("expected IsTTFTSet() = false after interaction.created")
	}

	// 2. Thought signature metadata still keeps TTFT unset.
	ObserveInteractionsTokenEvent(reporter, []byte(`data: {"event_type":"step.delta","index":0,"delta":{"type":"thought_signature","signature":"sig_1"}}`))
	if reporter.IsTTFTSet() {
		t.Fatal("expected IsTTFTSet() = false after thought_signature delta")
	}

	// 3. First substantive text delta locks TTFT.
	ObserveInteractionsTokenEvent(reporter, []byte(`data: {"event_type":"step.delta","index":1,"delta":{"type":"text","text":"hello"}}`))
	if !reporter.IsTTFTSet() {
		t.Fatal("expected IsTTFTSet() = true after text delta")
	}
	reporter.ttftMu.RLock()
	firstTTFT := reporter.ttft
	reporter.ttftMu.RUnlock()

	// 4. Subsequent text delta must not overwrite TTFT.
	ObserveInteractionsTokenEvent(reporter, []byte(`data: {"event_type":"step.delta","index":1,"delta":{"type":"text","text":" world"}}`))
	reporter.ttftMu.RLock()
	secondTTFT := reporter.ttft
	reporter.ttftMu.RUnlock()
	if secondTTFT != firstTTFT {
		t.Fatalf("subsequent delta overwrote TTFT: got %v, want %v", secondTTFT, firstTTFT)
	}

	// 5. Terminal interaction.completed updates response model without overwriting TTFT.
	ObserveInteractionsTokenEvent(reporter, []byte(`data: {"event_type":"interaction.completed","interaction":{"id":"i1","status":"completed","model":"gemini-4-neon-final"}}`))
	if got := reporter.ResponseModel(); got != "gemini-4-neon-final" {
		t.Fatalf("responseModel = %q, want %q", got, "gemini-4-neon-final")
	}
}
