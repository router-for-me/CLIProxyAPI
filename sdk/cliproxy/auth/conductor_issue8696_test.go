package auth

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// antigravityOAuthRefreshStatusErr mirrors production newAntigravityOAuthStatusErr
// for terminal OAuth grant rejections (HTTP 401 + terminalUnauthorized + TerminalOAuthGrantError),
// credential-scoped 403/400 errors, and pure request-scoped policy stops.
type antigravityOAuthRefreshStatusErr struct {
	code                 int
	msg                  string
	cause                error
	terminalUnauthorized bool
	credentialScoped     bool
	requestScoped        bool
	requestStop          bool
}

func (e antigravityOAuthRefreshStatusErr) Error() string   { return e.msg }
func (e antigravityOAuthRefreshStatusErr) Unwrap() error   { return e.cause }
func (e antigravityOAuthRefreshStatusErr) StatusCode() int { return e.code }
func (e antigravityOAuthRefreshStatusErr) IsTerminalUnauthorized() bool {
	return e.terminalUnauthorized
}
func (e antigravityOAuthRefreshStatusErr) IsCredentialScoped() bool { return e.credentialScoped }
func (e antigravityOAuthRefreshStatusErr) IsRequestScoped() bool    { return e.requestScoped }
func (e antigravityOAuthRefreshStatusErr) IsRequestStop() bool      { return e.requestStop }

type issue8696RefreshExecutor struct {
	id           string
	refreshErr   error
	refreshCalls atomic.Int32
	prepareFn    func(context.Context, *Auth) (*Auth, error)
	executeFn    func(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error)
}

func (e *issue8696RefreshExecutor) Identifier() string { return e.id }

func (e *issue8696RefreshExecutor) ShouldPrepareRequestAuth(auth *Auth) bool {
	return e.prepareFn != nil && auth != nil
}

func (e *issue8696RefreshExecutor) PrepareRequestAuth(ctx context.Context, auth *Auth) (*Auth, error) {
	if e.prepareFn != nil {
		return e.prepareFn(ctx, auth)
	}
	return auth, nil
}

func (e *issue8696RefreshExecutor) Execute(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	if e.executeFn != nil {
		return e.executeFn(ctx, auth, req, opts)
	}
	return cliproxyexecutor.Response{Payload: []byte("ok")}, nil
}

func (e *issue8696RefreshExecutor) ExecuteStream(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	return nil, nil
}

func (e *issue8696RefreshExecutor) Refresh(context.Context, *Auth) (*Auth, error) {
	e.refreshCalls.Add(1)
	return nil, e.refreshErr
}

func (e *issue8696RefreshExecutor) CountTokens(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}

