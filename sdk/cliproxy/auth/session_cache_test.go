package auth

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestSessionCache_CapacityEvictionOrder(t *testing.T) {
	t.Parallel()

	maxEntries := 5
	cache := NewSessionCacheWithCapacity(time.Hour, maxEntries)
	defer cache.Stop()

	// Insert 5 entries (fill cache to capacity)
	for i := 1; i <= 5; i++ {
		cache.Set(fmt.Sprintf("sess-%d", i), fmt.Sprintf("auth-%d", i))
	}

	if cache.Len() != 5 {
		t.Fatalf("cache.Len() = %d, want 5", cache.Len())
	}

	// Insert 6th entry: oldest (sess-1) should be evicted
	cache.Set("sess-6", "auth-6")

	if cache.Len() > maxEntries {
		t.Fatalf("cache.Len() = %d, want <= %d", cache.Len(), maxEntries)
	}

	if _, ok := cache.Get("sess-1"); ok {
		t.Fatal("expected oldest entry sess-1 to be evicted")
	}

	for i := 2; i <= 6; i++ {
		if got, ok := cache.Get(fmt.Sprintf("sess-%d", i)); !ok || got != fmt.Sprintf("auth-%d", i) {
			t.Fatalf("Get(sess-%d) = %q, %v; want auth-%d, true", i, got, ok, i)
		}
	}
}

func TestSessionCache_MultiAliasGroupEviction(t *testing.T) {
	t.Parallel()

	maxEntries := 4
	cache := NewSessionCacheWithCapacity(time.Hour, maxEntries)
	defer cache.Stop()

	// Group 1: 2 aliases (s1-a, s1-b)
	cache.SetAliases("auth-1", "s1-a", "s1-b")
	// Group 2: 2 aliases (s2-a, s2-b)
	cache.SetAliases("auth-2", "s2-a", "s2-b")

	if cache.Len() != 4 {
		t.Fatalf("cache.Len() = %d, want 4", cache.Len())
	}

	// Group 3: 1 alias (s3)
	// Inserting s3 should evict Group 1 completely (both s1-a and s1-b)
	cache.Set("s3", "auth-3")

	if cache.Len() > maxEntries {
		t.Fatalf("cache.Len() = %d, want <= %d", cache.Len(), maxEntries)
	}

	if _, ok := cache.Get("s1-a"); ok {
		t.Fatal("expected s1-a to be evicted")
	}
	if _, ok := cache.Get("s1-b"); ok {
		t.Fatal("expected s1-b to be evicted")
	}

	if got, ok := cache.Get("s2-a"); !ok || got != "auth-2" {
		t.Fatalf("Get(s2-a) = %q, %v", got, ok)
	}
	if got, ok := cache.Get("s3"); !ok || got != "auth-3" {
		t.Fatalf("Get(s3) = %q, %v", got, ok)
	}
}

func TestSessionCache_HighThroughputCapacitySaturated(t *testing.T) {
	t.Parallel()

	maxEntries := 1000
	cache := NewSessionCacheWithCapacity(time.Hour, maxEntries)
	defer cache.Stop()

	// Rapidly write 10,000 entries through a small capacity cache to ensure O(1) eviction
	for i := 0; i < 10000; i++ {
		cache.Set(fmt.Sprintf("sess-%d", i), fmt.Sprintf("auth-%d", i%10))
	}

	if cache.Len() > maxEntries {
		t.Fatalf("cache.Len() = %d, want <= %d", cache.Len(), maxEntries)
	}

	// Latest entries must be present
	for i := 9900; i < 10000; i++ {
		if got, ok := cache.Get(fmt.Sprintf("sess-%d", i)); !ok || got != fmt.Sprintf("auth-%d", i%10) {
			t.Fatalf("Get(sess-%d) = %q, %v", i, got, ok)
		}
	}
}

func TestSessionCache_ConcurrentSaturatedAccess(t *testing.T) {
	t.Parallel()

	maxEntries := 50
	cache := NewSessionCacheWithCapacity(time.Hour, maxEntries)
	defer cache.Stop()

	var wg sync.WaitGroup
	for worker := 0; worker < 8; worker++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 500; i++ {
				key := fmt.Sprintf("worker-%d-sess-%d", w, i)
				cache.Set(key, fmt.Sprintf("auth-%d", w))
				cache.Get(key)
				if i%5 == 0 {
					cache.Touch(key, fmt.Sprintf("auth-%d", w))
				}
				if i%7 == 0 {
					cache.CompareAndDelete(key, fmt.Sprintf("auth-%d", w))
				}
			}
		}(worker)
	}
	wg.Wait()

	if cache.Len() > maxEntries {
		t.Fatalf("cache.Len() = %d, want <= %d", cache.Len(), maxEntries)
	}
}

func TestSessionCache_NilReceiverSafety(t *testing.T) {
	t.Parallel()

	var cache *SessionCache
	if got, ok := cache.Get("session-1"); ok || got != "" {
		t.Fatalf("nil.Get() = %q, %v; want '', false", got, ok)
	}
	if got, ok := cache.GetAndRefresh("session-1"); ok || got != "" {
		t.Fatalf("nil.GetAndRefresh() = %q, %v; want '', false", got, ok)
	}
	cache.Set("session-1", "auth-1")
	cache.SetAliases("auth-1", "s1", "s2")
	if ok := cache.Touch("session-1", "auth-1"); ok {
		t.Fatal("nil.Touch() unexpectedly succeeded")
	}
	if ok := cache.CompareAndDelete("session-1", "auth-1"); ok {
		t.Fatal("nil.CompareAndDelete() unexpectedly succeeded")
	}
	cache.Invalidate("session-1")
	cache.InvalidateAuth("auth-1")
	if n := cache.Len(); n != 0 {
		t.Fatalf("nil.Len() = %d, want 0", n)
	}
	cache.Stop()
}

func TestSessionCache_StopNilChannelNoPanic(t *testing.T) {
	t.Parallel()

	zeroCache := &SessionCache{}
	zeroCache.Stop()
}

func TestSessionCache_AliasSessionIDsBoundedAndReverseIndexEvicted(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	cache := newSessionCacheWithOptions(time.Hour, defaultMaxSessionEntries, func() time.Time { return now })
	defer cache.Stop()

	const (
		sessionID  = "session:sess-bounded-main"
		primaryKey = "antigravity::" + sessionID + "::gemini-4-carbon-high"
		total      = 80
	)
	for i := 1; i <= total; i++ {
		cascadeID := fmt.Sprintf("session:cascade-%03d", i)
		aliasKey := "antigravity::" + cascadeID + "::gemini-4-carbon-high"
		cache.setSessionAliasesWithState("auth-a", "antigravity", sessionID, []string{cascadeID}, false, primaryKey, aliasKey)
	}

	cache.mu.RLock()
	defer cache.mu.RUnlock()

	group, ok := cache.groups[primaryKey]
	if !ok {
		t.Fatalf("primary group %q missing from cache.groups", primaryKey)
	}
	if len(group.binding.aliasSessionIDs) != maxStableSessionAliases {
		t.Fatalf("len(aliasSessionIDs) = %d, want %d", len(group.binding.aliasSessionIDs), maxStableSessionAliases)
	}
	if _, okMain := cache.sessionGroups[sessionID]; !okMain {
		t.Fatalf("primary sessionID %q missing from reverse sessionGroups index", sessionID)
	}
	// Oldest aliases beyond maxStableSessionAliases (1..16) must be cleanly evicted from sessionGroups.
	evictedCount := total - maxStableSessionAliases
	for i := 1; i <= evictedCount; i++ {
		oldAlias := fmt.Sprintf("session:cascade-%03d", i)
		if groups, exists := cache.sessionGroups[oldAlias]; exists {
			t.Fatalf("evicted alias %q leaked in reverse sessionGroups index: %v", oldAlias, groups)
		}
	}
	// Most recent 64 aliases (17..80) must remain indexed in sessionGroups.
	for i := evictedCount + 1; i <= total; i++ {
		liveAlias := fmt.Sprintf("session:cascade-%03d", i)
		if _, exists := cache.sessionGroups[liveAlias]; !exists {
			t.Fatalf("recent alias %q missing from reverse sessionGroups index", liveAlias)
		}
	}
	// Total reverse index entries = 1 primary sessionID + 64 live aliases.
	if got := len(cache.sessionGroups); got != maxStableSessionAliases+1 {
		t.Fatalf("len(cache.sessionGroups) = %d, want %d", got, maxStableSessionAliases+1)
	}
}

