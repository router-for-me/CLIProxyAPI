package auth

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestSessionAffinityRepeatsTransientAntigravityFailover(t *testing.T) {
	for _, mode := range []string{"explicit", "fallback-identifier"} {
		t.Run(mode, func(t *testing.T) {
			selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
				Fallback: &FillFirstSelector{},
				TTL:      time.Hour,
				RebindOn: SessionAffinityRebindOnQuota,
			})
			defer selector.Stop()

			bound := &Auth{ID: "ag-a", Provider: "antigravity", Status: StatusActive}
			other := &Auth{ID: "ag-b", Provider: "antigravity", Status: StatusActive}
			turn := 0
			pick := func() (string, bool) {
				t.Helper()
				turn++
				opts := cliproxyexecutor.Options{
					Headers:  http.Header{"X-Session-Id": []string{"thread-1"}},
					Metadata: map[string]any{},
				}
				if mode == "fallback-identifier" {
					// A new primary ID per turn, so only the conversation ID finds the binding.
					opts = cliproxyexecutor.Options{
						OriginalRequest: []byte(fmt.Sprintf(`{"conversation":{"id":"conv-1"},"prompt_cache_key":"bucket-%d"}`, turn)),
						Metadata:        map[string]any{},
					}
				}
				picked, errPick := selector.Pick(context.Background(), "antigravity", "model", opts, []*Auth{bound, other})
				if errPick != nil {
					t.Fatalf("Pick() %d error = %v", turn, errPick)
				}
				selector.OnResult(Result{
					AuthID:   picked.ID,
					Provider: "antigravity",
					Model:    "model",
					Success:  true,
					Options:  opts,
				})
				return picked.ID, isCrossAccountFailoverMetadata(opts.Metadata)
			}

			if got, xa := pick(); got != bound.ID || xa {
				t.Fatalf("cold Pick() = %q (cross-account %v), want %q without the flag", got, xa, bound.ID)
			}

			bound.Unavailable = true
			bound.NextRetryAfter = time.Now().Add(time.Hour)
			for i := 0; i < 2; i++ {
				if got, xa := pick(); got != other.ID || !xa {
					t.Fatalf("Pick() %d during transient outage = %q (cross-account %v), want flagged failover to %q", i, got, xa, other.ID)
				}
			}

			bound.Unavailable = false
			bound.NextRetryAfter = time.Time{}
			if got, xa := pick(); got != bound.ID || xa {
				t.Fatalf("Pick() after outage = %q (cross-account %v), want %q without the flag", got, xa, bound.ID)
			}
		})
	}
}

