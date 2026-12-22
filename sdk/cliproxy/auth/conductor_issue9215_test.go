package auth

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func registerIssue9215Models(t *testing.T, authID, provider string, models ...string) {
	t.Helper()
	reg := registry.GetGlobalRegistry()
	infos := make([]*registry.ModelInfo, 0, len(models))
	for _, id := range models {
		infos = append(infos, &registry.ModelInfo{ID: id, Type: provider})
	}
	reg.RegisterClient(authID, provider, infos)
	t.Cleanup(func() {
		reg.UnregisterClient(authID)
	})
}

func TestManager_Issue9215_StaleFailureAfterResetQuotaDoesNotRedisableCredential(t *testing.T) {
	withQuotaCooldownEnabled(t)

	t.Run("model_scoped_429_after_reset_quota", func(t *testing.T) {
		ctx := WithSkipPersist(context.Background())
		m := NewManager(nil, &RoundRobinSelector{}, nil)
		m.RegisterExecutor(&issue9215ConcurrentExecutor{id: "claude"})
		authID := "issue9215-reset-model"
		model := "claude-test"
		registerIssue9215Models(t, authID, "claude", model)

		if _, errRegister := m.Register(ctx, &Auth{ID: authID, Provider: "claude", Status: StatusActive}); errRegister != nil {
			t.Fatalf("Register returned error: %v", errRegister)
		}

		// Older attempt starts before the quota cooldown and before ResetQuota.
		staleSeq := m.nextExecutionSeq()

		// Another concurrent attempt hits 429 and arms a cooldown.
		retry := time.Hour
		m.MarkResult(ctx, Result{
			AuthID:       authID,
			Provider:     "claude",
			Model:        model,
			Success:      false,
			RetryAfter:   &retry,
			ExecutionSeq: m.nextExecutionSeq(),
			Error:        &Error{Code: "rate_limit_error", Message: "quota exhausted", HTTPStatus: http.StatusTooManyRequests},
		})
		if _, _, errPick := m.pickNext(ctx, "claude", model, cliproxyexecutor.Options{}, nil); errPick == nil {
			t.Fatal("expected credential to be in cooldown before ResetQuota")
		}

		// Explicit quota reset restores availability.
		if _, _, errReset := m.ResetQuota(ctx, authID); errReset != nil {
			t.Fatalf("ResetQuota returned error: %v", errReset)
		}
		if picked, _, errPick := m.pickNext(ctx, "claude", model, cliproxyexecutor.Options{}, nil); errPick != nil || picked == nil || picked.ID != authID {
			t.Fatalf("pickNext after ResetQuota = (%v, %v), want %q", picked, errPick, authID)
		}

		// The stale pre-reset attempt finishes late with a 429 quota error.
		m.MarkResult(ctx, Result{
			AuthID:       authID,
			Provider:     "claude",
			Model:        model,
			Success:      false,
			RetryAfter:   &retry,
			ExecutionSeq: staleSeq,
			Error:        &Error{Code: "rate_limit_error", Message: "stale quota exhausted", HTTPStatus: http.StatusTooManyRequests},
		})

		got, _ := m.GetByID(authID)
		if got.Unavailable || got.Status != StatusActive {
			t.Fatalf("stale 429 after ResetQuota re-disabled auth: unavailable=%v status=%q lastErr=%v", got.Unavailable, got.Status, got.LastError)
		}
		if state := existingModelState(got, model); state != nil && (state.Unavailable || state.Quota.Exceeded || !state.NextRetryAfter.IsZero()) {
			t.Fatalf("stale 429 after ResetQuota re-cooled model state: %+v", state)
		}
		if picked, _, errPick := m.pickNext(ctx, "claude", model, cliproxyexecutor.Options{}, nil); errPick != nil || picked == nil || picked.ID != authID {
			t.Fatalf("pickNext after stale 429 = (%v, %v), want %q", picked, errPick, authID)
		}

		// A fresh attempt started after ResetQuota must still arm cooldown normally.
		m.MarkResult(ctx, Result{
			AuthID:       authID,
			Provider:     "claude",
			Model:        model,
			Success:      false,
			RetryAfter:   &retry,
			ExecutionSeq: m.nextExecutionSeq(),
			Error:        &Error{Code: "rate_limit_error", Message: "fresh quota exhausted", HTTPStatus: http.StatusTooManyRequests},
		})
		if _, _, errPick := m.pickNext(ctx, "claude", model, cliproxyexecutor.Options{}, nil); errPick == nil {
			t.Fatal("fresh 429 after ResetQuota did not arm cooldown")
		}
	})

	t.Run("credential_scoped_429_after_reset_quota_preserves_health_signals_and_affinity", func(t *testing.T) {
		ctx := WithSkipPersist(context.Background())
		selector := NewSessionAffinitySelector(&RoundRobinSelector{})
		m := NewManager(nil, selector, nil)
		m.RegisterExecutor(&issue9215ConcurrentExecutor{id: "claude"})
		store := &recordingCooldownStateStore{}
		m.SetCooldownStateStore(store)

		authID := "issue9215-reset-cred"
		model := "claude-test"
		sibling := "claude-sibling"
		registerIssue9215Models(t, authID, "claude", model, sibling)

		if _, errRegister := m.Register(ctx, &Auth{ID: authID, Provider: "claude", Status: StatusActive}); errRegister != nil {
			t.Fatalf("Register returned error: %v", errRegister)
		}

		// Bind session affinity to this healthy credential.
		opts := cliproxyexecutor.Options{
			Metadata: map[string]any{cliproxyexecutor.CanonicalSessionIDMetadataKey: "sess-issue9215-reset"},
		}
		allowedCtx := internallogging.WithResponseHeadersHolder(ctx)
		internallogging.SetResponseHeaders(allowedCtx, http.Header{
			"Anthropic-Ratelimit-Unified-Status":    {"allowed"},
			"Anthropic-Ratelimit-Unified-5h-Status": {"allowed"},
		})
		m.MarkResult(allowedCtx, Result{
			AuthID:       authID,
			Provider:     "claude",
			Model:        model,
			Success:      true,
			Options:      opts,
			ExecutionSeq: m.nextExecutionSeq(),
		})

		staleSeq := m.nextExecutionSeq()
		retry := 2 * time.Hour
		m.MarkResult(ctx, Result{
			AuthID:          authID,
			Provider:        "claude",
			Model:           model,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retry,
			ExecutionSeq:    m.nextExecutionSeq(),
			Error:           &Error{Code: ErrorCodeCredentialQuota, Message: "account quota exhausted", HTTPStatus: http.StatusTooManyRequests},
		})

		if _, _, errReset := m.ResetQuota(ctx, authID); errReset != nil {
			t.Fatalf("ResetQuota returned error: %v", errReset)
		}
		// Re-establish session affinity on the healthy credential after reset.
		m.MarkResult(allowedCtx, Result{
			AuthID:       authID,
			Provider:     "claude",
			Model:        model,
			Success:      true,
			Options:      opts,
			ExecutionSeq: m.nextExecutionSeq(),
		})

		rejectedCtx := internallogging.WithResponseHeadersHolder(ctx)
		internallogging.SetResponseHeaders(rejectedCtx, http.Header{
			"Anthropic-Ratelimit-Unified-Status":    {"rejected"},
			"Anthropic-Ratelimit-Unified-5h-Status": {"rejected"},
		})
		m.MarkResult(rejectedCtx, Result{
			AuthID:          authID,
			Provider:        "claude",
			Model:           model,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retry,
			Options:         opts,
			ExecutionSeq:    staleSeq,
			Error:           &Error{Code: ErrorCodeCredentialQuota, Message: "stale account quota exhausted", HTTPStatus: http.StatusTooManyRequests},
		})

		got, _ := m.GetByID(authID)
		if got.Unavailable || got.Quota.Exceeded || got.Status != StatusActive {
			t.Fatalf("stale credential-scoped 429 re-disabled auth: unavailable=%v status=%q quota=%+v", got.Unavailable, got.Status, got.Quota)
		}
		if status := got.Quota.Signals["Anthropic-Ratelimit-Unified-Status"]; status != "allowed" {
			t.Fatalf("stale 429 response headers overwrote quota signals: got %q, want allowed", status)
		}
		if records := store.savedRecords(); len(records) != 0 {
			t.Fatalf("stale 429 persisted cooldown records after ResetQuota: %+v", records)
		}
		for _, targetModel := range []string{model, sibling} {
			if picked, _, errPick := m.pickNext(ctx, "claude", targetModel, opts, nil); errPick != nil || picked == nil || picked.ID != authID {
				t.Fatalf("pickNext(%q) after stale 429 = (%v, %v), want %q", targetModel, picked, errPick, authID)
			}
		}
	})

	t.Run("non_quota_401_after_reset_quota_still_condemns_active_token", func(t *testing.T) {
		ctx := WithSkipPersist(context.Background())
		m := NewManager(nil, &RoundRobinSelector{}, nil)
		authID := "issue9215-reset-401"
		model := "claude-test"
		registerIssue9215Models(t, authID, "claude", model)

		if _, errRegister := m.Register(ctx, &Auth{
			ID:       authID,
			Provider: "claude",
			Status:   StatusActive,
			Metadata: map[string]any{"access_token": "tok-active", "refresh_token": "rt-active"},
		}); errRegister != nil {
			t.Fatalf("Register returned error: %v", errRegister)
		}

		staleSeq := m.nextExecutionSeq()
		retry := time.Hour
		m.MarkResult(ctx, Result{
			AuthID:       authID,
			Provider:     "claude",
			Model:        model,
			Success:      false,
			RetryAfter:   &retry,
			ExecutionSeq: m.nextExecutionSeq(),
			Error:        &Error{Code: "rate_limit_error", Message: "quota exhausted", HTTPStatus: http.StatusTooManyRequests},
		})
		if _, _, errReset := m.ResetQuota(ctx, authID); errReset != nil {
			t.Fatalf("ResetQuota returned error: %v", errReset)
		}

		// ResetQuota does not rotate the access token; a 401 against the unchanged
		// active token must still condemn it and record the unauthorized failure.
		m.MarkResult(ctx, Result{
			AuthID:       authID,
			Provider:     "claude",
			Model:        model,
			Success:      false,
			AccessToken:  "tok-active",
			ExecutionSeq: staleSeq,
			Error:        &Error{Code: "unauthorized", Message: "invalid token", HTTPStatus: http.StatusUnauthorized},
		})

		got, _ := m.GetByID(authID)
		if got.RejectedAccessToken != "tok-active" {
			t.Fatalf("RejectedAccessToken = %q, want tok-active", got.RejectedAccessToken)
		}
	})
}

