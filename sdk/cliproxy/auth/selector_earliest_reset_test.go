package auth

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func resetTestAuth(id string, delay time.Duration) *Auth {
	now := time.Now()
	a := &Auth{ID: id, Provider: "codex", Status: StatusActive}
	if delay != 0 {
		a.Quota.ObserveResponseHeadersForProvider("codex", http.Header{
			"X-Codex-Primary-Window-Minutes":   {"300"},
			"X-Codex-Primary-Used-Percent":     {"25"},
			"X-Codex-Primary-Reset-At":         {fmt.Sprint(now.Add(time.Hour).Unix())},
			"X-Codex-Secondary-Window-Minutes": {"10080"},
			"X-Codex-Secondary-Used-Percent":   {"50"},
			"X-Codex-Secondary-Reset-At":       {fmt.Sprint(now.Add(delay).Unix())},
		}, now)
	}
	return a
}

func TestEarliestResetSelection(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"selector", "scheduler"} {
		for _, scenario := range []string{"weekly", "unknown", "equal", "stale", "priority", "exhausted", "denied", "disabled", "expired"} {
			t.Run(path+"/"+scenario, func(t *testing.T) {
				a, b := resetTestAuth("a", 72*time.Hour), resetTestAuth("b", 24*time.Hour)
				want := []string{"b", "b"}
				switch scenario {
				case "unknown":
					a.Quota, b.Quota = QuotaState{}, QuotaState{}
					want = []string{"a", "b", "a"}
				case "equal":
					b.Quota = a.Quota.Clone()
					want = []string{"a", "b", "a"}
				case "stale":
					b.Quota.ObservedAt = time.Now().Add(-routingQuotaMaxAge)
					want = []string{"a", "a"}
				case "priority":
					a.Attributes = map[string]string{"priority": "10"}
					want = []string{"a", "a"}
				case "exhausted":
					b.Quota.Signals["X-Codex-Primary-Used-Percent"] = "100"
					b.Attributes = map[string]string{"priority": "10"}
					want = []string{"a", "a"}
				case "denied":
					b.Quota.Signals["X-Codex-Allowed"] = "False"
					want = []string{"a", "a"}
				case "disabled":
					b.Disabled = true
					want = []string{"a", "a"}
				case "expired":
					b.Quota.Signals["X-Codex-Secondary-Reset-At"] = fmt.Sprint(time.Now().Add(-time.Hour).Unix())
					want = []string{"a", "a"}
				}
				selector := &EarliestResetSelector{}
				scheduler := newSchedulerForTest(selector, a, b)
				for _, id := range want {
					var got *Auth
					var err error
					if path == "selector" {
						got, err = selector.Pick(context.Background(), "codex", "", cliproxyexecutor.Options{}, []*Auth{a, b})
					} else {
						got, err = scheduler.pickSingle(context.Background(), "codex", "", cliproxyexecutor.Options{}, nil)
					}
					if err != nil || got == nil || got.ID != id {
						t.Fatalf("got %v, %v; want %s", got, err, id)
					}
				}
			})
		}
	}
}

func TestEarliestResetSchedulerPinRetryAndObservation(t *testing.T) {
	a, b := resetTestAuth("a", 72*time.Hour), resetTestAuth("b", 24*time.Hour)
	scheduler := newSchedulerForTest(&EarliestResetSelector{}, a, b)
	for _, tc := range []struct {
		opts  cliproxyexecutor.Options
		tried map[string]struct{}
	}{
		{opts: cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.PinnedAuthMetadataKey: "a"}}},
		{tried: map[string]struct{}{"b": {}}},
	} {
		got, err := scheduler.pickSingle(context.Background(), "codex", "", tc.opts, tc.tried)
		if err != nil || got == nil || got.ID != "a" {
			t.Fatalf("pin/retry got %v, %v", got, err)
		}
	}
	b = b.Clone()
	b.Generation++
	b.Quota.Signals["X-Codex-Secondary-Reset-At"] = fmt.Sprint(time.Now().Add(96 * time.Hour).Unix())
	scheduler.upsertAuth(b)
	got, err := scheduler.pickSingle(context.Background(), "codex", "", cliproxyexecutor.Options{}, nil)
	if err != nil || got == nil || got.ID != "a" {
		t.Fatalf("updated reset got %v, %v", got, err)
	}
}

