package auth

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
)

func reviewQuotaPair(base time.Time) (*Auth, *Auth) {
	account := uuid.NewString()
	return claudeLoginAuth("review-a-"+uuid.NewString(), account, base), claudeLoginAuth("review-b-"+uuid.NewString(), account, base.Add(time.Minute))
}

func reviewQuotaFailure(authID, model string, credentialScope bool) Result {
	retryAfter := time.Hour
	return Result{
		AuthID:          authID,
		Provider:        "claude",
		Model:           model,
		CredentialScope: credentialScope,
		RetryAfter:      &retryAfter,
		Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage limit reached"},
	}
}

func reviewQuotaExceeded(auth *Auth, model string, credentialScope bool) bool {
	if credentialScope {
		return auth.Quota.Exceeded
	}
	state := existingModelState(auth, model)
	return state != nil && state.Quota.Exceeded
}

func TestAccountGroupUnsequencedQuotaIsNotCopiedPastPeerReset(t *testing.T) {
	const model = "claude-review-fenced-source"
	for name, credentialScope := range map[string]bool{"credential": true, "model": false} {
		t.Run(name, func(t *testing.T) {
			now := time.Now()
			a, b := reviewQuotaPair(now.Add(-time.Hour))
			ApplyCredentialResult(a, reviewQuotaFailure(a.ID, model, credentialScope), now, CredentialResultPolicy{})
			staleA := a.Clone()
			ResetAccountGroupCredentialQuota(b, nil, nil, 0, now.Add(time.Second))

			ApplyAccountGroupQuotaCooldown(staleA, []*Auth{b}, model, credentialScope, now.Add(2*time.Second), CredentialResultPolicy{})
			if reviewQuotaExceeded(b, model, credentialScope) {
				t.Fatalf("SDK propagation reinstated a pre-reset quota: %+v %+v", b.Quota, existingModelState(b, model))
			}

			manager := NewManager(nil, &RoundRobinSelector{}, nil)
			for _, login := range []*Auth{staleA, b} {
				if _, err := manager.Register(WithSkipPersist(context.Background()), login.Clone()); err != nil {
					t.Fatalf("Register: %v", err)
				}
			}
			manager.mu.Lock()
			manager.auths[a.ID] = staleA.Clone()
			manager.auths[b.ID] = b.Clone()
			manager.accountGroupQuotas = nil
			manager.mu.Unlock()
			manager.coolAccountGroupSiblings(context.Background(), staleA.Clone(), model, "", credentialScope)
			if got := mustAccountGroupAuth(t, manager, b.ID); reviewQuotaExceeded(got, model, credentialScope) {
				t.Fatalf("manager sweep reinstated a pre-reset quota: %+v %+v", got.Quota, existingModelState(got, model))
			}
		})
	}
}

func TestAccountGroupDisabledModelQuotaStillSupersedesRelease(t *testing.T) {
	const model = "claude-review-disabled-model"
	now := time.Now()
	a, b := reviewQuotaPair(now.Add(-time.Hour))
	c, _ := reviewQuotaPair(now)
	c.Metadata = a.Clone().Metadata

	for auth, seq := range map[*Auth]uint64{c: 1, b: 3} {
		failure := reviewQuotaFailure(auth.ID, model, false)
		failure.ExecutionSeq = seq
		ApplyCredentialResult(auth, failure, now, CredentialResultPolicy{})
	}
	existingModelState(b, model).Status = StatusDisabled

	changed := ApplyAccountGroupQuotaRelease(a, []*Auth{b, c}, model, false, 2, time.Time{}, time.Time{}, now.Add(time.Second), CredentialResultPolicy{})
	if len(changed) != 0 || !reviewQuotaExceeded(c, model, false) {
		t.Fatalf("delayed release cleared the copy of an older quota despite a newer one on a disabled model: changed=%v c=%+v", changed, existingModelState(c, model))
	}
}

