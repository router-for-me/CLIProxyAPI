package auth

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
)

func TestIssue8846_RecordRefreshFailure_TOSViolationInvalidatesWeightedAndProjectsDisabled(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	cases := []struct {
		name           string
		terminalUnauth bool
		forceRefresh   bool
		modelID        string
		authID         string
		siblingID      string
	}{
		{
			name:           "tosViolationRefresh",
			terminalUnauth: false,
			forceRefresh:   false,
			modelID:        "issue8846-tos-refresh-model",
			authID:         "issue8846-ag-tos-refresh",
			siblingID:      "issue8846-ag-tos-refresh-sibling",
		},
		{
			name:           "tosViolationUnauth",
			terminalUnauth: true,
			forceRefresh:   true,
			modelID:        "issue8846-tos-unauth-model",
			authID:         "issue8846-ag-tos-unauth",
			siblingID:      "issue8846-ag-tos-unauth-sibling",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			weighted := &WeightedRoundRobinSelector{}
			manager := NewManager(nil, weighted, nil)
			reg := registry.GetGlobalRegistry()
			defer reg.UnregisterClient(tc.authID)
			defer reg.UnregisterClient(tc.siblingID)

			target := &Auth{
				ID:       tc.authID,
				Provider: "antigravity",
				Status:   StatusActive,
				Metadata: map[string]any{
					"access_token":  "tok-target",
					"refresh_token": "rt-target",
					"expired":       now.Add(time.Hour).Format(time.RFC3339),
				},
			}
			if tc.terminalUnauth {
				target.Status = StatusError
				target.Unavailable = true
				target.RequiresSignIn = true
				target.StatusMessage = "unauthorized (refresh token invalid)"
				target.LastError = &Error{
					Code:       "unauthorized",
					Message:    "unauthorized (refresh token invalid)",
					HTTPStatus: http.StatusUnauthorized,
				}
			}
			sibling := &Auth{
				ID:       tc.siblingID,
				Provider: "antigravity",
				Status:   StatusActive,
				Metadata: map[string]any{
					"access_token":  "tok-sibling",
					"refresh_token": "rt-sibling",
					"expired":       now.Add(time.Hour).Format(time.RFC3339),
				},
			}

			regTarget, errRegTarget := manager.Register(ctx, target)
			if errRegTarget != nil {
				t.Fatalf("Register(target) error = %v", errRegTarget)
			}
			regSibling, errRegSibling := manager.Register(ctx, sibling)
			if errRegSibling != nil {
				t.Fatalf("Register(sibling) error = %v", errRegSibling)
			}
			reg.RegisterClient(tc.authID, "antigravity", []*registry.ModelInfo{{ID: tc.modelID}})
			reg.RegisterClient(tc.siblingID, "antigravity", []*registry.ModelInfo{{ID: tc.modelID}})

			// Seed weighted selector state referencing the target credential.
			seedPool := []*Auth{regTarget.Clone(), regSibling.Clone()}
			seedPool[0].Status = StatusActive
			seedPool[0].Unavailable = false
			seedPool[0].LastError = nil
			if _, errPick := weighted.Pick(ctx, "antigravity", tc.modelID, cliproxyexecutor.Options{}, seedPool); errPick != nil {
				t.Fatalf("weighted.Pick() error = %v", errPick)
			}
			if len(weighted.states) == 0 {
				t.Fatal("precondition failed: weighted selector has no seeded state")
			}

			tosErr := typedAntigravityRefreshErr{
				statusCode:   http.StatusForbidden,
				msg:          "code=403, status=PERMISSION_DENIED, Access denied",
				tosViolation: true,
				appealURL:    "https://accounts.google.com/appeal",
				appealText:   "Appeal",
			}
			_ = manager.recordRefreshFailure(ctx, tc.authID, regTarget.Clone(), "", 0, tc.forceRefresh, now, tosErr)

			// Weighted pool entries containing the disabled target must be forgotten.
			weighted.mu.Lock()
			staleWeightedFound := false
			for _, head := range weighted.states {
				for st := head; st != nil; st = st.next {
					if _, ok := st.findMember(tc.authID); ok {
						staleWeightedFound = true
					}
				}
			}
			weighted.mu.Unlock()
			if staleWeightedFound {
				t.Fatalf("weighted selector retained stale pool state for TOS-disabled auth %q", tc.authID)
			}

			// Global model registry must project the TOS-disabled credential as suspended.
			if !reg.IsModelSuspendedForClient(tc.authID, tc.modelID) {
				t.Fatalf("registry.IsModelSuspendedForClient(%q, %q) = false, want true", tc.authID, tc.modelID)
			}
		})
	}

	t.Run("stale_tos_disabled_projection_does_not_suspend_reregistered_auth", func(t *testing.T) {
		manager := NewManager(nil, &RoundRobinSelector{}, nil)
		reg := registry.GetGlobalRegistry()
		const (
			authID  = "issue8846-tos-reregister"
			modelID = "issue8846-tos-reregister-model"
		)
		defer reg.UnregisterClient(authID)

		oldAuth, errRegOld := manager.Register(ctx, &Auth{
			ID:       authID,
			Provider: "antigravity",
			Status:   StatusActive,
			Metadata: map[string]any{"access_token": "old-at", "refresh_token": "old-rt"},
		})
		if errRegOld != nil {
			t.Fatalf("Register(old) error = %v", errRegOld)
		}
		reg.RegisterClient(authID, "antigravity", []*registry.ModelInfo{{ID: modelID}})

		staleTOSSnapshot := oldAuth.Clone()
		staleTOSSnapshot.Disabled = true
		staleTOSSnapshot.Status = StatusDisabled
		staleTOSSnapshot.Unavailable = true
		staleTOSSnapshot.StatusMessage = "tos_violation"
		staleTOSSnapshot.Generation = oldAuth.Generation + 5
		staleTOSSnapshot.LastError = &Error{HTTPStatus: http.StatusForbidden, Code: "tos_violation", Message: "TOS_VIOLATION"}
		persistTOSViolationMetadata(staleTOSSnapshot, staleTOSSnapshot.LastError)

		manager.Remove(ctx, authID)
		reg.UnregisterClient(authID)

		if _, errRegNew := manager.Register(ctx, &Auth{
			ID:       authID,
			Provider: "antigravity",
			Status:   StatusActive,
			Metadata: map[string]any{"access_token": "new-at", "refresh_token": "new-rt"},
		}); errRegNew != nil {
			t.Fatalf("Register(new) error = %v", errRegNew)
		}
		reg.RegisterClient(authID, "antigravity", []*registry.ModelInfo{{ID: modelID}})

		manager.applyDisabledModelProjections(staleTOSSnapshot, now)
		if reg.IsModelSuspendedForClient(authID, modelID) {
			t.Fatal("stale TOS disabled projection unexpectedly suspended re-registered healthy credential")
		}
	})
}

