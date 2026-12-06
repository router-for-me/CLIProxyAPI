package auth

import (
	"context"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	log "github.com/sirupsen/logrus"
)

// claudeQuotaRestoreMaxRejectedUtilization caps the utilization at which a
// previously rejected window counts as restored, leaving at least 1% headroom
// so near-100% rejections ("this request would exceed your account's rate
// limit") do not ping-pong out of cooldown.
const claudeQuotaRestoreMaxRejectedUtilization = 0.99

type claudeUsageWindow struct {
	Utilization  *float64 `json:"utilization"`
	ResetsAt     *string  `json:"resets_at"`
	LockedReason *string  `json:"locked_reason"`
}

type claudeUsageLimit struct {
	Kind     string   `json:"kind"`
	Percent  *float64 `json:"percent"`
	IsActive *bool    `json:"is_active"`
}

type claudeUsageCedarEmber struct {
	AtLimit   bool     `json:"at_limit"`
	Exhausted []string `json:"exhausted"`
}

type claudeUsagePayload struct {
	FiveHour   *claudeUsageWindow     `json:"five_hour"`
	SevenDay   *claudeUsageWindow     `json:"seven_day"`
	Limits     []claudeUsageLimit     `json:"limits"`
	CedarEmber *claudeUsageCedarEmber `json:"cedar_ember"`
}

// ParseClaudeUsageQuotaSignals converts Anthropic's /api/oauth/usage JSON into
// canonical Anthropic-Ratelimit-Unified-* quota signals. It returns false when
// the payload carries no valid shared 5h or 7d window.
func ParseClaudeUsageQuotaSignals(body []byte) (map[string]string, bool) {
	if len(body) == 0 {
		return nil, false
	}
	var payload claudeUsagePayload
	if errUnmarshal := json.Unmarshal(body, &payload); errUnmarshal != nil {
		return nil, false
	}

	u5, reset5, locked5, has5 := parseClaudeUsageWindow(payload.FiveHour)
	u7, reset7, locked7, has7 := parseClaudeUsageWindow(payload.SevenDay)

	for _, item := range payload.Limits {
		if item.IsActive != nil && !*item.IsActive {
			continue
		}
		if item.Percent == nil || math.IsNaN(*item.Percent) || math.IsInf(*item.Percent, 0) || *item.Percent < 0 {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(item.Kind)) {
		case "session":
			if !has5 || *item.Percent > u5 {
				u5 = *item.Percent
				has5 = true
			}
		case "weekly_all":
			if !has7 || *item.Percent > u7 {
				u7 = *item.Percent
				has7 = true
			}
		}
	}

	if !has5 && !has7 {
		return nil, false
	}

	signals := make(map[string]string, 7)
	allAllowed := true

	if has5 {
		status := "allowed"
		if locked5 || u5 >= 100 {
			status = "rejected"
			allAllowed = false
		}
		signals["Anthropic-Ratelimit-Unified-5h-Utilization"] = strconv.FormatFloat(u5/100.0, 'f', -1, 64)
		signals["Anthropic-Ratelimit-Unified-5h-Status"] = status
		if reset5 > 0 {
			signals["Anthropic-Ratelimit-Unified-5h-Reset"] = strconv.FormatInt(reset5, 10)
		}
	} else if locked5 {
		signals["Anthropic-Ratelimit-Unified-5h-Status"] = "rejected"
		allAllowed = false
	}

	if has7 {
		status := "allowed"
		if locked7 || u7 >= 100 {
			status = "rejected"
			allAllowed = false
		}
		signals["Anthropic-Ratelimit-Unified-7d-Utilization"] = strconv.FormatFloat(u7/100.0, 'f', -1, 64)
		signals["Anthropic-Ratelimit-Unified-7d-Status"] = status
		if reset7 > 0 {
			signals["Anthropic-Ratelimit-Unified-7d-Reset"] = strconv.FormatInt(reset7, 10)
		}
	} else if locked7 {
		signals["Anthropic-Ratelimit-Unified-7d-Status"] = "rejected"
		allAllowed = false
	}

	if payload.CedarEmber != nil && (payload.CedarEmber.AtLimit || len(payload.CedarEmber.Exhausted) > 0) {
		allAllowed = false
	}

	if allAllowed {
		signals["Anthropic-Ratelimit-Unified-Status"] = "allowed"
	} else {
		signals["Anthropic-Ratelimit-Unified-Status"] = "rejected"
	}
	return signals, true
}

