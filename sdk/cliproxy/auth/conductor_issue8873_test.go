package auth

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type issue8873ResultHook struct {
	mu      sync.Mutex
	results []Result
	sigCh   chan Result
}

func (h *issue8873ResultHook) OnAuthRegistered(context.Context, *Auth) {}
func (h *issue8873ResultHook) OnAuthUpdated(context.Context, *Auth)    {}
func (h *issue8873ResultHook) OnResult(_ context.Context, r Result) {
	h.mu.Lock()
	h.results = append(h.results, r)
	h.mu.Unlock()
	if h.sigCh != nil {
		select {
		case h.sigCh <- r:
		default:
		}
	}
}

func (h *issue8873ResultHook) waitResult(t *testing.T) Result {
	t.Helper()
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	select {
	case res := <-h.sigCh:
		return res
	case <-timer.C:
		t.Fatal("timed out waiting for recorded Result")
		return Result{}
	}
}

func (h *issue8873ResultHook) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.results)
}

type issue8873Executor struct {
	provider  string
	calls     atomic.Int32
	streamFn  func(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, call int32) (*cliproxyexecutor.StreamResult, error)
	refreshFn func(ctx context.Context, auth *Auth) (*Auth, error)
}

func (e *issue8873Executor) Identifier() string { return e.provider }

func (*issue8873Executor) Execute(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, errors.New("not implemented")
}

func (e *issue8873Executor) ExecuteStream(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	call := e.calls.Add(1)
	return e.streamFn(ctx, auth, req, opts, call)
}

func (e *issue8873Executor) Refresh(ctx context.Context, auth *Auth) (*Auth, error) {
	if e.refreshFn != nil {
		return e.refreshFn(ctx, auth)
	}
	return auth.Clone(), nil
}

func (*issue8873Executor) CountTokens(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, errors.New("not implemented")
}

func (*issue8873Executor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, errors.New("not implemented")
}

type issue8873StatusRetryErr struct {
	status     int
	code       string
	msg        string
	retryAfter *time.Duration
}

func (e *issue8873StatusRetryErr) Error() string { return e.msg }
func (e *issue8873StatusRetryErr) StatusCode() int {
	return e.status
}
func (e *issue8873StatusRetryErr) ErrorCode() string { return e.code }
func (e *issue8873StatusRetryErr) RetryAfter() *time.Duration {
	return e.retryAfter
}

