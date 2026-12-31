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

type feedbackAuthWatermarks struct {
	cooldownRecordedSeq         uint64
	quotaRecordedSeq            uint64
	nonQuotaCooldownRecordedSeq uint64
	availabilityRecoveredSeq    uint64
	quotaResetSeq               uint64
	fullQuotaResetSeq           uint64
	cooldownExpiredSeq          uint64
	quotaObservedAt             time.Time
	quotaResetAt                time.Time
	fullQuotaResetAt            time.Time
}

type feedbackModelWatermarks struct {
	cooldownRecordedSeq         uint64
	quotaRecordedSeq            uint64
	nonQuotaCooldownRecordedSeq uint64
	credentialQuotaWrapSeq      uint64
	availabilityRecoveredSeq    uint64
	quotaResetSeq               uint64
	credentialQuotaWrapResetSeq uint64
	cooldownExpiredSeq          uint64
	quotaObservedAt             time.Time
	quotaResetAt                time.Time
	quotaResetFenceAt           time.Time
}

func feedbackAuthSeqs(a *Auth) feedbackAuthWatermarks {
	if a == nil {
		return feedbackAuthWatermarks{}
	}
	return feedbackAuthWatermarks{
		cooldownRecordedSeq:         a.cooldownRecordedSeq,
		quotaRecordedSeq:            a.quotaRecordedSeq,
		nonQuotaCooldownRecordedSeq: a.nonQuotaCooldownRecordedSeq,
		availabilityRecoveredSeq:    a.availabilityRecoveredSeq,
		quotaResetSeq:               a.quotaResetSeq,
		fullQuotaResetSeq:           a.fullQuotaResetSeq,
		cooldownExpiredSeq:          a.cooldownExpiredSeq,
		quotaObservedAt:             a.QuotaObservedAt.UTC(),
		quotaResetAt:                a.QuotaResetAt.UTC(),
		fullQuotaResetAt:            a.FullQuotaResetAt.UTC(),
	}
}

func feedbackSingleModelSeqs(s *ModelState) feedbackModelWatermarks {
	if s == nil {
		return feedbackModelWatermarks{}
	}
	return feedbackModelWatermarks{
		cooldownRecordedSeq:         s.cooldownRecordedSeq,
		quotaRecordedSeq:            s.quotaRecordedSeq,
		nonQuotaCooldownRecordedSeq: s.nonQuotaCooldownRecordedSeq,
		credentialQuotaWrapSeq:      s.credentialQuotaWrapSeq,
		availabilityRecoveredSeq:    s.availabilityRecoveredSeq,
		quotaResetSeq:               s.quotaResetSeq,
		credentialQuotaWrapResetSeq: s.credentialQuotaWrapResetSeq,
		cooldownExpiredSeq:          s.cooldownExpiredSeq,
		quotaObservedAt:             s.QuotaObservedAt.UTC(),
		quotaResetAt:                s.QuotaResetAt.UTC(),
		quotaResetFenceAt:           s.QuotaResetFenceAt.UTC(),
	}
}

func feedbackModelSeqs(s *ModelState) (outer, shadow feedbackModelWatermarks) {
	if s == nil {
		return feedbackModelWatermarks{}, feedbackModelWatermarks{}
	}
	return feedbackSingleModelSeqs(s), feedbackSingleModelSeqs(s.credentialQuotaShadow)
}

