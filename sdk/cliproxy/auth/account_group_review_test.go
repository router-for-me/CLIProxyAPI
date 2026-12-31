package auth

import (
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
