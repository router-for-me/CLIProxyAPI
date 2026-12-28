package auth

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

func TestManager_ResetQuota_ClearsNonQuotaModelAndAuthCooldowns(t *testing.T) {
	withQuotaCooldownEnabled(t)

	prevTransient := transientErrorCooldownSeconds.Load()
	SetTransientErrorCooldownSeconds(60)
	t.Cleanup(func() { transientErrorCooldownSeconds.Store(prevTransient) })

	cases := []struct {
		name            string
		model           string
		credentialScope bool
		err             *Error
		retryAfter      time.Duration
	}{
		{
			name:  "status zero unknown model error",
			model: "gpt-6.3-astra",
			err:   &Error{Message: "unexpected upstream failure"},
		},
		{
			name:  "transient 503 model error",
			model: "gpt-6.3-astra",
			err:   &Error{Code: "service_unavailable", Message: "upstream 503", HTTPStatus: http.StatusServiceUnavailable, Retryable: true},
		},
		{
			name:  "forced 403 model error",
			model: "gpt-6.3-astra",
			err:   &Error{Code: ErrorCodeForceCooldown, Message: "forbidden", HTTPStatus: http.StatusForbidden},
		},
		{
			name:  "cloudflare challenge model cooldown",
			model: "gpt-6.3-astra",
			err:   &Error{Code: "cloudflare_challenge", Message: "cf-mitigated: challenge", HTTPStatus: http.StatusForbidden},
		},
		{
			name:       "transient 429 rate limit without quota",
			model:      "gpt-6.3-astra",
			err:        &Error{Code: transientRateLimitErrorCode, Message: "slow down", HTTPStatus: http.StatusTooManyRequests, Retryable: true},
			retryAfter: 30 * time.Second,
		},
		{
			name:            "auth level cloudflare challenge without model states",
			model:           "",
			credentialScope: true,
			err:             &Error{Code: "cloudflare_challenge", Message: "cf-mitigated: challenge", HTTPStatus: http.StatusForbidden},
		},
		{
			name:            "auth level 503 error without model states",
			model:           "",
			credentialScope: true,
			err:             &Error{Code: "service_unavailable", Message: "upstream 503", HTTPStatus: http.StatusServiceUnavailable, Retryable: true},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := WithSkipPersist(context.Background())
			store := &recordingCooldownStateStore{}
			m := NewManager(nil, nil, nil)
			m.SetCooldownStateStore(store)

			authID := "reset-nonquota-" + tc.name
			regModel := tc.model
			if regModel == "" {
				regModel = "gpt-6.3-astra"
			}
			reg := registry.GetGlobalRegistry()
			reg.RegisterClient(authID, "codex", []*registry.ModelInfo{{ID: regModel, Type: "codex"}})
			t.Cleanup(func() { reg.UnregisterClient(authID) })

			if _, errRegister := m.Register(ctx, &Auth{ID: authID, Provider: "codex", Status: StatusActive}); errRegister != nil {
				t.Fatalf("Register() error = %v", errRegister)
			}

			res := Result{
				AuthID:          authID,
				Provider:        "codex",
				Model:           tc.model,
				CredentialScope: tc.credentialScope,
				Success:         false,
				Error:           tc.err,
				ExecutionSeq:    m.nextExecutionSeq(),
			}
			if tc.retryAfter > 0 {
				retry := tc.retryAfter
				res.RetryAfter = &retry
			}
			m.MarkResult(ctx, res)

			before, _ := m.GetByID(authID)
			now := time.Now()
			if views := CooldownSnapshotForAuth(before, now); len(views) == 0 {
				t.Fatalf("expected active cooldown before ResetQuota, got none (auth=%+v)", before)
			}
			if blocked, _, _ := ModelAvailability(before, regModel, now); !blocked {
				t.Fatalf("expected model %q blocked before ResetQuota", regModel)
			}

			updated, _, errReset := m.ResetQuota(ctx, authID)
			if errReset != nil {
				t.Fatalf("ResetQuota() error = %v", errReset)
			}
			afterNow := time.Now()
			if views := CooldownSnapshotForAuth(updated, afterNow); len(views) != 0 {
				t.Fatalf("CooldownSnapshotForAuth() after ResetQuota = %+v, want empty", views)
			}
			if blocked, _, _ := ModelAvailability(updated, regModel, afterNow); blocked {
				t.Fatalf("model %q still blocked after ResetQuota: auth=%+v", regModel, updated)
			}
			if updated.Status != StatusActive || updated.Unavailable || updated.StatusMessage != "" || updated.LastError != nil || !updated.NextRetryAfter.IsZero() {
				t.Fatalf("auth not clean after ResetQuota: status=%q unavailable=%v msg=%q err=%+v next=%v",
					updated.Status, updated.Unavailable, updated.StatusMessage, updated.LastError, updated.NextRetryAfter)
			}
			if records := store.savedRecords(); len(records) != 0 {
				t.Fatalf("cooldown store still holds records after ResetQuota: %+v", records)
			}
			if count := reg.GetModelCount(regModel); count == 0 {
				t.Fatalf("registry model count for %q = 0 after ResetQuota, want > 0", regModel)
			}
		})
	}
}