func TestManager_Issue9215_StaleFailureAfterRecoverySuccessDoesNotRedisableCredential(t *testing.T) {
	withQuotaCooldownEnabled(t)

	t.Run("model_recovery_via_newer_success", func(t *testing.T) {
		ctx := WithSkipPersist(context.Background())
		m := NewManager(nil, &RoundRobinSelector{}, nil)
		m.RegisterExecutor(&issue9215ConcurrentExecutor{id: "codex"})
		authID := "issue9215-recover-model"
		model := "gpt-5"
		registerIssue9215Models(t, authID, "codex", model)

		if _, errRegister := m.Register(ctx, &Auth{ID: authID, Provider: "codex", Status: StatusActive}); errRegister != nil {
			t.Fatalf("Register returned error: %v", errRegister)
		}

		staleSeq := m.nextExecutionSeq()
		retry := time.Hour
		m.MarkResult(ctx, Result{
			AuthID:       authID,
			Provider:     "codex",
			Model:        model,
			Success:      false,
			RetryAfter:   &retry,
			ExecutionSeq: m.nextExecutionSeq(),
			Error:        &Error{Code: "rate_limit_error", Message: "quota", HTTPStatus: http.StatusTooManyRequests},
		})

		// A newer attempt succeeds and recovers the model state.
		m.MarkResult(ctx, Result{
			AuthID:       authID,
			Provider:     "codex",
			Model:        model,
			Success:      true,
			ExecutionSeq: m.nextExecutionSeq(),
		})
		if picked, _, errPick := m.pickNext(ctx, "codex", model, cliproxyexecutor.Options{}, nil); errPick != nil || picked == nil || picked.ID != authID {
			t.Fatalf("pickNext after recovery = (%v, %v), want %q", picked, errPick, authID)
		}

		// Older attempt started before recovery now finishes late with a 503 error.
		m.MarkResult(ctx, Result{
			AuthID:       authID,
			Provider:     "codex",
			Model:        model,
			Success:      false,
			ExecutionSeq: staleSeq,
			Error:        &Error{Message: "stale service unavailable", HTTPStatus: http.StatusServiceUnavailable},
		})

		got, _ := m.GetByID(authID)
		if got.Unavailable || got.Status != StatusActive {
			t.Fatalf("stale 503 after recovery re-disabled auth: unavailable=%v status=%q", got.Unavailable, got.Status)
		}
		if state := existingModelState(got, model); state != nil && (state.Unavailable || state.Status != StatusActive || !state.NextRetryAfter.IsZero()) {
			t.Fatalf("stale 503 after recovery re-cooled model state: %+v", state)
		}

		// A newer failure dispatched after recovery must still apply.
		m.MarkResult(ctx, Result{
			AuthID:       authID,
			Provider:     "codex",
			Model:        model,
			Success:      false,
			ExecutionSeq: m.nextExecutionSeq(),
			Error:        &Error{Message: "fresh service unavailable", HTTPStatus: http.StatusServiceUnavailable},
		})
		gotAfterFresh, _ := m.GetByID(authID)
		if state := existingModelState(gotAfterFresh, model); state == nil || !state.Unavailable {
			t.Fatalf("fresh 503 after recovery did not cool model: %+v", state)
		}
	})

	t.Run("auth_level_recovery_via_newer_success", func(t *testing.T) {
		ctx := WithSkipPersist(context.Background())
		m := NewManager(nil, &RoundRobinSelector{}, nil)
		authID := "issue9215-recover-auth"
		if _, errRegister := m.Register(ctx, &Auth{ID: authID, Provider: "codex", Status: StatusActive}); errRegister != nil {
			t.Fatalf("Register returned error: %v", errRegister)
		}

		staleSeq := m.nextExecutionSeq()
		retry := time.Hour
		m.MarkResult(ctx, Result{
			AuthID:       authID,
			Provider:     "codex",
			Success:      false,
			RetryAfter:   &retry,
			ExecutionSeq: m.nextExecutionSeq(),
			Error:        &Error{Message: "quota", HTTPStatus: http.StatusTooManyRequests},
		})
		m.MarkResult(ctx, Result{
			AuthID:       authID,
			Provider:     "codex",
			Success:      true,
			ExecutionSeq: m.nextExecutionSeq(),
		})
		m.MarkResult(ctx, Result{
			AuthID:       authID,
			Provider:     "codex",
			Success:      false,
			RetryAfter:   &retry,
			ExecutionSeq: staleSeq,
			Error:        &Error{Message: "stale quota", HTTPStatus: http.StatusTooManyRequests},
		})

		got, _ := m.GetByID(authID)
		if got.Unavailable || got.Quota.Exceeded || got.Status != StatusActive {
			t.Fatalf("stale auth-level failure re-disabled recovered auth: unavailable=%v status=%q quota=%+v", got.Unavailable, got.Status, got.Quota)
		}
	})

	t.Run("normal_concurrent_healthy_requests_do_not_drop_real_failure", func(t *testing.T) {
		ctx := WithSkipPersist(context.Background())
		m := NewManager(nil, &RoundRobinSelector{}, nil)
		authID := "issue9215-healthy-concurrent"
		model := "gpt-5"
		registerIssue9215Models(t, authID, "codex", model)

		if _, errRegister := m.Register(ctx, &Auth{ID: authID, Provider: "codex", Status: StatusActive}); errRegister != nil {
			t.Fatalf("Register returned error: %v", errRegister)
		}

		// Two concurrent attempts start against an already-healthy credential.
		seq1 := m.nextExecutionSeq()
		seq2 := m.nextExecutionSeq()

		// Attempt 2 completes first with a normal healthy success (not a recovery).
		m.MarkResult(ctx, Result{
			AuthID:       authID,
			Provider:     "codex",
			Model:        model,
			Success:      true,
			ExecutionSeq: seq2,
		})

		// Attempt 1 hits a real 429 quota error and must still cool the model.
		retry := time.Hour
		m.MarkResult(ctx, Result{
			AuthID:       authID,
			Provider:     "codex",
			Model:        model,
			Success:      false,
			RetryAfter:   &retry,
			ExecutionSeq: seq1,
			Error:        &Error{Code: "rate_limit_error", Message: "real quota exhaustion", HTTPStatus: http.StatusTooManyRequests},
		})

		got, _ := m.GetByID(authID)
		if state := existingModelState(got, model); state == nil || !state.Unavailable || !state.Quota.Exceeded {
			t.Fatalf("real 429 from concurrent healthy attempt was dropped: %+v", state)
		}
	})

	t.Run("sibling_model_recovery_does_not_suppress_other_model_failure", func(t *testing.T) {
		ctx := WithSkipPersist(context.Background())
		m := NewManager(nil, &RoundRobinSelector{}, nil)
		authID := "issue9215-sibling-isolation"
		modelA := "model-a"
		modelB := "model-b"
		registerIssue9215Models(t, authID, "codex", modelA, modelB)

		if _, errRegister := m.Register(ctx, &Auth{ID: authID, Provider: "codex", Status: StatusActive}); errRegister != nil {
			t.Fatalf("Register returned error: %v", errRegister)
		}

		seqB := m.nextExecutionSeq()
		retry := time.Hour
		// Model A enters model-scoped cooldown and recovers via a newer success.
		m.MarkResult(ctx, Result{
			AuthID:       authID,
			Provider:     "codex",
			Model:        modelA,
			Success:      false,
			RetryAfter:   &retry,
			ExecutionSeq: m.nextExecutionSeq(),
			Error:        &Error{Message: "model-a quota", HTTPStatus: http.StatusTooManyRequests},
		})
		m.MarkResult(ctx, Result{
			AuthID:       authID,
			Provider:     "codex",
			Model:        modelA,
			Success:      true,
			ExecutionSeq: m.nextExecutionSeq(),
		})

		// Model B's concurrent failure must still be applied.
		m.MarkResult(ctx, Result{
			AuthID:       authID,
			Provider:     "codex",
			Model:        modelB,
			Success:      false,
			RetryAfter:   &retry,
			ExecutionSeq: seqB,
			Error:        &Error{Message: "model-b quota", HTTPStatus: http.StatusTooManyRequests},
		})

		got, _ := m.GetByID(authID)
		if stateB := existingModelState(got, modelB); stateB == nil || !stateB.Unavailable || !stateB.Quota.Exceeded {
			t.Fatalf("model-b failure was suppressed by unrelated model-a recovery: %+v", stateB)
		}
	})
}

