package auth

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type claudeRenewalEvaluator struct{}

func (claudeRenewalEvaluator) ShouldRefresh(time.Time, *Auth) bool { return true }

type claudeNoOpRefreshExecutor struct {
	mu            sync.Mutex
	revokedTokens map[string]struct{}
	execCalls     []string
	refreshCalls  atomic.Int32
}

func (e *claudeNoOpRefreshExecutor) Identifier() string { return "claude" }

func (e *claudeNoOpRefreshExecutor) Execute(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	token := authAccessToken(auth)
	e.mu.Lock()
	e.execCalls = append(e.execCalls, auth.ID+":"+token)
	_, revoked := e.revokedTokens[token]
	e.mu.Unlock()
	if revoked {
		return cliproxyexecutor.Response{}, &Error{
			Code:       "authentication_error",
			Message:    "OAuth access token has been revoked.",
			HTTPStatus: http.StatusUnauthorized,
		}
	}
	return cliproxyexecutor.Response{Payload: []byte(`{"ok":true}`)}, nil
}

func (e *claudeNoOpRefreshExecutor) ExecuteStream(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	return nil, nil
}

func (e *claudeNoOpRefreshExecutor) CountTokens(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}

func (e *claudeNoOpRefreshExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

// Refresh mirrors ClaudeExecutor.Refresh -> sdkauth.RefreshClaude:
// when no refresh_token/refreshToken is present, it returns the unchanged auth with a nil error.
func (e *claudeNoOpRefreshExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) {
	e.refreshCalls.Add(1)
	if auth == nil {
		return nil, errors.New("claude executor: auth is nil")
	}
	if authRefreshToken(auth) == "" {
		return auth, nil
	}
	updated := auth.Clone()
	if updated.Metadata == nil {
		updated.Metadata = make(map[string]any)
	}
	updated.Metadata["access_token"] = "sk-ant-oat01-refreshed"
	updated.Metadata["expired"] = time.Now().UTC().Add(8 * time.Hour).Format(time.RFC3339)
	return updated, nil
}

func (e *claudeNoOpRefreshExecutor) executeCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.execCalls)
}

func TestClaudeAutoRefreshRequiresRenewalCredential(t *testing.T) {
	now := time.Now().UTC()
	lead := 4 * time.Hour
	setRefreshLeadFactory(t, "claude", func() *time.Duration { return &lead })
	for _, tc := range []struct {
		name    string
		key     string
		token   any
		home    bool
		runtime any
		want    bool
	}{
		{name: "missing RT"},
		{name: "empty RT", key: "refresh_token", token: ""},
		{name: "whitespace RT", key: "refresh_token", token: " \t"},
		{name: "non-string RT", key: "refresh_token", token: 123},
		{name: "empty legacy refreshToken", key: "refreshToken", token: ""},
		{name: "whitespace legacy refreshToken", key: "refreshToken", token: " \t"},
		{name: "refresh_token", key: "refresh_token", token: "rt-1", want: true},
		{name: "legacy refreshToken", key: "refreshToken", token: "rt-legacy", want: true},
		{name: "Home renewal", home: true, want: true},
		{name: "runtime renewal", runtime: claudeRenewalEvaluator{}, want: true},
		{name: "non-evaluator runtime without RT", runtime: struct{}{}, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, disabled := range []bool{false, true} {
				m := NewManager(nil, &RoundRobinSelector{}, nil)
				cfg := &internalconfig.Config{}
				cfg.Home.Enabled = tc.home
				m.SetConfig(cfg)
				a := &Auth{
					ID:       "claude-no-rt",
					Provider: "claude",
					Disabled: disabled,
					Runtime:  tc.runtime,
					Metadata: map[string]any{
						"type":           "claude",
						"is_setup_token": true,
						"access_token":   "sk-ant-oat01-access",
						"expired":        now.Add(-time.Hour).Format(time.RFC3339),
					},
				}
				if tc.key != "" {
					a.Metadata[tc.key] = tc.token
				}
				if got := m.shouldRefresh(a, now); got != tc.want {
					t.Fatalf("disabled=%v shouldRefresh=%v, want %v", disabled, got, tc.want)
				}
				if _, got := m.nextRefreshCheckAt(now, a, time.Second); got != tc.want {
					t.Fatalf("disabled=%v scheduled=%v, want %v", disabled, got, tc.want)
				}
				a.NextRefreshAfter = now.Add(time.Minute)
				if _, got := m.nextRefreshCheckAt(now, a, time.Second); got != tc.want {
					t.Fatalf("disabled=%v pending scheduled=%v, want %v", disabled, got, tc.want)
				}
			}
		})
	}
}