// FeedbackStale checks execution ordering against the authoritative credential and
// selected model. Projecting hosts may pass stored cooldown records in place of
// a restored account retry layer. A missing wire timestamp denotes a legacy report.
func (p CredentialResultPolicy) FeedbackStale(a *Auth, r Result, records []CooldownStateRecord) bool {
	if a == nil || r.ObservedAt.IsZero() {
		return false
	}
	r.Provider = a.Provider
	r.CredentialScope = p.CredentialScopedFailure(a.Provider, r.Error, r.CredentialScope)
	if normalizeAccountGroupQuotaScope(a, canonicalModelKey(r.Model), r) {
		r.CredentialScope = true
	}
	at := r.ObservedAt
	if !at.After(a.Quota.ObservedAt) && p.IsDevinQuotaFailure(r) {
		return true
	}
	authQuotaObserved := a.QuotaObservedAt
	authQuotaReset := laterTime(a.QuotaResetAt, a.FullQuotaResetAt)
	var recordModelQuotaObserved time.Time
	var recordModelQuotaReset time.Time
	for _, record := range records {
		if record.Model == "" {
			authQuotaObserved = laterTime(authQuotaObserved, record.QuotaObservedAt)
			authQuotaReset = laterTime(authQuotaReset, laterTime(record.QuotaResetAt, record.FullQuotaResetAt))
		} else if r.Model != "" && sameCanonicalModelKey(record.Model, r.Model) {
			recordModelQuotaObserved = laterTime(recordModelQuotaObserved, record.QuotaObservedAt)
			recordModelQuotaReset = laterTime(recordModelQuotaReset, laterTime(record.QuotaResetAt, record.QuotaResetFenceAt))
			if record.IndependentState != nil {
				recordModelQuotaObserved = laterTime(recordModelQuotaObserved, record.IndependentState.QuotaObservedAt)
				recordModelQuotaReset = laterTime(recordModelQuotaReset, laterTime(record.IndependentState.QuotaResetAt, record.IndependentState.QuotaResetFenceAt))
			}
		}
	}
	quotaOrSuccess := r.Success || p.QuotaFailure(r)
	if quotaOrSuccess && (!at.After(authQuotaReset) || (!r.StartedAt.IsZero() && !r.StartedAt.After(authQuotaReset))) {
		return true
	}
	state := existingModelState(a, r.Model)
	modelQuotaObserved := recordModelQuotaObserved
	modelResetAt := recordModelQuotaReset
	if state != nil {
		modelResetAt = laterTime(modelResetAt, laterTime(state.QuotaResetAt, state.QuotaResetFenceAt))
		modelQuotaObserved = laterTime(modelQuotaObserved, state.QuotaObservedAt)
		if shadow := state.credentialQuotaShadow; shadow != nil {
			modelResetAt = laterTime(modelResetAt, laterTime(shadow.QuotaResetAt, shadow.QuotaResetFenceAt))
			modelQuotaObserved = laterTime(modelQuotaObserved, shadow.QuotaObservedAt)
		}
	}
	if r.CredentialScope {
		if quotaOrSuccess && !modelResetAt.IsZero() && (!at.After(modelResetAt) || (!r.StartedAt.IsZero() && !r.StartedAt.After(modelResetAt))) {
			return true
		}
		return !at.After(a.CredentialObservedAt) || (quotaOrSuccess && !at.After(authQuotaObserved))
	}
	if r.Success && (!at.After(a.CredentialObservedAt) || !at.After(authQuotaObserved)) {
		return true
	}
	if state != nil {
		if !at.After(state.LastObservedAt) ||
			(quotaOrSuccess && (!at.After(modelQuotaObserved) || !at.After(modelResetAt) || (!r.StartedAt.IsZero() && !r.StartedAt.After(modelResetAt)))) {
			return true
		}
	} else if quotaOrSuccess && (!at.After(modelQuotaObserved) || !at.After(modelResetAt) || (!r.StartedAt.IsZero() && !r.StartedAt.After(modelResetAt))) {
		return true
	}
	if !r.Success || r.StartedAt.IsZero() {
		return false
	}
	if ((a.Quota.Reason == "credential_quota" && a.Quota.NextRecoverAt.After(at)) || (AccountGroupKey(a) != "" && hasActiveAuthQuotaCooldown(a, at))) && !r.StartedAt.After(laterTime(a.CredentialObservedAt, authQuotaObserved)) {
		return true
	}
	if !r.StartedAt.After(a.CredentialObservedAt) {
		if a.credentialRetryAfter.After(at) {
			return true
		}
		for _, record := range records {
			if record.Model == "" && record.CredentialRetryAfter.After(at) {
				return true
			}
		}
	}
	if state != nil && state.Unavailable && state.NextRetryAfter.After(at) {
		if !r.StartedAt.After(state.LastObservedAt) {
			return true
		}
		if modelStateHasActiveModelQuota(state, at) && !r.StartedAt.After(modelQuotaObserved) {
			return true
		}
	}
	return false
}