func registerIssue8873Auth(t *testing.T, manager *Manager, provider, model, token string) *Auth {
	t.Helper()
	auth := &Auth{
		ID:       "issue8873-auth-" + uuid.NewString(),
		Provider: provider,
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  token,
			"refresh_token": "rt-8873-initial",
		},
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(auth.ID, provider, []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
	saved, errReg := manager.Register(WithSkipPersist(context.Background()), auth)
	if errReg != nil {
		t.Fatalf("Register() error = %v", errReg)
	}
	return saved
}

func refreshIssue8873InFlight(ctx context.Context, auth *Auth, newToken string) (*Auth, error) {
	return RefreshExecutionAuth(ctx, auth, func(_ context.Context, latest *Auth) (*Auth, error) {
		cloned := latest.Clone()
		if cloned.Metadata == nil {
			cloned.Metadata = map[string]any{}
		}
		cloned.Metadata["access_token"] = newToken
		return cloned, nil
	})
}

func TestIssue8873_ExecuteStream_SyncsActiveAuthAfterBootstrapRefresh(t *testing.T) {
	t.Run("primary_bootstrap_refresh_then_429_applies_cooldown", func(t *testing.T) {
		const provider = "antigravity"
		model := "issue8873-bootstrap-429-" + uuid.NewString()
		hook := &issue8873ResultHook{sigCh: make(chan Result, 4)}
		manager := NewManager(nil, nil, hook)
		manager.SetRetryConfig(0, 0, 0)
		registered := registerIssue8873Auth(t, manager, provider, model, "at-initial")
		initialVersion := registered.CredentialVersion

		retryAfter := 45 * time.Second
		manager.RegisterExecutor(&issue8873Executor{
			provider: provider,
			streamFn: func(attemptCtx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options, _ int32) (*cliproxyexecutor.StreamResult, error) {
				ch := make(chan cliproxyexecutor.StreamChunk)
				go func() {
					defer close(ch)
					// Handshake on an unbuffered empty chunk so readStreamBootstrap is guaranteed
					// to be actively consuming Chunks after ExecuteStream has already returned.
					select {
					case ch <- cliproxyexecutor.StreamChunk{}:
					case <-attemptCtx.Done():
						return
					}
					if _, errRefresh := refreshIssue8873InFlight(attemptCtx, auth, "at-refreshed-bootstrap"); errRefresh != nil {
						ch <- cliproxyexecutor.StreamChunk{Err: errRefresh}
						return
					}
					ch <- cliproxyexecutor.StreamChunk{Err: &issue8873StatusRetryErr{
						status:     http.StatusTooManyRequests,
						msg:        "rate limited after bootstrap refresh",
						retryAfter: &retryAfter,
					}}
				}()
				return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
			},
		})

		streamRes, errStream := manager.ExecuteStream(context.Background(), []string{provider}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{Stream: true})
		_, finalErr := collectStreamResult(streamRes, errStream)
		if finalErr == nil {
			t.Fatal("ExecuteStream() error = nil, want 429 error")
		}

		res := hook.waitResult(t)
		if res.CredentialVersion != initialVersion+1 {
			t.Fatalf("recorded Result.CredentialVersion = %d, want %d", res.CredentialVersion, initialVersion+1)
		}
		if res.AccessToken != "at-refreshed-bootstrap" {
			t.Fatalf("recorded Result.AccessToken = %q, want %q", res.AccessToken, "at-refreshed-bootstrap")
		}

		current, ok := manager.GetByID(registered.ID)
		if !ok || current == nil {
			t.Fatalf("GetByID(%q) missing", registered.ID)
		}
		state := current.ModelStates[model]
		if state == nil || !state.Unavailable || state.NextRetryAfter.IsZero() {
			t.Fatalf("model state after post-refresh 429 = %+v, want active cooldown", state)
		}
		if current.Failed != 1 {
			t.Fatalf("auth.Failed = %d, want 1 (result must not be dropped as stale)", current.Failed)
		}
	})

	t.Run("primary_bootstrap_refresh_then_success_updates_credential_state", func(t *testing.T) {
		const provider = "antigravity"
		model := "issue8873-bootstrap-ok-" + uuid.NewString()
		hook := &issue8873ResultHook{sigCh: make(chan Result, 4)}
		manager := NewManager(nil, nil, hook)
		manager.SetRetryConfig(0, 0, 0)
		registered := registerIssue8873Auth(t, manager, provider, model, "at-initial")
		initialVersion := registered.CredentialVersion

		manager.RegisterExecutor(&issue8873Executor{
			provider: provider,
			streamFn: func(attemptCtx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options, _ int32) (*cliproxyexecutor.StreamResult, error) {
				ch := make(chan cliproxyexecutor.StreamChunk)
				go func() {
					defer close(ch)
					// Ensure readStreamBootstrap has started before triggering the refresh.
					select {
					case ch <- cliproxyexecutor.StreamChunk{}:
					case <-attemptCtx.Done():
						return
					}
					if _, errRefresh := refreshIssue8873InFlight(attemptCtx, auth, "at-refreshed-ok"); errRefresh != nil {
						ch <- cliproxyexecutor.StreamChunk{Err: errRefresh}
						return
					}
					ch <- cliproxyexecutor.StreamChunk{Payload: []byte("data: {\"type\":\"response.completed\"}\n\n")}
				}()
				return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
			},
		})

		streamRes, errStream := manager.ExecuteStream(context.Background(), []string{provider}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{Stream: true})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v, want nil", errStream)
		}
		for chunk := range streamRes.Chunks {
			if chunk.Err != nil {
				t.Fatalf("unexpected chunk error: %v", chunk.Err)
			}
		}

		res := hook.waitResult(t)
		if !res.Success || res.CredentialVersion != initialVersion+1 || res.AccessToken != "at-refreshed-ok" {
			t.Fatalf("recorded Result = {Success:%v Version:%d Token:%q}, want {true %d at-refreshed-ok}",
				res.Success, res.CredentialVersion, res.AccessToken, initialVersion+1)
		}

		current, ok := manager.GetByID(registered.ID)
		if !ok || current == nil {
			t.Fatalf("GetByID(%q) missing", registered.ID)
		}
		if current.Success != 1 || !current.InferenceVerified {
			t.Fatalf("auth state = (Success=%d, InferenceVerified=%v), want (1, true)", current.Success, current.InferenceVerified)
		}
	})

	t.Run("post_401_retry_bootstrap_refresh_then_503_applies_cooldown", func(t *testing.T) {
		const provider = "codex"
		model := "issue8873-retry-bootstrap-503-" + uuid.NewString()
		hook := &issue8873ResultHook{sigCh: make(chan Result, 4)}
		manager := NewManager(nil, nil, hook)
		manager.SetRetryConfig(0, 0, 0)
		registered := registerIssue8873Auth(t, manager, provider, model, "at-initial")
		initialVersion := registered.CredentialVersion

		manager.RegisterExecutor(&issue8873Executor{
			provider: provider,
			refreshFn: func(_ context.Context, auth *Auth) (*Auth, error) {
				cloned := auth.Clone()
				cloned.Metadata["access_token"] = "at-after-401-refresh"
				return cloned, nil
			},
			streamFn: func(attemptCtx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options, call int32) (*cliproxyexecutor.StreamResult, error) {
				if call == 1 {
					ch := make(chan cliproxyexecutor.StreamChunk, 1)
					ch <- cliproxyexecutor.StreamChunk{Err: &Error{HTTPStatus: http.StatusUnauthorized, Code: "unauthorized", Message: "token expired"}}
					close(ch)
					return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
				}
				ch := make(chan cliproxyexecutor.StreamChunk)
				go func() {
					defer close(ch)
					// Ensure retry readStreamBootstrap has started before triggering the refresh.
					select {
					case ch <- cliproxyexecutor.StreamChunk{}:
					case <-attemptCtx.Done():
						return
					}
					if _, errRefresh := refreshIssue8873InFlight(attemptCtx, auth, "at-after-retry-bootstrap-refresh"); errRefresh != nil {
						ch <- cliproxyexecutor.StreamChunk{Err: errRefresh}
						return
					}
					ch <- cliproxyexecutor.StreamChunk{Err: &issue8873StatusRetryErr{
						status: http.StatusServiceUnavailable,
						msg:    "upstream overloaded after retry bootstrap refresh",
					}}
				}()
				return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
			},
		})

		streamRes, errStream := manager.ExecuteStream(context.Background(), []string{provider}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{Stream: true})
		_, finalErr := collectStreamResult(streamRes, errStream)
		if finalErr == nil {
			t.Fatal("ExecuteStream() error = nil, want 503 error")
		}

		res := hook.waitResult(t)
		wantVersion := initialVersion + 2
		if res.CredentialVersion != wantVersion || res.AccessToken != "at-after-retry-bootstrap-refresh" {
			t.Fatalf("recorded Result = {Version:%d Token:%q}, want {%d at-after-retry-bootstrap-refresh}",
				res.CredentialVersion, res.AccessToken, wantVersion)
		}

		current, ok := manager.GetByID(registered.ID)
		if !ok || current == nil {
			t.Fatalf("GetByID(%q) missing", registered.ID)
		}
		state := current.ModelStates[model]
		if state == nil || !state.Unavailable || state.NextRetryAfter.IsZero() {
			t.Fatalf("model state after retry bootstrap 503 = %+v, want active cooldown", state)
		}
		if current.Failed != 1 {
			t.Fatalf("auth.Failed = %d, want 1", current.Failed)
		}
	})
}

