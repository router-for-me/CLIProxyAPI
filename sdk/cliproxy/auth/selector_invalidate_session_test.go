package auth

import (
	"context"
	"testing"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestSessionCacheInvalidateSessionsHandlesColonsAndSubagentIsolation(t *testing.T) {
	cache := NewSessionCache(time.Hour)
	defer cache.Stop()

	parentID := "claude:aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	subagentID := parentID + ":agent:sub-1"
	colonID := "header:foo::bar"

	cache.setSessionAliasesPreserveForeignOwners("auth-a", "claude", parentID, "claude::"+parentID+"::claude-opus-5-5", false,
		[]string{"claude::" + parentID + "::claude-opus-5-5"}, nil)
	cache.setSessionAliasesPreserveForeignOwners("auth-a", "claude", subagentID, "claude::"+subagentID+"::claude-opus-5-5", false,
		[]string{"claude::" + subagentID + "::claude-opus-5-5"}, nil)
	cache.setSessionAliasesPreserveForeignOwners("auth-a", "claude", colonID, "claude::"+colonID+"::model::v2", false,
		[]string{"claude::" + colonID + "::model::v2"}, nil)

	// Releasing parentID must not release subagentID or unrelated colonID.
	if removed := cache.InvalidateSessions([]string{parentID}); removed != 1 {
		t.Fatalf("InvalidateSessions(parent) = %d, want 1", removed)
	}
	if _, ok := cache.Get("claude::" + parentID + "::claude-opus-5-5"); ok {
		t.Fatal("parent binding remained after InvalidateSessions")
	}
	if authID, ok := cache.Get("claude::" + subagentID + "::claude-opus-5-5"); !ok || authID != "auth-a" {
		t.Fatalf("subagent binding = (%q, %v), want (auth-a, true)", authID, ok)
	}

	// Releasing session ID containing "::" with model containing "::" removes exactly that group.
	if removed := cache.InvalidateSessions([]string{colonID}); removed != 1 {
		t.Fatalf("InvalidateSessions(colonID) = %d, want 1", removed)
	}
	if _, ok := cache.Get("claude::" + colonID + "::model::v2"); ok {
		t.Fatal("colonID binding remained after InvalidateSessions")
	}
	if authID, ok := cache.Get("claude::" + subagentID + "::claude-opus-5-5"); !ok || authID != "auth-a" {
		t.Fatalf("subagent binding disturbed after colonID release: (%q, %v)", authID, ok)
	}
}

func TestSessionCacheEpochGuardBlocksStaleBindButAllowsUnrelatedSession(t *testing.T) {
	cache := NewSessionCache(time.Hour)
	defer cache.Stop()

	epochBefore := cache.InvalidationEpoch()
	cache.InvalidateSessions([]string{"claude:sess-1"})

	// Stale bind started at epochBefore for sess-1 must be ignored.
	if bound := cache.setSessionAliasesPreserveForeignOwnersIfEpoch(0,
		"auth-a", "claude", "claude:sess-1", "claude::claude:sess-1::m1", false,
		[]string{"claude::claude:sess-1::m1"}, nil, nil, epochBefore, []string{"claude:sess-1"},
	); bound {
		t.Fatal("stale bind for released session succeeded")
	}
	if _, ok := cache.Get("claude::claude:sess-1::m1"); ok {
		t.Fatal("stale bind wrote entry for released session")
	}

	// Stale preserve-binding (rebind-on: quota) path must also be ignored.
	if bound := cache.setAliasesWithCrossAccountPreserveForeignOwnersIfEpoch(0,
		"auth-a", "claude", "claude:sess-1", "claude::claude:sess-1::m1", false,
		[]string{"claude::claude:sess-1::m1"}, nil, nil, epochBefore, []string{"claude:sess-1"},
	); bound {
		t.Fatal("stale preserve-bind for released session succeeded")
	}

	// Unrelated session sess-2 started at epochBefore still binds normally.
	if bound := cache.setSessionAliasesPreserveForeignOwnersIfEpoch(0,
		"auth-a", "claude", "claude:sess-2", "claude::claude:sess-2::m1", false,
		[]string{"claude::claude:sess-2::m1"}, nil, nil, epochBefore, []string{"claude:sess-2"},
	); !bound {
		t.Fatal("unrelated session bind was unexpectedly blocked")
	}

	// Post-release selection for sess-1 with current epoch binds normally.
	epochAfter := cache.InvalidationEpoch()
	if bound := cache.setSessionAliasesPreserveForeignOwnersIfEpoch(0,
		"auth-b", "claude", "claude:sess-1", "claude::claude:sess-1::m1", false,
		[]string{"claude::claude:sess-1::m1"}, nil, nil, epochAfter, []string{"claude:sess-1"},
	); !bound {
		t.Fatal("post-release bind for sess-1 failed")
	}

	// Auth invalidation blocks stale bind for auth-b started at epochAfter.
	if removed := cache.InvalidateAuthCount("auth-b"); removed != 1 {
		t.Fatalf("InvalidateAuthCount(auth-b) = %d, want 1", removed)
	}
	if bound := cache.setSessionAliasesPreserveForeignOwnersIfEpoch(0,
		"auth-b", "claude", "claude:sess-1", "claude::claude:sess-1::m1", false,
		[]string{"claude::claude:sess-1::m1"}, nil, nil, epochAfter, []string{"claude:sess-1"},
	); bound {
		t.Fatal("stale bind for released auth-b succeeded")
	}
}

func TestSessionAffinitySelectorInvalidateSessionAndAuthCoversCacheAndLCP(t *testing.T) {
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &FillFirstSelector{},
		TTL:      time.Hour,
	})
	defer selector.Stop()

	authA := &Auth{ID: "auth-a", Provider: "claude", Status: StatusActive, Attributes: map[string]string{"priority": "1"}}
	authB := &Auth{ID: "auth-b", Provider: "claude", Status: StatusActive, Attributes: map[string]string{"priority": "0"}}
	auths := []*Auth{authA, authB}

	// Bind an explicit Claude parent and its subagent.
	parentUUID := "22222222-3333-4444-5555-666666666666"
	parentOpts := cliproxyexecutor.Options{
		OriginalRequest: []byte(`{"metadata":{"user_id":"user_x_session_` + parentUUID + `"}}`),
	}
	subagentOpts := cliproxyexecutor.Options{
		OriginalRequest: []byte(`{"metadata":{"user_id":"{\"session_id\":\"` + parentUUID + `\",\"agent_id\":\"worker-7\"}"}}`),
	}
	if picked, errPick := selector.Pick(context.Background(), "claude", "claude-opus-5-5", parentOpts, auths); errPick != nil || picked.ID != "auth-a" {
		t.Fatalf("parent Pick = (%v, %v), want auth-a", picked, errPick)
	}
	if picked, errPick := selector.Pick(context.Background(), "claude", "claude-opus-5-5", subagentOpts, auths); errPick != nil || picked.ID != "auth-a" {
		t.Fatalf("subagent Pick = (%v, %v), want auth-a", picked, errPick)
	}

	// Bind an LCP-only session (no explicit session ID, caller scope present).
	lcpOpts := cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatClaude,
		OriginalRequest: []byte(`{"messages":[{"role":"user","content":"hello lcp session"}]}`),
		Metadata: map[string]any{
			cliproxyexecutor.CallerScopeMetadataKey: "key-1",
		},
	}
	if picked, errPick := selector.Pick(context.Background(), "claude", "claude-opus-5-5", lcpOpts, auths); errPick != nil || picked.ID != "auth-a" {
		t.Fatalf("LCP Pick = (%v, %v), want auth-a", picked, errPick)
	}
	lcpSessionID, _ := lcpOpts.Metadata[cliproxyexecutor.LCPAffinitySessionIDMetadataKey].(string)
	if lcpSessionID == "" {
		t.Fatal("expected LCP session ID to be populated")
	}

	// Raise auth-b priority above auth-a.
	authB.Attributes["priority"] = "10"

	// Releasing parentUUID unbinds parent only; subagent stays on auth-a.
	resParent := selector.InvalidateSession(parentUUID)
	if !resParent.Active || resParent.CacheRemoved != 1 || resParent.Removed != 1 {
		t.Fatalf("InvalidateSession(parent) = %+v, want CacheRemoved=1", resParent)
	}
	if picked, errPick := selector.Pick(context.Background(), "claude", "claude-opus-5-5", parentOpts, auths); errPick != nil || picked.ID != "auth-b" {
		t.Fatalf("parent post-release Pick = (%v, %v), want auth-b", picked, errPick)
	}
	if picked, errPick := selector.Pick(context.Background(), "claude", "claude-opus-5-5", subagentOpts, auths); errPick != nil || picked.ID != "auth-a" {
		t.Fatalf("subagent should remain on auth-a, got (%v, %v)", picked, errPick)
	}

	// Releasing the LCP session unbinds it and ignores stale in-flight OnResult(Success: true).
	resLCP := selector.InvalidateSession(lcpSessionID)
	if !resLCP.Active || resLCP.LCPRemoved != 1 || resLCP.Removed != 1 {
		t.Fatalf("InvalidateSession(lcp) = %+v, want LCPRemoved=1", resLCP)
	}
	selector.OnResult(Result{
		AuthID:   "auth-a",
		Provider: "claude",
		Model:    "claude-opus-5-5",
		Success:  true,
		Options:  lcpOpts,
	})
	nextLCPOpts := cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatClaude,
		OriginalRequest: []byte(`{"messages":[{"role":"user","content":"hello lcp session"}]}`),
		Metadata: map[string]any{
			cliproxyexecutor.CallerScopeMetadataKey: "key-1",
		},
	}
	if picked, errPick := selector.Pick(context.Background(), "claude", "claude-opus-5-5", nextLCPOpts, auths); errPick != nil || picked.ID != "auth-b" {
		t.Fatalf("LCP post-release Pick = (%v, %v), want auth-b", picked, errPick)
	}

	// InvalidateAuthCount on auth-b clears both the explicit parent binding and the LCP binding on auth-b.
	resAuth := selector.InvalidateAuthCount("auth-b")
	if !resAuth.Active || resAuth.CacheRemoved != 1 || resAuth.LCPRemoved != 1 || resAuth.Removed != 2 {
		t.Fatalf("InvalidateAuthCount(auth-b) = %+v, want CacheRemoved=1 LCPRemoved=1 Removed=2", resAuth)
	}
	if gotID, status := selector.LookupAffinity("claude", "claude-opus-5-5", parentUUID); status != "unbound" || gotID != "" {
		t.Fatalf("LookupAffinity(parent) = (%q, %q), want unbound", gotID, status)
	}
	if gotID, status := selector.LookupAffinity("claude", "claude-opus-5-5", cliproxysession.BoundSessionIdentity("claude:"+parentUUID+":agent:worker-7")); status != "bound" || gotID != "auth-a" {
		t.Fatalf("LookupAffinity(subagent) = (%q, %q), want (auth-a, bound)", gotID, status)
	}
}
func TestSessionCacheInvalidateShortIDDoesNotDeleteLongerColonPrefixedID(t *testing.T) {
	cache := NewSessionCache(time.Hour)
	defer cache.Stop()

	shortID := "header:foo"
	longID := "header:foo::bar"

	cache.setSessionAliasesPreserveForeignOwners("auth-a", "claude", shortID, "claude::"+shortID+"::claude-opus-5-5", false,
		[]string{"claude::" + shortID + "::claude-opus-5-5"}, nil)
	cache.setSessionAliasesPreserveForeignOwners("auth-a", "claude", longID, "claude::"+longID+"::claude-opus-5-5", false,
		[]string{"claude::" + longID + "::claude-opus-5-5"}, nil)

	// Releasing header:foo must remove only header:foo and preserve header:foo::bar.
	if removed := cache.InvalidateSessions([]string{shortID}); removed != 1 {
		t.Fatalf("InvalidateSessions(%q) = %d, want 1", shortID, removed)
	}
	if _, ok := cache.Get("claude::" + shortID + "::claude-opus-5-5"); ok {
		t.Fatal("shortID binding remained after release")
	}
	if authID, ok := cache.Get("claude::" + longID + "::claude-opus-5-5"); !ok || authID != "auth-a" {
		t.Fatalf("longID binding = (%q, %v), want (auth-a, true)", authID, ok)
	}

	// Re-bind shortID on a model with "::" and verify releasing longID leaves shortID untouched.
	cache.setSessionAliasesPreserveForeignOwners("auth-a", "claude", shortID, "claude::"+shortID+"::model::v2", false,
		[]string{"claude::" + shortID + "::model::v2"}, nil)
	if removed := cache.InvalidateSessions([]string{longID}); removed != 1 {
		t.Fatalf("InvalidateSessions(%q) = %d, want 1", longID, removed)
	}
	if authID, ok := cache.Get("claude::" + shortID + "::model::v2"); !ok || authID != "auth-a" {
		t.Fatalf("shortID binding disturbed by longID release: (%q, %v)", authID, ok)
	}
}

