package util

import (
	"slices"
	"testing"
	"time"
)

func TestMergeQuotaResetHistory(t *testing.T) {
	latest := time.Date(2026, time.December, 12, 0, 0, 0, 0, time.UTC)
	age := 45 * time.Minute
	frame := func(delta time.Duration) QuotaResetObservation {
		return QuotaResetObservation{ObservedAt: latest.Add(delta), ResetAt: latest.Add(time.Hour)}
	}
	recent, older := frame(-time.Minute), frame(-2*time.Minute)
	first := []QuotaResetObservation{recent, frame(-age), older, {}}
	second := []QuotaResetObservation{frame(time.Second), recent, frame(0), frame(-age - time.Second)}
	got := MergeQuotaResetHistory(latest, age, first, second)
	want := []QuotaResetObservation{older, recent, frame(0)}
	if !slices.EqualFunc(got, want, QuotaResetObservation.Equal) {
		t.Fatalf("history=%v want=%v", got, want)
	}
	got[0] = frame(0)
	if !first[0].Equal(recent) || !first[2].Equal(older) || !second[1].Equal(recent) {
		t.Fatal("merging or mutating output changed an input history")
	}
}
