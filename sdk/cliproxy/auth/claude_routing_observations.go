package auth

import (
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

var claudeRoutingWindows = []struct {
	name    string
	seconds int64
}{{"5h", 18000}, {"7d", 604800}}

func claudeRoutingWindowBaseAt(q QuotaState, prefix string) time.Time {
	if at, ok := q.poolObservedAt[prefix]; ok {
		return at
	}
	return q.ObservedAt
}

func claudeRoutingWindowAt(q QuotaState, prefix string) time.Time {
	at := claudeRoutingWindowBaseAt(q, prefix)
	if fresh := q.poolObservedAt[prefix+"Exhaustion-Receipt"]; fresh.After(at) {
		return fresh
	}
	return at
}

func claudeRoutingWindow(q QuotaState, name string, period int64) (RoutingQuotaWindow, bool, bool) {
	prefix := "Anthropic-Ratelimit-Unified-" + name + "-"
	w := RoutingQuotaWindow{Name: name, PeriodSeconds: period, observedAt: claudeRoutingWindowAt(q, prefix)}
	if reset, ok := util.ParseQuotaResetTimestamp(q.Signals[prefix+"Reset"]); ok {
		w.ResetAt = reset
	}
	used, err := strconv.ParseFloat(q.Signals[prefix+"Utilization"], 64)
	if err == nil && !math.IsNaN(used) && !math.IsInf(used, 0) && used >= 0 {
		w.RemainingFraction = validRoutingFraction(1 - math.Min(used, 1))
	}
	status := strings.ToLower(strings.TrimSpace(q.Signals[prefix+"Status"]))
	if status == "rejected" || q.poolObservedAt[prefix+"Exhaustion-Receipt"].After(claudeRoutingWindowBaseAt(q, prefix)) {
		zero := 0.0
		w.RemainingFraction = &zero
	}
	w.healthyStatus = w.RemainingFraction == nil && (status == "allowed" || status == "allowed_warning")
	evidence := w.RemainingFraction != nil || w.healthyStatus
	return w, !w.ResetAt.IsZero() || evidence, evidence
}

// Healthy partial responses update usage without discarding a known deadline.
func claudeHealthyWindowReset(newer, older QuotaState, name string, period int64) (QuotaState, bool) {
	incoming, _, _ := claudeRoutingWindow(newer, name, period)
	previous, _, _ := claudeRoutingWindow(older, name, period)
	prefix := "Anthropic-Ratelimit-Unified-" + name + "-"
	if (incoming.RemainingFraction == nil && !incoming.healthyStatus) || (incoming.RemainingFraction != nil && *incoming.RemainingFraction == 0) || strings.TrimSpace(newer.Signals[prefix+"Reset"]) != "" ||
		incoming.observedAt.Before(previous.observedAt) || !previous.ResetAt.After(incoming.observedAt) ||
		!routingEvidenceWithinWindow(previous.observedAt, previous.ResetAt, incoming.observedAt) {
		return newer, false
	}
	newer = newer.Clone()
	newer.Signals[prefix+"Reset"] = previous.ResetAt.Format(time.RFC3339Nano)
	return newer, true
}

// Keep window evidence independent of sibling windows and reset-only metadata.
// Raw response Signals remain unchanged on the credential and model state.
func mergeClaudeRoutingObservation(dst, src QuotaState, resetAt time.Time) (QuotaState, bool) {
	dst = dst.Clone()
	changed := false
	for _, window := range claudeRoutingWindows {
		incoming, present, evidence := claudeRoutingWindow(src, window.name, window.seconds)
		if !present || incoming.observedAt.IsZero() || !resetAt.IsZero() && !incoming.observedAt.After(resetAt) {
			continue
		}
		src, _ = claudeHealthyWindowReset(src, dst, window.name, window.seconds)
		var enriched bool
		dst, enriched = claudeHealthyWindowReset(dst, src, window.name, window.seconds)
		changed = changed || enriched
		incoming, present, evidence = claudeRoutingWindow(src, window.name, window.seconds)
		previous, exists, previousEvidence := claudeRoutingWindow(dst, window.name, window.seconds)
		prefix := "Anthropic-Ratelimit-Unified-" + window.name + "-"
		exhaustionAt := src.poolObservedAt[prefix+"Exhaustion-Receipt"]
		preferResetSource := false
		if exists {
			if incoming.RemainingFraction != nil && *incoming.RemainingFraction == 0 && incoming.ResetAt.IsZero() && previous.ResetAt.After(incoming.observedAt) && routingEvidenceWithinWindow(claudeRoutingWindowBaseAt(dst, prefix), previous.ResetAt, incoming.observedAt) {
				if incoming.observedAt.After(previous.observedAt) {
					if dst.poolObservedAt == nil {
						dst.poolObservedAt = make(map[string]time.Time)
					}
					dst.poolObservedAt[prefix+"Exhaustion-Receipt"] = incoming.observedAt
					if incoming.observedAt.After(dst.ObservedAt) {
						dst.ObservedAt = incoming.observedAt
					}
					changed = true
				}
				continue
			}
			preferResetSource = previous.RemainingFraction != nil && *previous.RemainingFraction == 0 && previous.ResetAt.IsZero() && incoming.ResetAt.After(previous.observedAt) && routingEvidenceWithinWindow(claudeRoutingWindowBaseAt(src, prefix), incoming.ResetAt, previous.observedAt)
			if preferResetSource && previous.observedAt.After(exhaustionAt) {
				exhaustionAt = previous.observedAt
			}
		}
		freshEvidence := evidence && routingEvidenceWithinWindow(incoming.observedAt, incoming.ResetAt, previous.observedAt)
		freshPrevious := previousEvidence && routingEvidenceWithinWindow(previous.observedAt, previous.ResetAt, incoming.observedAt)
		if exists && !preferResetSource && (!freshEvidence && freshPrevious || incoming.observedAt.Before(previous.observedAt) && !(freshEvidence && !freshPrevious)) {
			continue
		}
		if dst.Signals == nil {
			dst.Signals = make(map[string]string)
		}
		if dst.poolObservedAt == nil {
			dst.poolObservedAt = make(map[string]time.Time)
		}
		for key := range dst.Signals {
			if strings.HasPrefix(key, prefix) {
				delete(dst.Signals, key)
			}
		}
		for key, value := range src.Signals {
			if strings.HasPrefix(key, prefix) {
				dst.Signals[key] = value
			}
		}
		dst.poolObservedAt[prefix] = claudeRoutingWindowBaseAt(src, prefix)
		delete(dst.poolObservedAt, prefix+"Exhaustion-Receipt")
		if exhaustionAt.After(dst.poolObservedAt[prefix]) {
			dst.poolObservedAt[prefix+"Exhaustion-Receipt"] = exhaustionAt
		}
		if incoming.observedAt.After(dst.ObservedAt) {
			dst.ObservedAt = incoming.observedAt
		}
		dst.observationModel, dst.observationRouteModel = src.observationModel, src.observationRouteModel
		changed = true
	}
	return dst, changed
}

func claudeRoutingQuotaAuthForModel(auth *Auth, model string) *Auth {
	var merged QuotaState
	consider := func(q QuotaState, root bool) {
		if !(sameCanonicalModelKey(q.observationModel, model) || root && q.observationModel == "") {
			return
		}
		var resetAt = time.Time{}
		if auth.Quota.routingResetAt.After(resetAt) {
			resetAt = auth.Quota.routingResetAt
		}
		if q.routingResetAt.After(resetAt) {
			resetAt = q.routingResetAt
		}
		q = nativeRoutingQuotaAfterVerify(auth, q, model, root)
		merged, _ = mergeClaudeRoutingObservation(merged, q, resetAt)
	}
	consider(auth.Quota, true)
	for _, state := range auth.ModelStates {
		if state != nil {
			consider(state.Quota, false)
		}
	}
	for _, scope := range auth.Quota.routingScopes {
		consider(scope, scope.observationModel == "")
	}
	if merged.ObservedAt.IsZero() {
		return nil
	}
	out := *auth
	out.Quota = merged
	return &out
}
