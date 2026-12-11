package auth

import "time"

type routingWindowChoice struct {
	replace         bool
	exhaustionAt    time.Time
	resetAt         time.Time
	resetObservedAt time.Time
}

// Usage and reset-only metadata keep separate receipts. Unknown usage cannot
// recover an exhausted window or advance its freshness, in either merge order.
func chooseRoutingWindow(incoming, previous RoutingQuotaWindow, incomingBase, previousBase time.Time, exists bool) routingWindowChoice {
	if !exists {
		return routingWindowChoice{replace: true}
	}
	exhausted := func(w RoutingQuotaWindow) bool { return w.RemainingFraction != nil && *w.RemainingFraction == 0 }
	known := func(w RoutingQuotaWindow) bool { return w.RemainingFraction != nil || w.healthyStatus }
	if !known(incoming) && known(previous) && routingEvidenceWithinWindow(previous.observedAt, previous.ResetAt, incoming.observedAt) && incoming.ResetAt.After(previous.observedAt) && routingEvidenceWithinWindow(incomingBase, incoming.ResetAt, previous.observedAt) &&
		(previous.ResetAt.IsZero() || incomingBase.After(previousBase)) {
		return routingWindowChoice{resetAt: incoming.ResetAt, resetObservedAt: incomingBase}
	}
	if known(incoming) && !known(previous) && routingEvidenceWithinWindow(incoming.observedAt, incoming.ResetAt, previous.observedAt) && (incoming.ResetAt.IsZero() || previousBase.After(incomingBase)) && previous.ResetAt.After(incoming.observedAt) && routingEvidenceWithinWindow(previousBase, previous.ResetAt, incoming.observedAt) {
		return routingWindowChoice{replace: true, resetAt: previous.ResetAt, resetObservedAt: previousBase}
	}
	if exhausted(incoming) && incoming.ResetAt.IsZero() && previous.ResetAt.After(incoming.observedAt) && routingEvidenceWithinWindow(previousBase, previous.ResetAt, incoming.observedAt) {
		if incoming.observedAt.After(previous.observedAt) {
			return routingWindowChoice{exhaustionAt: incoming.observedAt}
		}
		return routingWindowChoice{}
	}
	if exhausted(previous) && previous.ResetAt.IsZero() && incoming.ResetAt.After(previous.observedAt) && routingEvidenceWithinWindow(incomingBase, incoming.ResetAt, previous.observedAt) {
		return routingWindowChoice{replace: true, exhaustionAt: previous.observedAt}
	}
	// Healthy usage also inherits applicable metadata, in either merge order.
	if known(incoming) && !exhausted(incoming) && incoming.ResetAt.IsZero() && !incoming.observedAt.Before(previous.observedAt) && previous.ResetAt.After(incoming.observedAt) && routingEvidenceWithinWindow(previousBase, previous.ResetAt, incoming.observedAt) {
		return routingWindowChoice{replace: true, resetAt: previous.ResetAt, resetObservedAt: previousBase}
	}
	if known(previous) && !exhausted(previous) && previous.ResetAt.IsZero() && previous.observedAt.After(incoming.observedAt) && incoming.ResetAt.After(previous.observedAt) && routingEvidenceWithinWindow(incomingBase, incoming.ResetAt, previous.observedAt) {
		return routingWindowChoice{resetAt: incoming.ResetAt, resetObservedAt: incomingBase}
	}
	freshIncoming := known(incoming) && routingEvidenceWithinWindow(incoming.observedAt, incoming.ResetAt, previous.observedAt)
	freshPrevious := known(previous) && routingEvidenceWithinWindow(previous.observedAt, previous.ResetAt, incoming.observedAt)
	if !freshIncoming && freshPrevious || incoming.observedAt.Before(previous.observedAt) && !(freshIncoming && !freshPrevious) {
		return routingWindowChoice{}
	}
	return routingWindowChoice{replace: true}
}

func (q *QuotaState) retainRoutingExhaustion(component string, at time.Time) bool {
	if at.IsZero() || !at.After(q.poolObservedAt[component+"Exhaustion-Receipt"]) {
		return false
	}
	if q.poolObservedAt == nil {
		q.poolObservedAt = make(map[string]time.Time)
	}
	q.poolObservedAt[component+"Exhaustion-Receipt"] = at
	if at.After(q.ObservedAt) {
		q.ObservedAt = at
	}
	return true
}