func parseClaudeUsageWindow(w *claudeUsageWindow) (util float64, resetUnix int64, locked bool, ok bool) {
	if w == nil {
		return 0, 0, false, false
	}
	if w.LockedReason != nil && strings.TrimSpace(*w.LockedReason) != "" {
		locked = true
	}
	if w.Utilization == nil {
		return 0, 0, locked, false
	}
	u := *w.Utilization
	if math.IsNaN(u) || math.IsInf(u, 0) || u < 0 {
		return 0, 0, locked, false
	}
	if w.ResetsAt != nil {
		if raw := strings.TrimSpace(*w.ResetsAt); raw != "" {
			if parsed, errParse := time.Parse(time.RFC3339Nano, raw); errParse == nil && parsed.Unix() > 0 {
				resetUnix = parsed.Unix()
			}
		}
	}
	return u, resetUnix, locked, true
}

// claudeQuotaObservationRestored reports whether auth carries a newer Claude
// quota observation confirming shared subscription windows have headroom again
// while existing is under an active credential-wide quota cooldown.
func claudeQuotaObservationRestored(auth, existing *Auth, now time.Time) bool {
	if auth == nil || existing == nil {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(existing.Provider), "claude") {
		return false
	}
	if !existing.Quota.Exceeded || existing.Quota.Reason != ErrorCodeCredentialQuota || !existing.Quota.NextRecoverAt.After(now) {
		return false
	}
	if hasUnauthorizedAuthFailure(existing) || hasRejectedClaudeServingToken(auth, existing, now) {
		return false
	}
	observedAt := auth.Quota.ObservedAt
	if observedAt.IsZero() || observedAt.After(now) {
		return false
	}
	if !observedAt.After(existing.Quota.ObservedAt) || (!existing.UpdatedAt.IsZero() && observedAt.Before(existing.UpdatedAt)) {
		return false
	}
	signals := auth.Quota.Signals
	if !strings.EqualFold(strings.TrimSpace(signalValueCaseInsensitive(signals, "Anthropic-Ratelimit-Unified-Status")), "allowed") {
		return false
	}

	prevSignals := existing.Quota.cooldownSignals
	rej5h := strings.EqualFold(strings.TrimSpace(signalValueCaseInsensitive(prevSignals, "Anthropic-Ratelimit-Unified-5h-Status")), "rejected")
	rej7d := strings.EqualFold(strings.TrimSpace(signalValueCaseInsensitive(prevSignals, "Anthropic-Ratelimit-Unified-7d-Status")), "rejected")
	explicitRejected := rej5h || rej7d

	checked := 0
	for _, w := range []struct {
		name     string
		rejected bool
	}{
		{name: "5h", rejected: rej5h},
		{name: "7d", rejected: rej7d},
	} {
		status := strings.TrimSpace(signalValueCaseInsensitive(signals, "Anthropic-Ratelimit-Unified-"+w.name+"-Status"))
		rawUtil := strings.TrimSpace(signalValueCaseInsensitive(signals, "Anthropic-Ratelimit-Unified-"+w.name+"-Utilization"))
		if status == "" && rawUtil == "" {
			if !explicitRejected || w.rejected {
				return false
			}
			continue
		}
		if !strings.EqualFold(status, "allowed") {
			return false
		}
		util, okUtil := parseClaudeUnitUtilization(rawUtil)
		if !okUtil || util >= 1.0 {
			return false
		}
		if !explicitRejected || w.rejected {
			if util >= claudeQuotaRestoreMaxRejectedUtilization {
				return false
			}
		}
		if w.rejected {
			prevRaw := strings.TrimSpace(signalValueCaseInsensitive(prevSignals, "Anthropic-Ratelimit-Unified-"+w.name+"-Utilization"))
			if prevUtil, okPrev := parseClaudeUnitUtilization(prevRaw); okPrev && prevUtil > 0 && util >= prevUtil {
				return false
			}
		}
		checked++
	}
	if !explicitRejected {
		return checked == 2
	}
	return checked > 0
}

func hasRejectedClaudeServingToken(auth, existing *Auth, now time.Time) bool {
	if auth == nil || existing == nil {
		return false
	}
	rejected := auth.RejectedAccessToken
	if rejected == "" {
		rejected = existing.RejectedAccessToken
	}
	if rejected != "" {
		tok := authAccessToken(auth)
		if tok == "" || tok == rejected {
			return true
		}
	}
	return auth.RequiresSignIn && !auth.HasValidAccessToken(now)
}

