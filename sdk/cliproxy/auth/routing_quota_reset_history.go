package auth

import (
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

// Native history shares the timestamp store's cloning, scope remapping and
// equality rules. Keys retain original receipts; values retain their deadlines.
func routingQuotaResetHistory(q QuotaState, component string) []util.QuotaResetObservation {
	prefix := component + "Reset-Frame/"
	var out []util.QuotaResetObservation
	for key, reset := range q.poolObservedAt {
		if strings.HasPrefix(key, prefix) {
			if n, err := strconv.ParseInt(strings.TrimPrefix(key, prefix), 10, 64); err == nil {
				out = append(out, util.QuotaResetObservation{ObservedAt: time.Unix(0, n), ResetAt: reset})
			}
		}
	}
	slices.SortFunc(out, func(a, b util.QuotaResetObservation) int { return a.ObservedAt.Compare(b.ObservedAt) })
	return out
}

func (q *QuotaState) recordRoutingResetHistory(component string, history []util.QuotaResetObservation) {
	prefix := component + "Reset-Frame/"
	for key := range q.poolObservedAt {
		if strings.HasPrefix(key, prefix) {
			delete(q.poolObservedAt, key)
		}
	}
	if len(history) > 0 && q.poolObservedAt == nil {
		q.poolObservedAt = make(map[string]time.Time)
	}
	for _, o := range history {
		q.poolObservedAt[prefix+strconv.FormatInt(o.ObservedAt.UnixNano(), 10)] = o.ResetAt
	}
}