func TestAccountGroupNewQuotaWindowDropsOldObservationTime(t *testing.T) {
	const model = "claude-review-window"
	for name, credentialScope := range map[string]bool{"credential": true, "model": false} {
		t.Run(name, func(t *testing.T) {
			now := time.Now()
			a, _ := reviewQuotaPair(now.Add(-time.Hour))
			first := reviewQuotaFailure(a.ID, model, credentialScope)
			first.ObservedAt = now
			ApplyCredentialResult(a, first, now, CredentialResultPolicy{})
			ResetAccountGroupCredentialQuota(a, nil, nil, 1, now.Add(time.Second))

			second := reviewQuotaFailure(a.ID, model, credentialScope)
			second.ExecutionSeq = 2
			ApplyCredentialResult(a, second, now.Add(2*time.Second), CredentialResultPolicy{})

			observed := a.QuotaObservedAt
			if !credentialScope {
				observed = existingModelState(a, model).QuotaObservedAt
			}
			if !reviewQuotaExceeded(a, model, credentialScope) || !observed.IsZero() {
				t.Fatalf("new quota window: exceeded=%v QuotaObservedAt=%v, want an unknown observation time", reviewQuotaExceeded(a, model, credentialScope), observed)
			}
		})
	}
}

func TestAccountGroupSupersededFullResetStillFencesPeers(t *testing.T) {
	const model, unseenModel = "claude-review-superseded-reset", "claude-review-superseded-reset-unseen"
	now := time.Now()
	a, b := reviewQuotaPair(now.Add(-time.Hour))
	c, _ := reviewQuotaPair(now)
	c.Metadata = a.Clone().Metadata

	newer := reviewQuotaFailure(b.ID, model, true)
	newer.ExecutionSeq = 3
	ApplyCredentialResult(b, newer, now, CredentialResultPolicy{})
	offline := reviewQuotaFailure(c.ID, unseenModel, false)
	offline.ExecutionSeq = 1
	ApplyCredentialResult(c, offline, now, CredentialResultPolicy{})

	resetAt := now.Add(time.Second)
	_, changed := ResetAccountGroupCredentialQuota(a, []*Auth{b}, nil, 2, resetAt)
	if !reviewQuotaExceeded(b, model, true) {
		t.Fatalf("delayed reset cleared a newer credential quota: %+v", b.Quota)
	}
	if len(changed) != 1 || changed[0] != b || b.fullQuotaResetSeq != 2 || !b.FullQuotaResetAt.Equal(resetAt) {
		t.Fatalf("full reset fence not retained on b: changed=%v seq=%d at=%v", changed, b.fullQuotaResetSeq, b.FullQuotaResetAt)
	}

	ApplyCredentialResult(b, Result{
		AuthID:            b.ID,
		Provider:          "claude",
		Model:             model,
		ExecutionSeq:      4,
		Success:           true,
		OperatorVerify:    true,
		CompletedResponse: true,
	}, now.Add(2*time.Second), CredentialResultPolicy{})
	ReconcileAccountGroupQuotaCooldowns(b, []*Auth{c}, now.Add(3*time.Second), CredentialResultPolicy{})
	if reviewQuotaExceeded(b, unseenModel, false) {
		t.Fatalf("reconcile restored a pre-reset quota: %+v", existingModelState(b, unseenModel))
	}
}

func TestAccountGroupSequenceOnlyVerificationReleasesRestoredQuota(t *testing.T) {
	const model = "claude-review-restored"
	for name, credentialScope := range map[string]bool{"credential": true, "model": false} {
		t.Run(name, func(t *testing.T) {
			now := time.Now()
			a, b := reviewQuotaPair(now.Add(-time.Hour))
			for _, login := range []*Auth{a, b} {
				failure := reviewQuotaFailure(login.ID, model, credentialScope)
				failure.ObservedAt = now
				ApplyCredentialResult(login, failure, now, CredentialResultPolicy{})
				if authQuotaRecordedSeqForScope(login, model, credentialScope, now) != 0 || !reviewQuotaExceeded(login, model, credentialScope) {
					t.Fatalf("setup: want an unsequenced restored quota on %s", login.ID)
				}
			}
			verify := func(seq uint64) Result {
				return Result{AuthID: a.ID, Provider: "claude", Model: model, ExecutionSeq: seq, Success: true, OperatorVerify: true, CompletedResponse: true}
			}

			sdkA, sdkB := a.Clone(), b.Clone()
			ApplyCredentialResultToAccountGroup(sdkA, []*Auth{sdkB}, verify(5), now.Add(time.Second), CredentialResultPolicy{})
			if reviewQuotaExceeded(sdkA, model, credentialScope) || reviewQuotaExceeded(sdkB, model, credentialScope) {
				t.Fatalf("SDK verification left a restored quota copy: a=%v b=%v", reviewQuotaExceeded(sdkA, model, credentialScope), reviewQuotaExceeded(sdkB, model, credentialScope))
			}

			ctx := context.Background()
			manager := NewManager(nil, &RoundRobinSelector{}, nil)
			for _, login := range []*Auth{a, b} {
				if _, err := manager.Register(WithSkipPersist(ctx), login.Clone()); err != nil {
					t.Fatalf("Register: %v", err)
				}
			}
			manager.MarkResult(ctx, verify(manager.NextExecutionSeq()))
			if got := mustAccountGroupAuth(t, manager, a.ID); reviewQuotaExceeded(got, model, credentialScope) {
				t.Fatalf("manager verification did not clear the reporter")
			}
			if got := mustAccountGroupAuth(t, manager, b.ID); reviewQuotaExceeded(got, model, credentialScope) {
				t.Fatalf("manager release sweep left a restored quota copy: %+v %+v", got.Quota, existingModelState(got, model))
			}
		})
	}
}