func TestManager_Issue9215_StaleFailureAfterExpiredCooldownDoesNotRedisableCredential(t *testing.T) {
	withQuotaCooldownEnabled(t)

	ctx := WithSkipPersist(context.Background())
	m := NewManager(nil, &RoundRobinSelector{}, nil)
	authID := "issue9215-expired-cooldown"
	model := "gpt-5"
	registerIssue9215Models(t, authID, "codex", model)

	if _, errRegister := m.Register(ctx, &Auth{ID: authID, Provider: "codex", Status: StatusActive}); errRegister != nil {
		t.Fatalf("Register returned error: %v", errRegister)
	}

	staleSeq := m.nextExecutionSeq()
	retry := time.Hour
	m.MarkResult(ctx, Result{
		AuthID:       authID,
		Provider:     "codex",
		Model:        model,
		Success:      false,
		RetryAfter:   &retry,
		ExecutionSeq: m.nextExecutionSeq(),
		Error:        &Error{Code: "rate_limit_error", Message: "quota", HTTPStatus: http.StatusTooManyRequests},
	})

	// Deterministically advance past the cooldown expiration without sleeping.
	past := time.Now().Add(-time.Minute)
	m.mu.Lock()
	live := m.auths[authID]
	live.NextRetryAfter = past
	live.Quota.NextRecoverAt = past
	live.ModelStates[model].NextRetryAfter = past
	live.ModelStates[model].Quota.NextRecoverAt = past
	m.mu.Unlock()

	if blocked, _, _ := ModelAvailability(live.Clone(), model, time.Now()); blocked {
		t.Fatal("expected model to be available after cooldown expired")
	}

	// Late failure from before the expired cooldown must not re-cool or escalate backoff.
	m.MarkResult(ctx, Result{
		AuthID:       authID,
		Provider:     "codex",
		Model:        model,
		Success:      false,
		RetryAfter:   &retry,
		ExecutionSeq: staleSeq,
		Error:        &Error{Code: "rate_limit_error", Message: "stale quota", HTTPStatus: http.StatusTooManyRequests},
	})

	got, _ := m.GetByID(authID)
	if blocked, reason, until := ModelAvailability(got, model, time.Now()); blocked {
		t.Fatalf("stale failure after expired cooldown re-blocked model: reason=%q until=%v", reason, until)
	}

	// A new attempt started after expiry still arms cooldown normally.
	m.MarkResult(ctx, Result{
		AuthID:       authID,
		Provider:     "codex",
		Model:        model,
		Success:      false,
		RetryAfter:   &retry,
		ExecutionSeq: m.nextExecutionSeq(),
		Error:        &Error{Code: "rate_limit_error", Message: "fresh quota", HTTPStatus: http.StatusTooManyRequests},
	})
	gotAfterFresh, _ := m.GetByID(authID)
	if blocked, _, _ := ModelAvailability(gotAfterFresh, model, time.Now()); !blocked {
		t.Fatal("fresh failure after expired cooldown did not block model")
	}

	// Expire the new quota cooldown too, then verify an expired quota window
	// never suppresses a real 401 on the unchanged active access token.
	m.mu.Lock()
	live = m.auths[authID]
	live.NextRetryAfter = past
	live.Quota.NextRecoverAt = past
	live.ModelStates[model].NextRetryAfter = past
	live.ModelStates[model].Quota.NextRecoverAt = past
	m.mu.Unlock()

	m.MarkResult(ctx, Result{
		AuthID:       authID,
		Provider:     "codex",
		Model:        model,
		Success:      false,
		ExecutionSeq: staleSeq,
		Error:        &Error{Code: "unauthorized", Message: "token revoked", HTTPStatus: http.StatusUnauthorized},
	})
	gotAfter401, _ := m.GetByID(authID)
	if !gotAfter401.Unavailable || gotAfter401.LastError == nil || gotAfter401.LastError.HTTPStatus != http.StatusUnauthorized {
		t.Fatalf("401 on unrotated token after expired quota window was wrongly suppressed: unavailable=%v err=%+v", gotAfter401.Unavailable, gotAfter401.LastError)
	}
}