// applyClaudeQuotaRestoration releases a Claude credential-wide quota cooldown
// early when auth carries an authoritative, newer usage observation showing
// shared subscription quota is available again. Unrelated force cooldowns,
// unauthorized failures, and independent model cooldown shadows are preserved.
func applyClaudeQuotaRestoration(auth, existing *Auth, now time.Time) bool {
	if !claudeQuotaObservationRestored(auth, existing, now) {
		return false
	}

	applyCooldownFields(&auth.Quota, QuotaState{})
	for _, state := range auth.ModelStates {
		if state == nil {
			continue
		}
		reason := strings.TrimSpace(state.Quota.Reason)
		wrapped := state.credentialQuotaPropagated || reason == ErrorCodeCredentialQuota
		if !state.Quota.Exceeded || (reason != "quota" && !wrapped) {
			continue
		}
		if shadow := state.credentialQuotaShadow; shadow != nil && isModelStateActiveCooldown(shadow, now) {
			*state = *shadow.cloneShallow()
			state.UpdatedAt = now
			continue
		}
		resetModelState(state, now)
	}
	independentForce := effectiveAuthForceUntil(existing)
	auth.credQuotaForceUntil = time.Time{}
	auth.forceCooldownSeeded = true
	if independentForce.After(now) {
		auth.forceCooldownUntil = independentForce
		auth.Unavailable = true
		auth.NextRetryAfter = independentForce
		auth.Status = StatusError
		if isForceCooldownError(existing.LastError) {
			auth.LastError = cloneError(existing.LastError)
			auth.StatusMessage = existing.StatusMessage
		} else {
			auth.LastError = nil
			auth.StatusMessage = ErrorCodeForceCooldown
		}
	} else {
		auth.forceCooldownUntil = time.Time{}
		auth.Status = StatusActive
		auth.StatusMessage = ""
		auth.LastError = nil
		auth.Unavailable = false
		auth.NextRetryAfter = time.Time{}
	}
	if len(auth.ModelStates) > 0 {
		updateAggregatedAvailability(auth, now)
		if auth.Unavailable && auth.Status == StatusActive {
			auth.Status = StatusError
		}
	}
	log.WithFields(log.Fields{
		"auth_id":  auth.ID,
		"provider": auth.Provider,
	}).Info("claude credential quota restored; cleared cooldown early")
	return true
}

// ReconcileClaudeUsageQuota applies an authoritative /api/oauth/usage response
// to a Claude credential under an active credential-wide quota cooldown,
// releasing the cooldown early when shared quota has been restored.
func (m *Manager) ReconcileClaudeUsageQuota(ctx context.Context, expected *Auth, body []byte, observedAt time.Time) bool {
	if m == nil || expected == nil {
		return false
	}
	authID := strings.TrimSpace(expected.ID)
	if authID == "" || len(body) == 0 {
		return false
	}
	signals, ok := ParseClaudeUsageQuotaSignals(body)
	if !ok {
		return false
	}

	now := time.Now()
	if observedAt.IsZero() {
		observedAt = now
	}

	m.mu.RLock()
	pre := m.auths[authID]
	eligible := pre != nil &&
		pre.RegistrationEpoch == expected.RegistrationEpoch &&
		pre.CredentialVersion == expected.CredentialVersion &&
		strings.EqualFold(strings.TrimSpace(pre.Provider), "claude") &&
		pre.Quota.Exceeded &&
		pre.Quota.Reason == ErrorCodeCredentialQuota &&
		pre.Quota.NextRecoverAt.After(now)
	m.mu.RUnlock()
	if !eligible {
		return false
	}

	releaseMutation := m.lockAuthMutation(authID)
	m.mu.Lock()
	existing := m.auths[authID]
	now = time.Now()
	if existing == nil ||
		existing.RegistrationEpoch != expected.RegistrationEpoch ||
		existing.CredentialVersion != expected.CredentialVersion {
		m.mu.Unlock()
		releaseMutation()
		return false
	}
	candidate := existing.Clone()
	candidate.Quota.Signals = signals
	candidate.Quota.ObservedAt = observedAt
	if !applyClaudeQuotaRestoration(candidate, existing, now) {
		m.mu.Unlock()
		releaseMutation()
		return false
	}
	candidate.Generation++
	candidate.UpdatedAt = now
	m.auths[authID] = candidate
	snapshot := candidate.Clone()
	m.mu.Unlock()
	releaseMutation()

	m.finishAuthUpdate(ctx, snapshot, true)
	supportedModels, regEpoch := registry.GetGlobalRegistry().GetModelsAndEpochForClient(authID)
	projections := make([]registry.ClientModelProjection, 0, len(supportedModels))
	for _, sm := range supportedModels {
		if sm == nil || strings.TrimSpace(sm.ID) == "" {
			continue
		}
		projections = append(projections, m.clientModelProjectionForAuth(snapshot, sm.ID, now))
	}
	if len(projections) > 0 {
		registry.GetGlobalRegistry().ApplyClientModelProjections(authID, regEpoch, snapshot.Generation, projections)
	}
	return true
}

func signalValueCaseInsensitive(signals map[string]string, target string) string {
	if len(signals) == 0 {
		return ""
	}
	if v, ok := signals[target]; ok {
		return v
	}
	for k, v := range signals {
		if strings.EqualFold(k, target) {
			return v
		}
	}
	return ""
}

func parseClaudeUnitUtilization(raw string) (float64, bool) {
	if raw == "" {
		return 0, false
	}
	v, errParse := strconv.ParseFloat(raw, 64)
	if errParse != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0, false
	}
	return v, true
}
