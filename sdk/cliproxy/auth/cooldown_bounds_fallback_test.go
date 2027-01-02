package auth

import (
	"context"
	"net/http"
	"testing"
	"time"
)

func TestCooldownCeiling_ClampsComputedBackoff(t *testing.T) {
	prevCeiling := quotaCooldownCeilingSeconds.Load()
	prevTransient := transientErrorCooldownSeconds.Load()
	defer func() {
		quotaCooldownCeilingSeconds.Store(prevCeiling)
		transientErrorCooldownSeconds.Store(prevTransient)
	}()

	SetTransientErrorCooldownSeconds(0)
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	// Uncapped (default 0): exponential quota backoff and transient error cooldown keep defaults.
	SetQuotaCooldownCeilingSeconds(0)
	d, nextLevel := nextQuotaCooldown(6, false) // 64s
	if d != 64*time.Second || nextLevel != 7 {
		t.Fatalf("uncapped nextQuotaCooldown(6) = (%v, %d), want (64s, 7)", d, nextLevel)
	}
	if maxD, maxLevel := nextQuotaCooldown(20, false); maxD != quotaBackoffMax || maxLevel != 20 {
		t.Fatalf("uncapped nextQuotaCooldown(20) = (%v, %d), want (%v, 20)", maxD, maxLevel, quotaBackoffMax)
	}
	if got := transientRetryDeadline(now, nil, false, 0); !got.Equal(now.Add(transientErrorCooldown)) {
		t.Fatalf("uncapped transientRetryDeadline = %v, want %v", got, now.Add(transientErrorCooldown))
	}

	// Capped at 15s: computed backoff and transient cooldown are clamped to 15s.
	SetQuotaCooldownCeilingSeconds(15)
	if gotD, gotLevel := nextQuotaCooldown(3, false); gotD != 8*time.Second || gotLevel != 4 {
		t.Fatalf("below ceiling nextQuotaCooldown(3) = (%v, %d), want (8s, 4)", gotD, gotLevel)
	}
	if gotD, gotLevel := nextQuotaCooldown(4, false); gotD != 15*time.Second || gotLevel != 4 {
		t.Fatalf("at ceiling nextQuotaCooldown(4) = (%v, %d), want (15s, 4)", gotD, gotLevel)
	}
	if gotD, gotLevel := nextQuotaCooldown(20, false); gotD != 15*time.Second || gotLevel != 20 {
		t.Fatalf("above quotaBackoffMax nextQuotaCooldown(20) = (%v, %d), want (15s, 20)", gotD, gotLevel)
	}
	if got := transientRetryDeadline(now, nil, false, 0); !got.Equal(now.Add(15 * time.Second)) {
		t.Fatalf("capped transientRetryDeadline(default) = %v, want %v", got, now.Add(15*time.Second))
	}
	if got := transientRetryDeadline(now, nil, false, 120); !got.Equal(now.Add(15 * time.Second)) {
		t.Fatalf("capped transientRetryDeadline(120s) = %v, want %v", got, now.Add(15*time.Second))
	}
	cfNext, _ := nextCloudflareCooldown(6, false, now)
	if !cfNext.Equal(now.Add(15 * time.Second)) {
		t.Fatalf("capped nextCloudflareCooldown(6) = %v, want %v", cfNext, now.Add(15*time.Second))
	}

	// Explicit positive upstream Retry-After is honored as-is and not clamped by ceiling.
	explicitRetry := 90 * time.Second
	if got := transientRetryDeadline(now, &explicitRetry, false, 0); !got.Equal(now.Add(90 * time.Second)) {
		t.Fatalf("explicit Retry-After transientRetryDeadline = %v, want %v", got, now.Add(90*time.Second))
	}
}