func (e *issue8696RefreshExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

func TestIssue8696_AntigravityRefreshTerminalInvalidGrantPersistsStateAndUnschedules(t *testing.T) {
	grantErr := antigravityOAuthRefreshStatusErr{
		code:                 http.StatusUnauthorized,
		msg:                  "invalid_grant",
		cause:                antigravity.TerminalOAuthGrantError("invalid_grant"),
		terminalUnauthorized: true,
		credentialScoped:     true,
	}

	exec := &issue8696RefreshExecutor{id: "antigravity", refreshErr: grantErr}
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	manager.RegisterExecutor(exec)

	cred := &Auth{
		ID:       "ag-8696-revoked",
		Provider: "antigravity",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "expired-access-token",
			"refresh_token": "revoked-rt-8696",
			"expired":       time.Now().Add(-10 * time.Minute).UTC().Format(time.RFC3339),
		},
	}
	registered, errReg := manager.Register(context.Background(), cred)
	if errReg != nil {
		t.Fatalf("Register() error = %v", errReg)
	}

	loop := newAuthAutoRefreshLoop(manager, refreshCheckInterval, 1)
	loop.upsert(cred.ID, time.Now().Add(-time.Second))
	manager.mu.Lock()
	manager.refreshLoop = loop
	manager.mu.Unlock()

	now := time.Now()
	job := manager.markRefreshPending(loop, cred.ID, registered.RegistrationEpoch, now)
	if job == nil {
		t.Fatal("markRefreshPending() = nil, want pending job")
	}

	_, errRefresh := manager.refreshAuthForRequestAtEpoch(withBackgroundRefresh(context.Background()), job.id, "", job.registrationEpoch)
	if errRefresh == nil {
		t.Fatal("refreshAuthForRequestAtEpoch() = nil, want invalid_grant error")
	}
	if isRequestStopError(errRefresh) {
		t.Errorf("refreshAuthForRequestAtEpoch() wrapped per-credential invalid_grant as requestStopError: %v", errRefresh)
	}

	manager.finishRefreshJob(job, time.Time{}, false)
	loop.applyDirty(time.Now())

	updated, ok := manager.GetByID(cred.ID)
	if !ok || updated == nil {
		t.Fatal("GetByID() returned nil")
	}
	if !updated.RequiresSignIn {
		t.Fatal("RequiresSignIn = false, want true")
	}
	if updated.Status != StatusError || !updated.Unavailable {
		t.Fatalf("auth status = (%q, unavailable=%v), want (error, unavailable=true)", updated.Status, updated.Unavailable)
	}
	if updated.RejectedRefreshToken != "revoked-rt-8696" {
		t.Fatalf("RejectedRefreshToken = %q, want %q", updated.RejectedRefreshToken, "revoked-rt-8696")
	}
	if !updated.NextRefreshAfter.IsZero() {
		t.Fatalf("NextRefreshAfter = %v, want zero (unscheduled)", updated.NextRefreshAfter)
	}
	if next, okNext := manager.nextRefreshCheckAt(time.Now(), updated, refreshCheckInterval); okNext {
		t.Fatalf("nextRefreshCheckAt() = (%v, true), want false for revoked grant", next)
	}
	if manager.shouldRefresh(updated, time.Now().Add(time.Hour)) {
		t.Fatal("shouldRefresh() = true, want false for revoked grant")
	}
	loop.mu.Lock()
	_, stillScheduled := loop.index[cred.ID]
	loop.mu.Unlock()
	if stillScheduled {
		t.Fatal("revoked credential remained scheduled in auto_refresh_loop index")
	}

	// Subsequent non-forced refresh must not hit Google's OAuth token endpoint again.
	_, _ = manager.refreshAuthForRequest(context.Background(), cred.ID, "")
	if gotCalls := exec.refreshCalls.Load(); gotCalls != 1 {
		t.Fatalf("exec.Refresh calls = %d, want 1 (no zero-backoff retry storm)", gotCalls)
	}
}

