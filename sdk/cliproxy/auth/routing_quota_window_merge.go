package auth

import "time"

type routingWindowChoice struct {
	replace      bool
	exhaustionAt time.Time
	resetAt      time.Time
}

// Usage and reset-only metadata keep separate receipts. Unknown usage cannot
// recover an exhausted window or advance its freshness, in either merge order.
func chooseRoutingWindow(incoming, previous RoutingQuotaWindow, incomingBase, previousBase time.Time, exists bool) routingWindowChoice {
	if !exists {
		return routingWindowChoice{replace: true}
	}
	exhausted := func(w RoutingQuotaWindow) bool { return w.RemainingFraction != nil && *w.RemainingFraction == 0 }
	known := func(w RoutingQuotaWindow) bool { return w.RemainingFraction != nil || w.healthyStatus }
	if !known(incoming) && known(previous) && routingEvidenceWithinAge(previous.observedAt, incoming.observedAt) && incoming.ResetAt.After(previous.observedAt) && routingEvidenceWithinWindow(incomingBase, incoming.ResetAt, previous.observedAt) &&
		(previous.ResetAt.IsZero() || incomingBase.After(previousBase)) {
		return routingWindowChoice{resetAt: incoming.ResetAt}
	}
	if known(incoming) && !known(previous) && routingEvidenceWithinAge(incoming.observedAt, previous.observedAt) && incoming.ResetAt.IsZero() && previous.ResetAt.After(incoming.observedAt) && routingEvidenceWithinWindow(previousBase, previous.ResetAt, incoming.observedAt) {
		return routingWindowChoice{replace: true, resetAt: previous.ResetAt}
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
	choice := chooseRoutingWindow(incoming, previous, incoming.observedAt, previous.observedAt, true)
	winner, loser = previous, incoming
	if choice.replace {
		winner, loser = incoming, previous
	}
	if !choice.resetAt.IsZero() {
		winner.ResetAt = choice.resetAt
	}
	if choice.exhaustionAt.After(winner.observedAt) {
		zero := 0.0
		winner.RemainingFraction = &zero
		winner.healthyStatus = false
		winner.observedAt = choice.exhaustionAt
	}
	return winner, loser
}
