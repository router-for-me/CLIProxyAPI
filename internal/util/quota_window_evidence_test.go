package util

import (
	"slices"
	"testing"
	"time"
)

func TestMergeQuotaWindowHistory(t *testing.T) {
	latest := time.Date(2026, time.December, 12, 0, 0, 0, 0, time.UTC)
	age := 45 * time.Minute
	frame := func(delta time.Duration) QuotaWindowEvidence {
		return QuotaWindowEvidence{ObservedAt: latest.Add(delta), ResetAt: latest.Add(time.Hour)}
	}
	recent, older := frame(-time.Minute), frame(-2*time.Minute)
	first := []QuotaWindowEvidence{recent, frame(-age), older, {}}
	second := []QuotaWindowEvidence{frame(time.Second), recent, frame(0), frame(-age - time.Second)}
	got := MergeQuotaWindowHistory(latest, age, first, second)
	want := []QuotaWindowEvidence{older, recent, frame(0)}
	if !slices.EqualFunc(got, want, QuotaWindowEvidence.Equal) {
		t.Fatalf("history=%v want=%v", got, want)
	}
	got[0] = frame(0)
	if !first[0].Equal(recent) || !first[2].Equal(older) || !second[1].Equal(recent) {
		t.Fatal("merging or mutating output changed an input history")
	}
}

func TestMergeQuotaWindowHistoryKeepsUsageWithoutReset(t *testing.T) {
	at := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	usage := QuotaWindowEvidence{ObservedAt: at, HasUsage: true, RemainingFraction: 0.25}
	metadata := QuotaWindowEvidence{ObservedAt: at.Add(time.Second), ResetAt: at.Add(time.Hour)}
	duration := QuotaWindowEvidence{ObservedAt: at.Add(2 * time.Second), PeriodSeconds: 18000}
	got := MergeQuotaWindowHistory(duration.ObservedAt, time.Minute, []QuotaWindowEvidence{duration, metadata, usage})
	if len(got) != 3 || !got[0].Equal(usage) || !got[1].Equal(metadata) || !got[2].Equal(duration) {
		t.Fatalf("lost original usage or metadata: %+v", got)
	}
	if retired := MergeQuotaWindowHistory(at.Add(time.Minute), time.Minute, got); len(retired) != 2 {
		t.Fatalf("usage lifetime not applied at boundary: %+v", retired)
	}
}

func TestMergeQuotaWindowHistoryPreservesSuccessProof(t *testing.T) {
	at := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	failed := QuotaWindowEvidence{ObservedAt: at, HasUsage: true}
	success := QuotaWindowEvidence{ObservedAt: at, HasUsage: true, RemainingFraction: 0.8, Successful: true}
	for _, frames := range [][]QuotaWindowEvidence{{failed, success}, {success, failed}} {
		got := MergeQuotaWindowHistory(at, time.Minute, frames)
		if len(got) != 1 || !got[0].Successful || got[0].RemainingFraction != 0 {
			t.Fatalf("lost proof or replaced conservative counter: %+v", got)
		}
	}
	if failed.Successful || !success.Successful {
		t.Fatal("merge modified original proof")
	}
}
