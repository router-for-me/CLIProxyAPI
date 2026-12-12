package util

import (
	"slices"
	"time"
)

// MergeQuotaConfirmationTimes returns an independent, ordered set of receipts
// within the evidence lifetime. Repeated confirmations never refresh usage.
func MergeQuotaConfirmationTimes(latest time.Time, maxAge time.Duration, histories ...[]time.Time) []time.Time {
	var out []time.Time
	for _, history := range histories {
		for _, at := range history {
			if !at.IsZero() && !at.After(latest) && (maxAge <= 0 || latest.Sub(at) < maxAge) {
				out = append(out, at)
			}
		}
	}
	slices.SortFunc(out, func(a, b time.Time) int { return a.Compare(b) })
	return slices.CompactFunc(out, time.Time.Equal)
}