func TestEarliestRecoveryFallback_AllCooled(t *testing.T) {
	prev := cooldownFallbackEarliestRecovery.Load()
	defer func() {
		cooldownFallbackEarliestRecovery.Store(prev)
	}()

	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	model := "gpt-test"
	later := &Auth{
		ID:       "auth-later",
		Provider: "openai",
		ModelStates: map[string]*ModelState{
			model: {
				Status:         StatusError,
				Unavailable:    true,
				NextRetryAfter: now.Add(90 * time.Second),
				Quota: QuotaState{
					Exceeded:      true,
					Reason:        "quota",
					NextRecoverAt: now.Add(90 * time.Second),
				},
			},
		},
	}
	earlier := &Auth{
		ID:       "auth-earlier",
		Provider: "openai",
		ModelStates: map[string]*ModelState{
			model: {
				Status:         StatusError,
				Unavailable:    true,
				NextRetryAfter: now.Add(20 * time.Second),
				Quota: QuotaState{
					Exceeded:      true,
					Reason:        "quota",
					NextRecoverAt: now.Add(20 * time.Second),
				},
			},
		},
	}
	auths := []*Auth{later, earlier}

	// Default false: returns model_cooldown error.
	SetCooldownFallbackEarliestRecovery(false)
	if _, errPick := getAvailableAuthsWithPriorityModeForRequest(context.Background(), auths, "openai", model, now, false); errPick == nil {
		t.Fatal("expected model_cooldown error when fallback is disabled")
	} else if mc, ok := errPick.(*modelCooldownError); !ok || !mc.IsModelCooldown() {
		t.Fatalf("expected *modelCooldownError, got %T: %v", errPick, errPick)
	}

	// Enabled true: picks single candidate with earliest NextRetryAfter.
	SetCooldownFallbackEarliestRecovery(true)
	got, errPick := getAvailableAuthsWithPriorityModeForRequest(context.Background(), auths, "openai", model, now, false)
	if errPick != nil {
		t.Fatalf("unexpected error with fallback enabled: %v", errPick)
	}
	if len(got) != 1 || got[0].ID != earlier.ID {
		t.Fatalf("fallback picked %v, want [%s]", got, earlier.ID)
	}

	// Also verify Manager.availableAuthsForRouteModelForRequest path.
	mgr := NewManager(nil, nil, nil)
	gotMgr, errMgr := mgr.availableAuthsForRouteModelForRequest(context.Background(), auths, "openai", model, now, false)
	if errMgr != nil {
		t.Fatalf("Manager fallback error: %v", errMgr)
	}
	if len(gotMgr) != 1 || gotMgr[0].ID != earlier.ID {
		t.Fatalf("Manager fallback picked %v, want [%s]", gotMgr, earlier.ID)
	}
}

func TestEarliestRecoveryFallback_NeverSelectsDisabledOrUnauthorized(t *testing.T) {
	prev := cooldownFallbackEarliestRecovery.Load()
	defer func() {
		cooldownFallbackEarliestRecovery.Store(prev)
	}()
	SetCooldownFallbackEarliestRecovery(true)

	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	model := "gpt-test"

	disabledEarlier := &Auth{
		ID:       "auth-disabled-earliest",
		Provider: "openai",
		Disabled: true,
		Status:   StatusDisabled,
		ModelStates: map[string]*ModelState{
			model: {
				Status:         StatusError,
				Unavailable:    true,
				NextRetryAfter: now.Add(5 * time.Second),
				Quota: QuotaState{
					Exceeded:      true,
					Reason:        "quota",
					NextRecoverAt: now.Add(5 * time.Second),
				},
			},
		},
	}
	unauthorizedEarlier := &Auth{
		ID:          "auth-unauth-earliest",
		Provider:    "openai",
		Status:      StatusError,
		Unavailable: true,
		LastError: &Error{
			HTTPStatus: http.StatusUnauthorized,
			Message:    "invalid api key",
		},
	}
	eligibleCooled := &Auth{
		ID:       "auth-eligible-cooled",
		Provider: "openai",
		ModelStates: map[string]*ModelState{
			model: {
				Status:         StatusError,
				Unavailable:    true,
				NextRetryAfter: now.Add(60 * time.Second),
				Quota: QuotaState{
					Exceeded:      true,
					Reason:        "quota",
					NextRecoverAt: now.Add(60 * time.Second),
				},
			},
		},
	}

	got, errPick := getAvailableAuthsWithPriorityModeForRequest(
		context.Background(),
		[]*Auth{disabledEarlier, unauthorizedEarlier, eligibleCooled},
		"openai",
		model,
		now,
		false,
	)
	if errPick != nil {
		t.Fatalf("unexpected error: %v", errPick)
	}
	if len(got) != 1 || got[0].ID != eligibleCooled.ID {
		t.Fatalf("expected only %s to be selected, got %v", eligibleCooled.ID, got)
	}

	// If no eligible candidates exist (only disabled/unauthorized), fallback must return nil/error.
	if picked := pickEarliestCooldownCandidate(context.Background(), []*Auth{disabledEarlier, unauthorizedEarlier}, func(*Auth) string { return model }, now); picked != nil {
		t.Fatalf("expected nil when only disabled/unauthorized candidates exist, got %s", picked.ID)
	}
}

