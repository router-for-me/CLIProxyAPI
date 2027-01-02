package auth

import (
	"slices"
	"strings"
	"time"
)

// ModelFailureObservation retains the independent execution beneath a model
// quota. In particular a later, longer forced 429 must not extend a forced 403.
type ModelFailureObservation struct {
	At         time.Time  `json:"at"`
	ForceUntil time.Time  `json:"force_until,omitzero"`
	Error      *Error     `json:"error,omitempty"`
	Challenge  QuotaState `json:"challenge,omitzero"`
}

func (f *ModelFailureObservation) clone() *ModelFailureObservation {
	if f == nil {
		return nil
	}
	c := *f
	c.Error = cloneError(f.Error)
	c.Challenge = f.Challenge.Clone()
	return &c
}

func laterTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

func newestFailure(a, b *ModelFailureObservation) *ModelFailureObservation {
	if a == nil || (b != nil && b.At.After(a.At)) {
		return b
	}
	return a
}

func (s *ModelState) recordNonQuotaFailure(at time.Time, force bool, deadline time.Time) {
	f := &ModelFailureObservation{At: at, Error: cloneError(s.LastError)}
	if s.NonQuota != nil {
		f.ForceUntil = s.NonQuota.ForceUntil
	} else if !s.forceCooldownUntil.Equal(s.quotaForceCooldownUntil) {
		f.ForceUntil = s.forceCooldownUntil
	}
	if force {
		f.ForceUntil = laterTime(f.ForceUntil, deadline)
	}
	if s.Quota.Reason == "cloudflare challenge" {
		f.Challenge = cooldownFieldsOf(s.Quota)
	}
	s.NonQuota = f
}

func releaseModelWrap(s *ModelState, now time.Time) {
	executed, observed, reset := s.UpdatedAt, s.LastObservedAt, s.QuotaResetAt
	prevWatermarks := &ModelState{
		availabilityRecoveredSeq:    s.availabilityRecoveredSeq,
		quotaResetSeq:               s.quotaResetSeq,
		credentialQuotaWrapResetSeq: s.credentialQuotaWrapResetSeq,
		cooldownExpiredSeq:          s.cooldownExpiredSeq,
		QuotaResetFenceAt:           s.QuotaResetFenceAt,
	}
	wrapQuotaSeq := s.credentialQuotaWrapSeq
	if wrapQuotaSeq == 0 {
		if s.quotaRecordedSeq > 0 {
			wrapQuotaSeq = s.quotaRecordedSeq
		} else if s.nonQuotaCooldownRecordedSeq == 0 &&
			(s.credentialQuotaShadow == nil || (s.credentialQuotaShadow.nonQuotaCooldownRecordedSeq == 0 && s.credentialQuotaShadow.cooldownRecordedSeq == 0)) {
			wrapQuotaSeq = s.cooldownRecordedSeq
		}
	}
	if shadow := s.credentialQuotaShadow; isModelStateActiveCooldown(shadow, now) {
		*s = *shadow.cloneShallow()
	} else {
		if shadow != nil {
			shadowCopy := shadow.cloneShallow()
			promoteExpiredModelCooldownWatermarks(shadowCopy, now)
			preserveModelStateRecoveryWatermarks(prevWatermarks, shadowCopy)
			if shadow.nonQuotaCooldownRecordedSeq > prevWatermarks.cooldownExpiredSeq {
				prevWatermarks.cooldownExpiredSeq = shadow.nonQuotaCooldownRecordedSeq
			}
		}
		if s.nonQuotaCooldownRecordedSeq > prevWatermarks.cooldownExpiredSeq {
			prevWatermarks.cooldownExpiredSeq = s.nonQuotaCooldownRecordedSeq
		}
		resetModelState(s, executed)
		if wrapQuotaSeq > prevWatermarks.credentialQuotaWrapResetSeq {
			prevWatermarks.credentialQuotaWrapResetSeq = wrapQuotaSeq
		}
	}
	preserveModelStateRecoveryWatermarks(s, prevWatermarks)
	s.UpdatedAt, s.LastObservedAt, s.QuotaResetAt = executed, observed, reset
}

