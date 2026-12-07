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
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

type issue8816TypedTOSError struct {
	msg       string
	appealURL string
}

func (e *issue8816TypedTOSError) Error() string              { return e.msg }
func (*issue8816TypedTOSError) StatusCode() int              { return http.StatusForbidden }
func (*issue8816TypedTOSError) IsCredentialScoped() bool     { return true }
func (*issue8816TypedTOSError) IsRequestStop() bool          { return true }
func (*issue8816TypedTOSError) IsTerminalTOSViolation() bool { return true }
func (*issue8816TypedTOSError) ErrorCode() string            { return "tos_violation" }
func (e *issue8816TypedTOSError) TOSAppealMetadata() map[string]string {
	if e.appealURL == "" {
		return nil
	}
	return map[string]string{"tos_appeal_url": e.appealURL}
}

type issue8816RevokedGrantError struct{}

func (issue8816RevokedGrantError) Error() string            { return "invalid_grant" }
func (issue8816RevokedGrantError) StatusCode() int          { return http.StatusUnauthorized }
func (issue8816RevokedGrantError) IsCredentialScoped() bool { return true }
func (issue8816RevokedGrantError) Unwrap() error {
	return antigravity.TerminalOAuthGrantError("invalid_grant")
}

type issue8816CancelExecutor struct {
	provider  string
	cancel    context.CancelFunc
	err       error
	midStream bool
}

func (e *issue8816CancelExecutor) Identifier() string { return e.provider }

func (e *issue8816CancelExecutor) Execute(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	e.cancel()
	return cliproxyexecutor.Response{}, e.err
}

func (e *issue8816CancelExecutor) ExecuteStream(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	if !e.midStream {
		e.cancel()
		return nil, e.err
	}
	chunks := make(chan cliproxyexecutor.StreamChunk, 2)
	chunks <- cliproxyexecutor.StreamChunk{Payload: []byte(`{"type":"response.created"}`)}
	go func() {
		e.cancel()
		chunks <- cliproxyexecutor.StreamChunk{Err: e.err}
		close(chunks)
	}()
	return &cliproxyexecutor.StreamResult{Chunks: chunks}, nil
}

func (*issue8816CancelExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) {
	return auth, nil
}

func (*issue8816CancelExecutor) CountTokens(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, errors.New("not implemented")
}

func (*issue8816CancelExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, errors.New("not implemented")
}

