package auth

import (
	"maps"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

type codexQuotaObservation struct {
	successful      bool
	evidenceHistory []util.QuotaWindowEvidence
}

// retainCodexRoutingPools keeps independent pools across partial responses. The
// public Signals field remains a single response snapshot. Pool observations are
// runtime-only and carry their own receipt time and model scope.
func (q *QuotaState) retainCodexRoutingPools(headers http.Header, received map[string]time.Time, fallback time.Time, model, route string, observations ...codexQuotaObservation) bool {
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
		if len(observations) > 0 && len(observations[0].evidenceHistory) > 0 {
			for key := range signals {
				if strings.HasSuffix(key, "Used-Percent") || strings.HasSuffix(key, "Window-Minutes") || strings.HasSuffix(key, "Reset-At") || strings.HasSuffix(key, "Reset-After-Seconds") {
					component := codexQuotaComponentPrefix(key)
					incoming.recordRoutingWindowHistory(component, routingHistoryAfter(observations[0].evidenceHistory, q.routingResetAt))
				}
			}
		}
		if len(observations) > 0 && observations[0].successful {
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
	target.routingPools = mergeRoutingObservations(target.routingPools, source.routingPools, func(key string, current, incoming QuotaState) (QuotaState, bool) {
		return mergeCodexPoolObservation(current, incoming, strings.SplitN(key, "\x00", 2)[0], target.routingResetAt)
	})
	return target
}

func sameRoutingPools(a, b QuotaState) bool {
	if !a.routingResetAt.Equal(b.routingResetAt) || len(a.routingPools) != len(b.routingPools) {
		return false
	}
	for key, pool := range a.routingPools {
		other, ok := b.routingPools[key]
		if !ok || !pool.ObservedAt.Equal(other.ObservedAt) || !maps.Equal(pool.Signals, other.Signals) || !maps.EqualFunc(pool.poolObservedAt, other.poolObservedAt, time.Time.Equal) || !sameRoutingWindowHistory(pool, other) || !sameCodexDenialBasis(pool.codexDenialBasis, other.codexDenialBasis) {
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

// A later exhaustion receipt supersedes usage while preserving the reset anchor.
func codexRoutingUsedPercent(q QuotaState, component string) (float64, bool) {
	if q.poolObservedAt[component+"Exhaustion-Receipt"].After(routingQuotaComponentAt(q, component)) {
		return 100, true
	}
	used, err := strconv.ParseFloat(q.Signals[component+"Used-Percent"], 64)
	return used, err == nil && !math.IsNaN(used) && !math.IsInf(used, 0) && used >= 0
}

// Duration metadata keeps its own receipt across partial responses.
// Reset inheritance is handled by the shared window-evidence merge.
func codexWindowDurationMetadata(newer, older QuotaState, component string) (QuotaState, bool) {
	at, previousAt := routingQuotaWindowAt(newer, component), routingQuotaWindowAt(older, component)
	if at.IsZero() || previousAt.IsZero() {
		return newer, false
	}
	minutes, err := strconv.ParseInt(older.Signals[component+"Window-Minutes"], 10, 64)
	ownMinutes, ownErr := strconv.ParseInt(newer.Signals[component+"Window-Minutes"], 10, 64)
	durationAt := routingQuotaMetadataReceipt(older, component, "Duration")
	copyMinutes := err == nil && minutes > 0 && minutes <= 365*24*60 && routingEvidenceWithinAge(durationAt, at) &&
		(ownErr != nil || ownMinutes <= 0 || ownMinutes > 365*24*60 || durationAt.After(routingQuotaMetadataReceipt(newer, component, "Duration")))
	if !copyMinutes {
		return newer, false
	}
	newer = newer.Clone()
	if copyMinutes {
		newer.Signals[component+"Window-Minutes"] = strconv.FormatInt(minutes, 10)
		newer.recordRoutingMetadataReceipt(component, "Duration", durationAt)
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
		at := routingQuotaComponentAt(src, component)
		if at.IsZero() || !resetAt.IsZero() && !at.After(resetAt) {
			continue
		}
		if component != prefix {
			src, _ = codexWindowDurationMetadata(src, dst, component)
			var enriched bool
			dst, enriched = codexWindowDurationMetadata(dst, src, component)
			changed = changed || enriched
			src.windowHistory = cloneRoutingWindowHistory(src.windowHistory)
			src.recordRoutingWindowHistory(component, routingHistoryAfter(routingQuotaWindowHistory(src, component), resetAt))
			exhaustionAt := src.poolObservedAt[component+"Exhaustion-Receipt"]
			_, exists := dst.poolObservedAt[component]
			choice := chooseRoutingWindow(codexWindowEvidence(src, component), codexWindowEvidence(dst, component), routingQuotaMetadataReceipt(src, component, "Reset"), routingQuotaMetadataReceipt(dst, component, "Reset"), exists)
			changed = retainRoutingWindowState(&dst, &src, component, choice) || changed
			changed = clearRoutingWindowReset(&dst, &src, component, choice) || changed
			if !choice.resetAt.IsZero() {
				target := &dst
				if choice.replace {
					src = src.Clone()
					target = &src
				}
				target.Signals[component+"Reset-At"] = strconv.FormatInt(choice.resetAt.Unix(), 10)
				if choice.resetAt.Nanosecond() != 0 {
					target.Signals[component+"Reset-At"] = choice.resetAt.Format(time.RFC3339Nano)
				}
				target.recordRoutingMetadataReceipt(component, "Reset", choice.resetObservedAt)
				changed = true
			}
			if !choice.replace {
				changed = dst.retainRoutingExhaustion(component, choice.exhaustionAt) || changed
				continue
			}
			if choice.exhaustionAt.After(exhaustionAt) {
				exhaustionAt = choice.exhaustionAt
			}
			dst.replaceRoutingWindow(src, component, exhaustionAt, func(key string) bool { return codexQuotaComponentPrefix(key) == component })
			changed = true
			continue
		}
		if _, exists := dst.poolObservedAt[component]; exists && at.Before(routingQuotaComponentAt(dst, component)) {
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
				delete(dst.poolObservedAt, key)
			}
		}
		for key, value := range src.Signals {
			if codexQuotaComponentPrefix(key) == component {
				// A partial status event supersedes older sibling boolean fields.
				flagAt, ok := src.poolObservedAt[key]
				if !ok {
					flagAt = at
				}
				if !flagAt.Equal(at) {
					continue
				}
				dst.poolObservedAt[key] = flagAt
				dst.Signals[key] = value
			}
		}
		dst.poolObservedAt[component] = at

		if at.After(dst.ObservedAt) {
			dst.ObservedAt = at
		}
		dst.observationModel, dst.observationRouteModel = src.observationModel, src.observationRouteModel
		changed = true
	}
	if changed {
		if name, ok := src.Signals[prefix+"Limit-Name"]; ok {
			dst.Signals[prefix+"Limit-Name"] = name
		}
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
		mapped.windowHistory = make(map[string][]util.QuotaWindowEvidence)
		for component, history := range source.quota.windowHistory {
			if strings.HasPrefix(component, source.prefix) {
				mapped.windowHistory[prefix+strings.TrimPrefix(component, source.prefix)] = history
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
	components := make(map[string]bool)
	for key := range q.Signals {
		component := codexQuotaComponentPrefix(key)
		if strings.HasSuffix(component, "Primary-") || strings.HasSuffix(component, "Secondary-") {
			components[component] = true
		}
	}
	for component := range components {
		q.recordRoutingWindowHistory(component, routingWindowHistory(codexWindowEvidence(*q, component)))
		for i, frame := range q.windowHistory[component] {
			if frame.HasUsage && frame.RemainingFraction > 0 {
				q.windowHistory[component][i].Successful = true
			}
		}
	}
}

// Fold original successful usage in receipt order. Metadata can reveal an
// uncertain sibling before a success, but cannot undo an earlier valid recovery.
// Later explicit exhaustion remains an independent blocker.
func (q *QuotaState) retireCodexDenial(prefix string) bool {
	if !strings.EqualFold(q.Signals[prefix+"Allowed"], "false") && !strings.EqualFold(q.Signals[prefix+"Limit-Reached"], "true") {
		return false
	}
	statusAt := routingQuotaComponentAt(*q, prefix)
	var histories [2][]util.QuotaWindowEvidence
	for i, name := range []string{"Primary-", "Secondary-"} {
		histories[i] = routingWindowHistory(codexWindowEvidence(*q, prefix+name))
	}
	var positions [2]int
	var reportedAt, usageAt [2]time.Time
	var calendars [2]routingWindowChoice
	var lastReset [2]util.QuotaWindowEvidence
	var recovered time.Time
	for {
		var at time.Time
		for i, history := range histories {
			if positions[i] < len(history) && (at.IsZero() || history[positions[i]].ObservedAt.Before(at)) {
				at = history[positions[i]].ObservedAt
			}
		}
		if at.IsZero() {
			break
		}
		successful := false
		// Simultaneous sibling observations form one atomic receipt. Update all
		// window states before deciding whether that receipt proves recovery.
		for i, history := range histories {
			for positions[i] < len(history) && history[positions[i]].ObservedAt.Equal(at) {
				frame := history[positions[i]]
				reportedAt[i] = at
				if frame.HasUsage {
					usageAt[i] = at
					calendars[i] = routingWindowChoice{}
					calendars[i].observeRoutingReset(lastReset[i], at)
				}
				calendars[i].observeRoutingReset(frame, usageAt[i])
				if !frame.ResetAt.IsZero() {
					lastReset[i] = frame
				}
				successful = successful || frame.Successful
				positions[i]++
			}
		}
		if !successful || !at.After(statusAt) {
			continue
		}
		known := true
		for i := range histories {
			current := routingEvidenceWithinAge(usageAt[i], at) && !usageAt[i].Before(calendars[i].windowStartedAt) && (calendars[i].resetAt.IsZero() || calendars[i].resetAt.After(at))
			if routingEvidenceWithinAge(reportedAt[i], at) && !current {
				known = false
			}
		}
		if known {
			recovered = at
		}
	}
	key := prefix + "Denial-Recovered"
	if recovered.Equal(q.poolObservedAt[key]) {
		return false
	}
	if recovered.IsZero() {
		delete(q.poolObservedAt, key)
	} else {
		if q.poolObservedAt == nil {
			q.poolObservedAt = make(map[string]time.Time)
		}
		q.poolObservedAt[key] = recovered
	}
	return true
}

func codexWindowEvidence(q QuotaState, component string) RoutingQuotaWindow {
	w := RoutingQuotaWindow{ResetAt: codexWindowReset(&Auth{Quota: q}, component), observedAt: routingQuotaWindowAt(q, component), resetObservedAt: routingQuotaMetadataReceipt(q, component, "Reset"), evidenceHistory: routingQuotaWindowHistory(q, component), durationObservedAt: routingQuotaMetadataReceipt(q, component, "Duration"), windowStartedAt: q.poolObservedAt[component+"Window-Boundary"]}
	if minutes, err := strconv.ParseInt(q.Signals[component+"Window-Minutes"], 10, 64); err == nil && minutes > 0 && minutes <= 365*24*60 {
		w.PeriodSeconds = minutes * 60
	}
	if used, known := codexRoutingUsedPercent(q, component); known {
		w.RemainingFraction = validRoutingFraction(1 - math.Min(used, 100)/100)
	}
	return w
}