func TestIssue8846_RecordRefreshFailure_UpsertAuthOutsideManagerLock(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	cases := []struct {
		name              string
		terminalUnauth    bool
		forceRefresh      bool
		failedAccessToken string
		refreshErr        error
	}{
		{
			name:           "was_terminal_unauthorized_path",
			terminalUnauth: true,
			forceRefresh:   true,
			refreshErr: &Error{
				Code:       "unauthorized",
				Message:    "unauthorized",
				HTTPStatus: http.StatusUnauthorized,
			},
		},
		{
			name:              "unauthorized_non_force_rejected_token_path",
			terminalUnauth:    true,
			forceRefresh:      false,
			failedAccessToken: "tok-1",
			refreshErr: &Error{
				Code:       "refresh_failed",
				Message:    "temporary error",
				HTTPStatus: http.StatusBadGateway,
			},
		},
		{
			name:           "regular_path",
			terminalUnauth: false,
			forceRefresh:   false,
			refreshErr: &Error{
				Code:       "unauthorized",
				Message:    "unauthorized",
				HTTPStatus: http.StatusUnauthorized,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			manager := NewManager(nil, &RoundRobinSelector{}, nil)
			authObj := &Auth{
				ID:       "issue8846-lock-" + tc.name,
				Provider: "antigravity",
				Status:   StatusActive,
				Metadata: map[string]any{
					"access_token":  "tok-1",
					"refresh_token": "rt-1",
					"expired":       now.Add(-time.Minute).Format(time.RFC3339),
				},
			}
			if tc.terminalUnauth {
				authObj.Status = StatusError
				authObj.Unavailable = true
				authObj.LastError = &Error{
					Code:       "unauthorized",
					Message:    "unauthorized",
					HTTPStatus: http.StatusUnauthorized,
				}
			}

			regAuth, errReg := manager.Register(ctx, authObj)
			if errReg != nil {
				t.Fatalf("Register() error = %v", errReg)
			}

			changes, unsub := manager.WatchAuthChanges(regAuth.ID)
			defer unsub()

			// Block scheduler.upsertAuth on s.mu.Lock so we can deterministically verify
			// that recordRefreshFailure releases m.mu before invoking scheduler.upsertAuth.
			manager.scheduler.mu.Lock()
			schedLocked := true
			defer func() {
				if schedLocked {
					manager.scheduler.mu.Unlock()
				}
			}()

			done := make(chan struct{})
			go func() {
				defer close(done)
				_ = manager.recordRefreshFailure(ctx, regAuth.ID, regAuth.Clone(), tc.failedAccessToken, 0, tc.forceRefresh, now, tc.refreshErr)
			}()

			select {
			case <-changes:
			case <-time.After(time.Second):
				t.Fatal("timed out waiting for auth change notification")
			}

			muAcquired := make(chan struct{})
			go func() {
				manager.mu.RLock()
				manager.mu.RUnlock()
				close(muAcquired)
			}()

			heldManagerLock := false
			select {
			case <-muAcquired:
			case <-time.After(500 * time.Millisecond):
				heldManagerLock = true
			}

			manager.scheduler.mu.Unlock()
			schedLocked = false
			<-done
			<-muAcquired

			if heldManagerLock {
				t.Fatal("recordRefreshFailure held m.mu.Lock while calling scheduler.upsertAuth")
			}
		})
	}
}

