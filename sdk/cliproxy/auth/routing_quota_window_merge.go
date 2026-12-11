package auth

import "time"

type routingWindowChoice struct {
	replace            bool
	exhaustionAt       time.Time
	resetAt            time.Time
	resetObservedAt    time.Time
	resetProofAt       time.Time
	windowStartedAt    time.Time
	boundaryObservedAt time.Time
}

// Usage and reset-only metadata keep separate receipts. Metadata cannot advance
// usage freshness, in either merge order. A deadline after the usage receipt
// may already have elapsed when its metadata arrives and must still release it.
func chooseRoutingWindow(incoming, previous RoutingQuotaWindow, incomingBase, previousBase time.Time, exists bool) routingWindowChoice {
	boundary, boundaryReceipt := incoming.windowStartedAt, incoming.boundaryObservedAt
	if previous.windowStartedAt.After(boundary) || previous.windowStartedAt.Equal(boundary) && previous.boundaryObservedAt.After(boundaryReceipt) {
		boundary, boundaryReceipt = previous.windowStartedAt, previous.boundaryObservedAt
	}
	// A new period's reset does not belong to usage received before its start.
	// Retain the boundary even when the previous window itself is replaced.
	for _, pair := range [][2]RoutingQuotaWindow{{previous, incoming}, {incoming, previous}} {
		old, next := pair[0], pair[1]
		// A deadline predating a retained contraction cannot infer a later boundary.
		if routingWindowResetReceipt(old).Before(boundaryReceipt) {
			continue
		}
		nextAt := routingWindowMetadataAt(next)
		if !old.ResetAt.IsZero() && !old.ResetAt.After(nextAt) && (next.ResetAt.IsZero() || next.ResetAt.After(old.ResetAt)) && old.ResetAt.After(boundary) {
			boundary, boundaryReceipt = old.ResetAt, routingWindowResetReceipt(old)
		}
	}
	if routingWindowCorrectsBoundary(incoming, boundary, boundaryReceipt) || routingWindowCorrectsBoundary(previous, boundary, boundaryReceipt) {
		boundary, boundaryReceipt = time.Time{}, time.Time{}
	}
	choice := chooseRoutingWindowEvidence(incoming, previous, incomingBase, previousBase, exists)
	// Late confirmations can add an earlier correction proof without moving
	// the latest metadata receipt backwards or replacing the usage.
	if incoming.ResetAt.Equal(previous.ResetAt) && !incoming.ResetAt.IsZero() {
		winner := previous
		if choice.replace {
			winner = incoming
		}
		proof := routingWindowResetProof(incoming)
		if routingWindowResetProof(previous).Before(proof) {
			proof = routingWindowResetProof(previous)
		}
		if proof.Before(routingWindowResetProof(winner)) || incomingBase.After(previousBase) && !choice.replace || previousBase.After(incomingBase) && choice.replace {
			choice.resetAt = winner.ResetAt
			choice.resetProofAt = proof
			choice.resetObservedAt = incomingBase
			if previousBase.After(choice.resetObservedAt) {
				choice.resetObservedAt = previousBase
			}
		}
	}
	choice.windowStartedAt, choice.boundaryObservedAt = boundary, boundaryReceipt
	return choice
}

func routingWindowCorrectsBoundary(w RoutingQuotaWindow, boundary, boundaryReceipt time.Time) bool {
	// An explicit corrected deadline is stronger than an inferred period start.
	return !boundary.IsZero() && w.observedAt.Before(boundary) && w.ResetAt.After(boundary) &&
		routingWindowResetProof(w).Before(boundary) && routingWindowResetProof(w).After(boundaryReceipt)
}

func routingWindowMetadataAt(w RoutingQuotaWindow) time.Time {
	at := routingWindowResetReceipt(w)
	for _, candidate := range []time.Time{w.observedAt, w.durationObservedAt} {
		if candidate.After(at) {
			at = candidate
		}
	}
	return at
}