func TestEarliestResetMixedProviders(t *testing.T) {
	a, b := resetTestAuth("a", 72*time.Hour), resetTestAuth("b", 24*time.Hour)
	other := &Auth{ID: "c", Provider: "gemini", Status: StatusActive}
	scheduler := newSchedulerForTest(&EarliestResetSelector{}, a, b, other)
	got, provider, err := scheduler.pickMixed(context.Background(), []string{"gemini", "codex"}, "", cliproxyexecutor.Options{}, nil)
	if err != nil || got == nil || got.ID != "b" || provider != "codex" {
		t.Fatalf("mixed got %v, %s, %v", got, provider, err)
	}
	// Other providers still rotate when no weekly observations are available.
	a.Quota, b.Quota = QuotaState{}, QuotaState{}
	scheduler = newSchedulerForTest(&EarliestResetSelector{}, a, b, other)
	for _, id := range []string{"a", "b", "c", "a"} {
		got, _, err := scheduler.pickMixed(context.Background(), []string{"gemini", "codex"}, "", cliproxyexecutor.Options{}, nil)
		if err != nil || got == nil || got.ID != id {
			t.Fatalf("mixed unknown got %v, %v; want %s", got, err, id)
		}
	}
}

func TestWeeklyRoutingResetWindowsAndRecovery(t *testing.T) {
	now := time.Now()
	a := resetTestAuth("a", 24*time.Hour)
	a.Quota.ObservedAt = now
	// Free plans can put the weekly window in primary, with no secondary.
	a.Quota.Signals = map[string]string{
		"X-Codex-Primary-Window-Minutes":      "10080",
		"X-Codex-Primary-Used-Percent":        "100",
		"X-Codex-Primary-Reset-After-Seconds": "3600",
		"X-Codex-Limit-Reached":               "true",
	}
	if reset := routingResetForAuth(a, now).at; !reset.Equal(a.Quota.ObservedAt.Add(time.Hour)) {
		t.Fatalf("relative reset = %v", reset)
	}
	if !routingQuotaExhausted(a, now) {
		t.Fatal("exhaustion did not expire")
	}
	// The exhausted observation must precede the reset it is released by.
	a.Quota.ObservedAt = now.Add(-2 * time.Minute)
	a.Quota.Signals["X-Codex-Primary-Reset-At"] = fmt.Sprint(now.Add(-time.Minute).Unix())
	if routingQuotaExhausted(a, now) {
		t.Fatal("expired exhausted window blocked account")
	}
	a.Quota.ObservedAt = now.Add(-2 * time.Hour)
	a.Quota.Signals["X-Codex-Primary-Reset-At"] = fmt.Sprint(now.Add(-time.Hour).Unix())
	if routingQuotaExhausted(a, now) {
		t.Fatal("stale exhaustion blocked account")
	}
}

func TestEarliestResetSessionAffinityPreservesBinding(t *testing.T) {
	a, b := resetTestAuth("a", 72*time.Hour), resetTestAuth("b", 24*time.Hour)
	selector := NewSessionAffinitySelector(&EarliestResetSelector{})
	defer selector.Stop()
	opts := cliproxyexecutor.Options{OriginalRequest: []byte(`{"metadata":{"user_id":"user_xxx_account__session_ac980658-63bd-4fb3-97ba-8da64cb1e344"}}`)}
	got, err := selector.Pick(context.Background(), "codex", "", opts, []*Auth{a, b})
	if err != nil || got == nil || got.ID != "b" {
		t.Fatalf("initial affinity pick %v, %v", got, err)
	}
	a.Quota.Signals["X-Codex-Secondary-Reset-At"] = fmt.Sprint(time.Now().Add(time.Hour).Unix())
	got, err = selector.Pick(context.Background(), "codex", "", opts, []*Auth{a, b})
	if err != nil || got == nil || got.ID != "b" {
		t.Fatalf("affinity changed after reset ranking changed: %v, %v", got, err)
	}
	b.Quota.Signals["X-Codex-Primary-Used-Percent"] = "100"
	manager := NewManager(nil, selector, nil)
	_, candidates, err := manager.availableAuthsForSelector(context.Background(), selector, []*Auth{a, b}, "codex", "", time.Now(), false)
	if err != nil {
		t.Fatal(err)
	}
	got, err = selector.Pick(context.Background(), "codex", "", opts, candidates)
	if err != nil || got == nil || got.ID != "a" {
		t.Fatalf("exhausted binding did not fail over: %v, %v", got, err)
	}
}
