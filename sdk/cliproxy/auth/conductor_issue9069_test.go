package auth

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type issue9069NoopExecutor struct {
	id string
}

func (e *issue9069NoopExecutor) Identifier() string { return e.id }

func (e *issue9069NoopExecutor) Execute(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, errors.New("unexpected upstream execution")
}

func (e *issue9069NoopExecutor) ExecuteStream(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	return nil, errors.New("unexpected upstream stream execution")
}

func (e *issue9069NoopExecutor) Refresh(_ context.Context, a *Auth) (*Auth, error) { return a, nil }

func (e *issue9069NoopExecutor) CountTokens(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}

func (e *issue9069NoopExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

func newIssue9069OverloadedAuth(id, provider, model string, updatedAt, retryAt time.Time) *Auth {
	overloadBody := `{"type":"error","error":{"type":"service_unavailable_error","code":"server_is_overloaded","message":"Our servers are currently overloaded. Please try again later."}}`
	err := &Error{
		Code:       "server_is_overloaded",
		Message:    overloadBody,
		HTTPStatus: http.StatusServiceUnavailable,
		Retryable:  true,
	}
	return &Auth{
		ID:            id,
		Provider:      provider,
		Status:        StatusActive,
		UpdatedAt:     updatedAt,
		LastError:     err.Clone(),
		StatusMessage: overloadBody,
		ModelStates: map[string]*ModelState{
			model: {
				Status:         StatusActive,
				Unavailable:    true,
				NextRetryAfter: retryAt,
				UpdatedAt:      updatedAt,
				LastError:      err.Clone(),
				StatusMessage:  overloadBody,
			},
		},
	}
}

func newIssue9069QuotaAuth(id, provider, model string, updatedAt, recoverAt time.Time) *Auth {
	quotaBody := `{"error":{"type":"usage_limit_reached","code":"usage_limit_reached","message":"The usage limit has been reached"}}`
	err := &Error{
		Code:       "usage_limit_reached",
		Message:    quotaBody,
		HTTPStatus: http.StatusTooManyRequests,
		Retryable:  true,
	}
	return &Auth{
		ID:             id,
		Provider:       provider,
		Status:         StatusActive,
		Unavailable:    true,
		NextRetryAfter: recoverAt,
		UpdatedAt:      updatedAt,
		LastError:      err.Clone(),
		StatusMessage:  quotaBody,
		Quota: QuotaState{
			Exceeded:      true,
			Reason:        "credential_quota",
			NextRecoverAt: recoverAt,
		},
		ModelStates: map[string]*ModelState{
			model: {
				Status:         StatusActive,
				Unavailable:    true,
				NextRetryAfter: recoverAt,
				UpdatedAt:      updatedAt,
				LastError:      err.Clone(),
				StatusMessage:  quotaBody,
				Quota: QuotaState{
					Exceeded:      true,
					Reason:        "credential_quota",
					NextRecoverAt: recoverAt,
				},
			},
		},
	}
}

func TestIssue9069_MixedOverloadAndQuotaReportsAggregateReasons(t *testing.T) {
	const model = "gpt-6.2-sol-issue9069"
	now := time.Now()
	earliestRetry := now.Add(325 * time.Second)
	laterOverloadRetry := now.Add(373 * time.Second)
	quotaRecover := now.Add(time.Hour)

	auth1 := newIssue9069OverloadedAuth("codex-secret-acct-1", "codex", model, now.Add(-3*time.Minute), earliestRetry)
	auth2 := newIssue9069OverloadedAuth("codex-secret-acct-2", "codex", model, now.Add(-2*time.Minute), laterOverloadRetry)
	auth3 := newIssue9069QuotaAuth("codex-secret-acct-3", "codex", model, now.Add(-1*time.Minute), quotaRecover)

	manager := NewManager(nil, nil, nil)
	manager.RegisterExecutor(&issue9069NoopExecutor{id: "codex"})
	reg := registry.GetGlobalRegistry()
	for _, a := range []*Auth{auth1, auth2, auth3} {
		if _, errReg := manager.Register(context.Background(), a); errReg != nil {
			t.Fatalf("Register(%s): %v", a.ID, errReg)
		}
		reg.RegisterClient(a.ID, "codex", []*registry.ModelInfo{{ID: model}})
		id := a.ID
		t.Cleanup(func() {
			reg.UnregisterClient(id)
		})
	}

	_, errExec := manager.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
	if errExec == nil {
		t.Fatal("Execute() error = nil, want 503 auth_unavailable")
	}
	var authErr *Error
	if !errors.As(errExec, &authErr) || authErr == nil {
		t.Fatalf("expected *Error, got %T (%v)", errExec, errExec)
	}
	if authErr.Code != "auth_unavailable" || authErr.HTTPStatus != http.StatusServiceUnavailable {
		t.Fatalf("code=%q status=%d, want auth_unavailable / 503", authErr.Code, authErr.HTTPStatus)
	}

	msg := errExec.Error()
	if !strings.Contains(msg, "blocked: temporary overload (2), quota cooldown (1)") {
		t.Fatalf("error message missing aggregate blocking reasons: %q", msg)
	}
	if !strings.Contains(msg, "usage_limit_reached: The usage limit has been reached") {
		t.Fatalf("error message missing latest upstream error: %q", msg)
	}
	for _, secretID := range []string{auth1.ID, auth2.ID, auth3.ID} {
		if strings.Contains(msg, secretID) {
			t.Fatalf("error message leaked account identifier %q: %q", secretID, msg)
		}
	}

	retryAfterRaw := SafeResponseHeaders(errExec).Get("Retry-After")
	retryAfterSec, errAtoi := strconv.Atoi(retryAfterRaw)
	if errAtoi != nil || retryAfterSec < 320 || retryAfterSec > 326 {
		t.Fatalf("Retry-After = %q, want ~325s tied to earliest overload recovery", retryAfterRaw)
	}
}

func TestIssue9069_MarkResultFlowMixedOverloadAndQuota(t *testing.T) {
	const model = "gpt-6.2-sol-issue9069-markresult"
	manager := NewManager(nil, nil, nil)
	manager.RegisterExecutor(&issue9069NoopExecutor{id: "codex"})
	reg := registry.GetGlobalRegistry()

	ids := []string{"codex-mark-1", "codex-mark-2", "codex-mark-3"}
	for _, id := range ids {
		a := &Auth{ID: id, Provider: "codex", Status: StatusActive}
		if _, errReg := manager.Register(context.Background(), a); errReg != nil {
			t.Fatalf("Register(%s): %v", id, errReg)
		}
		reg.RegisterClient(id, "codex", []*registry.ModelInfo{{ID: model}})
		authID := id
		t.Cleanup(func() {
			reg.UnregisterClient(authID)
		})
	}

	retry325 := 325 * time.Second
	retry373 := 373 * time.Second
	retryQuota := time.Hour
	overloadBody := `{"type":"error","error":{"type":"service_unavailable_error","code":"server_is_overloaded","message":"Our servers are currently overloaded. Please try again later."}}`
	quotaBody := `{"error":{"type":"usage_limit_reached","code":"usage_limit_reached","message":"The usage limit has been reached"}}`

	manager.MarkResult(context.Background(), Result{
		AuthID:     ids[0],
		Provider:   "codex",
		Model:      model,
		Success:    false,
		RetryAfter: &retry325,
		Error: &Error{
			HTTPStatus: http.StatusBadGateway,
			Message:    overloadBody,
		},
	})
	manager.MarkResult(context.Background(), Result{
		AuthID:     ids[1],
		Provider:   "codex",
		Model:      model,
		Success:    false,
		RetryAfter: &retry373,
		Error: &Error{
			HTTPStatus: http.StatusServiceUnavailable,
			Message:    overloadBody,
		},
	})
	manager.MarkResult(context.Background(), Result{
		AuthID:          ids[2],
		Provider:        "codex",
		Model:           model,
		Success:         false,
		CredentialScope: true,
		RetryAfter:      &retryQuota,
		Error: &Error{
			HTTPStatus: http.StatusTooManyRequests,
			Message:    quotaBody,
		},
	})

	_, errExec := manager.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
	if errExec == nil {
		t.Fatal("Execute() error = nil, want 503 auth_unavailable")
	}
	msg := errExec.Error()
	if !strings.Contains(msg, "blocked: temporary overload (2), quota cooldown (1)") {
		t.Fatalf("MarkResult flow error missing aggregate blocking reasons: %q", msg)
	}
	if !strings.Contains(msg, "usage_limit_reached: The usage limit has been reached") {
		t.Fatalf("MarkResult flow error missing latest upstream error: %q", msg)
	}
	for _, secretID := range ids {
		if strings.Contains(msg, secretID) {
			t.Fatalf("MarkResult flow error leaked account identifier %q: %q", secretID, msg)
		}
	}
	retryAfterSec, errAtoi := strconv.Atoi(SafeResponseHeaders(errExec).Get("Retry-After"))
	if errAtoi != nil || retryAfterSec < 320 || retryAfterSec > 326 {
		t.Fatalf("MarkResult flow Retry-After = %q, want ~325s", SafeResponseHeaders(errExec).Get("Retry-After"))
	}
}

func TestIssue9069_LegacyAndCrossProviderMixedReasonsAndSingleReasonUnchanged(t *testing.T) {
	t.Parallel()

	const model = "gpt-6.2-sol-issue9069-legacy"
	now := time.Now()
	auth1 := newIssue9069OverloadedAuth("legacy-acct-1", "codex", model, now.Add(-3*time.Minute), now.Add(200*time.Second))
	auth2 := newIssue9069OverloadedAuth("legacy-acct-2", "codex", model, now.Add(-2*time.Minute), now.Add(250*time.Second))
	auth3 := newIssue9069QuotaAuth("legacy-acct-3", "codex", model, now.Add(-1*time.Minute), now.Add(time.Hour))

	manager := NewManager(nil, nil, nil)

	t.Run("legacy_mixed_overload_and_quota", func(t *testing.T) {
		_, errAvail := manager.availableAuthsForRouteModel([]*Auth{auth1, auth2, auth3}, "codex", model, now)
		if errAvail == nil {
			t.Fatal("expected unavailable error")
		}
		msg := errAvail.Error()
		if !strings.Contains(msg, "blocked: temporary overload (2), quota cooldown (1)") {
			t.Fatalf("legacy error missing aggregate blocking reasons: %q", msg)
		}
		if retryAfter := SafeResponseHeaders(errAvail).Get("Retry-After"); retryAfter != "200" {
			t.Fatalf("legacy Retry-After = %q, want 200", retryAfter)
		}
	})

	t.Run("cross_provider_mixed_overload_and_quota", func(t *testing.T) {
		mixModel := "gpt-6.2-sol-issue9069-mixed"
		authA := newIssue9069OverloadedAuth("mix-acct-1", "codex", mixModel, now.Add(-3*time.Minute), now.Add(180*time.Second))
		authB := newIssue9069QuotaAuth("mix-acct-2", "claude", mixModel, now.Add(-1*time.Minute), now.Add(time.Hour))

		mixMgr := NewManager(nil, nil, nil)
		mixMgr.RegisterExecutor(&issue9069NoopExecutor{id: "codex"})
		mixMgr.RegisterExecutor(&issue9069NoopExecutor{id: "claude"})
		reg := registry.GetGlobalRegistry()
		for _, a := range []*Auth{authA, authB} {
			if _, errReg := mixMgr.Register(context.Background(), a); errReg != nil {
				t.Fatalf("Register(%s): %v", a.ID, errReg)
			}
			reg.RegisterClient(a.ID, a.Provider, []*registry.ModelInfo{{ID: mixModel}})
			id := a.ID
			t.Cleanup(func() {
				reg.UnregisterClient(id)
			})
		}

		_, errPick := mixMgr.Execute(context.Background(), []string{"codex", "claude"}, cliproxyexecutor.Request{Model: mixModel}, cliproxyexecutor.Options{})
		if errPick == nil {
			t.Fatal("expected cross-provider unavailable error")
		}
		msg := errPick.Error()
		if !strings.Contains(msg, "blocked: temporary overload (1), quota cooldown (1)") {
			t.Fatalf("cross-provider error missing aggregate blocking reasons: %q", msg)
		}
		retryAfterSec, errAtoi := strconv.Atoi(SafeResponseHeaders(errPick).Get("Retry-After"))
		if errAtoi != nil || retryAfterSec < 175 || retryAfterSec > 181 {
			t.Fatalf("cross-provider Retry-After = %q, want ~180", SafeResponseHeaders(errPick).Get("Retry-After"))
		}
	})

	t.Run("selector_direct_mixed_overload_and_quota", func(t *testing.T) {
		_, errPick := (&RoundRobinSelector{}).Pick(context.Background(), "codex", model, cliproxyexecutor.Options{}, []*Auth{auth1, auth2, auth3})
		if errPick == nil {
			t.Fatal("expected selector unavailable error")
		}
		msg := errPick.Error()
		if !strings.Contains(msg, "blocked: temporary overload (2), quota cooldown (1)") {
			t.Fatalf("selector error missing aggregate blocking reasons: %q", msg)
		}
		retryAfterSec, errAtoi := strconv.Atoi(SafeResponseHeaders(errPick).Get("Retry-After"))
		if errAtoi != nil || retryAfterSec < 195 || retryAfterSec > 201 {
			t.Fatalf("selector Retry-After = %q, want ~200", SafeResponseHeaders(errPick).Get("Retry-After"))
		}
	})

	t.Run("single_reason_overload_omits_mixed_breakdown", func(t *testing.T) {
		_, errAvail := manager.availableAuthsForRouteModel([]*Auth{auth1, auth2}, "codex", model, now)
		if errAvail == nil {
			t.Fatal("expected unavailable error")
		}
		msg := errAvail.Error()
		if strings.Contains(msg, "blocked:") {
			t.Fatalf("single-reason overload should omit mixed blocked breakdown, got %q", msg)
		}
		if !strings.Contains(msg, "server_is_overloaded") {
			t.Fatalf("single-reason overload should still preserve upstream summary, got %q", msg)
		}
	})

	t.Run("expired_quota_with_active_overload_counts_as_overload_not_quota", func(t *testing.T) {
		expiredQuotaOverload := newIssue9069OverloadedAuth("expired-quota-overload-acct", "codex", model, now.Add(-2*time.Minute), now.Add(220*time.Second))
		expiredQuotaOverload.ModelStates[model].Quota = QuotaState{
			Exceeded:      true,
			Reason:        "quota",
			NextRecoverAt: now.Add(-5 * time.Minute),
		}

		// Both scheduler and legacy paths must classify expiredQuotaOverload as temporary overload.
		_, errAvail := manager.availableAuthsForRouteModel([]*Auth{auth1, expiredQuotaOverload, auth3}, "codex", model, now)
		if errAvail == nil {
			t.Fatal("expected unavailable error")
		}
		if msg := errAvail.Error(); !strings.Contains(msg, "blocked: temporary overload (2), quota cooldown (1)") {
			t.Fatalf("legacy expired-quota+overload error = %q, want temporary overload (2), quota cooldown (1)", msg)
		}

		schedModel := "gpt-6.2-sol-issue9069-expquota"
		a1 := newIssue9069OverloadedAuth("expq-sched-1", "codex", schedModel, now.Add(-3*time.Minute), now.Add(200*time.Second))
		a2 := newIssue9069OverloadedAuth("expq-sched-2", "codex", schedModel, now.Add(-2*time.Minute), now.Add(240*time.Second))
		a2.ModelStates[schedModel].Quota = QuotaState{
			Exceeded:      true,
			Reason:        "quota",
			NextRecoverAt: now.Add(-5 * time.Minute),
		}
		a3 := newIssue9069QuotaAuth("expq-sched-3", "codex", schedModel, now.Add(-1*time.Minute), now.Add(time.Hour))

		schedMgr := NewManager(nil, nil, nil)
		schedMgr.RegisterExecutor(&issue9069NoopExecutor{id: "codex"})
		reg := registry.GetGlobalRegistry()
		for _, a := range []*Auth{a1, a2, a3} {
			if _, errReg := schedMgr.Register(context.Background(), a); errReg != nil {
				t.Fatalf("Register(%s): %v", a.ID, errReg)
			}
			reg.RegisterClient(a.ID, "codex", []*registry.ModelInfo{{ID: schedModel}})
			id := a.ID
			t.Cleanup(func() {
				reg.UnregisterClient(id)
			})
		}
		_, errSched := schedMgr.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: schedModel}, cliproxyexecutor.Options{})
		if errSched == nil {
			t.Fatal("expected scheduler unavailable error")
		}
		if msg := errSched.Error(); !strings.Contains(msg, "blocked: temporary overload (2), quota cooldown (1)") {
			t.Fatalf("scheduler expired-quota+overload error = %q, want temporary overload (2), quota cooldown (1)", msg)
		}
	})

	t.Run("forced_non_quota_cooldown_not_counted_as_quota", func(t *testing.T) {
		forcedNonQuota := &Auth{
			ID:                 "forced-non-quota-acct",
			Provider:           "codex",
			Status:             StatusActive,
			Unavailable:        true,
			NextRetryAfter:     now.Add(180 * time.Second),
			forceCooldownUntil: now.Add(180 * time.Second),
			UpdatedAt:          now.Add(-2 * time.Minute),
			LastError: &Error{
				Code:       ErrorCodeForceCooldown,
				HTTPStatus: http.StatusServiceUnavailable,
				Message:    "manual force cooldown",
			},
			StatusMessage: "manual force cooldown",
		}
		_, errAvail := manager.availableAuthsForRouteModel([]*Auth{auth1, forcedNonQuota, auth3}, "codex", model, now)
		if errAvail == nil {
			t.Fatal("expected unavailable error")
		}
		if msg := errAvail.Error(); !strings.Contains(msg, "blocked: temporary overload (1), quota cooldown (1), other (1)") {
			t.Fatalf("forced non-quota cooldown error = %q, want temporary overload (1), quota cooldown (1), other (1)", msg)
		}

		forcedOverload := &Auth{
			ID:                 "forced-overload-acct",
			Provider:           "codex",
			Status:             StatusActive,
			Unavailable:        true,
			NextRetryAfter:     now.Add(190 * time.Second),
			forceCooldownUntil: now.Add(190 * time.Second),
			UpdatedAt:          now.Add(-2 * time.Minute),
			LastError: &Error{
				Code:       ErrorCodeForceCooldown,
				HTTPStatus: http.StatusServiceUnavailable,
				Message:    "server_is_overloaded: upstream capacity exhausted",
			},
			StatusMessage: "server_is_overloaded: upstream capacity exhausted",
		}
		_, errForcedOverload := manager.availableAuthsForRouteModel([]*Auth{auth1, forcedOverload, auth3}, "codex", model, now)
		if errForcedOverload == nil {
			t.Fatal("expected unavailable error")
		}
		if msg := errForcedOverload.Error(); !strings.Contains(msg, "blocked: temporary overload (2), quota cooldown (1)") {
			t.Fatalf("forced overload cooldown error = %q, want temporary overload (2), quota cooldown (1)", msg)
		}
	})

	t.Run("expired_token_with_stale_overload_error_not_counted_as_overload", func(t *testing.T) {
		staleOverloadExpiredToken := newIssue9069OverloadedAuth("expired-token-stale-overload", "codex", model, now.Add(-10*time.Minute), now.Add(-2*time.Minute))
		staleOverloadExpiredToken.Metadata = map[string]any{
			"access_token": "stale-token",
			"expired":      now.Add(-1 * time.Minute).UTC().Format(time.RFC3339),
		}

		// Legacy path
		_, errAvail := manager.availableAuthsForRouteModel([]*Auth{staleOverloadExpiredToken, auth3}, "codex", model, now)
		if errAvail == nil {
			t.Fatal("expected unavailable error")
		}
		msg := errAvail.Error()
		if strings.Contains(msg, "temporary overload") {
			t.Fatalf("legacy expired token with stale overload misclassified as overload: %q", msg)
		}
		if !strings.Contains(msg, "blocked: quota cooldown (1), other (1)") {
			t.Fatalf("legacy expired token error = %q, want quota cooldown (1), other (1)", msg)
		}

		// Scheduler path
		schedModel := "gpt-6.2-sol-issue9069-exptok"
		aExpired := newIssue9069OverloadedAuth("exptok-sched-1", "codex", schedModel, now.Add(-10*time.Minute), now.Add(-2*time.Minute))
		aExpired.Metadata = map[string]any{
			"access_token": "stale-token",
			"expired":      now.Add(-1 * time.Minute).UTC().Format(time.RFC3339),
		}
		aQuota := newIssue9069QuotaAuth("exptok-sched-2", "codex", schedModel, now.Add(-1*time.Minute), now.Add(time.Hour))

		schedMgr := NewManager(nil, nil, nil)
		schedMgr.RegisterExecutor(&issue9069NoopExecutor{id: "codex"})
		reg := registry.GetGlobalRegistry()
		for _, a := range []*Auth{aExpired, aQuota} {
			if _, errReg := schedMgr.Register(context.Background(), a); errReg != nil {
				t.Fatalf("Register(%s): %v", a.ID, errReg)
			}
			reg.RegisterClient(a.ID, "codex", []*registry.ModelInfo{{ID: schedModel}})
			id := a.ID
			t.Cleanup(func() {
				reg.UnregisterClient(id)
			})
		}
		_, errSched := schedMgr.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: schedModel}, cliproxyexecutor.Options{})
		if errSched == nil {
			t.Fatal("expected scheduler unavailable error")
		}
		schedMsg := errSched.Error()
		if strings.Contains(schedMsg, "temporary overload") {
			t.Fatalf("scheduler expired token with stale overload misclassified as overload: %q", schedMsg)
		}
		if !strings.Contains(schedMsg, "blocked: quota cooldown (1), other (1)") {
			t.Fatalf("scheduler expired token error = %q, want quota cooldown (1), other (1)", schedMsg)
		}
	})

	t.Run("non_cooldown_unavailable_without_recovery_window_not_counted_as_overload", func(t *testing.T) {
		nonCooldownModel := newIssue9069OverloadedAuth("no-recovery-model-acct", "codex", model, now.Add(-5*time.Minute), time.Time{})
		_, errModelAvail := manager.availableAuthsForRouteModel([]*Auth{nonCooldownModel, auth3}, "codex", model, now)
		if errModelAvail == nil {
			t.Fatal("expected unavailable error")
		}
		if msg := errModelAvail.Error(); strings.Contains(msg, "temporary overload") || !strings.Contains(msg, "blocked: quota cooldown (1), other (1)") {
			t.Fatalf("model-level non-cooldown unavailable error = %q, want quota cooldown (1), other (1) without temporary overload", msg)
		}

		overloadBody := `{"type":"error","error":{"type":"service_unavailable_error","code":"server_is_overloaded","message":"Our servers are currently overloaded. Please try again later."}}`
		nonCooldownAuth := &Auth{
			ID:            "no-recovery-auth-acct",
			Provider:      "codex",
			Status:        StatusActive,
			Unavailable:   true,
			UpdatedAt:     now.Add(-5 * time.Minute),
			StatusMessage: overloadBody,
			LastError: &Error{
				Code:       "server_is_overloaded",
				Message:    overloadBody,
				HTTPStatus: http.StatusServiceUnavailable,
			},
		}
		_, errAuthAvail := manager.availableAuthsForRouteModel([]*Auth{nonCooldownAuth, auth3}, "codex", model, now)
		if errAuthAvail == nil {
			t.Fatal("expected unavailable error")
		}
		if msg := errAuthAvail.Error(); strings.Contains(msg, "temporary overload") || !strings.Contains(msg, "blocked: quota cooldown (1), other (1)") {
			t.Fatalf("auth-level non-cooldown unavailable error = %q, want quota cooldown (1), other (1) without temporary overload", msg)
		}
	})
}