func TestIssue8846_RecordRefreshFailure_UnauthorizedNonForcePath(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	t.Run("tos_violation_disables_even_when_not_force_refresh", func(t *testing.T) {
		manager := NewManager(nil, &RoundRobinSelector{}, nil)
		authObj := &Auth{
			ID:             "issue8846-unauth-nonforce-tos",
			Provider:       "antigravity",
			Status:         StatusError,
			Unavailable:    true,
			RequiresSignIn: true,
			StatusMessage:  "unauthorized (refresh token invalid)",
			LastError: &Error{
				Code:       "unauthorized",
				Message:    "unauthorized (refresh token invalid)",
				HTTPStatus: http.StatusUnauthorized,
			},
			Metadata: map[string]any{
				"access_token":  "expired-at",
				"refresh_token": "rt-1",
				"expired":       now.Add(-time.Hour).Format(time.RFC3339),
			},
		}
		regAuth, errReg := manager.Register(ctx, authObj)
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}

		tosErr := typedAntigravityRefreshErr{
			statusCode:   http.StatusForbidden,
			msg:          "code=403, status=PERMISSION_DENIED, Access denied",
			tosViolation: true,
		}
		_ = manager.recordRefreshFailure(ctx, regAuth.ID, regAuth.Clone(), "expired-at", 0, false, now, tosErr)

		updated, ok := manager.GetByID(regAuth.ID)
		if !ok || updated == nil {
			t.Fatal("GetByID() returned nil")
		}
		if !updated.Disabled || updated.Status != StatusDisabled || updated.StatusMessage != "tos_violation" {
			t.Fatalf("state = (disabled=%v status=%q msg=%q), want disabled/tos_violation", updated.Disabled, updated.Status, updated.StatusMessage)
		}
		if updated.RequiresSignIn {
			t.Fatal("RequiresSignIn = true, want false after TOS disablement")
		}
	})

	t.Run("account_on_hold_disables_even_when_not_force_refresh", func(t *testing.T) {
		manager := NewManager(nil, &RoundRobinSelector{}, nil)
		authObj := &Auth{
			ID:             "issue8846-unauth-nonforce-hold",
			Provider:       "claude",
			Status:         StatusError,
			Unavailable:    true,
			RequiresSignIn: true,
			StatusMessage:  "unauthorized",
			LastError: &Error{
				Code:       "unauthorized",
				Message:    "unauthorized",
				HTTPStatus: http.StatusUnauthorized,
			},
			Metadata: map[string]any{
				"type":          "claude",
				"access_token":  "expired-at",
				"refresh_token": "rt-1",
				"expired":       now.Add(-time.Hour).Format(time.RFC3339),
			},
		}
		regAuth, errReg := manager.Register(ctx, authObj)
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}

		holdErr := errors.New(`token refresh failed with status 400: {"error": "invalid_grant", "error_description": "account_on_hold"}`)
		_ = manager.recordRefreshFailure(ctx, regAuth.ID, regAuth.Clone(), "expired-at", 0, false, now, holdErr)

		updated, ok := manager.GetByID(regAuth.ID)
		if !ok || updated == nil {
			t.Fatal("GetByID() returned nil")
		}
		if !updated.Disabled || updated.Status != StatusDisabled || updated.StatusMessage != claudeAccountOnHoldCode {
			t.Fatalf("state = (disabled=%v status=%q msg=%q), want disabled/account_on_hold", updated.Disabled, updated.Status, updated.StatusMessage)
		}
		if updated.RequiresSignIn {
			t.Fatal("RequiresSignIn = true, want false after account_on_hold disablement")
		}
	})

	t.Run("ordinary_error_with_rejected_token_bumps_generation_and_notifies", func(t *testing.T) {
		manager := NewManager(nil, &RoundRobinSelector{}, nil)
		authObj := &Auth{
			ID:             "issue8846-unauth-nonforce-ordinary",
			Provider:       "antigravity",
			Status:         StatusError,
			Unavailable:    true,
			RequiresSignIn: true,
			StatusMessage:  "unauthorized",
			LastError: &Error{
				Code:       "unauthorized",
				Message:    "unauthorized",
				HTTPStatus: http.StatusUnauthorized,
			},
			Metadata: map[string]any{
				"access_token":  "tok-rejected",
				"refresh_token": "rt-1",
				"expired":       now.Add(-time.Hour).Format(time.RFC3339),
			},
		}
		regAuth, errReg := manager.Register(ctx, authObj)
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		genBefore := regAuth.Generation

		changes, unsub := manager.WatchAuthChanges(regAuth.ID)
		defer unsub()

		transientErr := &Error{
			Code:       "refresh_failed",
			Message:    "upstream temporary error",
			HTTPStatus: http.StatusBadGateway,
		}
		_ = manager.recordRefreshFailure(ctx, regAuth.ID, regAuth.Clone(), "tok-rejected", 0, false, now, transientErr)

		updated, ok := manager.GetByID(regAuth.ID)
		if !ok || updated == nil {
			t.Fatal("GetByID() returned nil")
		}
		if updated.RejectedAccessToken != "tok-rejected" {
			t.Fatalf("RejectedAccessToken = %q, want %q", updated.RejectedAccessToken, "tok-rejected")
		}
		if updated.Generation <= genBefore {
			t.Fatalf("Generation = %d, want > %d after mutating RejectedAccessToken", updated.Generation, genBefore)
		}
		if !hasUnauthorizedAuthFailure(updated) {
			t.Fatal("terminal unauthorized state was unexpectedly cleared by ordinary error")
		}
		select {
		case <-changes:
		default:
			t.Fatal("expected auth change notification after mutating RejectedAccessToken")
		}
	})
}