func TestIssue8816_RecordCanceledUpstreamTerminalErrors(t *testing.T) {
	rawAntigravity403TOS := &Error{
		HTTPStatus: http.StatusForbidden,
		Message:    `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION","metadata":{"appeal_url":"https://support.google.com/appeal/8816"}}]}}`,
	}

	cases := []struct {
		name              string
		mode              string // "stream_start", "mid_stream", "execute"
		err               error
		wantDisabledTOS   bool
		wantSignInRevoked bool
		wantUnavailable   bool
	}{
		{
			name:            "stream_start_403_typed_TOS_VIOLATION",
			mode:            "stream_start",
			err:             &issue8816TypedTOSError{msg: "TOS_VIOLATION", appealURL: "https://support.google.com/appeal/typed"},
			wantDisabledTOS: true,
		},
		{
			name:            "mid_stream_403_raw_TOS_VIOLATION",
			mode:            "mid_stream",
			err:             rawAntigravity403TOS,
			wantDisabledTOS: true,
		},
		{
			name:            "execute_403_typed_TOS_VIOLATION",
			mode:            "execute",
			err:             &issue8816TypedTOSError{msg: "TOS_VIOLATION", appealURL: "https://support.google.com/appeal/exec"},
			wantDisabledTOS: true,
		},
		{
			name:              "stream_start_401_revoked_grant",
			mode:              "stream_start",
			err:               issue8816RevokedGrantError{},
			wantSignInRevoked: true,
		},
		{
			name:              "mid_stream_401_revoked_grant",
			mode:              "mid_stream",
			err:               issue8816RevokedGrantError{},
			wantSignInRevoked: true,
		},
		{
			name:              "execute_401_revoked_grant",
			mode:              "execute",
			err:               issue8816RevokedGrantError{},
			wantSignInRevoked: true,
		},
		{
			name:            "stream_start_401_generic_invalid_grant",
			mode:            "stream_start",
			err:             &Error{HTTPStatus: http.StatusUnauthorized, Message: "invalid_grant"},
			wantUnavailable: true,
		},
		{
			name: "stream_start_plain_context_canceled_ignored",
			mode: "stream_start",
			err:  context.Canceled,
		},
		{
			name: "mid_stream_plain_context_canceled_ignored",
			mode: "mid_stream",
			err:  context.Canceled,
		},
		{
			name:            "buffered_payload_blocked_with_queued_403_TOS_VIOLATION_then_cancel",
			mode:            "buffered_payload_blocked",
			err:             &issue8816TypedTOSError{msg: "TOS_VIOLATION", appealURL: "https://support.google.com/appeal/buffered"},
			wantDisabledTOS: true,
		},
		{
			name:              "buffered_payload_blocked_with_queued_401_revoked_grant_then_cancel",
			mode:              "buffered_payload_blocked",
			err:               issue8816RevokedGrantError{},
			wantSignInRevoked: true,
		},
		{
			name:            "remaining_payload_blocked_with_queued_403_TOS_VIOLATION_then_cancel",
			mode:            "remaining_payload_blocked",
			err:             &issue8816TypedTOSError{msg: "TOS_VIOLATION", appealURL: "https://support.google.com/appeal/remaining"},
			wantDisabledTOS: true,
		},
		{
			name:            "stream_start_400_structured_oauth_invalid_grant",
			mode:            "stream_start",
			err:             &Error{HTTPStatus: http.StatusBadRequest, Message: `{"error":"invalid_grant","error_description":"Token has been expired or revoked."}`},
			wantUnavailable: true,
		},
		{
			name: "stream_start_400_validation_error_mentioning_invalid_grant_ignored",
			mode: "stream_start",
			err:  &Error{HTTPStatus: http.StatusBadRequest, Message: `unknown field "invalid_grant"`},
		},
		{
			name: "execute_400_json_validation_error_mentioning_invalid_grant_ignored",
			mode: "execute",
			err:  &Error{HTTPStatus: http.StatusBadRequest, Message: `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"unknown field \"invalid_grant\""}}`},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)

			model := "issue8816-model-" + uuid.NewString()
			auth := &Auth{
				ID:       "issue8816-auth-" + uuid.NewString(),
				Provider: "antigravity",
				Status:   StatusActive,
				Metadata: map[string]any{
					"access_token":  "at-8816",
					"refresh_token": "rt-revoked-8816",
				},
			}
			manager := NewManager(nil, nil, nil)
			manager.SetRetryConfig(0, 0, 0)
			manager.RegisterExecutor(&issue8816CancelExecutor{
				provider:  "antigravity",
				cancel:    cancel,
				err:       tc.err,
				midStream: tc.mode == "mid_stream",
			})
			reg := registry.GetGlobalRegistry()
			reg.RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: model}})
			t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
			if _, errReg := manager.Register(context.Background(), auth); errReg != nil {
				t.Fatalf("Register() error = %v", errReg)
			}

			switch tc.mode {
			case "execute":
				_, errExec := manager.Execute(ctx, []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
				if !errors.Is(errExec, context.Canceled) {
					t.Fatalf("Execute() error = %v, want context.Canceled", errExec)
				}
			case "stream_start":
				_, errStream := manager.ExecuteStream(ctx, []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
				if !errors.Is(errStream, context.Canceled) {
					t.Fatalf("ExecuteStream() error = %v, want context.Canceled", errStream)
				}
			case "mid_stream":
				// Pre-queue the terminal chunk on remaining and cancel ctx before
				// wrapStreamResultWithCancel enters its non-blocking remaining select
				// so emit deterministically runs with ctx.Err() != nil.
				cancel()
				remaining := make(chan cliproxyexecutor.StreamChunk, 1)
				remaining <- cliproxyexecutor.StreamChunk{Err: tc.err}
				close(remaining)
				streamRes := manager.wrapStreamResultWithCancel(
					ctx,
					auth,
					"antigravity",
					model,
					model,
					nil,
					nil,
					remaining,
					OAuthModelAliasResult{},
					false,
					cliproxyexecutor.Options{},
					manager.nextExecutionSeq(),
					nil,
				)
				for range streamRes.Chunks {
				}
			case "buffered_payload_blocked":
				// First payload chunk is in buffered and cannot be delivered because
				// no downstream reader consumes out before cancel(); the terminal
				// error is already queued in remaining.
				remaining := make(chan cliproxyexecutor.StreamChunk, 1)
				remaining <- cliproxyexecutor.StreamChunk{Err: tc.err}
				close(remaining)
				streamRes := manager.wrapStreamResultWithCancel(
					ctx,
					auth,
					"antigravity",
					model,
					model,
					nil,
					[]cliproxyexecutor.StreamChunk{{Payload: []byte(`{"type":"response.created"}`)}},
					remaining,
					OAuthModelAliasResult{},
					false,
					cliproxyexecutor.Options{},
					manager.nextExecutionSeq(),
					nil,
				)
				cancel()
				for range streamRes.Chunks {
				}
			case "remaining_payload_blocked":
				// Payload chunk followed by terminal error both queued in remaining;
				// downstream never reads before cancel() so emit(payload) fails on
				// ctx.Done() and drainCanceledRemaining must record the queued error.
				remaining := make(chan cliproxyexecutor.StreamChunk, 2)
				remaining <- cliproxyexecutor.StreamChunk{Payload: []byte(`{"type":"response.created"}`)}
				remaining <- cliproxyexecutor.StreamChunk{Err: tc.err}
				close(remaining)
				streamRes := manager.wrapStreamResultWithCancel(
					ctx,
					auth,
					"antigravity",
					model,
					model,
					nil,
					nil,
					remaining,
					OAuthModelAliasResult{},
					false,
					cliproxyexecutor.Options{},
					manager.nextExecutionSeq(),
					nil,
				)
				cancel()
				for range streamRes.Chunks {
				}
			}

			current, ok := manager.GetByID(auth.ID)
			if !ok || current == nil {
				t.Fatalf("GetByID(%q) returned missing auth", auth.ID)
			}

			if tc.wantDisabledTOS {
				if !current.Disabled || current.Status != StatusDisabled || current.StatusMessage != "tos_violation" {
					t.Fatalf("auth state = (disabled=%v status=%q statusMsg=%q), want disabled/tos_violation",
						current.Disabled, current.Status, current.StatusMessage)
				}
				return
			}
			if tc.wantSignInRevoked {
				if !current.RequiresSignIn || current.RejectedRefreshToken != "rt-revoked-8816" {
					t.Fatalf("auth state = (requiresSignIn=%v rejectedRT=%q), want (true, rt-revoked-8816)",
						current.RequiresSignIn, current.RejectedRefreshToken)
				}
				return
			}
			if tc.wantUnavailable {
				if !current.Unavailable && current.RejectedAccessToken != "at-8816" {
					t.Fatalf("auth state = (unavailable=%v rejectedAT=%q), want recorded invalid_grant failure",
						current.Unavailable, current.RejectedAccessToken)
				}
				return
			}
			if current.Disabled || current.Unavailable || current.RequiresSignIn || current.Status != StatusActive {
				t.Fatalf("plain cancellation polluted auth state: disabled=%v unavailable=%v requiresSignIn=%v status=%q",
					current.Disabled, current.Unavailable, current.RequiresSignIn, current.Status)
			}
		})
	}
}

