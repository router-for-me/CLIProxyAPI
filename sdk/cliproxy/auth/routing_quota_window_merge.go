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
	resetConfirmations []time.Time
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
		if !old.ResetAt.IsZero() && !old.ResetAt.After(nextAt) && (next.ResetAt.IsZero() || next.ResetAt.After(old.ResetAt)) && (old.ResetAt.After(boundary) || old.ResetAt.Equal(boundary) && routingWindowResetReceipt(old).After(boundaryReceipt)) {
			boundary, boundaryReceipt = old.ResetAt, routingWindowResetReceipt(old)
		}
	}
	if routingWindowCorrectsBoundary(incoming, boundary, boundaryReceipt) || routingWindowCorrectsBoundary(previous, boundary, boundaryReceipt) {
		boundary, boundaryReceipt = time.Time{}, time.Time{}
	}
	choice := chooseRoutingWindowEvidence(incoming, previous, incomingBase, previousBase, exists)
	// Metadata can be newer than either usage, or arrive before usage exists.
	winner, metadata := previous, incoming
	winnerBase, metadataBase := previousBase, incomingBase
	if choice.replace {
		winner, metadata = incoming, previous
		winnerBase, metadataBase = incomingBase, previousBase
	}
	usageAt := winner.observedAt
	if choice.exhaustionAt.After(usageAt) {
		usageAt = choice.exhaustionAt
	}
	if metadata.ResetAt.After(usageAt) && !metadataBase.Before(boundaryReceipt) && routingEvidenceWithinAge(metadataBase, usageAt) && (winner.ResetAt.IsZero() || metadataBase.After(winnerBase)) {
		choice.resetAt, choice.resetObservedAt = metadata.ResetAt, metadataBase
		choice.resetProofAt = routingResetCorrectionProof(winner, metadata)
	}
	// A newer contraction can invalidate an inherited deadline even when its
	// replacement belongs to a period preceding the selected usage.
	if !metadata.ResetAt.IsZero() && !metadata.ResetAt.After(usageAt) && metadataBase.After(boundaryReceipt) && (winner.ResetAt.IsZero() || metadataBase.After(winnerBase) && metadata.ResetAt.Before(winner.ResetAt)) {
		boundary, boundaryReceipt = metadata.ResetAt, metadataBase
	}
	if !winner.ResetAt.IsZero() && winnerBase.Before(boundaryReceipt) && !usageAt.Before(boundary) && choice.resetAt.IsZero() {
		choice.clearReset = true
		choice.resetObservedAt = boundaryReceipt
	}
	// An earlier correction may arrive after the latest metadata. Fold its
	// continuity without replacing the latest deadline or a full usage proof.
	if winnerBase.After(metadataBase) && !winner.ResetAt.IsZero() && !metadata.ResetAt.IsZero() && !winner.ResetAt.Equal(metadata.ResetAt) &&
		metadataBase.After(boundaryReceipt) && !routingWindowHasUsageResetProof(winner) {
		proof := routingResetCorrectionProof(metadata, winner)
		if proof.Before(routingWindowResetProof(winner)) {
			choice.resetAt, choice.resetObservedAt, choice.resetProofAt = winner.ResetAt, winnerBase, proof
		}
	}
	// Late confirmations can add an earlier correction proof without moving
	// the latest metadata receipt backwards or replacing the usage.
	if incoming.ResetAt.Equal(previous.ResetAt) && !incoming.ResetAt.IsZero() {
		proof := routingWindowResetProof(incoming)
		if routingWindowHasUsageResetProof(winner) {
			// A full usage frame certifies this deadline anew; metadata-only
			// confirmations must not replace that proof with an older one.
			proof = routingWindowResetProof(winner)
		} else if routingWindowResetProof(previous).Before(proof) {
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
	// Keep later confirmations separately from the original full-frame
	// proof and latest receipt; an intervening contraction may arrive later.
	reset, proof, receipt := winner.ResetAt, routingWindowResetProof(winner), winnerBase
	if !choice.resetAt.IsZero() {
		reset, proof, receipt = choice.resetAt, choice.resetProofAt, choice.resetObservedAt
	}
	var confirmations []time.Time
	if !choice.clearReset {
		for _, w := range []RoutingQuotaWindow{incoming, previous} {
			for _, candidate := range append(routingWindowResetConfirmations(w), routingWindowResetProof(w)) {
				if (w.ResetAt.Equal(reset) || w.ResetAt.After(receipt)) && reset.After(candidate) && candidate.After(proof) {
					confirmations = append(confirmations, candidate)
				}
			}
		}
		confirmations = util.MergeQuotaConfirmationTimes(receipt, routingQuotaMaxAge, confirmations)
		if !slices.EqualFunc(confirmations, winner.resetConfirmations, time.Time.Equal) || !choice.resetAt.IsZero() {
			choice.resetAt, choice.resetProofAt, choice.resetObservedAt, choice.resetConfirmations = reset, proof, receipt, confirmations
		}
	}
	choice.windowStartedAt, choice.boundaryObservedAt = boundary, boundaryReceipt
	return choice
}

func routingWindowResetConfirmations(w RoutingQuotaWindow) []time.Time {
	out := append([]time.Time(nil), w.resetConfirmations...)
	if w.RemainingFraction == nil && !w.healthyStatus && !w.ResetAt.IsZero() {
		out = append(out, routingWindowResetReceipt(w))
	}
	return out
}

func routingWindowHasUsageResetProof(w RoutingQuotaWindow) bool {
	return (w.RemainingFraction != nil || w.healthyStatus) && routingWindowResetProof(w).Equal(w.observedAt)
}

func routingWindowCorrectsBoundary(w RoutingQuotaWindow, boundary, boundaryReceipt time.Time) bool {
	// An explicit corrected deadline is stronger than an inferred period start.
	if boundary.IsZero() || !w.observedAt.Before(boundary) || !w.ResetAt.After(boundary) {
		return false
	}
	for _, proof := range append(routingWindowResetConfirmations(w), routingWindowResetProof(w)) {
		if !proof.IsZero() && proof.Before(boundary) && !proof.Before(boundaryReceipt) {
			return true
		}
	}
	return false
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
	if loser.durationObservedAt.After(winner.durationObservedAt) {
		winner.durationObservedAt = loser.durationObservedAt
	}

	if choice.clearReset {
		winner.ResetAt = time.Time{}
		winner.resetObservedAt = choice.resetObservedAt
		winner.resetProofAt = time.Time{}
		winner.resetConfirmations = nil
	}
	if !choice.resetAt.IsZero() {
		winner.ResetAt = choice.resetAt
		winner.resetObservedAt = choice.resetObservedAt
		winner.resetProofAt = choice.resetProofAt
		winner.resetConfirmations = choice.resetConfirmations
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
	q.recordRoutingConfirmations(component, routingQuotaConfirmations(src, component))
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
	usageProof, metadataProof := routingWindowResetProof(usage), routingWindowResetProof(metadata)
	for _, confirmation := range routingWindowResetConfirmations(metadata) {
		if confirmation.After(usageProof) && confirmation.Before(usage.ResetAt) && confirmation.After(metadataProof) {
			metadataProof = confirmation
		}
	}
	// A confirmation received by the later usage receipt is independent proof
	// of the inherited deadline, even when its original full frame is older.
	if receipt := routingWindowResetReceipt(usage); !receipt.After(usage.observedAt) && receipt.After(usageProof) {
		usageProof = receipt
	}
	// A correction received before the full frame's deadline can continue it,
	// including a compacted chain that began earlier. After that deadline, an
	// older proof cannot undo the intervening full-frame contraction.
	continuous := routingWindowResetReceipt(metadata).Before(usage.ResetAt) || !metadataProof.Before(usageProof)
	if usage.ResetAt.Equal(metadata.ResetAt) || usage.ResetAt.After(metadataProof) && continuous {
		return usageProof
	}
	return metadataProof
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
	target.recordRoutingConfirmations(component, nil)
	return true
}