func TestIssue8846_RecordRefreshFailure_TOSViolationRefreshClearsRequiresSignIn(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	t.Run("after_prior_rejected_refresh_partition", func(t *testing.T) {
		manager := NewManager(nil, &RoundRobinSelector{}, nil)
		authObj := &Auth{
			ID:                   "issue8846-tos-after-rejected-rt",
			Provider:             "antigravity",
			Status:               StatusActive,
			RequiresSignIn:       true,
			RejectedRefreshToken: "rt-1",
			RefreshError: &Error{
				Code:       antigravityTerminalOAuthGrantCode,
				Message:    "prior terminal grant error",
				HTTPStatus: http.StatusBadRequest,
				Retryable:  false,
			},
			Metadata: map[string]any{
				"access_token":  "live-at",
				"refresh_token": "rt-1",
				"expired":       now.Add(time.Hour).Format(time.RFC3339),
			},
		}
		regAuth, errReg := manager.Register(ctx, authObj)
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}

		tosErr := typedAntigravityRefreshErr{
			statusCode:   http.StatusForbidden,
			msg:          "code=403, status=PERMISSION_DENIED, Access denied",
			tosViolation: true,
		}
		_ = manager.recordRefreshFailure(ctx, regAuth.ID, regAuth.Clone(), "", 0, false, now, tosErr)

		updated, ok := manager.GetByID(regAuth.ID)
		if !ok || updated == nil {
			t.Fatal("GetByID() returned nil")
		}
		if !updated.Disabled || updated.Status != StatusDisabled || updated.StatusMessage != "tos_violation" {
			t.Fatalf("state = (disabled=%v status=%q msg=%q), want disabled/tos_violation", updated.Disabled, updated.Status, updated.StatusMessage)
		}
		if updated.RequiresSignIn {
			t.Fatal("RequiresSignIn = true, want false on tosViolationRefresh")
		}
		if updated.RejectedRefreshToken != "" || updated.RejectedSIWCRefreshToken != "" {
			t.Fatalf("rejected refresh tokens = (%q, %q), want empty", updated.RejectedRefreshToken, updated.RejectedSIWCRefreshToken)
		}
		if updated.RefreshError == nil || updated.RefreshError.Code != "tos_violation" {
			t.Fatalf("RefreshError = %+v, want code tos_violation", updated.RefreshError)
		}
		if state := updated.RenewalStateAt(now); state == RenewalStateSignInRequired || state == RenewalStateExpiredSignInRequired {
			t.Fatalf("RenewalStateAt() = %q, must not report sign-in required for TOS-disabled credential", state)
		}
	})

	t.Run("after_terminal_refresh_match", func(t *testing.T) {
		manager := NewManager(nil, &RoundRobinSelector{}, nil)
		authObj := &Auth{
			ID:       "issue8846-tos-terminal-match",
			Provider: "gemini-cli",
			Status:   StatusActive,
			Metadata: map[string]any{
				"access_token":  "live-at",
				"refresh_token": "rt-1",
				"expired":       now.Add(time.Hour).Format(time.RFC3339),
			},
		}
		regAuth, errReg := manager.Register(ctx, authObj)
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}

		tosTerminalErr := typedAntigravityRefreshErr{
			statusCode:   http.StatusForbidden,
			msg:          "token_revoked: account suspended for policy violation",
			tosViolation: true,
		}
		_ = manager.recordRefreshFailure(ctx, regAuth.ID, regAuth.Clone(), "", 0, false, now, tosTerminalErr)

		updated, ok := manager.GetByID(regAuth.ID)
		if !ok || updated == nil {
			t.Fatal("GetByID() returned nil")
		}
		if !updated.Disabled || updated.Status != StatusDisabled || updated.StatusMessage != "tos_violation" {
			t.Fatalf("state = (disabled=%v status=%q msg=%q), want disabled/tos_violation", updated.Disabled, updated.Status, updated.StatusMessage)
		}
		if updated.RequiresSignIn {
			t.Fatal("RequiresSignIn = true, want false on tosViolationRefresh")
		}
		if updated.RejectedRefreshToken != "" || updated.RejectedSIWCRefreshToken != "" {
			t.Fatalf("rejected refresh tokens = (%q, %q), want empty", updated.RejectedRefreshToken, updated.RejectedSIWCRefreshToken)
		}
		if updated.RefreshError == nil || updated.RefreshError.Code != "tos_violation" {
			t.Fatalf("RefreshError = %+v, want code tos_violation", updated.RefreshError)
		}
	})
}

