package auth

import (
	"slices"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

type routingWindowChoice struct {
	replace            bool
	clearReset         bool
	exhaustionAt       time.Time
	resetAt            time.Time
	resetObservedAt    time.Time
	resetProofAt       time.Time
	resetHistory       []util.QuotaResetObservation
	windowStartedAt    time.Time
	boundaryObservedAt time.Time
}

// Usage and reset-only metadata keep separate receipts. Metadata cannot advance
// usage freshness, in either merge order. A deadline after the usage receipt
// may already have elapsed when its metadata arrives and must still release it.
func chooseRoutingWindow(incoming, previous RoutingQuotaWindow, incomingBase, previousBase time.Time, exists bool) routingWindowChoice {
	choice := chooseRoutingWindowEvidence(incoming, previous, incomingBase, previousBase, exists)
	winner := previous
	if choice.replace {
		winner = incoming
	}
	usageAt := winner.observedAt
	if choice.exhaustionAt.After(usageAt) {
		usageAt = choice.exhaustionAt
	}
	latest := routingWindowMetadataAt(incoming)
	if other := routingWindowMetadataAt(previous); other.After(latest) {
		latest = other
	}
	// A fresh usage may inherit a reset received up to one evidence lifetime
	// earlier. Keep two lifetimes so late fresh usage can reconstruct that seed.
	choice.resetHistory = util.MergeQuotaResetHistory(latest, 2*routingQuotaMaxAge, routingWindowResetHistory(incoming), routingWindowResetHistory(previous))
	if len(choice.resetHistory) == 0 {
		choice.clearReset = !winner.ResetAt.IsZero()
		return choice
	}
	choice.resetObservedAt = choice.resetHistory[len(choice.resetHistory)-1].ObservedAt
	if winner.RemainingFraction == nil && !winner.healthyStatus {
		choice.resetAt = choice.resetHistory[len(choice.resetHistory)-1].ResetAt
		choice.resetProofAt = choice.resetObservedAt
		return choice
	}
	var reset, proof, receipt time.Time
	for _, o := range choice.resetHistory {
		if !o.ObservedAt.After(usageAt) {
			reset, proof, receipt = time.Time{}, o.ObservedAt, o.ObservedAt
			if routingEvidenceWithinAge(o.ObservedAt, usageAt) && o.ResetAt.After(usageAt) {
				reset = o.ResetAt
			}
			continue
		}
		if !reset.IsZero() && !o.ObservedAt.Before(reset) {
			choice.windowStartedAt, choice.boundaryObservedAt = reset, receipt
			proof = o.ObservedAt
		} else if reset.IsZero() {
			proof = o.ObservedAt
		}
		reset, receipt = time.Time{}, o.ObservedAt
		if o.ResetAt.After(usageAt) {
			reset = o.ResetAt
		}
	}
	choice.resetAt, choice.resetProofAt = reset, proof
	choice.clearReset = reset.IsZero() && !winner.ResetAt.IsZero()
	return choice
}

func routingWindowResetHistory(w RoutingQuotaWindow) []util.QuotaResetObservation {
	if len(w.resetHistory) > 0 {
		return w.resetHistory
	}
	if !w.ResetAt.IsZero() {
		return []util.QuotaResetObservation{{ObservedAt: routingWindowResetReceipt(w), ResetAt: w.ResetAt}}
	}
	return nil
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
	if known(incoming) != known(previous) {
		return routingWindowChoice{replace: known(incoming)}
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
	winner.resetHistory = choice.resetHistory
	if loser.durationObservedAt.After(winner.durationObservedAt) {
		winner.durationObservedAt = loser.durationObservedAt
	}

	if choice.clearReset {
		winner.ResetAt = time.Time{}
		winner.resetObservedAt = choice.resetObservedAt
		winner.resetProofAt = time.Time{}
		winner.resetHistory = choice.resetHistory
	}
	if !choice.resetAt.IsZero() {
		winner.ResetAt = choice.resetAt
		winner.resetObservedAt = choice.resetObservedAt
		winner.resetProofAt = choice.resetProofAt
		winner.resetHistory = choice.resetHistory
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
	q.recordRoutingResetHistory(component, routingQuotaResetHistory(src, component))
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

func retainRoutingWindowState(dst *QuotaState, src *QuotaState, component string, choice routingWindowChoice) bool {
	target := dst
	if choice.replace {
		target = src
	}
	if choice.windowStartedAt.Equal(target.poolObservedAt[component+"Window-Boundary"]) && choice.boundaryObservedAt.Equal(target.poolObservedAt[component+"Window-Boundary-Receipt"]) && slices.EqualFunc(routingQuotaResetHistory(*target, component), choice.resetHistory, util.QuotaResetObservation.Equal) {
		return false
	}
	if target == src {
		*src = src.Clone()
	}
	if target.poolObservedAt == nil {
		target.poolObservedAt = make(map[string]time.Time)
	}
	target.recordRoutingResetHistory(component, choice.resetHistory)
	target.poolObservedAt[component+"Window-Boundary"] = choice.windowStartedAt
	target.poolObservedAt[component+"Window-Boundary-Receipt"] = choice.boundaryObservedAt
	return true
}

// Keep the contraction receipt after removing a superseded inherited deadline,
// so older raw snapshots cannot restore it during later reconciliation.
func clearRoutingWindowReset(dst *QuotaState, src *QuotaState, component string, choice routingWindowChoice) bool {
	if !choice.clearReset {
		return false
	}
	target := dst
	if choice.replace {
		*src = src.Clone()
		target = src
	}
	for _, suffix := range []string{"Reset", "Reset-At", "Reset-After-Seconds"} {
		delete(target.Signals, component+suffix)
	}
	target.recordRoutingMetadataReceipt(component, "Reset", choice.resetObservedAt)
	target.recordRoutingMetadataReceipt(component, "Reset-Proof", time.Time{})
	return true
}
