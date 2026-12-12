package auth

import (
	"slices"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

type routingWindowChoice struct {
	replace         bool
	clearReset      bool
	exhaustionAt    time.Time
	resetAt         time.Time
	resetObservedAt time.Time
	evidenceHistory []util.QuotaWindowEvidence
	windowStartedAt time.Time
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
	choice.evidenceHistory = util.MergeQuotaWindowHistory(latest, 2*routingQuotaMaxAge, routingWindowHistory(incoming), routingWindowHistory(previous))
	if len(choice.evidenceHistory) == 0 {
		choice.clearReset = !winner.ResetAt.IsZero()
		return choice
	}
	if winner.RemainingFraction == nil && !winner.healthyStatus {
		for _, o := range choice.evidenceHistory {
			if !o.ResetAt.IsZero() {
				choice.resetAt, choice.resetObservedAt = o.ResetAt, o.ObservedAt
			}
		}
		choice.clearReset = choice.resetAt.IsZero() && !winner.ResetAt.IsZero()
		return choice
	}
	replayed := replayRoutingWindowHistory(choice.evidenceHistory, usageAt)
	replayed.replace, replayed.exhaustionAt = choice.replace, choice.exhaustionAt
	replayed.clearReset = replayed.resetAt.IsZero() && !winner.ResetAt.IsZero()
	return replayed
}

// Replay metadata against an original receipt without replacing its usage.
func replayRoutingWindowHistory(history []util.QuotaWindowEvidence, usageAt time.Time) routingWindowChoice {
	choice := routingWindowChoice{evidenceHistory: history}
	for _, frame := range history {
		choice.observeRoutingReset(frame, usageAt)
	}
	return choice
}

// Both live-window merging and recovery use the same calendar transition.
// A counter keeps its original receipt and cannot cross into a later period.
func (choice *routingWindowChoice) observeRoutingReset(frame util.QuotaWindowEvidence, usageAt time.Time) {
	if frame.ResetAt.IsZero() {
		return
	}
	choice.resetObservedAt = frame.ObservedAt
	if !frame.ObservedAt.After(usageAt) {
		choice.resetAt = time.Time{}
		if routingEvidenceWithinAge(frame.ObservedAt, usageAt) && frame.ResetAt.After(usageAt) {
			choice.resetAt = frame.ResetAt
		}
		return
	}
	if !choice.resetAt.IsZero() && !frame.ObservedAt.Before(choice.resetAt) && choice.windowStartedAt.IsZero() {
		choice.windowStartedAt = choice.resetAt
	}
	choice.resetAt = time.Time{}
	if frame.ResetAt.After(usageAt) {
		choice.resetAt = frame.ResetAt
	}
}

func routingWindowHistory(w RoutingQuotaWindow) []util.QuotaWindowEvidence {
	if len(w.evidenceHistory) > 0 {
		return w.evidenceHistory
	}
	var out []util.QuotaWindowEvidence
	durationAt := w.durationObservedAt
	if durationAt.IsZero() {
		durationAt = w.observedAt
	}
	usage := util.QuotaWindowEvidence{ObservedAt: w.observedAt, HealthyStatus: w.healthyStatus}
	if durationAt.Equal(w.observedAt) {
		usage.PeriodSeconds = w.PeriodSeconds
	}
	if w.RemainingFraction != nil {
		usage.HasUsage, usage.RemainingFraction = true, *w.RemainingFraction
	}
	if routingWindowResetReceipt(w).Equal(w.observedAt) {
		usage.ResetAt = w.ResetAt
	}
	if usage.HasUsage || usage.HealthyStatus || usage.PeriodSeconds > 0 || !usage.ResetAt.IsZero() {
		out = append(out, usage)
	}
	if !w.ResetAt.IsZero() && !routingWindowResetReceipt(w).Equal(w.observedAt) {
		out = append(out, util.QuotaWindowEvidence{ObservedAt: routingWindowResetReceipt(w), ResetAt: w.ResetAt})
	}
	if w.PeriodSeconds > 0 && !durationAt.Equal(w.observedAt) {
		out = append(out, util.QuotaWindowEvidence{ObservedAt: durationAt, PeriodSeconds: w.PeriodSeconds})
	}
	return util.MergeQuotaWindowHistory(routingWindowMetadataAt(w), 2*routingQuotaMaxAge, out)
}

func routingWindowMetadataAt(w RoutingQuotaWindow) time.Time {
	at := routingWindowResetReceipt(w)
	for _, candidate := range []time.Time{w.observedAt, w.durationObservedAt} {
		if candidate.After(at) {
			at = candidate
		}
	}
	for _, o := range w.evidenceHistory {
		if o.ObservedAt.After(at) {
			at = o.ObservedAt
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
	winner.windowStartedAt = choice.windowStartedAt
	winner.evidenceHistory = choice.evidenceHistory
	if loser.durationObservedAt.After(winner.durationObservedAt) {
		winner.durationObservedAt = loser.durationObservedAt
	}

	if choice.clearReset {
		winner.ResetAt = time.Time{}
		winner.resetObservedAt = choice.resetObservedAt
		winner.evidenceHistory = choice.evidenceHistory
	}
	if !choice.resetAt.IsZero() {
		winner.ResetAt = choice.resetAt
		winner.resetObservedAt = choice.resetObservedAt
		winner.evidenceHistory = choice.evidenceHistory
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

// Replace only this window's signals and original evidence. Provider adapters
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
	q.recordRoutingWindowHistory(component, routingQuotaWindowHistory(src, component))
	q.poolObservedAt[component+"Window-Boundary"] = src.poolObservedAt[component+"Window-Boundary"]
	for _, name := range []string{"Reset", "Duration"} {
		q.poolObservedAt[component+name+"-Receipt"] = routingQuotaMetadataReceipt(src, component, name)
	}
	delete(q.poolObservedAt, component+"Exhaustion-Receipt")
	if exhaustionAt.After(at) {
		q.poolObservedAt[component+"Exhaustion-Receipt"] = exhaustionAt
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

func retainRoutingWindowState(dst *QuotaState, src *QuotaState, component string, choice routingWindowChoice) bool {
	target := dst
	if choice.replace {
		target = src
	}
	if choice.windowStartedAt.Equal(target.poolObservedAt[component+"Window-Boundary"]) && slices.EqualFunc(routingQuotaWindowHistory(*target, component), choice.evidenceHistory, util.QuotaWindowEvidence.Equal) {
		return false
	}
	if target == src {
		*src = src.Clone()
	}
	if target.poolObservedAt == nil {
		target.poolObservedAt = make(map[string]time.Time)
	}
	target.recordRoutingWindowHistory(component, choice.evidenceHistory)
	target.poolObservedAt[component+"Window-Boundary"] = choice.windowStartedAt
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
	return true
}

// Later periods cannot extend a refusal. Retain the original usage and its first
// recovery deadline, while keeping history available for late corrections.
func replayRoutingDenialWindow(w RoutingQuotaWindow, replayed routingWindowChoice) RoutingQuotaWindow {
	w.ResetAt, w.resetObservedAt, w.evidenceHistory = replayed.resetAt, replayed.resetObservedAt, replayed.evidenceHistory
	if !replayed.windowStartedAt.IsZero() {
		w.ResetAt = replayed.windowStartedAt
	}
	w.windowStartedAt = time.Time{}
	return w
}