func TestSessionCacheEvictedReleaseRecordStillBlocksStaleBind(t *testing.T) {
	cache := NewSessionCacheWithCapacity(time.Hour, 1)
	defer cache.Stop()

	epochBefore := cache.InvalidationEpoch()
	cache.InvalidateSessions([]string{"claude:sess-S"})
	// Evict sess-S from the capacity-1 release tracker.
	cache.InvalidateSessions([]string{"claude:sess-T"})

	if bound := cache.setSessionAliasesPreserveForeignOwnersIfEpoch(0,
		"auth-a", "claude", "claude:sess-S", "claude::claude:sess-S::m1", false,
		[]string{"claude::claude:sess-S::m1"}, map[string]string{"claude::claude:sess-S::m1": "claude:sess-S"}, nil, epochBefore, []string{"claude:sess-S"},
	); bound {
		t.Fatal("stale bind succeeded after release record eviction")
	}
	if _, ok := cache.Get("claude::claude:sess-S::m1"); ok {
		t.Fatal("stale bind created cache entry after release record eviction")
	}

	// Post-release selection with current epoch binds cleanly.
	epochAfter := cache.InvalidationEpoch()
	if bound := cache.setSessionAliasesPreserveForeignOwnersIfEpoch(0,
		"auth-b", "claude", "claude:sess-S", "claude::claude:sess-S::m1", false,
		[]string{"claude::claude:sess-S::m1"}, map[string]string{"claude::claude:sess-S::m1": "claude:sess-S"}, nil, epochAfter, []string{"claude:sess-S"},
	); !bound {
		t.Fatal("post-release bind failed after release record eviction")
	}
}

