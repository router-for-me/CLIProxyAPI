package util

import (
	"cmp"
	"slices"
	"time"
)

// QuotaWindowEvidence retains original counters and metadata with their receipt.
// HasUsage distinguishes a numeric counter from a metadata-only observation.
type QuotaWindowEvidence struct {
	ObservedAt, ResetAt time.Time
	PeriodSeconds       int64
	HasUsage            bool
	RemainingFraction   float64
	HealthyStatus       bool
	// Successful records a completed inference with usable quota at this receipt.
	Successful bool
}

func (o QuotaWindowEvidence) Equal(other QuotaWindowEvidence) bool {
	return o.ObservedAt.Equal(other.ObservedAt) && o.ResetAt.Equal(other.ResetAt) && o.PeriodSeconds == other.PeriodSeconds && o.HasUsage == other.HasUsage && o.RemainingFraction == other.RemainingFraction && o.HealthyStatus == other.HealthyStatus && o.Successful == other.Successful
}

// MergeQuotaWindowHistory returns an independent ordered set within the history
// lifetime. Equal receipts prefer actual usage, then the furthest deadline.
// Retaining metadata never advances usage freshness.
func MergeQuotaWindowHistory(latest time.Time, maxAge time.Duration, histories ...[]QuotaWindowEvidence) []QuotaWindowEvidence {
	var out []QuotaWindowEvidence
	for _, history := range histories {
		for _, o := range history {
			if !o.ObservedAt.IsZero() && (o.HasUsage || o.HealthyStatus || !o.ResetAt.IsZero() || o.PeriodSeconds > 0) && !o.ObservedAt.After(latest) && (maxAge <= 0 || latest.Sub(o.ObservedAt) < maxAge) {
				out = append(out, o)
			}
		}
	}
	slices.SortFunc(out, func(a, b QuotaWindowEvidence) int {
		if c := a.ObservedAt.Compare(b.ObservedAt); c != 0 {
			return c
		}
		if a.HasUsage != b.HasUsage {
			if a.HasUsage {
				return -1
			}
			return 1
		}
		if c := b.ResetAt.Compare(a.ResetAt); c != 0 {
			return c
		}
		if a.HealthyStatus != b.HealthyStatus {
			if a.HealthyStatus {
				return -1
			}
			return 1
		}
		if a.RemainingFraction < b.RemainingFraction {
			return -1
		}
		if a.RemainingFraction > b.RemainingFraction {
			return 1
		}
		return cmp.Compare(b.PeriodSeconds, a.PeriodSeconds)
	})
	// Recovery proof belongs to the receipt independently of which counter wins
	// an equal-receipt tie. Failed copies must not erase a successful inference.
	compact := out[:0]
	for _, frame := range out {
		if len(compact) > 0 && compact[len(compact)-1].ObservedAt.Equal(frame.ObservedAt) {
			compact[len(compact)-1].Successful = compact[len(compact)-1].Successful || frame.Successful
		} else {
			compact = append(compact, frame)
		}
	}
	return compact
}
