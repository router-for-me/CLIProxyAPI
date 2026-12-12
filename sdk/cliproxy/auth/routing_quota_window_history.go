package auth

import (
	"maps"
	"slices"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

func routingQuotaWindowHistory(q QuotaState, component string) []util.QuotaWindowEvidence {
	return q.windowHistory[component]
}

func (q *QuotaState) recordRoutingWindowHistory(component string, history []util.QuotaWindowEvidence) {
	if len(history) == 0 {
		delete(q.windowHistory, component)
		return
	}
	if q.windowHistory == nil {
		q.windowHistory = make(map[string][]util.QuotaWindowEvidence)
	}
	q.windowHistory[component] = slices.Clone(history)
}

func cloneRoutingWindowHistory(history map[string][]util.QuotaWindowEvidence) map[string][]util.QuotaWindowEvidence {
	out := maps.Clone(history)
	for key, frames := range out {
		out[key] = slices.Clone(frames)
	}
	return out
}

func sameRoutingWindowHistory(a, b QuotaState) bool {
	return maps.EqualFunc(a.windowHistory, b.windowHistory, func(x, y []util.QuotaWindowEvidence) bool {
		return slices.EqualFunc(x, y, util.QuotaWindowEvidence.Equal)
	})
}

// Embedded history may predate its enclosing response. Apply reset fences to
// original receipts as well, so a fresh response cannot revive retired evidence.
func routingHistoryAfter(history []util.QuotaWindowEvidence, at time.Time) []util.QuotaWindowEvidence {
	if at.IsZero() {
		return history
	}
	i := 0
	for i < len(history) && !history[i].ObservedAt.After(at) {
		i++
	}
	return history[i:]
}
