package auth

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
)

// RecoverSubscriptionQuota applies a fresh provider usage reading to the
// exact credential snapshot used by the probe. Other runtime blocks survive.
func (m *Manager) RecoverSubscriptionQuota(ctx context.Context, probed *Auth, available map[string]bool) error {
	if m == nil || probed == nil || len(available) == 0 {
		return nil
	}
	now := time.Now()
	releaseMutation := m.lockAuthMutation(probed.ID)
	defer releaseMutation()
	m.mu.Lock()
	current := m.auths[probed.ID]
	if ctx.Err() != nil || current == nil || current.Generation != probed.Generation || current.RegistrationEpoch != probed.RegistrationEpoch ||
		current.Disabled || current.Status == StatusDisabled || hasUnauthorizedAuthFailure(current) {
		m.mu.Unlock()
		return nil
	}
	before := current.Clone()
	if !recoverSubscriptionQuota(current, before, available, now) {
		m.mu.Unlock()
		return nil
	}
	current.Generation++
	current.UpdatedAt = now
	snapshot := current.Clone()
	persistCooldown := m.cooldownStore != nil
	errPersist := m.persistLocked(ctx, current)
	m.mu.Unlock()
	releaseMutation()
	m.applyAuthRegistryProjections(snapshot, now)
	if m.scheduler != nil {
		m.scheduler.upsertAuth(snapshot)
	}
	if persistCooldown {
		m.persistCooldownStates(context.Background())
	}
	return errPersist
}

func recoverSubscriptionQuota(auth, before *Auth, available map[string]bool, now time.Time) bool {
	provider := strings.ToLower(strings.TrimSpace(auth.Provider))
	changed := false
	if auth.Quota.Reason == "credential_quota" && !effectiveCredQuotaForceUntil(auth).After(now) &&
		subscriptionQuotaRestored(provider, auth.Quota, auth.LastError, available, now) {
		releaseCredentialQuota(auth, before, now, false)
		changed = true
	}
	for _, state := range auth.ModelStates {
		if state == nil || state.Status == StatusDisabled || state.credentialQuotaPropagated ||
			state.Quota.Reason != "quota" || effectiveModelForceUntil(state).After(now) ||
			state.nonQuotaCooldownUntil.After(now) || state.NextRetryAfter.After(state.Quota.NextRecoverAt) ||
			!subscriptionQuotaRestored(provider, state.Quota, state.LastError, available, now) {
			continue
		}
		resetModelState(state, now)
		changed = true
	}
	if changed && len(auth.ModelStates) > 0 {
		if auth.Quota.Reason != "credential_quota" {
			applyCooldownFields(&auth.Quota, QuotaState{})
		}
		updateAggregatedAvailability(auth, now)
		if !auth.Unavailable && auth.Status == StatusError {
			auth.Status, auth.LastError, auth.StatusMessage = StatusActive, nil, ""
		}
	}
	return changed
}

func subscriptionQuotaRestored(provider string, quota QuotaState, lastError *Error, available map[string]bool, now time.Time) bool {
	if !quota.Exceeded || !quota.NextRecoverAt.After(now) {
		return false
	}
	switch provider {
	case "codex":
		if !available["plan"] || lastError == nil || lastError.HTTPStatus != http.StatusTooManyRequests {
			return false
		}
		detail := ojson.Parse(lastError.Message).Get("error")
		return lastError.Code == "usage_limit_reached" || detail.Get("type").String() == "usage_limit_reached" ||
			detail.Get("code").String() == "usage_limit_reached"
	case "claude":
		_, signals := claudeSignalsFromEvaluatedQuota(quota)
		matched := false
		for name, value := range signals {
			window, scoped := claudeUnifiedWindowName(name)
			if scoped && strings.EqualFold(strings.TrimSpace(value), "rejected") {
				if !available[window] {
					return false
				}
				matched = true
			}
		}
		return matched
	}
	return false
}
