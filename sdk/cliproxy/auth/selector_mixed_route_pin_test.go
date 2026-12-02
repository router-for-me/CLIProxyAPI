package auth

import (
	"context"
	"fmt"
	"hash/fnv"
	"net/http"
	"strconv"
	"testing"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
)

func TestSessionAffinityPinsOnlyAntigravityBindingsOnMixedRoute(t *testing.T) {
	for _, boundProvider := range []string{"claude", "antigravity"} {
		for _, mode := range []string{"explicit", "fallback-identifier"} {
			t.Run(boundProvider+"/"+mode, func(t *testing.T) {
				selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
					Fallback: &FillFirstSelector{},
					TTL:      time.Hour,
					RebindOn: SessionAffinityRebindOnQuota,
				})
				defer selector.Stop()

				otherProvider := "antigravity"
				if boundProvider == "antigravity" {
					otherProvider = "claude"
				}
				first := &Auth{ID: "a", Provider: boundProvider, Status: StatusActive}
				second := &Auth{ID: "b", Provider: boundProvider, Status: StatusActive}
				other := &Auth{ID: "z", Provider: otherProvider, Status: StatusActive}

				cool := func(auth *Auth, until time.Time) {
					auth.Unavailable, auth.NextRetryAfter = true, until
					auth.Quota = QuotaState{Exceeded: true, Reason: "credential_quota", NextRecoverAt: until}
				}

				var cooling *Auth
				turn := 0
				pick := func() (*Auth, error) {
					t.Helper()
					turn++
					opts := cliproxyexecutor.Options{
						Headers:  http.Header{"X-Session-Id": []string{"thread-1"}},
						Metadata: map[string]any{},
					}
					if mode == "fallback-identifier" {
						opts = cliproxyexecutor.Options{
							OriginalRequest: []byte(fmt.Sprintf(`{"conversation":{"id":"conv-1"},"prompt_cache_key":"bucket-%d"}`, turn)),
							Metadata:        map[string]any{},
						}
					}
					// Manager passes only available credentials to the selector.
					var auths []*Auth
					for _, candidate := range []*Auth{first, second, other} {
						if candidate != cooling {
							auths = append(auths, candidate)
						}
					}
					picked, errPick := selector.Pick(context.Background(), "mixed", "model", opts, auths)
					if errPick == nil && picked != nil {
						selector.OnResult(Result{
							AuthID:   picked.ID,
							Provider: picked.Provider,
							Model:    "model",
							Success:  true,
							Options:  opts,
						})
					}
					return picked, errPick
				}

				if picked, errPick := pick(); errPick != nil || picked == nil || picked.ID != first.ID {
					t.Fatalf("cold Pick() = %v (err=%v), want %q", picked, errPick, first.ID)
				}

				now := time.Now()
				cooling = first
				cool(first, now.Add(time.Hour))
				if picked, errPick := pick(); errPick != nil || picked == nil || picked.ID != second.ID {
					t.Fatalf("Pick() with %s out of quota = %v (err=%v), want move to %q", first.ID, picked, errPick, second.ID)
				}

				cool(first, now.Add(-time.Second))
				first.Unavailable = false
				cooling = second
				cool(second, now.Add(time.Hour))
				picked, errPick := pick()
				if boundProvider == "antigravity" {
					if errPick == nil {
						t.Fatalf("Pick() = %q, want the Antigravity binding refused", picked.ID)
					}
					return
				}
				if errPick != nil || picked == nil || picked.ID != first.ID {
					t.Fatalf("Pick() with %s out of quota = %v (err=%v), want move back to %q", second.ID, picked, errPick, first.ID)
				}
			})
		}
	}
}