func TestManualCooldownReset_AdvancesRecoverySequence(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	model := "gpt-reset-test"
	mgr := NewManager(nil, nil, nil)

	a := &Auth{
		ID:       "auth-reset-seq",
		Provider: "openai",
		Status:   StatusActive,
	}
	if _, errReg := mgr.Register(ctx, a); errReg != nil {
		t.Fatalf("Register() error = %v", errReg)
	}

	// Simulate an in-flight request started before the manual reset.
	staleSeq := mgr.nextExecutionSeq()

	// Cool down the credential on the model.
	mgr.MarkResult(ctx, Result{
		AuthID:       a.ID,
		Provider:     "openai",
		Model:        model,
		Success:      false,
		ExecutionSeq: staleSeq,
		Error: &Error{
			HTTPStatus: http.StatusTooManyRequests,
			Message:    "quota exceeded",
		},
	})

	// Manual cooldown reset clears state and advances both quota and availability recovery watermarks.
	resetAuth, _, errReset := mgr.ResetQuota(ctx, a.ID)
	if errReset != nil {
		t.Fatalf("ResetQuota() error = %v", errReset)
	}
	if resetAuth == nil {
		t.Fatal("ResetQuota() returned nil auth")
	}
	if resetAuth.quotaResetSeq < staleSeq {
		t.Fatalf("quotaResetSeq = %d, want >= %d", resetAuth.quotaResetSeq, staleSeq)
	}
	if resetAuth.availabilityRecoveredSeq < staleSeq {
		t.Fatalf("availabilityRecoveredSeq = %d, want >= %d", resetAuth.availabilityRecoveredSeq, staleSeq)
	}

	// A stale late quota failure from the earlier attempt must NOT re-cool the reset credential.
	mgr.MarkResult(ctx, Result{
		AuthID:       a.ID,
		Provider:     "openai",
		Model:        model,
		Success:      false,
		ExecutionSeq: staleSeq,
		Error: &Error{
			HTTPStatus: http.StatusTooManyRequests,
			Message:    "quota exceeded",
		},
	})

	// A stale late non-quota transient failure from the earlier attempt must also NOT re-cool it.
	mgr.MarkResult(ctx, Result{
		AuthID:       a.ID,
		Provider:     "openai",
		Model:        model,
		Success:      false,
		ExecutionSeq: staleSeq,
		Error: &Error{
			HTTPStatus: http.StatusServiceUnavailable,
			Message:    "service unavailable",
		},
	})

	afterStale, ok := mgr.GetByID(a.ID)
	if !ok || afterStale == nil {
		t.Fatal("GetByID() failed after stale failures")
	}
	if blocked, reason, _ := isAuthBlockedForModel(afterStale, model, now.Add(time.Second)); blocked {
		t.Fatalf("stale failures re-cooled reset credential: blocked=%v reason=%v state=%+v", blocked, reason, afterStale.ModelStates[model])
	}

	// A fresh request started after the reset CAN still cool the credential normally.
	freshSeq := mgr.nextExecutionSeq()
	mgr.MarkResult(ctx, Result{
		AuthID:       a.ID,
		Provider:     "openai",
		Model:        model,
		Success:      false,
		ExecutionSeq: freshSeq,
		Error: &Error{
			HTTPStatus: http.StatusTooManyRequests,
			Message:    "quota exceeded",
		},
	})
	afterFresh, ok := mgr.GetByID(a.ID)
	if !ok || afterFresh == nil {
		t.Fatal("GetByID() failed after fresh failure")
	}
	if blocked, reason, _ := isAuthBlockedForModel(afterFresh, model, time.Now()); !blocked || reason != blockReasonCooldown {
		t.Fatalf("fresh post-reset failure did not cool credential: blocked=%v reason=%v", blocked, reason)
	}
}