func TestClaudeCredentialCheckSchedulingProjection(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	lead := 4 * time.Hour
	setRefreshLeadFactory(t, "claude", func() *time.Duration { return &lead })
	for _, tc := range []struct {
		name          string
		token, legacy any
		want          bool
	}{
		{name: "access only"},
		{name: "blank or malformed", token: " \t", legacy: 42},
		{name: "renewable", token: "grant", want: true},
		{name: "legacy fallback", token: " ", legacy: "grant", want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			full := &Auth{Provider: "claude", Metadata: map[string]any{
				"access_token": "access", "expired": now.Add(time.Hour).Format(time.RFC3339),
				"refresh_token": tc.token, "refreshToken": tc.legacy,
				claudeRenewalHintKey: true, // An untrusted file flag is not an SDK projection.
			}}
			index := &Auth{Provider: full.Provider, Metadata: full.SchedulingMetadata()}
			for _, key := range []string{"refresh_token", "refreshToken", "access_token"} {
				if _, present := index.Metadata[key]; present {
					t.Fatalf("scheduling projection exposed %s", key)
				}
			}
			for _, view := range []*Auth{full, index.Clone()} {
				for _, background := range []bool{false, true} {
					check := (RefreshPolicy{}).CredentialCheck(view, now, time.Minute, background, RefreshCapabilities{})
					if !check.Next.IsZero() != tc.want {
						t.Fatalf("background=%v next=%v, want scheduled=%v", background, check.Next, tc.want)
					}
				}
				if !tc.want {
					view.NextRefreshAfter = now.Add(time.Minute)
					caps := RefreshCapabilities{RetryBlocked: true, AcquireMissingToken: true, CheckUnknownExpiry: true}
					if check := (RefreshPolicy{}).CredentialCheck(view, now, time.Minute, true, caps); !check.Next.IsZero() {
						t.Fatal("backoff rescheduled a non-renewable credential")
					}
				}
			}
			if !full.HasValidAccessToken(now) {
				t.Fatal("refresh eligibility changed access-token validity")
			}
		})
	}
}

