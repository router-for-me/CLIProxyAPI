package auth

import (
	"net/http"
	"testing"
	"time"
)

func TestEqualSchedulingCooldownsPreservesRealChanges(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	quota := QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: now.Add(time.Hour)}
	base := []CooldownStateRecord{{
		AuthID: "quota", Model: "model", Quota: quota, NextRetryAfter: quota.NextRecoverAt,
		LastError: &Error{HTTPStatus: http.StatusTooManyRequests, Message: "original response"},
		IndependentState: &ModelState{Status: StatusError, Quota: quota, StatusMessage: "original response",
			LastError: &Error{HTTPStatus: http.StatusTooManyRequests, Message: "original response"}},
	}}
	for _, tc := range []struct {
		name  string
		edit  func(*CooldownStateRecord)
		equal bool
	}{
		{"quota text", func(r *CooldownStateRecord) { r.LastError.Message = "updated response" }, true},
		{"shadow text", func(r *CooldownStateRecord) {
			r.IndependentState.StatusMessage = "updated response"
			r.IndependentState.LastError.Message = "updated response"
		}, true},
		{"deadline", func(r *CooldownStateRecord) { r.NextRetryAfter = r.NextRetryAfter.Add(time.Minute) }, false},
		{"force provenance", func(r *CooldownStateRecord) { r.QuotaForceCooldownUntil = now.Add(time.Minute) }, false},
		{"independent failure", func(r *CooldownStateRecord) { r.IndependentNonQuotaCooldownUntil = now.Add(time.Minute) }, false},
		{"classification", func(r *CooldownStateRecord) { r.LastError.Code = ErrorCodeForceCooldown }, false},
		{"status", func(r *CooldownStateRecord) { r.LastError.HTTPStatus = http.StatusForbidden }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			updated := CloneCredentialCooldowns(base)
			tc.edit(&updated[0])
			before := CloneCredentialCooldowns(updated)
			if got := equalFeedbackCooldowns(CloneCredentialCooldowns(base), CloneCredentialCooldowns(updated)); got != tc.equal {
				t.Fatalf("scheduling equality = %t, want %t", got, tc.equal)
			}
			if base[0].LastError.Message != "original response" || !EqualCredentialCooldowns(before, updated) {
				t.Fatal("comparison modified its inputs")
			}
		})
	}
}

func TestQuotaResetPreservesMaskedNonQuotaFailure(t *testing.T) {
	at := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	for _, challenge := range []bool{false, true} {
		a := &Auth{ID: "account", Status: StatusActive}
		failure := Result{Model: "free", Error: &Error{Code: ErrorCodeForceCooldown, HTTPStatus: 403, Message: "forbidden"}}
		if challenge {
			failure.Error.Message = "cf-mitigated: challenge"
		}
		ApplyCredentialFeedback(a, failure, at, CredentialResultPolicy{})
		own := a.ModelStates["free"].Clone()
		if challenge && (own.Quota.Reason != "cloudflare challenge" || own.Quota.BackoffLevel == 0) {
			t.Fatal("expected a classified Cloudflare challenge with backoff")
		}
		delay := time.Hour
		quota := Result{Model: "free", Error: &Error{Code: ErrorCodeForceCooldown, HTTPStatus: 429}, RetryAfter: &delay}
		ApplyCredentialFeedback(a, quota, at.Add(time.Second), CredentialResultPolicy{})
		quota.Model, quota.CredentialScope = "metered", true
		ApplyCredentialFeedback(a, quota, at.Add(2*time.Second), CredentialResultPolicy{})
		resetAt := at.Add(3 * time.Second)
		if reset := ResetCredentialQuota(a, []string{"free"}, resetAt); reset.Account || len(reset.Models) != 1 {
			t.Fatalf("named reset: %+v", reset)
		}
		if reset := ResetCredentialQuota(a, nil, resetAt.Add(time.Second)); !reset.Account {
			t.Fatal("account quota lost after named reset")
		}
		state := a.ModelStates["free"]
		if !state.NextRetryAfter.Equal(own.NextRetryAfter) || !effectiveModelForceUntil(state).Equal(effectiveModelForceUntil(own)) ||
			state.LastError == nil || state.LastError.HTTPStatus != 403 || !cooldownQuotaEqual(state.Quota, own.Quota) ||
			!state.QuotaResetAt.Equal(resetAt) {
			t.Fatalf("independent failure changed across model and account resets: %+v; original %+v", state, own)
		}
	}
}

func TestAccountWrapDoesNotAdvanceModelExecution(t *testing.T) {
	at := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	a := &Auth{ID: "account", Status: StatusActive}
	failure := Result{Model: "m", Error: &Error{HTTPStatus: 403}, ObservedAt: at}
	ApplyCredentialFeedback(a, failure, at, CredentialResultPolicy{})
	quotaAt := at.Add(time.Second)
	ApplyCredentialFeedback(a, Result{Model: "m", Error: &Error{HTTPStatus: 429}, CredentialScope: true, ObservedAt: quotaAt}, quotaAt, CredentialResultPolicy{})
	if !a.ModelStates["m"].UpdatedAt.Equal(at) || !a.CredentialObservedAt.Equal(quotaAt) {
		t.Fatal("account feedback changed the model execution time")
	}
	records := CredentialCooldowns(a, quotaAt, false)
	restored := &Auth{ID: a.ID, Status: StatusActive}
	RestoreCredentialCooldowns(restored, records, quotaAt, false)
	if state := restored.ModelStates["m"]; state == nil || !state.UpdatedAt.Equal(at) || !state.AccountEventAt.Equal(quotaAt) {
		t.Fatalf("stored wrap lost its separate event clocks: %+v", state)
	}
	ReleaseCredentialQuota(a, quotaAt)
	if !a.ModelStates["m"].UpdatedAt.Equal(at) {
		t.Fatal("account release changed the model execution time")
	}
}