func TestIssue8873_ExecuteStream_WrapStreamResolvesMidStreamRefreshedAuth(t *testing.T) {
	t.Run("mid_stream_refresh_then_429_applies_cooldown", func(t *testing.T) {
		const provider = "antigravity"
		model := "issue8873-midstream-429-" + uuid.NewString()
		hook := &issue8873ResultHook{sigCh: make(chan Result, 4)}
		manager := NewManager(nil, nil, hook)
		manager.SetRetryConfig(0, 0, 0)
		registered := registerIssue8873Auth(t, manager, provider, model, "at-initial")
		initialVersion := registered.CredentialVersion

		proceedContinuation := make(chan struct{})
		retryAfter := 45 * time.Second
		manager.RegisterExecutor(&issue8873Executor{
			provider: provider,
			streamFn: func(attemptCtx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options, _ int32) (*cliproxyexecutor.StreamResult, error) {
				ch := make(chan cliproxyexecutor.StreamChunk, 1)
				ch <- cliproxyexecutor.StreamChunk{Payload: []byte("data: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\n\n")}
				go func() {
					defer close(ch)
					<-proceedContinuation
					if _, errRefresh := refreshIssue8873InFlight(attemptCtx, auth, "at-continuation-refreshed"); errRefresh != nil {
						ch <- cliproxyexecutor.StreamChunk{Err: errRefresh}
						return
					}
					ch <- cliproxyexecutor.StreamChunk{Err: &issue8873StatusRetryErr{
						status:     http.StatusTooManyRequests,
						msg:        "rate limited on continuation leg",
						retryAfter: &retryAfter,
					}}
				}()
				return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
			},
		})

		streamRes, errStream := manager.ExecuteStream(context.Background(), []string{provider}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{Stream: true})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v, want nil", errStream)
		}

		firstChunk, okFirst := <-streamRes.Chunks
		if !okFirst || firstChunk.Err != nil || len(firstChunk.Payload) == 0 {
			t.Fatalf("first chunk = (%+v, ok=%v), want initial payload chunk", firstChunk, okFirst)
		}
		close(proceedContinuation)

		var sawErr error
		for chunk := range streamRes.Chunks {
			if chunk.Err != nil {
				sawErr = chunk.Err
			}
		}
		if sawErr == nil {
			t.Fatal("expected mid-stream 429 error chunk")
		}

		res := hook.waitResult(t)
		if res.CredentialVersion != initialVersion+1 || res.AccessToken != "at-continuation-refreshed" {
			t.Fatalf("recorded Result = {Version:%d Token:%q}, want {%d at-continuation-refreshed}",
				res.CredentialVersion, res.AccessToken, initialVersion+1)
		}

		current, ok := manager.GetByID(registered.ID)
		if !ok || current == nil {
			t.Fatalf("GetByID(%q) missing", registered.ID)
		}
		state := current.ModelStates[model]
		if state == nil || !state.Unavailable || state.NextRetryAfter.IsZero() {
			t.Fatalf("model state after mid-stream 429 = %+v, want active cooldown", state)
		}
		if current.Failed != 1 {
			t.Fatalf("auth.Failed = %d, want 1", current.Failed)
		}
	})

	t.Run("mid_stream_refresh_then_success_updates_credential_state", func(t *testing.T) {
		const provider = "antigravity"
		model := "issue8873-midstream-ok-" + uuid.NewString()
		hook := &issue8873ResultHook{sigCh: make(chan Result, 4)}
		manager := NewManager(nil, nil, hook)
		manager.SetRetryConfig(0, 0, 0)
		registered := registerIssue8873Auth(t, manager, provider, model, "at-initial")
		initialVersion := registered.CredentialVersion

		proceedContinuation := make(chan struct{})
		manager.RegisterExecutor(&issue8873Executor{
			provider: provider,
			streamFn: func(attemptCtx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options, _ int32) (*cliproxyexecutor.StreamResult, error) {
				ch := make(chan cliproxyexecutor.StreamChunk, 1)
				ch <- cliproxyexecutor.StreamChunk{Payload: []byte("data: {\"type\":\"response.output_text.delta\",\"delta\":\"leg1\"}\n\n")}
				go func() {
					defer close(ch)
					<-proceedContinuation
					if _, errRefresh := refreshIssue8873InFlight(attemptCtx, auth, "at-continuation-ok"); errRefresh != nil {
						ch <- cliproxyexecutor.StreamChunk{Err: errRefresh}
						return
					}
					ch <- cliproxyexecutor.StreamChunk{Payload: []byte("data: {\"type\":\"response.completed\"}\n\n")}
				}()
				return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
			},
		})

		streamRes, errStream := manager.ExecuteStream(context.Background(), []string{provider}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{Stream: true})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v, want nil", errStream)
		}
		if _, okFirst := <-streamRes.Chunks; !okFirst {
			t.Fatal("expected initial payload chunk")
		}
		close(proceedContinuation)
		for chunk := range streamRes.Chunks {
			if chunk.Err != nil {
				t.Fatalf("unexpected chunk error: %v", chunk.Err)
			}
		}

		res := hook.waitResult(t)
		if !res.Success || res.CredentialVersion != initialVersion+1 || res.AccessToken != "at-continuation-ok" {
			t.Fatalf("recorded Result = {Success:%v Version:%d Token:%q}, want {true %d at-continuation-ok}",
				res.Success, res.CredentialVersion, res.AccessToken, initialVersion+1)
		}

		current, ok := manager.GetByID(registered.ID)
		if !ok || current == nil {
			t.Fatalf("GetByID(%q) missing", registered.ID)
		}
		if current.Success != 1 || !current.InferenceVerified {
			t.Fatalf("auth state = (Success=%d, InferenceVerified=%v), want (1, true)", current.Success, current.InferenceVerified)
		}
	})

	t.Run("mid_stream_refresh_then_canceled_retry_after_records_cooldown", func(t *testing.T) {
		const provider = "antigravity"
		model := "issue8873-midstream-cancel-ra-" + uuid.NewString()
		hook := &issue8873ResultHook{sigCh: make(chan Result, 4)}
		manager := NewManager(nil, nil, hook)
		manager.SetRetryConfig(0, 0, 0)
		registered := registerIssue8873Auth(t, manager, provider, model, "at-initial")
		initialVersion := registered.CredentialVersion

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		proceedContinuation := make(chan struct{})
		refreshedErrCh := make(chan error, 1)
		retryAfter := 45 * time.Second
		manager.RegisterExecutor(&issue8873Executor{
			provider: provider,
			streamFn: func(attemptCtx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options, _ int32) (*cliproxyexecutor.StreamResult, error) {
				ch := make(chan cliproxyexecutor.StreamChunk, 1)
				ch <- cliproxyexecutor.StreamChunk{Payload: []byte("data: {\"type\":\"response.output_text.delta\",\"delta\":\"leg1\"}\n\n")}
				go func() {
					defer close(ch)
					<-proceedContinuation
					_, errRefresh := refreshIssue8873InFlight(attemptCtx, auth, "at-continuation-canceled")
					refreshedErrCh <- errRefresh
					if errRefresh != nil {
						ch <- cliproxyexecutor.StreamChunk{Err: errRefresh}
						return
					}
					<-attemptCtx.Done()
					ch <- cliproxyexecutor.StreamChunk{Err: &issue8873StatusRetryErr{
						status:     http.StatusTooManyRequests,
						msg:        "rate limited on canceled continuation",
						retryAfter: &retryAfter,
					}}
				}()
				return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
			},
		})

		streamRes, errStream := manager.ExecuteStream(ctx, []string{provider}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{Stream: true})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v, want nil", errStream)
		}
		if _, okFirst := <-streamRes.Chunks; !okFirst {
			t.Fatal("expected initial payload chunk")
		}
		close(proceedContinuation)
		if errRefresh := <-refreshedErrCh; errRefresh != nil {
			t.Fatalf("refreshIssue8873InFlight() error = %v", errRefresh)
		}
		cancel()
		for range streamRes.Chunks {
		}

		res := hook.waitResult(t)
		if res.CredentialVersion != initialVersion+1 || res.AccessToken != "at-continuation-canceled" {
			t.Fatalf("recorded Result = {Version:%d Token:%q}, want {%d at-continuation-canceled}",
				res.CredentialVersion, res.AccessToken, initialVersion+1)
		}

		current, ok := manager.GetByID(registered.ID)
		if !ok || current == nil {
			t.Fatalf("GetByID(%q) missing", registered.ID)
		}
		state := current.ModelStates[model]
		if state == nil || !state.Unavailable || state.NextRetryAfter.IsZero() {
			t.Fatalf("model state after canceled post-refresh 429 = %+v, want active cooldown", state)
		}
	})
}

