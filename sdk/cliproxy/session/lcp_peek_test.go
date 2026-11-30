package session

import (
	"sync"
	"testing"
	"time"
)

func testTextTurn(role, value string) CanonicalTurn {
	return CanonicalTurn{
		Role:  role,
		Parts: []CanonicalPart{{Kind: "text", Value: value}},
	}
}

func TestMerklePrefixMatcherPeekDoesNotRefreshTTLOrLRU(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	matcher := NewMerklePrefixMatcherWithConfig(MerklePrefixMatcherConfig{
		TTL:       10 * time.Minute,
		MaxGroups: 2,
		NowFunc:   func() time.Time { return now },
	})

	const ns = "lcp:v1::antigravity::*::caller-peek"
	turnsA := []CanonicalTurn{
		testTextTurn("user", "session A prompt"),
		testTextTurn("model", "session A reply"),
		testTextTurn("user", "session A follow-up"),
	}
	turnsB := []CanonicalTurn{
		testTextTurn("user", "session B prompt"),
	}
	turnsC := []CanonicalTurn{
		testTextTurn("user", "session C prompt"),
	}

	bindA := matcher.BindWithResult(ns, turnsA, "auth-a")
	_ = matcher.BindWithResult(ns, turnsB, "auth-b")

	// Advance clock to 9m (1m before expiry) and peek session A with a fork-like keepalive tail.
	now = now.Add(9 * time.Minute)
	keepaliveTurns := []CanonicalTurn{
		testTextTurn("user", "session A prompt"),
		testTextTurn("model", "session A reply"),
		testTextTurn("user", "."),
	}
	fps, minLen, tails, env := matcher.PrepareExt(keepaliveTurns)
	match, ok := matcher.PeekFingerprintsWithContext(ns, fps, tails, env, minLen)
	if !ok {
		t.Fatal("PeekFingerprintsWithContext() = miss, want hit")
	}
	if match.AuthID != "auth-a" {
		t.Fatalf("match.AuthID = %q, want auth-a", match.AuthID)
	}
	if !match.IsFork {
		t.Fatal("expected trimmed keepalive tail to appear fork-like")
	}
	if match.BoundSessionID != bindA.SessionID {
		t.Fatalf("match.BoundSessionID = %q, want original bound session %q", match.BoundSessionID, bindA.SessionID)
	}
	if match.AccessNumber != bindA.AccessNumber {
		t.Fatalf("Peek mutated AccessNumber: got %d, want %d", match.AccessNumber, bindA.AccessNumber)
	}

	// Inserting a third group at MaxGroups=2 must still evict session A (oldest in LRU),
	// proving Peek did not promote session A ahead of session B.
	_ = matcher.BindWithResult(ns, turnsC, "auth-c")
	if _, stillPresent := matcher.Peek(ns, turnsA); stillPresent {
		t.Fatal("session A should have been evicted as LRU because Peek must not promote it")
	}
	if _, stillIndexed := matcher.sessionGroups[bindA.SessionID]; stillIndexed {
		t.Fatal("eviction left the group in the session index")
	}
	if gotB, okB := matcher.Peek(ns, turnsB); !okB || gotB.AuthID != "auth-b" {
		t.Fatalf("session B = (%+v, %v), want auth-b still present", gotB, okB)
	}

	// Advance past original 10m TTL of session B; repeated Peeks at 9m50s must not keep it alive.
	now = time.Date(2026, 11, 27, 12, 9, 50, 0, time.UTC)
	if _, okB := matcher.Peek(ns, turnsB); !okB {
		t.Fatal("session B should still be live at 9m50s")
	}
	now = time.Date(2026, 11, 27, 12, 10, 1, 0, time.UTC)
	if _, okB := matcher.Peek(ns, turnsB); okB {
		t.Fatal("session B should have expired at original 10m TTL despite Peek")
	}
}

func TestMerklePrefixMatcherCrossAccountHistoryPropagation(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	matcher := NewMerklePrefixMatcherWithConfig(MerklePrefixMatcherConfig{
		TTL:     time.Hour,
		NowFunc: func() time.Time { return now },
	})
	const ns = "lcp:v1::antigravity::*::caller-xa"

	turn1 := []CanonicalTurn{testTextTurn("user", "turn 1")}
	turn2 := []CanonicalTurn{
		testTextTurn("user", "turn 1"),
		testTextTurn("model", "reply 1"),
		testTextTurn("user", "turn 2"),
	}
	turn3 := []CanonicalTurn{
		testTextTurn("user", "turn 1"),
		testTextTurn("model", "reply 1"),
		testTextTurn("user", "turn 2"),
		testTextTurn("model", "reply 2"),
		testTextTurn("user", "turn 3"),
	}

	// Turn 1 binds to auth-a -> not cross-account yet.
	matcher.BindWithResult(ns, turn1, "auth-a")
	if m, ok := matcher.Peek(ns, turn2); !ok || m.CrossAccount {
		t.Fatalf("before failover: match=(%+v, %v), want CrossAccount=false", m, ok)
	}

	// Turn 2 fails over and rebinds to auth-b -> marks crossAccount=true.
	bind2 := matcher.BindWithResult(ns, turn2, "auth-b")
	if !bind2.CrossAccount {
		t.Fatalf("after A->B failover: bind2.CrossAccount = false, want true")
	}
	if m, ok := matcher.Peek(ns, turn3); !ok || !m.CrossAccount || m.AuthID != "auth-b" {
		t.Fatalf("after A->B failover: match=(%+v, %v), want auth-b with CrossAccount=true", m, ok)
	}
	// Peer turn 1 node in the same session must also reflect crossAccount=true.
	if m1, ok1 := matcher.Peek(ns, turn1); !ok1 || !m1.CrossAccount {
		t.Fatalf("peer turn 1 after A->B failover: match=(%+v, %v), want CrossAccount=true", m1, ok1)
	}
}