// stripModelQuota removes only quota-owned fields. Old public projections
// may carry a model error without a provenance record.
func stripModelQuota(s *ModelState, now time.Time) bool {
	if s == nil || s.Quota.Reason == "cloudflare challenge" ||
		(!s.Quota.Exceeded && s.Quota.NextRecoverAt.IsZero() && s.Quota.Reason != "quota") {
		return false
	}
	seedModelForceCooldownDeadline(s)
	// An indefinitely disabled state has no deadline of its own, so its NextRetryAfter belongs to the quota being stripped.
	keepIndefiniteDisabled := s.Status == StatusDisabled && isIndefiniteDisabledModelFailure(s, s.LastError, s.StatusMessage, s.Unavailable)
	nonQuota := s.nonQuotaCooldownUntil
	if !keepIndefiniteDisabled && s.NonQuota == nil && nonQuota.IsZero() && s.LastError != nil && !isQuotaCooldownResultError(s.LastError) {
		nonQuota = s.NextRetryAfter
	}
	force := s.forceCooldownUntil
	if force.Equal(s.quotaForceCooldownUntil) {
		force = time.Time{}
	}
	if f := s.NonQuota; f != nil {
		force = f.ForceUntil
		if nonQuota.After(now) {
			s.LastError = cloneError(f.Error)
			s.StatusMessage = cooldownReason("", f.Challenge, f.Error)
		}
	}
	s.forceCooldownUntil, s.quotaForceCooldownUntil = force, time.Time{}
	applyCooldownFields(&s.Quota, QuotaState{})
	if f := s.NonQuota; f != nil && f.Challenge.NextRecoverAt.After(now) {
		applyCooldownFields(&s.Quota, f.Challenge)
	}
	if isQuotaCooldownResultError(s.LastError) {
		s.LastError, s.StatusMessage = nil, ""
	}
	s.NextRetryAfter = laterTime(nonQuota, force)
	if s.Status == StatusDisabled {
		if !s.NextRetryAfter.After(now) {
			if keepIndefiniteDisabled {
				s.NextRetryAfter = time.Time{}
				s.nonQuotaCooldownUntil = time.Time{}
			} else {
				if s.nonQuotaCooldownRecordedSeq > s.cooldownExpiredSeq {
					s.cooldownExpiredSeq = s.nonQuotaCooldownRecordedSeq
				}
				prevAccountEventAt := s.AccountEventAt
				resetModelState(s, s.UpdatedAt)
				s.Status = StatusDisabled
				s.AccountEventAt = prevAccountEventAt
			}
		}
		return true
	}
	if s.NextRetryAfter.After(now) {
		s.Status, s.Unavailable = StatusError, true
	} else if s.LastError == nil || !s.Unavailable || !s.NextRetryAfter.IsZero() {
		resetModelState(s, s.UpdatedAt)
	} else {
		s.NextRetryAfter = time.Time{}
	}
	return true
}

// CredentialQuotaReset reports exactly which quota layers were removed.
type CredentialQuotaReset struct {
	Account bool
	Models  []string
}

