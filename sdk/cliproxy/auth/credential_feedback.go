package auth

import (
	"context"
	"time"
)

// CredentialFeedback describes the effect of applying one execution to an
// owned credential. A host can evaluate on a projection and repeat on the
// authoritative row before committing.
type CredentialFeedback struct {
	CredentialScope     bool
	SchedulingChanged   bool
	ObservationAdvanced bool
	RequiresAuthority   bool
	RecheckRefresh      bool
}

type feedbackAvailability struct {
	status      Status
	unavailable bool
	retry       time.Time
	exceeded    bool
	reason      string
	recover     time.Time
	backoff     int
}

func feedbackState(s Status, unavailable bool, retry time.Time, q QuotaState) feedbackAvailability {
	if s == "" {
		s = StatusActive
	}
	return feedbackAvailability{s, unavailable, retry.UTC(), q.Exceeded, q.Reason, q.NextRecoverAt.UTC(), q.BackoffLevel}
}

func feedbackModel(s *ModelState) feedbackAvailability {
	if s == nil {
		return feedbackAvailability{status: StatusActive}
	}
	return feedbackState(s.Status, s.Unavailable, s.NextRetryAfter, s.Quota)
}

// ApplyCredentialFeedback applies the same transition as the standalone
// conductor and reports storage-independent decisions to the caller. ObservedAt
// may be zero for legacy reports. now is the original execution time if known.
func ApplyCredentialFeedback(a *Auth, r Result, now time.Time, p CredentialResultPolicy) CredentialFeedback {
	var out CredentialFeedback
	if a == nil || now.IsZero() {
		return out
	}
	if !r.Success && !isForceCooldownError(r.Error) && IsRequestScopedFeedback(r.Error) {
		return out
	}
	before := feedbackState(a.Status, a.Unavailable, a.NextRetryAfter, a.Quota)
	wasDisabled := a.Disabled
	state := existingModelState(a, r.Model)
	modelBefore := feedbackModel(state)
	hadAccountRetry := a.credentialRetryAfter.After(now)
	clearableSuccess := modelBefore.status == StatusError || modelBefore.unavailable || modelBefore.exceeded || !modelBefore.retry.IsZero() ||
		hadAccountRetry || (a.Status == StatusError && !hasLiveModelFailure(a, now))
	accountObserved := a.CredentialObservedAt
	var observed, reset time.Time
	if state != nil {
		observed, reset = state.LastObservedAt, state.QuotaResetAt
	}
	layers := CredentialCooldowns(a, now, p.DisableCooling)
	if !r.Success && shouldSkipCredentialCooldown(r.Error) {
		if r.Model != "" {
			state = ensureModelState(a, r.Model)
			if !state.Unavailable {
				state.LastError, state.StatusMessage, state.UpdatedAt = cloneError(r.Error), r.Error.Message, now
			}
			state.LastObservedAt = laterTime(observed, r.ObservedAt)
			out.ObservationAdvanced = state.LastObservedAt.After(observed)
		}
		return out
	}

	effect := applyCredentialResult(context.Background(), a, r, r.Model, now, nil, p, rejectsAccessToken(r), func() uint64 { return 0 })
	out.CredentialScope = effect.credentialScope
	out.RecheckRefresh = effect.scheduleUnauthorizedRefresh || effect.terminalAntigravityGrant || wasDisabled != a.Disabled
	if _, due := DevinQuotaRevalidateAt(a, now); due {
		out.RecheckRefresh = true
	}
	state = existingModelState(a, r.Model)
	out.SchedulingChanged = before != feedbackState(a.Status, a.Unavailable, a.NextRetryAfter, a.Quota) || wasDisabled != a.Disabled ||
		modelBefore != feedbackModel(state) || !equalFeedbackCooldowns(layers, CredentialCooldowns(a, now, p.DisableCooling))
	out.ObservationAdvanced = a.CredentialObservedAt.After(accountObserved) || (state != nil && state.LastObservedAt.After(observed))
	clearedReset := state != nil && !reset.Equal(state.QuotaResetAt)
	if clearedReset {
		out.ObservationAdvanced = true
	}
	switch {
	case r.Success:
		out.SchedulingChanged = out.SchedulingChanged && (clearableSuccess || effect.releasedCredentialQuota || r.Model == "")
		out.RequiresAuthority = out.SchedulingChanged || clearedReset
		// A shared success must supersede local-only failures even on legacy
		// reports without a wire observation time.
		out.ObservationAdvanced = out.ObservationAdvanced || (state != nil && state.UpdatedAt.Equal(now))
	case out.CredentialScope || isForceCooldownError(r.Error) || statusCodeFromResult(r.Error) == 401 || out.RecheckRefresh:
		out.RequiresAuthority = true
	case p.QuotaFailure(r) || isTransientRateLimitResultError(r.Error):
		out.RequiresAuthority = out.SchedulingChanged || (!p.DisableCooling && out.ObservationAdvanced)
	}
	return out
}

// Records are owned projections. Ignore relative countdown prose on a 429,
// retaining changes to its code, reset window and independent cooldowns.
func equalFeedbackCooldowns(a, b []CooldownStateRecord) bool {
	for _, records := range [][]CooldownStateRecord{a, b} {
		for i := range records {
			r := &records[i]
			if r.Quota.Exceeded && isQuotaCooldownResultError(r.LastError) {
				r.LastError.Message = ""
				delete(r.LastError.Metadata, antigravityCreditsRetryHintKey)
			}
			if s := r.IndependentState; s != nil && s.Quota.Exceeded && isQuotaCooldownResultError(s.LastError) {
				if s.StatusMessage == s.LastError.Message {
					s.StatusMessage = ""
				}
				s.LastError.Message = ""
				delete(s.LastError.Metadata, antigravityCreditsRetryHintKey)
			}
		}
	}
	return EqualCredentialCooldowns(a, b)
}

func hasLiveModelFailure(a *Auth, now time.Time) bool {
	for _, state := range a.ModelStates {
		if state != nil && state.Status == StatusError && state.NextRetryAfter.After(now) {
			return true
		}
	}
	return false
}

// Older snapshots keep expired diagnostics on models. Clear the mirrored
// account summary once no independent error or account retry remains live.
func recoveredModelSummary(a *Auth, now time.Time) bool {
	if a.Unavailable || hasLiveModelFailure(a, now) {
		return false
	}
	if a.LastError == nil {
		return true
	}
	for _, state := range a.ModelStates {
		if state != nil && cooldownErrorEqual(a.LastError, state.LastError) {
			return true
		}
	}
	return false
}