func TestManager_ResetQuota_ClearsMixedQuotaAndMaskedNonQuotaCooldown(t *testing.T) {
	withQuotaCooldownEnabled(t)

	ctx := WithSkipPersist(context.Background())
	m := NewManager(nil, nil, nil)
	authID := "reset-mixed-cooldown"
	model := "gpt-6.3-astra"
	if _, errRegister := m.Register(ctx, &Auth{ID: authID, Provider: "codex", Status: StatusActive}); errRegister != nil {
		t.Fatalf("Register() error = %v", errRegister)
	}

	// Record a non-quota 403 cooldown, then mask it with a longer 429 quota cooldown.
	m.MarkResult(ctx, Result{
		AuthID:       authID,
		Provider:     "codex",
		Model:        model,
		Success:      false,
		ExecutionSeq: m.nextExecutionSeq(),
		Error:        &Error{Code: ErrorCodeForceCooldown, HTTPStatus: http.StatusForbidden, Message: "forbidden"},
	})
	quotaRetry := time.Hour
	m.MarkResult(ctx, Result{
		AuthID:       authID,
		Provider:     "codex",
		Model:        model,
		Success:      false,
		RetryAfter:   &quotaRetry,
		ExecutionSeq: m.nextExecutionSeq(),
		Error:        &Error{Code: "rate_limit_exceeded", HTTPStatus: http.StatusTooManyRequests, Message: "quota"},
	})

	updated, _, errReset := m.ResetQuota(ctx, authID)
	if errReset != nil {
		t.Fatalf("ResetQuota() error = %v", errReset)
	}
	now := time.Now()
	if views := CooldownSnapshotForAuth(updated, now); len(views) != 0 {
		t.Fatalf("CooldownSnapshotForAuth() after mixed reset = %+v, want empty", views)
	}
	if blocked, _, _ := ModelAvailability(updated, model, now); blocked {
		t.Fatalf("model %q still blocked after mixed reset: %+v", model, updated.ModelStates[model])
	}
	if updated.QuotaResetAt.IsZero() {
		t.Fatal("expected QuotaResetAt preserved after mixed reset")
	}
	if state := updated.ModelStates[model]; state == nil || state.QuotaResetAt.IsZero() || state.LastError != nil || state.Unavailable {
		t.Fatalf("unexpected model state after mixed reset: %+v", state)
	}
}

