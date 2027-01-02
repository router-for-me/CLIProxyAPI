package auth

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

type issue9403Transient502Error struct {
	msg string
}

func (e issue9403Transient502Error) Error() string   { return e.msg }
func (issue9403Transient502Error) StatusCode() int   { return http.StatusBadGateway }
func (issue9403Transient502Error) ErrorCode() string { return ErrorCodeTransientTransport }

type issue9403ResultHook struct {
	NoopHook
	authID  string
	results chan Result
}

func (h *issue9403ResultHook) OnResult(_ context.Context, result Result) {
	if h == nil || result.AuthID != h.authID {
		return
	}
	select {
	case h.results <- result:
	default:
	}
}

type issue9403StreamExecutor struct {
	provider string
	streamFn func(ctx context.Context) (*cliproxyexecutor.StreamResult, error)
}

func (e *issue9403StreamExecutor) Identifier() string { return e.provider }

func (*issue9403StreamExecutor) Execute(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, errors.New("not implemented")
}

func (e *issue9403StreamExecutor) ExecuteStream(ctx context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	return e.streamFn(ctx)
}

func (*issue9403StreamExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) {
	return auth, nil
}

func (*issue9403StreamExecutor) CountTokens(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, errors.New("not implemented")
}

func (*issue9403StreamExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, errors.New("not implemented")
}

func assertIssue9403UncooledFailure(t *testing.T, manager *Manager, authID, model string, results <-chan Result) {
	t.Helper()
	var res Result
	select {
	case res = <-results:
	case <-time.After(3 * time.Second):
		updated, _ := manager.GetByID(authID)
		if updated != nil {
			t.Fatalf("timed out waiting for conductor result (Success=%d Failed=%d)", updated.Success, updated.Failed)
		}
		t.Fatal("timed out waiting for conductor result")
	}
	if res.Success || res.Error == nil {
		t.Fatalf("conductor result = %+v, want failure with error", res)
	}
	if res.Error.HTTPStatus != http.StatusBadGateway {
		t.Fatalf("conductor result HTTPStatus = %d, want 502; err=%+v", res.Error.HTTPStatus, res.Error)
	}
	if res.Error.Code != ErrorCodeTransientTransport {
		t.Fatalf("conductor result Code = %q, want %q", res.Error.Code, ErrorCodeTransientTransport)
	}
	updated, okAuth := manager.GetByID(authID)
	if !okAuth || updated == nil {
		t.Fatalf("expected auth %s to remain registered", authID)
	}
	if updated.Failed != 1 || updated.Success != 0 {
		t.Fatalf("auth counters = (Success=%d, Failed=%d), want (0, 1)", updated.Success, updated.Failed)
	}
	if updated.Unavailable || !updated.NextRetryAfter.IsZero() {
		t.Fatalf("transient 502 unexpectedly cooled auth: unavailable=%v next_retry_after=%v", updated.Unavailable, updated.NextRetryAfter)
	}
	if state := updated.ModelStates[model]; state != nil && (state.Unavailable || !state.NextRetryAfter.IsZero()) {
		t.Fatalf("transient 502 unexpectedly cooled model %s: %+v", model, state)
	}
}