func TestManager_Issue9215_StaleFailureAfterOperatorVerifyDevinRestoreAndReenable(t *testing.T) {
	withQuotaCooldownEnabled(t)

	t.Run("after_operator_verify_releases_credential_quota", func(t *testing.T) {
		ctx := WithSkipPersist(context.Background())
		m := NewManager(nil, &RoundRobinSelector{}, nil)
		exec := &issue7737VerifyExecutor{id: "claude"}
		m.RegisterExecutor(exec)

		authID := "issue9215-verify-release"
		model := "claude-test"
		registerIssue9215Models(t, authID, "claude", model)

		if _, errRegister := m.Register(ctx, &Auth{ID: authID, Provider: "claude", Status: StatusActive}); errRegister != nil {
			t.Fatalf("Register returned error: %v", errRegister)
		}

		staleSeq := m.nextExecutionSeq()
		retry := 2 * time.Hour
		m.MarkResult(ctx, Result{
			AuthID:          authID,
			Provider:        "claude",
			Model:           model,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retry,
			ExecutionSeq:    m.nextExecutionSeq(),
			Error:           &Error{Code: "rate_limit_error", Message: "rate limited", HTTPStatus: http.StatusTooManyRequests},
		})

		if _, errVerify := m.VerifyInference(ctx, authID, model); errVerify != nil {
			t.Fatalf("VerifyInference returned error: %v", errVerify)
		}

		// Older attempt dispatched before VerifyInference finishes late with a 429.
		m.MarkResult(ctx, Result{
			AuthID:          authID,
			Provider:        "claude",
			Model:           model,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retry,
			ExecutionSeq:    staleSeq,
			Error:           &Error{Code: "rate_limit_error", Message: "stale rate limit", HTTPStatus: http.StatusTooManyRequests},
		})

		got, _ := m.GetByID(authID)
		if got.Unavailable || got.Quota.Exceeded || got.Status != StatusActive {
			t.Fatalf("stale 429 after VerifyInference re-disabled auth: unavailable=%v status=%q quota=%+v", got.Unavailable, got.Status, got.Quota)
		}
		if picked, _, errPick := m.pickNext(ctx, "claude", model, cliproxyexecutor.Options{}, nil); errPick != nil || picked == nil || picked.ID != authID {
			t.Fatalf("pickNext after stale 429 = (%v, %v), want %q", picked, errPick, authID)
		}
	})

	t.Run("after_devin_early_quota_restoration", func(t *testing.T) {
		m, auth, model, sibling := devinRefreshAuthFixture(t, "issue9215-devin-restore")
		ctx := WithSkipPersist(context.Background())

		base := devinExhaustedAuth(t, m, auth.ID, model, sibling, time.Now().Add(2*time.Hour))
		staleSeq := m.nextExecutionSeq()

		// Refresh observes restored quota without rotating tokens (same CredentialVersion & RegistrationEpoch).
		restoredObs := devinRefreshedObservation(base, "10%", "10%", time.Time{}, time.Time{})
		if _, errUpdate := m.UpdateRefreshedAuth(ctx, base, restoredObs); errUpdate != nil {
			t.Fatalf("UpdateRefreshedAuth returned error: %v", errUpdate)
		}
		afterRestore, _ := m.GetByID(base.ID)
		if afterRestore.Unavailable || afterRestore.Quota.Exceeded {
			t.Fatalf("expected Devin auth restored before stale failure, got unavailable=%v quota=%+v", afterRestore.Unavailable, afterRestore.Quota)
		}

		retry := 2 * time.Hour
		m.MarkResult(ctx, Result{
			AuthID:            base.ID,
			Provider:          "devin",
			Model:             model,
			Success:           false,
			CredentialScope:   true,
			RetryAfter:        &retry,
			CredentialVersion: base.CredentialVersion,
			RegistrationEpoch: base.RegistrationEpoch,
			ExecutionSeq:      staleSeq,
			Error:             &Error{Code: "quota_exhausted", Message: "weekly quota exhausted", HTTPStatus: http.StatusTooManyRequests},
		})

		got, _ := m.GetByID(base.ID)
		if got.Unavailable || got.Quota.Exceeded || got.Status != StatusActive {
			t.Fatalf("stale Devin 429 after quota restoration re-disabled auth: unavailable=%v status=%q quota=%+v", got.Unavailable, got.Status, got.Quota)
		}

		// A fresh Devin 429 dispatched after restoration must still apply cooldown.
		m.MarkResult(ctx, Result{
			AuthID:            base.ID,
			Provider:          "devin",
			Model:             model,
			Success:           false,
			CredentialScope:   true,
			RetryAfter:        &retry,
			CredentialVersion: afterRestore.CredentialVersion,
			RegistrationEpoch: afterRestore.RegistrationEpoch,
			ExecutionSeq:      m.nextExecutionSeq(),
			Error:             &Error{Code: "quota_exhausted", Message: "weekly quota exhausted", HTTPStatus: http.StatusTooManyRequests},
		})
		gotFresh, _ := m.GetByID(base.ID)
		if !gotFresh.Unavailable || !gotFresh.Quota.Exceeded {
			t.Fatalf("fresh Devin 429 after restoration did not cool auth: unavailable=%v quota=%+v", gotFresh.Unavailable, gotFresh.Quota)
		}
	})

	t.Run("after_reenable_disabled_credential", func(t *testing.T) {
		ctx := WithSkipPersist(context.Background())
		m := NewManager(nil, &RoundRobinSelector{}, nil)
		authID := "issue9215-reenable"
		model := "gemini-test"
		registerIssue9215Models(t, authID, "antigravity", model)

		registered, errRegister := m.Register(ctx, &Auth{ID: authID, Provider: "antigravity", Status: StatusActive})
		if errRegister != nil {
			t.Fatalf("Register returned error: %v", errRegister)
		}

		staleSeq := m.nextExecutionSeq()

		// Operator disables then re-enables the credential (same RegistrationEpoch & CredentialVersion).
		disabled := registered.Clone()
		disabled.Disabled = true
		disabled.Status = StatusDisabled
		disabled, errDisable := m.Update(ctx, disabled)
		if errDisable != nil {
			t.Fatalf("disable Update returned error: %v", errDisable)
		}

		reenabled := disabled.Clone()
		reenabled.Disabled = false
		reenabled.Status = StatusActive
		if _, errEnable := m.Update(ctx, reenabled); errEnable != nil {
			t.Fatalf("re-enable Update returned error: %v", errEnable)
		}

		// Older attempt from before re-enable finishes late with TOS_VIOLATION.
		m.MarkResult(ctx, Result{
			AuthID:            authID,
			Provider:          "antigravity",
			Model:             model,
			Success:           false,
			CredentialVersion: registered.CredentialVersion,
			RegistrationEpoch: registered.RegistrationEpoch,
			ExecutionSeq:      staleSeq,
			Error:             &Error{Code: "tos_violation", Message: "TOS_VIOLATION", HTTPStatus: http.StatusForbidden},
		})

		got, _ := m.GetByID(authID)
		if got.Disabled || got.Unavailable || got.Status != StatusActive {
			t.Fatalf("stale failure from before re-enable re-disabled auth: disabled=%v unavailable=%v status=%q", got.Disabled, got.Unavailable, got.Status)
		}
	})
}

type issue9215ConcurrentExecutor struct {
	id                 string
	calls              atomic.Int64
	firstStarted       chan struct{}
	releaseFirst       chan struct{}
	prepareCalls       atomic.Int64
	prepareStarted     chan struct{}
	releasePrepare     chan struct{}
	failPrepareFirst   bool
	firstStartedOnce   sync.Once
	prepareStartedOnce sync.Once
}

func (e *issue9215ConcurrentExecutor) Identifier() string { return e.id }

func (e *issue9215ConcurrentExecutor) ShouldPrepareRequestAuth(_ *Auth) bool {
	return e.failPrepareFirst
}

func (e *issue9215ConcurrentExecutor) PrepareRequestAuth(ctx context.Context, auth *Auth) (*Auth, error) {
	if e.failPrepareFirst && e.prepareCalls.Add(1) == 1 {
		e.prepareStartedOnce.Do(func() { close(e.prepareStarted) })
		select {
		case <-e.releasePrepare:
			return auth, &Error{Code: "rate_limit_error", Message: "stale prepare 429", HTTPStatus: http.StatusTooManyRequests, Retryable: true}
		case <-ctx.Done():
			return auth, ctx.Err()
		}
	}
	return auth, nil
}

func (e *issue9215ConcurrentExecutor) Execute(ctx context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	switch e.calls.Add(1) {
	case 1:
		e.firstStartedOnce.Do(func() { close(e.firstStarted) })
		select {
		case <-e.releaseFirst:
			return cliproxyexecutor.Response{}, &Error{Code: "rate_limit_error", Message: "stale execute 429", HTTPStatus: http.StatusTooManyRequests, Retryable: true}
		case <-ctx.Done():
			return cliproxyexecutor.Response{}, ctx.Err()
		}
	case 2:
		return cliproxyexecutor.Response{}, &Error{Code: "rate_limit_error", Message: "trigger cooldown 429", HTTPStatus: http.StatusTooManyRequests, Retryable: true}
	default:
		return cliproxyexecutor.Response{Payload: []byte("ok")}, nil
	}
}

func (e *issue9215ConcurrentExecutor) ExecuteStream(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	return nil, &Error{HTTPStatus: http.StatusNotImplemented, Message: "not implemented"}
}

func (e *issue9215ConcurrentExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) {
	return auth, nil
}

func (e *issue9215ConcurrentExecutor) CountTokens(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, &Error{HTTPStatus: http.StatusNotImplemented, Message: "not implemented"}
}

func (e *issue9215ConcurrentExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, &Error{HTTPStatus: http.StatusNotImplemented, Message: "not implemented"}
}

func TestManager_Issue9215_ConcurrentExecuteEndToEndStaleFailureAfterResetQuota(t *testing.T) {
	withQuotaCooldownEnabled(t)

	t.Run("in_flight_execute_429_after_reset_quota", func(t *testing.T) {
		ctx := WithSkipPersist(context.Background())
		m := NewManager(nil, &RoundRobinSelector{}, nil)
		exec := &issue9215ConcurrentExecutor{
			id:           "claude",
			firstStarted: make(chan struct{}),
			releaseFirst: make(chan struct{}),
		}
		m.RegisterExecutor(exec)

		authID := "issue9215-e2e-exec"
		model := "claude-test"
		registerIssue9215Models(t, authID, "claude", model)
		if _, errRegister := m.Register(ctx, &Auth{ID: authID, Provider: "claude", Status: StatusActive}); errRegister != nil {
			t.Fatalf("Register returned error: %v", errRegister)
		}

		doneFirst := make(chan error, 1)
		go func() {
			_, errFirst := m.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
			doneFirst <- errFirst
		}()
		<-exec.firstStarted

		// Second request hits 429 and puts the credential into cooldown.
		if _, errSecond := m.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{}); errSecond == nil {
			t.Fatal("expected second Execute to fail with 429")
		}
		// Reset quota while the first attempt is still in flight.
		if _, _, errReset := m.ResetQuota(ctx, authID); errReset != nil {
			t.Fatalf("ResetQuota returned error: %v", errReset)
		}

		// First attempt finishes late with its stale 429.
		close(exec.releaseFirst)
		<-doneFirst

		// Subsequent request must immediately succeed on the healthy credential.
		resp, errThird := m.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
		if errThird != nil || string(resp.Payload) != "ok" {
			t.Fatalf("third Execute after stale 429 = (%q, %v), want (\"ok\", nil)", string(resp.Payload), errThird)
		}
	})

	t.Run("in_flight_prepare_429_after_reset_quota", func(t *testing.T) {
		ctx := WithSkipPersist(context.Background())
		m := NewManager(nil, &RoundRobinSelector{}, nil)
		exec := &issue9215ConcurrentExecutor{
			id:               "claude",
			firstStarted:     make(chan struct{}),
			releaseFirst:     make(chan struct{}),
			prepareStarted:   make(chan struct{}),
			releasePrepare:   make(chan struct{}),
			failPrepareFirst: true,
		}
		m.RegisterExecutor(exec)

		authID := "issue9215-e2e-prepare"
		model := "claude-test"
		registerIssue9215Models(t, authID, "claude", model)
		if _, errRegister := m.Register(ctx, &Auth{ID: authID, Provider: "claude", Status: StatusActive}); errRegister != nil {
			t.Fatalf("Register returned error: %v", errRegister)
		}

		donePrep := make(chan error, 1)
		go func() {
			_, errPrep := m.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
			donePrep <- errPrep
		}()
		<-exec.prepareStarted

		// Reset quota while prepare is in flight.
		if _, _, errReset := m.ResetQuota(ctx, authID); errReset != nil {
			t.Fatalf("ResetQuota returned error: %v", errReset)
		}

		close(exec.releasePrepare)
		<-donePrep

		got, _ := m.GetByID(authID)
		if got.Unavailable || got.Quota.Exceeded || got.Status != StatusActive {
			t.Fatalf("stale prepare 429 after ResetQuota re-disabled auth: unavailable=%v status=%q quota=%+v", got.Unavailable, got.Status, got.Quota)
		}
	})
}