// ResetCredentialQuota clears quota on the resolved model keys. An empty list
// also releases the account quota. Independent cooldowns keep their deadlines.
func ResetCredentialQuota(a *Auth, models []string, now time.Time) CredentialQuotaReset {
	var reset CredentialQuotaReset
	if a == nil || now.IsZero() {
		return reset
	}
	if len(models) > 0 {
		var resolved []string
		for _, model := range models {
			keys := resolveAuthModelKeys(a, model, a.ModelStates, identityModelState)
			resolved = append(resolved, keys.ResetKeys()...)
		}
		models = resolved
	}
	all := len(models) == 0
	wrapped := a.Quota.Reason == "credential_quota"
	if wrapped && (all || !a.Quota.NextRecoverAt.After(now)) {
		reset.Account = ReleaseCredentialQuota(a, now) && all
		wrapped = false
	}
	for key, state := range a.ModelStates {
		if state == nil || (!all && !slices.Contains(models, key)) {
			continue
		}
		s := state
		if wrapped && (state.credentialQuotaPropagated || state.Quota.Reason == "credential_quota") {
			s = state.credentialQuotaShadow
		}
		if !stripModelQuota(s, now) {
			continue
		}
		state.QuotaResetAt = now
		state.QuotaResetFenceAt = laterTime(state.QuotaResetFenceAt, now)
		if s != state {
			state.NextRetryAfter = a.Quota.NextRecoverAt
			if isModelStateActiveCooldown(s, now) {
				state.NextRetryAfter = laterTime(state.NextRetryAfter, s.NextRetryAfter)
			} else {
				state.credentialQuotaShadow = nil
			}
		}
		reset.Models = append(reset.Models, key)
	}
	if !wrapped && all && len(a.ModelStates) == 0 && a.Quota.Reason != "cloudflare challenge" && (a.Quota.Exceeded || !a.Quota.NextRecoverAt.IsZero()) {
		reset.Account = true
		if a.forceCooldownUntil.Equal(a.quotaForceCooldownUntil) {
			a.forceCooldownUntil = time.Time{}
		}
		a.quotaForceCooldownUntil = time.Time{}
		applyCooldownFields(&a.Quota, QuotaState{})
	}
	if !reset.Account && len(reset.Models) == 0 {
		return reset
	}
	if all {
		a.QuotaResetAt = now
		a.FullQuotaResetAt = laterTime(a.FullQuotaResetAt, now)
	}
	if !wrapped {
		applyCooldownFields(&a.Quota, QuotaState{})
		updateAggregatedAvailability(a, now)
		if !a.Disabled && a.Status != StatusDisabled && (a.LastError == nil || isQuotaCooldownResultError(a.LastError)) {
			var latest *ModelState
			for _, state := range a.ModelStates {
				if state != nil && state.LastError != nil && (latest == nil || state.UpdatedAt.After(latest.UpdatedAt)) {
					latest = state
				}
			}
			if latest != nil {
				a.LastError, a.StatusMessage, a.Status = cloneError(latest.LastError), latest.StatusMessage, StatusError
			} else if !a.Unavailable {
				a.LastError, a.StatusMessage, a.Status = nil, "", StatusActive
			}
		}
	}
	slices.Sort(reset.Models)
	a.UpdatedAt = now
	return reset
}

