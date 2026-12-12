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

func claudeRoutingWindow(q QuotaState, name string, period int64) (RoutingQuotaWindow, bool) {
	prefix := "Anthropic-Ratelimit-Unified-" + name + "-"
	w := RoutingQuotaWindow{Name: name, PeriodSeconds: period, observedAt: routingQuotaWindowAt(q, prefix), resetObservedAt: routingQuotaMetadataReceipt(q, prefix, "Reset"), resetProofAt: routingQuotaMetadataReceipt(q, prefix, "Reset-Proof"), resetConfirmationAt: routingQuotaMetadataReceipt(q, prefix, "Reset-Confirmation"), windowStartedAt: q.poolObservedAt[prefix+"Window-Boundary"], boundaryObservedAt: q.poolObservedAt[prefix+"Window-Boundary-Receipt"]}
	if reset, ok := util.ParseQuotaResetTimestamp(q.Signals[prefix+"Reset"]); ok {
		w.ResetAt = reset
	}
	used, err := strconv.ParseFloat(q.Signals[prefix+"Utilization"], 64)
	if err == nil && !math.IsNaN(used) && !math.IsInf(used, 0) && used >= 0 {
		w.RemainingFraction = validRoutingFraction(1 - math.Min(used, 1))
	}
	status := strings.ToLower(strings.TrimSpace(q.Signals[prefix+"Status"]))
	if status == "rejected" || q.poolObservedAt[prefix+"Exhaustion-Receipt"].After(routingQuotaComponentAt(q, prefix)) {
		zero := 0.0
		w.RemainingFraction = &zero
	}
	w.healthyStatus = w.RemainingFraction == nil && (status == "allowed" || status == "allowed_warning")
	return w, !w.ResetAt.IsZero() || w.RemainingFraction != nil || w.healthyStatus
}

// Keep window evidence independent of sibling windows and reset-only metadata.
// Raw response Signals remain unchanged on the credential and model state.
func mergeClaudeRoutingObservation(dst, src QuotaState, resetAt time.Time) (QuotaState, bool) {
	dst = dst.Clone()
	changed := false
	for _, window := range claudeRoutingWindows {
		incoming, present := claudeRoutingWindow(src, window.name, window.seconds)
		if !present || incoming.observedAt.IsZero() || !resetAt.IsZero() && !incoming.observedAt.After(resetAt) {
			continue
		}
		previous, exists := claudeRoutingWindow(dst, window.name, window.seconds)
		prefix := "Anthropic-Ratelimit-Unified-" + window.name + "-"
		exhaustionAt := src.poolObservedAt[prefix+"Exhaustion-Receipt"]
		choice := chooseRoutingWindow(incoming, previous, routingQuotaMetadataReceipt(src, prefix, "Reset"), routingQuotaMetadataReceipt(dst, prefix, "Reset"), exists)
		changed = retainRoutingWindowBoundary(&dst, &src, prefix, choice) || changed
		changed = clearRoutingWindowReset(&dst, &src, prefix, choice) || changed
		if !choice.resetAt.IsZero() {
			target := &dst
			if choice.replace {
				src = src.Clone()
				target = &src
			}
			target.Signals[prefix+"Reset"] = choice.resetAt.Format(time.RFC3339Nano)
			target.recordRoutingMetadataReceipt(prefix, "Reset", choice.resetObservedAt)
			target.recordRoutingMetadataReceipt(prefix, "Reset-Proof", choice.resetProofAt)
			target.recordRoutingMetadataReceipt(prefix, "Reset-Confirmation", choice.resetConfirmationAt)
			changed = true
		}
		if !choice.replace {
			changed = dst.retainRoutingExhaustion(prefix, choice.exhaustionAt) || changed
			continue
		}
		if choice.exhaustionAt.After(exhaustionAt) {
			exhaustionAt = choice.exhaustionAt
		}
		dst.replaceRoutingWindow(src, prefix, exhaustionAt, func(key string) bool { return strings.HasPrefix(key, prefix) })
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