func TestFeedbackStale_Issue9215_StartedBeforeQuotaReset(t *testing.T) {
	t0 := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	tReset := t0.Add(10 * time.Second)
	tFinish := tReset.Add(5 * time.Second)

	a := &Auth{ID: "feedback-reset", Provider: "claude", Status: StatusActive}
	p := CredentialResultPolicy{}
	retry := time.Hour

	// Put model into quota cooldown, then reset it at tReset.
	ApplyCredentialFeedback(a, Result{
		Model:      "m",
		Success:    false,
		RetryAfter: &retry,
		ObservedAt: t0.Add(time.Second),
		Error:      &Error{Code: "rate_limit_error", HTTPStatus: http.StatusTooManyRequests},
	}, t0.Add(time.Second), p)
	ResetCredentialQuota(a, nil, tReset)

	// An older attempt that started at t0 (before tReset) finishes at tFinish (after tReset).
	staleFailure := Result{
		Model:      "m",
		Success:    false,
		RetryAfter: &retry,
		StartedAt:  t0,
		ObservedAt: tFinish,
		Error:      &Error{Code: "rate_limit_error", HTTPStatus: http.StatusTooManyRequests},
	}
	if !p.FeedbackStale(a, staleFailure, nil) {
		t.Fatal("FeedbackStale = false for 429 started before QuotaResetAt, want true")
	}
	if fb := ApplyCredentialFeedback(a, staleFailure, tFinish, p); fb != (CredentialFeedback{}) || a.ModelStates["m"].Quota.Exceeded || a.ModelStates["m"].Unavailable {
		t.Fatalf("stale 429 started before reset re-cooled credential: fb=%+v state=%+v", fb, a.ModelStates["m"])
	}

	// A pre-reset success finishing after tReset must not wipe QuotaResetAt.
	staleSuccess := Result{
		Model:      "m",
		Success:    true,
		StartedAt:  t0,
		ObservedAt: tFinish,
	}
	if !p.FeedbackStale(a, staleSuccess, nil) {
		t.Fatal("FeedbackStale = false for success started before QuotaResetAt, want true")
	}
	ApplyCredentialFeedback(a, staleSuccess, tFinish, p)
	if !a.ModelStates["m"].QuotaResetAt.Equal(tReset) {
		t.Fatalf("QuotaResetAt wiped by pre-reset success: got %v, want %v", a.ModelStates["m"].QuotaResetAt, tReset)
	}

	// A fresh attempt started after tReset must still apply cooldown normally.
	freshFailure := Result{
		Model:      "m",
		Success:    false,
		RetryAfter: &retry,
		StartedAt:  tReset.Add(time.Second),
		ObservedAt: tFinish,
		Error:      &Error{Code: "rate_limit_error", HTTPStatus: http.StatusTooManyRequests},
	}
	if p.FeedbackStale(a, freshFailure, nil) {
		t.Fatal("FeedbackStale = true for fresh 429 started after QuotaResetAt, want false")
	}
	ApplyCredentialFeedback(a, freshFailure, tFinish, p)
	if !a.ModelStates["m"].Quota.Exceeded || !a.ModelStates["m"].Unavailable {
		t.Fatalf("fresh 429 started after reset did not cool model: %+v", a.ModelStates["m"])
	}
}