// MergeCredentialModelFeedback merges node-local executions into an owned,
// authoritative snapshot. Both inputs must have their cooldown records restored.
// The caller fences credential identity/version and supplies canonical state keys.
// activeOnly imports only independent live failures before an account transaction.
func MergeCredentialModelFeedback(shared, local *Auth, now time.Time, coolingDisabled, activeOnly bool) bool {
	if shared == nil || local == nil || (activeOnly && (shared.Disabled || shared.Status == StatusDisabled)) {
		return false
	}
	changed := false
	published := UsesPublishedCredentialModels(shared.Provider)
	prefix := strings.ToLower(strings.TrimSpace(shared.Provider)) + "/"
	for key, outer := range local.ModelStates {
		// A legacy peer can still sync a bare execution after this node has
		// already stored the qualified success or reset watermark.
		if published && !strings.HasPrefix(strings.ToLower(key), prefix) {
			key = publishedFeedbackStateKey(prefix, canonicalModelKey(key), shared.ModelStates)
		}
		if outer == nil {
			continue
		}
		src := outer
		if src.credentialQuotaPropagated || src.Quota.Reason == "credential_quota" {
			src = src.credentialQuotaShadow
			if src == nil {
				continue
			}
		}
		own := src.Clone()
		if stripModelQuota(own, now) {
			if own.NonQuota != nil {
				own.UpdatedAt = own.NonQuota.At
			}
			if own.LastError == nil && !own.NextRetryAfter.After(now) {
				continue
			}
		}
		if activeOnly && (own.UpdatedAt.IsZero() || !isModelStateActiveCooldown(own, now)) {
			continue
		}
		if coolingDisabled && own.Unavailable && !effectiveModelForceUntil(own).After(now) {
			continue
		}
		dst := existingModelState(shared, key)
		if dst != nil {
			// Older reset-only rows used the reset time as UpdatedAt.
			legacyReset := !dst.QuotaResetAt.IsZero() && dst.UpdatedAt.Equal(dst.QuotaResetAt) && dst.LastObservedAt.IsZero()
			// A quota-only row without an observation watermark can share a
			// clock tick with an independent failure. Resetting quota must not
			// turn that timestamp into a successful execution.
			resetTie := !dst.QuotaResetAt.IsZero() && dst.LastObservedAt.IsZero() &&
				dst.Status == StatusActive && !dst.Unavailable && dst.LastError == nil && dst.NonQuota == nil &&
				own.UpdatedAt.Equal(dst.UpdatedAt) && own.LastError != nil && isModelStateActiveCooldown(own, now)
			if !legacyReset && !resetTie && !own.UpdatedAt.After(dst.UpdatedAt) {
				if !activeOnly && outer.LastObservedAt.After(dst.LastObservedAt) {
					dst.LastObservedAt = outer.LastObservedAt
					changed = true
				}
				continue
			}
			if activeOnly && !own.UpdatedAt.After(dst.LastObservedAt) {
				continue
			}
			own.QuotaResetAt = dst.QuotaResetAt
			preserveModelStateRecoveryWatermarks(own, dst)
			own.LastObservedAt = laterTime(dst.LastObservedAt, outer.LastObservedAt)
		}
		if dst == nil {
			if AccountGroupKey(shared) != "" {
				promoteLegacyAuthQuotaBeforeModelState(shared, now)
			}
			dst = ensureModelState(shared, key)
		}
		// Concurrent model failures can overlap. Keep the stronger independent
		// deadline and its force provenance before putting back the shared quota.
		prior := dst
		if dst.credentialQuotaPropagated || dst.Quota.Reason == "credential_quota" {
			prior = dst.credentialQuotaShadow
		}
		if own.Unavailable && prior != nil && prior.Unavailable {
			independent := prior.Clone()
			stripModelQuota(independent, now)
			if isModelStateActiveCooldown(independent, now) {
				own = mergeModelState(own, independent)
			}
		}
		if shared.Quota.Reason == "credential_quota" && shared.Quota.NextRecoverAt.After(now) {
			if prior != nil {
				preserveModelStateRecoveryWatermarks(own, prior)
				if prior.Quota.Exceeded && prior.Quota.Reason != "cloudflare challenge" && prior.Quota.Reason != "credential_quota" && prior.Quota.NextRecoverAt.After(now) {
					preserveModelNonQuotaBeforeQuotaOverlay(own, now)
					own.Quota = prior.Quota.Clone()
					own.QuotaObservedAt = laterTime(own.QuotaObservedAt, prior.QuotaObservedAt)
					quotaSeq := modelStateQuotaRecordedSeq(prior, now)
					if quotaSeq > own.quotaRecordedSeq {
						own.quotaRecordedSeq = quotaSeq
					}
					if quotaSeq > own.cooldownRecordedSeq {
						own.cooldownRecordedSeq = quotaSeq
					}
					own.quotaForceCooldownUntil = prior.quotaForceCooldownUntil
					own.forceCooldownUntil = laterTime(own.forceCooldownUntil, prior.quotaForceCooldownUntil)
					own.NextRetryAfter = laterTime(own.NextRetryAfter, prior.Quota.NextRecoverAt)
					own.Unavailable = true
					own.Status = StatusError
				}
				own.AccountEventAt = laterTime(own.AccountEventAt, prior.AccountEventAt)
			}
			dst.credentialQuotaShadow = own
			dst.credentialQuotaPropagated = true
			dst.Status, dst.Unavailable = StatusError, true
			dst.NextRetryAfter = laterTime(shared.Quota.NextRecoverAt, own.NextRetryAfter)
			applyCooldownFields(&dst.Quota, shared.Quota)
			if wrapSeq := authQuotaWatermarkSeq(shared); wrapSeq > dst.credentialQuotaWrapSeq {
				dst.credentialQuotaWrapSeq = wrapSeq
			}
			if outerSeq := max(authQuotaWatermarkSeq(shared), own.cooldownRecordedSeq); outerSeq > dst.cooldownRecordedSeq {
				dst.cooldownRecordedSeq = outerSeq
			}
			dst.LastError, dst.StatusMessage = cloneError(own.LastError), own.StatusMessage
			dst.UpdatedAt, dst.LastObservedAt = own.UpdatedAt, laterTime(own.LastObservedAt, outer.LastObservedAt)
		} else {
			// Shared model quotas, including their force provenance, remain authoritative.
			if dst.Quota.Exceeded && dst.Quota.Reason != "cloudflare challenge" {
				preserveModelNonQuotaBeforeQuotaOverlay(own, now)
				own.Quota = dst.Quota.Clone()
				own.QuotaObservedAt = laterTime(own.QuotaObservedAt, dst.QuotaObservedAt)
				quotaSeq := modelStateQuotaRecordedSeq(dst, now)
				if quotaSeq > own.quotaRecordedSeq {
					own.quotaRecordedSeq = quotaSeq
				}
				if quotaSeq > own.cooldownRecordedSeq {
					own.cooldownRecordedSeq = quotaSeq
				}
				own.quotaForceCooldownUntil = dst.quotaForceCooldownUntil
				own.forceCooldownUntil = laterTime(own.forceCooldownUntil, dst.quotaForceCooldownUntil)
				own.NextRetryAfter = laterTime(own.NextRetryAfter, dst.Quota.NextRecoverAt)
				own.Unavailable = true
			}
			own.AccountEventAt = laterTime(own.AccountEventAt, dst.AccountEventAt)
			own.LastObservedAt = laterTime(own.LastObservedAt, outer.LastObservedAt)
			*dst = *own
		}
		changed = true
	}
	return changed
}