func TestSessionAffinityMixedRouteCrossProviderTransitions(t *testing.T) {
	t.Run("antigravity_to_claude_does_not_pin_claude", func(t *testing.T) {
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: &FillFirstSelector{},
			TTL:      time.Hour,
			RebindOn: SessionAffinityRebindOnQuota,
		})
		defer selector.Stop()

		agA := &Auth{ID: "a-ag", Provider: "antigravity", Status: StatusActive}
		claudeB := &Auth{ID: "b-claude", Provider: "claude", Status: StatusActive}
		claudeC := &Auth{ID: "c-claude", Provider: "claude", Status: StatusActive}
		agIdle := &Auth{ID: "z-ag", Provider: "antigravity", Status: StatusActive}

		opts := func() cliproxyexecutor.Options {
			return cliproxyexecutor.Options{
				Headers:  http.Header{"X-Session-Id": []string{"thread-cross-1"}},
				Metadata: map[string]any{},
			}
		}

		// Turn 1: binds to Antigravity ag-a.
		o1 := opts()
		picked, errPick := selector.Pick(context.Background(), "mixed", "model", o1, []*Auth{agA, claudeB, claudeC, agIdle})
		if errPick != nil || picked == nil || picked.ID != agA.ID {
			t.Fatalf("turn 1 Pick() = (%v, %v), want %q", picked, errPick, agA.ID)
		}
		selector.OnResult(Result{AuthID: picked.ID, Provider: picked.Provider, Model: "model", Success: true, Options: o1})

		// Turn 2: ag-a is out of quota, rebinds to claude-b (crossAccount=true, provider="claude").
		o2 := opts()
		picked, errPick = selector.Pick(context.Background(), "mixed", "model", o2, []*Auth{claudeB, claudeC, agIdle})
		if errPick != nil || picked == nil || picked.ID != claudeB.ID {
			t.Fatalf("turn 2 Pick() = (%v, %v), want %q", picked, errPick, claudeB.ID)
		}
		selector.OnResult(Result{AuthID: picked.ID, Provider: picked.Provider, Model: "model", Success: true, Options: o2})

		// Turn 3: claude-b is out of quota; binding is now Claude so it must fail over to claude-c.
		o3 := opts()
		picked, errPick = selector.Pick(context.Background(), "mixed", "model", o3, []*Auth{claudeC, agIdle})
		if errPick != nil || picked == nil || picked.ID != claudeC.ID {
			t.Fatalf("turn 3 Pick() = (%v, %v), want %q", picked, errPick, claudeC.ID)
		}
	})

	t.Run("claude_to_antigravity_pins_antigravity", func(t *testing.T) {
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: &FillFirstSelector{},
			TTL:      time.Hour,
			RebindOn: SessionAffinityRebindOnQuota,
		})
		defer selector.Stop()

		claudeA := &Auth{ID: "a-claude", Provider: "claude", Status: StatusActive}
		agB := &Auth{ID: "b-ag", Provider: "antigravity", Status: StatusActive}

		opts := func() cliproxyexecutor.Options {
			return cliproxyexecutor.Options{
				Headers:  http.Header{"X-Session-Id": []string{"thread-cross-2"}},
				Metadata: map[string]any{},
			}
		}

		// Turn 1: binds to claude-a.
		o1 := opts()
		picked, errPick := selector.Pick(context.Background(), "mixed", "model", o1, []*Auth{claudeA, agB})
		if errPick != nil || picked == nil || picked.ID != claudeA.ID {
			t.Fatalf("turn 1 Pick() = (%v, %v), want %q", picked, errPick, claudeA.ID)
		}
		selector.OnResult(Result{AuthID: picked.ID, Provider: picked.Provider, Model: "model", Success: true, Options: o1})

		// Turn 2: claude-a is out of quota, rebinds to ag-b (crossAccount=true, provider="antigravity").
		o2 := opts()
		picked, errPick = selector.Pick(context.Background(), "mixed", "model", o2, []*Auth{agB})
		if errPick != nil || picked == nil || picked.ID != agB.ID {
			t.Fatalf("turn 2 Pick() = (%v, %v), want %q", picked, errPick, agB.ID)
		}
		selector.OnResult(Result{AuthID: picked.ID, Provider: picked.Provider, Model: "model", Success: true, Options: o2})

		// Turn 3: ag-b is out of quota while claude-a is available again; Antigravity binding stays pinned.
		o3 := opts()
		agC := &Auth{ID: "z-ag", Provider: "antigravity", Status: StatusActive}
		picked, errPick = selector.Pick(context.Background(), "mixed", "model", o3, []*Auth{claudeA, agC})
		if errPick == nil {
			t.Fatalf("turn 3 Pick() = %q, want Antigravity binding refused", picked.ID)
		}
	})
}

