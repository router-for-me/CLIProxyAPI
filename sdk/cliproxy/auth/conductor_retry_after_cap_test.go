package auth

import (
	"context"
	"net/http"
	"testing"
	"time"
)

// A weekly usage limit can report a reset days away. If upstream lifts the limit
// early, the credential must be retried within maxUpstreamRetryAfter, not days later.
func TestMarkResultCapsLongUpstreamRetryAfter(t *testing.T) {
	for _, credentialScope := range []bool{false, true} {
		m := NewManager(nil, nil, nil)
		auth := &Auth{ID: "codex-cap", Provider: "codex", Status: StatusActive}
		m.Register(context.Background(), auth)

		hint := 79 * time.Hour
		m.MarkResult(context.Background(), Result{
			AuthID:          auth.ID,
			Provider:        "codex",
			Model:           "gpt-6.3-astra",
			RetryAfter:      &hint,
			CredentialScope: credentialScope,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage_limit_reached"},
		})

		updated, _ := m.GetByID(auth.ID)
		limit := time.Now().Add(maxUpstreamRetryAfter + time.Minute)
		state := updated.ModelStates["gpt-6.3-astra"]
		if state == nil || !state.NextRetryAfter.After(time.Now()) {
			t.Fatalf("credentialScope=%v: expected an active model cooldown, got %+v", credentialScope, state)
		}
		for name, at := range map[string]time.Time{
			"model NextRetryAfter": state.NextRetryAfter,
			"model NextRecoverAt":  state.Quota.NextRecoverAt,
			"auth NextRetryAfter":  updated.NextRetryAfter,
			"auth NextRecoverAt":   updated.Quota.NextRecoverAt,
		} {
			if at.After(limit) {
				t.Fatalf("credentialScope=%v: %s = %v, want at most %v from now", credentialScope, name, time.Until(at).Round(time.Minute), maxUpstreamRetryAfter)
			}
		}
	}
}