// RestoreProjectedCredentialCooldowns joins the public scheduling fields and
// private records of the same persisted projection, including older rows.
func RestoreProjectedCredentialCooldowns(a *Auth, records []CooldownStateRecord, now time.Time, disabled bool) {
	restoreSelectedCooldowns(a, records, now, disabled, false, true, nil)
}

func restoreProjectedModel(a *Auth, record CooldownStateRecord, now time.Time, refreshed, disabled bool) {
	state := existingModelState(a, record.Model)
	if state != nil && !state.NextRetryAfter.Equal(record.NextRetryAfter) && !refreshed {
		return
	}
	var executed, observed, quotaObserved, reset time.Time
	if state != nil {
		executed, observed, quotaObserved, reset = state.UpdatedAt, state.LastObservedAt, state.QuotaObservedAt, state.QuotaResetAt
	}
	restoreCredentialCooldown(a, record, now, refreshed, disabled, true)
	if updated := existingModelState(a, record.Model); updated != nil && state != nil {
		updated.UpdatedAt, updated.LastObservedAt, updated.QuotaResetAt = executed, observed, reset
		updated.QuotaObservedAt = laterTime(quotaObserved, updated.QuotaObservedAt)
		preserveModelStateRecoveryWatermarks(updated, state)
		if record.CredentialQuotaPropagated && record.AccountEventAt.IsZero() {
			// Older records stored only the time of the enclosing wrap.
			updated.AccountEventAt = record.UpdatedAt
		}
	}
}

// QuotaFailure reports whether the classified feedback is subject to a quota reset fence.
func (p CredentialResultPolicy) QuotaFailure(r Result) bool {
	if r.Success || shouldSkipCredentialCooldown(r.Error) || isModelSupportResultError(r.Error) {
		return false
	}
	return isQuotaCooldownResultError(r.Error) || (r.CredentialScope && isTransientRateLimitResultError(r.Error) && statusCodeFromResult(r.Error) == 429)
}

// IsDevinQuotaFailure identifies a quota report fenced by a Devin probe.
func (p CredentialResultPolicy) IsDevinQuotaFailure(r Result) bool {
	return strings.EqualFold(r.Provider, "devin") && p.QuotaFailure(r) && (r.CredentialScope || isDevinQuotaExhaustionMessage(r.Error.Message))
}

func equalFailureObservation(a, b *ModelFailureObservation) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.At.Equal(b.At) && a.ForceUntil.Equal(b.ForceUntil) && cooldownErrorEqual(a.Error, b.Error) && cooldownQuotaEqual(a.Challenge, b.Challenge)
}