func TestClaudeNoRefreshTokenRemovedFromAutoRefreshQueue(t *testing.T) {
	now := time.Now().UTC()
	lead := 4 * time.Hour
	setRefreshLeadFactory(t, "claude", func() *time.Duration { return &lead })
	m := NewManager(nil, &RoundRobinSelector{}, nil)
	m.RegisterExecutor(&countingRefreshExecutor{id: "claude"})
	a, err := m.Register(context.Background(), &Auth{
		ID:       "claude-setup-only",
		Provider: "claude",
		Metadata: map[string]any{
			"type":           "claude",
			"is_setup_token": true,
			"access_token":   "sk-ant-oat01-setup",
			"expired":        now.Add(-time.Hour).Format(time.RFC3339),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	loop := newAuthAutoRefreshLoop(m, time.Second, 1)
	loop.rebuild(now)
	if _, ok := loop.peek(); ok {
		t.Fatal("setup-token credential queued by rebuild")
	}
	loop.upsert(a.ID, now)
	loop.queueReschedule(a.ID)
	loop.applyDirty(now)
	if _, ok := loop.peek(); ok {
		t.Fatal("setup-token credential retained by dirty reschedule")
	}
	loop.upsert(a.ID, now)
	loop.handleDue(context.Background(), now)
	if _, ok := loop.peek(); ok {
		t.Fatal("setup-token credential requeued by due handler")
	}
	if len(loop.jobs) != 0 {
		t.Fatal("setup-token credential submitted for refresh")
	}

	// A later credential update adding refresh_token must restore scheduling without restarting the loop.
	a.Metadata["refresh_token"] = "restored-refresh"
	if _, errUpdate := m.Update(context.Background(), a); errUpdate != nil {
		t.Fatal(errUpdate)
	}
	loop.queueReschedule(a.ID)
	loop.applyDirty(now)
	if next, ok := loop.peek(); !ok || next.After(now) {
		t.Fatal("renewable Claude credential was not scheduled after update")
	}
	loop.handleDue(context.Background(), now)
	if len(loop.jobs) != 1 {
		t.Fatal("renewable Claude credential was not submitted for refresh")
	}
}

func TestClaudeRevokedSetupTokenStaysUnavailableOnRescheduleAndForceRefresh_Issue9355(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	lead := 4 * time.Hour
	setRefreshLeadFactory(t, "claude", func() *time.Duration { return &lead })

	const (
		modelID      = "claude-opus-5-6-issue9355"
		revokedToken = "sk-ant-oat01-revoked-a"
		freshToken   = "sk-ant-oat01-fresh-a"
	)

	exec := &claudeNoOpRefreshExecutor{
		revokedTokens: map[string]struct{}{revokedToken: {}},
	}
	m := NewManager(nil, &FillFirstSelector{}, nil)
	m.RegisterExecutor(exec)

	loop := newAuthAutoRefreshLoop(m, time.Second, 1)
	m.mu.Lock()
	m.refreshLoop = loop
	m.mu.Unlock()

	authA := &Auth{
		ID:       "claude-a.json",
		FileName: "claude-a.json",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"type":           "claude",
			"is_setup_token": true,
			"access_token":   revokedToken,
			"refresh_token":  "",
			"expired":        now.Add(365 * 24 * time.Hour).Format(time.RFC3339),
		},
	}
	authB := &Auth{
		ID:       "claude-b.json",
		FileName: "claude-b.json",
		Provider: "claude",
		Disabled: true,
		Status:   StatusDisabled,
		Metadata: map[string]any{
			"type":           "claude",
			"is_setup_token": true,
			"access_token":   "sk-ant-oat01-b",
			"refresh_token":  "",
			"disabled":       true,
			"expired":        now.Add(365 * 24 * time.Hour).Format(time.RFC3339),
		},
	}

	if _, errReg := m.Register(ctx, authA); errReg != nil {
		t.Fatalf("Register(A) error = %v", errReg)
	}
	if _, errReg := m.Register(ctx, authB); errReg != nil {
		t.Fatalf("Register(B) error = %v", errReg)
	}

	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(authA.ID, "claude", []*registry.ModelInfo{{ID: modelID}})
	reg.RegisterClient(authB.ID, "claude", []*registry.ModelInfo{{ID: modelID}})
	t.Cleanup(func() {
		reg.UnregisterClient(authA.ID)
		reg.UnregisterClient(authB.ID)
	})

	// Step 1: Request hits A and gets 401 "OAuth access token has been revoked.".
	_, errFirst := m.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: modelID}, cliproxyexecutor.Options{})
	if errFirst == nil {
		t.Fatal("first Execute() = nil, want 401")
	}
	after401, ok := m.GetByID(authA.ID)
	if !ok || after401 == nil {
		t.Fatal("auth A missing after 401")
	}
	if after401.Status != StatusError || !after401.Unavailable || after401.RejectedAccessToken != revokedToken {
		t.Fatalf("after 401: status=%s unavailable=%v rejected=%q, want error/true/%q",
			after401.Status, after401.Unavailable, after401.RejectedAccessToken, revokedToken)
	}

	// Second request returns 503 without contacting upstream again.
	callsBefore503 := exec.executeCount()
	_, errSecond := m.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: modelID}, cliproxyexecutor.Options{})
	var unavailableErr *Error
	if !errors.As(errSecond, &unavailableErr) || unavailableErr.Code != "auth_unavailable" {
		t.Fatalf("second Execute() error = %v, want auth_unavailable", errSecond)
	}
	if exec.executeCount() != callsBefore503 {
		t.Fatalf("second Execute() contacted upstream (%d -> %d calls)", callsBefore503, exec.executeCount())
	}

	// Step 2: Enable B and re-register the Claude executor (as runtimeAuthSyncHook does on PATCH /v8/management/credentials/status).
	updatedB, committed, errModify := m.Modify(ctx, authB.ID, 0, func(current *Auth) error {
		current.Disabled = false
		current.Status = StatusActive
		current.Metadata["disabled"] = false
		return nil
	})
	if errModify != nil || !committed || updatedB == nil {
		t.Fatalf("enable B failed: committed=%v err=%v", committed, errModify)
	}
	m.RegisterExecutor(exec)

	// Drain dirty reschedules and run any due refresh jobs synchronously (deterministic, no sleep).
	loop.applyDirty(now)
	loop.handleDue(ctx, now)
	for len(loop.jobs) > 0 {
		job := <-loop.jobs
		if release, okBegin := m.beginAutoRefreshJob(ctx, job); okBegin {
			func() {
				defer release()
				refreshCtx := withAutoRefreshPersistDone(withBackgroundRefresh(ctx), release)
				_, _ = m.refreshAuthForRequestAtEpoch(refreshCtx, job.id, "", job.registrationEpoch)
			}()
		}
		m.finishRefreshJob(job, time.Time{}, false)
	}

	// Step 3: A must remain in error/unavailable with its rejected token preserved and no refresh executed.
	afterEnableB, _ := m.GetByID(authA.ID)
	if afterEnableB.Status != StatusError || !afterEnableB.Unavailable || afterEnableB.RejectedAccessToken != revokedToken {
		t.Fatalf("after enabling B: status=%s unavailable=%v rejected=%q, want error/true/%q",
			afterEnableB.Status, afterEnableB.Unavailable, afterEnableB.RejectedAccessToken, revokedToken)
	}
	if gotRefreshes := exec.refreshCalls.Load(); gotRefreshes != 0 {
		t.Fatalf("exec.Refresh calls after enabling B = %d, want 0", gotRefreshes)
	}

	// Manual ForceRefreshAuth on the revoked setup-token must fail cleanly without calling Refresh or clearing 401 state.
	if _, errForce := m.ForceRefreshAuth(ctx, authA.ID); errForce == nil || !strings.Contains(errForce.Error(), "does not support token refresh") {
		t.Fatalf("ForceRefreshAuth(revoked setup-token) error = %v, want unsupported refresh error", errForce)
	}
	afterForce, _ := m.GetByID(authA.ID)
	if afterForce.Status != StatusError || !afterForce.Unavailable || afterForce.RejectedAccessToken != revokedToken {
		t.Fatalf("after ForceRefreshAuth: status=%s unavailable=%v rejected=%q, want error/true/%q",
			afterForce.Status, afterForce.Unavailable, afterForce.RejectedAccessToken, revokedToken)
	}
	if gotRefreshes := exec.refreshCalls.Load(); gotRefreshes != 0 {
		t.Fatalf("exec.Refresh calls after ForceRefreshAuth = %d, want 0", gotRefreshes)
	}

	// Step 4: Disable B again and send another request -> must return 503 without routing to A.
	if _, committedDisable, errDisable := m.Modify(ctx, authB.ID, 0, func(current *Auth) error {
		current.Disabled = true
		current.Status = StatusDisabled
		current.Metadata["disabled"] = true
		return nil
	}); errDisable != nil || !committedDisable {
		t.Fatalf("disable B failed: committed=%v err=%v", committedDisable, errDisable)
	}
	callsBeforeThird := exec.executeCount()
	_, errThird := m.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: modelID}, cliproxyexecutor.Options{})
	if !errors.As(errThird, &unavailableErr) || unavailableErr.Code != "auth_unavailable" {
		t.Fatalf("third Execute() error = %v, want auth_unavailable", errThird)
	}
	if exec.executeCount() != callsBeforeThird {
		t.Fatalf("revoked setup-token A was routed again (%d -> %d calls)", callsBeforeThird, exec.executeCount())
	}

	// Step 5: Replacing A's file with a new setup-token must recover A to active and allow requests.
	replacementA := afterForce.Clone()
	replacementA.Status = StatusActive
	replacementA.Unavailable = false
	replacementA.LastError = nil
	replacementA.RejectedAccessToken = ""
	replacementA.Metadata["access_token"] = freshToken
	if _, errUpdate := m.Update(ctx, replacementA); errUpdate != nil {
		t.Fatalf("Update(A replacement token) error = %v", errUpdate)
	}
	recoveredA, _ := m.GetByID(authA.ID)
	if recoveredA.Status != StatusActive || recoveredA.Unavailable || recoveredA.RejectedAccessToken != "" {
		t.Fatalf("after token replacement: status=%s unavailable=%v rejected=%q, want active/false/empty",
			recoveredA.Status, recoveredA.Unavailable, recoveredA.RejectedAccessToken)
	}
	if _, errFourth := m.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: modelID}, cliproxyexecutor.Options{}); errFourth != nil {
		t.Fatalf("Execute() after token replacement error = %v, want nil", errFourth)
	}
}

