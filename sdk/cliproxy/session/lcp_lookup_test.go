package session

import (
	"reflect"
	"testing"
	"time"
)

func TestMerklePrefixMatcher_LookupSession_PartialExpiration_ControllableClock(t *testing.T) {
	mockNow := time.Date(2026, 9, 9, 10, 0, 0, 0, time.UTC)
	matcher := NewMerklePrefixMatcherWithConfig(MerklePrefixMatcherConfig{TTL: 10 * time.Minute})
	matcher.nowFunc = func() time.Time { return mockNow }

	ns := "lcp:v1::openai::gpt-4o::caller"

	// 1. Bind turn 1 at T0
	bindRes1 := matcher.BindFingerprintsWithResult(ns, []string{"turn1"}, 1, "auth-1")
	sessionID := bindRes1.SessionID
	if sessionID == "" {
		t.Fatalf("expected valid sessionID on bindRes1")
	}

	// 2. Advance clock by 5 minutes and bind turn 2 (conversation growth)
	mockNow = mockNow.Add(5 * time.Minute)
	bindRes2 := matcher.BindFingerprintsWithResult(ns, []string{"turn1", "turn2"}, 1, "auth-1")
	if bindRes2.SessionID != sessionID {
		t.Fatalf("expected grown conversation to share sessionID, got %q != %q", bindRes2.SessionID, sessionID)
	}

	// Record group 2 state
	matcher.mu.Lock()
	nsObj := matcher.groups[ns]
	group2 := nsObj.groups[sequenceKey([]string{"turn1", "turn2"})]
	if group2 == nil {
		matcher.mu.Unlock()
		t.Fatalf("expected group2 to exist")
	}
	expectedExpiresAt := group2.expiresAt
	expectedAccessNumber := group2.lastAccessNumber
	matcher.mu.Unlock()

	// 3. Explicitly expire group 1 while keeping group 2 active
	matcher.mu.Lock()
	group1 := nsObj.groups[sequenceKey([]string{"turn1"})]
	if group1 == nil {
		matcher.mu.Unlock()
		t.Fatalf("expected group1 to exist")
	}
	group1.expiresAt = mockNow.Add(-time.Minute)
	matcher.mu.Unlock()

	// 4. LookupSession: must return auth-1 without error, must not report false/unbound
	authIDs, nsResult, ok := matcher.LookupSession(sessionID)
	if !ok {
		t.Fatalf("expected ok=true for partially expired session, got false")
	}
	if !reflect.DeepEqual(authIDs, []string{"auth-1"}) {
		t.Fatalf("expected [auth-1], got %v", authIDs)
	}
	if nsResult != ns {
		t.Fatalf("expected namespace %q, got %q", ns, nsResult)
	}

	// 5. Assert group 1 was removed and group 2 was NOT mutated (TTL/accessNumber untouched)
	matcher.mu.Lock()
	if nsObj.groups[sequenceKey([]string{"turn1"})] != nil {
		t.Fatalf("expected expired group1 to be removed by LookupSession")
	}
	group2After := nsObj.groups[sequenceKey([]string{"turn1", "turn2"})]
	if group2After == nil {
		t.Fatalf("expected active group2 to still exist")
	}
	if !group2After.expiresAt.Equal(expectedExpiresAt) {
		t.Fatalf("group2 expiresAt was modified: original=%v, after=%v", expectedExpiresAt, group2After.expiresAt)
	}
	if group2After.lastAccessNumber != expectedAccessNumber {
		t.Fatalf("group2 lastAccessNumber was modified: original=%d, after=%d", expectedAccessNumber, group2After.lastAccessNumber)
	}
	matcher.mu.Unlock()

	// 6. Advance clock past group 2 expiration
	mockNow = mockNow.Add(15 * time.Minute)
	authIDsExpired, _, okExpired := matcher.LookupSession(sessionID)
	if okExpired || len(authIDsExpired) > 0 {
		t.Fatalf("expected ok=false for completely expired session, got %v ok=%v", authIDsExpired, okExpired)
	}
}