func TestIssue8696_AntigravityRefreshNonTOS403And400ScopePersistBackoffWithoutStorm(t *testing.T) {
	cases := []struct {
		name   string
		status int
		err    error
	}{
		{
			name:   "non_tos_403",
			status: http.StatusForbidden,
			err: antigravityOAuthRefreshStatusErr{
				code:             http.StatusForbidden,
				msg:              `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"permission denied"}}`,
				credentialScoped: true,
			},
		},
		{
			name:   "bad_request_400_scope",
			status: http.StatusBadRequest,
			err: antigravityOAuthRefreshStatusErr{
				code:             http.StatusBadRequest,
				msg:              `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"insufficient authentication scopes","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`,
				credentialScoped: true,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name+"/background_and_foreground_backoff", func(t *testing.T) {
			exec := &issue8696RefreshExecutor{id: "antigravity", refreshErr: tc.err}
			manager := NewManager(nil, &RoundRobinSelector{}, nil)
			manager.RegisterExecutor(exec)

			cred := &Auth{
				ID:       "ag-8696-" + tc.name,
				Provider: "antigravity",
				Status:   StatusActive,
				Metadata: map[string]any{
					"access_token":  "expired-access-token",
					"refresh_token": "rt-8696-" + tc.name,
					"expired":       time.Now().Add(-10 * time.Minute).UTC().Format(time.RFC3339),
				},
			}
			registered, errReg := manager.Register(context.Background(), cred)
			if errReg != nil {
				t.Fatalf("Register() error = %v", errReg)
			}

			loop := newAuthAutoRefreshLoop(manager, refreshCheckInterval, 1)
			loop.upsert(cred.ID, time.Now().Add(-time.Second))
			manager.mu.Lock()
			manager.refreshLoop = loop
			manager.mu.Unlock()

			before := time.Now()
			job := manager.markRefreshPending(loop, cred.ID, registered.RegistrationEpoch, before)
			if job == nil {
				t.Fatal("markRefreshPending() = nil, want pending job")
			}

			_, errRefresh := manager.refreshAuthForRequestAtEpoch(withBackgroundRefresh(context.Background()), job.id, "", job.registrationEpoch)
			if errRefresh == nil {
				t.Fatalf("refreshAuthForRequestAtEpoch() = nil, want HTTP %d error", tc.status)
			}
			if isRequestStopError(errRefresh) {
				t.Errorf("refreshAuthForRequestAtEpoch() wrapped %s as requestStopError: %v", tc.name, errRefresh)
			}

			manager.finishRefreshJob(job, time.Time{}, false)
			after := time.Now()
			loop.applyDirty(after)

			updated, ok := manager.GetByID(cred.ID)
			if !ok || updated == nil {
				t.Fatal("GetByID() returned nil")
			}
			if updated.LastError == nil || updated.LastError.HTTPStatus != tc.status {
				t.Fatalf("LastError = %+v, want HTTPStatus=%d", updated.LastError, tc.status)
			}
			if updated.RefreshError == nil || updated.RefreshError.HTTPStatus != tc.status {
				t.Fatalf("RefreshError = %+v, want HTTPStatus=%d", updated.RefreshError, tc.status)
			}
			if !updated.NextRefreshAfter.After(after) {
				t.Fatalf("NextRefreshAfter = %v (after=%v), want future backoff to prevent zero-backoff refresh storm", updated.NextRefreshAfter, after)
			}
			if updated.NextRefreshAfter.Equal(job.pendingUntil) {
				t.Fatalf("NextRefreshAfter remained job.pendingUntil (%v), refresh failure backoff was not recorded", job.pendingUntil)
			}

			loop.mu.Lock()
			item := loop.index[cred.ID]
			loop.mu.Unlock()
			if item == nil || !item.next.After(after) {
				t.Fatalf("auto_refresh_loop item = %+v (after=%v), want scheduled in the future with backoff", item, after)
			}

			// Foreground non-forced refresh within the backoff window must NOT invoke exec.Refresh again.
			_, errSecond := manager.refreshAuthForRequest(context.Background(), cred.ID, "expired-access-token")
			if errSecond == nil {
				t.Fatalf("second foreground refreshAuthForRequest() = nil, want deferred error")
			}
			if gotCalls := exec.refreshCalls.Load(); gotCalls != 1 {
				t.Fatalf("exec.Refresh calls after foreground retry inside backoff = %d, want 1", gotCalls)
			}
		})

		t.Run(tc.name+"/sequential_foreground_refreshes_respect_backoff", func(t *testing.T) {
			exec := &issue8696RefreshExecutor{id: "antigravity", refreshErr: tc.err}
			manager := NewManager(nil, &RoundRobinSelector{}, nil)
			manager.RegisterExecutor(exec)

			cred := &Auth{
				ID:       "ag-8696-fg-" + tc.name,
				Provider: "antigravity",
				Status:   StatusActive,
				Metadata: map[string]any{
					"access_token":  "stale-fg-token",
					"refresh_token": "rt-fg-8696-" + tc.name,
					"expired":       time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
				},
			}
			if _, errReg := manager.Register(context.Background(), cred); errReg != nil {
				t.Fatalf("Register() error = %v", errReg)
			}

			_, errFirst := manager.refreshAuthForRequest(context.Background(), cred.ID, "stale-fg-token")
			if errFirst == nil {
				t.Fatalf("first foreground refreshAuthForRequest() = nil, want HTTP %d error", tc.status)
			}
			_, errSecond := manager.refreshAuthForRequest(context.Background(), cred.ID, "stale-fg-token")
			if errSecond == nil {
				t.Fatalf("second foreground refreshAuthForRequest() = nil, want error during backoff")
			}
			if gotCalls := exec.refreshCalls.Load(); gotCalls != 1 {
				t.Fatalf("exec.Refresh calls for two sequential foreground refreshes = %d, want 1", gotCalls)
			}
		})
	}
}

func TestIssue8696_AntigravityRefreshPureRequestStopPreservesCredentialState(t *testing.T) {
	// Production newAntigravityOAuthStatusErr marks UNSUPPORTED_CLIENT as
	// requestScoped=true, requestStop=true, credentialScoped=false even on HTTP 401.
	unsupportedClient401 := antigravityOAuthRefreshStatusErr{
		code:             http.StatusUnauthorized,
		msg:              `{"error":{"code":401,"status":"UNAUTHENTICATED","message":"client unsupported","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"UNSUPPORTED_CLIENT"}]}}`,
		requestScoped:    true,
		requestStop:      true,
		credentialScoped: false,
	}

	exec := &issue8696RefreshExecutor{id: "antigravity", refreshErr: unsupportedClient401}
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	manager.RegisterExecutor(exec)

	cred := &Auth{
		ID:       "ag-8696-pure-req-stop",
		Provider: "antigravity",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "healthy-access-token",
			"refresh_token": "healthy-rt-8696",
			"expired":       time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		},
	}
	if _, errReg := manager.Register(context.Background(), cred); errReg != nil {
		t.Fatalf("Register() error = %v", errReg)
	}

	_, errRefresh := manager.refreshAuthForRequest(context.Background(), cred.ID, "")
	if errRefresh == nil || !isRequestStopError(errRefresh) {
		t.Fatalf("refreshAuthForRequest(UNSUPPORTED_CLIENT 401) = %v, want requestStopError", errRefresh)
	}

	snap, ok := manager.GetByID(cred.ID)
	if !ok || snap == nil {
		t.Fatal("GetByID() returned nil")
	}
	if snap.Status != StatusActive || snap.Unavailable || snap.RequiresSignIn || snap.RejectedRefreshToken != "" || snap.LastError != nil || snap.RefreshError != nil {
		t.Fatalf("pure request-scoped 401 mutated healthy credential state: status=%q unavailable=%v requiresSignIn=%v rejectedRT=%q lastErr=%+v refreshErr=%+v",
			snap.Status, snap.Unavailable, snap.RequiresSignIn, snap.RejectedRefreshToken, snap.LastError, snap.RefreshError)
	}
}

