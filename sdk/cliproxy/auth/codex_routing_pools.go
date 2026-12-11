package auth

import (
	"maps"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// retainCodexRoutingPools keeps independent pools across partial responses. The
// public Signals field remains a single response snapshot. Pool observations are
// runtime-only and carry their own receipt time and model scope.
func (q *QuotaState) retainCodexRoutingPools(headers http.Header, received map[string]time.Time, fallback time.Time, model, route string, successful ...bool) bool {
	pools := make(map[string]map[string]string)
	for key, value := range collectQuotaSignals("codex", headers) {
		prefix := codexQuotaPoolPrefix(key)
		if !strings.HasPrefix(prefix, "X-Codex-") {
			continue
		}
		if pools[prefix] == nil {
			pools[prefix] = make(map[string]string)
		}
		pools[prefix][key] = value
	}
	changed := false
	for prefix, signals := range pools {
		scope, routeScope := model, route
		if prefix != "X-Codex-" {
			scope, routeScope = "", ""
		}
		incoming := QuotaState{ObservedAt: fallback, Signals: signals, observationModel: scope, observationRouteModel: routeScope}
		incoming.recordCodexPoolReceipts(received)
		if len(successful) > 0 && successful[0] {
			incoming.recordCodexSuccessfulWindows()
		}
		key := prefix + "\x00" + scope
		previous, exists := q.routingPools[key]
		merged, updated := mergeCodexPoolObservation(previous, incoming, prefix, q.routingResetAt)
		if !updated {
			continue
		}
		if q.routingPools == nil {
			q.routingPools = make(map[string]QuotaState)
		}
		if !exists && len(q.routingPools) >= 64 {
			oldest := ""
			for k, pool := range q.routingPools {
				if oldest == "" || pool.ObservedAt.Before(q.routingPools[oldest].ObservedAt) {
					oldest = k
				}
			}
			if !q.routingPools[oldest].ObservedAt.Before(merged.ObservedAt) {
				continue
			}
			delete(q.routingPools, oldest)
		}
		q.routingPools[key] = merged
		changed = true
	}
	return changed
}

func mergeRoutingPools(target, source QuotaState) QuotaState {
	if source.routingResetAt.After(target.routingResetAt) {
		target.routingResetAt = source.routingResetAt
	}
	var pools map[string]QuotaState
	for _, state := range []QuotaState{target, source} {
		for key, pool := range state.routingPools {
			prefix := strings.SplitN(key, "\x00", 2)[0]
			merged, changed := mergeCodexPoolObservation(pools[key], pool, prefix, target.routingResetAt)
			if changed {
				if pools == nil {
					pools = make(map[string]QuotaState)
				}
				pools[key] = merged
			}
		}
	}
	for len(pools) > 64 {
		oldest := ""
		for key, pool := range pools {
			if oldest == "" || pool.ObservedAt.Before(pools[oldest].ObservedAt) {
				oldest = key
			}
		}
		delete(pools, oldest)
	}
	target.routingPools = pools
	return target
}

func sameRoutingPools(a, b QuotaState) bool {
	if !a.routingResetAt.Equal(b.routingResetAt) || len(a.routingPools) != len(b.routingPools) {
		return false
	}
	for key, pool := range a.routingPools {
		other, ok := b.routingPools[key]
		if !ok || !pool.ObservedAt.Equal(other.ObservedAt) || !maps.Equal(pool.Signals, other.Signals) || !maps.EqualFunc(pool.poolObservedAt, other.poolObservedAt, time.Time.Equal) || !sameCodexDenialBasis(pool.codexDenialBasis, other.codexDenialBasis) {
			return false
		}
	}
	return true
}

func codexQuotaPoolPrefix(key string) string {
	for _, marker := range []string{"Primary-", "Secondary-", "Allowed", "Limit-Reached", "Limit-Name"} {
		if i := strings.LastIndex(key, marker); i >= 0 {
			return key[:i]
		}
	}
	return ""
}

// A WebSocket holder can combine pools received at different times. Never
// promote an older pool's freshness to the aggregate response receipt time.
func (q *QuotaState) recordCodexPoolReceipts(received map[string]time.Time) {
	q.poolObservedAt = make(map[string]time.Time)
	for key := range q.Signals {
		prefix := codexQuotaComponentPrefix(key)
		if !strings.HasPrefix(prefix, "X-Codex-") {
			continue
		}
		if _, ok := q.poolObservedAt[prefix]; !ok {
			q.poolObservedAt[prefix] = time.Time{}
		}
		if key == prefix+"Allowed" || key == prefix+"Limit-Reached" {
			at := received[key]
			if at.IsZero() {
				at = q.ObservedAt
			}
			q.poolObservedAt[key] = at
			if at.After(q.poolObservedAt[prefix]) {
				q.poolObservedAt[prefix] = at
			}
		}
		if at := received[key]; at.After(q.poolObservedAt[prefix]) {
			q.poolObservedAt[prefix] = at
		}
	}
	for prefix, at := range q.poolObservedAt {
		if at.IsZero() {
			q.poolObservedAt[prefix] = q.ObservedAt
		}
	}
	// Raw error frames can update individual fields in the response holder.
	// Mixed receipts are not a new atomic window: a reset-only update must not
	// make retained usage newer than another response's exhaustion evidence.
	for key := range q.Signals {
		component := codexQuotaComponentPrefix(key)
		if component == "" || component == codexQuotaPoolPrefix(key) {
			continue
		}
		at := received[key]
		if at.IsZero() {
			at = q.ObservedAt
		}
		if !at.Equal(q.poolObservedAt[component]) {
			q.poolObservedAt[component] = time.Time{}
		}
	}
}

// Components are updated atomically, but omitted sibling windows retain their
// own observation times. Limit-Name is metadata, never a freshness watermark.
func codexQuotaComponentPrefix(key string) string {
	pool := codexQuotaPoolPrefix(key)
	if pool == "" {
		return ""
	}
	for _, name := range []string{"Primary-", "Secondary-"} {
		if strings.HasPrefix(key, pool+name) {
			return pool + name
		}
	}
	if key == pool+"Allowed" || key == pool+"Limit-Reached" {
		return pool
	}
	return ""
}

func codexQuotaComponentAt(q QuotaState, component string) time.Time {
	if at, ok := q.poolObservedAt[component]; ok {
		return at
	}
	return q.ObservedAt
}

// Exhaustion can be reconfirmed without repeating reset metadata. Keep its
// freshness independent so relative resets remain anchored to their old receipt.
func codexQuotaWindowAt(q QuotaState, component string) time.Time {
	at := codexQuotaComponentAt(q, component)
	if fresh := q.poolObservedAt[component+"Exhaustion-Receipt"]; fresh.After(at) {
		return fresh
	}
	return at
}

// A later exhaustion receipt supersedes usage while preserving the reset anchor.
func codexRoutingUsedPercent(q QuotaState, component string) (float64, bool) {
	if q.poolObservedAt[component+"Exhaustion-Receipt"].After(codexQuotaComponentAt(q, component)) {
		return 100, true
	}
	used, err := strconv.ParseFloat(q.Signals[component+"Used-Percent"], 64)
	return used, err == nil && !math.IsNaN(used) && !math.IsInf(used, 0) && used >= 0
}

// Known usage is authoritative even when duration is omitted. Retain recent
// metadata for the same window, converting relative resets before re-anchoring.
func codexWindowUsageMetadata(newer, older QuotaState, component string) (QuotaState, bool) {
	used, known := codexRoutingUsedPercent(newer, component)
	at, previousAt := codexQuotaWindowAt(newer, component), codexQuotaWindowAt(older, component)
	if !known || at.Before(previousAt) || !routingEvidenceWithinWindow(previousAt, time.Time{}, at) {
		return newer, false
	}
	minutes, err := strconv.ParseInt(older.Signals[component+"Window-Minutes"], 10, 64)
	copyMinutes := strings.TrimSpace(newer.Signals[component+"Window-Minutes"]) == "" && err == nil && minutes > 0 && minutes <= 365*24*60
	reset := codexWindowReset(&Auth{Quota: older}, component)
	copyReset := used < 100 && codexWindowReset(&Auth{Quota: newer}, component).IsZero() && !reset.IsZero()
	if !copyMinutes && !copyReset {
		return newer, false
	}
	newer = newer.Clone()
	if copyMinutes {
		newer.Signals[component+"Window-Minutes"] = strconv.FormatInt(minutes, 10)
	}
	if copyReset {
		newer.Signals[component+"Reset-At"] = strconv.FormatInt(reset.Unix(), 10)
	}
	return newer, true
}

func mergeCodexPoolObservation(dst, src QuotaState, prefix string, resetAt time.Time) (QuotaState, bool) {
	previous := dst
	dst = dst.Clone()
	changed := false
	for _, component := range []string{prefix + "Primary-", prefix + "Secondary-", prefix} {
		present := false
		for key := range src.Signals {
			if codexQuotaComponentPrefix(key) == component {
				present = true
				break
			}
		}
		if !present {
			continue
		}
		at := codexQuotaComponentAt(src, component)
		if at.IsZero() || !resetAt.IsZero() && !at.After(resetAt) {
			continue
		}
		window := component != prefix
		if window {
			src, _ = codexWindowUsageMetadata(src, dst, component)
			var enriched bool
			dst, enriched = codexWindowUsageMetadata(dst, src, component)
			changed = changed || enriched
		}
		previousAt := codexQuotaComponentAt(dst, component)
		sourceEvidenceAt := codexQuotaWindowAt(src, component)
		previousEvidenceAt := codexQuotaWindowAt(dst, component)
		exhaustionAt := src.poolObservedAt[component+"Exhaustion-Receipt"]
		// Metadata and fresh exhaustion retain independent receipts.
		preferResetSource := false
		if window {
			sourceUsed, sourceKnown := codexRoutingUsedPercent(src, component)
			targetUsed, targetKnown := codexRoutingUsedPercent(dst, component)
			if sourceKnown && targetKnown {
				sourceReset := codexWindowReset(&Auth{Quota: src}, component)
				targetReset := codexWindowReset(&Auth{Quota: dst}, component)
				if sourceUsed >= 100 && sourceReset.IsZero() && targetReset.After(sourceEvidenceAt) && routingEvidenceWithinWindow(previousAt, targetReset, sourceEvidenceAt) {
					if sourceEvidenceAt.After(previousEvidenceAt) {
						if dst.poolObservedAt == nil {
							dst.poolObservedAt = make(map[string]time.Time)
						}
						dst.poolObservedAt[component+"Exhaustion-Receipt"] = sourceEvidenceAt
						if sourceEvidenceAt.After(dst.ObservedAt) {
							dst.ObservedAt = sourceEvidenceAt
						}
						changed = true
					}
					continue
				}
				preferResetSource = targetUsed >= 100 && targetReset.IsZero() && sourceReset.After(previousEvidenceAt) && routingEvidenceWithinWindow(at, sourceReset, previousEvidenceAt)
				if preferResetSource && previousEvidenceAt.After(exhaustionAt) {
					exhaustionAt = previousEvidenceAt
				}
			}
		}
		completeSource := window && codexRoutingWindowHasUsage(src, component) && routingEvidenceWithinWindow(sourceEvidenceAt, codexWindowReset(&Auth{Quota: src}, component), previousEvidenceAt)
		completeTarget := window && codexRoutingWindowHasUsage(dst, component) && routingEvidenceWithinWindow(previousEvidenceAt, codexWindowReset(&Auth{Quota: dst}, component), sourceEvidenceAt)
		// An incomplete window is useful when usage is wholly unknown, but it
		// cannot replace fresh known usage. Apply this preference in either merge order:
		// root/model snapshots may be visited before retained pool observations.
		if window && !completeSource && completeTarget {
			continue
		}
		if _, ok := dst.poolObservedAt[component]; ok && sourceEvidenceAt.Before(previousEvidenceAt) && !(completeSource && !completeTarget) && !preferResetSource {
			continue
		}
		if dst.Signals == nil {
			dst.Signals = make(map[string]string)
		}
		if dst.poolObservedAt == nil {
			dst.poolObservedAt = make(map[string]time.Time)
		}
		for key := range dst.Signals {
			if codexQuotaComponentPrefix(key) == component {
				delete(dst.Signals, key)
				if component == prefix {
					delete(dst.poolObservedAt, key)
				}
			}
		}
		for key, value := range src.Signals {
			if codexQuotaComponentPrefix(key) == component {
				if component == prefix {
					// A partial status event supersedes older sibling boolean fields.
					flagAt, ok := src.poolObservedAt[key]
					if !ok {
						flagAt = at
					}
					if !flagAt.Equal(at) {
						continue
					}
					dst.poolObservedAt[key] = flagAt
				}
				dst.Signals[key] = value
			}
		}
		dst.poolObservedAt[component] = at
		if window {
			delete(dst.poolObservedAt, component+"Exhaustion-Receipt")
			if exhaustionAt.After(at) {
				dst.poolObservedAt[component+"Exhaustion-Receipt"] = exhaustionAt
			}
		}
		successKey := component + "Confirmed-Success"
		delete(dst.poolObservedAt, successKey)
		if successAt := src.poolObservedAt[successKey]; successAt.Equal(at) {
			dst.poolObservedAt[successKey] = successAt
		}
		latest := sourceEvidenceAt
		if exhaustionAt.After(latest) {
			latest = exhaustionAt
		}
		if latest.After(dst.ObservedAt) {
			dst.ObservedAt = latest
		}
		dst.observationModel, dst.observationRouteModel = src.observationModel, src.observationRouteModel
		changed = true
	}
	if changed {
		if name, ok := src.Signals[prefix+"Limit-Name"]; ok {
			dst.Signals[prefix+"Limit-Name"] = name
		}
	}
	clearedKey := prefix + "Denial-Recovered"
	if at := src.poolObservedAt[clearedKey]; at.After(dst.poolObservedAt[clearedKey]) && (resetAt.IsZero() || at.After(resetAt)) {
		if dst.poolObservedAt == nil {
			dst.poolObservedAt = make(map[string]time.Time)
		}
		dst.poolObservedAt[clearedKey] = at
		changed = true
	}
	changed = dst.retireCodexDenial(prefix) || changed
	changed = dst.retainCodexDenialBasis(prefix, resetAt, previous, src) || changed
	return dst, changed
}

func codexRoutingQuotaAuthForModel(auth *Auth, model string) *Auth {
	type observation struct {
		quota  QuotaState
		prefix string
	}
	sources := make([]observation, 0, len(auth.ModelStates)+len(auth.Quota.routingPools)+1)
	side := false
	collect := func(q QuotaState) {
		if model == "" && q.observationModel != "" {
			return
		}
		candidate := *auth
		candidate.Quota = q
		prefix := codexRoutingQuotaPrefix(&candidate, model)
		scoped := q.observationModel == "" || sameCanonicalModelKey(q.observationModel, model)
		if !codexRoutingObservationHasPool(&candidate, model) || !scoped && prefix == "X-Codex-" {
			return
		}
		q = nativeRoutingQuotaAfterVerify(auth, q, model, true)
		candidate.Quota = q
		if !codexRoutingObservationHasPool(&candidate, model) {
			return
		}
		sources = append(sources, observation{q, prefix})
		side = side || prefix != "X-Codex-"
	}
	collect(auth.Quota)
	for _, state := range auth.ModelStates {
		if state != nil {
			collect(state.Quota)
		}
	}
	for _, pool := range auth.Quota.routingPools {
		collect(pool)
	}
	prefix := ""
	var merged QuotaState
	for _, source := range sources {
		if side && source.prefix == "X-Codex-" {
			continue
		}
		if prefix == "" {
			prefix = source.prefix
		}
		mapped := QuotaState{codexDenialBasis: source.quota.codexDenialBasis, ObservedAt: source.quota.ObservedAt, Signals: make(map[string]string), poolObservedAt: make(map[string]time.Time), observationModel: model}
		for key, value := range source.quota.Signals {
			if strings.HasPrefix(key, source.prefix) {
				mapped.Signals[prefix+strings.TrimPrefix(key, source.prefix)] = value
			}
		}
		for component, at := range source.quota.poolObservedAt {
			if strings.HasPrefix(component, source.prefix) {
				mapped.poolObservedAt[prefix+strings.TrimPrefix(component, source.prefix)] = at
			}
		}
		resetAt := auth.Quota.routingResetAt
		if source.quota.routingResetAt.After(resetAt) {
			resetAt = source.quota.routingResetAt
		}
		merged, _ = mergeCodexPoolObservation(merged, mapped, prefix, resetAt)
	}
	if merged.ObservedAt.IsZero() {
		return nil
	}
	if prefix != "X-Codex-" {
		merged.Signals[prefix+"Limit-Name"] = model
	}
	out := *auth
	out.Quota = merged
	return &out
}

// Success is tied to each window's receipt, never to turn completion or a
// different pool's later event. Probes alone do not prove inference recovery.
func (q *QuotaState) recordCodexSuccessfulWindows() {
	if q.poolObservedAt == nil {
		q.poolObservedAt = make(map[string]time.Time)
	}
	for key := range q.Signals {
		if !strings.HasSuffix(key, "Used-Percent") {
			continue
		}
		component := codexQuotaComponentPrefix(key)
		used, knownUsed := codexRoutingUsedPercent(*q, component)
		if component != "" && knownUsed && used < 100 {
			q.poolObservedAt[component+"Confirmed-Success"] = codexQuotaComponentAt(*q, component)
		}
	}
}

// A fresh successful window can retire an older blanket denial once all known
// windows have usable usage data. Explicit exhausted windows still block on
// their own, and unknown siblings keep the conservative blanket denial.
func (q *QuotaState) retireCodexDenial(prefix string) bool {
	if !strings.EqualFold(q.Signals[prefix+"Allowed"], "false") && !strings.EqualFold(q.Signals[prefix+"Limit-Reached"], "true") {
		return false
	}
	statusAt := codexQuotaComponentAt(*q, prefix)
	clearedKey := prefix + "Denial-Recovered"
	clearedAt := q.poolObservedAt[clearedKey]
	reported := false
	for _, name := range []string{"Primary-", "Secondary-"} {
		component := prefix + name
		minutesRaw, usedRaw := q.Signals[component+"Window-Minutes"], q.Signals[component+"Used-Percent"]
		if minutesRaw == "" && usedRaw == "" {
			continue
		}
		reported = true
		used, knownUsed := codexRoutingUsedPercent(*q, component)
		if !knownUsed || used > 100 {
			return false
		}
		if at := q.poolObservedAt[component+"Confirmed-Success"]; used < 100 && at.After(statusAt) && at.After(clearedAt) {
			clearedAt = at
		}
	}
	if reported && clearedAt.After(statusAt) && clearedAt.After(q.poolObservedAt[clearedKey]) {
		q.poolObservedAt[clearedKey] = clearedAt
		return true
	}
	return false
}

func codexRoutingWindowHasUsage(quota QuotaState, component string) bool {
	_, knownUsed := codexRoutingUsedPercent(quota, component)
	return knownUsed
}