type issue8816ResultCollectorHook struct {
	NoopHook
	mu      sync.Mutex
	results []Result
	sigCh   chan Result
}

func (h *issue8816ResultCollectorHook) OnResult(_ context.Context, res Result) {
	h.mu.Lock()
	h.results = append(h.results, res)
	h.mu.Unlock()
	select {
	case h.sigCh <- res:
	default:
	}
}

func (h *issue8816ResultCollectorHook) snapshot() []Result {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]Result, len(h.results))
	copy(out, h.results)
	return out
}

type issue8816BootstrapCancelExecutor struct {
	provider          string
	refreshOnFirst401 bool
	returnCancelErr   bool
	calls             atomic.Int32
	cancel            context.CancelFunc
	chunks            chan cliproxyexecutor.StreamChunk
}

func (e *issue8816BootstrapCancelExecutor) Identifier() string { return e.provider }

func (*issue8816BootstrapCancelExecutor) Execute(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, errors.New("not implemented")
}

func (e *issue8816BootstrapCancelExecutor) ExecuteStream(_ context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	call := e.calls.Add(1)
	if e.refreshOnFirst401 && call == 1 {
		return nil, &Error{HTTPStatus: http.StatusUnauthorized, Message: "expired access token"}
	}
	// Cancel before sending any chunk on e.chunks so either ExecuteStream or
	// readStreamBootstrap exits with context.Canceled while the producer
	// delivers the terminal error afterward.
	e.cancel()
	if e.returnCancelErr {
		return &cliproxyexecutor.StreamResult{Chunks: e.chunks}, context.Canceled
	}
	return &cliproxyexecutor.StreamResult{Chunks: e.chunks}, nil
}

