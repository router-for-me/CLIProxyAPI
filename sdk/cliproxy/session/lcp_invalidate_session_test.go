package session

import (
	"fmt"
	"testing"
	"time"
)

func TestMerklePrefixMatcherInvalidateSessionAndGenerationGuard(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	matcher := NewMerklePrefixMatcherWithConfig(MerklePrefixMatcherConfig{
		TTL:       time.Hour,
		MaxGroups: 16,
		NowFunc:   func() time.Time { return now },
	})

	textTurn := func(role, text string) CanonicalTurn {
		return CanonicalTurn{Role: role, Parts: []CanonicalPart{{Kind: "text", Value: text}}}
	}
	turnsA := []CanonicalTurn{
		textTurn("user", "session A first turn"),
		textTurn("assistant", "session A reply"),
	}
	turnsB := []CanonicalTurn{
		textTurn("user", "session B first turn"),
		textTurn("assistant", "session B reply"),
	}

	resA := matcher.BindWithResult("claude::claude-opus-5-5", turnsA, "auth-a")
	resB := matcher.BindWithResult("claude::claude-opus-5-5", turnsB, "auth-a")
	if resA.SessionID == "" || resB.SessionID == "" || resA.SessionID == resB.SessionID {
		t.Fatalf("unexpected bound session IDs: A=%q B=%q", resA.SessionID, resB.SessionID)
	}

	// Capture fingerprints and generation from before the release (simulating an in-flight request).
	fpA, minPrefA, tailA, envA := matcher.PrepareExt(turnsA)
	preReleaseGen := resA.AccessNumber

	// Release only session A.
	if removed := matcher.InvalidateSession(resA.SessionID); removed != 1 {
		t.Fatalf("InvalidateSession(A) removed = %d, want 1", removed)
	}
	if _, ok := matcher.Peek("claude::claude-opus-5-5", turnsA); ok {
		t.Fatal("session A remained bound after InvalidateSession")
	}
	if matchB, ok := matcher.Peek("claude::claude-opus-5-5", turnsB); !ok || matchB.AuthID != "auth-a" {
		t.Fatalf("unrelated session B was disturbed: match=%+v ok=%v", matchB, ok)
	}

	// Stale in-flight touch from preReleaseGen must not resurrect session A, even after TTL passes.
	now = now.Add(2 * time.Hour)
	if touched := matcher.TouchFingerprintsWithSessionIDIfNotReleased("claude::claude-opus-5-5", fpA, tailA, envA, minPrefA, "auth-a", resA.SessionID, preReleaseGen); touched {
		t.Fatal("stale in-flight Touch resurrected released session A")
	}
	if _, ok := matcher.Peek("claude::claude-opus-5-5", turnsA); ok {
		t.Fatal("stale Touch created a binding for released session A")
	}

	// A new selection starting after the release can bind session A to auth-b.
	postReleaseGen := matcher.CurrentGeneration()
	newBind, okBind := matcher.BindFingerprintsWithSessionIDIfNotReleased("claude::claude-opus-5-5", fpA, tailA, envA, minPrefA, "auth-b", "", postReleaseGen)
	if !okBind || newBind.SessionID == "" {
		t.Fatalf("post-release Bind failed: res=%+v ok=%v", newBind, okBind)
	}
	if matchA, ok := matcher.Peek("claude::claude-opus-5-5", turnsA); !ok || matchA.AuthID != "auth-b" {
		t.Fatalf("session A after post-release Bind = (%+v, %v), want auth-b", matchA, ok)
	}
}