func TestSessionCache_PeekWithBindingStrictlyReadOnlyOnExpiredEntries(t *testing.T) {
	t.Parallel()

	var clockMu sync.Mutex
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	cache := newSessionCacheWithOptions(5*time.Minute, defaultMaxSessionEntries, clock)
	defer cache.Stop()

	const (
		sessionID  = "session:cascade-peek-ro"
		aliasID    = "session:123456789"
		primaryKey = "antigravity::" + sessionID + "::gemini-4-carbon-high"
		aliasKey   = "antigravity::" + aliasID + "::gemini-4-carbon-high"
	)
	cache.setSessionAliasesWithState("auth-a", "antigravity", sessionID, []string{aliasID}, true, primaryKey, aliasKey)

	// Before expiry: PeekWithBinding returns the live binding without refreshing TTL.
	advance(3 * time.Minute)
	gotSID, gotAliases, gotAuth, gotXA, ok := cache.PeekWithBinding(primaryKey)
	if !ok || gotSID != sessionID || gotAuth != "auth-a" || !gotXA || len(gotAliases) != 1 || gotAliases[0] != aliasID {
		t.Fatalf("live PeekWithBinding() = (%q, %v, %q, %v, %v)", gotSID, gotAliases, gotAuth, gotXA, ok)
	}

	// Advance past original 5m TTL (to T+6m).
	advance(3 * time.Minute)
	if sid, aliases, authID, xa, okExp := cache.PeekWithBinding(primaryKey); okExp || sid != "" || aliases != nil || authID != "" || xa {
		t.Fatalf("expired PeekWithBinding() = (%q, %v, %q, %v, %v), want miss", sid, aliases, authID, xa, okExp)
	}

	// Underlying map entries, group table, and reverse index MUST NOT be deleted or mutated.
	cache.mu.RLock()
	entry, entryExists := cache.entries[primaryKey]
	aliasEntry, aliasExists := cache.entries[aliasKey]
	_, groupExists := cache.groups[primaryKey]
	_, revExists := cache.sessionGroups[sessionID]
	cache.mu.RUnlock()
	if !entryExists || entry.authID != "auth-a" {
		t.Fatalf("PeekWithBinding mutated/deleted expired primary entry: exists=%v entry=%+v", entryExists, entry)
	}
	if !aliasExists || aliasEntry.authID != "auth-a" {
		t.Fatalf("PeekWithBinding mutated/deleted expired alias entry: exists=%v entry=%+v", aliasExists, aliasEntry)
	}
	if !groupExists || !revExists {
		t.Fatalf("PeekWithBinding mutated/deleted group/reverse index: group=%v rev=%v", groupExists, revExists)
	}

	// Nil receiver safety.
	var nilCache *SessionCache
	if sid, aliases, authID, xa, okNil := nilCache.PeekWithBinding(primaryKey); okNil || sid != "" || aliases != nil || authID != "" || xa {
		t.Fatalf("nil.PeekWithBinding() = (%q, %v, %q, %v, %v), want miss", sid, aliases, authID, xa, okNil)
	}
}

func TestSessionCache_ConcurrentExplicitHeadersSharingCascadeAliasNeverMergeOrOverwrite(t *testing.T) {
	t.Parallel()

	for iter := 0; iter < 100; iter++ {
		cache := NewSessionCache(time.Hour)

		cascadeID := fmt.Sprintf("cascade-race-%d", iter)
		sharedCascadeSID := "session:" + cascadeID
		sharedHeaderAliasSID := "header:" + cascadeID
		primary1 := fmt.Sprintf("antigravity::header:sess-1-%d::gemini-4-carbon-high", iter)
		primary2 := fmt.Sprintf("antigravity::header:sess-2-%d::gemini-4-carbon-high", iter)
		sharedCascadeKey := fmt.Sprintf("antigravity::%s::gemini-4-carbon-high", sharedCascadeSID)
		sharedHeaderKey := fmt.Sprintf("antigravity::%s::gemini-4-carbon-high", sharedHeaderAliasSID)
		canon1 := fmt.Sprintf("header:sess-1-%d", iter)
		canon2 := fmt.Sprintf("header:sess-2-%d", iter)

		candidates := []sessionAliasCandidate{
			{sessionID: sharedCascadeSID, cacheKey: sharedCascadeKey, verifiedSameSession: false},
			{sessionID: sharedHeaderAliasSID, cacheKey: sharedHeaderKey, verifiedSameSession: false},
		}

		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			cache.setSessionAliasesPreserveForeignOwners("auth-a", "antigravity", canon1, primary1, false, []string{primary1}, candidates)
		}()
		go func() {
			defer wg.Done()
			<-start
			cache.setSessionAliasesPreserveForeignOwners("auth-b", "antigravity", canon2, primary2, false, []string{primary2}, candidates)
		}()
		close(start)
		wg.Wait()

		// Both explicit canonical bindings MUST remain intact with their own auth and canonical sessionID.
		sid1, aliases1, auth1, xa1, ok1 := cache.PeekWithBinding(primary1)
		if !ok1 || sid1 != canon1 || auth1 != "auth-a" || xa1 {
			cache.Stop()
			t.Fatalf("iter %d: primary1 = (%q, %v, %q, %v, %v), want (%q, auth-a, xa=false)", iter, sid1, aliases1, auth1, xa1, ok1, canon1)
		}
		sid2, aliases2, auth2, xa2, ok2 := cache.PeekWithBinding(primary2)
		if !ok2 || sid2 != canon2 || auth2 != "auth-b" || xa2 {
			cache.Stop()
			t.Fatalf("iter %d: primary2 = (%q, %v, %q, %v, %v), want (%q, auth-b, xa=false)", iter, sid2, aliases2, auth2, xa2, ok2, canon2)
		}

		// Neither binding group may contain the other primary key.
		cache.mu.RLock()
		entry1 := cache.entries[primary1]
		entry2 := cache.entries[primary2]
		sharedEntry, hasShared := cache.entries[sharedCascadeKey]
		cache.mu.RUnlock()
		for _, k := range entry1.aliases {
			if k == primary2 {
				cache.Stop()
				t.Fatalf("iter %d: primary1 group merged primary2: %v", iter, entry1.aliases)
			}
		}
		for _, k := range entry2.aliases {
			if k == primary1 {
				cache.Stop()
				t.Fatalf("iter %d: primary2 group merged primary1: %v", iter, entry2.aliases)
			}
		}
		if !hasShared {
			cache.Stop()
			t.Fatalf("iter %d: shared cascade alias missing", iter)
		}
		if sharedEntry.binding.sessionID != canon1 && sharedEntry.binding.sessionID != canon2 {
			cache.Stop()
			t.Fatalf("iter %d: shared cascade alias owner = %q, want %q or %q", iter, sharedEntry.binding.sessionID, canon1, canon2)
		}
		// Exactly one of the two headers won the shared alias; the other must hold zero shared aliases.
		if sharedEntry.binding.sessionID == canon1 && len(aliases2) != 0 {
			cache.Stop()
			t.Fatalf("iter %d: losing canon2 unexpectedly retained aliases %v", iter, aliases2)
		}
		if sharedEntry.binding.sessionID == canon2 && len(aliases1) != 0 {
			cache.Stop()
			t.Fatalf("iter %d: losing canon1 unexpectedly retained aliases %v", iter, aliases1)
		}
		cache.Stop()
	}

	// Verified same-session alias updates (e.g. body cascade adopting its prior FNV-only binding) MUST still succeed.
	t.Run("verified same-session alias upgrade succeeds while preserving foreign headers", func(t *testing.T) {
		cache := NewSessionCache(time.Hour)
		defer cache.Stop()

		const (
			fnvSID     = "session:1234567890"
			cascadeSID = "session:cascade-verified-1"
			fnvKey     = "antigravity::" + fnvSID + "::gemini-4-carbon-high"
			cascadeKey = "antigravity::" + cascadeSID + "::gemini-4-carbon-high"
		)
		cache.setSessionAliasesPreserveForeignOwners("auth-a", "antigravity", fnvSID, fnvKey, false, []string{fnvKey}, nil)
		cache.setSessionAliasesPreserveForeignOwners("auth-a", "antigravity", cascadeSID, cascadeKey, false, []string{cascadeKey}, []sessionAliasCandidate{
			{sessionID: fnvSID, cacheKey: fnvKey, verifiedSameSession: true},
		})
		sid, aliases, authID, _, ok := cache.PeekWithBinding(fnvKey)
		if !ok || sid != cascadeSID || authID != "auth-a" || len(aliases) != 1 || aliases[0] != fnvSID {
			t.Fatalf("verified upgrade PeekWithBinding(fnvKey) = (%q, %v, %q, %v), want (%q, [%q], auth-a, true)", sid, aliases, authID, ok, cascadeSID, fnvSID)
		}
	})
}