func TestManager_ResetQuota_FencesStaleNonQuotaFailureAndPreserves401AndFreshFailures(t *testing.T) {
	withQuotaCooldownEnabled(t)

	prevTransient := transientErrorCooldownSeconds.Load()
	SetTransientErrorCooldownSeconds(60)
	t.Cleanup(func() { transientErrorCooldownSeconds.Store(prevTransient) })

	ctx := WithSkipPersist(context.Background())
	m := NewManager(nil, nil, nil)
	authID := "reset-nonquota-stale"
	model := "gpt-6.3-astra"
	if _, errRegister := m.Register(ctx, &Auth{
		ID:       authID,
		Provider: "codex",
		Status:   StatusActive,
		Metadata: map[string]any{"access_token": "tok-active", "refresh_token": "rt-active"},
	}); errRegister != nil {
		t.Fatalf("Register() error = %v", errRegister)
	}

	staleSeq := m.nextExecutionSeq()
	m.MarkResult(ctx, Result{
		AuthID:       authID,
		Provider:     "codex",
		Model:        model,
		Success:      false,
		ExecutionSeq: m.nextExecutionSeq(),
		Error:        &Error{Code: "service_unavailable", Message: "upstream 503", HTTPStatus: http.StatusServiceUnavailable, Retryable: true},
	})

	if _, _, errReset := m.ResetQuota(ctx, authID); errReset != nil {
		t.Fatalf("ResetQuota() error = %v", errReset)
	}

	// Late pre-reset 503 must not re-cool the credential.
	m.MarkResult(ctx, Result{
		AuthID:       authID,
		Provider:     "codex",
		Model:        model,
		Success:      false,
		ExecutionSeq: staleSeq,
		Error:        &Error{Code: "service_unavailable", Message: "stale upstream 503", HTTPStatus: http.StatusServiceUnavailable, Retryable: true},
	})
	afterStale, _ := m.GetByID(authID)
	if blocked, _, _ := ModelAvailability(afterStale, model, time.Now()); blocked {
		t.Fatalf("stale pre-reset 503 re-cooled credential: %+v", afterStale.ModelStates[model])
	}

	// Fresh post-reset 503 must still cool normally.
	m.MarkResult(ctx, Result{
		AuthID:       authID,
		Provider:     "codex",
		Model:        model,
		Success:      false,
		ExecutionSeq: m.nextExecutionSeq(),
		Error:        &Error{Code: "service_unavailable", Message: "fresh upstream 503", HTTPStatus: http.StatusServiceUnavailable, Retryable: true},
	})
	afterFresh, _ := m.GetByID(authID)
	if blocked, _, _ := ModelAvailability(afterFresh, model, time.Now()); !blocked {
		t.Fatalf("fresh post-reset 503 did not cool credential: %+v", afterFresh.ModelStates[model])
	}

	// Reset again, then confirm a stale 401 against the unchanged token still condemns it.
	staleAuthSeq := m.nextExecutionSeq()
	if _, _, errReset := m.ResetQuota(ctx, authID); errReset != nil {
		t.Fatalf("second ResetQuota() error = %v", errReset)
	}
	m.MarkResult(ctx, Result{
		AuthID:       authID,
		Provider:     "codex",
		Model:        model,
		Success:      false,
		AccessToken:  "tok-active",
		ExecutionSeq: staleAuthSeq,
		Error:        &Error{Code: "unauthorized", Message: "invalid token", HTTPStatus: http.StatusUnauthorized},
	})
	after401, _ := m.GetByID(authID)
	if after401.RejectedAccessToken != "tok-active" {
		t.Fatalf("RejectedAccessToken = %q, want tok-active", after401.RejectedAccessToken)
	}
}