func TestIssue8696_AntigravityRevokedGrantDoesNotBlockSiblingFailover(t *testing.T) {
	grantErr := antigravityOAuthRefreshStatusErr{
		code:                 http.StatusUnauthorized,
		msg:                  "invalid_grant",
		cause:                antigravity.TerminalOAuthGrantError("invalid_grant"),
		terminalUnauthorized: true,
		credentialScoped:     true,
	}

	t.Run("prepare_request_auth_failover_to_healthy_sibling", func(t *testing.T) {
		const model = "gemini-2.5-pro-8696-prep"
		var prepareCalls []string
		var execCalls []string
		exec := &issue8696RefreshExecutor{
			id: "antigravity",
			prepareFn: func(_ context.Context, auth *Auth) (*Auth, error) {
				prepareCalls = append(prepareCalls, auth.ID)
				if auth.ID == "ag-8696-prep-a-revoked" {
					return nil, grantErr
				}
				return auth, nil
			},
			executeFn: func(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
				execCalls = append(execCalls, auth.ID)
				return cliproxyexecutor.Response{Payload: []byte("ok-" + auth.ID)}, nil
			},
		}

		manager := NewManager(nil, &FillFirstSelector{}, nil)
		manager.SetRetryConfig(2, 0, 0)
		manager.RegisterExecutor(exec)

		reg := registry.GetGlobalRegistry()
		for _, auth := range []*Auth{
			{
				ID:       "ag-8696-prep-a-revoked",
				Provider: "antigravity",
				Status:   StatusActive,
				Metadata: map[string]any{
					"access_token":  "near-expiry-a",
					"refresh_token": "revoked-rt-a",
					"expired":       time.Now().Add(time.Minute).UTC().Format(time.RFC3339),
				},
			},
			{
				ID:       "ag-8696-prep-b-healthy",
				Provider: "antigravity",
				Status:   StatusActive,
				Metadata: map[string]any{
					"access_token":  "valid-b",
					"refresh_token": "valid-rt-b",
					"expired":       time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
				},
			},
		} {
			reg.RegisterClient(auth.ID, "antigravity", []*registry.ModelInfo{{ID: model}})
			id := auth.ID
			t.Cleanup(func() { reg.UnregisterClient(id) })
			if _, errReg := manager.Register(context.Background(), auth); errReg != nil {
				t.Fatalf("Register(%s) error = %v", auth.ID, errReg)
			}
		}

		resp, errExec := manager.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
		if errExec != nil {
			t.Fatalf("Execute() error = %v, want failover to healthy sibling", errExec)
		}
		if string(resp.Payload) != "ok-ag-8696-prep-b-healthy" {
			t.Fatalf("Payload = %q, want %q", string(resp.Payload), "ok-ag-8696-prep-b-healthy")
		}
		if len(prepareCalls) != 2 || prepareCalls[0] != "ag-8696-prep-a-revoked" || prepareCalls[1] != "ag-8696-prep-b-healthy" {
			t.Fatalf("prepareCalls = %v, want [ag-8696-prep-a-revoked ag-8696-prep-b-healthy]", prepareCalls)
		}
		if len(execCalls) != 1 || execCalls[0] != "ag-8696-prep-b-healthy" {
			t.Fatalf("execCalls = %v, want [ag-8696-prep-b-healthy]", execCalls)
		}
		revokedSnap, _ := manager.GetByID("ag-8696-prep-a-revoked")
		if !revokedSnap.RequiresSignIn || revokedSnap.RejectedRefreshToken != "revoked-rt-a" {
			t.Fatalf("revokedSnap = (RequiresSignIn=%v RejectedRefreshToken=%q), want true and revoked-rt-a", revokedSnap.RequiresSignIn, revokedSnap.RejectedRefreshToken)
		}
	})

	t.Run("ordinary_unbound_request_fails_over_on_first_401_revoked_refresh", func(t *testing.T) {
		const model = "gemini-2.5-pro-8696-401-ordinary"
		var revokedExecCalls atomic.Int32
		var healthyExecCalls atomic.Int32
		exec := &issue8696RefreshExecutor{
			id:         "antigravity",
			refreshErr: grantErr,
			executeFn: func(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
				if auth.ID == "ag-8696-401-a-revoked" {
					revokedExecCalls.Add(1)
					return cliproxyexecutor.Response{}, &Error{HTTPStatus: http.StatusUnauthorized, Message: "access token expired"}
				}
				healthyExecCalls.Add(1)
				return cliproxyexecutor.Response{Payload: []byte("ok-" + auth.ID)}, nil
			},
		}

		manager := NewManager(nil, &FillFirstSelector{}, nil)
		manager.SetRetryConfig(2, 0, 0)
		manager.RegisterExecutor(exec)

		reg := registry.GetGlobalRegistry()
		for _, auth := range []*Auth{
			{
				ID:       "ag-8696-401-a-revoked",
				Provider: "antigravity",
				Status:   StatusActive,
				Metadata: map[string]any{
					"access_token":  "stale-a",
					"refresh_token": "revoked-rt-401",
					"expired":       time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
				},
			},
			{
				ID:       "ag-8696-401-b-healthy",
				Provider: "antigravity",
				Status:   StatusActive,
				Metadata: map[string]any{
					"access_token":  "valid-b",
					"refresh_token": "valid-rt-401",
					"expired":       time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
				},
			},
		} {
			reg.RegisterClient(auth.ID, "antigravity", []*registry.ModelInfo{{ID: model}})
			id := auth.ID
			t.Cleanup(func() { reg.UnregisterClient(id) })
			if _, errReg := manager.Register(context.Background(), auth); errReg != nil {
				t.Fatalf("Register(%s) error = %v", auth.ID, errReg)
			}
		}

		plainReq := cliproxyexecutor.Request{
			Model:   model,
			Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`),
		}
		respFirst, errFirst := manager.Execute(context.Background(), []string{"antigravity"}, plainReq, cliproxyexecutor.Options{})
		if errFirst != nil {
			t.Fatalf("first ordinary Execute() error = %v, want immediate failover to healthy sibling", errFirst)
		}
		if string(respFirst.Payload) != "ok-ag-8696-401-b-healthy" {
			t.Fatalf("first Payload = %q, want %q", string(respFirst.Payload), "ok-ag-8696-401-b-healthy")
		}

		revokedSnap, _ := manager.GetByID("ag-8696-401-a-revoked")
		if !revokedSnap.RequiresSignIn || revokedSnap.Status != StatusError || !revokedSnap.Unavailable || revokedSnap.RejectedRefreshToken != "revoked-rt-401" {
			t.Fatalf("revokedSnap after 401 refresh = (RequiresSignIn=%v Status=%q Unavailable=%v RejectedRefreshToken=%q), want terminal error state",
				revokedSnap.RequiresSignIn, revokedSnap.Status, revokedSnap.Unavailable, revokedSnap.RejectedRefreshToken)
		}
		if exec.refreshCalls.Load() != 1 {
			t.Fatalf("exec.Refresh calls after first Execute = %d, want 1", exec.refreshCalls.Load())
		}

		// Subsequent request must skip the revoked credential completely and succeed on the healthy sibling.
		respSecond, errSecond := manager.Execute(context.Background(), []string{"antigravity"}, plainReq, cliproxyexecutor.Options{})
		if errSecond != nil {
			t.Fatalf("second Execute() error = %v, want healthy sibling success", errSecond)
		}
		if string(respSecond.Payload) != "ok-ag-8696-401-b-healthy" {
			t.Fatalf("second Payload = %q, want %q", string(respSecond.Payload), "ok-ag-8696-401-b-healthy")
		}
		if exec.refreshCalls.Load() != 1 {
			t.Fatalf("exec.Refresh calls after second Execute = %d, want 1", exec.refreshCalls.Load())
		}
		if revokedExecCalls.Load() != 1 || healthyExecCalls.Load() != 2 {
			t.Fatalf("exec counts = (revoked=%d healthy=%d), want (1, 2)", revokedExecCalls.Load(), healthyExecCalls.Load())
		}
	})

	t.Run("bound_request_with_thought_signature_still_blocks_sibling_replay_on_revoked_refresh", func(t *testing.T) {
		const model = "gemini-2.5-pro-8696-401-bound"
		var revokedExecCalls atomic.Int32
		var healthyExecCalls atomic.Int32
		exec := &issue8696RefreshExecutor{
			id:         "antigravity",
			refreshErr: grantErr,
			executeFn: func(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
				if auth.ID == "ag-8696-bound-a-revoked" {
					revokedExecCalls.Add(1)
					return cliproxyexecutor.Response{}, &Error{HTTPStatus: http.StatusUnauthorized, Message: "access token expired"}
				}
				healthyExecCalls.Add(1)
				return cliproxyexecutor.Response{Payload: []byte("ok-" + auth.ID)}, nil
			},
		}

		manager := NewManager(nil, &FillFirstSelector{}, nil)
		manager.SetRetryConfig(2, 0, 0)
		manager.RegisterExecutor(exec)

		reg := registry.GetGlobalRegistry()
		for _, auth := range []*Auth{
			{
				ID:       "ag-8696-bound-a-revoked",
				Provider: "antigravity",
				Status:   StatusActive,
				Metadata: map[string]any{
					"access_token":  "stale-bound-a",
					"refresh_token": "revoked-rt-bound",
					"expired":       time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
				},
			},
			{
				ID:       "ag-8696-bound-b-healthy",
				Provider: "antigravity",
				Status:   StatusActive,
				Metadata: map[string]any{
					"access_token":  "valid-bound-b",
					"refresh_token": "valid-rt-bound",
					"expired":       time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
				},
			},
		} {
			reg.RegisterClient(auth.ID, "antigravity", []*registry.ModelInfo{{ID: model}})
			id := auth.ID
			t.Cleanup(func() { reg.UnregisterClient(id) })
			if _, errReg := manager.Register(context.Background(), auth); errReg != nil {
				t.Fatalf("Register(%s) error = %v", auth.ID, errReg)
			}
		}

		boundReq := cliproxyexecutor.Request{
			Model:   model,
			Payload: []byte(`{"contents":[{"role":"model","parts":[{"thoughtSignature":"opaque-private-signature"}]}]}`),
		}
		_, errBound := manager.Execute(context.Background(), []string{"antigravity"}, boundReq, cliproxyexecutor.Options{})
		if errBound == nil {
			t.Fatal("bound Execute() = nil, want error refusing cross-account replay")
		}
		if healthyExecCalls.Load() != 0 {
			t.Fatalf("bound request replayed on healthy sibling: healthyExecCalls=%d, want 0", healthyExecCalls.Load())
		}
		if revokedExecCalls.Load() != 1 || exec.refreshCalls.Load() != 1 {
			t.Fatalf("bound counts = (revokedExec=%d refresh=%d), want (1, 1)", revokedExecCalls.Load(), exec.refreshCalls.Load())
		}
		revokedSnap, _ := manager.GetByID("ag-8696-bound-a-revoked")
		if !revokedSnap.RequiresSignIn || revokedSnap.Status != StatusError || !revokedSnap.Unavailable || revokedSnap.RejectedRefreshToken != "revoked-rt-bound" {
			t.Fatalf("revokedSnap after bound 401 refresh = (RequiresSignIn=%v Status=%q Unavailable=%v RejectedRefreshToken=%q), want terminal error state",
				revokedSnap.RequiresSignIn, revokedSnap.Status, revokedSnap.Unavailable, revokedSnap.RejectedRefreshToken)
		}
	})

	t.Run("ambiguous_400_invalid_grant_does_not_unlock_401_credential_lock", func(t *testing.T) {
		const model = "gemini-2.5-pro-8696-401-ambiguous"
		var firstExecCalls atomic.Int32
		var healthyExecCalls atomic.Int32
		// Generic "invalid_grant: Bad Request" is NOT a trusted antigravity.TerminalOAuthGrantError.
		ambiguousErr := &Error{HTTPStatus: http.StatusBadRequest, Message: "invalid_grant: Bad Request"}
		exec := &issue8696RefreshExecutor{
			id:         "antigravity",
			refreshErr: ambiguousErr,
			executeFn: func(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
				if auth.ID == "ag-8696-ambig-a" {
					firstExecCalls.Add(1)
					return cliproxyexecutor.Response{}, &Error{HTTPStatus: http.StatusUnauthorized, Message: "access token expired"}
				}
				healthyExecCalls.Add(1)
				return cliproxyexecutor.Response{Payload: []byte("ok-" + auth.ID)}, nil
			},
		}

		manager := NewManager(nil, &FillFirstSelector{}, nil)
		manager.SetRetryConfig(2, 0, 0)
		manager.RegisterExecutor(exec)

		reg := registry.GetGlobalRegistry()
		for _, auth := range []*Auth{
			{
				ID:       "ag-8696-ambig-a",
				Provider: "antigravity",
				Status:   StatusActive,
				Metadata: map[string]any{
					"access_token":  "stale-ambig-a",
					"refresh_token": "rt-ambig-a",
					"expired":       time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
				},
			},
			{
				ID:       "ag-8696-ambig-b",
				Provider: "antigravity",
				Status:   StatusActive,
				Metadata: map[string]any{
					"access_token":  "valid-ambig-b",
					"refresh_token": "rt-ambig-b",
					"expired":       time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
				},
			},
		} {
			reg.RegisterClient(auth.ID, "antigravity", []*registry.ModelInfo{{ID: model}})
			id := auth.ID
			t.Cleanup(func() { reg.UnregisterClient(id) })
			if _, errReg := manager.Register(context.Background(), auth); errReg != nil {
				t.Fatalf("Register(%s) error = %v", auth.ID, errReg)
			}
		}

		plainReq := cliproxyexecutor.Request{
			Model:   model,
			Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`),
		}
		_, errExec := manager.Execute(context.Background(), []string{"antigravity"}, plainReq, cliproxyexecutor.Options{})
		if errExec == nil {
			t.Fatal("Execute() = nil, want error keeping 401 request lock for ambiguous invalid_grant")
		}
		if healthyExecCalls.Load() != 0 {
			t.Fatalf("ambiguous invalid_grant unlocked 401 credential lock: healthyExecCalls=%d, want 0", healthyExecCalls.Load())
		}
		if firstExecCalls.Load() != 1 || exec.refreshCalls.Load() != 1 {
			t.Fatalf("counts = (firstExec=%d refresh=%d), want (1, 1)", firstExecCalls.Load(), exec.refreshCalls.Load())
		}
	})
}

