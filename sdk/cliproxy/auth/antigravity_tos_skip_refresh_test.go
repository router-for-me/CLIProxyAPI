package auth

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type tosRefreshStubExecutor struct {
	refreshCalls atomic.Int32
}

func (e *tosRefreshStubExecutor) Identifier() string { return "antigravity" }

func (e *tosRefreshStubExecutor) Execute(context.Context, *Auth, executor.Request, executor.Options) (executor.Response, error) {
	return executor.Response{}, nil
}

func (e *tosRefreshStubExecutor) ExecuteStream(context.Context, *Auth, executor.Request, executor.Options) (*executor.StreamResult, error) {
	return nil, nil
}

func (e *tosRefreshStubExecutor) Refresh(_ context.Context, a *Auth) (*Auth, error) {
	e.refreshCalls.Add(1)
	out := a.Clone()
	if out.Metadata == nil {
		out.Metadata = make(map[string]any)
	}
	out.Metadata["access_token"] = "refreshed-access-token"
	out.Metadata["expired"] = time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	return out, nil
}

func (e *tosRefreshStubExecutor) CountTokens(context.Context, *Auth, executor.Request, executor.Options) (executor.Response, error) {
	return executor.Response{}, nil
}

func (e *tosRefreshStubExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

func newTestAntigravityAuthForTOSSkip(id string, now time.Time) *Auth {
	return &Auth{
		ID:       id,
		Provider: "antigravity",
		Status:   StatusActive,
		Metadata: map[string]any{
			"email":         id + "@example.com",
			"access_token":  "initial-access-token",
			"refresh_token": "refresh-token-" + id,
			"expired":       now.Add(-5 * time.Minute).UTC().Format(time.RFC3339),
		},
	}
}

func TestAntigravitySkipRefreshOnTOSViolationDefaultPreservesSelfHealing(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	manager := NewManager(nil, nil, nil)
	// Default config leaves SkipRefreshOnTOSViolation == false.
	manager.SetConfigSnapshot(&internalconfig.Config{})

	execStub := &tosRefreshStubExecutor{}
	manager.RegisterExecutor(execStub)

	tosAuth := newTestAntigravityAuthForTOSSkip("ag-tos-default", now)
	tosAuth.Disabled = true
	tosAuth.Status = StatusDisabled
	tosAuth.StatusMessage = "tos_violation"
	tosAuth.LastError = &Error{HTTPStatus: http.StatusForbidden, Code: "tos_violation", Message: "TOS_VIOLATION"}
	tosAuth.Metadata["tos_appeal_url"] = "https://forms.gle/example"

	if _, errReg := manager.Register(context.Background(), tosAuth); errReg != nil {
		t.Fatalf("Register() error = %v", errReg)
	}

	if _, ok := manager.nextRefreshCheckAt(now, tosAuth, 15*time.Minute); !ok {
		t.Fatal("default config must keep scheduling TOS-disabled Antigravity auth for self-healing refresh")
	}
	if !manager.shouldRefresh(tosAuth, now) {
		t.Fatal("default config shouldRefresh() = false, want true")
	}
	if _, errRefresh := manager.refreshAuthForRequestAtVersion(context.Background(), tosAuth.ID, "", 0, 0); errRefresh != nil {
		t.Fatalf("default config refreshAuthForRequestAtVersion() error = %v", errRefresh)
	}
	if got := execStub.refreshCalls.Load(); got != 1 {
		t.Fatalf("refreshCalls = %d, want 1", got)
	}
}

func TestAntigravitySkipRefreshOnTOSViolationOptInSkipsOnlyTOSCredentials(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	manager := NewManager(nil, nil, nil)
	cfg := &internalconfig.Config{}
	cfg.Antigravity.SkipRefreshOnTOSViolation = true
	manager.SetConfigSnapshot(cfg)

	execStub := &tosRefreshStubExecutor{}
	manager.RegisterExecutor(execStub)

	// 1. Live TOS_VIOLATION disabled credential -> skipped.
	liveTOS := newTestAntigravityAuthForTOSSkip("ag-live-tos", now)
	liveTOS.Disabled = true
	liveTOS.Status = StatusDisabled
	liveTOS.StatusMessage = "tos_violation"
	liveTOS.LastError = &Error{HTTPStatus: http.StatusForbidden, Code: "tos_violation", Message: "TOS_VIOLATION"}

	// 2. Restart-reloaded disabled credential with persisted tos_appeal_url -> skipped.
	reloadedTOS := newTestAntigravityAuthForTOSSkip("ag-reloaded-tos", now)
	reloadedTOS.Disabled = true
	reloadedTOS.Status = StatusDisabled
	reloadedTOS.Metadata["tos_appeal_url"] = "https://forms.gle/appeal"

	// 3. Error-state credential with TOS_VIOLATION error -> skipped.
	errorTOS := newTestAntigravityAuthForTOSSkip("ag-error-tos", now)
	errorTOS.Status = StatusError
	errorTOS.LastError = &Error{HTTPStatus: http.StatusForbidden, Code: "tos_violation", Message: "TOS_VIOLATION"}

	// 4. Healthy active Antigravity credential -> still refreshed.
	healthy := newTestAntigravityAuthForTOSSkip("ag-healthy", now)

	// 5. Re-enabled active Antigravity credential carrying stale tos_appeal_url -> still refreshed.
	reenabled := newTestAntigravityAuthForTOSSkip("ag-reenabled", now)
	reenabled.Status = StatusActive
	reenabled.Disabled = false
	reenabled.Metadata["tos_appeal_url"] = "https://forms.gle/old-appeal"

	// 6. Manually disabled NON-TOS Antigravity credential -> still refreshed.
	manualDisabled := newTestAntigravityAuthForTOSSkip("ag-manual-disabled", now)
	manualDisabled.Disabled = true
	manualDisabled.Status = StatusDisabled

	// 7. Non-Antigravity credential with TOS_VIOLATION -> unaffected (still refreshed).
	otherProvider := newTestAntigravityAuthForTOSSkip("codex-tos", now)
	otherProvider.Provider = "codex"
	otherProvider.Disabled = true
	otherProvider.Status = StatusDisabled
	otherProvider.StatusMessage = "tos_violation"

	for _, skipped := range []*Auth{liveTOS, reloadedTOS, errorTOS} {
		if _, ok := manager.nextRefreshCheckAt(now, skipped, 15*time.Minute); ok {
			t.Fatalf("nextRefreshCheckAt(%s) ok = true, want false when skip-refresh-on-tos-violation=true", skipped.ID)
		}
		if manager.shouldRefresh(skipped, now) {
			t.Fatalf("shouldRefresh(%s) = true, want false when skip-refresh-on-tos-violation=true", skipped.ID)
		}
	}

	for _, refreshed := range []*Auth{healthy, reenabled, manualDisabled, otherProvider} {
		if _, ok := manager.nextRefreshCheckAt(now, refreshed, 15*time.Minute); !ok {
			t.Fatalf("nextRefreshCheckAt(%s) ok = false, want true", refreshed.ID)
		}
		if !manager.shouldRefresh(refreshed, now) {
			t.Fatalf("shouldRefresh(%s) = false, want true", refreshed.ID)
		}
	}

	regLiveTOS, errReg := manager.Register(context.Background(), liveTOS)
	if errReg != nil {
		t.Fatalf("Register(liveTOS) error = %v", errReg)
	}
	if job := manager.markRefreshPending(nil, regLiveTOS.ID, regLiveTOS.RegistrationEpoch, now); job != nil {
		t.Fatalf("markRefreshPending(%s) = %#v, want nil", regLiveTOS.ID, job)
	}
	if _, errRefresh := manager.refreshAuthForRequestAtVersion(withBackgroundRefresh(context.Background()), regLiveTOS.ID, "", 0, 0); errRefresh == nil {
		t.Fatal("background refreshAuthForRequestAtVersion() succeeded for TOS auth, want skipped error")
	}
	if got := execStub.refreshCalls.Load(); got != 0 {
		t.Fatalf("refreshCalls after skipped background refresh = %d, want 0", got)
	}

	// Explicit operator forceRefresh still succeeds even when background skip is enabled.
	if _, errForce := manager.refreshAuthForRequestAtVersion(withForceRefresh(context.Background()), regLiveTOS.ID, "", 0, 0); errForce != nil {
		t.Fatalf("forceRefresh error = %v, want nil", errForce)
	}
	if got := execStub.refreshCalls.Load(); got != 1 {
		t.Fatalf("refreshCalls after explicit forceRefresh = %d, want 1", got)
	}
}

func TestAntigravitySkipRefreshOnTOSViolationHotReloadReschedulesLoop(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	manager := NewManager(nil, nil, nil)
	manager.SetConfigSnapshot(&internalconfig.Config{})

	tosAuth := newTestAntigravityAuthForTOSSkip("ag-hot-reload", now)
	tosAuth.Disabled = true
	tosAuth.Status = StatusDisabled
	tosAuth.StatusMessage = "tos_violation"
	tosAuth.Metadata["expired"] = now.Add(2 * time.Hour).UTC().Format(time.RFC3339)

	if _, errReg := manager.Register(context.Background(), tosAuth); errReg != nil {
		t.Fatalf("Register() error = %v", errReg)
	}

	loop := newAuthAutoRefreshLoop(manager, 15*time.Minute, 1)
	manager.mu.Lock()
	manager.refreshLoop = loop
	manager.mu.Unlock()

	// Initial rebuild with default false -> credential is scheduled.
	loop.rebuild(now)
	loop.mu.Lock()
	_, initiallyScheduled := loop.index[tosAuth.ID]
	loop.mu.Unlock()
	if !initiallyScheduled {
		t.Fatal("TOS auth should be scheduled when skip-refresh-on-tos-violation=false")
	}

	// Flip to true via SetConfigSnapshot -> dirty entry queued, applyDirty unschedules it.
	cfgOn := &internalconfig.Config{}
	cfgOn.Antigravity.SkipRefreshOnTOSViolation = true
	manager.SetConfigSnapshot(cfgOn)
	loop.applyDirty(now)
	loop.mu.Lock()
	_, scheduledWhenEnabled := loop.index[tosAuth.ID]
	loop.mu.Unlock()
	if scheduledWhenEnabled {
		t.Fatal("TOS auth must be unscheduled after hot-reloading skip-refresh-on-tos-violation=true")
	}

	// Flip back to false -> applyDirty re-schedules it.
	manager.SetConfigSnapshot(&internalconfig.Config{})
	loop.applyDirty(now)
	loop.mu.Lock()
	_, scheduledWhenDisabled := loop.index[tosAuth.ID]
	loop.mu.Unlock()
	if !scheduledWhenDisabled {
		t.Fatal("TOS auth must be re-scheduled after hot-reloading skip-refresh-on-tos-violation=false")
	}
}

func TestAntigravitySkipRefreshOnTOSViolationMarkResultUnschedulesImmediately(t *testing.T) {
	now := time.Now().UTC()
	manager := NewManager(nil, nil, nil)
	cfgOn := &internalconfig.Config{}
	cfgOn.Antigravity.SkipRefreshOnTOSViolation = true
	manager.SetConfigSnapshot(cfgOn)

	auth := newTestAntigravityAuthForTOSSkip("ag-mark-result-tos", now)
	auth.Metadata["expired"] = now.Add(2 * time.Hour).UTC().Format(time.RFC3339)
	if _, errReg := manager.Register(context.Background(), auth); errReg != nil {
		t.Fatalf("Register() error = %v", errReg)
	}

	loop := newAuthAutoRefreshLoop(manager, 15*time.Minute, 1)
	manager.mu.Lock()
	manager.refreshLoop = loop
	manager.mu.Unlock()

	loop.rebuild(now)
	loop.mu.Lock()
	_, beforeScheduled := loop.index[auth.ID]
	loop.mu.Unlock()
	if !beforeScheduled {
		t.Fatal("healthy auth should be scheduled before TOS_VIOLATION")
	}

	manager.MarkResult(context.Background(), Result{
		AuthID:   auth.ID,
		Provider: "antigravity",
		Model:    "gemini-2.5-pro",
		Success:  false,
		Error: &Error{
			HTTPStatus: http.StatusForbidden,
			Code:       "tos_violation",
			Message:    "TOS_VIOLATION",
		},
	})

	loop.applyDirty(now)
	loop.mu.Lock()
	_, afterScheduled := loop.index[auth.ID]
	loop.mu.Unlock()
	if afterScheduled {
		t.Fatal("auth must be unscheduled immediately after MarkResult records TOS_VIOLATION")
	}

	stored, okStored := manager.GetByID(auth.ID)
	if !okStored || stored == nil {
		t.Fatal("expected stored auth after MarkResult TOS_VIOLATION")
	}
	if gotReason := authMetadataString(stored, antigravityTOSDisabledReasonKey); gotReason != antigravityTOSDisabledReason {
		t.Fatalf("Metadata[disabled_reason] = %q, want %q even without appeal metadata", gotReason, antigravityTOSDisabledReason)
	}
}

func TestAntigravityTOSClassificationRejectsHTTP500SubstringAndAcceptsStructuredRPC(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	structured403 := `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"blocked","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"}]}}`
	structuredGRPC7 := `[{"error":{"code":7,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"}]}}]`

	cases := []struct {
		name string
		auth *Auth
		want bool
	}{
		{
			name: "http 500 unstructured text mentioning TOS_VIOLATION is not TOS",
			auth: func() *Auth {
				a := newTestAntigravityAuthForTOSSkip("ag-500-text", now)
				a.Status = StatusError
				a.StatusMessage = "upstream HTTP 500 internal error mentioning TOS_VIOLATION"
				a.LastError = &Error{HTTPStatus: http.StatusInternalServerError, Message: "upstream HTTP 500 internal error mentioning TOS_VIOLATION"}
				return a
			}(),
			want: false,
		},
		{
			name: "http 500 with structured payload is not TOS",
			auth: func() *Auth {
				a := newTestAntigravityAuthForTOSSkip("ag-500-rpc", now)
				a.Status = StatusError
				a.LastError = &Error{HTTPStatus: http.StatusInternalServerError, Message: structured403}
				return a
			}(),
			want: false,
		},
		{
			name: "plain text 403 mentioning TOS_VIOLATION without ErrorInfo is not TOS",
			auth: func() *Auth {
				a := newTestAntigravityAuthForTOSSkip("ag-403-plain", now)
				a.Status = StatusError
				a.StatusMessage = "forbidden: TOS_VIOLATION suspected"
				a.LastError = &Error{HTTPStatus: http.StatusForbidden, Message: "forbidden: TOS_VIOLATION suspected"}
				return a
			}(),
			want: false,
		},
		{
			name: "json 403 without ErrorInfo TOS_VIOLATION is not TOS",
			auth: func() *Auth {
				a := newTestAntigravityAuthForTOSSkip("ag-403-no-errorinfo", now)
				a.Status = StatusError
				a.LastError = &Error{HTTPStatus: http.StatusForbidden, Message: `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"TOS_VIOLATION"}}`}
				return a
			}(),
			want: false,
		},
		{
			name: "missing code with status PERMISSION_DENIED is rejected",
			auth: func() *Auth {
				a := newTestAntigravityAuthForTOSSkip("ag-missing-code", now)
				a.Status = StatusError
				a.LastError = &Error{
					HTTPStatus: http.StatusForbidden,
					Message:    `{"error":{"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"}]}}`,
				}
				return a
			}(),
			want: false,
		},
		{
			name: "missing status with code 403 is rejected",
			auth: func() *Auth {
				a := newTestAntigravityAuthForTOSSkip("ag-missing-status-403", now)
				a.Status = StatusError
				a.LastError = &Error{
					HTTPStatus: http.StatusForbidden,
					Message:    `{"error":{"code":403,"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"}]}}`,
				}
				return a
			}(),
			want: false,
		},
		{
			name: "missing status with gRPC code 7 is rejected",
			auth: func() *Auth {
				a := newTestAntigravityAuthForTOSSkip("ag-missing-status-7", now)
				a.Status = StatusError
				a.LastError = &Error{
					HTTPStatus: http.StatusForbidden,
					Message:    `{"error":{"code":7,"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"}]}}`,
				}
				return a
			}(),
			want: false,
		},
		{
			name: "structured Google RPC 403 PERMISSION_DENIED + ErrorInfo TOS_VIOLATION",
			auth: func() *Auth {
				a := newTestAntigravityAuthForTOSSkip("ag-403-structured", now)
				a.Status = StatusError
				a.LastError = &Error{HTTPStatus: http.StatusForbidden, Message: structured403}
				return a
			}(),
			want: true,
		},
		{
			name: "structured Google RPC gRPC code 7 PERMISSION_DENIED array + ErrorInfo TOS_VIOLATION",
			auth: func() *Auth {
				a := newTestAntigravityAuthForTOSSkip("ag-grpc7-structured", now)
				a.Status = StatusError
				a.StatusMessage = structuredGRPC7
				return a
			}(),
			want: true,
		},
		{
			name: "explicit persisted disabled_reason=TOS_VIOLATION without appeal metadata",
			auth: func() *Auth {
				a := newTestAntigravityAuthForTOSSkip("ag-meta-reason", now)
				a.Disabled = true
				a.Status = StatusDisabled
				a.Metadata["disabled_reason"] = "TOS_VIOLATION"
				return a
			}(),
			want: true,
		},
		{
			name: "explicit persisted tos_violation=true metadata",
			auth: func() *Auth {
				a := newTestAntigravityAuthForTOSSkip("ag-meta-bool", now)
				a.Disabled = true
				a.Status = StatusDisabled
				a.Metadata["tos_violation"] = true
				return a
			}(),
			want: true,
		},
	}

	manager := NewManager(nil, nil, nil)
	cfg := &internalconfig.Config{}
	cfg.Antigravity.SkipRefreshOnTOSViolation = true
	manager.SetConfigSnapshot(cfg)

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := hasAntigravityTOSViolation(tc.auth); got != tc.want {
				t.Fatalf("hasAntigravityTOSViolation() = %v, want %v", got, tc.want)
			}
			_, scheduled := manager.nextRefreshCheckAt(now, tc.auth, 15*time.Minute)
			if scheduled == tc.want {
				t.Fatalf("nextRefreshCheckAt scheduled = %v, want %v", scheduled, !tc.want)
			}
		})
	}

	payloadCases := []struct {
		name   string
		status int
		raw    string
		want   bool
	}{
		{
			name:   "missing_code",
			status: http.StatusForbidden,
			raw:    `{"error":{"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"}]}}`,
			want:   false,
		},
		{
			name:   "missing_status_403",
			status: http.StatusForbidden,
			raw:    `{"error":{"code":403,"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"}]}}`,
			want:   false,
		},
		{
			name:   "missing_status_grpc_7",
			status: http.StatusForbidden,
			raw:    `{"error":{"code":7,"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"}]}}`,
			want:   false,
		},
		{
			name:   "valid_403_permission_denied",
			status: http.StatusForbidden,
			raw:    structured403,
			want:   true,
		},
		{
			name:   "valid_grpc_7_permission_denied",
			status: http.StatusForbidden,
			raw:    structuredGRPC7,
			want:   true,
		},
	}
	for _, tc := range payloadCases {
		t.Run("direct/"+tc.name, func(t *testing.T) {
			if got := isStructuredAntigravityTOSPayload(tc.status, tc.raw); got != tc.want {
				t.Fatalf("isStructuredAntigravityTOSPayload(%d, %s) = %v, want %v", tc.status, tc.raw, got, tc.want)
			}
		})
	}
}