func TestSessionCache_PrimaryKeyMatchingForeignAliasDetachesWithoutMerging(t *testing.T) {
	t.Run("setSessionAliasesPreserveForeignOwners detaches alias key without merging foreign canonical group", func(t *testing.T) {
		cache := NewSessionCache(time.Hour)
		defer cache.Stop()

		const (
			canonH       = "header:explicit-h"
			canonCSess   = "session:cascade-c"
			canonCHeader = "header:cascade-c"
			keyH         = "antigravity::" + canonH + "::gemini-4-carbon-high"
			keyCSess     = "antigravity::" + canonCSess + "::gemini-4-carbon-high"
			keyCHeader   = "antigravity::" + canonCHeader + "::gemini-4-carbon-high"
		)

		// Header H binds to auth-a and registers body cascade C aliases.
		cache.setSessionAliasesPreserveForeignOwners("auth-a", "antigravity", canonH, keyH, false, []string{keyH}, []sessionAliasCandidate{
			{sessionID: canonCSess, cacheKey: keyCSess, verifiedSameSession: false},
			{sessionID: canonCHeader, cacheKey: keyCHeader, verifiedSameSession: false},
		})

		// Simulate selector lookup refreshing keyCSess (which moves keyCSess to aliases[0] on H's group).
		if matchedSID, _, matchedAuth, _, ok := cache.GetAndRefreshWithBinding(keyCSess); !ok || matchedSID != canonH || matchedAuth != "auth-a" {
			t.Fatalf("pre-detach GetAndRefreshWithBinding(keyCSess) = (%q, %q, %v), want (%q, auth-a, true)", matchedSID, matchedAuth, ok, canonH)
		}

		// Later request arrives with session:cascade-c as its own primary session on auth-b.
		cache.setSessionAliasesPreserveForeignOwners("auth-b", "antigravity", canonCSess, keyCSess, false, []string{keyCSess}, []sessionAliasCandidate{
			{sessionID: canonCHeader, cacheKey: keyCHeader, verifiedSameSession: false},
		})

		// H's canonical binding must remain intact on auth-a, unmerged, with crossAccount=false.
		sidH, aliasesH, authH, xaH, okH := cache.PeekWithBinding(keyH)
		if !okH || sidH != canonH || authH != "auth-a" || xaH {
			t.Fatalf("H PeekWithBinding = (%q, %v, %q, xa=%v, ok=%v), want (%q, auth-a, xa=false, ok=true)", sidH, aliasesH, authH, xaH, okH, canonH)
		}
		if len(aliasesH) != 1 || aliasesH[0] != canonCHeader {
			t.Fatalf("H aliasSessionIDs = %v, want [%q] (detached %q)", aliasesH, canonCHeader, canonCSess)
		}

		// C must have its own independent binding on auth-b without merging H.
		sidC, aliasesC, authC, xaC, okC := cache.PeekWithBinding(keyCSess)
		if !okC || sidC != canonCSess || authC != "auth-b" || xaC || len(aliasesC) != 0 {
			t.Fatalf("C PeekWithBinding = (%q, %v, %q, xa=%v, ok=%v), want (%q, nil, auth-b, xa=false, ok=true)", sidC, aliasesC, authC, xaC, okC, canonCSess)
		}

		cache.mu.RLock()
		entryH := cache.entries[keyH]
		entryC := cache.entries[keyCSess]
		cSessionGroupsLen := len(cache.sessionGroups[canonCSess])
		_, hStillInCSessionGroups := cache.sessionGroups[canonCSess][entryH.aliases[0]]
		cache.mu.RUnlock()
		for _, k := range entryH.aliases {
			if k == keyCSess {
				t.Fatalf("H group still contains detached key %q: %v", keyCSess, entryH.aliases)
			}
		}
		for _, k := range entryC.aliases {
			if k == keyH || k == keyCHeader {
				t.Fatalf("C group merged foreign key %q: %v", k, entryC.aliases)
			}
		}
		if cSessionGroupsLen != 1 || hStillInCSessionGroups {
			t.Fatalf("sessionGroups[%q] len=%d hStillLinked=%v, want len=1 hStillLinked=false", canonCSess, cSessionGroupsLen, hStillInCSessionGroups)
		}

		// Explicit header:cascade-c arriving later as primary on auth-c also detaches cleanly from H.
		cache.setSessionAliasesPreserveForeignOwners("auth-c", "antigravity", canonCHeader, keyCHeader, false, []string{keyCHeader}, nil)
		sidH2, aliasesH2, authH2, xaH2, okH2 := cache.PeekWithBinding(keyH)
		if !okH2 || sidH2 != canonH || authH2 != "auth-a" || xaH2 || len(aliasesH2) != 0 {
			t.Fatalf("H after header:C detach = (%q, %v, %q, xa=%v, ok=%v), want (%q, nil, auth-a, xa=false, ok=true)", sidH2, aliasesH2, authH2, xaH2, okH2, canonH)
		}
		sidCH, _, authCH, xaCH, okCH := cache.PeekWithBinding(keyCHeader)
		if !okCH || sidCH != canonCHeader || authCH != "auth-c" || xaCH {
			t.Fatalf("header:C PeekWithBinding = (%q, %q, xa=%v, ok=%v), want (%q, auth-c, xa=false, ok=true)", sidCH, authCH, xaCH, okCH, canonCHeader)
		}
	})

	t.Run("setAliasesWithCrossAccountPreserveForeignOwners detaches primary without tainting foreign group", func(t *testing.T) {
		cache := NewSessionCache(time.Hour)
		defer cache.Stop()

		const (
			canonH = "header:explicit-xa-h"
			canonC = "session:cascade-xa-c"
			keyH   = "antigravity::" + canonH + "::gemini-4-carbon-high"
			keyC   = "antigravity::" + canonC + "::gemini-4-carbon-high"
		)

		cache.setSessionAliasesPreserveForeignOwners("auth-a", "antigravity", canonH, keyH, false, []string{keyH}, []sessionAliasCandidate{
			{sessionID: canonC, cacheKey: keyC, verifiedSameSession: false},
		})
		cache.setAliasesWithCrossAccountPreserveForeignOwners("auth-b", "antigravity", canonC, keyC, true, []string{keyC}, nil)

		sidH, aliasesH, authH, xaH, okH := cache.PeekWithBinding(keyH)
		if !okH || sidH != canonH || authH != "auth-a" || xaH || len(aliasesH) != 0 {
			t.Fatalf("H after non-recording crossAccount detach = (%q, %v, %q, xa=%v, ok=%v), want (%q, nil, auth-a, xa=false, ok=true)", sidH, aliasesH, authH, xaH, okH, canonH)
		}
		_, _, authC, xaC, okC := cache.PeekWithBinding(keyC)
		if !okC || authC != "auth-b" || !xaC {
			t.Fatalf("C after non-recording crossAccount detach = (%q, xa=%v, ok=%v), want (auth-b, xa=true, ok=true)", authC, xaC, okC)
		}
		cache.mu.RLock()
		entryH := cache.entries[keyH]
		entryC := cache.entries[keyC]
		cache.mu.RUnlock()
		if len(entryH.aliases) != 1 || entryH.aliases[0] != keyH {
			t.Fatalf("H aliases = %v, want [%q]", entryH.aliases, keyH)
		}
		if len(entryC.aliases) != 1 || entryC.aliases[0] != keyC {
			t.Fatalf("C aliases = %v, want [%q]", entryC.aliases, keyC)
		}
	})
}

func TestSessionCache_CrossModelCrossAccountPropagationSkipsForeignAliasGroups(t *testing.T) {
	t.Parallel()

	cache := NewSessionCache(time.Hour)
	defer cache.Stop()

	const (
		canonH = "header:explicit-h-xm"
		canonC = "session:cascade-c-xm"
		keyHM1 = "antigravity::" + canonH + "::model-1"
		keyCM1 = "antigravity::" + canonC + "::model-1"
		keyHM2 = "antigravity::" + canonH + "::model-2"
		keyCM2 = "antigravity::" + canonC + "::model-2"
		keyCM3 = "antigravity::" + canonC + "::model-3"
	)

	// H binds on Model 1 and Model 2 to auth-a, registering C as an alias on both models.
	cache.setSessionAliasesPreserveForeignOwners("auth-a", "antigravity", canonH, keyHM1, false, []string{keyHM1}, []sessionAliasCandidate{
		{sessionID: canonC, cacheKey: keyCM1, verifiedSameSession: false},
	})
	cache.setSessionAliasesPreserveForeignOwners("auth-a", "antigravity", canonH, keyHM2, false, []string{keyHM2}, []sessionAliasCandidate{
		{sessionID: canonC, cacheKey: keyCM2, verifiedSameSession: false},
	})

	// C later binds independently as primary on Model 1 to auth-b.
	cache.setSessionAliasesPreserveForeignOwners("auth-b", "antigravity", canonC, keyCM1, false, []string{keyCM1}, nil)

	// H on Model 1 and Model 2 must remain on auth-a with crossAccount=false,
	// and C on Model 1 must not falsely inherit crossAccount from H's Model 2 alias group.
	if sidH1, _, authH1, xaH1, okH1 := cache.PeekWithBinding(keyHM1); !okH1 || sidH1 != canonH || authH1 != "auth-a" || xaH1 {
		t.Fatalf("H Model 1 = (%q, %q, xa=%v, ok=%v), want (%q, auth-a, xa=false, ok=true)", sidH1, authH1, xaH1, okH1, canonH)
	}
	if sidH2, _, authH2, xaH2, okH2 := cache.PeekWithBinding(keyHM2); !okH2 || sidH2 != canonH || authH2 != "auth-a" || xaH2 {
		t.Fatalf("H Model 2 = (%q, %q, xa=%v, ok=%v), want (%q, auth-a, xa=false, ok=true)", sidH2, authH2, xaH2, okH2, canonH)
	}
	if sidC1, _, authC1, xaC1, okC1 := cache.PeekWithBinding(keyCM1); !okC1 || sidC1 != canonC || authC1 != "auth-b" || xaC1 {
		t.Fatalf("C Model 1 = (%q, %q, xa=%v, ok=%v), want (%q, auth-b, xa=false, ok=true)", sidC1, authC1, xaC1, okC1, canonC)
	}

	// Bind C canonically on Model 3 to auth-b, then fail C over on Model 1 to auth-c:
	// C's own Model 3 binding must become crossAccount=true while H on Model 2 stays false.
	cache.setSessionAliasesPreserveForeignOwners("auth-b", "antigravity", canonC, keyCM3, false, []string{keyCM3}, nil)
	cache.setSessionAliasesPreserveForeignOwners("auth-c", "antigravity", canonC, keyCM1, false, []string{keyCM1}, nil)
	cache.MarkSessionCrossAccount(canonC)

	if _, _, authH2, xaH2, okH2 := cache.PeekWithBinding(keyHM2); !okH2 || authH2 != "auth-a" || xaH2 {
		t.Fatalf("H Model 2 after C failover = (%q, xa=%v, ok=%v), want (auth-a, xa=false, ok=true)", authH2, xaH2, okH2)
	}
	if _, _, authC3, xaC3, okC3 := cache.PeekWithBinding(keyCM3); !okC3 || authC3 != "auth-c" || !xaC3 {
		t.Fatalf("C Model 3 after C failover = (%q, xa=%v, ok=%v), want (auth-c, xa=true, ok=true)", authC3, xaC3, okC3)
	}

	// Non-recording crossAccount bind for C on Model 1 must also leave H on Model 2 untainted.
	cache.setAliasesWithCrossAccountPreserveForeignOwners("auth-d", "antigravity", canonC, keyCM1, true, []string{keyCM1}, nil)
	if _, _, authH2, xaH2, okH2 := cache.PeekWithBinding(keyHM2); !okH2 || authH2 != "auth-a" || xaH2 {
		t.Fatalf("H Model 2 after non-recording C crossAccount = (%q, xa=%v, ok=%v), want (auth-a, xa=false, ok=true)", authH2, xaH2, okH2)
	}

	// When H itself changes credentials on Model 1, H's own Model 2 binding MUST become crossAccount=true.
	cache.setSessionAliasesPreserveForeignOwners("auth-e", "antigravity", canonH, keyHM1, false, []string{keyHM1}, nil)
	if _, _, authH2, xaH2, okH2 := cache.PeekWithBinding(keyHM2); !okH2 || authH2 != "auth-e" || !xaH2 {
		t.Fatalf("H Model 2 after H failover = (%q, xa=%v, ok=%v), want (auth-e, xa=true, ok=true)", authH2, xaH2, okH2)
	}
}