func TestMerklePrefixMatcherPeekStrictlyReadOnlyAndConcurrent(t *testing.T) {
	var clockMu sync.RWMutex
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	matcher := NewMerklePrefixMatcherWithConfig(MerklePrefixMatcherConfig{
		TTL: 10 * time.Minute,
		NowFunc: func() time.Time {
			clockMu.RLock()
			defer clockMu.RUnlock()
			return now
		},
	})
	const ns = "lcp:v1::antigravity::*::caller-ro"

	turns := []CanonicalTurn{
		testTextTurn("user", "step 1"),
		testTextTurn("model", "ack 1"),
		testTextTurn("user", "step 2"),
		testTextTurn("model", "ack 2"),
		testTextTurn("user", "step 3"),
	}
	compacted := []CanonicalTurn{
		testTextTurn("user", "<summary>steps 1-2</summary>"),
		testTextTurn("model", "ack 2"),
		testTextTurn("user", "step 3"),
		testTextTurn("user", "step 4"),
	}

	matcher.BindWithResult(ns, turns, "auth-ro")
	opsBefore := matcher.operations

	// Concurrent read-only Peeks under RLock must be race-free and never increment operations.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				if match, ok := matcher.Peek(ns, turns); !ok || match.AuthID != "auth-ro" {
					t.Errorf("concurrent Peek(turns) = (%+v, %v), want auth-ro", match, ok)
					return
				}
				if match, ok := matcher.Peek(ns, compacted); !ok || match.AuthID != "auth-ro" || !match.IsCompaction {
					t.Errorf("concurrent Peek(compacted) = (%+v, %v), want compaction hit on auth-ro", match, ok)
					return
				}
			}
		}()
	}
	wg.Wait()

	if matcher.operations != opsBefore {
		t.Fatalf("Peek mutated operations counter: got %d, want %d", matcher.operations, opsBefore)
	}

	// Expire entry and confirm Peek skips expired compaction tails inline without sweeping or matching.
	clockMu.Lock()
	now = now.Add(11 * time.Minute)
	clockMu.Unlock()
	if match, ok := matcher.Peek(ns, compacted); ok {
		t.Fatalf("expired compaction entry matched on Peek: %+v", match)
	}
	if matcher.operations != opsBefore {
		t.Fatalf("expired Peek mutated operations counter: got %d, want %d", matcher.operations, opsBefore)
	}
}

func TestMerkleSessionGroupIndexKeepsNamespaceAndGeneration(t *testing.T) {
	matcher := NewMerklePrefixMatcher(time.Hour)
	const namespace, otherNS = "lcp:v1::antigravity::*::test-a", "lcp:v1::antigravity::*::test-b"
	const sessionID, authID = "test-session", "test-auth"
	turns := []CanonicalTurn{testTextTurn("user", "conversation")}
	fps, minLen, tails, env := matcher.PrepareExt(turns)
	bind := func(ns, id string) MerklePrefixBindResult {
		return matcher.BindFingerprintsWithSessionID(ns, fps, tails, env, minLen, authID, id)
	}
	initial := bind(namespace, sessionID)
	bind(otherNS, sessionID)
	if !matcher.MarkCrossAccountSession(namespace, sessionID) {
		t.Fatal("failed to mark the indexed group")
	}
	if other, ok := matcher.Peek(otherNS, turns); !ok || other.CrossAccount {
		t.Fatalf("other namespace changed: (%+v, %v)", other, ok)
	}
	bind(namespace, "new-test-session")
	if matcher.RemoveSessionBefore(namespace, sessionID, authID, initial.AccessNumber) {
		t.Fatal("the old session still indexes the rebound group")
	}
	if matcher.RemoveSessionBefore(namespace, "new-test-session", authID, initial.AccessNumber) {
		t.Fatal("the stale generation removed a newer group")
	}
	if got, ok := matcher.PeekLatestSessionBinding(sessionID); !ok || got.Namespace != otherNS {
		t.Fatalf("old identity = (%+v, %v), want existing group in %s", got, ok, otherNS)
	}
	matcher.InvalidateAuth(authID)
	if len(matcher.sessionGroups) != 0 {
		t.Fatalf("invalidated groups remain in the index: %v", matcher.sessionGroups)
	}
	bind(namespace, sessionID)
	matcher.Clear()
	if _, ok := matcher.PeekLatestSessionBinding(sessionID); ok || len(matcher.sessionGroups) != 0 {
		t.Fatal("cleared groups remain indexed")
	}
}