func TestMerklePrefixMatcherInvalidateAuthCountAndPreReleaseUnboundSession(t *testing.T) {
	matcher := NewMerklePrefixMatcherWithConfig(MerklePrefixMatcherConfig{
		TTL:       time.Hour,
		MaxGroups: 4,
	})

	textTurn := func(role, text string) CanonicalTurn {
		return CanonicalTurn{Role: role, Parts: []CanonicalPart{{Kind: "text", Value: text}}}
	}
	turns := []CanonicalTurn{
		textTurn("user", "unbound derived session turn"),
	}
	fp, minPref, tail, env := matcher.PrepareExt(turns)
	prefixKeys := rollingPrefixKeys(fp)
	derivedSessionID := newLCPSessionID("claude::claude-opus-5-5", prefixKeys[minPref-1])

	startGen := matcher.CurrentGeneration()
	if removed := matcher.InvalidateSession(derivedSessionID); removed != 0 {
		t.Fatalf("InvalidateSession(unbound) = %d, want 0", removed)
	}
	if _, ok := matcher.BindFingerprintsWithSessionIDIfNotReleased("claude::claude-opus-5-5", fp, tail, env, minPref, "auth-a", "", startGen); ok {
		t.Fatal("stale Bind succeeded for pre-released derived session")
	}

	// Verify InvalidateAuthCount removes all bindings on auth-a and blocks stale touch.
	b1 := matcher.BindWithResult("claude::claude-opus-5-5", []CanonicalTurn{textTurn("user", "t1")}, "auth-a")
	b2 := matcher.BindWithResult("claude::claude-opus-5-5", []CanonicalTurn{textTurn("user", "t2")}, "auth-a")
	_ = matcher.BindWithResult("claude::claude-opus-5-5", []CanonicalTurn{textTurn("user", "t3")}, "auth-b")

	if removed := matcher.InvalidateAuthCount("auth-a"); removed != 2 {
		t.Fatalf("InvalidateAuthCount(auth-a) = %d, want 2", removed)
	}
	fp1, minPref1, tail1, env1 := matcher.PrepareExt([]CanonicalTurn{textTurn("user", "t1")})
	if matcher.TouchFingerprintsWithSessionIDIfNotReleased("claude::claude-opus-5-5", fp1, tail1, env1, minPref1, "auth-a", b1.SessionID, b1.AccessNumber) {
		t.Fatal("stale Touch resurrected auth-a binding after InvalidateAuthCount")
	}
	if b2.SessionID == "" {
		t.Fatal("expected non-empty session ID for b2")
	}

	// Verify release tracker stays bounded by MaxGroups.
	for i := 0; i < 20; i++ {
		matcher.InvalidateSession(fmt.Sprintf("lcp:v1:session-%d", i))
	}
	if got := len(matcher.releasedSessions.entries); got > 4 {
		t.Fatalf("releasedSessions size = %d, want <= 4", got)
	}
}
func TestMerklePrefixMatcherEvictedReleaseRecordStillBlocksStaleTouch(t *testing.T) {
	matcher := NewMerklePrefixMatcherWithConfig(MerklePrefixMatcherConfig{
		TTL:       time.Hour,
		MaxGroups: 1,
	})
	textTurn := func(role, text string) CanonicalTurn {
		return CanonicalTurn{Role: role, Parts: []CanonicalPart{{Kind: "text", Value: text}}}
	}
	turnsS := []CanonicalTurn{textTurn("user", "session S turn")}
	bindS := matcher.BindWithResult("claude::claude-opus-5-5", turnsS, "auth-a")
	if bindS.SessionID == "" {
		t.Fatal("expected session ID for S")
	}
	fpS, minPrefS, tailS, envS := matcher.PrepareExt(turnsS)
	preReleaseGen := bindS.AccessNumber

	// Release S, then release T so S is evicted from the capacity-1 tracker.
	if removed := matcher.InvalidateSession(bindS.SessionID); removed != 1 {
		t.Fatalf("InvalidateSession(S) = %d, want 1", removed)
	}
	matcher.InvalidateSession("lcp:v1:session-T")

	// Stale in-flight Touch from preReleaseGen must still be blocked via evictedMaxGen watermark.
	if touched := matcher.TouchFingerprintsWithSessionIDIfNotReleased("claude::claude-opus-5-5", fpS, tailS, envS, minPrefS, "auth-a", bindS.SessionID, preReleaseGen); touched {
		t.Fatal("stale in-flight Touch resurrected S after release record eviction")
	}
	if _, ok := matcher.Peek("claude::claude-opus-5-5", turnsS); ok {
		t.Fatal("stale Touch created a binding for S after eviction")
	}

	// A new selection starting after both releases binds cleanly to auth-b.
	postReleaseGen := matcher.CurrentGeneration()
	if res, ok := matcher.BindFingerprintsWithSessionIDIfNotReleased("claude::claude-opus-5-5", fpS, tailS, envS, minPrefS, "auth-b", "", postReleaseGen); !ok || res.SessionID == "" {
		t.Fatalf("post-release Bind failed: res=%+v ok=%v", res, ok)
	}
	if match, ok := matcher.Peek("claude::claude-opus-5-5", turnsS); !ok || match.AuthID != "auth-b" {
		t.Fatalf("post-release Peek(S) = (%+v, %v), want auth-b", match, ok)
	}
}
