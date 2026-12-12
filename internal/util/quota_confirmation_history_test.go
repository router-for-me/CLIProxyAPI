package util

import (
	"slices"
	"testing"
	"time"
)

func TestMergeQuotaConfirmationTimes(t *testing.T) {
	latest := time.Date(2026, time.December, 12, 0, 0, 0, 0, time.UTC)
	age := 45 * time.Minute
	recent, older := latest.Add(-time.Minute), latest.Add(-2*time.Minute)
	first := []time.Time{recent, latest.Add(-age), older, time.Time{}}
	second := []time.Time{latest.Add(time.Second), recent, latest, latest.Add(-age - time.Second)}
	got := MergeQuotaConfirmationTimes(latest, age, first, second)
	want := []time.Time{older, recent, latest}
	if !slices.EqualFunc(got, want, time.Time.Equal) {
		t.Fatalf("receipts=%v want=%v", got, want)
	}
	got[0] = latest
	if !first[0].Equal(recent) || !first[2].Equal(older) || !second[1].Equal(recent) {
		t.Fatal("merging or mutating output changed an input history")
	}
}
