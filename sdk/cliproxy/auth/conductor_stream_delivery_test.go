package auth

import (
	"context"
	"testing"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

type deliveryReconcileResultHook struct {
	NoopHook
	results chan Result
}

func (h *deliveryReconcileResultHook) OnResult(_ context.Context, result Result) {
	select {
	case h.results <- result:
	default:
	}
}

func TestWrapStreamResultFragmentedTerminalChunkReconcilesOnEarlyCancel(t *testing.T) {
	hook := &deliveryReconcileResultHook{results: make(chan Result, 4)}
	manager := NewManager(nil, nil, hook)
	auth := &Auth{ID: "auth-fragmented-terminal", Provider: "plugin-provider", Status: StatusActive}

	deliveryCtx, finishDelivery := coreusage.WithStreamDelivery(context.Background())
	ctx, cancel := context.WithCancel(deliveryCtx)
	defer cancel()

	remaining := make(chan cliproxyexecutor.StreamChunk, 3)
	remaining <- cliproxyexecutor.StreamChunk{
		Payload: []byte("event: response.completed\ndata: {\"type\":\"response."),
	}
	remaining <- cliproxyexecutor.StreamChunk{
		Payload: []byte("completed\",\"response\":{\"id\":\"resp_frag_1\",\"status\":\"completed\"}}\n\n"),
	}
	// Keep remaining open after the fragmented terminal chunks to simulate upstream
	// teardown lag while downstream completes early.

	res := manager.wrapStreamResultWithCancel(
		ctx,
		auth,
		"plugin-provider",
		"test-model",
		"test-model",
		nil,
		nil,
		remaining,
		OAuthModelAliasResult{},
		true,
		cliproxyexecutor.Options{Stream: true},
		1,
		nil,
	)

	for range 2 {
		select {
		case chunk, ok := <-res.Chunks:
			if !ok || len(chunk.Payload) == 0 {
				t.Fatalf("unexpected chunk = (%+v, ok=%v)", chunk, ok)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out reading fragmented terminal chunks")
		}
	}

	// Downstream reassembled response.completed, delivered it, and cancels early.
	finishDelivery(nil)
	cancel()

	for range res.Chunks {
	}

	select {
	case recorded := <-hook.results:
		if !recorded.Success || !recorded.CompletedResponse || recorded.AuthID != auth.ID {
			t.Fatalf("recorded result = %+v, want Success=true CompletedResponse=true AuthID=%q", recorded, auth.ID)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for recordExecutionResult after fragmented terminal chunk")
	}
}

func TestStreamCompletionTrackerFragments(t *testing.T) {
	t.Run("split_with_trailing_newline", func(t *testing.T) {
		var tracker streamCompletionTracker
		comp, incomp := tracker.Observe([]byte("dat"))
		if comp || incomp {
			t.Fatalf("fragment 1 = (%v, %v), want (false, false)", comp, incomp)
		}
		comp, incomp = tracker.Observe([]byte("a: {\"type\":\"response."))
		if comp || incomp {
			t.Fatalf("fragment 2 = (%v, %v), want (false, false)", comp, incomp)
		}
		comp, incomp = tracker.Observe([]byte("completed\",\"response\":{\"status\":\"completed\"}}\n\n"))
		if !comp || incomp {
			t.Fatalf("fragment 3 = (%v, %v), want (true, false)", comp, incomp)
		}
	})

	t.Run("split_without_trailing_newline", func(t *testing.T) {
		var tracker streamCompletionTracker
		comp, incomp := tracker.Observe([]byte("data: {\"type\":\"response."))
		if comp || incomp {
			t.Fatalf("fragment 1 = (%v, %v), want (false, false)", comp, incomp)
		}
		comp, incomp = tracker.Observe([]byte("completed\",\"response\":{\"status\":\"completed\"}}"))
		if !comp || incomp {
			t.Fatalf("fragment 2 = (%v, %v), want (true, false)", comp, incomp)
		}
	})

	t.Run("split_incomplete_terminal", func(t *testing.T) {
		var tracker streamCompletionTracker
		comp, incomp := tracker.Observe([]byte("data: {\"type\":\"response.in"))
		if comp || incomp {
			t.Fatalf("fragment 1 = (%v, %v), want (false, false)", comp, incomp)
		}
		comp, incomp = tracker.Observe([]byte("complete\",\"response\":{\"status\":\"incomplete\"}}\n"))
		if comp || !incomp {
			t.Fatalf("fragment 2 = (%v, %v), want (false, true)", comp, incomp)
		}
	})
}

func TestWrapStreamResultIncompleteTerminalReconcilesOnEarlyCancel(t *testing.T) {
	hook := &deliveryReconcileResultHook{results: make(chan Result, 4)}
	manager := NewManager(nil, nil, hook)
	auth := &Auth{ID: "auth-incomplete-terminal", Provider: "plugin-provider", Status: StatusActive}

	deliveryCtx, finishDelivery := coreusage.WithStreamDelivery(context.Background())
	ctx, cancel := context.WithCancel(deliveryCtx)
	defer cancel()

	remaining := make(chan cliproxyexecutor.StreamChunk, 2)
	remaining <- cliproxyexecutor.StreamChunk{
		Payload: []byte("event: response.incomplete\ndata: {\"type\":\"response.incomplete\",\"response\":{\"id\":\"resp_inc_1\",\"status\":\"incomplete\"}}\n\n"),
	}

	res := manager.wrapStreamResultWithCancel(
		ctx,
		auth,
		"plugin-provider",
		"test-model",
		"test-model",
		nil,
		nil,
		remaining,
		OAuthModelAliasResult{},
		true,
		cliproxyexecutor.Options{Stream: true},
		1,
		nil,
	)

	select {
	case chunk, ok := <-res.Chunks:
		if !ok || len(chunk.Payload) == 0 {
			t.Fatalf("unexpected chunk = (%+v, ok=%v)", chunk, ok)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out reading response.incomplete chunk")
	}

	// Downstream delivered response.incomplete and acknowledged delivery with nil
	// before the upstream stream reached EOF.
	finishDelivery(nil)
	cancel()

	for range res.Chunks {
	}

	select {
	case recorded := <-hook.results:
		if !recorded.Success || recorded.CompletedResponse || recorded.AuthID != auth.ID {
			t.Fatalf("recorded result = %+v, want Success=true CompletedResponse=false AuthID=%q", recorded, auth.ID)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for recordExecutionResult after delivered response.incomplete")
	}
}
