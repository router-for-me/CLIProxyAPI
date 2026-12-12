package util

import (
	"slices"
	"time"
)

// QuotaResetObservation keeps the deadline advertised by an original response.
type QuotaResetObservation struct{ ObservedAt, ResetAt time.Time }

func (o QuotaResetObservation) Equal(other QuotaResetObservation) bool {
	return o.ObservedAt.Equal(other.ObservedAt) && o.ResetAt.Equal(other.ResetAt)
}

// MergeQuotaResetHistory returns an independent, ordered set of observations
// within the history lifetime. Equal receipts use the furthest deadline.
// Receipts never advance usage freshness.
func MergeQuotaResetHistory(latest time.Time, maxAge time.Duration, histories ...[]QuotaResetObservation) []QuotaResetObservation {
	var out []QuotaResetObservation
	for _, history := range histories {
		for _, o := range history {
			if !o.ObservedAt.IsZero() && !o.ResetAt.IsZero() && !o.ObservedAt.After(latest) && (maxAge <= 0 || latest.Sub(o.ObservedAt) < maxAge) {
				out = append(out, o)
			}
		}
	}
	slices.SortFunc(out, func(a, b QuotaResetObservation) int {
		if c := a.ObservedAt.Compare(b.ObservedAt); c != 0 {
			return c
		}
		return b.ResetAt.Compare(a.ResetAt)
	})
	return slices.CompactFunc(out, func(a, b QuotaResetObservation) bool { return a.ObservedAt.Equal(b.ObservedAt) })
}