func TestClaudeForceRefreshGuardsSetupTokenButAllowsHomeAndRuntime(t *testing.T) {
	ctx := context.Background()

	t.Run("healthy setup-token stays untouched on ForceRefreshAuth and skipped by ForceRefreshAll", func(t *testing.T) {
		m := NewManager(nil, &RoundRobinSelector{}, nil)
		exec := &countingRefreshExecutor{id: "claude"}
		m.RegisterExecutor(exec)

		setupAuth := &Auth{
			ID:       "claude-healthy-setup.json",
			Provider: "claude",
			Status:   StatusActive,
			Runtime:  struct{}{}, // non-RefreshEvaluator runtime must not trigger ForceRefreshAll
			Metadata: map[string]any{
				"type":           "claude",
				"is_setup_token": true,
				"access_token":   "sk-ant-oat01-healthy",
				"refresh_token":  "",
			},
		}
		if _, errReg := m.Register(ctx, setupAuth); errReg != nil {
			t.Fatal(errReg)
		}

		if _, errForce := m.ForceRefreshAuth(ctx, setupAuth.ID); errForce == nil {
			t.Fatal("ForceRefreshAuth(healthy setup-token) = nil, want error")
		}
		cur, _ := m.GetByID(setupAuth.ID)
		if cur.Status != StatusActive || cur.Unavailable || cur.LastError != nil || cur.RefreshError != nil {
			t.Fatalf("healthy setup-token mutated by ForceRefreshAuth: status=%s unavailable=%v lastErr=%v refreshErr=%v",
				cur.Status, cur.Unavailable, cur.LastError, cur.RefreshError)
		}

		results := m.ForceRefreshAll(ctx)
		if len(results) != 0 {
			t.Fatalf("ForceRefreshAll() returned %+v, want empty for setup-token", results)
		}
		if got := exec.refreshCalls.Load(); got != 0 {
			t.Fatalf("exec.Refresh calls = %d, want 0", got)
		}
	})

	t.Run("Home-managed Claude credential without local refresh_token still refreshes", func(t *testing.T) {
		m := NewManager(nil, &RoundRobinSelector{}, nil)
		cfg := &internalconfig.Config{}
		cfg.Home.Enabled = true
		m.SetConfig(cfg)
		exec := &countingRefreshExecutor{id: "claude"}
		m.RegisterExecutor(exec)

		homeAuth := &Auth{
			ID:       "claude-home-managed.json",
			Provider: "claude",
			Status:   StatusActive,
			Metadata: map[string]any{
				"type":         "claude",
				"access_token": "sk-ant-oat01-home",
			},
		}
		if _, errReg := m.Register(ctx, homeAuth); errReg != nil {
			t.Fatal(errReg)
		}

		if _, errForce := m.ForceRefreshAuth(ctx, homeAuth.ID); errForce != nil {
			t.Fatalf("ForceRefreshAuth(home-managed claude) error = %v, want nil", errForce)
		}
		if got := exec.refreshCalls.Load(); got != 1 {
			t.Fatalf("exec.Refresh calls = %d, want 1", got)
		}
	})

	t.Run("Claude credential with RefreshEvaluator runtime still refreshes", func(t *testing.T) {
		m := NewManager(nil, &RoundRobinSelector{}, nil)
		exec := &countingRefreshExecutor{id: "claude"}
		m.RegisterExecutor(exec)

		runtimeAuth := &Auth{
			ID:       "claude-runtime-eval.json",
			Provider: "claude",
			Status:   StatusActive,
			Runtime:  claudeRenewalEvaluator{},
			Metadata: map[string]any{
				"type":         "claude",
				"access_token": "sk-ant-oat01-runtime",
			},
		}
		if _, errReg := m.Register(ctx, runtimeAuth); errReg != nil {
			t.Fatal(errReg)
		}

		if _, errForce := m.ForceRefreshAuth(ctx, runtimeAuth.ID); errForce != nil {
			t.Fatalf("ForceRefreshAuth(runtime evaluator claude) error = %v, want nil", errForce)
		}
		if got := exec.refreshCalls.Load(); got != 1 {
			t.Fatalf("exec.Refresh calls = %d, want 1", got)
		}
	})
}