func TestIssue8696_ExecutionAuthRefreshStaleVersionDoesNotMutateReplacementRejectedAccessToken(t *testing.T) {
	grantErr := antigravityOAuthRefreshStatusErr{
		code:                 http.StatusUnauthorized,
		msg:                  "invalid_grant",
		cause:                antigravity.TerminalOAuthGrantError("invalid_grant"),
		terminalUnauthorized: true,
		credentialScoped:     true,
	}

	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	orig := &Auth{
		ID:       "ag-8696-stale-ver",
		Provider: "antigravity",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "shared-access-tok",
			"refresh_token": "old-rt-8696",
			"expired":       time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		},
	}
	registered, errReg := manager.Register(context.Background(), orig)
	if errReg != nil {
		t.Fatalf("Register() error = %v", errReg)
	}

	ctx := manager.withExecutionAuthRefresh(context.Background(), executionAuthRefreshOptions{})
	ctx = WithRejectedAccessToken(ctx, "shared-access-tok")
	_, errRefresh := RefreshExecutionAuth(ctx, registered, func(_ context.Context, _ *Auth) (*Auth, error) {
		// Simulate credential grant rotation while the OAuth call is in flight,
		// keeping the same access_token string on the replacement credential.
		manager.mu.Lock()
		cur := manager.auths[orig.ID].Clone()
		cur.CredentialVersion++
		cur.Metadata["refresh_token"] = "new-rt-8696"
		manager.auths[orig.ID] = cur
		manager.mu.Unlock()
		return nil, grantErr
	})
	if errRefresh == nil {
		t.Fatal("RefreshExecutionAuth() = nil, want grantErr")
	}

	replacement, ok := manager.GetByID(orig.ID)
	if !ok || replacement == nil {
		t.Fatal("GetByID() returned nil")
	}
	if replacement.RejectedAccessToken != "" {
		t.Fatalf("replacement.RejectedAccessToken = %q, want empty (stale refresh must not mutate newer credential)", replacement.RejectedAccessToken)
	}
	if replacement.RequiresSignIn || replacement.Status != StatusActive || replacement.Unavailable {
		t.Fatalf("replacement state mutated by stale refresh: requiresSignIn=%v status=%q unavailable=%v",
			replacement.RequiresSignIn, replacement.Status, replacement.Unavailable)
	}
}