func TestPeerQuotaWrapAndReleaseKeepIndependentDeadline(t *testing.T) {
	at := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		status   int
		duration time.Duration
	}{{403, 30 * time.Minute}, {500, time.Minute}} {
		delay := 2 * time.Minute
		accountAt := at.Add(time.Second)
		accountEnd := accountAt.Add(delay)
		local := &Auth{ID: "account", Status: StatusActive}
		shared := local.Clone()
		ApplyCredentialFeedback(local, Result{Model: "free", ObservedAt: at, Error: &Error{HTTPStatus: tc.status}}, at, CredentialResultPolicy{TransientErrorCooldownSeconds: 60})
		ApplyCredentialFeedback(shared, Result{Model: "metered", ObservedAt: accountAt, CredentialScope: true, RetryAfter: &delay, Error: &Error{HTTPStatus: 429}}, accountAt, CredentialResultPolicy{})
		peer := shared.Clone()
		if !MergeCredentialModelFeedback(peer, local, accountAt, false, false) {
			t.Fatal("local execution was lost")
		}
		failedUntil := at.Add(tc.duration)
		for _, explicit := range []bool{false, true} {
			snapshot, check := peer.Clone(), accountEnd
			if explicit {
				check = accountAt.Add(time.Second)
				ResetCredentialQuota(shared, nil, check)
				snapshot = shared.Clone()
				MergeCredentialModelFeedback(snapshot, peer, check, false, false)
			}
			blocked, _, until := ModelAvailability(snapshot, "free", check)
			if blocked != failedUntil.After(check) || (blocked && !until.Equal(failedUntil)) {
				t.Fatalf("status %d explicit %t: blocked %t until %v, independent deadline %v", tc.status, explicit, blocked, until, failedUntil)
			}
			if blocked, _, _ := ModelAvailability(snapshot, "metered", check); blocked {
				t.Fatal("reporting model remained blocked")
			}
		}
	}
}

func TestFeedbackReplayAfterResetAndSharedSuccess(t *testing.T) {
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	a := &Auth{ID: "quota", Status: StatusActive}
	r := Result{Model: "m", Error: &Error{HTTPStatus: 429}, ObservedAt: at}
	p := CredentialResultPolicy{}
	ApplyCredentialFeedback(a, r, at, p)
	cleared := at.Add(2 * time.Second)
	ResetCredentialQuota(a, []string{"m"}, cleared)
	if effect := ApplyCredentialFeedback(a, r, at, p); effect != (CredentialFeedback{}) || a.ModelStates["m"].Quota.Exceeded {
		t.Fatalf("replayed quota after reset: %+v", effect)
	}
	local := a.Clone()
	failed := cleared.Add(time.Second)
	ApplyCredentialFeedback(local, Result{Model: "m", Error: &Error{HTTPStatus: 403}, ObservedAt: failed}, failed, p)
	success := failed.Add(time.Second)
	ApplyCredentialFeedback(a, Result{Model: "m", Success: true, ObservedAt: success}, success, p)
	MergeCredentialModelFeedback(a, local, success, false, false)
	if blocked, _, _ := ModelAvailability(a, "m", success); blocked || !a.ModelStates["m"].UpdatedAt.Equal(success) {
		t.Fatal("older independent failure overwrote shared success")
	}
}

func TestMergeCredentialModelFeedbackAtQuotaResetBoundary(t *testing.T) {
	at := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	now := at.Add(time.Second)
	for _, tt := range []struct {
		name     string
		code     int
		offset   time.Duration
		observed bool
		want     bool
	}{
		{"forbidden on same clock tick", http.StatusForbidden, 0, false, true},
		{"unavailable on same clock tick", http.StatusServiceUnavailable, 0, false, true},
		{"older failure", http.StatusForbidden, -time.Second, false, false},
		{"observed execution wins tie", http.StatusForbidden, 0, true, false},
		{"newer failure", http.StatusForbidden, time.Millisecond, true, true},
		{"quota replay", http.StatusTooManyRequests, 0, false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			state := &ModelState{
				Status: StatusError, Unavailable: true, UpdatedAt: at, NextRetryAfter: at.Add(time.Hour),
				LastError: &Error{HTTPStatus: http.StatusTooManyRequests},
				Quota:     QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: at.Add(time.Hour)},
			}
			if tt.observed {
				state.LastObservedAt = at
			}
			shared := &Auth{ID: "a", Status: StatusActive, ModelStates: map[string]*ModelState{"m": state}}
			local := &Auth{ID: "a", Status: StatusActive}
			failed := at.Add(tt.offset)
			ApplyCredentialFeedback(local, Result{Model: "m", Error: &Error{HTTPStatus: tt.code}, ObservedAt: failed}, failed, CredentialResultPolicy{})
			ResetCredentialQuota(shared, []string{"m"}, now)
			MergeCredentialModelFeedback(shared, local, now, false, false)
			got := shared.ModelStates["m"]
			if got.Quota.Exceeded || !got.QuotaResetAt.Equal(now) || (got.LastError != nil) != tt.want ||
				tt.want && (got.LastError.HTTPStatus != tt.code || !got.NextRetryAfter.After(now)) {
				t.Fatalf("model after reset = %+v, want independent failure = %v", got, tt.want)
			}
		})
	}
}