func chooseRoutingWindowEvidence(incoming, previous RoutingQuotaWindow, incomingBase, previousBase time.Time, exists bool) routingWindowChoice {
	if !exists {
		return routingWindowChoice{replace: true}
	}
	exhausted := func(w RoutingQuotaWindow) bool { return w.RemainingFraction != nil && *w.RemainingFraction == 0 }
	known := func(w RoutingQuotaWindow) bool { return w.RemainingFraction != nil || w.healthyStatus }
	if !known(incoming) && known(previous) && incoming.ResetAt.After(previous.observedAt) && routingEvidenceWithinAge(incomingBase, previous.observedAt) &&
		(previous.ResetAt.IsZero() || incomingBase.After(previousBase)) {
		return routingWindowChoice{resetAt: incoming.ResetAt, resetObservedAt: incomingBase, resetProofAt: routingResetCorrectionProof(previous, incoming)}
	}
	if known(incoming) && !known(previous) && (incoming.ResetAt.IsZero() || previousBase.After(incomingBase)) && previous.ResetAt.After(incoming.observedAt) && routingEvidenceWithinAge(previousBase, incoming.observedAt) {
		return routingWindowChoice{replace: true, resetAt: previous.ResetAt, resetObservedAt: previousBase, resetProofAt: routingResetCorrectionProof(incoming, previous)}
	}
	if exhausted(incoming) && incoming.ResetAt.IsZero() && previous.ResetAt.After(incoming.observedAt) && routingEvidenceWithinAge(previousBase, incoming.observedAt) {
		if incoming.observedAt.After(previous.observedAt) {
			return routingWindowChoice{exhaustionAt: incoming.observedAt}
		}
		return routingWindowChoice{}
	}
	if exhausted(previous) && previous.ResetAt.IsZero() && incoming.ResetAt.After(previous.observedAt) && routingEvidenceWithinAge(incomingBase, previous.observedAt) {
		return routingWindowChoice{replace: true, exhaustionAt: previous.observedAt}
	}
	// Healthy usage also inherits applicable metadata, in either merge order.
	if known(incoming) && !exhausted(incoming) && incoming.ResetAt.IsZero() && !incoming.observedAt.Before(previous.observedAt) && previous.ResetAt.After(incoming.observedAt) && routingEvidenceWithinAge(previousBase, incoming.observedAt) {
		return routingWindowChoice{replace: true, resetAt: previous.ResetAt, resetObservedAt: previousBase, resetProofAt: routingResetCorrectionProof(incoming, previous)}
	}
	if known(previous) && !exhausted(previous) && previous.ResetAt.IsZero() && previous.observedAt.After(incoming.observedAt) && incoming.ResetAt.After(previous.observedAt) && routingEvidenceWithinAge(incomingBase, previous.observedAt) {
		return routingWindowChoice{resetAt: incoming.ResetAt, resetObservedAt: incomingBase, resetProofAt: routingResetCorrectionProof(previous, incoming)}
	}
	if !known(incoming) && known(previous) {
		return routingWindowChoice{}
	}
	if known(incoming) && !known(previous) {
		return routingWindowChoice{replace: true}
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
	winner.windowStartedAt, winner.boundaryObservedAt = choice.windowStartedAt, choice.boundaryObservedAt
	if loser.durationObservedAt.After(winner.durationObservedAt) {
		winner.durationObservedAt = loser.durationObservedAt
	}

	if !choice.resetAt.IsZero() {
		winner.ResetAt = choice.resetAt
		winner.resetObservedAt = choice.resetObservedAt
		winner.resetProofAt = choice.resetProofAt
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
	q.poolObservedAt[component+"Window-Boundary"] = src.poolObservedAt[component+"Window-Boundary"]
	q.poolObservedAt[component+"Window-Boundary-Receipt"] = src.poolObservedAt[component+"Window-Boundary-Receipt"]
	for _, name := range []string{"Reset", "Reset-Proof", "Duration"} {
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
	if name == "Reset-Proof" {
		return routingQuotaMetadataReceipt(q, component, "Reset")
	}
	return routingQuotaComponentAt(q, component)
}

func routingWindowResetProof(w RoutingQuotaWindow) time.Time {
	if !w.resetProofAt.IsZero() {
		return w.resetProofAt
	}
	return routingWindowResetReceipt(w)
}

// A correction before the existing deadline keeps the same usage window alive.
func routingResetCorrectionProof(usage, metadata RoutingQuotaWindow) time.Time {
	if usage.ResetAt.Equal(metadata.ResetAt) || usage.ResetAt.After(routingWindowResetProof(metadata)) && !routingWindowResetProof(usage).Equal(usage.observedAt) {
		return routingWindowResetProof(usage)
	}
	return routingWindowResetProof(metadata)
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

func retainRoutingWindowBoundary(dst *QuotaState, src *QuotaState, component string, choice routingWindowChoice) bool {
	target := dst
	if choice.replace {
		target = src
	}
	if choice.windowStartedAt.Equal(target.poolObservedAt[component+"Window-Boundary"]) && choice.boundaryObservedAt.Equal(target.poolObservedAt[component+"Window-Boundary-Receipt"]) {
		return false
	}
	if target == src {
		*src = src.Clone()
	}
	if target.poolObservedAt == nil {
		target.poolObservedAt = make(map[string]time.Time)
	}
	target.poolObservedAt[component+"Window-Boundary"] = choice.windowStartedAt
	target.poolObservedAt[component+"Window-Boundary-Receipt"] = choice.boundaryObservedAt
	return true
}