func TestManager_ResetQuota_PreservesDisabledTOSAndTerminalAuthStates(t *testing.T) {
	withQuotaCooldownEnabled(t)

	prevTransient := transientErrorCooldownSeconds.Load()
	SetTransientErrorCooldownSeconds(60)
	t.Cleanup(func() { transientErrorCooldownSeconds.Store(prevTransient) })

	t.Run("disabled model preserved while sibling cooldown clears", func(t *testing.T) {
		ctx := WithSkipPersist(context.Background())
		m := NewManager(nil, nil, nil)
		authID := "reset-disabled-model"
		if _, errRegister := m.Register(ctx, &Auth{
			ID:       authID,
			Provider: "codex",
			Status:   StatusActive,
			ModelStates: map[string]*ModelState{
				"disabled-model": {
					Status:        StatusDisabled,
					StatusMessage: "tos_violation",
					Unavailable:   true,
				},
			},
		}); errRegister != nil {
			t.Fatalf("Register() error = %v", errRegister)
		}

		m.MarkResult(ctx, Result{
			AuthID:       authID,
			Provider:     "codex",
			Model:        "healthy-sibling",
			Success:      false,
			ExecutionSeq: m.nextExecutionSeq(),
			Error:        &Error{Code: "service_unavailable", Message: "upstream 503", HTTPStatus: http.StatusServiceUnavailable},
		})

		updated, _, errReset := m.ResetQuota(ctx, authID)
		if errReset != nil {
			t.Fatalf("ResetQuota() error = %v", errReset)
		}
		if blocked, _, _ := ModelAvailability(updated, "healthy-sibling", time.Now()); blocked {
			t.Fatalf("sibling model still blocked after ResetQuota: %+v", updated.ModelStates["healthy-sibling"])
		}
		disabledState := updated.ModelStates["disabled-model"]
		if disabledState == nil || disabledState.Status != StatusDisabled || !disabledState.Unavailable || disabledState.StatusMessage != "tos_violation" {
			t.Fatalf("disabled model state altered by ResetQuota: %+v", disabledState)
		}
	})

	t.Run("requires sign in without valid access token preserved", func(t *testing.T) {
		ctx := WithSkipPersist(context.Background())
		m := NewManager(nil, nil, nil)
		authID := "reset-requires-signin"
		next := time.Now().Add(time.Minute)
		if _, errRegister := m.Register(ctx, &Auth{
			ID:             authID,
			Provider:       "codex",
			Status:         StatusError,
			StatusMessage:  "refresh_outcome_unknown",
			Unavailable:    true,
			RequiresSignIn: true,
			NextRetryAfter: next,
			LastError:      &Error{Code: "refresh_outcome_unknown", Message: "sign in required"},
			ModelStates: map[string]*ModelState{
				"gpt-6.3-astra": {
					Status:         StatusError,
					StatusMessage:  "upstream 503",
					Unavailable:    true,
					NextRetryAfter: next,
					LastError:      &Error{Code: "service_unavailable", Message: "upstream 503", HTTPStatus: http.StatusServiceUnavailable},
				},
			},
		}); errRegister != nil {
			t.Fatalf("Register() error = %v", errRegister)
		}

		updated, _, errReset := m.ResetQuota(ctx, authID)
		if errReset != nil {
			t.Fatalf("ResetQuota() error = %v", errReset)
		}
		if !updated.RequiresSignIn || !updated.Unavailable || updated.Status != StatusError || updated.LastError == nil || updated.StatusMessage != "refresh_outcome_unknown" {
			t.Fatalf("RequiresSignIn terminal state altered by ResetQuota: %+v", updated)
		}
	})

	t.Run("rejected active access token with timed 401 cooldown preserved", func(t *testing.T) {
		ctx := WithSkipPersist(context.Background())
		m := NewManager(nil, nil, nil)
		authID := "reset-rejected-token"
		model := "claude-opus-5-6"
		reg := registry.GetGlobalRegistry()
		reg.RegisterClient(authID, "claude", []*registry.ModelInfo{{ID: model, Type: "claude"}})
		t.Cleanup(func() { reg.UnregisterClient(authID) })

		if _, errRegister := m.Register(ctx, &Auth{
			ID:       authID,
			Provider: "claude",
			Status:   StatusActive,
			Metadata: map[string]any{"access_token": "revoked-setup-token"},
		}); errRegister != nil {
			t.Fatalf("Register() error = %v", errRegister)
		}

		m.MarkResult(ctx, Result{
			AuthID:       authID,
			Provider:     "claude",
			Model:        model,
			Success:      false,
			AccessToken:  "revoked-setup-token",
			ExecutionSeq: m.nextExecutionSeq(),
			Error:        &Error{Code: "unauthorized", Message: "token revoked", HTTPStatus: http.StatusUnauthorized},
		})

		updated, _, errReset := m.ResetQuota(ctx, authID)
		if errReset != nil {
			t.Fatalf("ResetQuota() error = %v", errReset)
		}
		if updated.RejectedAccessToken != "revoked-setup-token" {
			t.Fatalf("RejectedAccessToken = %q, want revoked-setup-token", updated.RejectedAccessToken)
		}
		if updated.Status != StatusError || !updated.Unavailable || updated.LastError == nil || updated.StatusMessage == "" {
			t.Fatalf("rejected active token diagnostic/block altered by ResetQuota: status=%q unavailable=%v msg=%q err=%+v",
				updated.Status, updated.Unavailable, updated.StatusMessage, updated.LastError)
		}
		if state := updated.ModelStates[model]; state == nil || !state.Unavailable || state.LastError == nil {
			t.Fatalf("rejected active token model state altered by ResetQuota: %+v", state)
		}
		if count := reg.GetModelCount(model); count != 0 {
			t.Fatalf("registry model count for %q = %d after ResetQuota on rejected token, want 0", model, count)
		}
	})

	t.Run("disabled auth keeps disabled status while clearing timers", func(t *testing.T) {
		ctx := WithSkipPersist(context.Background())
		m := NewManager(nil, nil, nil)
		authID := "reset-disabled-auth"
		next := time.Now().Add(time.Hour)
		if _, errRegister := m.Register(ctx, &Auth{
			ID:             authID,
			Provider:       "codex",
			Disabled:       true,
			Status:         StatusDisabled,
			StatusMessage:  "account_on_hold",
			Unavailable:    true,
			NextRetryAfter: next,
			LastError:      &Error{Code: "account_on_hold", Message: "on hold"},
		}); errRegister != nil {
			t.Fatalf("Register() error = %v", errRegister)
		}

		updated, _, errReset := m.ResetQuota(ctx, authID)
		if errReset != nil {
			t.Fatalf("ResetQuota() error = %v", errReset)
		}
		if !updated.Disabled || updated.Status != StatusDisabled || !updated.Unavailable || updated.StatusMessage != "account_on_hold" {
			t.Fatalf("disabled auth state altered by ResetQuota: %+v", updated)
		}
		if !updated.NextRetryAfter.IsZero() {
			t.Fatalf("expected timed retry cleared on disabled auth, got %v", updated.NextRetryAfter)
		}
	})
}