func TestIssue8846_ForceRefreshAll_SkipsStatusDisabled(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	executor := &countingRefreshExecutor{id: "codex"}
	manager.RegisterExecutor(executor)

	auths := []*Auth{
		{
			ID:       "issue8846-active",
			Provider: "codex",
			Status:   StatusActive,
			Metadata: map[string]any{"refresh_token": "rt-active"},
		},
		{
			ID:       "issue8846-flag-disabled",
			Provider: "codex",
			Status:   StatusActive,
			Disabled: true,
			Metadata: map[string]any{"refresh_token": "rt-flag-disabled"},
		},
		{
			ID:       "issue8846-status-disabled",
			Provider: "codex",
			Status:   StatusDisabled,
			Disabled: false,
			Metadata: map[string]any{"refresh_token": "rt-status-disabled"},
		},
	}
	for _, a := range auths {
		if _, errReg := manager.Register(ctx, a); errReg != nil {
			t.Fatalf("Register(%s) error = %v", a.ID, errReg)
		}
	}

	results := manager.ForceRefreshAll(ctx)
	if len(results) != 1 || results[0].ID != "issue8846-active" || !results[0].Success {
		t.Fatalf("ForceRefreshAll() = %+v, want only [issue8846-active] refreshed", results)
	}
	if calls := executor.refreshCalls.Load(); calls != 1 {
		t.Fatalf("executor.refreshCalls = %d, want 1", calls)
	}
}
func TestIssue8846_RecordRefreshFailure_TOSViolationInvalidatesSessionAffinity(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	tosErr := typedAntigravityRefreshErr{
		statusCode:   http.StatusForbidden,
		msg:          "code=403, status=PERMISSION_DENIED, Access denied",
		tosViolation: true,
		appealURL:    "https://accounts.google.com/appeal",
		appealText:   "Appeal",
	}

	makeTarget := func(id string, terminalUnauth bool) *Auth {
		target := &Auth{
			ID:       id,
			Provider: "antigravity",
			Status:   StatusActive,
			Metadata: map[string]any{
				"access_token":  "tok-target",
				"refresh_token": "rt-target",
				"expired":       now.Add(time.Hour).Format(time.RFC3339),
			},
		}
		if terminalUnauth {
			target.Status = StatusError
			target.Unavailable = true
			target.RequiresSignIn = true
			target.StatusMessage = "unauthorized (refresh token invalid)"
			target.LastError = &Error{
				Code:       "unauthorized",
				Message:    "unauthorized (refresh token invalid)",
				HTTPStatus: http.StatusUnauthorized,
			}
		}
		return target
	}

	rebindAnyCases := []struct {
		name           string
		terminalUnauth bool
		forceRefresh   bool
	}{
		{name: "tosViolationRefresh_rebind_any", terminalUnauth: false, forceRefresh: false},
		{name: "tosViolationUnauth_rebind_any", terminalUnauth: true, forceRefresh: true},
	}

	for _, tc := range rebindAnyCases {
		t.Run(tc.name, func(t *testing.T) {
			weighted := &WeightedRoundRobinSelector{}
			selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
				Fallback: weighted,
				TTL:      time.Hour,
				RebindOn: SessionAffinityRebindOnAny,
			})
			defer selector.Stop()
			manager := NewManager(nil, selector, nil)

			const modelID = "issue8846-sticky-model"
			authID := "issue8846-sticky-" + tc.name
			regTarget, errReg := manager.Register(ctx, makeTarget(authID, tc.terminalUnauth))
			if errReg != nil {
				t.Fatalf("Register() error = %v", errReg)
			}
			seedAuth := regTarget.Clone()
			seedAuth.Status = StatusActive
			seedAuth.Unavailable = false
			seedAuth.LastError = nil

			// Establish an explicit session binding.
			explicitOpts := cliproxyexecutor.Options{
				Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-explicit-" + tc.name}},
				Metadata: make(map[string]any),
			}
			if _, errPick := selector.Pick(ctx, "antigravity", modelID, explicitOpts, []*Auth{seedAuth}); errPick != nil {
				t.Fatalf("selector.Pick(explicit) error = %v", errPick)
			}
			if found, status := manager.LookupSessionAffinity("antigravity", modelID, "sess-explicit-"+tc.name); status != "bound" || found == nil || found.ID != authID {
				t.Fatalf("precondition explicit LookupSessionAffinity = (%v, %q), want (%q, bound)", found, status, authID)
			}

			// Establish an LCP session binding.
			lcpOpts := cliproxyexecutor.Options{
				OriginalRequest: []byte(`{"messages":[{"role":"system","content":"sys-8846"},{"role":"user","content":"user-8846-turn-1"}]}`),
				Metadata: map[string]any{
					cliproxyexecutor.CallerScopeMetadataKey: "scope-8846",
				},
			}
			if _, errPick := selector.Pick(ctx, "antigravity", modelID, lcpOpts, []*Auth{seedAuth}); errPick != nil {
				t.Fatalf("selector.Pick(lcp) error = %v", errPick)
			}
			lcpSessionID, _ := lcpOpts.Metadata[cliproxyexecutor.LCPAffinitySessionIDMetadataKey].(string)
			if lcpSessionID == "" {
				t.Fatal("precondition failed: missing LCPAffinitySessionIDMetadataKey")
			}
			if found, status := manager.LookupSessionAffinity("antigravity", modelID, lcpSessionID); status != "bound" || found == nil || found.ID != authID {
				t.Fatalf("precondition LCP LookupSessionAffinity = (%v, %q), want (%q, bound)", found, status, authID)
			}

			_ = manager.recordRefreshFailure(ctx, authID, regTarget.Clone(), "", 0, tc.forceRefresh, now, tosErr)

			if found, status := manager.LookupSessionAffinity("antigravity", modelID, "sess-explicit-"+tc.name); status != "unbound" || found != nil {
				t.Fatalf("after TOS disablement, explicit LookupSessionAffinity = (%v, %q), want (nil, unbound)", found, status)
			}
			if found, status := manager.LookupSessionAffinity("antigravity", modelID, lcpSessionID); status != "unbound" || found != nil {
				t.Fatalf("after TOS disablement, LCP LookupSessionAffinity = (%v, %q), want (nil, unbound)", found, status)
			}
		})
	}

	t.Run("rebind_never_preserves_sticky_bindings", func(t *testing.T) {
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: &WeightedRoundRobinSelector{},
			TTL:      time.Hour,
			RebindOn: SessionAffinityRebindOnNever,
		})
		defer selector.Stop()
		manager := NewManager(nil, selector, nil)

		const (
			authID  = "issue8846-sticky-never"
			modelID = "issue8846-sticky-never-model"
		)
		regTarget, errReg := manager.Register(ctx, makeTarget(authID, false))
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}

		explicitOpts := cliproxyexecutor.Options{
			Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-never"}},
			Metadata: make(map[string]any),
		}
		if _, errPick := selector.Pick(ctx, "antigravity", modelID, explicitOpts, []*Auth{regTarget.Clone()}); errPick != nil {
			t.Fatalf("selector.Pick(explicit) error = %v", errPick)
		}
		lcpOpts := cliproxyexecutor.Options{
			OriginalRequest: []byte(`{"messages":[{"role":"system","content":"sys-never"},{"role":"user","content":"user-never-turn-1"}]}`),
			Metadata: map[string]any{
				cliproxyexecutor.CallerScopeMetadataKey: "scope-never",
			},
		}
		if _, errPick := selector.Pick(ctx, "antigravity", modelID, lcpOpts, []*Auth{regTarget.Clone()}); errPick != nil {
			t.Fatalf("selector.Pick(lcp) error = %v", errPick)
		}
		lcpSessionID, _ := lcpOpts.Metadata[cliproxyexecutor.LCPAffinitySessionIDMetadataKey].(string)

		_ = manager.recordRefreshFailure(ctx, authID, regTarget.Clone(), "", 0, false, now, tosErr)

		if found, status := manager.LookupSessionAffinity("antigravity", modelID, "sess-never"); status != "bound" || found == nil || found.ID != authID {
			t.Fatalf("rebind-on: never explicit LookupSessionAffinity = (%v, %q), want (%q, bound)", found, status, authID)
		}
		if found, status := manager.LookupSessionAffinity("antigravity", modelID, lcpSessionID); status != "bound" || found == nil || found.ID != authID {
			t.Fatalf("rebind-on: never LCP LookupSessionAffinity = (%v, %q), want (%q, bound)", found, status, authID)
		}
	})

	t.Run("per_model_rebind_never_preserves_protected_model_and_clears_others", func(t *testing.T) {
		const (
			authID         = "issue8846-sticky-per-model"
			protectedModel = "issue8846-protected-model"
			regularModel   = "issue8846-regular-model"
		)
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback:       &WeightedRoundRobinSelector{},
			TTL:            time.Hour,
			RebindOn:       SessionAffinityRebindOnAny,
			RebindOnModels: []string{protectedModel},
		})
		defer selector.Stop()
		manager := NewManager(nil, selector, nil)

		regTarget, errReg := manager.Register(ctx, makeTarget(authID, false))
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}

		// Bind both a protected model and a regular model (explicit + LCP).
		protExpOpts := cliproxyexecutor.Options{
			Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-prot"}},
			Metadata: make(map[string]any),
		}
		if _, errPick := selector.Pick(ctx, "antigravity", protectedModel, protExpOpts, []*Auth{regTarget.Clone()}); errPick != nil {
			t.Fatalf("Pick(protected explicit) error = %v", errPick)
		}
		regExpOpts := cliproxyexecutor.Options{
			Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-reg"}},
			Metadata: make(map[string]any),
		}
		if _, errPick := selector.Pick(ctx, "antigravity", regularModel, regExpOpts, []*Auth{regTarget.Clone()}); errPick != nil {
			t.Fatalf("Pick(regular explicit) error = %v", errPick)
		}
		protLCPOpts := cliproxyexecutor.Options{
			OriginalRequest: []byte(`{"messages":[{"role":"system","content":"sys-prot"},{"role":"user","content":"user-prot-turn-1"}]}`),
			Metadata: map[string]any{
				cliproxyexecutor.CallerScopeMetadataKey: "scope-pm",
			},
		}
		if _, errPick := selector.Pick(ctx, "antigravity", protectedModel, protLCPOpts, []*Auth{regTarget.Clone()}); errPick != nil {
			t.Fatalf("Pick(protected LCP) error = %v", errPick)
		}
		protLCPSessionID, _ := protLCPOpts.Metadata[cliproxyexecutor.LCPAffinitySessionIDMetadataKey].(string)

		regLCPOpts := cliproxyexecutor.Options{
			OriginalRequest: []byte(`{"messages":[{"role":"system","content":"sys-reg"},{"role":"user","content":"user-reg-turn-1"}]}`),
			Metadata: map[string]any{
				cliproxyexecutor.CallerScopeMetadataKey: "scope-pm",
			},
		}
		if _, errPick := selector.Pick(ctx, "antigravity", regularModel, regLCPOpts, []*Auth{regTarget.Clone()}); errPick != nil {
			t.Fatalf("Pick(regular LCP) error = %v", errPick)
		}
		regLCPSessionID, _ := regLCPOpts.Metadata[cliproxyexecutor.LCPAffinitySessionIDMetadataKey].(string)

		_ = manager.recordRefreshFailure(ctx, authID, regTarget.Clone(), "", 0, false, now, tosErr)

		if found, status := manager.LookupSessionAffinity("antigravity", protectedModel, "sess-prot"); status != "bound" || found == nil || found.ID != authID {
			t.Fatalf("protected model explicit LookupSessionAffinity = (%v, %q), want (%q, bound)", found, status, authID)
		}
		if found, status := manager.LookupSessionAffinity("antigravity", protectedModel, protLCPSessionID); status != "bound" || found == nil || found.ID != authID {
			t.Fatalf("protected model LCP LookupSessionAffinity = (%v, %q), want (%q, bound)", found, status, authID)
		}
		if found, status := manager.LookupSessionAffinity("antigravity", regularModel, "sess-reg"); status != "unbound" || found != nil {
			t.Fatalf("regular model explicit LookupSessionAffinity = (%v, %q), want (nil, unbound)", found, status)
		}
		if found, status := manager.LookupSessionAffinity("antigravity", regularModel, regLCPSessionID); status != "unbound" || found != nil {
			t.Fatalf("regular model LCP LookupSessionAffinity = (%v, %q), want (nil, unbound)", found, status)
		}

		// Delivering a pre-disablement in-flight success via OnResult must NOT
		// recreate the cleared regular-model LCP binding, while the protected
		// model binding remains intact and unaffected.
		selector.OnResult(Result{
			AuthID:     authID,
			Provider:   "antigravity",
			Model:      regularModel,
			RouteModel: regularModel,
			Success:    true,
			Options:    regLCPOpts,
		})
		// Extend the protected model conversation using its pre-disablement generation
		// to confirm filtered release tracking does not block protected-model updates.
		protExtendOpts := cliproxyexecutor.Options{
			OriginalRequest: []byte(`{"messages":[{"role":"system","content":"sys-prot"},{"role":"user","content":"user-prot-turn-1"},{"role":"assistant","content":"reply-1"},{"role":"user","content":"user-prot-turn-2"}]}`),
			Metadata: map[string]any{
				cliproxyexecutor.CallerScopeMetadataKey:             "scope-pm",
				cliproxyexecutor.SessionAffinityProviderMetadataKey: "antigravity",
				cliproxyexecutor.LCPAffinitySessionIDMetadataKey:    protLCPSessionID,
				lcpReleaseGenerationMetadataKey:                     protLCPOpts.Metadata[lcpReleaseGenerationMetadataKey],
			},
		}
		selector.OnResult(Result{
			AuthID:     authID,
			Provider:   "antigravity",
			Model:      protectedModel,
			RouteModel: protectedModel,
			Success:    true,
			Options:    protExtendOpts,
		})
		if found, status := manager.LookupSessionAffinity("antigravity", regularModel, regLCPSessionID); status != "unbound" || found != nil {
			t.Fatalf("after stale OnResult(Success=true), regular model LCP LookupSessionAffinity = (%v, %q), want (nil, unbound)", found, status)
		}
		if found, status := manager.LookupSessionAffinity("antigravity", protectedModel, protLCPSessionID); status != "bound" || found == nil || found.ID != authID {
			t.Fatalf("after stale OnResult(Success=true), protected model LCP LookupSessionAffinity = (%v, %q), want (%q, bound)", found, status, authID)
		}
		protNS := selector.lcpNamespaceForProvider("antigravity", protectedModel, protExtendOpts.Metadata)
		protTurns := cliproxysession.ExtractCanonicalTurns(protExtendOpts.SourceFormat, protExtendOpts.OriginalRequest)
		protFPs, protMinPrefix, protTails, protEnv := selector.matcher.PrepareExt(protTurns)
		if match, okMatch := selector.matcher.PeekFingerprintsWithContext(protNS, protFPs, protTails, protEnv, protMinPrefix); !okMatch || match.AuthID != authID || match.PrefixLength != len(protFPs) {
			t.Fatalf("protected model extended sequence match = (%+v, %v), want auth=%q prefixLen=%d", match, okMatch, authID, len(protFPs))
		}
	})

	t.Run("per_model_rebind_never_stale_onresult_blocked_after_filter_eviction", func(t *testing.T) {
		const (
			authAID        = "issue8846-evict-a"
			authBID        = "issue8846-evict-b"
			protectedModel = "issue8846-evict-protected"
			regularModel   = "issue8846-evict-regular"
		)
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback:       &WeightedRoundRobinSelector{},
			TTL:            time.Hour,
			RebindOn:       SessionAffinityRebindOnAny,
			RebindOnModels: []string{protectedModel},
		})
		defer selector.Stop()
		// Bound matcher capacity to 1 so disabling B evicts A's filtered release entry.
		selector.matcher = cliproxysession.NewMerklePrefixMatcherWithConfig(cliproxysession.MerklePrefixMatcherConfig{
			TTL:       time.Hour,
			MaxGroups: 1,
		})
		manager := NewManager(nil, selector, nil)

		regA, errRegA := manager.Register(ctx, makeTarget(authAID, false))
		if errRegA != nil {
			t.Fatalf("Register(A) error = %v", errRegA)
		}
		regB, errRegB := manager.Register(ctx, makeTarget(authBID, false))
		if errRegB != nil {
			t.Fatalf("Register(B) error = %v", errRegB)
		}

		regAOpts := cliproxyexecutor.Options{
			OriginalRequest: []byte(`{"messages":[{"role":"system","content":"sys-evict-a"},{"role":"user","content":"user-evict-a-turn-1"}]}`),
			Metadata: map[string]any{
				cliproxyexecutor.CallerScopeMetadataKey: "scope-evict",
			},
		}
		if _, errPick := selector.Pick(ctx, "antigravity", regularModel, regAOpts, []*Auth{regA.Clone()}); errPick != nil {
			t.Fatalf("Pick(A regular LCP) error = %v", errPick)
		}
		regASessionID, _ := regAOpts.Metadata[cliproxyexecutor.LCPAffinitySessionIDMetadataKey].(string)
		if regASessionID == "" {
			t.Fatal("precondition failed: missing LCP session ID for A")
		}

		// Disable A (records A's filtered release), then disable B (evicts A's filtered release entry).
		_ = manager.recordRefreshFailure(ctx, authAID, regA.Clone(), "", 0, false, now, tosErr)
		_ = manager.recordRefreshFailure(ctx, authBID, regB.Clone(), "", 0, false, now, tosErr)

		// Deliver A's pre-disablement in-flight success after its filtered entry was evicted.
		selector.OnResult(Result{
			AuthID:     authAID,
			Provider:   "antigravity",
			Model:      regularModel,
			RouteModel: regularModel,
			Success:    true,
			Options:    regAOpts,
		})
		if found, status := manager.LookupSessionAffinity("antigravity", regularModel, regASessionID); status != "unbound" || found != nil {
			t.Fatalf("after filter eviction and stale OnResult, LookupSessionAffinity = (%v, %q), want (nil, unbound)", found, status)
		}
	})

	t.Run("stale_tos_disabled_affinity_invalidation_does_not_clear_reregistered_auth", func(t *testing.T) {
		const (
			authID  = "issue8846-sticky-reregister"
			modelID = "issue8846-sticky-reregister-model"
		)
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: &WeightedRoundRobinSelector{},
			TTL:      time.Hour,
			RebindOn: SessionAffinityRebindOnAny,
		})
		defer selector.Stop()
		manager := NewManager(nil, selector, nil)

		oldAuth, errRegOld := manager.Register(ctx, makeTarget(authID, false))
		if errRegOld != nil {
			t.Fatalf("Register(old) error = %v", errRegOld)
		}
		staleTOSSnapshot := oldAuth.Clone()
		staleTOSSnapshot.Disabled = true
		staleTOSSnapshot.Status = StatusDisabled
		staleTOSSnapshot.Unavailable = true
		staleTOSSnapshot.StatusMessage = "tos_violation"
		staleTOSSnapshot.Generation = oldAuth.Generation + 1
		staleTOSSnapshot.LastError = &Error{HTTPStatus: http.StatusForbidden, Code: "tos_violation", Message: "TOS_VIOLATION"}
		persistTOSViolationMetadata(staleTOSSnapshot, staleTOSSnapshot.LastError)

		manager.Remove(ctx, authID)
		newAuth, errRegNew := manager.Register(ctx, &Auth{
			ID:       authID,
			Provider: "antigravity",
			Status:   StatusActive,
			Metadata: map[string]any{"access_token": "new-at", "refresh_token": "new-rt"},
		})
		if errRegNew != nil {
			t.Fatalf("Register(new) error = %v", errRegNew)
		}

		explicitOpts := cliproxyexecutor.Options{
			Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-rereg"}},
			Metadata: make(map[string]any),
		}
		if _, errPick := selector.Pick(ctx, "antigravity", modelID, explicitOpts, []*Auth{newAuth.Clone()}); errPick != nil {
			t.Fatalf("selector.Pick(new explicit) error = %v", errPick)
		}
		lcpOpts := cliproxyexecutor.Options{
			OriginalRequest: []byte(`{"messages":[{"role":"system","content":"sys-rereg"},{"role":"user","content":"user-rereg-turn-1"}]}`),
			Metadata: map[string]any{
				cliproxyexecutor.CallerScopeMetadataKey: "scope-rereg",
			},
		}
		if _, errPick := selector.Pick(ctx, "antigravity", modelID, lcpOpts, []*Auth{newAuth.Clone()}); errPick != nil {
			t.Fatalf("selector.Pick(new LCP) error = %v", errPick)
		}
		lcpSessionID, _ := lcpOpts.Metadata[cliproxyexecutor.LCPAffinitySessionIDMetadataKey].(string)

		// Delayed invalidation from the old registration epoch must leave the new registration's bindings intact.
		manager.invalidateDisabledSessionAffinity(staleTOSSnapshot)

		if found, status := manager.LookupSessionAffinity("antigravity", modelID, "sess-rereg"); status != "bound" || found == nil || found.ID != authID {
			t.Fatalf("after stale invalidation, explicit LookupSessionAffinity = (%v, %q), want (%q, bound)", found, status, authID)
		}
		if found, status := manager.LookupSessionAffinity("antigravity", modelID, lcpSessionID); status != "bound" || found == nil || found.ID != authID {
			t.Fatalf("after stale invalidation, LCP LookupSessionAffinity = (%v, %q), want (%q, bound)", found, status, authID)
		}
	})
}
