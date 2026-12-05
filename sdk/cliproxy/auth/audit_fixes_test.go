package auth

import (
	"context"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestObserveQuotaLookupWindowsConsecutivePartialsPreserveBlocker(t *testing.T) {
	m := NewManager(nil, nil, nil)
	now := time.Now()
	full := 100.0
	low := 10.0
	auth, err := m.Register(context.Background(), &Auth{
		ID:        "claude-partial",
		Provider:  "claude",
		Status:    StatusActive,
		UpdatedAt: now.Add(-time.Minute),
		Quota: QuotaState{
			Exceeded:      true,
			Reason:        credentialQuotaReason,
			NextRecoverAt: now.Add(24 * time.Hour),
			LookupWindows: []QuotaWindow{
				{Key: "seven_day", UsedPercent: &full, ResetsAt: now.Add(24 * time.Hour), Status: QuotaWindowStatusRejected},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.ObserveQuotaLookupWindows(context.Background(), auth.ID, auth.Quota.LookupWindows, now, nil); err != nil {
		t.Fatal(err)
	}
	partial := []QuotaWindow{
		{Key: "five_hour", UsedPercent: &low, ResetsAt: now.Add(5 * time.Hour), Status: QuotaWindowStatusAllowed},
	}
	// Two consecutive partial lookups omitting seven_day must neither erase seven_day nor lift cooldown.
	for i := 1; i <= 2; i++ {
		lookedUpAt := now.Add(time.Duration(i) * time.Second)
		if _, errObs := m.ObserveQuotaLookupWindows(context.Background(), auth.ID, partial, lookedUpAt, nil); errObs != nil {
			t.Fatalf("lookup %d: %v", i, errObs)
		}
		got, _ := m.GetByID(auth.ID)
		if !got.Quota.Exceeded {
			t.Fatalf("lookup %d lifted cooldown despite omitted seven_day blocker", i)
		}
		observed := make(map[string]time.Time)
		for _, window := range QuotaWindows(got, lookedUpAt) {
			observed[window.Key] = window.ObservedAt
		}
		for key, want := range map[string]time.Time{"seven_day": now, "five_hour": lookedUpAt} {
			if !observed[key].Equal(want) {
				t.Errorf("lookup %d: %s ObservedAt = %v, want %v", i, key, observed[key], want)
			}
		}
	}
}

func TestObserveQuotaLookupWindowsPartialPreservesMergedBlocker(t *testing.T) {
	m := NewManager(nil, nil, nil)
	const authID = "claude-partial-merged-blocker"
	registerCapabilityTestAuth(t, m, &Auth{ID: authID, Provider: "claude", Status: StatusActive})
	now := time.Now().UTC()
	lookupAt := time.Date(now.Year(), now.Month(), now.Day(), 12, 0, 0, 0, time.UTC)
	weeklyReset := lookupAt.Add(weeklyWindow)
	weekly := []QuotaWindow{{Key: "seven_day", UsedPercent: new(float64(fullWindowPercent)), ResetsAt: weeklyReset}}
	if recorded, err := m.ObserveQuotaLookupWindows(t.Context(), authID, weekly, lookupAt, nil); !recorded || err != nil {
		t.Fatalf("weekly lookup recorded = %v, err = %v", recorded, err)
	}
	headerAt := lookupAt.Add(time.Minute)
	headers := http.Header{
		"Anthropic-Ratelimit-Unified-7d-Utilization": {"0.99"},
		"Anthropic-Ratelimit-Unified-7d-Status":      {QuotaWindowStatusRejected},
		"Anthropic-Ratelimit-Unified-7d-Reset":       {strconv.FormatInt(weeklyReset.Unix(), 10)},
	}
	if !m.auths[authID].Quota.ObserveResponseHeadersForProvider("claude", headers, headerAt) {
		t.Fatal("weekly response header observation was not recorded")
	}
	// A rejected 429 also records its raw headers as cooldown evidence for the same key.
	m.auths[authID].Quota.cooldownSignals = collectQuotaSignals("claude", headers)

	assertWeekly := func(source string, windows []QuotaWindow) {
		t.Helper()
		for _, w := range windows {
			if w.Key != "seven_day" {
				continue
			}
			if w.UsedPercent == nil {
				t.Fatalf("%s seven_day has no usage reading", source)
			}
			if *w.UsedPercent != fullWindowPercent || !w.ObservedAt.Equal(lookupAt) {
				t.Fatalf("%s seven_day = (%g%%, %v), want (%d%%, %v)", source, *w.UsedPercent, w.ObservedAt, fullWindowPercent, lookupAt)
			}
			return
		}
		t.Fatalf("%s missing seven_day", source)
	}
	before, _ := m.GetByID(authID)
	assertWeekly("QuotaWindows before partial lookup", QuotaWindows(before, headerAt))

	partialAt := headerAt.Add(time.Minute)
	partial := []QuotaWindow{{Key: "five_hour", UsedPercent: new(10.0), ResetsAt: partialAt.Add(fiveHourWindow)}}
	if recorded, err := m.ObserveQuotaLookupWindows(t.Context(), authID, partial, partialAt, nil); !recorded || err != nil {
		t.Fatalf("partial lookup recorded = %v, err = %v", recorded, err)
	}
	after, _ := m.GetByID(authID)
	assertWeekly("LookupWindows after partial lookup", after.Quota.LookupWindows)
	assertWeekly("QuotaWindows after partial lookup", QuotaWindows(after, partialAt))
}

func TestObserveQuotaLookupWindowsUndatedCooldownBlocker(t *testing.T) {
	m := NewManager(nil, nil, nil)
	registerCapabilityTestAuth(t, m, &Auth{ID: "codex", Provider: "codex", Quota: QuotaState{
		Exceeded: true, Reason: credentialQuotaReason, NextRecoverAt: time.Now().Add(time.Hour),
		cooldownSignals: map[string]string{"X-Codex-Secondary-Used-Percent": "100"},
	}})
	partial := []QuotaWindow{{Key: "primary", UsedPercent: new(10.0)}}
	if _, err := m.ObserveQuotaLookupWindows(t.Context(), "codex", partial, time.Now().Add(2*time.Minute), nil); err != nil {
		t.Fatal(err)
	}
	if at := windowByKey(t, m.auths["codex"], "secondary").ObservedAt; !at.IsZero() {
		t.Errorf("carried secondary ObservedAt = %v, want zero", at)
	}
}

func TestPoolQuotaLimitCombinesCredentialRetryAfterWithRegisteredModel(t *testing.T) {
	const model = "claude-audit-test-model"
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	quotaReset := now.Add(time.Minute)
	credRetry := now.Add(time.Hour)
	full := 100.0
	auth := &Auth{
		ID:                   "cred-retry-after",
		Provider:             "claude",
		Status:               StatusActive,
		NextRetryAfter:       credRetry,
		credentialRetryAfter: credRetry,
		Quota: QuotaState{
			Exceeded:      true,
			Reason:        credentialQuotaReason,
			NextRecoverAt: quotaReset,
			LookupWindows: []QuotaWindow{
				{Key: "five_hour", UsedPercent: &full, ResetsAt: quotaReset, Status: QuotaWindowStatusRejected},
			},
		},
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(auth.ID, "claude", []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() { reg.UnregisterClient(auth.ID) })

	limit, ok := poolQuotaLimit([]*Auth{auth}, []string{"claude"}, model, now)
	if !ok {
		t.Fatal("expected poolQuotaLimit to report exhaustion")
	}
	if !limit.ResetsAt.Equal(credRetry) {
		t.Fatalf("limit.ResetsAt = %v, want credentialRetryAfter %v", limit.ResetsAt, credRetry)
	}
}

func TestSessionHoldBypassedByPreferredAndPinnedAuthThroughPickNextMixed(t *testing.T) {
	const model = "claude-hold-bypass-model"
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &FillFirstSelector{},
		TTL:      time.Hour,
		Hold:     30 * time.Minute,
	})
	t.Cleanup(selector.Stop)
	m := NewManager(nil, selector, nil)
	m.RegisterExecutor(&customStreamMockExecutor{identifier: "claude"})

	now := time.Now()
	full := 100.0
	spent, err := m.Register(context.Background(), &Auth{
		ID:       "auth-spent",
		Provider: "claude",
		Status:   StatusActive,
		Quota: QuotaState{
			Exceeded:      true,
			Reason:        credentialQuotaReason,
			NextRecoverAt: now.Add(2 * time.Minute),
			LookupWindows: []QuotaWindow{
				{Key: "five_hour", UsedPercent: &full, ResetsAt: now.Add(2 * time.Minute), Status: QuotaWindowStatusRejected},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := m.Register(context.Background(), &Auth{
		ID:       "auth-fresh",
		Provider: "claude",
		Status:   StatusActive,
	})
	if err != nil {
		t.Fatal(err)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(spent.ID, "claude", []*registry.ModelInfo{{ID: model}})
	reg.RegisterClient(fresh.ID, "claude", []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() {
		reg.UnregisterClient(spent.ID)
		reg.UnregisterClient(fresh.ID)
	})

	opts := cliproxyexecutor.Options{
		OriginalRequest: []byte(`{"metadata":{"user_id":"user_x_account__session_ac980658-63bd-4fb3-97ba-8da64cb1e344"},"cache_control":{"type":"ephemeral","ttl":"1h"}}`),
		Metadata:        map[string]any{},
	}
	sessionKey := affinityProvider + "::claude:ac980658-63bd-4fb3-97ba-8da64cb1e344::" + canonicalModelKey(model)
	selector.RestoreSessionBindings([]SessionBindingRecord{{AuthID: spent.ID, ExpiresAt: now.Add(time.Hour), Aliases: []string{sessionKey}}})
	selector.served.record(sessionKey, now, time.Hour)

	// Without pin or preference, pickNextMixed holds and returns 429.
	if _, _, _, errHold := m.pickNextMixed(context.Background(), []string{"claude"}, model, opts, nil); errHold == nil || statusCodeFromError(errHold) != http.StatusTooManyRequests {
		t.Fatalf("expected held session 429, got %v", errHold)
	}

	// Explicit request pin bypasses hold and picks auth-fresh.
	pinnedOpts := opts
	pinnedOpts.Metadata = map[string]any{cliproxyexecutor.PinnedAuthMetadataKey: fresh.ID}
	picked, _, _, errPin := m.pickNextMixed(context.Background(), []string{"claude"}, model, pinnedOpts, nil)
	if errPin != nil || picked == nil || picked.ID != fresh.ID {
		t.Fatalf("pinned pick = (%v, %v), want %s", picked, errPin, fresh.ID)
	}

	// Desktop preference bypasses hold and picks auth-fresh.
	m.SetPreferredAuth("claude", fresh.ID)
	picked, _, _, errPref := m.pickNextMixed(context.Background(), []string{"claude"}, model, opts, nil)
	if errPref != nil || picked == nil || picked.ID != fresh.ID {
		t.Fatalf("preferred pick = (%v, %v), want %s", picked, errPref, fresh.ID)
	}
}
