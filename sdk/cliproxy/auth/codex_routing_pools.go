package auth

import (
	"maps"
	"net/http"
	"strings"
	"time"
)

// retainCodexRoutingPools keeps independent pools across partial responses. The
// public Signals field remains a single response snapshot. Pool observations are
// runtime-only and carry their own receipt time and model scope.
func (q *QuotaState) retainCodexRoutingPools(headers http.Header, received map[string]time.Time, fallback time.Time, model, route string) bool {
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
		at := time.Time{}
		for key := range signals {
			if receipt := received[key]; receipt.After(at) {
				at = receipt
			}
		}
		if at.IsZero() {
			at = fallback
		}
		if !q.routingResetAt.IsZero() && !at.After(q.routingResetAt) {
			continue
		}
		scope, routeScope := model, route
		if prefix != "X-Codex-" {
			scope, routeScope = "", ""
		}
		key := prefix + "\x00" + scope
		previous, exists := q.routingPools[key]
		if exists && at.Before(previous.ObservedAt) {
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
			if !q.routingPools[oldest].ObservedAt.Before(at) {
				continue
			}
			delete(q.routingPools, oldest)
		}
		q.routingPools[key] = QuotaState{ObservedAt: at, Signals: signals, observationModel: scope, observationRouteModel: routeScope}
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
			if !target.routingResetAt.IsZero() && !pool.ObservedAt.After(target.routingResetAt) {
				continue
			}
			old, exists := pools[key]
			if !exists || pool.ObservedAt.After(old.ObservedAt) {
				if pools == nil {
					pools = make(map[string]QuotaState)
				}
				pools[key] = pool.Clone()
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
		if !ok || !pool.ObservedAt.Equal(other.ObservedAt) || !maps.Equal(pool.Signals, other.Signals) {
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
		prefix := codexQuotaPoolPrefix(key)
		if !strings.HasPrefix(prefix, "X-Codex-") {
			continue
		}
		if _, ok := q.poolObservedAt[prefix]; !ok {
			q.poolObservedAt[prefix] = time.Time{}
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
}