func TestAntigravitySkipRefreshOnTOSViolationScopesOnlyBackgroundRefresh(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	manager := NewManager(nil, nil, nil)
	cfg := &internalconfig.Config{}
	cfg.Antigravity.SkipRefreshOnTOSViolation = true
	manager.SetConfigSnapshot(cfg)

	execStub := &tosRefreshStubExecutor{}
	manager.RegisterExecutor(execStub)

	// Credential in TOS error state: periodic background refresh must be skipped,
	// while foreground in-request 401 recovery and explicit verification 401
	// recovery remain allowed.
	tosAuth := newTestAntigravityAuthForTOSSkip("ag-scope-tos", now)
	tosAuth.Status = StatusError
	tosAuth.StatusMessage = "tos_violation"
	tosAuth.LastError = &Error{HTTPStatus: http.StatusForbidden, Code: "tos_violation", Message: "TOS_VIOLATION"}
	tosAuth.Metadata["disabled_reason"] = "TOS_VIOLATION"

	reg, errReg := manager.Register(context.Background(), tosAuth)
	if errReg != nil {
		t.Fatalf("Register() error = %v", errReg)
	}

	// 1. Periodic background refresh path is skipped.
	manager.refreshAuth(context.Background(), reg.ID)
	if got := execStub.refreshCalls.Load(); got != 0 {
		t.Fatalf("background refreshAuth calls = %d, want 0", got)
	}
	job := &authRefreshJob{id: reg.ID, registrationEpoch: reg.RegistrationEpoch}
	manager.mu.Lock()
	if manager.refreshJobs == nil {
		manager.refreshJobs = make(map[string]*authRefreshJob)
	}
	manager.refreshJobs[reg.ID] = job
	manager.mu.Unlock()
	if manager.beginRefreshJob(context.Background(), job) {
		t.Fatal("beginRefreshJob() = true for TOS auth when skip-refresh-on-tos-violation=true, want false")
	}
	if release, ok := manager.beginAutoRefreshJob(context.Background(), job); ok {
		if release != nil {
			release()
		}
		t.Fatal("beginAutoRefreshJob() = true for TOS auth when skip-refresh-on-tos-violation=true, want false")
	}
	manager.mu.Lock()
	delete(manager.refreshJobs, reg.ID)
	manager.mu.Unlock()

	// 2. Foreground in-request 401 recovery is NOT blocked by background TOS skip.
	refreshed, okRefresh := manager.tryRefreshAfterUnauthorized(
		context.Background(),
		reg,
		&Error{HTTPStatus: http.StatusUnauthorized, Message: "token expired"},
		false,
	)
	if !okRefresh || refreshed == nil {
		t.Fatalf("tryRefreshAfterUnauthorized() ok = %v, want true", okRefresh)
	}
	if got := execStub.refreshCalls.Load(); got != 1 {
		t.Fatalf("refreshCalls after foreground 401 recovery = %d, want 1", got)
	}

	// 3. Explicit verification 401 recovery is NOT blocked even when disabled for TOS.
	verifyAuth := newTestAntigravityAuthForTOSSkip("ag-verify-tos", now)
	verifyAuth.Disabled = true
	verifyAuth.Status = StatusDisabled
	verifyAuth.StatusMessage = "tos_violation"
	verifyAuth.Metadata["disabled_reason"] = "TOS_VIOLATION"
	regVerify, errRegVerify := manager.Register(context.Background(), verifyAuth)
	if errRegVerify != nil {
		t.Fatalf("Register(verifyAuth) error = %v", errRegVerify)
	}
	verifyRefreshed, okVerify, errSuperseded := manager.tryRefreshVerifyAuthAfterUnauthorized(
		context.Background(),
		regVerify,
		&Error{HTTPStatus: http.StatusUnauthorized, Message: "token expired"},
		false,
		nil,
		regVerify.CredentialVersion,
		regVerify.RegistrationEpoch,
	)
	if errSuperseded != nil {
		t.Fatalf("tryRefreshVerifyAuthAfterUnauthorized() unexpected superseded error = %v", errSuperseded)
	}
	if !okVerify || verifyRefreshed == nil {
		t.Fatalf("tryRefreshVerifyAuthAfterUnauthorized() ok = %v, want true", okVerify)
	}
	if got := execStub.refreshCalls.Load(); got != 2 {
		t.Fatalf("refreshCalls after explicit verification 401 recovery = %d, want 2", got)
	}
}