// ApplyCredentialFeedback applies the same transition as the standalone
// conductor and reports storage-independent decisions to the caller. ObservedAt
// may be zero for legacy reports. now is the original execution time if known.
func ApplyCredentialFeedback(a *Auth, r Result, now time.Time, p CredentialResultPolicy) CredentialFeedback {
	var out CredentialFeedback
	if a == nil || now.IsZero() || p.FeedbackStale(a, r, nil) {
		return out
	}
	if !r.Success && !isForceCooldownError(r.Error) && IsRequestScopedFeedback(r.Error) {
		return out
	}
	before := feedbackState(a.Status, a.Unavailable, a.NextRetryAfter, a.Quota)
	wasDisabled := a.Disabled
	state := existingModelState(a, r.Model)
	modelBefore := feedbackModel(state)
	authWatermarksBefore := feedbackAuthSeqs(a)
	modelWatermarksBefore, shadowWatermarksBefore := feedbackModelSeqs(state)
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
			if AccountGroupKey(a) != "" {
				promoteLegacyAuthQuotaBeforeModelState(a, now)
			}
			state = ensureModelState(a, r.Model)
			if !state.Unavailable {
				state.LastError, state.StatusMessage, state.UpdatedAt = cloneError(r.Error), r.Error.Message, now
			}
			state.LastObservedAt = laterTime(observed, r.ObservedAt)
			out.ObservationAdvanced = state.LastObservedAt.After(observed)
		}
		return out
	}

	effect := applyCredentialResult(context.Background(), a, r, r.Model, now, nil, p, rejectsAccessToken(r), func() uint64 { return standaloneObservationSeq(r) })
	if effect.stale {
		return CredentialFeedback{}
	}
	out.CredentialScope = effect.credentialScope
	out.RecheckRefresh = effect.recheckRefresh
	state = existingModelState(a, r.Model)
	authWatermarksAfter := feedbackAuthSeqs(a)
	modelWatermarksAfter, shadowWatermarksAfter := feedbackModelSeqs(state)
	watermarksAdvanced := authWatermarksAfter != authWatermarksBefore ||
		modelWatermarksAfter != modelWatermarksBefore ||
		shadowWatermarksAfter != shadowWatermarksBefore
	seqFenceAdvanced := authWatermarksAfter.quotaResetSeq > authWatermarksBefore.quotaResetSeq ||
		authWatermarksAfter.fullQuotaResetSeq > authWatermarksBefore.fullQuotaResetSeq ||
		authWatermarksAfter.availabilityRecoveredSeq > authWatermarksBefore.availabilityRecoveredSeq ||
		authWatermarksAfter.cooldownExpiredSeq > authWatermarksBefore.cooldownExpiredSeq ||
		modelWatermarksAfter.quotaResetSeq > modelWatermarksBefore.quotaResetSeq ||
		modelWatermarksAfter.credentialQuotaWrapResetSeq > modelWatermarksBefore.credentialQuotaWrapResetSeq ||
		modelWatermarksAfter.availabilityRecoveredSeq > modelWatermarksBefore.availabilityRecoveredSeq ||
		modelWatermarksAfter.cooldownExpiredSeq > modelWatermarksBefore.cooldownExpiredSeq ||
		shadowWatermarksAfter.quotaResetSeq > shadowWatermarksBefore.quotaResetSeq ||
		shadowWatermarksAfter.credentialQuotaWrapResetSeq > shadowWatermarksBefore.credentialQuotaWrapResetSeq ||
		shadowWatermarksAfter.availabilityRecoveredSeq > shadowWatermarksBefore.availabilityRecoveredSeq ||
		shadowWatermarksAfter.cooldownExpiredSeq > shadowWatermarksBefore.cooldownExpiredSeq ||
		!authWatermarksAfter.quotaResetAt.Equal(authWatermarksBefore.quotaResetAt) ||
		!authWatermarksAfter.fullQuotaResetAt.Equal(authWatermarksBefore.fullQuotaResetAt)
	out.SchedulingChanged = before != feedbackState(a.Status, a.Unavailable, a.NextRetryAfter, a.Quota) || wasDisabled != a.Disabled ||
		modelBefore != feedbackModel(state) || !equalFeedbackCooldowns(layers, CredentialCooldowns(a, now, p.DisableCooling))
	out.ObservationAdvanced = a.CredentialObservedAt.After(accountObserved) || (state != nil && state.LastObservedAt.After(observed)) || watermarksAdvanced
	clearedReset := state != nil && !reset.Equal(state.QuotaResetAt)
	if clearedReset {
		out.ObservationAdvanced = true
	}
	switch {
	case r.Success:
		out.SchedulingChanged = out.SchedulingChanged && (clearableSuccess || effect.releasedCredentialQuota || r.Model == "")
		out.RequiresAuthority = out.SchedulingChanged || clearedReset || seqFenceAdvanced
		// A shared success must supersede local-only failures even on legacy reports without a wire observation time.
		out.ObservationAdvanced = out.ObservationAdvanced || (!effect.retainedCooldown && state != nil && state.UpdatedAt.Equal(now))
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