func TestSessionCache_FallbackKeyRotationMergesWithoutOrphanWhileDetachingForeignAlias(t *testing.T) {
	t.Parallel()

	t.Run("prompt_cache_key rotation on shared conversation merges cleanly into 2 entries", func(t *testing.T) {
		cache := NewSessionCache(time.Hour)
		defer cache.Stop()

		const (
			pckOld = "pck:old"
			pckNew = "pck:new"
			convX  = "conv:X"
			keyOld = "codex::" + pckOld + "::gpt-5"
			keyNew = "codex::" + pckNew + "::gpt-5"
			keyX   = "codex::" + convX + "::gpt-5"
		)

		cache.setSessionAliasesPreserveForeignOwners("auth-a", "codex", pckOld, keyOld, false, []string{keyOld, keyX}, nil)
		if got := cache.Len(); got != 2 {
			t.Fatalf("initial cache.Len() = %d, want 2", got)
		}

		// Rotate prompt_cache_key from pck:old to pck:new on the same conversation conv:X.
		cache.setSessionAliasesPreserveForeignOwners("auth-a", "codex", pckNew, keyNew, false, []string{keyNew, keyX}, nil)

		if got := cache.Len(); got != 2 {
			t.Fatalf("after rotation cache.Len() = %d, want 2 (no orphaned pck:old)", got)
		}
		if _, okOld := cache.Get(keyOld); okOld {
			t.Fatal("orphaned pck:old entry remained after prompt_cache_key rotation")
		}
		sidNew, _, authNew, xaNew, okNew := cache.PeekWithBinding(keyNew)
		if !okNew || sidNew != pckNew || authNew != "auth-a" || xaNew {
			t.Fatalf("keyNew = (%q, %q, xa=%v, ok=%v), want (%q, auth-a, xa=false, ok=true)", sidNew, authNew, xaNew, okNew, pckNew)
		}
		sidConv, _, authConv, xaConv, okConv := cache.PeekWithBinding(keyX)
		if !okConv || sidConv != pckNew || authConv != "auth-a" || xaConv {
			t.Fatalf("keyX = (%q, %q, xa=%v, ok=%v), want (%q, auth-a, xa=false, ok=true)", sidConv, authConv, xaConv, okConv, pckNew)
		}
		cache.mu.RLock()
		groupCount := len(cache.groups)
		cache.mu.RUnlock()
		if groupCount != 1 {
			t.Fatalf("len(cache.groups) = %d, want 1 cleanly merged group", groupCount)
		}

		// Rotating again via non-recording path must also keep 2 cleanly merged entries.
		const (
			pckNext = "pck:next"
			keyNext = "codex::" + pckNext + "::gpt-5"
		)
		cache.setAliasesWithCrossAccountPreserveForeignOwners("auth-a", "codex", pckNext, keyNext, false, []string{keyNext, keyX}, nil)
		if got := cache.Len(); got != 2 {
			t.Fatalf("after non-recording rotation cache.Len() = %d, want 2", got)
		}
		if _, okPrev := cache.Get(keyNew); okPrev {
			t.Fatal("orphaned pck:new entry remained after non-recording rotation")
		}
		if gotAuth, okNext := cache.Get(keyNext); !okNext || gotAuth != "auth-a" {
			t.Fatalf("Get(keyNext) = (%q, %v), want (auth-a, true)", gotAuth, okNext)
		}
	})

	t.Run("true foreign alias collision still detaches canonical primary key", func(t *testing.T) {
		cache := NewSessionCache(time.Hour)
		defer cache.Stop()

		const (
			canonH = "header:explicit-h-rot"
			canonC = "session:cascade-c-rot"
			keyH   = "antigravity::" + canonH + "::gemini-4-carbon-high"
			keyC   = "antigravity::" + canonC + "::gemini-4-carbon-high"
		)

		cache.setSessionAliasesPreserveForeignOwners("auth-a", "antigravity", canonH, keyH, false, []string{keyH}, []sessionAliasCandidate{
			{sessionID: canonC, cacheKey: keyC, verifiedSameSession: false},
		})
		cache.setSessionAliasesPreserveForeignOwners("auth-b", "antigravity", canonC, keyC, false, []string{keyC}, nil)

		sidH, aliasesH, authH, xaH, okH := cache.PeekWithBinding(keyH)
		if !okH || sidH != canonH || authH != "auth-a" || xaH || len(aliasesH) != 0 {
			t.Fatalf("H after detach = (%q, %v, %q, xa=%v, ok=%v), want (%q, nil, auth-a, xa=false, ok=true)", sidH, aliasesH, authH, xaH, okH, canonH)
		}
		sidC, _, authC, xaC, okC := cache.PeekWithBinding(keyC)
		if !okC || sidC != canonC || authC != "auth-b" || xaC {
			t.Fatalf("C after detach = (%q, %q, xa=%v, ok=%v), want (%q, auth-b, xa=false, ok=true)", sidC, authC, xaC, okC, canonC)
		}
	})
}