func (*issue8816BootstrapCancelExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) {
	cloned := auth.Clone()
	if cloned.Metadata == nil {
		cloned.Metadata = map[string]any{}
	}
	cloned.Metadata["access_token"] = "at-refreshed-8816"
	return cloned, nil
}

func (*issue8816BootstrapCancelExecutor) CountTokens(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, errors.New("not implemented")
}

func (*issue8816BootstrapCancelExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, errors.New("not implemented")
}

func TestIssue8816_BootstrapCancelDrainsLateTerminalErrors(t *testing.T) {
	cases := []struct {
		name              string
		refreshOnFirst401 bool
		returnCancelErr   bool
		lateErr           error
		wantDisabledTOS   bool
		wantSignInRevoked bool
	}{
		{
			name:            "initial_bootstrap_cancel_then_late_403_TOS_VIOLATION",
			lateErr:         &issue8816TypedTOSError{msg: "TOS_VIOLATION", appealURL: "https://support.google.com/appeal/bootstrap"},
			wantDisabledTOS: true,
		},
		{
			name:              "refresh_retry_bootstrap_cancel_then_late_401_revoked_grant",
			refreshOnFirst401: true,
			lateErr:           issue8816RevokedGrantError{},
			wantSignInRevoked: true,
		},
		{
			name:              "refresh_retry_returns_stream_and_cancel_err_then_late_403_TOS_VIOLATION",
			refreshOnFirst401: true,
			returnCancelErr:   true,
			lateErr:           &issue8816TypedTOSError{msg: "TOS_VIOLATION", appealURL: "https://support.google.com/appeal/retry-err"},
			wantDisabledTOS:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			model := "issue8816-bootstrap-" + uuid.NewString()
			auth := &Auth{
				ID:       "issue8816-bootstrap-auth-" + uuid.NewString(),
				Provider: "antigravity",
				Status:   StatusActive,
				Metadata: map[string]any{
					"access_token":  "at-8816",
					"refresh_token": "rt-revoked-8816",
				},
			}
			hook := &issue8816ResultCollectorHook{sigCh: make(chan Result, 4)}
			manager := NewManager(nil, nil, hook)
			manager.SetRetryConfig(0, 0, 0)
			chunks := make(chan cliproxyexecutor.StreamChunk)
			manager.RegisterExecutor(&issue8816BootstrapCancelExecutor{
				provider:          "antigravity",
				refreshOnFirst401: tc.refreshOnFirst401,
				returnCancelErr:   tc.returnCancelErr,
				cancel:            cancel,
				chunks:            chunks,
			})
			reg := registry.GetGlobalRegistry()
			reg.RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: model}})
			t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
			if _, errReg := manager.Register(context.Background(), auth); errReg != nil {
				t.Fatalf("Register() error = %v", errReg)
			}

			_, errStream := manager.ExecuteStream(ctx, []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
			if !errors.Is(errStream, context.Canceled) {
				t.Fatalf("ExecuteStream() error = %v, want context.Canceled", errStream)
			}

			// Deliver the terminal error after bootstrap has already returned context.Canceled.
			chunks <- cliproxyexecutor.StreamChunk{Err: tc.lateErr}
			close(chunks)

			timer := time.NewTimer(5 * time.Second)
			defer timer.Stop()
			select {
			case <-hook.sigCh:
			case <-timer.C:
				t.Fatal("timed out waiting for late bootstrap terminal error to be recorded")
			}

			current, ok := manager.GetByID(auth.ID)
			if !ok || current == nil {
				t.Fatalf("GetByID(%q) missing auth", auth.ID)
			}
			if tc.wantDisabledTOS && (!current.Disabled || current.Status != StatusDisabled || current.StatusMessage != "tos_violation") {
				t.Fatalf("auth state = (disabled=%v status=%q statusMsg=%q), want disabled/tos_violation",
					current.Disabled, current.Status, current.StatusMessage)
			}
			if tc.wantSignInRevoked && (!current.RequiresSignIn || current.RejectedRefreshToken != "rt-revoked-8816") {
				t.Fatalf("auth state = (requiresSignIn=%v rejectedRT=%q), want (true, rt-revoked-8816)",
					current.RequiresSignIn, current.RejectedRefreshToken)
			}
		})
	}
}

