package executor

import (
	"context"
	"testing"
)

type recordingContinuityObserver struct {
	starts int
	ends   int
}

func (o *recordingContinuityObserver) OnContinuityWaitStart() { o.starts++ }
func (o *recordingContinuityObserver) OnContinuityWaitEnd()   { o.ends++ }

func TestWithoutWebsocketTransport_DetachesTrackersSafelyWithoutOuterMutation(t *testing.T) {
	outer := WithDownstreamWebsocket(context.Background())
	outer = WithRequiredUpstreamWebsocket(outer)
	inputCh := make(chan WebsocketInput, 1)
	outer = WithWebsocketInput(outer, inputCh)
	outer = WithLocalWebsocketTurnTracker(outer)
	MarkLocalWebsocketTurn(outer)
	outer = WithDuplexWebsocketTerminalErrorTracker(outer)
	RecordDuplexWebsocketDataChunk(outer, false)
	RecordDuplexWebsocketDataChunk(outer, true)
	outer = WithUpstreamAttemptTracker(outer)
	MarkUpstreamAttempt(outer)
	SetUpstreamAttemptModel(outer, "outer-model")
	observer := &recordingContinuityObserver{}
	outer = WithContinuityWaitObserver(outer, observer)

	detached := WithoutWebsocketTransport(outer)

	if DownstreamWebsocket(detached) {
		t.Fatal("DownstreamWebsocket(detached) = true, want false")
	}
	if RequiredUpstreamWebsocket(detached) {
		t.Fatal("RequiredUpstreamWebsocket(detached) = true, want false")
	}
	if ch := WebsocketInputFromContext(detached); ch != nil {
		t.Fatal("WebsocketInputFromContext(detached) != nil, want nil")
	}
	if LocalWebsocketTurnExecuted(detached) {
		t.Fatal("LocalWebsocketTurnExecuted(detached) = true, want false")
	}
	if IsDuplexWebsocketTerminalErrorChunk(detached, 2) {
		t.Fatal("IsDuplexWebsocketTerminalErrorChunk(detached, 2) = true, want false")
	}
	if UpstreamAttempted(detached) {
		t.Fatal("UpstreamAttempted(detached) = true, want false")
	}
	if got := UpstreamAttemptModel(detached); got != "" {
		t.Fatalf("UpstreamAttemptModel(detached) = %q, want empty", got)
	}

	// Mutating tracker helpers on detached context must neither panic nor mutate outer state.
	SetUpstreamAttemptModel(detached, "nested-model")
	MarkUpstreamAttempt(detached)
	ResetLocalWebsocketTurn(detached)
	RecordDuplexWebsocketDataChunk(detached, true)
	ResetDuplexWebsocketTerminalErrorTracker(detached)
	NotifyContinuityWaitStart(detached)
	NotifyContinuityWaitEnd(detached)

	if got := UpstreamAttemptModel(detached); got != "" {
		t.Fatalf("UpstreamAttemptModel(detached) after write = %q, want empty", got)
	}
	if got := UpstreamAttemptModel(outer); got != "outer-model" {
		t.Fatalf("outer UpstreamAttemptModel = %q, want outer-model", got)
	}
	if !LocalWebsocketTurnExecuted(outer) {
		t.Fatal("outer LocalWebsocketTurnExecuted was cleared by detached ResetLocalWebsocketTurn")
	}
	if IsDuplexWebsocketTerminalErrorChunk(outer, 1) {
		t.Fatal("outer chunk 1 unexpectedly marked as paired terminal error")
	}
	if !IsDuplexWebsocketTerminalErrorChunk(outer, 2) {
		t.Fatal("outer chunk 2 paired terminal error was cleared by detached ResetDuplexWebsocketTerminalErrorTracker")
	}
	if observer.starts != 0 || observer.ends != 0 {
		t.Fatalf("outer continuity observer mutated via detached context: starts=%d ends=%d", observer.starts, observer.ends)
	}
}