func TestMerklePrefixMatcher_LookupSession_ConflictingTrajectories(t *testing.T) {
	matcher := NewMerklePrefixMatcherWithConfig(MerklePrefixMatcherConfig{TTL: 10 * time.Minute})
	ns := "lcp:v1::openai::gpt-4o::caller"

	bindRes1 := matcher.BindFingerprintsWithResult(ns, []string{"turnA"}, 1, "auth-a")
	sessionID := bindRes1.SessionID

	// Manually inject a second group with different authID sharing the same sessionID
	matcher.mu.Lock()
	groupConflict := &lcpGroup{
		key:              sequenceKey([]string{"turnA", "turnB"}),
		namespace:        ns,
		authID:           "auth-b",
		sessionID:        sessionID,
		minPrefixLength:  1,
		fingerprints:     []string{"turnA", "turnB"},
		prefixKeys:       rollingPrefixKeys([]string{"turnA", "turnB"}),
		expiresAt:        time.Now().Add(10 * time.Minute),
		lastAccessNumber: matcher.nextAccessNumberLocked(),
	}
	matcher.addGroupLocked(groupConflict)
	matcher.mu.Unlock()

	authIDs, _, ok := matcher.LookupSession(sessionID)
	if !ok {
		t.Fatalf("expected ok=true")
	}
	expected := []string{"auth-a", "auth-b"}
	if !reflect.DeepEqual(authIDs, expected) {
		t.Fatalf("expected conflicting auths %v, got %v", expected, authIDs)
	}
}

func TestMerklePrefixMatcher_PeekSession_ReadOnlyDoesNotDeleteExpired(t *testing.T) {
	mockNow := time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)
	matcher := NewMerklePrefixMatcherWithConfig(MerklePrefixMatcherConfig{
		TTL:     10 * time.Minute,
		NowFunc: func() time.Time { return mockNow },
	})

	ns := "lcp:v1::antigravity::*::caller"
	bindRes1 := matcher.BindFingerprintsWithResult(ns, []string{"t1"}, 1, "auth-expired")
	sessionID := bindRes1.SessionID
	mockNow = mockNow.Add(5 * time.Minute)
	_ = matcher.BindFingerprintsWithResult(ns, []string{"t1", "t2"}, 1, "auth-live")

	matcher.mu.Lock()
	nsObj := matcher.groups[ns]
	group1 := nsObj.groups[sequenceKey([]string{"t1"})]
	group2 := nsObj.groups[sequenceKey([]string{"t1", "t2"})]
	group1.expiresAt = mockNow.Add(-time.Minute)
	opsBefore := matcher.operations
	groupCountBefore := matcher.groupCount
	exp2Before := group2.expiresAt
	acc2Before := group2.lastAccessNumber
	matcher.mu.Unlock()

	authIDs, nsOut, ok := matcher.PeekSession(sessionID)
	if !ok || nsOut != ns || !reflect.DeepEqual(authIDs, []string{"auth-live"}) {
		t.Fatalf("PeekSession() = (%v, %q, %v), want ([auth-live], %q, true)", authIDs, nsOut, ok, ns)
	}

	matcher.mu.Lock()
	if nsObj.groups[sequenceKey([]string{"t1"})] == nil {
		matcher.mu.Unlock()
		t.Fatal("PeekSession unexpectedly deleted expired group1")
	}
	if matcher.operations != opsBefore || matcher.groupCount != groupCountBefore {
		matcher.mu.Unlock()
		t.Fatalf("PeekSession mutated matcher counters: ops=%d/%d groupCount=%d/%d", matcher.operations, opsBefore, matcher.groupCount, groupCountBefore)
	}
	if !group2.expiresAt.Equal(exp2Before) || group2.lastAccessNumber != acc2Before {
		matcher.mu.Unlock()
		t.Fatal("PeekSession mutated active group2 TTL or accessNumber")
	}
	matcher.mu.Unlock()

	mockNow = mockNow.Add(15 * time.Minute)
	if expiredIDs, _, okExpired := matcher.PeekSession(sessionID); okExpired || len(expiredIDs) != 0 {
		t.Fatalf("PeekSession() after full expiry = (%v, %v), want empty/false", expiredIDs, okExpired)
	}
	matcher.mu.Lock()
	if len(nsObj.groups) != 2 {
		matcher.mu.Unlock()
		t.Fatalf("PeekSession deleted expired entries: len(groups)=%d, want 2", len(nsObj.groups))
	}
	matcher.mu.Unlock()
}