func TestSessionCache_AffinityOnlyAliasesIsolatedFromCrossModelStateAndFNVPropagates(t *testing.T) {
	t.Parallel()

	t.Run("H refresh on Model 2 while C bound on Model 1 does not taint H or C", func(t *testing.T) {
		cache := NewSessionCache(time.Hour)
		defer cache.Stop()

		const (
			canonH = "header:explicit-h-refresh"
			canonC = "session:cascade-c-refresh"
			keyHM2 = "antigravity::" + canonH + "::model-2"
			keyCM2 = "antigravity::" + canonC + "::model-2"
			keyCM1 = "antigravity::" + canonC + "::model-1"
		)

		// H binds on Model 2 to auth-a carrying body cascade C as an affinity-only alias.
		cache.setSessionAliasesPreserveForeignOwners("auth-a", "antigravity", canonH, keyHM2, false, []string{keyHM2}, []sessionAliasCandidate{
			{sessionID: canonC, cacheKey: keyCM2, verifiedSameSession: false},
		})
		// C independently binds canonically on Model 1 to auth-b.
		cache.setSessionAliasesPreserveForeignOwners("auth-b", "antigravity", canonC, keyCM1, false, []string{keyCM1}, nil)

		// H refreshes on Model 2 with its original credential auth-a (first carrying candidate C, then with nil candidates).
		cache.setSessionAliasesPreserveForeignOwners("auth-a", "antigravity", canonH, keyHM2, false, []string{keyHM2}, []sessionAliasCandidate{
			{sessionID: canonC, cacheKey: keyCM2, verifiedSameSession: false},
		})
		cache.setSessionAliasesPreserveForeignOwners("auth-a", "antigravity", canonH, keyHM2, false, []string{keyHM2}, nil)

		if sidH, _, authH, xaH, okH := cache.PeekWithBinding(keyHM2); !okH || sidH != canonH || authH != "auth-a" || xaH {
			t.Fatalf("H Model 2 after refresh = (%q, %q, xa=%v, ok=%v), want (%q, auth-a, xa=false, ok=true)", sidH, authH, xaH, okH, canonH)
		}
		if sidC, _, authC, xaC, okC := cache.PeekWithBinding(keyCM1); !okC || sidC != canonC || authC != "auth-b" || xaC {
			t.Fatalf("C Model 1 after H refresh = (%q, %q, xa=%v, ok=%v), want (%q, auth-b, xa=false, ok=true)", sidC, authC, xaC, okC, canonC)
		}

		// Even if H transiently marks crossAccount=true with affinity-only alias C, C on Model 1 stays untainted.
		cache.setAliasesWithCrossAccountPreserveForeignOwners("auth-a", "antigravity", canonH, keyHM2, true, []string{keyHM2}, []sessionAliasCandidate{
			{sessionID: canonC, cacheKey: keyCM2, verifiedSameSession: false},
		})
		if _, _, authC, xaC, okC := cache.PeekWithBinding(keyCM1); !okC || authC != "auth-b" || xaC {
			t.Fatalf("C Model 1 after H transient failover = (%q, xa=%v, ok=%v), want (auth-b, xa=false, ok=true)", authC, xaC, okC)
		}
	})

	t.Run("C cross-model lookup on Model 3 ignores H affinity-only alias and returns crossAccount false", func(t *testing.T) {
		cache := NewSessionCache(time.Hour)
		defer cache.Stop()

		const (
			canonH = "header:explicit-h-lookup"
			canonC = "session:cascade-c-lookup"
			keyHM2 = "antigravity::" + canonH + "::model-2"
			keyCM2 = "antigravity::" + canonC + "::model-2"
			keyCM1 = "antigravity::" + canonC + "::model-1"
		)
		agProviders := map[string]struct{}{"antigravity": {}}

		// C binds canonically on Model 1 to auth-b.
		cache.setSessionAliasesPreserveForeignOwners("auth-b", "antigravity", canonC, keyCM1, false, []string{keyCM1}, nil)
		// H binds later on Model 2 to auth-a carrying affinity-only alias C (higher sequence number).
		cache.setSessionAliasesPreserveForeignOwners("auth-a", "antigravity", canonH, keyHM2, false, []string{keyHM2}, []sessionAliasCandidate{
			{sessionID: canonC, cacheKey: keyCM2, verifiedSameSession: false},
		})
		// Also test the reverse creation order (H binds first on Model 2, then C binds on Model 1, then H refreshes).
		const (
			canonH2 = "header:explicit-h-lookup-rev"
			canonC2 = "session:cascade-c-lookup-rev"
			keyH2M2 = "antigravity::" + canonH2 + "::model-2"
			keyC2M2 = "antigravity::" + canonC2 + "::model-2"
			keyC2M1 = "antigravity::" + canonC2 + "::model-1"
		)
		cache.setSessionAliasesPreserveForeignOwners("auth-a", "antigravity", canonH2, keyH2M2, false, []string{keyH2M2}, []sessionAliasCandidate{
			{sessionID: canonC2, cacheKey: keyC2M2, verifiedSameSession: false},
		})
		cache.setSessionAliasesPreserveForeignOwners("auth-b", "antigravity", canonC2, keyC2M1, false, []string{keyC2M1}, nil)
		cache.setSessionAliasesPreserveForeignOwners("auth-a", "antigravity", canonH2, keyH2M2, false, []string{keyH2M2}, nil)

		// Cross-model lookup for C on Model 3 must see ONLY C's auth-b with crossAccount=false.
		gotCanon, _, gotAuth, gotXA, ok := cache.latestSessionBindingWithState(canonC, agProviders)
		if !ok || gotCanon != canonC || gotAuth != "auth-b" || gotXA {
			t.Fatalf("latestSessionBindingWithState(%q) = (%q, %q, xa=%v, ok=%v), want (%q, auth-b, xa=false, ok=true)", canonC, gotCanon, gotAuth, gotXA, ok, canonC)
		}
		gotCanon2, _, gotAuth2, gotXA2, ok2 := cache.latestSessionBindingWithState(canonC2, agProviders)
		if !ok2 || gotCanon2 != canonC2 || gotAuth2 != "auth-b" || gotXA2 {
			t.Fatalf("latestSessionBindingWithState(%q) = (%q, %q, xa=%v, ok=%v), want (%q, auth-b, xa=false, ok=true)", canonC2, gotCanon2, gotAuth2, gotXA2, ok2, canonC2)
		}
	})

	t.Run("verified FNV primary on Model 1 propagates crossAccount to cascade primary on Model 2", func(t *testing.T) {
		cache := NewSessionCache(time.Hour)
		defer cache.Stop()

		const cascadeRaw = "fnv-prop-cascade-001"
		canonC := "session:" + cascadeRaw
		fnvSID := "session:" + antigravityTestFNVSessionID(cascadeRaw)
		keyFNVM1 := "antigravity::" + fnvSID + "::model-1"
		keyCM2 := "antigravity::" + canonC + "::model-2"
		keyFNVM2 := "antigravity::" + fnvSID + "::model-2"
		keyCM3 := "antigravity::" + canonC + "::model-3"

		// Model 1 has primary session:FNV(C) on auth-a.
		cache.setSessionAliasesPreserveForeignOwners("auth-a", "antigravity", fnvSID, keyFNVM1, false, []string{keyFNVM1}, nil)
		// Model 2 has primary session:C with verified FNV alias session:FNV(C) on auth-a.
		cache.setSessionAliasesPreserveForeignOwners("auth-a", "antigravity", canonC, keyCM2, false, []string{keyCM2}, []sessionAliasCandidate{
			{sessionID: fnvSID, cacheKey: keyFNVM2, verifiedSameSession: true},
		})
		// Model 3 has primary session:C (without FNV alias) on auth-a.
		cache.setSessionAliasesPreserveForeignOwners("auth-a", "antigravity", canonC, keyCM3, false, []string{keyCM3}, nil)

		// Switching credentials on Model 1 (session:FNV(C) -> auth-b) MUST mark Model 1, Model 2, and Model 3 crossAccount=true.
		cache.setSessionAliasesPreserveForeignOwners("auth-b", "antigravity", fnvSID, keyFNVM1, false, []string{keyFNVM1}, nil)

		if _, _, auth1, xa1, ok1 := cache.PeekWithBinding(keyFNVM1); !ok1 || auth1 != "auth-b" || !xa1 {
			t.Fatalf("Model 1 FNV after switch = (%q, xa=%v, ok=%v), want (auth-b, xa=true, ok=true)", auth1, xa1, ok1)
		}
		if sid2, _, auth2, xa2, ok2 := cache.PeekWithBinding(keyCM2); !ok2 || sid2 != canonC || auth2 != "auth-b" || !xa2 {
			t.Fatalf("Model 2 cascade after Model 1 FNV switch = (%q, %q, xa=%v, ok=%v), want (%q, auth-b, xa=true, ok=true)", sid2, auth2, xa2, ok2, canonC)
		}
		if sid3, _, auth3, xa3, ok3 := cache.PeekWithBinding(keyCM3); !ok3 || sid3 != canonC || auth3 != "auth-b" || !xa3 {
			t.Fatalf("Model 3 cascade after Model 1 FNV switch = (%q, %q, xa=%v, ok=%v), want (%q, auth-b, xa=true, ok=true)", sid3, auth3, xa3, ok3, canonC)
		}
	})

	t.Run("model name containing double colons detaches foreign alias cleanly without overwriting H", func(t *testing.T) {
		cache := NewSessionCache(time.Hour)
		defer cache.Stop()

		const (
			model  = "team::model"
			canonH = "header:explicit-h-colon"
			canonC = "session:cascade-c-colon"
			keyH   = "antigravity::" + canonH + "::" + model
			keyC   = "antigravity::" + canonC + "::" + model
		)

		// H binds alias C on model "team::model" to auth-a.
		cache.setSessionAliasesPreserveForeignOwners("auth-a", "antigravity", canonH, keyH, false, []string{keyH}, []sessionAliasCandidate{
			{sessionID: canonC, cacheKey: keyC, verifiedSameSession: false},
		})
		// C arrives as primary on "team::model" with auth-b -> must detach cleanly without overwriting H.
		cache.setSessionAliasesPreserveForeignOwners("auth-b", "antigravity", canonC, keyC, false, []string{keyC}, nil)

		sidH, aliasesH, authH, xaH, okH := cache.PeekWithBinding(keyH)
		if !okH || sidH != canonH || authH != "auth-a" || xaH || len(aliasesH) != 0 {
			t.Fatalf("H on %q after C detach = (%q, %v, %q, xa=%v, ok=%v), want (%q, nil, auth-a, xa=false, ok=true)", model, sidH, aliasesH, authH, xaH, okH, canonH)
		}
		sidC, aliasesC, authC, xaC, okC := cache.PeekWithBinding(keyC)
		if !okC || sidC != canonC || authC != "auth-b" || xaC || len(aliasesC) != 0 {
			t.Fatalf("C on %q after detach = (%q, %v, %q, xa=%v, ok=%v), want (%q, nil, auth-b, xa=false, ok=true)", model, sidC, aliasesC, authC, xaC, okC, canonC)
		}

		// Verify non-recording crossAccount detach on a model with "::" as well.
		const (
			canonH2 = "header:explicit-h-colon-xa"
			canonC2 = "session:cascade-c-colon-xa"
			keyH2   = "antigravity::" + canonH2 + "::" + model
			keyC2   = "antigravity::" + canonC2 + "::" + model
		)
		cache.setSessionAliasesPreserveForeignOwners("auth-a", "antigravity", canonH2, keyH2, false, []string{keyH2}, []sessionAliasCandidate{
			{sessionID: canonC2, cacheKey: keyC2, verifiedSameSession: false},
		})
		cache.setAliasesWithCrossAccountPreserveForeignOwners("auth-b", "antigravity", canonC2, keyC2, true, []string{keyC2}, nil)

		sidH2, aliasesH2, authH2, xaH2, okH2 := cache.PeekWithBinding(keyH2)
		if !okH2 || sidH2 != canonH2 || authH2 != "auth-a" || xaH2 || len(aliasesH2) != 0 {
			t.Fatalf("H2 on %q after non-recording detach = (%q, %v, %q, xa=%v, ok=%v), want (%q, nil, auth-a, xa=false, ok=true)", model, sidH2, aliasesH2, authH2, xaH2, okH2, canonH2)
		}
		_, _, authC2, xaC2, okC2 := cache.PeekWithBinding(keyC2)
		if !okC2 || authC2 != "auth-b" || !xaC2 {
			t.Fatalf("C2 on %q after non-recording detach = (%q, xa=%v, ok=%v), want (auth-b, xa=true, ok=true)", model, authC2, xaC2, okC2)
		}
	})
}

