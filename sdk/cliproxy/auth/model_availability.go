package auth

import "time"

// ModelAvailabilitySummary combines per-model cooldowns. Credential-wide
// overrides (leases, explicit suspensions and force cooldowns) are applied by
// the host separately. The zero value represents an empty set of models.
type ModelAvailabilitySummary struct {
	HasState       bool
	Unavailable    bool
	NextRetryAfter time.Time
	Quota          QuotaState
}

// Observe counts one model and clears its expired retry, if any.
func (s *ModelAvailabilitySummary) Observe(state *ModelState, now time.Time) {
	if state == nil {
		return
	}
	if !s.HasState {
		s.HasState = true
		s.Unavailable = true
	}
	if state.Status != StatusDisabled {
		switch {
		case state.Unavailable && state.NextRetryAfter.After(now):
			if s.Unavailable && (s.NextRetryAfter.IsZero() || state.NextRetryAfter.Before(s.NextRetryAfter)) {
				s.NextRetryAfter = state.NextRetryAfter
			}
		default:
			if state.Unavailable && !state.NextRetryAfter.IsZero() {
				promoteExpiredModelCooldownWatermarks(state, now)
				state.Unavailable = false
				state.NextRetryAfter = time.Time{}
			}
			s.Unavailable = false
			s.NextRetryAfter = time.Time{}
		}
	}
	s.ObserveQuota(state.Quota)
}

// ObserveQuota updates only the model-level quota view, preserving the earliest
// recovery and highest backoff without changing retry state.
func (s *ModelAvailabilitySummary) ObserveQuota(q QuotaState) {
	if !q.Exceeded {
		return
	}
	s.Quota.Exceeded = true
	s.Quota.Reason = "quota"
	if s.Quota.NextRecoverAt.IsZero() || (!q.NextRecoverAt.IsZero() && q.NextRecoverAt.Before(s.Quota.NextRecoverAt)) {
		s.Quota.NextRecoverAt = q.NextRecoverAt
	}
	s.Quota.BackoffLevel = max(s.Quota.BackoffLevel, q.BackoffLevel)
}
