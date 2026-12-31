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