// Normalized sources use the same choice as native adapters, including reset
// inheritance and the independent receipt of a newer exhaustion observation.
func mergeRoutingWindowEvidence(incoming, previous RoutingQuotaWindow) (winner, loser RoutingQuotaWindow) {
	choice := chooseRoutingWindow(incoming, previous, routingWindowResetReceipt(incoming), routingWindowResetReceipt(previous), true)
	winner, loser = previous, incoming
	if choice.replace {
		winner, loser = incoming, previous
	}
	if !choice.resetAt.IsZero() {
		winner.ResetAt = choice.resetAt
		winner.resetObservedAt = choice.resetObservedAt
	}
	if choice.exhaustionAt.After(winner.observedAt) {
		zero := 0.0
		winner.RemainingFraction = &zero
		winner.healthyStatus = false
		winner.observedAt = choice.exhaustionAt
	}
	return winner, loser
}

// Metadata receipts anchor relative resets; later exhaustion has its own receipt.
// Both native adapters retain these times identically.
func routingQuotaComponentAt(q QuotaState, component string) time.Time {
	if at, ok := q.poolObservedAt[component]; ok {
		return at
	}
	return q.ObservedAt
}

func routingQuotaWindowAt(q QuotaState, component string) time.Time {
	at := routingQuotaComponentAt(q, component)
	if fresh := q.poolObservedAt[component+"Exhaustion-Receipt"]; fresh.After(at) {
		return fresh
	}
	return at
}

// Replace only this window's signals and proof receipts. Provider adapters
// choose the evidence and encode reset metadata; storage has no vendor rules.
func (q *QuotaState) replaceRoutingWindow(src QuotaState, component string, exhaustionAt time.Time, matches func(string) bool) {
	if q.Signals == nil {
		q.Signals = make(map[string]string)
	}
	if q.poolObservedAt == nil {
		q.poolObservedAt = make(map[string]time.Time)
	}
	for key := range q.Signals {
		if matches(key) {
			delete(q.Signals, key)
		}
	}
	for key, value := range src.Signals {
		if matches(key) {
			q.Signals[key] = value
		}
	}
	at := routingQuotaComponentAt(src, component)
	q.poolObservedAt[component] = at
	for _, name := range []string{"Reset", "Duration"} {
		q.poolObservedAt[component+name+"-Receipt"] = routingQuotaMetadataReceipt(src, component, name)
	}
	delete(q.poolObservedAt, component+"Exhaustion-Receipt")
	if exhaustionAt.After(at) {
		q.poolObservedAt[component+"Exhaustion-Receipt"] = exhaustionAt
	}
	successKey := component + "Confirmed-Success"
	delete(q.poolObservedAt, successKey)
	if successAt := src.poolObservedAt[successKey]; successAt.Equal(at) {
		q.poolObservedAt[successKey] = successAt
	}
	latest := routingQuotaWindowAt(src, component)
	if exhaustionAt.After(latest) {
		latest = exhaustionAt
	}
	if latest.After(q.ObservedAt) {
		q.ObservedAt = latest
	}
	q.observationModel, q.observationRouteModel = src.observationModel, src.observationRouteModel
}

// Window metadata can arrive without usage. Its own receipt controls metadata
// freshness, while the component receipt continues to control usage freshness.
func routingQuotaMetadataReceipt(q QuotaState, component, name string) time.Time {
	if at, ok := q.poolObservedAt[component+name+"-Receipt"]; ok {
		return at
	}
	return routingQuotaComponentAt(q, component)
}

func routingWindowResetReceipt(w RoutingQuotaWindow) time.Time {
	if !w.resetObservedAt.IsZero() {
		return w.resetObservedAt
	}
	return w.observedAt
}

func (q *QuotaState) recordRoutingMetadataReceipt(component, name string, at time.Time) {
	if q.poolObservedAt == nil {
		q.poolObservedAt = make(map[string]time.Time)
	}
	q.poolObservedAt[component+name+"-Receipt"] = at
}