func TestSessionAffinityMixedRouteAliasAndLegacyCacheFallback(t *testing.T) {
	t.Run("verified_alias_hit_does_not_pin_claude_binding", func(t *testing.T) {
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: &FillFirstSelector{},
			TTL:      time.Hour,
			RebindOn: SessionAffinityRebindOnQuota,
		})
		defer selector.Stop()

		claudeA := &Auth{ID: "a-claude", Provider: "claude", Status: StatusActive}
		claudeB := &Auth{ID: "b-claude", Provider: "claude", Status: StatusActive}
		agZ := &Auth{ID: "z-ag", Provider: "antigravity", Status: StatusActive}

		cascadeID := "cascade-alias-1"
		h := fnv.New64a()
		_, _ = h.Write([]byte(cascadeID))
		derivedSessionID := strconv.FormatInt(int64(h.Sum64()), 10)

		// Turn 1: binds only on the derived FNV session_id -> claude-a.
		o1 := cliproxyexecutor.Options{
			OriginalRequest: []byte(fmt.Sprintf(`{"session_id":"%s"}`, derivedSessionID)),
			Metadata:        map[string]any{},
		}
		picked, errPick := selector.Pick(context.Background(), "mixed", "model", o1, []*Auth{claudeA, claudeB, agZ})
		if errPick != nil || picked == nil || picked.ID != claudeA.ID {
			t.Fatalf("turn 1 Pick() = (%v, %v), want %q", picked, errPick, claudeA.ID)
		}
		selector.OnResult(Result{AuthID: picked.ID, Provider: picked.Provider, Model: "model", Success: true, Options: o1})

		// Turn 2: claude-a unavailable, rebinds to claude-b (crossAccount=true).
		o2 := cliproxyexecutor.Options{
			OriginalRequest: []byte(fmt.Sprintf(`{"session_id":"%s"}`, derivedSessionID)),
			Metadata:        map[string]any{},
		}
		picked, errPick = selector.Pick(context.Background(), "mixed", "model", o2, []*Auth{claudeB, agZ})
		if errPick != nil || picked == nil || picked.ID != claudeB.ID {
			t.Fatalf("turn 2 Pick() = (%v, %v), want %q", picked, errPick, claudeB.ID)
		}
		selector.OnResult(Result{AuthID: picked.ID, Provider: picked.Provider, Model: "model", Success: true, Options: o2})

		// Turn 3: arrives with labels.cascade_id + session_id so primary cacheKey misses and aliasKeys hits
		// the verified FNV alias (!aliasAffinityOnly); Claude binding must still fail over to a-claude.
		o3 := cliproxyexecutor.Options{
			OriginalRequest: []byte(fmt.Sprintf(`{"session_id":"%s","labels":{"cascade_id":"%s"}}`, derivedSessionID, cascadeID)),
			Metadata:        map[string]any{},
		}
		picked, errPick = selector.Pick(context.Background(), "mixed", "model", o3, []*Auth{claudeA, agZ})
		if errPick != nil || picked == nil || picked.ID != claudeA.ID {
			t.Fatalf("turn 3 alias Pick() = (%v, %v), want %q", picked, errPick, claudeA.ID)
		}
	})

	t.Run("cross_model_antigravity_binding_remains_pinned_on_mixed_route", func(t *testing.T) {
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: &FillFirstSelector{},
			TTL:      time.Hour,
			RebindOn: SessionAffinityRebindOnQuota,
		})
		defer selector.Stop()

		agA := &Auth{ID: "ag-a", Provider: "antigravity", Status: StatusActive}
		agB := &Auth{ID: "ag-b", Provider: "antigravity", Status: StatusActive}
		claudeZ := &Auth{ID: "claude-z", Provider: "claude", Status: StatusActive}

		opts := func() cliproxyexecutor.Options {
			return cliproxyexecutor.Options{
				Headers:  http.Header{"X-Session-Id": []string{"thread-cross-model-ag"}},
				Metadata: map[string]any{},
			}
		}

		// Bind on model-1 to ag-a, then fail over to ag-b (crossAccount=true).
		o1 := opts()
		picked, errPick := selector.Pick(context.Background(), "mixed", "model-1", o1, []*Auth{agA, agB, claudeZ})
		if errPick != nil || picked == nil || picked.ID != agA.ID {
			t.Fatalf("turn 1 Pick() = (%v, %v), want %q", picked, errPick, agA.ID)
		}
		o2 := opts()
		picked, errPick = selector.Pick(context.Background(), "mixed", "model-1", o2, []*Auth{agB, claudeZ})
		if errPick != nil || picked == nil || picked.ID != agB.ID {
			t.Fatalf("turn 2 Pick() = (%v, %v), want %q", picked, errPick, agB.ID)
		}

		// Turn 3 switches to model-2 with ag-b unavailable; cross-model Antigravity binding must stay pinned.
		o3 := opts()
		picked, errPick = selector.Pick(context.Background(), "mixed", "model-2", o3, []*Auth{agA, claudeZ})
		if errPick == nil {
			t.Fatalf("turn 3 cross-model Pick() = %q, want Antigravity binding refused", picked.ID)
		}
	})

	t.Run("cross_model_refusal_writeback_preserves_antigravity_provider_after_source_expires", func(t *testing.T) {
		for _, mode := range []string{"explicit", "fallback-identifier"} {
			t.Run(mode, func(t *testing.T) {
				selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
					Fallback: &FillFirstSelector{},
					TTL:      time.Hour,
					RebindOn: SessionAffinityRebindOnQuota,
				})
				defer selector.Stop()

				clock := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
				selector.cache.nowFunc = func() time.Time { return clock }

				claudeA := &Auth{ID: "a-claude", Provider: "claude", Status: StatusActive}
				agA := &Auth{ID: "b-ag", Provider: "antigravity", Status: StatusActive}
				agB := &Auth{ID: "c-ag", Provider: "antigravity", Status: StatusActive}

				turn := 0
				nextOpts := func() cliproxyexecutor.Options {
					turn++
					if mode == "fallback-identifier" {
						return cliproxyexecutor.Options{
							OriginalRequest: []byte(fmt.Sprintf(`{"conversation":{"id":"conv-cross-writeback"},"prompt_cache_key":"bucket-%d"}`, turn)),
							Metadata:        map[string]any{},
						}
					}
					return cliproxyexecutor.Options{
						Headers:  http.Header{"X-Session-Id": []string{"thread-cross-writeback"}},
						Metadata: map[string]any{},
					}
				}

				// T=0: model-1 binds to a-claude (provider="claude").
				o1 := nextOpts()
				picked, errPick := selector.Pick(context.Background(), "mixed", "model-1", o1, []*Auth{claudeA, agA, agB})
				if errPick != nil || picked == nil || picked.ID != claudeA.ID {
					t.Fatalf("T=0 model-1 Pick() = (%v, %v), want %q", picked, errPick, claudeA.ID)
				}

				// T=10m: model-2 binds to b-ag then fails over to c-ag (provider="antigravity", crossAccount=true).
				// In fallback-identifier mode, bind model-2 directly on the conversation ID so the
				// cross-model Antigravity lookup for fallbackID hits model-2 on the T=20m model-1 turn.
				clock = clock.Add(10 * time.Minute)
				model2Opts := func() cliproxyexecutor.Options {
					if mode == "fallback-identifier" {
						return cliproxyexecutor.Options{
							OriginalRequest: []byte(`{"conversation":{"id":"conv-cross-writeback"}}`),
							Metadata:        map[string]any{},
						}
					}
					return nextOpts()
				}
				o2 := model2Opts()
				picked, errPick = selector.Pick(context.Background(), "mixed", "model-2", o2, []*Auth{agA, agB})
				if errPick != nil || picked == nil || picked.ID != agA.ID {
					t.Fatalf("T=10m model-2 cold Pick() = (%v, %v), want %q", picked, errPick, agA.ID)
				}
				o3 := model2Opts()
				picked, errPick = selector.Pick(context.Background(), "mixed", "model-2", o3, []*Auth{agB})
				if errPick != nil || picked == nil || picked.ID != agB.ID {
					t.Fatalf("T=10m model-2 failover Pick() = (%v, %v), want %q", picked, errPick, agB.ID)
				}

				// T=20m: request model-1 while c-ag is unavailable; cross-model Antigravity binding hits
				// and refuses failover, writing c-ag back onto model-1 and refreshing model-1 TTL to T+1h20m.
				clock = clock.Add(10 * time.Minute)
				o4 := nextOpts()
				picked, errPick = selector.Pick(context.Background(), "mixed", "model-1", o4, []*Auth{claudeA, agA})
				if errPick == nil {
					t.Fatalf("T=20m model-1 Pick() = %q, want refused failover", picked.ID)
				}

				// T=1h15m: model-2 has expired (T+1h10m), while model-1 is still live (T+1h20m).
				// Exact hit on model-1 must still treat c-ag as Antigravity and refuse failover.
				clock = clock.Add(55 * time.Minute)
				o5 := nextOpts()
				picked, errPick = selector.Pick(context.Background(), "mixed", "model-1", o5, []*Auth{claudeA, agA})
				if errPick == nil {
					t.Fatalf("T=1h15m model-1 Pick() after model-2 expiry = %q, want refused failover", picked.ID)
				}
			})
		}
	})

	t.Run("legacy_binding_without_concrete_provider_keeps_antigravity_pin_consistently", func(t *testing.T) {
		for _, recordedProvider := range []string{"", "mixed"} {
			for _, includeUnavailableBound := range []bool{false, true} {
				name := fmt.Sprintf("provider=%q/bound_in_candidates=%v", recordedProvider, includeUnavailableBound)
				t.Run(name, func(t *testing.T) {
					selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
						Fallback: &FillFirstSelector{},
						TTL:      time.Hour,
						RebindOn: SessionAffinityRebindOnQuota,
					})
					defer selector.Stop()

					boundClaude := &Auth{
						ID:             "claude-bound",
						Provider:       "claude",
						Status:         StatusActive,
						Unavailable:    true,
						NextRetryAfter: time.Now().Add(time.Hour),
						Quota: QuotaState{
							Exceeded:      true,
							Reason:        "credential_quota",
							NextRecoverAt: time.Now().Add(time.Hour),
						},
					}
					agA := &Auth{ID: "ag-a", Provider: "antigravity", Status: StatusActive}
					claudeZ := &Auth{ID: "claude-z", Provider: "claude", Status: StatusActive}

					opts := cliproxyexecutor.Options{
						Headers:  http.Header{"X-Session-Id": []string{"thread-legacy"}},
						Metadata: map[string]any{},
					}
					primaryID, _, _ := extractExplicitSessionIDsWithAliases(opts.Headers, opts.OriginalRequest, opts.Metadata)
					primaryID = cliproxysession.BoundSessionIdentity(primaryID)
					cacheKey := sessionAffinityCacheKey("mixed", primaryID, "model", "")
					if recordedProvider == "" {
						selector.cache.setAliasesWithCrossAccount(boundClaude.ID, true, cacheKey)
					} else {
						selector.cache.setSessionAliasesWithState(boundClaude.ID, recordedProvider, primaryID, nil, true, cacheKey)
					}

					candidates := []*Auth{agA, claudeZ}
					if includeUnavailableBound {
						candidates = append([]*Auth{boundClaude}, candidates...)
					}
					for attempt := 1; attempt <= 2; attempt++ {
						attemptOpts := cliproxyexecutor.Options{
							Headers:  http.Header{"X-Session-Id": []string{"thread-legacy"}},
							Metadata: map[string]any{},
						}
						picked, errPick := selector.Pick(context.Background(), "mixed", "model", attemptOpts, candidates)
						if errPick == nil {
							t.Fatalf("legacy Pick() attempt %d = %q, want refused failover", attempt, picked.ID)
						}
					}
				})
			}
		}
	})
}