func authQuotaRecordedSeqForScope(auth *Auth, model string, credentialScope bool, now time.Time) uint64 {
	if credentialScope {
		return authQuotaRecordedSeq(auth, now)
	}
	return modelStateQuotaRecordedSeq(existingModelState(auth, model), now)
}

func TestAccountGroupModelRecoveryFenceIgnoresModelCase(t *testing.T) {
	const resetModel, lateModel = "CLAUDE-REVIEW-CASE", "claude-review-case"
	verifyResult := func(authID string, seq uint64) Result {
		return Result{AuthID: authID, Provider: "claude", Model: resetModel, ExecutionSeq: seq, Success: true, OperatorVerify: true, CompletedResponse: true}
	}
	lateFailure := func(authID string, seq uint64) Result {
		failure := reviewQuotaFailure(authID, lateModel, false)
		failure.ExecutionSeq = seq
		failure.Error = &Error{HTTPStatus: http.StatusTooManyRequests, Message: "model quota limit"}
		return failure
	}

	now := time.Now()
	a, b := reviewQuotaPair(now.Add(-time.Hour))
	ApplyCredentialResult(a, reviewQuotaFailure(a.ID, resetModel, false), now, CredentialResultPolicy{})
	ApplyCredentialResult(a, verifyResult(a.ID, 2), now.Add(time.Second), CredentialResultPolicy{})
	if state := existingModelState(a, resetModel); state == nil || state.quotaResetSeq != 2 {
		t.Fatalf("setup: want a named reset fence at sequence 2 on a: %+v", state)
	}

	ctx := context.Background()
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	for _, login := range []*Auth{a, b} {
		if _, err := manager.Register(WithSkipPersist(ctx), login.Clone()); err != nil {
			t.Fatalf("Register: %v", err)
		}
	}
	// Register drops runtime sequences, so the reset fence is restored onto the live login.
	manager.mu.Lock()
	manager.auths[a.ID] = a.Clone()
	manager.mu.Unlock()
	manager.NextExecutionSeq()
	manager.NextExecutionSeq()
	manager.MarkResult(ctx, lateFailure(b.ID, 1))
	if got := mustAccountGroupAuth(t, manager, b.ID); reviewQuotaExceeded(got, lateModel, false) {
		t.Fatalf("manager path cooled b with a pre-reset 429 reported under another model case: %+v", existingModelState(got, lateModel))
	}

	ApplyCredentialResultToAccountGroup(b, []*Auth{a}, lateFailure(b.ID, 1), now.Add(2*time.Second), CredentialResultPolicy{})
	if reviewQuotaExceeded(b, lateModel, false) {
		t.Fatalf("SDK path cooled b with a pre-reset 429 reported under another model case: %+v", existingModelState(b, lateModel))
	}
}