func TestMerklePrefixMatcher_PeekLatestSessionBinding_PrefersLatestAndRejectsTie(t *testing.T) {
	t.Run("prefers latest non-pending auth over lexicographically smaller earlier auth", func(t *testing.T) {
		mockNow := time.Date(2026, 11, 27, 11, 0, 0, 0, time.UTC)
		matcher := NewMerklePrefixMatcherWithConfig(MerklePrefixMatcherConfig{
			TTL:     10 * time.Minute,
			NowFunc: func() time.Time { return mockNow },
		})

		ns := "lcp:v1::antigravity::*::caller"
		bind1 := matcher.BindFingerprintsWithResult(ns, []string{"t1"}, 1, "auth-a")
		sessionID := bind1.SessionID
		mockNow = mockNow.Add(1 * time.Minute)
		bind2 := matcher.BindFingerprintsWithResult(ns, []string{"t1", "t2"}, 1, "auth-z")
		if bind2.SessionID != sessionID {
			t.Fatalf("expected shared sessionID, got %q != %q", bind2.SessionID, sessionID)
		}

		// Both prefixes are live and unexpired; auth-z is strictly newer than auth-a.
		binding, ok := matcher.PeekLatestSessionBinding(sessionID)
		if !ok || binding.Ambiguous {
			t.Fatalf("PeekLatestSessionBinding() = (%+v, %v), want ok=true ambiguous=false", binding, ok)
		}
		if binding.AuthID != "auth-z" || !binding.CrossAccount {
			t.Fatalf("PeekLatestSessionBinding() = %+v, want AuthID=auth-z CrossAccount=true", binding)
		}

		ordered, nsOut, okPeek := matcher.PeekSession(sessionID)
		if !okPeek || nsOut != ns || !reflect.DeepEqual(ordered, []string{"auth-z", "auth-a"}) {
			t.Fatalf("PeekSession() = (%v, %q, %v), want ([auth-z auth-a], %q, true)", ordered, nsOut, okPeek, ns)
		}
	})

	t.Run("rejects exact recency and expiry tie as ambiguous", func(t *testing.T) {
		mockNow := time.Date(2026, 11, 27, 11, 0, 0, 0, time.UTC)
		matcher := NewMerklePrefixMatcherWithConfig(MerklePrefixMatcherConfig{
			TTL:     10 * time.Minute,
			NowFunc: func() time.Time { return mockNow },
		})

		ns := "lcp:v1::antigravity::*::caller-tie"
		bind1 := matcher.BindFingerprintsWithResult(ns, []string{"t1"}, 1, "auth-a")
		sessionID := bind1.SessionID

		matcher.mu.Lock()
		nsObj := matcher.groups[ns]
		group1 := nsObj.groups[sequenceKey([]string{"t1"})]
		group2 := &lcpGroup{
			key:              sequenceKey([]string{"t1", "t2"}),
			namespace:        ns,
			authID:           "auth-z",
			sessionID:        sessionID,
			minPrefixLength:  1,
			fingerprints:     []string{"t1", "t2"},
			prefixKeys:       rollingPrefixKeys([]string{"t1", "t2"}),
			expiresAt:        group1.expiresAt,
			lastAccessNumber: group1.lastAccessNumber,
		}
		matcher.addGroupLocked(group2)
		group2.lastAccessNumber = group1.lastAccessNumber
		matcher.mu.Unlock()

		binding, ok := matcher.PeekLatestSessionBinding(sessionID)
		if ok || !binding.Ambiguous {
			t.Fatalf("PeekLatestSessionBinding() on tie = (%+v, %v), want Ambiguous=true ok=false", binding, ok)
		}
	})

	t.Run("ignores home-pending only session", func(t *testing.T) {
		mockNow := time.Date(2026, 11, 27, 11, 0, 0, 0, time.UTC)
		matcher := NewMerklePrefixMatcherWithConfig(MerklePrefixMatcherConfig{
			TTL:     10 * time.Minute,
			NowFunc: func() time.Time { return mockNow },
		})
		ns := "lcp:v1::antigravity::*::caller-pending"
		pending := matcher.BindFingerprintsWithResult(ns, []string{"t1"}, 1, "home-pending")
		binding, ok := matcher.PeekLatestSessionBinding(pending.SessionID)
		if ok || binding.Ambiguous {
			t.Fatalf("PeekLatestSessionBinding() for home-pending = (%+v, %v), want ok=false ambiguous=false", binding, ok)
		}
	})
}