func TestIssue9403_PairedTerminalErrorRecordedAfterPostErrorCancel(t *testing.T) {
	const claudeErrSSE = "event: error\n" + `data: {"type":"error","error":{"type":"api_error","message":"Gemini response finished with MALFORMED_FUNCTION_CALL"}}` + "\n\n"
	pairedErr := issue9403Transient502Error{
		msg: `{"type":"error","error":{"type":"api_error","message":"Gemini response finished with MALFORMED_FUNCTION_CALL"}}`,
	}

	t.Run("emit_sees_paired_error_after_cancel", func(t *testing.T) {
		model := "issue9403-emit-" + uuid.NewString()
		auth := &Auth{ID: "issue9403-emit-auth-" + uuid.NewString(), Provider: "aistudio", Status: StatusActive}
		hook := &issue9403ResultHook{authID: auth.ID, results: make(chan Result, 2)}
		manager := NewManager(nil, nil, hook)
		if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
			t.Fatalf("Register() error = %v", errRegister)
		}

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		remaining := make(chan cliproxyexecutor.StreamChunk, 2)
		remaining <- cliproxyexecutor.StreamChunk{PairedTerminalError: true}
		remaining <- cliproxyexecutor.StreamChunk{Err: pairedErr}
		close(remaining)

		streamRes := manager.wrapStreamResultWithCancel(
			ctx,
			auth,
			"aistudio",
			model,
			model,
			nil,
			nil,
			remaining,
			OAuthModelAliasResult{},
			false,
			cliproxyexecutor.Options{Stream: true},
			manager.nextExecutionSeq(),
			nil,
		)
		for range streamRes.Chunks {
		}
		assertIssue9403UncooledFailure(t, manager, auth.ID, model, hook.results)
	})

	t.Run("async_drain_records_paired_error_after_cancel", func(t *testing.T) {
		model := "issue9403-drain-" + uuid.NewString()
		auth := &Auth{ID: "issue9403-drain-auth-" + uuid.NewString(), Provider: "aistudio", Status: StatusActive}
		hook := &issue9403ResultHook{authID: auth.ID, results: make(chan Result, 2)}
		manager := NewManager(nil, nil, hook)
		manager.SetRetryConfig(0, 0, 0)

		streamClosed := make(chan struct{})
		manager.RegisterExecutor(&issue9403StreamExecutor{
			provider: "aistudio",
			streamFn: func(_ context.Context) (*cliproxyexecutor.StreamResult, error) {
				chunks := make(chan cliproxyexecutor.StreamChunk, 2)
				chunks <- cliproxyexecutor.StreamChunk{Payload: []byte("event: content_block_delta\n" + `data: {"type":"content_block_delta"}` + "\n\n")}
				chunks <- cliproxyexecutor.StreamChunk{Payload: []byte(claudeErrSSE), PairedTerminalError: true}
				go func() {
					defer close(chunks)
					<-streamClosed
					chunks <- cliproxyexecutor.StreamChunk{Err: pairedErr}
				}()
				return &cliproxyexecutor.StreamResult{Chunks: chunks}, nil
			},
		})
		registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
		if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
			t.Fatalf("Register() error = %v", errRegister)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		streamRes, errStream := manager.ExecuteStream(ctx, []string{"aistudio"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{Stream: true})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}

		for chunk := range streamRes.Chunks {
			if chunk.PairedTerminalError {
				cancel()
			}
		}
		close(streamClosed)

		assertIssue9403UncooledFailure(t, manager, auth.ID, model, hook.results)
	})

	t.Run("paired_error_with_stream_delivery_tracking_never_records_success", func(t *testing.T) {
		model := "issue9403-delivery-" + uuid.NewString()
		auth := &Auth{ID: "issue9403-delivery-auth-" + uuid.NewString(), Provider: "aistudio", Status: StatusActive}
		hook := &issue9403ResultHook{authID: auth.ID, results: make(chan Result, 2)}
		manager := NewManager(nil, nil, hook)
		manager.SetRetryConfig(0, 0, 0)

		streamClosed := make(chan struct{})
		manager.RegisterExecutor(&issue9403StreamExecutor{
			provider: "aistudio",
			streamFn: func(_ context.Context) (*cliproxyexecutor.StreamResult, error) {
				chunks := make(chan cliproxyexecutor.StreamChunk, 2)
				chunks <- cliproxyexecutor.StreamChunk{Payload: []byte("event: content_block_delta\n" + `data: {"type":"content_block_delta"}` + "\n\n")}
				chunks <- cliproxyexecutor.StreamChunk{Payload: []byte(claudeErrSSE), PairedTerminalError: true}
				go func() {
					defer close(chunks)
					<-streamClosed
					chunks <- cliproxyexecutor.StreamChunk{Err: pairedErr}
				}()
				return &cliproxyexecutor.StreamResult{Chunks: chunks}, nil
			},
		})
		registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
		if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
			t.Fatalf("Register() error = %v", errRegister)
		}

		deliveryCtx, finishDelivery := coreusage.WithStreamDelivery(context.Background())
		ctx, cancel := context.WithCancel(deliveryCtx)
		defer cancel()
		streamRes, errStream := manager.ExecuteStream(ctx, []string{"aistudio"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{Stream: true})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}

		for chunk := range streamRes.Chunks {
			if chunk.PairedTerminalError {
				finishDelivery(nil)
				cancel()
			}
		}
		close(streamClosed)

		assertIssue9403UncooledFailure(t, manager, auth.ID, model, hook.results)
	})

	t.Run("unpaired_error_after_cancel_still_ignored", func(t *testing.T) {
		model := "issue9403-unpaired-" + uuid.NewString()
		auth := &Auth{ID: "issue9403-unpaired-auth-" + uuid.NewString(), Provider: "aistudio", Status: StatusActive}
		hook := &issue9403ResultHook{authID: auth.ID, results: make(chan Result, 2)}
		manager := NewManager(nil, nil, hook)
		manager.SetRetryConfig(0, 0, 0)

		streamClosed := make(chan struct{})
		drained := make(chan struct{})
		manager.RegisterExecutor(&issue9403StreamExecutor{
			provider: "aistudio",
			streamFn: func(_ context.Context) (*cliproxyexecutor.StreamResult, error) {
				chunks := make(chan cliproxyexecutor.StreamChunk)
				go func() {
					defer close(drained)
					defer close(chunks)
					chunks <- cliproxyexecutor.StreamChunk{Payload: []byte("event: content_block_delta\n" + `data: {"type":"content_block_delta"}` + "\n\n")}
					<-streamClosed
					chunks <- cliproxyexecutor.StreamChunk{Err: pairedErr}
					// Second send on the unbuffered channel confirms drainCanceledStreamChunks
					// already processed the unpaired error chunk.
					chunks <- cliproxyexecutor.StreamChunk{}
				}()
				return &cliproxyexecutor.StreamResult{Chunks: chunks}, nil
			},
		})
		registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
		if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
			t.Fatalf("Register() error = %v", errRegister)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		streamRes, errStream := manager.ExecuteStream(ctx, []string{"aistudio"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{Stream: true})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}

		for range streamRes.Chunks {
			cancel()
		}
		close(streamClosed)

		select {
		case <-drained:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for unpaired canceled stream drain")
		}

		updated, okAuth := manager.GetByID(auth.ID)
		if !okAuth || updated == nil {
			t.Fatalf("expected auth %s to remain registered", auth.ID)
		}
		if updated.Failed != 0 || updated.Success != 0 {
			t.Fatalf("unpaired canceled error recorded counters = (Success=%d, Failed=%d), want (0, 0)", updated.Success, updated.Failed)
		}
		select {
		case res := <-hook.results:
			t.Fatalf("unexpected conductor result for unpaired canceled error: %+v", res)
		default:
		}
	})
}