type issue8816RetryAfterErr struct {
	retryAfter time.Duration
}

func (*issue8816RetryAfterErr) Error() string                { return "rate limited" }
func (*issue8816RetryAfterErr) StatusCode() int              { return http.StatusTooManyRequests }
func (e *issue8816RetryAfterErr) RetryAfter() *time.Duration { return &e.retryAfter }

func TestIssue8816_PostTerminalSuccessAndLateCanceledErrorRecordSingleOutcome(t *testing.T) {
	t.Run("terminal_error_before_delivery_ack_wins_single_outcome_and_disables_auth", func(t *testing.T) {
		baseCtx, cancel := context.WithCancel(context.Background())
		defer cancel()
		ctx, markDelivery := coreusage.WithStreamDelivery(baseCtx)
		_ = coreusage.SupportStreamDelivery(ctx)

		model := "issue8816-terminal-wins-" + uuid.NewString()
		auth := &Auth{
			ID:       "issue8816-terminal-wins-auth-" + uuid.NewString(),
			Provider: "antigravity",
			Status:   StatusActive,
			Metadata: map[string]any{"access_token": "at-8816"},
		}
		hook := &issue8816ResultCollectorHook{sigCh: make(chan Result, 4)}
		manager := NewManager(nil, nil, hook)
		if _, errReg := manager.Register(context.Background(), auth); errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}

		remaining := make(chan cliproxyexecutor.StreamChunk)
		execSeq := manager.nextExecutionSeq()
		streamRes := manager.wrapStreamResultWithCancel(
			ctx,
			auth,
			"antigravity",
			model,
			model,
			nil,
			[]cliproxyexecutor.StreamChunk{{Payload: []byte(`{"type":"response.completed"}`)}},
			remaining,
			OAuthModelAliasResult{},
			false,
			cliproxyexecutor.Options{},
			execSeq,
			nil,
		)

		if _, ok := <-streamRes.Chunks; !ok {
			t.Fatal("expected completed payload chunk before cancel")
		}
		cancel()
		for range streamRes.Chunks {
		}

		// Deliver confirmed TOS_VIOLATION while post-terminal delivery reconciliation
		// is still awaiting markDelivery(nil), then release markDelivery(nil).
		remaining <- cliproxyexecutor.StreamChunk{Err: &issue8816TypedTOSError{msg: "TOS_VIOLATION", appealURL: "https://support.google.com/appeal/wins"}}
		close(remaining)

		timer := time.NewTimer(5 * time.Second)
		defer timer.Stop()
		select {
		case <-hook.sigCh:
		case <-timer.C:
			t.Fatal("timed out waiting for terminal TOS_VIOLATION outcome")
		}
		markDelivery(nil)

		results := hook.snapshot()
		if len(results) != 1 || results[0].Success || results[0].ExecutionSeq != execSeq {
			t.Fatalf("recorded outcomes = %+v, want exactly 1 failure on seq %d", results, execSeq)
		}
		current, ok := manager.GetByID(auth.ID)
		if !ok || current == nil || !current.Disabled || current.Status != StatusDisabled || current.StatusMessage != "tos_violation" {
			t.Fatalf("auth state = %+v, want disabled/tos_violation", current)
		}
		if current.Success+current.Failed != 1 || current.Failed != 1 {
			t.Fatalf("request counters = (success=%d failed=%d), want (0, 1)", current.Success, current.Failed)
		}
	})

	t.Run("late_non_terminal_retry_after_after_success_ignored_single_outcome", func(t *testing.T) {
		baseCtx, cancel := context.WithCancel(context.Background())
		defer cancel()
		ctx, markDelivery := coreusage.WithStreamDelivery(baseCtx)
		_ = coreusage.SupportStreamDelivery(ctx)

		model := "issue8816-late-429-" + uuid.NewString()
		auth := &Auth{
			ID:       "issue8816-late-429-auth-" + uuid.NewString(),
			Provider: "antigravity",
			Status:   StatusActive,
			Metadata: map[string]any{"access_token": "at-8816"},
		}
		hook := &issue8816ResultCollectorHook{sigCh: make(chan Result, 4)}
		manager := NewManager(nil, nil, hook)
		if _, errReg := manager.Register(context.Background(), auth); errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}

		remaining := make(chan cliproxyexecutor.StreamChunk)
		streamRes := manager.wrapStreamResultWithCancel(
			ctx,
			auth,
			"antigravity",
			model,
			model,
			nil,
			[]cliproxyexecutor.StreamChunk{{Payload: []byte(`{"type":"response.completed"}`)}},
			remaining,
			OAuthModelAliasResult{},
			false,
			cliproxyexecutor.Options{},
			manager.nextExecutionSeq(),
			nil,
		)

		if _, ok := <-streamRes.Chunks; !ok {
			t.Fatal("expected completed payload chunk before cancel")
		}
		markDelivery(nil)
		cancel()
		for range streamRes.Chunks {
		}

		timer := time.NewTimer(5 * time.Second)
		defer timer.Stop()
		select {
		case <-hook.sigCh:
		case <-timer.C:
			t.Fatal("timed out waiting for post-terminal success outcome")
		}

		remaining <- cliproxyexecutor.StreamChunk{Err: &issue8816RetryAfterErr{retryAfter: time.Minute}}
		remaining <- cliproxyexecutor.StreamChunk{}
		close(remaining)

		results := hook.snapshot()
		if len(results) != 1 || !results[0].Success {
			t.Fatalf("recorded outcomes = %+v, want exactly 1 success", results)
		}
		current, ok := manager.GetByID(auth.ID)
		if !ok || current == nil || current.Disabled || current.Status != StatusActive {
			t.Fatalf("auth state = %+v, want active", current)
		}
		if current.Success+current.Failed != 1 || current.Success != 1 {
			t.Fatalf("request counters = (success=%d failed=%d), want (1, 0)", current.Success, current.Failed)
		}
	})

	t.Run("late_confirmed_terminal_error_after_success_updates_credential_state_without_double_counting", func(t *testing.T) {
		lateCases := []struct {
			name              string
			err               error
			wantDisabledTOS   bool
			wantSignInRevoked bool
		}{
			{
				name:            "403_TOS_VIOLATION",
				err:             &issue8816TypedTOSError{msg: "TOS_VIOLATION", appealURL: "https://support.google.com/appeal/late"},
				wantDisabledTOS: true,
			},
			{
				name:              "401_revoked_grant",
				err:               issue8816RevokedGrantError{},
				wantSignInRevoked: true,
			},
		}

		for _, ltc := range lateCases {
			t.Run(ltc.name, func(t *testing.T) {
				baseCtx, cancel := context.WithCancel(context.Background())
				defer cancel()
				ctx, markDelivery := coreusage.WithStreamDelivery(baseCtx)
				_ = coreusage.SupportStreamDelivery(ctx)

				model := "issue8816-late-state-" + uuid.NewString()
				auth := &Auth{
					ID:       "issue8816-late-state-auth-" + uuid.NewString(),
					Provider: "antigravity",
					Status:   StatusActive,
					Metadata: map[string]any{
						"access_token":  "at-8816",
						"refresh_token": "rt-revoked-8816",
					},
				}
				hook := &issue8816ResultCollectorHook{sigCh: make(chan Result, 4)}
				manager := NewManager(nil, nil, hook)
				if _, errReg := manager.Register(context.Background(), auth); errReg != nil {
					t.Fatalf("Register() error = %v", errReg)
				}

				remaining := make(chan cliproxyexecutor.StreamChunk)
				execSeq := manager.nextExecutionSeq()
				streamRes := manager.wrapStreamResultWithCancel(
					ctx,
					auth,
					"antigravity",
					model,
					model,
					nil,
					[]cliproxyexecutor.StreamChunk{{Payload: []byte(`{"type":"response.completed"}`)}},
					remaining,
					OAuthModelAliasResult{},
					false,
					cliproxyexecutor.Options{},
					execSeq,
					nil,
				)

				if _, ok := <-streamRes.Chunks; !ok {
					t.Fatal("expected completed payload chunk before cancel")
				}
				markDelivery(nil)
				cancel()
				for range streamRes.Chunks {
				}

				timer := time.NewTimer(5 * time.Second)
				defer timer.Stop()
				select {
				case <-hook.sigCh:
				case <-timer.C:
					t.Fatal("timed out waiting for post-terminal success outcome")
				}

				// Send the late confirmed terminal error followed by an unbuffered
				// barrier chunk so MarkResult finishes before we inspect auth state.
				remaining <- cliproxyexecutor.StreamChunk{Err: ltc.err}
				remaining <- cliproxyexecutor.StreamChunk{}
				close(remaining)

				results := hook.snapshot()
				if len(results) != 1 || !results[0].Success || results[0].ExecutionSeq != execSeq {
					t.Fatalf("recorded outcomes = %+v, want exactly 1 OnResult success(seq=%d)", results, execSeq)
				}
				current, ok := manager.GetByID(auth.ID)
				if !ok || current == nil {
					t.Fatalf("GetByID(%q) missing auth", auth.ID)
				}
				if current.Success+current.Failed != 1 || current.Success != 1 || current.Failed != 0 {
					t.Fatalf("request counters = (success=%d failed=%d), want (1, 0)", current.Success, current.Failed)
				}
				if ltc.wantDisabledTOS && (!current.Disabled || current.Status != StatusDisabled || current.StatusMessage != "tos_violation") {
					t.Fatalf("auth state = %+v, want disabled/tos_violation", current)
				}
				if ltc.wantSignInRevoked && (!current.RequiresSignIn || current.RejectedRefreshToken != "rt-revoked-8816") {
					t.Fatalf("auth state = (requiresSignIn=%v rejectedRT=%q), want (true, rt-revoked-8816)",
						current.RequiresSignIn, current.RejectedRefreshToken)
				}
			})
		}
	})

	t.Run("home_ephemeral_late_confirmed_terminal_error_after_success_reports_failure_without_duplicate_on_result", func(t *testing.T) {
		lateCases := []struct {
			name       string
			err        error
			wantStatus int
		}{
			{
				name:       "403_TOS_VIOLATION",
				err:        &issue8816TypedTOSError{msg: "TOS_VIOLATION", appealURL: "https://support.google.com/appeal/home-late"},
				wantStatus: http.StatusForbidden,
			},
			{
				name:       "401_revoked_grant",
				err:        issue8816RevokedGrantError{},
				wantStatus: http.StatusUnauthorized,
			},
		}

		for _, ltc := range lateCases {
			t.Run(ltc.name, func(t *testing.T) {
				baseCtx, cancel := context.WithCancel(context.Background())
				defer cancel()
				ctx, markDelivery := coreusage.WithStreamDelivery(baseCtx)
				_ = coreusage.SupportStreamDelivery(ctx)

				model := "issue8816-home-late-" + uuid.NewString()
				auth := &Auth{
					ID:       "issue8816-home-late-auth-" + uuid.NewString(),
					Index:    "home-cred-" + uuid.NewString(),
					Provider: "antigravity",
					Status:   StatusActive,
					Metadata: map[string]any{
						"access_token":  "at-home-8816",
						"refresh_token": "rt-home-8816",
					},
				}
				hook := &issue8816ResultCollectorHook{sigCh: make(chan Result, 4)}
				manager := NewManager(nil, nil, hook)

				barrier := "issue8816-home-barrier-" + uuid.NewString()
				var recMu sync.Mutex
				var records []coreusage.Record
				arrived := make(chan struct{})
				pluginName := t.Name() + "-" + uuid.NewString()
				coreusage.RegisterNamedPlugin(pluginName, homeResultCapture(func(record coreusage.Record) {
					if record.Provider == barrier {
						close(arrived)
						return
					}
					if record.AuthID == auth.ID {
						recMu.Lock()
						records = append(records, record)
						recMu.Unlock()
					}
				}))
				t.Cleanup(func() { coreusage.RegisterNamedPlugin(pluginName, homeResultCapture(func(coreusage.Record) {})) })

				remaining := make(chan cliproxyexecutor.StreamChunk)
				execSeq := manager.nextExecutionSeq()
				streamRes := manager.wrapStreamResultWithCancel(
					ctx,
					auth,
					"antigravity",
					model,
					model,
					nil,
					[]cliproxyexecutor.StreamChunk{{Payload: []byte(`{"type":"response.completed"}`)}},
					remaining,
					OAuthModelAliasResult{},
					true,
					cliproxyexecutor.Options{},
					execSeq,
					nil,
				)

				if _, ok := <-streamRes.Chunks; !ok {
					t.Fatal("expected completed payload chunk before cancel")
				}
				markDelivery(nil)
				cancel()
				for range streamRes.Chunks {
				}

				timer := time.NewTimer(5 * time.Second)
				defer timer.Stop()
				select {
				case <-hook.sigCh:
				case <-timer.C:
					t.Fatal("timed out waiting for Home post-terminal success OnResult")
				}

				remaining <- cliproxyexecutor.StreamChunk{Err: ltc.err}
				remaining <- cliproxyexecutor.StreamChunk{}
				close(remaining)

				coreusage.PublishRecord(context.Background(), coreusage.Record{Provider: barrier})
				select {
				case <-arrived:
				case <-timer.C:
					t.Fatal("timed out waiting for Home credential failure barrier")
				}

				results := hook.snapshot()
				if len(results) != 1 || !results[0].Success || results[0].ExecutionSeq != execSeq {
					t.Fatalf("Home OnResult outcomes = %+v, want exactly 1 success(seq=%d)", results, execSeq)
				}
				recMu.Lock()
				gotRecords := append([]coreusage.Record(nil), records...)
				recMu.Unlock()
				if len(gotRecords) != 1 {
					t.Fatalf("Home credential failure records = %d (%+v), want 1", len(gotRecords), gotRecords)
				}
				if rec := gotRecords[0]; !rec.Failed || rec.ExecutorType != homeResultExecutorType || rec.Fail.StatusCode != ltc.wantStatus || rec.Generate == nil || *rec.Generate {
					t.Fatalf("Home credential failure record = %+v, want Failed=true ExecutorType=%q StatusCode=%d Generate=false",
						rec, homeResultExecutorType, ltc.wantStatus)
				}
			})
		}
	})
}