func TestMerklePrefixMatcher_MatchCompactionLineage_IndexedSemantics(t *testing.T) {
	now := time.Date(2026, 9, 9, 10, 0, 0, 0, time.UTC)
	tail := []string{"tail-1", "tail-2", "tail-3"}
	query := append([]string{"env-sys", "summary-query"}, tail...)
	queryEnv := fallbackEnvironmentDigest(query, 2)
	queryKeys := rollingPrefixKeys(query)

	t.Run("selects unique leaf across deep chain and ignores cross-namespace parent", func(t *testing.T) {
		m := NewMerklePrefixMatcherWithConfig(MerklePrefixMatcherConfig{TTL: time.Hour})
		m.nowFunc = func() time.Time { return now }
		ns := "lcp:v1::claude::default"
		otherNS := "lcp:v1::openai::default"

		m.mu.Lock()
		defer m.mu.Unlock()
		nsObj := m.namespaceLocked(ns)
		m.addGroupLocked(&lcpGroup{
			namespace:         ns,
			key:               sequenceKey([]string{"env-sys", "s0", "tail-1", "tail-2", "tail-3"}),
			authID:            "auth-1",
			sessionID:         "sess-root",
			fingerprints:      []string{"env-sys", "s0", "tail-1", "tail-2", "tail-3"},
			tailFingerprints:  tail,
			environmentDigest: queryEnv,
			expiresAt:         now.Add(time.Hour),
		})
		m.addGroupLocked(&lcpGroup{
			namespace:         ns,
			key:               sequenceKey([]string{"env-sys", "s1", "tail-1", "tail-2", "tail-3"}),
			authID:            "auth-1",
			sessionID:         "sess-mid",
			parentSessionID:   "sess-root",
			isCompaction:      true,
			fingerprints:      []string{"env-sys", "s1", "tail-1", "tail-2", "tail-3"},
			tailFingerprints:  tail,
			environmentDigest: queryEnv,
			expiresAt:         now.Add(time.Hour),
		})
		m.addGroupLocked(&lcpGroup{
			namespace:         ns,
			key:               sequenceKey([]string{"env-sys", "s2", "tail-1", "tail-2", "tail-3"}),
			authID:            "auth-1",
			sessionID:         "sess-leaf",
			parentSessionID:   "sess-mid",
			isCompaction:      true,
			fingerprints:      []string{"env-sys", "s2", "tail-1", "tail-2", "tail-3"},
			tailFingerprints:  tail,
			environmentDigest: queryEnv,
			expiresAt:         now.Add(time.Hour),
		})
		// Same session ID in another namespace points to sess-leaf as its parent;
		// must not treat sess-leaf as an ancestor within ns.
		m.addGroupLocked(&lcpGroup{
			namespace:         otherNS,
			key:               sequenceKey([]string{"env-sys", "other", "tail-1", "tail-2", "tail-3"}),
			authID:            "auth-2",
			sessionID:         "sess-mid",
			parentSessionID:   "sess-leaf",
			fingerprints:      []string{"env-sys", "other", "tail-1", "tail-2", "tail-3"},
			tailFingerprints:  tail,
			environmentDigest: queryEnv,
			expiresAt:         now.Add(time.Hour),
		})

		match, ok := m.matchCompactionLocked(nsObj, ns, query, tail, queryEnv, queryKeys, 2, 0, now, false)
		if !ok || match.BoundSessionID != "sess-leaf" {
			t.Fatalf("matchCompactionLocked() = (%+v, %v), want BoundSessionID=sess-leaf", match, ok)
		}
	})

	t.Run("mutual parent cycle leaves no unique candidate", func(t *testing.T) {
		m := NewMerklePrefixMatcherWithConfig(MerklePrefixMatcherConfig{TTL: time.Hour})
		m.nowFunc = func() time.Time { return now }
		ns := "lcp:v1::claude::cycle"

		m.mu.Lock()
		defer m.mu.Unlock()
		nsObj := m.namespaceLocked(ns)
		m.addGroupLocked(&lcpGroup{
			namespace:         ns,
			key:               sequenceKey([]string{"env-sys", "a", "tail-1", "tail-2", "tail-3"}),
			authID:            "auth-1",
			sessionID:         "sess-a",
			parentSessionID:   "sess-b",
			fingerprints:      []string{"env-sys", "a", "tail-1", "tail-2", "tail-3"},
			tailFingerprints:  tail,
			environmentDigest: queryEnv,
			expiresAt:         now.Add(time.Hour),
		})
		m.addGroupLocked(&lcpGroup{
			namespace:         ns,
			key:               sequenceKey([]string{"env-sys", "b", "tail-1", "tail-2", "tail-3"}),
			authID:            "auth-1",
			sessionID:         "sess-b",
			parentSessionID:   "sess-a",
			fingerprints:      []string{"env-sys", "b", "tail-1", "tail-2", "tail-3"},
			tailFingerprints:  tail,
			environmentDigest: queryEnv,
			expiresAt:         now.Add(time.Hour),
		})

		if match, ok := m.matchCompactionLocked(nsObj, ns, query, tail, queryEnv, queryKeys, 2, 0, now, false); ok {
			t.Fatalf("expected cyclic lineage to be ambiguous, got %+v", match)
		}
	})

	t.Run("self-parent edge does not eliminate a unique candidate", func(t *testing.T) {
		m := NewMerklePrefixMatcherWithConfig(MerklePrefixMatcherConfig{TTL: time.Hour})
		m.nowFunc = func() time.Time { return now }
		ns := "lcp:v1::claude::self"

		m.mu.Lock()
		defer m.mu.Unlock()
		nsObj := m.namespaceLocked(ns)
		m.addGroupLocked(&lcpGroup{
			namespace:         ns,
			key:               sequenceKey([]string{"env-sys", "root", "tail-1", "tail-2", "tail-3"}),
			authID:            "auth-1",
			sessionID:         "sess-root",
			parentSessionID:   "sess-root",
			fingerprints:      []string{"env-sys", "root", "tail-1", "tail-2", "tail-3"},
			tailFingerprints:  tail,
			environmentDigest: queryEnv,
			expiresAt:         now.Add(time.Hour),
		})
		m.addGroupLocked(&lcpGroup{
			namespace:         ns,
			key:               sequenceKey([]string{"env-sys", "child", "tail-1", "tail-2", "tail-3"}),
			authID:            "auth-1",
			sessionID:         "sess-child",
			parentSessionID:   "sess-root",
			fingerprints:      []string{"env-sys", "child", "tail-1", "tail-2", "tail-3"},
			tailFingerprints:  tail,
			environmentDigest: queryEnv,
			expiresAt:         now.Add(time.Hour),
		})

		match, ok := m.matchCompactionLocked(nsObj, ns, query, tail, queryEnv, queryKeys, 2, 0, now, false)
		if !ok || match.BoundSessionID != "sess-child" {
			t.Fatalf("matchCompactionLocked() = (%+v, %v), want BoundSessionID=sess-child", match, ok)
		}
	})
}