func TestSessionAffinityLCPKeepsTransientFailoverOutOfBinding(t *testing.T) {
	for _, tc := range []struct {
		name           string
		rebindOnModels []string
		initialModel   string
		followupModel  string
	}{
		{name: "global-quota", initialModel: "model", followupModel: "model"},
		{name: "per-model-rebind-never-other-model", rebindOnModels: []string{"pinned-model"}, initialModel: "model", followupModel: "model"},
		{name: "per-model-rebind-never-cross-model", rebindOnModels: []string{"pinned-model"}, initialModel: "model-1", followupModel: "model-2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
				Fallback:       &FillFirstSelector{},
				TTL:            time.Hour,
				RebindOn:       SessionAffinityRebindOnQuota,
				RebindOnModels: tc.rebindOnModels,
			})
			defer selector.Stop()

			bound := &Auth{ID: "ag-a", Provider: "antigravity", Status: StatusActive}
			other := &Auth{ID: "ag-b", Provider: "antigravity", Status: StatusActive}
			messages := `{"role":"user","content":"question"}`
			pick := func(model string) (string, bool, string) {
				t.Helper()
				opts := cliproxyexecutor.Options{
					SourceFormat:    sdktranslator.FormatOpenAI,
					OriginalRequest: []byte(`{"messages":[` + messages + `]}`),
					Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-1"},
				}
				picked, errPick := selector.Pick(context.Background(), "antigravity", model, opts, []*Auth{bound, other})
				if errPick != nil {
					t.Fatalf("Pick() error = %v", errPick)
				}
				selector.OnResult(Result{
					AuthID:   picked.ID,
					Provider: "antigravity",
					Model:    model,
					Success:  true,
					Options:  opts,
				})
				messages += `,{"role":"assistant","content":"answer"},{"role":"user","content":"follow-up"}`
				sessionID, _ := opts.Metadata[cliproxyexecutor.CanonicalSessionIDMetadataKey].(string)
				return picked.ID, isCrossAccountFailoverMetadata(opts.Metadata), sessionID
			}

			got1, xa1, sid1 := pick(tc.initialModel)
			if got1 != bound.ID || xa1 || sid1 == "" {
				t.Fatalf("cold Pick() = (%q, cross-account=%v, sid=%q), want (%q, false, non-empty)", got1, xa1, sid1, bound.ID)
			}

			bound.Unavailable = true
			bound.NextRetryAfter = time.Now().Add(time.Hour)
			for i := 0; i < 2; i++ {
				got, xa, sid := pick(tc.followupModel)
				if got != other.ID || !xa {
					t.Fatalf("Pick() %d during outage = (%q, cross-account=%v), want flagged failover to %q", i, got, xa, other.ID)
				}
				if sid != sid1 {
					t.Fatalf("Pick() %d during outage session ID = %q, want preserved session ID %q", i, sid, sid1)
				}
			}

			bound.Unavailable = false
			bound.NextRetryAfter = time.Time{}
			gotAfter, xaAfter, sidAfter := pick(tc.followupModel)
			if gotAfter != bound.ID || xaAfter {
				t.Fatalf("Pick() after outage = (%q, cross-account=%v, sid=%q), want %q without the flag", gotAfter, xaAfter, sidAfter, bound.ID)
			}
			if sidAfter != sid1 {
				t.Fatalf("Pick() after outage session ID = %q, want preserved session ID %q", sidAfter, sid1)
			}
		})
	}
}

func TestSessionAffinityLCPPrevalidatedTransientFailoverPreservesSharedMirror(t *testing.T) {
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback:       &FillFirstSelector{},
		TTL:            time.Hour,
		RebindOn:       SessionAffinityRebindOnQuota,
		RebindOnModels: []string{"pinned-model"},
	})
	defer selector.Stop()

	bound := &Auth{ID: "ag-a", Provider: "antigravity", Status: StatusActive}
	other := &Auth{ID: "ag-b", Provider: "antigravity", Status: StatusActive}
	messages := `{"role":"user","content":"question"}`

	pick := func(ctx context.Context, model string, candidates []*Auth) (string, bool, string) {
		t.Helper()
		opts := cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatOpenAI,
			OriginalRequest: []byte(`{"messages":[` + messages + `]}`),
			Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-preval"},
		}
		picked, errPick := selector.Pick(ctx, "antigravity", model, opts, candidates)
		if errPick != nil {
			t.Fatalf("Pick(%q) error = %v", model, errPick)
		}
		selector.OnResult(Result{
			AuthID:   picked.ID,
			Provider: "antigravity",
			Model:    model,
			Success:  true,
			Options:  opts,
		})
		messages += `,{"role":"assistant","content":"answer"},{"role":"user","content":"follow-up"}`
		sessionID, _ := opts.Metadata[cliproxyexecutor.CanonicalSessionIDMetadataKey].(string)
		return picked.ID, isCrossAccountFailoverMetadata(opts.Metadata), sessionID
	}

	prevalidatedCtx := context.WithValue(context.Background(), prevalidatedAuthCandidatesKey{}, true)

	// Turn 1: bind model-1 to ag-a (populates both model-1 and shared antigravity::* namespaces).
	got1, xa1, sid1 := pick(prevalidatedCtx, "model-1", []*Auth{bound, other})
	if got1 != bound.ID || xa1 || sid1 == "" {
		t.Fatalf("cold Pick() = (%q, cross-account=%v, sid=%q), want (%q, false, non-empty)", got1, xa1, sid1, bound.ID)
	}

	// Turn 2: Manager filters out transiently unavailable ag-a, passing only [ag-b] and marking ag-a transient in ctx.
	outageCtx := withSessionAffinityTransientAuthIDs(prevalidatedCtx, map[string]struct{}{bound.ID: {}})
	got2, xa2, sid2 := pick(outageCtx, "model-1", []*Auth{other})
	if got2 != other.ID || !xa2 {
		t.Fatalf("transient outage Pick() = (%q, cross-account=%v), want flagged failover to %q", got2, xa2, other.ID)
	}
	if sid2 != sid1 {
		t.Fatalf("transient outage session ID = %q, want preserved %q", sid2, sid1)
	}

	// Turn 3: ag-a recovers; switch to model-2 (no exact binding yet, so it resolves via shared antigravity::* mirror).
	got3, xa3, sid3 := pick(prevalidatedCtx, "model-2", []*Auth{bound, other})
	if got3 != bound.ID || xa3 {
		t.Fatalf("post-recovery cross-model Pick() = (%q, cross-account=%v, sid=%q), want %q without cross-account flag", got3, xa3, sid3, bound.ID)
	}
	if sid3 != sid1 {
		t.Fatalf("post-recovery cross-model session ID = %q, want preserved %q", sid3, sid1)
	}
}