func TestIssue8873_ExecuteStream_CanceledPrimaryBootstrapDoesNotRecordEmptyStreamCooldown(t *testing.T) {
	t.Run("client_cancel_closes_primary_bootstrap_channel_without_error", func(t *testing.T) {
		const provider = "antigravity"
		model := "issue8873-cancel-bootstrap-closed-" + uuid.NewString()
		hook := &issue8873ResultHook{sigCh: make(chan Result, 4)}
		manager := NewManager(nil, nil, hook)
		manager.SetRetryConfig(0, 0, 0)
		registered := registerIssue8873Auth(t, manager, provider, model, "at-healthy")

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		manager.RegisterExecutor(&issue8873Executor{
			provider: provider,
			streamFn: func(_ context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options, _ int32) (*cliproxyexecutor.StreamResult, error) {
				// Simulate the executor observing client cancellation and closing Chunks
				// without sending an error chunk before readStreamBootstrap selects.
				ch := make(chan cliproxyexecutor.StreamChunk)
				cancel()
				close(ch)
				return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
			},
		})

		_, errStream := manager.ExecuteStream(ctx, []string{provider}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{Stream: true})
		if !errors.Is(errStream, context.Canceled) {
			t.Fatalf("ExecuteStream() error = %v, want context.Canceled (must not synthesize empty_stream)", errStream)
		}
		if got := hook.count(); got != 0 {
			t.Fatalf("recorded results count = %d, want 0 on plain client cancellation", got)
		}

		current, ok := manager.GetByID(registered.ID)
		if !ok || current == nil {
			t.Fatalf("GetByID(%q) missing", registered.ID)
		}
		if current.Unavailable || current.Failed != 0 {
			t.Fatalf("auth state = (Unavailable=%v Failed=%d), want healthy credential without cooldown", current.Unavailable, current.Failed)
		}
		if state := current.ModelStates[model]; state != nil && (state.Unavailable || !state.NextRetryAfter.IsZero()) {
			t.Fatalf("model state = %+v, want no empty_stream cooldown", state)
		}
	})

	t.Run("control_uncanceled_empty_stream_still_cools_down", func(t *testing.T) {
		const provider = "antigravity"
		model := "issue8873-uncanceled-empty-" + uuid.NewString()
		hook := &issue8873ResultHook{sigCh: make(chan Result, 4)}
		manager := NewManager(nil, nil, hook)
		manager.SetRetryConfig(0, 0, 0)
		registered := registerIssue8873Auth(t, manager, provider, model, "at-healthy")

		manager.RegisterExecutor(&issue8873Executor{
			provider: provider,
			streamFn: func(_ context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options, _ int32) (*cliproxyexecutor.StreamResult, error) {
				ch := make(chan cliproxyexecutor.StreamChunk)
				close(ch)
				return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
			},
		})

		streamRes, errStream := manager.ExecuteStream(context.Background(), []string{provider}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{Stream: true})
		_, finalErr := collectStreamResult(streamRes, errStream)
		var authErr *Error
		if !errors.As(finalErr, &authErr) || authErr.Code != "empty_stream" {
			t.Fatalf("ExecuteStream() error = %v, want *Error{Code: empty_stream}", finalErr)
		}

		res := hook.waitResult(t)
		if res.Error == nil || res.Error.Code != "empty_stream" {
			t.Fatalf("recorded Result.Error = %+v, want Code=empty_stream", res.Error)
		}

		current, ok := manager.GetByID(registered.ID)
		if !ok || current == nil {
			t.Fatalf("GetByID(%q) missing", registered.ID)
		}
		state := current.ModelStates[model]
		if state == nil || !state.Unavailable || state.NextRetryAfter.IsZero() {
			t.Fatalf("model state after uncanceled empty_stream = %+v, want active cooldown", state)
		}
	})

	t.Run("control_canceled_primary_bootstrap_with_tos_violation_still_disables_auth", func(t *testing.T) {
		const provider = "antigravity"
		model := "issue8873-cancel-tos-" + uuid.NewString()
		hook := &issue8873ResultHook{sigCh: make(chan Result, 4)}
		manager := NewManager(nil, nil, hook)
		manager.SetRetryConfig(0, 0, 0)
		registered := registerIssue8873Auth(t, manager, provider, model, "at-tos")

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		manager.RegisterExecutor(&issue8873Executor{
			provider: provider,
			streamFn: func(_ context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options, _ int32) (*cliproxyexecutor.StreamResult, error) {
				ch := make(chan cliproxyexecutor.StreamChunk, 1)
				cancel()
				ch <- cliproxyexecutor.StreamChunk{Err: &issue8816TypedTOSError{msg: "TOS_VIOLATION", appealURL: "https://support.google.com/appeal/8873"}}
				close(ch)
				return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
			},
		})

		_, errStream := manager.ExecuteStream(ctx, []string{provider}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{Stream: true})
		if !errors.Is(errStream, context.Canceled) {
			t.Fatalf("ExecuteStream() error = %v, want context.Canceled", errStream)
		}

		_ = hook.waitResult(t)
		current, ok := manager.GetByID(registered.ID)
		if !ok || current == nil {
			t.Fatalf("GetByID(%q) missing", registered.ID)
		}
		if !current.Disabled || current.Status != StatusDisabled || current.StatusMessage != "tos_violation" {
			t.Fatalf("auth state = (disabled=%v status=%q msg=%q), want disabled/tos_violation",
				current.Disabled, current.Status, current.StatusMessage)
		}
	})
}