func TestManager_Issue9215_ReviewRegressions(t *testing.T) {
	withQuotaCooldownEnabled(t)

	t.Run("post_expiry_concurrent_requests_do_not_drop_real_failure", func(t *testing.T) {
		ctx := WithSkipPersist(context.Background())
		m := NewManager(nil, &RoundRobinSelector{}, nil)
		authID := "issue9215-post-expiry-concurrent"
		model := "gpt-5"
		registerIssue9215Models(t, authID, "codex", model)

		if _, errRegister := m.Register(ctx, &Auth{ID: authID, Provider: "codex", Status: StatusActive}); errRegister != nil {
			t.Fatalf("Register returned error: %v", errRegister)
		}

		preExpirySeq := m.nextExecutionSeq()
		retry := time.Hour
		m.MarkResult(ctx, Result{
			AuthID:       authID,
			Provider:     "codex",
			Model:        model,
			Success:      false,
			RetryAfter:   &retry,
			ExecutionSeq: m.nextExecutionSeq(),
			Error:        &Error{Code: "rate_limit_error", Message: "initial 429", HTTPStatus: http.StatusTooManyRequests},
		})

		// Advance past cooldown expiration without any recovery success yet.
		past := time.Now().Add(-time.Minute)
		m.mu.Lock()
		live := m.auths[authID]
		live.NextRetryAfter = past
		live.Quota.NextRecoverAt = past
		live.ModelStates[model].NextRetryAfter = past
		live.ModelStates[model].Quota.NextRecoverAt = past
		m.mu.Unlock()

		// Two new requests start AFTER expiry.
		postExpiryOlderSeq := m.nextExecutionSeq()
		postExpiryNewerSeq := m.nextExecutionSeq()

		// Newer post-expiry request succeeds first and cleans up expired state.
		m.MarkResult(ctx, Result{
			AuthID:       authID,
			Provider:     "codex",
			Model:        model,
			Success:      true,
			ExecutionSeq: postExpiryNewerSeq,
		})

		// Pre-expiry stale 429 must still be dropped.
		m.MarkResult(ctx, Result{
			AuthID:       authID,
			Provider:     "codex",
			Model:        model,
			Success:      false,
			RetryAfter:   &retry,
			ExecutionSeq: preExpirySeq,
			Error:        &Error{Code: "rate_limit_error", Message: "pre-expiry stale 429", HTTPStatus: http.StatusTooManyRequests},
		})
		afterStale, _ := m.GetByID(authID)
		if blocked, reason, _ := ModelAvailability(afterStale, model, time.Now()); blocked {
			t.Fatalf("pre-expiry stale 429 re-blocked model after post-expiry cleanup: reason=%q", reason)
		}

		// Older post-expiry request returning a real 429 MUST still arm cooldown.
		m.MarkResult(ctx, Result{
			AuthID:       authID,
			Provider:     "codex",
			Model:        model,
			Success:      false,
			RetryAfter:   &retry,
			ExecutionSeq: postExpiryOlderSeq,
			Error:        &Error{Code: "rate_limit_error", Message: "real post-expiry 429", HTTPStatus: http.StatusTooManyRequests},
		})
		afterReal, _ := m.GetByID(authID)
		if blocked, _, _ := ModelAvailability(afterReal, model, time.Now()); !blocked {
			t.Fatalf("real post-expiry 429 was wrongly dropped after newer post-expiry success: state=%+v", afterReal.ModelStates[model])
		}
	})

	t.Run("expired_model_non_quota_cooldown_survives_sibling_model_update", func(t *testing.T) {
		prevTransient := transientErrorCooldownSeconds.Load()
		SetTransientErrorCooldownSeconds(60)
		t.Cleanup(func() { transientErrorCooldownSeconds.Store(prevTransient) })

		ctx := WithSkipPersist(context.Background())
		m := NewManager(nil, &RoundRobinSelector{}, nil)
		authID := "issue9215-sibling-observe-expiry"
		modelA := "claude-a"
		modelB := "claude-b"
		registerIssue9215Models(t, authID, "claude", modelA, modelB)

		if _, errRegister := m.Register(ctx, &Auth{ID: authID, Provider: "claude", Status: StatusActive}); errRegister != nil {
			t.Fatalf("Register returned error: %v", errRegister)
		}

		staleSeq := m.nextExecutionSeq()
		m.MarkResult(ctx, Result{
			AuthID:       authID,
			Provider:     "claude",
			Model:        modelA,
			Success:      false,
			ExecutionSeq: m.nextExecutionSeq(),
			Error:        &Error{Code: "upstream_503", Message: "service unavailable", HTTPStatus: http.StatusServiceUnavailable},
		})

		// Expire modelA's non-quota cooldown.
		past := time.Now().Add(-time.Minute)
		m.mu.Lock()
		live := m.auths[authID]
		live.NextRetryAfter = past
		live.ModelStates[modelA].NextRetryAfter = past
		m.mu.Unlock()

		// Sibling modelB finishes and triggers updateAggregatedAvailability ->
		// ModelAvailabilitySummary.Observe, clearing modelA's expired NextRetryAfter.
		m.MarkResult(ctx, Result{
			AuthID:       authID,
			Provider:     "claude",
			Model:        modelB,
			Success:      true,
			ExecutionSeq: m.nextExecutionSeq(),
		})

		// Stale 503 for modelA from before expiry must still be dropped.
		m.MarkResult(ctx, Result{
			AuthID:       authID,
			Provider:     "claude",
			Model:        modelA,
			Success:      false,
			ExecutionSeq: staleSeq,
			Error:        &Error{Code: "upstream_503", Message: "stale 503", HTTPStatus: http.StatusServiceUnavailable},
		})
		afterStale, _ := m.GetByID(authID)
		if blocked, reason, _ := ModelAvailability(afterStale, modelA, time.Now()); blocked {
			t.Fatalf("stale 503 re-blocked modelA after sibling Observe cleared expired retry: reason=%q state=%+v", reason, afterStale.ModelStates[modelA])
		}

		// Fresh 503 for modelA must still arm cooldown.
		m.MarkResult(ctx, Result{
			AuthID:       authID,
			Provider:     "claude",
			Model:        modelA,
			Success:      false,
			ExecutionSeq: m.nextExecutionSeq(),
			Error:        &Error{Code: "upstream_503", Message: "fresh 503", HTTPStatus: http.StatusServiceUnavailable},
		})
		afterFresh, _ := m.GetByID(authID)
		if blocked, _, _ := ModelAvailability(afterFresh, modelA, time.Now()); !blocked {
			t.Fatalf("fresh 503 for modelA did not arm cooldown: state=%+v", afterFresh.ModelStates[modelA])
		}
	})

	t.Run("active_token_401_not_suppressed_by_availability_recovery_watermark", func(t *testing.T) {
		ctx := WithSkipPersist(context.Background())
		m := NewManager(nil, &RoundRobinSelector{}, nil)
		authID := "issue9215-401-after-recovery"
		model := "claude-test"
		registerIssue9215Models(t, authID, "claude", model)

		regAuth, errRegister := m.Register(ctx, &Auth{
			ID:       authID,
			Provider: "claude",
			Status:   StatusActive,
			Metadata: map[string]any{
				"access_token":  "active-tok-1",
				"refresh_token": "refresh-tok-1",
			},
		})
		if errRegister != nil {
			t.Fatalf("Register returned error: %v", errRegister)
		}

		olderSeq := m.nextExecutionSeq()
		retry := time.Hour
		m.MarkResult(ctx, Result{
			AuthID:            authID,
			Provider:          "claude",
			Model:             model,
			Success:           false,
			RetryAfter:        &retry,
			AccessToken:       "active-tok-1",
			CredentialVersion: regAuth.CredentialVersion,
			RegistrationEpoch: regAuth.RegistrationEpoch,
			ExecutionSeq:      m.nextExecutionSeq(),
			Error:             &Error{Code: "rate_limit_error", Message: "quota", HTTPStatus: http.StatusTooManyRequests},
		})

		// Newer success recovers active model cooldown and sets availabilityRecoveredSeq.
		m.MarkResult(ctx, Result{
			AuthID:            authID,
			Provider:          "claude",
			Model:             model,
			Success:           true,
			AccessToken:       "active-tok-1",
			CredentialVersion: regAuth.CredentialVersion,
			RegistrationEpoch: regAuth.RegistrationEpoch,
			ExecutionSeq:      m.nextExecutionSeq(),
		})

		// Older attempt against the SAME unrotated active token fails with 401.
		// Must still record token rejection and schedule refresh.
		m.MarkResult(ctx, Result{
			AuthID:            authID,
			Provider:          "claude",
			Model:             model,
			Success:           false,
			AccessToken:       "active-tok-1",
			CredentialVersion: regAuth.CredentialVersion,
			RegistrationEpoch: regAuth.RegistrationEpoch,
			ExecutionSeq:      olderSeq,
			Error:             &Error{Code: "unauthorized", Message: "token revoked", HTTPStatus: http.StatusUnauthorized},
		})
		got, _ := m.GetByID(authID)
		if !got.Unavailable || got.LastError == nil || got.LastError.HTTPStatus != http.StatusUnauthorized {
			t.Fatalf("401 on unchanged active token was suppressed after recovery: unavailable=%v err=%+v", got.Unavailable, got.LastError)
		}
		if got.NextRefreshAfter.IsZero() {
			t.Fatal("expected refreshable auth to schedule NextRefreshAfter after 401 on active token")
		}
		if got.RejectedAccessToken != "active-tok-1" {
			t.Fatalf("expected RejectedAccessToken = %q, got %q", "active-tok-1", got.RejectedAccessToken)
		}
	})

	t.Run("stale_success_after_reset_quota_does_not_mutate_state_or_signals", func(t *testing.T) {
		ctx := WithSkipPersist(context.Background())
		var hookResults atomic.Int32
		hook := issue9215ResultHook{onResult: func() { hookResults.Add(1) }}
		sel := NewSessionAffinitySelector(&RoundRobinSelector{})
		m := NewManager(nil, sel, hook)
		authID := "issue9215-stale-success-reset"
		model := "claude-test"
		registerIssue9215Models(t, authID, "claude", model)

		if _, errRegister := m.Register(ctx, &Auth{ID: authID, Provider: "claude", Status: StatusActive}); errRegister != nil {
			t.Fatalf("Register returned error: %v", errRegister)
		}

		staleSeq := m.nextExecutionSeq()
		retry := time.Hour
		m.MarkResult(ctx, Result{
			AuthID:       authID,
			Provider:     "claude",
			Model:        model,
			Success:      false,
			RetryAfter:   &retry,
			ExecutionSeq: m.nextExecutionSeq(),
			Error:        &Error{Code: "rate_limit_error", Message: "model 429", HTTPStatus: http.StatusTooManyRequests},
		})
		if _, _, errReset := m.ResetQuota(ctx, authID); errReset != nil {
			t.Fatalf("ResetQuota returned error: %v", errReset)
		}
		afterReset, _ := m.GetByID(authID)
		resetAt := afterReset.ModelStates[model].QuotaResetAt
		if resetAt.IsZero() || afterReset.QuotaResetAt.IsZero() {
			t.Fatalf("expected non-zero QuotaResetAt after ResetQuota, got auth=%v model=%v", afterReset.QuotaResetAt, resetAt)
		}

		beforeHook := hookResults.Load()
		staleCtx := internallogging.WithResponseHeadersHolder(ctx)
		internallogging.SetResponseHeaders(staleCtx, http.Header{
			"Anthropic-Ratelimit-Unified-Status":    {"rejected"},
			"Anthropic-Ratelimit-Unified-5h-Status": {"rejected"},
		})
		staleOpts := cliproxyexecutor.Options{
			Metadata: map[string]any{cliproxyexecutor.CanonicalSessionIDMetadataKey: "stale-success-sess"},
		}
		m.MarkResult(staleCtx, Result{
			AuthID:            authID,
			Provider:          "claude",
			Model:             model,
			Success:           true,
			CompletedResponse: true,
			ExecutionSeq:      staleSeq,
			Options:           staleOpts,
		})

		if hookResults.Load() != beforeHook+1 {
			t.Fatalf("expected hook OnResult to fire for stale success, got delta=%d", hookResults.Load()-beforeHook)
		}
		got, _ := m.GetByID(authID)
		if got.InferenceVerified {
			t.Fatal("stale pre-reset success must not set InferenceVerified")
		}
		if got.Quota.Signals != nil && got.Quota.Signals["Anthropic-Ratelimit-Unified-Status"] != "" {
			t.Fatalf("stale pre-reset success overwrote Quota.Signals: %+v", got.Quota.Signals)
		}
		if got.ModelStates[model] == nil || !got.ModelStates[model].QuotaResetAt.Equal(resetAt) {
			t.Fatalf("stale pre-reset success modified QuotaResetAt: got=%v want=%v", got.ModelStates[model].QuotaResetAt, resetAt)
		}
		if boundAuth, ok := sel.peekRequestBinding([]string{"claude"}, model, staleOpts); ok {
			t.Fatalf("stale pre-reset success mutated session affinity bindings: bound to %q", boundAuth)
		}
	})

	t.Run("alias_migration_preserves_recovery_watermarks", func(t *testing.T) {
		ctx := WithSkipPersist(context.Background())
		m := NewManager(nil, &RoundRobinSelector{}, nil)
		authID := "issue9215-alias-migration"
		aliasModel := "alias-fast"
		targetModel := "upstream-fast"

		reg := registry.GetGlobalRegistry()
		reg.RegisterClient(authID, "antigravity", []*registry.ModelInfo{{ID: aliasModel, Type: "antigravity"}})
		t.Cleanup(func() { reg.UnregisterClient(authID) })

		if _, errRegister := m.Register(ctx, &Auth{ID: authID, Provider: "antigravity", Status: StatusActive}); errRegister != nil {
			t.Fatalf("Register returned error: %v", errRegister)
		}

		staleSeq := m.nextExecutionSeq()
		retry := time.Hour
		m.MarkResult(ctx, Result{
			AuthID:       authID,
			Provider:     "antigravity",
			Model:        aliasModel,
			Success:      false,
			RetryAfter:   &retry,
			ExecutionSeq: m.nextExecutionSeq(),
			Error:        &Error{Code: "rate_limit_error", Message: "cooldown on alias", HTTPStatus: http.StatusTooManyRequests},
		})
		// Newer success recovers active cooldown -> state is clean except availabilityRecoveredSeq.
		m.MarkResult(ctx, Result{
			AuthID:       authID,
			Provider:     "antigravity",
			Model:        aliasModel,
			Success:      true,
			ExecutionSeq: m.nextExecutionSeq(),
		})

		// Configure alias aliasModel -> targetModel and reconcile registry models so migration runs.
		m.SetOAuthModelAlias(map[string][]internalconfig.OAuthModelAlias{
			"antigravity": {{Name: targetModel, Alias: aliasModel}},
		})
		reg.RegisterClient(authID, "antigravity", []*registry.ModelInfo{
			{ID: targetModel, Type: "antigravity"},
			{ID: aliasModel, Type: "antigravity"},
		})
		m.ReconcileRegistryModelStates(ctx, authID)

		// Late stale 429 resolving to targetModel must still be suppressed.
		m.MarkResult(ctx, Result{
			AuthID:       authID,
			Provider:     "antigravity",
			Model:        targetModel,
			RouteModel:   aliasModel,
			Success:      false,
			RetryAfter:   &retry,
			ExecutionSeq: staleSeq,
			Error:        &Error{Code: "rate_limit_error", Message: "stale 429 after alias migration", HTTPStatus: http.StatusTooManyRequests},
		})
		got, _ := m.GetByID(authID)
		if blocked, reason, _ := ModelAvailability(got, targetModel, time.Now()); blocked {
			t.Fatalf("stale 429 re-blocked migrated targetModel: reason=%q state=%+v", reason, got.ModelStates[targetModel])
		}
	})

	t.Run("stale_failure_after_expired_cooldown_does_not_extend_newer_failure", func(t *testing.T) {
		ctx := WithSkipPersist(context.Background())
		m := NewManager(nil, &RoundRobinSelector{}, nil)
		authID := "issue9215-expired-then-new-failure"
		model := "claude-test"
		registerIssue9215Models(t, authID, "claude", model)

		if _, errRegister := m.Register(ctx, &Auth{ID: authID, Provider: "claude", Status: StatusActive}); errRegister != nil {
			t.Fatalf("Register returned error: %v", errRegister)
		}

		staleSeq := m.nextExecutionSeq()
		longRetry := 2 * time.Hour
		shortRetry := time.Minute
		m.MarkResult(ctx, Result{
			AuthID:       authID,
			Provider:     "claude",
			Model:        model,
			Success:      false,
			RetryAfter:   &shortRetry,
			ExecutionSeq: m.nextExecutionSeq(),
			Error:        &Error{Code: "rate_limit_error", Message: "first 429", HTTPStatus: http.StatusTooManyRequests},
		})

		// Cooldown expires naturally.
		past := time.Now().Add(-time.Minute)
		m.mu.Lock()
		live := m.auths[authID]
		live.NextRetryAfter = past
		live.Quota.NextRecoverAt = past
		live.ModelStates[model].NextRetryAfter = past
		live.ModelStates[model].Quota.NextRecoverAt = past
		m.mu.Unlock()

		// New post-expiry request fails with a short 1m cooldown.
		m.MarkResult(ctx, Result{
			AuthID:       authID,
			Provider:     "claude",
			Model:        model,
			Success:      false,
			RetryAfter:   &shortRetry,
			ExecutionSeq: m.nextExecutionSeq(),
			Error:        &Error{Code: "rate_limit_error", Message: "new 1m 429", HTTPStatus: http.StatusTooManyRequests},
		})
		afterNew, _ := m.GetByID(authID)
		shortDeadline := afterNew.ModelStates[model].NextRetryAfter

		// Stale pre-expiry request returns late with a 2h RetryAfter: must NOT extend the 1m cooldown.
		m.MarkResult(ctx, Result{
			AuthID:       authID,
			Provider:     "claude",
			Model:        model,
			Success:      false,
			RetryAfter:   &longRetry,
			ExecutionSeq: staleSeq,
			Error:        &Error{Code: "rate_limit_error", Message: "stale 2h 429", HTTPStatus: http.StatusTooManyRequests},
		})
		afterStale, _ := m.GetByID(authID)
		if !afterStale.ModelStates[model].NextRetryAfter.Equal(shortDeadline) {
			t.Fatalf("stale pre-expiry 429 extended new cooldown: got %v, want %v", afterStale.ModelStates[model].NextRetryAfter, shortDeadline)
		}
	})

	t.Run("refresh_cleanup_of_expired_cooldown_does_not_drop_post_expiry_failure", func(t *testing.T) {
		ctx := WithSkipPersist(context.Background())
		m := NewManager(nil, &RoundRobinSelector{}, nil)
		authID := "issue9215-refresh-expired-cleanup"
		model := "claude-test"
		registerIssue9215Models(t, authID, "claude", model)

		base, errRegister := m.Register(ctx, &Auth{
			ID:       authID,
			Provider: "claude",
			Status:   StatusActive,
			Metadata: map[string]any{"access_token": "tok-1"},
		})
		if errRegister != nil {
			t.Fatalf("Register returned error: %v", errRegister)
		}

		preExpirySeq := m.nextExecutionSeq()
		retry := time.Hour
		m.MarkResult(ctx, Result{
			AuthID:            authID,
			Provider:          "claude",
			Model:             model,
			Success:           false,
			CredentialScope:   true,
			RetryAfter:        &retry,
			CredentialVersion: base.CredentialVersion,
			RegistrationEpoch: base.RegistrationEpoch,
			ExecutionSeq:      m.nextExecutionSeq(),
			Error:             &Error{Code: "rate_limit_error", Message: "account 429", HTTPStatus: http.StatusTooManyRequests},
		})

		// Advance past auth-level cooldown expiration.
		past := time.Now().Add(-time.Minute)
		m.mu.Lock()
		live := m.auths[authID]
		live.NextRetryAfter = past
		live.Quota.NextRecoverAt = past
		live.ModelStates[model].NextRetryAfter = past
		live.ModelStates[model].Quota.NextRecoverAt = past
		m.mu.Unlock()

		// A fresh post-expiry request is dispatched before the refresh cleans up the expired state.
		postExpirySeq := m.nextExecutionSeq()
		cur, _ := m.GetByID(authID)
		refreshed := cur.Clone()
		refreshed.LastRefreshedAt = time.Now()
		if _, errUpdate := m.UpdateRefreshedAuth(ctx, cur, refreshed); errUpdate != nil {
			t.Fatalf("UpdateRefreshedAuth returned error: %v", errUpdate)
		}
		afterRefresh, _ := m.GetByID(authID)
		if afterRefresh.Unavailable {
			t.Fatalf("expected UpdateRefreshedAuth to clear expired Unavailable, got %+v", afterRefresh)
		}

		// Pre-expiry stale 429 must still be dropped.
		m.MarkResult(ctx, Result{
			AuthID:            authID,
			Provider:          "claude",
			Model:             model,
			Success:           false,
			CredentialScope:   true,
			RetryAfter:        &retry,
			CredentialVersion: base.CredentialVersion,
			RegistrationEpoch: base.RegistrationEpoch,
			ExecutionSeq:      preExpirySeq,
			Error:             &Error{Code: "rate_limit_error", Message: "stale pre-expiry 429", HTTPStatus: http.StatusTooManyRequests},
		})
		afterStale, _ := m.GetByID(authID)
		if afterStale.Unavailable || afterStale.Quota.NextRecoverAt.After(time.Now()) {
			t.Fatalf("pre-expiry stale 429 re-cooled auth after refresh cleanup: unavailable=%v quota=%+v", afterStale.Unavailable, afterStale.Quota)
		}

		// Post-expiry real 429 must still arm cooldown.
		m.MarkResult(ctx, Result{
			AuthID:            authID,
			Provider:          "claude",
			Model:             model,
			Success:           false,
			CredentialScope:   true,
			RetryAfter:        &retry,
			CredentialVersion: base.CredentialVersion,
			RegistrationEpoch: base.RegistrationEpoch,
			ExecutionSeq:      postExpirySeq,
			Error:             &Error{Code: "rate_limit_error", Message: "real post-expiry 429", HTTPStatus: http.StatusTooManyRequests},
		})
		afterReal, _ := m.GetByID(authID)
		if !afterReal.Unavailable || !afterReal.Quota.Exceeded || !afterReal.Quota.NextRecoverAt.After(time.Now()) {
			t.Fatalf("real post-expiry 429 was wrongly dropped after refresh cleanup: unavailable=%v quota=%+v", afterReal.Unavailable, afterReal.Quota)
		}
	})

	t.Run("register_on_new_manager_resets_foreign_execution_seq_watermarks", func(t *testing.T) {
		ctx := WithSkipPersist(context.Background())
		m1 := NewManager(nil, &RoundRobinSelector{}, nil)
		m2 := NewManager(nil, &RoundRobinSelector{}, nil)
		authID := "issue9215-cross-manager"
		model := "claude-test"
		registerIssue9215Models(t, authID, "claude", model)

		if _, errRegister := m1.Register(ctx, &Auth{ID: authID, Provider: "claude", Status: StatusActive}); errRegister != nil {
			t.Fatalf("m1 Register returned error: %v", errRegister)
		}
		for i := 0; i < 50; i++ {
			_ = m1.nextExecutionSeq()
		}
		retry := time.Hour
		m1.MarkResult(ctx, Result{
			AuthID:       authID,
			Provider:     "claude",
			Model:        model,
			Success:      false,
			RetryAfter:   &retry,
			ExecutionSeq: m1.nextExecutionSeq(),
			Error:        &Error{Code: "rate_limit_error", Message: "m1 429", HTTPStatus: http.StatusTooManyRequests},
		})
		if _, _, errReset := m1.ResetQuota(ctx, authID); errReset != nil {
			t.Fatalf("m1 ResetQuota returned error: %v", errReset)
		}
		snapFromM1, _ := m1.GetByID(authID)
		if snapFromM1.quotaResetSeq == 0 {
			t.Fatal("expected non-zero quotaResetSeq on m1 snapshot")
		}

		// Registering m1's snapshot on fresh m2 must clear m1's Manager-local sequence watermarks.
		regM2, errRegisterM2 := m2.Register(ctx, snapFromM1)
		if errRegisterM2 != nil {
			t.Fatalf("m2 Register returned error: %v", errRegisterM2)
		}
		m2.MarkResult(ctx, Result{
			AuthID:            authID,
			Provider:          "claude",
			Model:             model,
			Success:           false,
			RetryAfter:        &retry,
			CredentialVersion: regM2.CredentialVersion,
			RegistrationEpoch: regM2.RegistrationEpoch,
			ExecutionSeq:      m2.nextExecutionSeq(),
			Error:             &Error{Code: "rate_limit_error", Message: "m2 first 429", HTTPStatus: http.StatusTooManyRequests},
		})
		gotM2, _ := m2.GetByID(authID)
		if blocked, _, _ := ModelAvailability(gotM2, model, time.Now()); !blocked {
			t.Fatalf("m2 first 429 was wrongly suppressed by m1's inherited quotaResetSeq: state=%+v", gotM2.ModelStates[model])
		}
	})
}