func TestSessionAffinityTransientFailoverIgnoresAffinityOnlyAliasTouch(t *testing.T) {
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &FillFirstSelector{},
		TTL:      time.Hour,
		RebindOn: SessionAffinityRebindOnQuota,
	})
	defer selector.Stop()

	bound := &Auth{ID: "ag-a", Provider: "antigravity", Status: StatusActive}
	other := &Auth{ID: "ag-b", Provider: "antigravity", Status: StatusActive}
	sharedBody := []byte(`{"request":{"labels":{"cascade_id":"shared-cascade-1"},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)

	// Bind the explicit header session H to ag-a.
	optsH1 := cliproxyexecutor.Options{
		Headers:         http.Header{"X-Session-Id": []string{"explicit-header-h"}},
		OriginalRequest: sharedBody,
		Metadata:        map[string]any{},
	}
	pickedH1, errH1 := selector.Pick(context.Background(), "antigravity", "model", optsH1, []*Auth{bound, other})
	if errH1 != nil || pickedH1 == nil || pickedH1.ID != bound.ID {
		t.Fatalf("H initial Pick() = (%v, %v), want %q", pickedH1, errH1, bound.ID)
	}
	selector.OnResult(Result{AuthID: pickedH1.ID, Provider: "antigravity", Model: "model", Success: true, Options: optsH1})

	// Independently bind the cascade_id session C to ag-b so C is an affinity-only foreign alias for H.
	selector.cache.setSessionAliasesPreserveForeignOwners(
		other.ID,
		"antigravity",
		"session:shared-cascade-1",
		sessionAffinityCacheKey("antigravity", "session:shared-cascade-1", "model", ""),
		false,
		[]string{sessionAffinityCacheKey("antigravity", "session:shared-cascade-1", "model", "")},
		nil,
	)

	// Mark ag-a transiently unavailable. Two consecutive requests for H must both fail over to ag-b
	// without touching C causing OnResult to taint H's preserved binding on ag-a.
	bound.Unavailable = true
	bound.NextRetryAfter = time.Now().Add(time.Hour)
	for i := 0; i < 2; i++ {
		optsH := cliproxyexecutor.Options{
			Headers:         http.Header{"X-Session-Id": []string{"explicit-header-h"}},
			OriginalRequest: sharedBody,
			Metadata:        map[string]any{},
		}
		picked, errPick := selector.Pick(context.Background(), "antigravity", "model", optsH, []*Auth{bound, other})
		if errPick != nil || picked == nil || picked.ID != other.ID {
			t.Fatalf("H transient Pick() %d = (%v, %v), want %q", i, picked, errPick, other.ID)
		}
		if !isCrossAccountFailoverMetadata(optsH.Metadata) {
			t.Fatalf("H transient Pick() %d did not set CrossAccountFailoverMetadataKey", i)
		}
		selector.OnResult(Result{AuthID: picked.ID, Provider: "antigravity", Model: "model", Success: true, Options: optsH})
	}

	// Recover ag-a: H must resume on ag-a without the cross-account flag.
	bound.Unavailable = false
	bound.NextRetryAfter = time.Time{}
	optsHAfter := cliproxyexecutor.Options{
		Headers:         http.Header{"X-Session-Id": []string{"explicit-header-h"}},
		OriginalRequest: sharedBody,
		Metadata:        map[string]any{},
	}
	pickedAfter, errAfter := selector.Pick(context.Background(), "antigravity", "model", optsHAfter, []*Auth{bound, other})
	if errAfter != nil || pickedAfter == nil || pickedAfter.ID != bound.ID {
		t.Fatalf("H recovery Pick() = (%v, %v), want %q", pickedAfter, errAfter, bound.ID)
	}
	if isCrossAccountFailoverMetadata(optsHAfter.Metadata) {
		t.Fatalf("H recovery Pick() unexpectedly set CrossAccountFailoverMetadataKey")
	}
}

func TestSessionAffinityQuotaFailoverStillBlocksSecondAntigravityFailover(t *testing.T) {
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &FillFirstSelector{},
		TTL:      time.Hour,
		RebindOn: SessionAffinityRebindOnQuota,
	})
	defer selector.Stop()

	authA := &Auth{ID: "ag-a", Provider: "antigravity", Status: StatusActive}
	authB := &Auth{ID: "ag-b", Provider: "antigravity", Status: StatusActive}
	authC := &Auth{ID: "ag-c", Provider: "antigravity", Status: StatusActive}
	auths := []*Auth{authA, authB, authC}

	pick := func() (*Auth, map[string]any, error) {
		opts := cliproxyexecutor.Options{
			Headers:  http.Header{"X-Session-Id": []string{"quota-thread-1"}},
			Metadata: map[string]any{},
		}
		picked, errPick := selector.Pick(context.Background(), "antigravity", "model", opts, auths)
		if errPick == nil && picked != nil {
			selector.OnResult(Result{AuthID: picked.ID, Provider: "antigravity", Model: "model", Success: true, Options: opts})
		}
		return picked, opts.Metadata, errPick
	}

	if picked, meta, errPick := pick(); errPick != nil || picked == nil || picked.ID != authA.ID || isCrossAccountFailoverMetadata(meta) {
		t.Fatalf("cold Pick() = (%v, xa=%v, err=%v), want %q without flag", picked, isCrossAccountFailoverMetadata(meta), errPick, authA.ID)
	}

	// Quota exhaustion on A genuinely rebinds to B and marks the binding cross-account.
	authA.Unavailable = true
	authA.Quota = QuotaState{Exceeded: true, NextRecoverAt: time.Now().Add(time.Hour)}
	if picked, meta, errPick := pick(); errPick != nil || picked == nil || picked.ID != authB.ID || !isCrossAccountFailoverMetadata(meta) {
		t.Fatalf("quota failover Pick() = (%v, xa=%v, err=%v), want flagged failover to %q", picked, isCrossAccountFailoverMetadata(meta), errPick, authB.ID)
	}

	// Once rebound to B with crossAccount=true, B becoming unavailable must still refuse a second failover to C.
	authB.Unavailable = true
	authB.NextRetryAfter = time.Now().Add(time.Hour)
	if picked, _, errPick := pick(); errPick == nil || picked != nil {
		t.Fatalf("second Antigravity failover after genuine quota rebind = (%v, %v), want error refusing failover", picked, errPick)
	}
}
