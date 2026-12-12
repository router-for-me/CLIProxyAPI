package auth

import (
	"slices"
	"strconv"
	"strings"
	"time"
)

// Native confirmations share the timestamp store's cloning, scope remapping and
// equality rules. Their lifetime is bounded by the quota evidence lifetime.
func routingQuotaConfirmations(q QuotaState, component string) []time.Time {
	var out []time.Time
	for key, at := range q.poolObservedAt {
		if strings.HasPrefix(key, component+"Reset-Confirmation/") {
			out = append(out, at)
		}
	}
	slices.SortFunc(out, func(a, b time.Time) int { return a.Compare(b) })
	return out
}

func (q *QuotaState) recordRoutingConfirmations(component string, receipts []time.Time) {
	prefix := component + "Reset-Confirmation/"
	for key := range q.poolObservedAt {
		if strings.HasPrefix(key, prefix) {
			delete(q.poolObservedAt, key)
		}
	}
	if len(receipts) > 0 && q.poolObservedAt == nil {
		q.poolObservedAt = make(map[string]time.Time)
	}
	for _, at := range receipts {
		q.poolObservedAt[prefix+strconv.FormatInt(at.UnixNano(), 10)] = at
	}
}