func TestSessionCache_LatestSessionBindingWithStateExpandsVerifiedIdentityPeers(t *testing.T) {
	t.Parallel()

	cache := NewSessionCache(time.Hour)
	defer cache.Stop()

	const cascadeRaw = "bfs-latest-cascade-001"
	canonC := "session:" + cascadeRaw
	fnvSID := "session:" + antigravityTestFNVSessionID(cascadeRaw)
	canonH := "header:explicit-h-bfs"
	keyFNVM1 := "antigravity::" + fnvSID + "::model-1"
	keyCM2 := "antigravity::" + canonC + "::model-2"
	keyFNVM2 := "antigravity::" + fnvSID + "::model-2"
	keyHM4 := "antigravity::" + canonH + "::model-4"
	keyCM4 := "antigravity::" + canonC + "::model-4"
	agProviders := map[string]struct{}{"antigravity": {}}

	// 1. Model 1 binds primary session:FNV(C) to auth-a.
	cache.setSessionAliasesPreserveForeignOwners("auth-a", "antigravity", fnvSID, keyFNVM1, false, []string{keyFNVM1}, nil)
	// 2. Model 2 binds primary session:C (with verified FNV alias session:FNV(C)) to auth-a.
	cache.setSessionAliasesPreserveForeignOwners("auth-a", "antigravity", canonC, keyCM2, false, []string{keyCM2}, []sessionAliasCandidate{
		{sessionID: fnvSID, cacheKey: keyFNVM2, verifiedSameSession: true},
	})
	// 3. Model 1 switches session:FNV(C) to auth-b (newer sequence).
	cache.setSessionAliasesPreserveForeignOwners("auth-b", "antigravity", fnvSID, keyFNVM1, false, []string{keyFNVM1}, nil)
	// 4. An explicit header H binds even later on Model 4 carrying C as an affinity-only alias -> must be skipped.
	cache.setSessionAliasesPreserveForeignOwners("auth-c", "antigravity", canonH, keyHM4, false, []string{keyHM4}, []sessionAliasCandidate{
		{sessionID: canonC, cacheKey: keyCM4, verifiedSameSession: false},
	})

	_, _, gotAuth, gotXA, ok := cache.latestSessionBindingWithState(canonC, agProviders)
	if !ok || gotAuth != "auth-b" || !gotXA {
		t.Fatalf("latestSessionBindingWithState(%q) = (%q, xa=%v, ok=%v), want (auth-b, xa=true, ok=true)", canonC, gotAuth, gotXA, ok)
	}
}