func TestAccountGroupRetainedModelQuotaReleaseIgnoresModelCase(t *testing.T) {
	const quotaModel, releaseModel = "CLAUDE-REVIEW-RETAINED", "claude-review-retained"
	ctx := context.Background()
	now := time.Now()
	a, b := reviewQuotaPair(now.Add(-time.Hour))
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	for _, login := range []*Auth{a, b} {
		if _, err := manager.Register(WithSkipPersist(ctx), login); err != nil {
			t.Fatalf("Register: %v", err)
		}
	}
	failure := reviewQuotaFailure(a.ID, quotaModel, false)
	failure.ExecutionSeq = manager.NextExecutionSeq()
	failure.Error = &Error{HTTPStatus: http.StatusTooManyRequests, Message: "model quota limit"}
	manager.MarkResult(ctx, failure)

	releaseSeq := manager.NextExecutionSeq()
	group := accountGroupKey(a)
	manager.mu.Lock()
	defer manager.mu.Unlock()
	manager.releaseAccountGroupQuotaLocked(group, releaseModel, false, releaseSeq, releaseSeq, time.Time{}, time.Time{}, now)
	for _, model := range []string{quotaModel, releaseModel} {
		if _, _, _, _, _, ok := manager.accountGroupQuotaForCopyLocked(group, model, false, 0, time.Time{}, now); ok {
			t.Fatalf("retained group quota for %q survived a release reported under another model case", model)
		}
	}
}

func TestAccountGroupTimestampOnlyVerificationReleasesSequenceOnlyQuota(t *testing.T) {
	const model = "claude-review-sequence-quota"
	for name, credentialScope := range map[string]bool{"credential": true, "model": false} {
		t.Run(name, func(t *testing.T) {
			now := time.Now()
			a, b := reviewQuotaPair(now.Add(-time.Hour))
			failure := reviewQuotaFailure(a.ID, model, credentialScope)
			failure.ExecutionSeq = 1
			ApplyCredentialResultToAccountGroup(a, []*Auth{b}, failure, now, CredentialResultPolicy{})
			if !reviewQuotaExceeded(a, model, credentialScope) || !reviewQuotaExceeded(b, model, credentialScope) {
				t.Fatalf("setup: want the sequence-only quota on both logins")
			}

			verifiedAt := now.Add(time.Second)
			ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
				AuthID: a.ID, Provider: "claude", Model: model, StartedAt: verifiedAt, ObservedAt: verifiedAt,
				Success: true, OperatorVerify: true, CompletedResponse: true,
			}, verifiedAt, CredentialResultPolicy{})
			if reviewQuotaExceeded(a, model, credentialScope) || reviewQuotaExceeded(b, model, credentialScope) {
				t.Fatalf("timestamp-only verification left the sequence-only quota: a=%v b=%v", reviewQuotaExceeded(a, model, credentialScope), reviewQuotaExceeded(b, model, credentialScope))
			}
		})
	}
}

func TestAccountGroupTimestampOnlyVerificationIgnoresEarlierResetSequence(t *testing.T) {
	const model = "claude-review-reset-sequence"
	for name, credentialScope := range map[string]bool{"credential": true, "model": false} {
		t.Run(name, func(t *testing.T) {
			now := time.Now()
			a, b := reviewQuotaPair(now.Add(-time.Hour))
			ResetAccountGroupCredentialQuota(a, []*Auth{b}, nil, 1, now)
			failure := reviewQuotaFailure(a.ID, model, credentialScope)
			failure.ExecutionSeq = 2
			ApplyCredentialResultToAccountGroup(a, []*Auth{b}, failure, now.Add(time.Second), CredentialResultPolicy{})
			if !reviewQuotaExceeded(a, model, credentialScope) || !reviewQuotaExceeded(b, model, credentialScope) {
				t.Fatalf("setup: want the post-reset quota on both logins")
			}

			verifiedAt := now.Add(2 * time.Second)
			ApplyCredentialResultToAccountGroup(a, []*Auth{b}, Result{
				AuthID: a.ID, Provider: "claude", Model: model, StartedAt: verifiedAt, ObservedAt: verifiedAt,
				Success: true, OperatorVerify: true, CompletedResponse: true,
			}, verifiedAt, CredentialResultPolicy{})
			if reviewQuotaExceeded(a, model, credentialScope) || reviewQuotaExceeded(b, model, credentialScope) {
				t.Fatalf("timestamp-only verification after a reset left the quota: a=%v b=%v", reviewQuotaExceeded(a, model, credentialScope), reviewQuotaExceeded(b, model, credentialScope))
			}
		})
	}
}