func TestIssue8696_ExecutionAuthRefreshWithForceRefreshBypassesBackoff(t *testing.T) {
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	cred := &Auth{
		ID:               "ag-8696-force-bypass",
		Provider:         "antigravity",
		Status:           StatusActive,
		NextRefreshAfter: time.Now().Add(5 * time.Minute),
		RefreshError:     &Error{Code: "forbidden", Message: "permission denied", HTTPStatus: http.StatusForbidden},
		Metadata: map[string]any{
			"access_token":  "tok-force",
			"refresh_token": "rt-force",
			"expired":       time.Now().Add(2 * time.Minute).UTC().Format(time.RFC3339),
		},
	}
	registered, errReg := manager.Register(context.Background(), cred)
	if errReg != nil {
		t.Fatalf("Register() error = %v", errReg)
	}

	var calls atomic.Int32
	baseCtx := manager.withExecutionAuthRefresh(context.Background(), executionAuthRefreshOptions{})

	// Non-forced call during backoff window must be deferred without invoking callback.
	_, errDeferred := RefreshExecutionAuth(baseCtx, registered, func(_ context.Context, auth *Auth) (*Auth, error) {
		calls.Add(1)
		return auth, nil
	})
	if errDeferred == nil || statusCodeFromError(errDeferred) != http.StatusForbidden {
		t.Fatalf("non-forced RefreshExecutionAuth() = %v, want cached 403 error", errDeferred)
	}
	if calls.Load() != 0 {
		t.Fatalf("callback calls for non-forced refresh during backoff = %d, want 0", calls.Load())
	}

	// Explicit WithForceRefresh must bypass backoff and invoke callback.
	updated, errForced := RefreshExecutionAuth(WithForceRefresh(baseCtx), registered, func(_ context.Context, auth *Auth) (*Auth, error) {
		calls.Add(1)
		cloned := auth.Clone()
		cloned.Metadata["access_token"] = "tok-force-refreshed"
		cloned.Metadata["expired"] = time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
		return cloned, nil
	})
	if errForced != nil {
		t.Fatalf("forced RefreshExecutionAuth() error = %v, want nil", errForced)
	}
	if calls.Load() != 1 || updated == nil || updated.Metadata["access_token"] != "tok-force-refreshed" {
		t.Fatalf("forced refresh result = (calls=%d updated=%+v), want 1 call with refreshed token", calls.Load(), updated)
	}
}
