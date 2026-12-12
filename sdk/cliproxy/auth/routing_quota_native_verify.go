package auth

import (
	"maps"
	"strings"
	"time"
)

func nativeQuotaVerifyKey(auth *Auth, q QuotaState, model string, root bool) (string, string, bool) {
	switch strings.ToLower(auth.Provider) {
	case "devin":
		if !(sameCanonicalModelKey(q.observationModel, model) || root && q.observationModel == "") {
			return "", "", false
		}
		present := false
		for key := range q.Signals {
			present = present || strings.HasPrefix(key, "daily_quota_") || strings.HasPrefix(key, "weekly_quota_")
		}
		if !present {
			return "", "", false
		}
		// A successful model does not prove that every Devin model shares its pool.
		return "devin\x00" + canonicalModelLookupKey(model), "", true
	case "claude":
		if !(sameCanonicalModelKey(q.observationModel, model) || root && q.observationModel == "") || !hasRoutingWindowObservation("claude", q) {
			return "", "", false
		}
		return "claude\x00" + canonicalModelKey(q.observationModel), "", true
	case "codex":
		candidate := *auth
		candidate.Quota = q
		prefix := codexRoutingQuotaPrefix(&candidate, model)
		if !codexRoutingObservationHasPool(&candidate, model) {
			return "", "", false
		}
		scope := canonicalModelKey(q.observationModel)
		pool := "main"
		if prefix != "X-Codex-" {
			scope = ""
			pool = prefix
			if strings.Contains(strings.ToLower(prefix), "bengalfox") || strings.Contains(strings.ToLower(model), "spark") {
				pool = "spark"
			}
		} else if scope != "" && !sameCanonicalModelKey(scope, model) {
			return "", "", false
		}
		return "codex\x00" + pool + "\x00" + scope, prefix, true
	}
	return "", "", false
}

// A scope watermark retires old native observations in every retained/raw copy
// and in late completions, without deleting another pool's observation history.
func nativeRoutingQuotaAfterVerify(auth *Auth, q QuotaState, model string, root bool) QuotaState {
	key, prefix, ok := nativeQuotaVerifyKey(auth, q, model, root)
	if !ok {
		return q
	}
	at := auth.Quota.routingVerifiedAt[key]
	if modelAt := auth.Quota.routingVerifiedAt["model\x00"+canonicalModelLookupKey(model)]; modelAt.After(at) {
		at = modelAt
	}
	if at.IsZero() {
		return q
	}
	q.Signals = maps.Clone(q.Signals)
	q.poolObservedAt = maps.Clone(q.poolObservedAt)
	q.windowHistory = cloneRoutingWindowHistory(q.windowHistory)
	retireHistory := func(component string) {
		q.recordRoutingWindowHistory(component, routingHistoryAfter(routingQuotaWindowHistory(q, component), at))
	}
	if strings.EqualFold(auth.Provider, "codex") {
		for field := range q.Signals {
			component := codexQuotaComponentPrefix(field)
			if component != "" && codexQuotaPoolPrefix(field) == prefix && !routingQuotaFieldReceipt(q, component, field).After(at) {
				delete(q.Signals, field)
			}
		}
		for _, name := range []string{"Primary-", "Secondary-"} {
			retireHistory(prefix + name)
		}
		q.codexDenialBasis = codexDenialBasisAfterVerify(q.codexDenialBasis, at)
	} else if strings.EqualFold(auth.Provider, "devin") {
		if !q.ObservedAt.After(at) {
			for field := range q.Signals {
				if strings.HasPrefix(field, "daily_quota_") || strings.HasPrefix(field, "weekly_quota_") {
					delete(q.Signals, field)
				}
			}
		}
	} else {
		for _, window := range claudeRoutingWindows {
			component := "Anthropic-Ratelimit-Unified-" + window.name + "-"
			retireHistory(component)
			for field := range q.Signals {
				if strings.HasPrefix(field, component) && !routingQuotaFieldReceipt(q, component, field).After(at) {
					delete(q.Signals, field)
				}
			}
		}
	}
	for field := range q.poolObservedAt {
		if strings.HasSuffix(field, "Exhaustion-Receipt") && (prefix == "" || codexQuotaPoolPrefix(field) == prefix) && !q.poolObservedAt[field].After(at) {
			delete(q.poolObservedAt, field)
		}
	}
	return q
}

// Verification retires each kind of evidence at its own receipt. A newer
// reset or duration does not certify old usage and survives its retirement.
func routingQuotaFieldReceipt(q QuotaState, component, field string) time.Time {
	suffix := strings.TrimPrefix(field, component)
	switch suffix {
	case "Reset", "Reset-At", "Reset-After-Seconds":
		return routingQuotaMetadataReceipt(q, component, "Reset")
	case "Window-Minutes":
		return routingQuotaMetadataReceipt(q, component, "Duration")
	default:
		return routingQuotaWindowAt(q, component)
	}
}

func markNativeQuotaVerified(auth *Auth, model string, started time.Time) bool {
	changed := false
	// The first native response may still be in flight. Record the proved
	// model without guessing an unpublished native pool's shared scope.
	if strings.EqualFold(auth.Provider, "codex") || strings.EqualFold(auth.Provider, "claude") || strings.EqualFold(auth.Provider, "devin") {
		key := "model\x00" + canonicalModelLookupKey(model)
		if started.After(auth.Quota.routingVerifiedAt[key]) {
			if auth.Quota.routingVerifiedAt == nil {
				auth.Quota.routingVerifiedAt = make(map[string]time.Time)
			}
			auth.Quota.routingVerifiedAt[key] = started
			changed = true
		}
	}
	record := func(q QuotaState, root bool) {
		key, _, ok := nativeQuotaVerifyKey(auth, q, model, root)
		if !ok || !started.After(auth.Quota.routingVerifiedAt[key]) {
			return
		}
		if auth.Quota.routingVerifiedAt == nil {
			auth.Quota.routingVerifiedAt = make(map[string]time.Time)
		}
		auth.Quota.routingVerifiedAt[key] = started
		changed = true
	}
	record(auth.Quota, true)
	for _, state := range auth.ModelStates {
		if state != nil {
			record(state.Quota, false)
		}
	}
	for _, q := range auth.Quota.routingPools {
		record(q, true)
	}
	for _, q := range auth.Quota.routingScopes {
		record(q, q.observationModel == "")
	}
	trimQuotaVerificationWatermarks(auth.Quota.routingVerifiedAt)
	return changed
}

func trimQuotaVerificationWatermarks(entries map[string]time.Time) {
	for len(entries) > 128 {
		oldest := ""
		var oldestAt time.Time
		for key, at := range entries {
			if oldestAt.IsZero() || at.Before(oldestAt) {
				oldest, oldestAt = key, at
			}
		}
		delete(entries, oldest)
	}
}

func mergeNativeQuotaVerifications(dst, src QuotaState) QuotaState {
	dst.routingVerifiedAt = maps.Clone(dst.routingVerifiedAt)
	for key, at := range src.routingVerifiedAt {
		if at.After(dst.routingVerifiedAt[key]) {
			if dst.routingVerifiedAt == nil {
				dst.routingVerifiedAt = make(map[string]time.Time)
			}
			dst.routingVerifiedAt[key] = at
		}
	}
	trimQuotaVerificationWatermarks(dst.routingVerifiedAt)
	return dst
}