func TestSessionCache_AffinityAliasGroupsLifecycleAndParentLookup(t *testing.T) {
	t.Parallel()

	var clockMu sync.Mutex
	now := time.Date(2026, 11, 29, 14, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	agProviders := map[string]struct{}{"antigravity": {}}

	t.Run("set, canonical precedence, and detach update affinityAliasGroups cleanly", func(t *testing.T) {
		cache := newSessionCacheWithOptions(time.Hour, defaultMaxSessionEntries, clock)
		defer cache.Stop()

		const (
			canonH = "header:parent-h-life"
			canonC = "session:parent-c-life"
			keyHM1 = "antigravity::" + canonH + "::model-1"
			keyCM1 = "antigravity::" + canonC + "::model-1"
			keyCM2 = "antigravity::" + canonC + "::model-2"
		)

		// Set explicit-header parent H carrying affinity-only alias C on auth-b with crossAccount=true.
		cache.setSessionAliasesPreserveForeignOwners("auth-b", "antigravity", canonH, keyHM1, true, []string{keyHM1}, []sessionAliasCandidate{
			{sessionID: canonC, cacheKey: keyCM1, verifiedSameSession: false},
		})
		if _, _, gotAuth, _, ok := cache.latestSessionBindingWithState(canonC, agProviders); ok || gotAuth != "" {
			t.Fatalf("latestSessionBindingWithState(%q) = (%q, %v), want miss for affinity-only alias", canonC, gotAuth, ok)
		}
		if gotParent := cache.latestParentAffinityAuth(canonC, agProviders); gotParent != "auth-b" {
			t.Fatalf("latestParentAffinityAuth(%q) = %q, want auth-b", canonC, gotParent)
		}

		// Canonical C binding on Model 2 takes precedence over affinityAliasGroups.
		cache.setSessionAliasesPreserveForeignOwners("auth-a", "antigravity", canonC, keyCM2, false, []string{keyCM2}, nil)
		if gotParent := cache.latestParentAffinityAuth(canonC, agProviders); gotParent != "auth-a" {
			t.Fatalf("latestParentAffinityAuth(%q) with canonical binding = %q, want auth-a", canonC, gotParent)
		}

		// Detaching C on Model 1 removes H from affinityAliasGroups[canonC].
		cache.setSessionAliasesPreserveForeignOwners("auth-c", "antigravity", canonC, keyCM1, false, []string{keyCM1}, nil)
		cache.mu.RLock()
		_, stillInAff := cache.affinityAliasGroups[canonC]
		cache.mu.RUnlock()
		if stillInAff {
			t.Fatalf("affinityAliasGroups[%q] still present after detach", canonC)
		}
	})

	t.Run("capacity eviction cleans affinityAliasGroups", func(t *testing.T) {
		cache := newSessionCacheWithOptions(time.Hour, 2, clock)
		defer cache.Stop()

		const (
			canonH1 = "header:evict-h1"
			canonC1 = "session:evict-c1"
			keyH1   = "antigravity::" + canonH1 + "::model-1"
			keyC1   = "antigravity::" + canonC1 + "::model-1"
			canonH2 = "header:evict-h2"
			keyH2   = "antigravity::" + canonH2 + "::model-1"
		)

		cache.setSessionAliasesPreserveForeignOwners("auth-b", "antigravity", canonH1, keyH1, false, []string{keyH1}, []sessionAliasCandidate{
			{sessionID: canonC1, cacheKey: keyC1, verifiedSameSession: false},
		})
		if got := cache.latestParentAffinityAuth(canonC1, agProviders); got != "auth-b" {
			t.Fatalf("pre-evict latestParentAffinityAuth(%q) = %q, want auth-b", canonC1, got)
		}
		// Exceed maxEntries=2 to evict H1's 2-key group.
		cache.setSessionAliasesPreserveForeignOwners("auth-a", "antigravity", canonH2, keyH2, false, []string{keyH2}, nil)
		if got := cache.latestParentAffinityAuth(canonC1, agProviders); got != "" {
			t.Fatalf("post-evict latestParentAffinityAuth(%q) = %q, want empty", canonC1, got)
		}
		cache.mu.RLock()
		affLen := len(cache.affinityAliasGroups)
		cache.mu.RUnlock()
		if affLen != 0 {
			t.Fatalf("len(affinityAliasGroups) after eviction = %d, want 0", affLen)
		}
	})

	t.Run("TTL expiration skips read-only and cleanup removes affinityAliasGroups", func(t *testing.T) {
		cache := newSessionCacheWithOptions(5*time.Minute, defaultMaxSessionEntries, clock)
		defer cache.Stop()

		const (
			canonH = "header:expire-h"
			canonC = "session:expire-c"
			keyH   = "antigravity::" + canonH + "::model-1"
			keyC   = "antigravity::" + canonC + "::model-1"
		)

		cache.setSessionAliasesPreserveForeignOwners("auth-b", "antigravity", canonH, keyH, false, []string{keyH}, []sessionAliasCandidate{
			{sessionID: canonC, cacheKey: keyC, verifiedSameSession: false},
		})
		advance(6 * time.Minute)
		if got := cache.latestParentAffinityAuth(canonC, agProviders); got != "" {
			t.Fatalf("expired latestParentAffinityAuth(%q) = %q, want empty", canonC, got)
		}
		cache.cleanup()
		cache.mu.RLock()
		affLen := len(cache.affinityAliasGroups)
		cache.mu.RUnlock()
		if affLen != 0 {
			t.Fatalf("len(affinityAliasGroups) after expiry cleanup = %d, want 0", affLen)
		}
	})
}

func TestSessionCache_InvalidateAndCompareAndDeletePurgeAffinityAliasGroups(t *testing.T) {
	t.Parallel()

	agProviders := map[string]struct{}{"antigravity": {}}

	t.Run("Invalidate strips deleted alias from surviving group and affinityAliasGroups with colon model", func(t *testing.T) {
		cache := NewSessionCache(time.Hour)
		defer cache.Stop()

		const (
			model  = "team::model"
			canonH = "header:inv-parent-h"
			canonC = "session:inv-alias-c"
			keyH   = "antigravity::" + canonH + "::" + model
			keyC   = "antigravity::" + canonC + "::" + model
		)

		cache.setSessionAliasesPreserveForeignOwners("auth-b", "antigravity", canonH, keyH, false, []string{keyH}, []sessionAliasCandidate{
			{sessionID: canonC, cacheKey: keyC, verifiedSameSession: false},
		})
		// Refresh via primary key to ensure key-to-session mapping survives GetAndRefreshWithBinding.
		if _, _, authID, _, ok := cache.GetAndRefreshWithBinding(keyH); !ok || authID != "auth-b" {
			t.Fatalf("GetAndRefreshWithBinding(%q) = (%q, %v), want (auth-b, true)", keyH, authID, ok)
		}
		if got := cache.latestParentAffinityAuth(canonC, agProviders); got != "auth-b" {
			t.Fatalf("pre-Invalidate latestParentAffinityAuth(%q) = %q, want auth-b", canonC, got)
		}

		cache.Invalidate(keyC)

		if got := cache.latestParentAffinityAuth(canonC, agProviders); got != "" {
			t.Fatalf("post-Invalidate latestParentAffinityAuth(%q) = %q, want empty", canonC, got)
		}
		cache.mu.RLock()
		_, stillInAff := cache.affinityAliasGroups[canonC]
		cache.mu.RUnlock()
		if stillInAff {
			t.Fatalf("affinityAliasGroups[%q] still present after Invalidate(%q)", canonC, keyC)
		}
		if _, _, _, _, okC := cache.PeekWithBinding(keyC); okC {
			t.Fatalf("alias key %q still present after Invalidate", keyC)
		}
		sidH, aliasesH, authH, _, okH := cache.PeekWithBinding(keyH)
		if !okH || sidH != canonH || authH != "auth-b" || len(aliasesH) != 0 {
			t.Fatalf("surviving H binding after Invalidate(%q) = (%q, %v, %q, ok=%v), want (%q, nil, auth-b, ok=true)", keyC, sidH, aliasesH, authH, okH, canonH)
		}
	})

	t.Run("CompareAndDelete strips deleted alias from surviving group and affinityAliasGroups even after alias rotation", func(t *testing.T) {
		cache := NewSessionCache(time.Hour)
		defer cache.Stop()

		const (
			model   = "team::model"
			canonH  = "header:cad-parent-h"
			canonC1 = "session:cad-alias-c1"
			canonC2 = "session:cad-alias-c2"
			keyH    = "antigravity::" + canonH + "::" + model
			keyC1   = "antigravity::" + canonC1 + "::" + model
			keyC2   = "antigravity::" + canonC2 + "::" + model
		)

		cache.setSessionAliasesPreserveForeignOwners("auth-b", "antigravity", canonH, keyH, false, []string{keyH}, []sessionAliasCandidate{
			{sessionID: canonC1, cacheKey: keyC1, verifiedSameSession: false},
			{sessionID: canonC2, cacheKey: keyC2, verifiedSameSession: false},
		})
		// Rotate keyC1 to index 0 of entry.aliases via GetAndRefreshWithBinding.
		if _, _, authID, _, ok := cache.GetAndRefreshWithBinding(keyC1); !ok || authID != "auth-b" {
			t.Fatalf("GetAndRefreshWithBinding(%q) = (%q, %v), want (auth-b, true)", keyC1, authID, ok)
		}
		if cache.CompareAndDelete(keyC1, "auth-wrong") {
			t.Fatalf("CompareAndDelete with mismatched auth unexpectedly returned true")
		}
		if got := cache.latestParentAffinityAuth(canonC1, agProviders); got != "auth-b" {
			t.Fatalf("latestParentAffinityAuth(%q) after rejected CompareAndDelete = %q, want auth-b", canonC1, got)
		}

		if !cache.CompareAndDelete(keyC1, "auth-b") {
			t.Fatalf("CompareAndDelete(%q, auth-b) returned false, want true", keyC1)
		}
		if got := cache.latestParentAffinityAuth(canonC1, agProviders); got != "" {
			t.Fatalf("post-CompareAndDelete latestParentAffinityAuth(%q) = %q, want empty", canonC1, got)
		}
		cache.mu.RLock()
		_, c1InAff := cache.affinityAliasGroups[canonC1]
		cache.mu.RUnlock()
		if c1InAff {
			t.Fatalf("affinityAliasGroups[%q] still present after CompareAndDelete(%q)", canonC1, keyC1)
		}
		// Unrelated sibling alias C2 and parent H MUST remain intact.
		if got := cache.latestParentAffinityAuth(canonC2, agProviders); got != "auth-b" {
			t.Fatalf("sibling latestParentAffinityAuth(%q) = %q, want auth-b", canonC2, got)
		}
		sidH, aliasesH, authH, _, okH := cache.PeekWithBinding(keyH)
		if !okH || sidH != canonH || authH != "auth-b" || len(aliasesH) != 1 || aliasesH[0] != canonC2 {
			t.Fatalf("surviving H binding after deleting C1 = (%q, %v, %q, ok=%v), want (%q, [%q], auth-b, ok=true)", sidH, aliasesH, authH, okH, canonH, canonC2)
		}

		if !cache.CompareAndDelete(keyC2, "auth-b") {
			t.Fatalf("CompareAndDelete(%q, auth-b) returned false, want true", keyC2)
		}
		if got := cache.latestParentAffinityAuth(canonC2, agProviders); got != "" {
			t.Fatalf("post-CompareAndDelete latestParentAffinityAuth(%q) = %q, want empty", canonC2, got)
		}
		cache.mu.RLock()
		affLen := len(cache.affinityAliasGroups)
		cache.mu.RUnlock()
		if affLen != 0 {
			t.Fatalf("len(affinityAliasGroups) after deleting both aliases = %d, want 0", affLen)
		}
	})
}

func TestSessionCache_CapTrimmingPrunesEvictedAliasesFromMetadataAndParentIndex(t *testing.T) {
	t.Parallel()

	agProviders := map[string]struct{}{"antigravity": {}}

	t.Run("binding 70 aliases prunes evicted oldest aliases from metadata and affinityAliasGroups even after Invalidate", func(t *testing.T) {
		cache := NewSessionCache(time.Hour)
		defer cache.Stop()

		const (
			model  = "team::model"
			canonH = "header:cap-trim-parent-h"
			keyH   = "antigravity::" + canonH + "::" + model
			total  = 70
		)
		for i := 1; i <= total; i++ {
			canonC := fmt.Sprintf("session:cap-trim-c-%03d", i)
			keyC := "antigravity::" + canonC + "::" + model
			cache.setSessionAliasesPreserveForeignOwners("auth-b", "antigravity", canonH, keyH, false, []string{keyH}, []sessionAliasCandidate{
				{sessionID: canonC, cacheKey: keyC, verifiedSameSession: false},
			})
		}

		// keyH occupies 1 slot in the 64-key group cap, so 63 newest aliases (8..70) survive and 1..7 are evicted.
		survivingAliases := maxStableSessionAliases - 1
		evictedCount := total - survivingAliases

		for i := 1; i <= evictedCount; i++ {
			canonC := fmt.Sprintf("session:cap-trim-c-%03d", i)
			keyC := "antigravity::" + canonC + "::" + model
			if authID, ok := cache.Get(keyC); ok || authID != "" {
				t.Fatalf("evicted alias Get(%q) = (%q, %v), want (empty, false)", keyC, authID, ok)
			}
			if got := cache.latestParentAffinityAuth(canonC, agProviders); got != "" {
				t.Fatalf("evicted alias latestParentAffinityAuth(%q) = %q, want empty", canonC, got)
			}
		}
		for i := evictedCount + 1; i <= total; i++ {
			canonC := fmt.Sprintf("session:cap-trim-c-%03d", i)
			keyC := "antigravity::" + canonC + "::" + model
			if authID, ok := cache.Get(keyC); !ok || authID != "auth-b" {
				t.Fatalf("surviving alias Get(%q) = (%q, %v), want (auth-b, true)", keyC, authID, ok)
			}
			if got := cache.latestParentAffinityAuth(canonC, agProviders); got != "auth-b" {
				t.Fatalf("surviving alias latestParentAffinityAuth(%q) = %q, want auth-b", canonC, got)
			}
		}

		cache.mu.RLock()
		groupH := cache.groups[keyH]
		affLen := len(cache.affinityAliasGroups)
		cache.mu.RUnlock()
		if len(groupH.aliases) != maxStableSessionAliases {
			t.Fatalf("len(groupH.aliases) = %d, want %d", len(groupH.aliases), maxStableSessionAliases)
		}
		if len(groupH.binding.aliasSessionIDs) != survivingAliases || len(groupH.binding.affinityOnlyAliases) != survivingAliases || len(groupH.binding.aliasKeySessionIDs) != survivingAliases || affLen != survivingAliases {
			t.Fatalf("alias metadata counts = (aliasIDs=%d, affinityOnly=%d, keyMap=%d, affinityAliasGroups=%d), want all %d",
				len(groupH.binding.aliasSessionIDs), len(groupH.binding.affinityOnlyAliases), len(groupH.binding.aliasKeySessionIDs), affLen, survivingAliases)
		}

		// Invalidating an evicted alias (no-op) and the oldest surviving alias (c-008) must leave
		// all evicted aliases returning "" and also purge c-008 from both lookups and affinityAliasGroups.
		oldestEvictedCanon := "session:cap-trim-c-001"
		oldestEvictedKey := "antigravity::" + oldestEvictedCanon + "::" + model
		cache.Invalidate(oldestEvictedKey)
		if got := cache.latestParentAffinityAuth(oldestEvictedCanon, agProviders); got != "" {
			t.Fatalf("evicted alias latestParentAffinityAuth(%q) after Invalidate = %q, want empty", oldestEvictedCanon, got)
		}

		oldestSurvivingCanon := fmt.Sprintf("session:cap-trim-c-%03d", evictedCount+1)
		oldestSurvivingKey := "antigravity::" + oldestSurvivingCanon + "::" + model
		cache.Invalidate(oldestSurvivingKey)
		if authID, ok := cache.Get(oldestSurvivingKey); ok || authID != "" {
			t.Fatalf("invalidated surviving alias Get(%q) = (%q, %v), want (empty, false)", oldestSurvivingKey, authID, ok)
		}
		if got := cache.latestParentAffinityAuth(oldestSurvivingCanon, agProviders); got != "" {
			t.Fatalf("invalidated surviving alias latestParentAffinityAuth(%q) = %q, want empty", oldestSurvivingCanon, got)
		}
		for i := 1; i <= evictedCount; i++ {
			canonC := fmt.Sprintf("session:cap-trim-c-%03d", i)
			if got := cache.latestParentAffinityAuth(canonC, agProviders); got != "" {
				t.Fatalf("evicted alias latestParentAffinityAuth(%q) after surviving Invalidate = %q, want empty", canonC, got)
			}
		}
		newestCanon := fmt.Sprintf("session:cap-trim-c-%03d", total)
		if got := cache.latestParentAffinityAuth(newestCanon, agProviders); got != "auth-b" {
			t.Fatalf("newest surviving alias latestParentAffinityAuth(%q) = %q, want auth-b", newestCanon, got)
		}
	})

	t.Run("reordered refresh keeps promoted alias while pruning key actually dropped at cap", func(t *testing.T) {
		cache := NewSessionCache(time.Hour)
		defer cache.Stop()

		const (
			canonH = "header:cap-reorder-h"
			keyH   = "antigravity::" + canonH + "::model-1"
		)
		for i := 1; i <= maxStableSessionAliases-1; i++ {
			canonC := fmt.Sprintf("session:cap-reorder-c-%03d", i)
			keyC := "antigravity::" + canonC + "::model-1"
			cache.setSessionAliasesPreserveForeignOwners("auth-b", "antigravity", canonH, keyH, false, []string{keyH}, []sessionAliasCandidate{
				{sessionID: canonC, cacheKey: keyC, verifiedSameSession: false},
			})
		}
		// Promote c-001 to front of entry.aliases so c-002 becomes the oldest key at the tail.
		c1Canon := "session:cap-reorder-c-001"
		c1Key := "antigravity::" + c1Canon + "::model-1"
		c2Canon := "session:cap-reorder-c-002"
		c2Key := "antigravity::" + c2Canon + "::model-1"
		if _, _, authID, _, ok := cache.GetAndRefreshWithBinding(c1Key); !ok || authID != "auth-b" {
			t.Fatalf("GetAndRefreshWithBinding(%q) = (%q, %v), want (auth-b, true)", c1Key, authID, ok)
		}

		// Adding a 64th alias via non-recording update evicts tail key c-002 while keeping promoted c-001.
		c64Canon := "session:cap-reorder-c-064"
		c64Key := "antigravity::" + c64Canon + "::model-1"
		cache.setAliasesWithCrossAccountPreserveForeignOwners("auth-b", "antigravity", canonH, keyH, false, []string{keyH}, []sessionAliasCandidate{
			{sessionID: c64Canon, cacheKey: c64Key, verifiedSameSession: false},
		})

		if authID, ok := cache.Get(c2Key); ok || authID != "" {
			t.Fatalf("dropped tail alias Get(%q) = (%q, %v), want (empty, false)", c2Key, authID, ok)
		}
		if got := cache.latestParentAffinityAuth(c2Canon, agProviders); got != "" {
			t.Fatalf("dropped tail alias latestParentAffinityAuth(%q) = %q, want empty", c2Canon, got)
		}
		if authID, ok := cache.Get(c1Key); !ok || authID != "auth-b" {
			t.Fatalf("promoted alias Get(%q) = (%q, %v), want (auth-b, true)", c1Key, authID, ok)
		}
		if got := cache.latestParentAffinityAuth(c1Canon, agProviders); got != "auth-b" {
			t.Fatalf("promoted alias latestParentAffinityAuth(%q) = %q, want auth-b", c1Canon, got)
		}
		if got := cache.latestParentAffinityAuth(c64Canon, agProviders); got != "auth-b" {
			t.Fatalf("newly added non-recording alias latestParentAffinityAuth(%q) = %q, want auth-b", c64Canon, got)
		}
	})
}

func TestSessionCache_MarkSessionCrossAccountForScopeAndAuth(t *testing.T) {
	t.Parallel()

	cache := NewSessionCache(time.Hour)
	defer cache.Stop()
	cache.protectModel = func(model string) bool {
		return model == "claude-opus-4-6"
	}

	const (
		sid     = "session:scoped-cross-acct"
		callerA = "caller-a"
		callerB = "caller-b"
	)
	keyAG := sessionAffinityCacheKey("antigravity", sid, "gemini-3-flash", callerA)
	keyClaude := sessionAffinityCacheKey("claude", sid, "claude-sonnet-4-6", callerA)
	keyProt := sessionAffinityCacheKey("claude", sid, "claude-opus-4-6", callerA)
	keyOther := sessionAffinityCacheKey("claude", sid, "claude-sonnet-4-6", callerB)
	keyGlobal := sessionAffinityCacheKey("claude", sid, "claude-sonnet-4-6", "")

	cache.setSessionAliasesPreserveForeignOwners("auth-ag-2", "antigravity", sid, keyAG, false, []string{keyAG}, nil, callerA)
	cache.setSessionAliasesPreserveForeignOwners("auth-cl-1", "claude", sid, keyClaude, false, []string{keyClaude}, nil, callerA)
	cache.setSessionAliasesPreserveForeignOwners("auth-cl-1", "claude", sid, keyProt, false, []string{keyProt}, nil, callerA)
	cache.setSessionAliasesPreserveForeignOwners("auth-cl-1", "claude", sid, keyOther, false, []string{keyOther}, nil, callerB)
	cache.setSessionAliasesPreserveForeignOwners("auth-cl-1", "claude", sid, keyGlobal, false, []string{keyGlobal}, nil, "")

	cache.MarkSessionCrossAccountForScopeAndAuth(callerA, "auth-ag-2", sid)

	if _, _, _, xa, ok := cache.PeekWithBinding(keyAG); !ok || !xa {
		t.Fatalf("callerA antigravity = (xa=%v, ok=%v), want (true, true)", xa, ok)
	}
	if _, _, _, xa, ok := cache.PeekWithBinding(keyClaude); !ok || !xa {
		t.Fatalf("callerA cross-provider claude = (xa=%v, ok=%v), want (true, true)", xa, ok)
	}
	if _, _, _, xa, ok := cache.PeekWithBinding(keyProt); !ok || xa {
		t.Fatalf("callerA protected model on different auth = (xa=%v, ok=%v), want (false, true)", xa, ok)
	}
	if _, _, _, xa, ok := cache.PeekWithBinding(keyOther); !ok || xa {
		t.Fatalf("callerB isolated group = (xa=%v, ok=%v), want (false, true)", xa, ok)
	}
	if _, _, _, xa, ok := cache.PeekWithBinding(keyGlobal); !ok || xa {
		t.Fatalf("unscoped isolated group = (xa=%v, ok=%v), want (false, true)", xa, ok)
	}

	// Empty callerScope must only mark unscoped groups and never touch scoped tenants.
	cache.MarkSessionCrossAccountForAuth("auth-ag-2", sid)
	if _, _, _, xa, ok := cache.PeekWithBinding(keyGlobal); !ok || !xa {
		t.Fatalf("unscoped group after MarkSessionCrossAccountForAuth = (xa=%v, ok=%v), want (true, true)", xa, ok)
	}
	if _, _, _, xa, ok := cache.PeekWithBinding(keyOther); !ok || xa {
		t.Fatalf("callerB isolated group after unscoped mark = (xa=%v, ok=%v), want (false, true)", xa, ok)
	}
}
