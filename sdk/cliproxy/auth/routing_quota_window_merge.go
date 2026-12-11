package auth

import "time"

// A fresh usage observation and its reset metadata can arrive separately.
// Choose one atomic window while retaining later proof of exhaustion, without
// changing the receipt that anchors relative resets.
func chooseRoutingWindow(incoming, previous RoutingQuotaWindow, incomingBase, previousBase time.Time, exists bool) (replace bool, exhaustionAt time.Time) {
	if !exists {
		return true, time.Time{}
	}
	exhausted := func(w RoutingQuotaWindow) bool { return w.RemainingFraction != nil && *w.RemainingFraction == 0 }
	if exhausted(incoming) && incoming.ResetAt.IsZero() && previous.ResetAt.After(incoming.observedAt) && routingEvidenceWithinWindow(previousBase, previous.ResetAt, incoming.observedAt) {
		if incoming.observedAt.After(previous.observedAt) {
			return false, incoming.observedAt
		}
		return false, time.Time{}
	}
	if exhausted(previous) && previous.ResetAt.IsZero() && incoming.ResetAt.After(previous.observedAt) && routingEvidenceWithinWindow(incomingBase, incoming.ResetAt, previous.observedAt) {
		return true, previous.observedAt
	}
	known := func(w RoutingQuotaWindow) bool { return w.RemainingFraction != nil || w.healthyStatus }
	freshIncoming := known(incoming) && routingEvidenceWithinWindow(incoming.observedAt, incoming.ResetAt, previous.observedAt)
	freshPrevious := known(previous) && routingEvidenceWithinWindow(previous.observedAt, previous.ResetAt, incoming.observedAt)
	if !freshIncoming && freshPrevious || incoming.observedAt.Before(previous.observedAt) && !(freshIncoming && !freshPrevious) {
		return false, time.Time{}
	}
	return true, time.Time{}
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