type issue9215ResultHook struct {
	onResult func()
}

func (h issue9215ResultHook) OnAuthRegistered(context.Context, *Auth) {}
func (h issue9215ResultHook) OnAuthUpdated(context.Context, *Auth)    {}
func (h issue9215ResultHook) OnResult(context.Context, Result) {
	if h.onResult != nil {
		h.onResult()
	}
}

func TestFeedbackStale_Issue9215_ModelScopedResetSurvivesPostResetSuccess(t *testing.T) {
	t0 := time.Date(2026, 12, 21, 11, 0, 0, 0, time.UTC)
	tCooldown := t0.Add(time.Second)
	tReset := t0.Add(10 * time.Second)
	tPostStart := tReset.Add(time.Second)
	tPostFinish := tReset.Add(2 * time.Second)
	tStaleFinish := tReset.Add(5 * time.Second)

	a := &Auth{ID: "feedback-model-reset", Provider: "claude", Status: StatusActive}
	p := CredentialResultPolicy{}
	retry := time.Hour

	ApplyCredentialFeedback(a, Result{
		Model:      "m",
		Success:    false,
		RetryAfter: &retry,
		ObservedAt: tCooldown,
		Error:      &Error{Code: "rate_limit_error", HTTPStatus: http.StatusTooManyRequests},
	}, tCooldown, p)

	// Model-scoped reset leaves account-level a.QuotaResetAt zero.
	ResetCredentialQuota(a, []string{"m"}, tReset)
	if !a.QuotaResetAt.IsZero() {
		t.Fatalf("expected account-level QuotaResetAt to remain zero on model-scoped reset, got %v", a.QuotaResetAt)
	}

	// Post-reset success clears state.QuotaResetAt.
	fbSuccess := ApplyCredentialFeedback(a, Result{
		Model:      "m",
		Success:    true,
		StartedAt:  tPostStart,
		ObservedAt: tPostFinish,
	}, tPostFinish, p)
	if !fbSuccess.ObservationAdvanced || !a.ModelStates["m"].QuotaResetAt.IsZero() {
		t.Fatalf("expected post-reset success to advance observation and clear QuotaResetAt, got fb=%+v reset=%v", fbSuccess, a.ModelStates["m"].QuotaResetAt)
	}

	// Simulate host projection serialization round-trip between post-reset success
	// and late pre-reset 429.
	raw, errMarshal := json.Marshal(a)
	if errMarshal != nil {
		t.Fatalf("json.Marshal(a) error = %v", errMarshal)
	}
	var reloaded Auth
	if errUnmarshal := json.Unmarshal(raw, &reloaded); errUnmarshal != nil {
		t.Fatalf("json.Unmarshal(raw) error = %v", errUnmarshal)
	}
	a = &reloaded

	// Late pre-reset 429 (StartedAt < tReset, ObservedAt > tPostFinish) must still be fenced.
	staleFailure := Result{
		Model:      "m",
		Success:    false,
		RetryAfter: &retry,
		StartedAt:  t0,
		ObservedAt: tStaleFinish,
		Error:      &Error{Code: "rate_limit_error", HTTPStatus: http.StatusTooManyRequests},
	}
	if !p.FeedbackStale(a, staleFailure, nil) {
		t.Fatal("FeedbackStale = false for pre-reset 429 after post-reset success cleared model QuotaResetAt, want true")
	}
	if fb := ApplyCredentialFeedback(a, staleFailure, tStaleFinish, p); fb != (CredentialFeedback{}) || a.ModelStates["m"].Quota.Exceeded || a.ModelStates["m"].Unavailable {
		t.Fatalf("stale pre-reset 429 re-cooled model after post-reset success: fb=%+v state=%+v", fb, a.ModelStates["m"])
	}

	// Fresh post-reset 429 must still apply cooldown.
	freshFailure := Result{
		Model:      "m",
		Success:    false,
		RetryAfter: &retry,
		StartedAt:  tReset.Add(3 * time.Second),
		ObservedAt: tStaleFinish,
		Error:      &Error{Code: "rate_limit_error", HTTPStatus: http.StatusTooManyRequests},
	}
	if p.FeedbackStale(a, freshFailure, nil) {
		t.Fatal("FeedbackStale = true for fresh post-reset 429, want false")
	}
	ApplyCredentialFeedback(a, freshFailure, tStaleFinish, p)
	if !a.ModelStates["m"].Quota.Exceeded || !a.ModelStates["m"].Unavailable {
		t.Fatalf("fresh post-reset 429 did not cool model: %+v", a.ModelStates["m"])
	}
}