func TestSessionAffinitySelectorManualReleasePreservesCrossAccountHistory(t *testing.T) {
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &FillFirstSelector{},
		TTL:      time.Hour,
	})
	defer selector.Stop()

	authA := &Auth{ID: "ag-a", Provider: "antigravity", Status: StatusActive, Attributes: map[string]string{"priority": "1"}}
	authB := &Auth{ID: "ag-b", Provider: "antigravity", Status: StatusActive, Attributes: map[string]string{"priority": "0"}}
	auths := []*Auth{authA, authB}

	makeExplicitOpts := func(sid string) cliproxyexecutor.Options {
		return cliproxyexecutor.Options{
			Headers:  map[string][]string{"X-Session-Id": {sid}},
			Metadata: map[string]any{},
		}
	}

	// Case 1 (explicit cache): release and migrate A -> B sets CrossAccountFailoverMetadataKey.
	opts1 := makeExplicitOpts("ag-migrate-1")
	if picked, errPick := selector.Pick(context.Background(), "antigravity", "claude-opus-5-5", opts1, auths); errPick != nil || picked.ID != "ag-a" {
		t.Fatalf("initial explicit Pick = (%v, %v), want ag-a", picked, errPick)
	}
	if selector.InvalidateSession("ag-migrate-1").Removed != 1 {
		t.Fatal("expected InvalidateSession to remove 1 explicit binding")
	}
	authB.Attributes["priority"] = "10"
	opts1After := makeExplicitOpts("ag-migrate-1")
	if picked, errPick := selector.Pick(context.Background(), "antigravity", "claude-opus-5-5", opts1After, auths); errPick != nil || picked.ID != "ag-b" {
		t.Fatalf("post-release explicit Pick = (%v, %v), want ag-b", picked, errPick)
	}
	if xa, _ := opts1After.Metadata[cliproxyexecutor.CrossAccountFailoverMetadataKey].(bool); !xa {
		t.Fatal("expected CrossAccountFailoverMetadataKey=true when manual release migrates session A -> B")
	}
	// Subsequent turn on B keeps cross-account metadata.
	opts1Followup := makeExplicitOpts("ag-migrate-1")
	if picked, errPick := selector.Pick(context.Background(), "antigravity", "claude-opus-5-5", opts1Followup, auths); errPick != nil || picked.ID != "ag-b" {
		t.Fatalf("follow-up explicit Pick = (%v, %v), want ag-b", picked, errPick)
	}
	if xa, _ := opts1Followup.Metadata[cliproxyexecutor.CrossAccountFailoverMetadataKey].(bool); !xa {
		t.Fatal("expected follow-up turn after migration to preserve CrossAccountFailoverMetadataKey=true")
	}

	// Case 2 (explicit cache): release and re-select same account B -> B does NOT set CrossAccountFailoverMetadataKey.
	opts2 := makeExplicitOpts("ag-same-1")
	if picked, errPick := selector.Pick(context.Background(), "antigravity", "claude-opus-5-5", opts2, auths); errPick != nil || picked.ID != "ag-b" {
		t.Fatalf("initial same-account Pick = (%v, %v), want ag-b", picked, errPick)
	}
	if selector.InvalidateAuthCount("ag-b").Removed < 1 {
		t.Fatal("expected InvalidateAuthCount(ag-b) to remove bindings")
	}
	opts2After := makeExplicitOpts("ag-same-1")
	if picked, errPick := selector.Pick(context.Background(), "antigravity", "claude-opus-5-5", opts2After, auths); errPick != nil || picked.ID != "ag-b" {
		t.Fatalf("post-release same-account Pick = (%v, %v), want ag-b", picked, errPick)
	}
	if xa, _ := opts2After.Metadata[cliproxyexecutor.CrossAccountFailoverMetadataKey].(bool); xa {
		t.Fatal("expected CrossAccountFailoverMetadataKey=false when re-selecting the same account after release")
	}

	// Case 3 (LCP): release and migrate B -> A sets CrossAccountFailoverMetadataKey; re-selecting A -> A leaves it false.
	makeLCPOpts := func(msg string) cliproxyexecutor.Options {
		return cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatClaude,
			OriginalRequest: []byte(`{"messages":[{"role":"user","content":"` + msg + `"}]}`),
			Metadata: map[string]any{
				cliproxyexecutor.CallerScopeMetadataKey: "ag-lcp-caller",
			},
		}
	}
	lcp1 := makeLCPOpts("lcp cross account migration")
	if picked, errPick := selector.Pick(context.Background(), "antigravity", "claude-opus-5-5", lcp1, auths); errPick != nil || picked.ID != "ag-b" {
		t.Fatalf("initial LCP Pick = (%v, %v), want ag-b", picked, errPick)
	}
	lcpSession1, _ := lcp1.Metadata[cliproxyexecutor.LCPAffinitySessionIDMetadataKey].(string)
	if selector.InvalidateSession(lcpSession1).LCPRemoved != 1 {
		t.Fatal("expected InvalidateSession to remove 1 LCP binding")
	}
	authA.Attributes["priority"] = "20"
	lcp1After := makeLCPOpts("lcp cross account migration")
	if picked, errPick := selector.Pick(context.Background(), "antigravity", "claude-opus-5-5", lcp1After, auths); errPick != nil || picked.ID != "ag-a" {
		t.Fatalf("post-release LCP Pick = (%v, %v), want ag-a", picked, errPick)
	}
	if xa, _ := lcp1After.Metadata[cliproxyexecutor.CrossAccountFailoverMetadataKey].(bool); !xa {
		t.Fatal("expected CrossAccountFailoverMetadataKey=true when manual LCP release migrates B -> A")
	}

	// Re-selecting same account A -> A on a fresh LCP session leaves CrossAccountFailoverMetadataKey false.
	lcp2 := makeLCPOpts("lcp same account reselect")
	if picked, errPick := selector.Pick(context.Background(), "antigravity", "claude-opus-5-5", lcp2, auths); errPick != nil || picked.ID != "ag-a" {
		t.Fatalf("initial same-account LCP Pick = (%v, %v), want ag-a", picked, errPick)
	}
	lcpSession2, _ := lcp2.Metadata[cliproxyexecutor.LCPAffinitySessionIDMetadataKey].(string)
	if selector.InvalidateSession(lcpSession2).LCPRemoved != 1 {
		t.Fatal("expected InvalidateSession to remove 1 LCP binding for lcp2")
	}
	lcp2After := makeLCPOpts("lcp same account reselect")
	if picked, errPick := selector.Pick(context.Background(), "antigravity", "claude-opus-5-5", lcp2After, auths); errPick != nil || picked.ID != "ag-a" {
		t.Fatalf("post-release same-account LCP Pick = (%v, %v), want ag-a", picked, errPick)
	}
	if xa, _ := lcp2After.Metadata[cliproxyexecutor.CrossAccountFailoverMetadataKey].(bool); xa {
		t.Fatal("expected CrossAccountFailoverMetadataKey=false when re-selecting the same account for LCP")
	}
}
func TestSessionAffinitySelectorSubagentParentInheritanceAfterReleasePreservesCrossAccountHistory(t *testing.T) {
	subagentAffinity := true
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback:         &FillFirstSelector{},
		TTL:              time.Hour,
		SubagentAffinity: &subagentAffinity,
	})
	defer selector.Stop()

	authA := &Auth{ID: "ag-a", Provider: "antigravity", Status: StatusActive, Attributes: map[string]string{"priority": "1"}}
	authB := &Auth{ID: "ag-b", Provider: "antigravity", Status: StatusActive, Attributes: map[string]string{"priority": "0"}}
	auths := []*Auth{authA, authB}

	parentUUID := "33333333-4444-5555-6666-777777777777"
	subagentSID := "claude:" + parentUUID + ":agent:worker-xa"
	subagentSameSID := "claude:" + parentUUID + ":agent:worker-same"

	makeParentOpts := func() cliproxyexecutor.Options {
		return cliproxyexecutor.Options{
			OriginalRequest: []byte(`{"metadata":{"user_id":"user_x_session_` + parentUUID + `"}}`),
			Metadata:        map[string]any{},
		}
	}
	makeSubagentOpts := func(agentID string) cliproxyexecutor.Options {
		return cliproxyexecutor.Options{
			OriginalRequest: []byte(`{"metadata":{"user_id":"{\"session_id\":\"` + parentUUID + `\",\"agent_id\":\"` + agentID + `\"}"}}`),
			Metadata:        map[string]any{},
		}
	}

	// Bind subagent worker-xa to ag-a first (while ag-a has higher priority and parent is not yet bound).
	if picked, errPick := selector.Pick(context.Background(), "antigravity", "claude-opus-5-5", makeSubagentOpts("worker-xa"), auths); errPick != nil || picked.ID != "ag-a" {
		t.Fatalf("initial subagent Pick = (%v, %v), want ag-a", picked, errPick)
	}

	// Raise ag-b priority and bind parent (and worker-same) to ag-b cleanly with no cross-account flag.
	authB.Attributes["priority"] = "10"
	if picked, errPick := selector.Pick(context.Background(), "antigravity", "claude-opus-5-5", makeParentOpts(), auths); errPick != nil || picked.ID != "ag-b" {
		t.Fatalf("parent Pick = (%v, %v), want ag-b", picked, errPick)
	}
	if picked, errPick := selector.Pick(context.Background(), "antigravity", "claude-opus-5-5", makeSubagentOpts("worker-same"), auths); errPick != nil || picked.ID != "ag-b" {
		t.Fatalf("worker-same Pick = (%v, %v), want ag-b", picked, errPick)
	}

	// Release only worker-xa (originally on ag-a). Next pick inherits parent's ag-b -> must set CrossAccountFailoverMetadataKey.
	if res := selector.InvalidateSession(subagentSID); res.Removed != 1 {
		t.Fatalf("InvalidateSession(worker-xa) = %+v, want Removed=1", res)
	}
	subAfter := makeSubagentOpts("worker-xa")
	if picked, errPick := selector.Pick(context.Background(), "antigravity", "claude-opus-5-5", subAfter, auths); errPick != nil || picked.ID != "ag-b" {
		t.Fatalf("post-release worker-xa Pick = (%v, %v), want ag-b", picked, errPick)
	}
	if xa, _ := subAfter.Metadata[cliproxyexecutor.CrossAccountFailoverMetadataKey].(bool); !xa {
		t.Fatal("expected CrossAccountFailoverMetadataKey=true when released subagent inherits different parent credential ag-a -> ag-b")
	}

	// Release worker-same (originally on ag-b). Next pick re-inherits ag-b -> CrossAccountFailoverMetadataKey must remain false.
	if res := selector.InvalidateSession(subagentSameSID); res.Removed != 1 {
		t.Fatalf("InvalidateSession(worker-same) = %+v, want Removed=1", res)
	}
	sameAfter := makeSubagentOpts("worker-same")
	if picked, errPick := selector.Pick(context.Background(), "antigravity", "claude-opus-5-5", sameAfter, auths); errPick != nil || picked.ID != "ag-b" {
		t.Fatalf("post-release worker-same Pick = (%v, %v), want ag-b", picked, errPick)
	}
	if xa, _ := sameAfter.Metadata[cliproxyexecutor.CrossAccountFailoverMetadataKey].(bool); xa {
		t.Fatal("expected CrossAccountFailoverMetadataKey=false when released subagent re-inherits the same credential ag-b")
	}
}
