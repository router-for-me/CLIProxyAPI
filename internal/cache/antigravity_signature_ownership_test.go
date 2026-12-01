package cache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	homekv "github.com/router-for-me/CLIProxyAPI/v8/internal/home"
	internalsignature "github.com/router-for-me/CLIProxyAPI/v8/internal/signature"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/signature/signaturetest"
)

func TestAntigravityCredentialSignatureOwnershipIsolation(t *testing.T) {
	ClearAntigravityCredentialSignatures()
	t.Cleanup(ClearAntigravityCredentialSignatures)

	sigA := signaturetest.AntigravityCAQSWithChannel(18)
	sigB := signaturetest.AntigravityCAQSWithChannel(19)

	RecordAntigravityCredentialSignature("scope-a", sigA)
	RecordAntigravityCredentialSignature("scope-b", sigB)

	if !HasAntigravityCredentialSignature("scope-a", sigA) {
		t.Fatal("expected scope-a to own sigA")
	}
	if HasAntigravityCredentialSignature("scope-b", sigA) {
		t.Fatal("scope-b must not own sigA")
	}
	if !HasAntigravityCredentialSignature("scope-b", sigB) {
		t.Fatal("expected scope-b to own sigB")
	}
	if HasAntigravityCredentialSignature("scope-a", sigB) {
		t.Fatal("scope-a must not own sigB")
	}

	// Bypass sentinels and empty values must never be recorded as owned signatures.
	RecordAntigravityCredentialSignature("scope-a", internalsignature.GeminiSkipThoughtSignatureValidator)
	RecordAntigravityCredentialSignature("scope-a", internalsignature.GeminiContextEngineeringBypass)
	if HasAntigravityCredentialSignature("scope-a", internalsignature.GeminiSkipThoughtSignatureValidator) {
		t.Fatal("bypass sentinel must not be recorded as credential-owned signature")
	}
	if HasAntigravityCredentialSignature("scope-a", internalsignature.GeminiContextEngineeringBypass) {
		t.Fatal("context engineering bypass sentinel must not be recorded as credential-owned signature")
	}

	ctx := context.Background()
	if IsForeignAntigravityThoughtSignature(ctx, sigA, "scope-a") {
		t.Fatal("sigA must not be reported foreign for its owner scope-a")
	}
	if !IsForeignAntigravityThoughtSignature(ctx, sigA, "scope-b") {
		t.Fatal("sigA must be reported foreign for distinct scope-b")
	}
	if !IsForeignAntigravityThoughtSignature(WithSignatureCacheScope(ctx, "scope-b"), sigA, "") {
		t.Fatal("sigA must be reported foreign when currentScope resolves from ctx")
	}
	if IsForeignAntigravityThoughtSignature(ctx, sigA, "") {
		t.Fatal("empty currentScope without ctx scope must not report foreign")
	}
	unknownSig := signaturetest.AntigravityCAQSWithChannel(20)
	if IsForeignAntigravityThoughtSignature(ctx, unknownSig, "scope-b") {
		t.Fatal("unrecorded signature must not be reported foreign")
	}
	if IsForeignAntigravityThoughtSignature(ctx, internalsignature.GeminiSkipThoughtSignatureValidator, "scope-b") {
		t.Fatal("bypass sentinel must not be reported foreign")
	}
	// If a signature is legitimately observed under both scope-a and scope-b, neither is foreign, while scope-c is.
	RecordAntigravityCredentialSignature("scope-b", sigA)
	if IsForeignAntigravityThoughtSignature(ctx, sigA, "scope-a") || IsForeignAntigravityThoughtSignature(ctx, sigA, "scope-b") {
		t.Fatal("signature owned by both scope-a and scope-b must not be foreign for either")
	}
	if !IsForeignAntigravityThoughtSignature(ctx, sigA, "scope-c") {
		t.Fatal("signature owned by scope-a/scope-b must be foreign for scope-c")
	}
}

func TestAntigravitySignatureOwnershipLRURecencyPromotion(t *testing.T) {
	ClearAntigravityCredentialSignatures()
	t.Cleanup(ClearAntigravityCredentialSignatures)

	ctx := context.Background()
	hotSig := signaturetest.AntigravityCAQSWithChannel(1)
	coldSig := signaturetest.AntigravityCAQSWithChannel(2)
	RecordAntigravityCredentialSignature("scope-hot", hotSig)
	RecordAntigravityCredentialSignature("scope-cold", coldSig)

	// Insert more than antigravitySignatureOwnershipCapacity distinct valid
	// protobuf signatures while periodically reading hotSig so Get() promotes hotSig
	// to MRU while coldSig is evicted deterministically without wall-clock sleeps.
	const totalInsertions = antigravitySignatureOwnershipCapacity + 128
	for i := 0; i < totalInsertions; i++ {
		sig := signaturetest.AntigravityCAQSWithChannel(uint64(i + 100))
		RecordAntigravityCredentialSignature("scope-churn", sig)
		if i%4096 == 0 {
			if !HasAntigravityCredentialSignature("scope-hot", hotSig) {
				t.Fatalf("hotSig evicted prematurely at iteration %d", i)
			}
			if !IsForeignAntigravityThoughtSignature(ctx, hotSig, "scope-other") {
				t.Fatalf("hotSig owner entry evicted prematurely at iteration %d", i)
			}
		}
	}

	if !HasAntigravityCredentialSignature("scope-hot", hotSig) {
		t.Fatal("expected frequently accessed hotSig to survive >16384 insertions via LRU Get() promotion")
	}
	if !IsForeignAntigravityThoughtSignature(ctx, hotSig, "scope-other") {
		t.Fatal("expected frequently accessed hotSig owner to survive >16384 insertions via LRU Get() promotion")
	}
	if HasAntigravityCredentialSignature("scope-cold", coldSig) {
		t.Fatal("expected unaccessed coldSig to be evicted after >16384 insertions")
	}
}

func TestAntigravitySignatureOwnershipHomeKVCrossNodeAndFallback(t *testing.T) {
	ClearAntigravityCredentialSignatures()
	t.Cleanup(ClearAntigravityCredentialSignatures)

	client := newFakeSignatureKVClient()
	useFakeSignatureKVClient(t, client, true, nil)

	ctx := context.Background()
	const (
		scopeA = "secret-credential-scope-alpha"
		scopeB = "secret-credential-scope-beta"
	)
	sigA := signaturetest.AntigravityCAQSWithChannel(501)
	unknownSig := signaturetest.AntigravityCAQSWithChannel(502)

	// Node A records ownership of sigA under scopeA.
	RecordAntigravityCredentialSignature(scopeA, sigA)
	if client.setCount < 2 {
		t.Fatalf("KVSet count = %d, want >= 2 (scoped + owner keys)", client.setCount)
	}
	if client.lastSetTTL != SignatureCacheTTL {
		t.Fatalf("KVSet TTL = %s, want %s", client.lastSetTTL, SignatureCacheTTL)
	}
	for k, v := range client.values {
		if strings.Contains(k, scopeA) || strings.Contains(k, sigA) {
			t.Fatalf("KV key leaked raw scope or signature: %q", k)
		}
		if strings.Contains(string(v), scopeA) || strings.Contains(string(v), sigA) {
			t.Fatalf("KV value leaked raw scope or signature: %q", string(v))
		}
	}

	// Simulate Node B cold cache by clearing local LRU while Home KV persists.
	ClearAntigravityCredentialSignatures()
	if !IsForeignAntigravityThoughtSignature(ctx, sigA, scopeB) {
		t.Fatal("Node B must detect sigA as foreign for scopeB via Home KV")
	}
	if !HasAntigravityCredentialSignature(scopeA, sigA) {
		t.Fatal("Node B must recognize sigA as owned by scopeA via Home KV")
	}
	if IsForeignAntigravityThoughtSignature(ctx, sigA, scopeA) {
		t.Fatal("Node B must not report sigA as foreign for its owner scopeA")
	}
	if IsForeignAntigravityThoughtSignature(ctx, unknownSig, scopeB) {
		t.Fatal("Node B must not report unknownSig as foreign")
	}
	if client.expireCount == 0 {
		t.Fatal("expected Home KV hits to refresh TTL via KVExpire")
	}

	// Verify graceful fallback to local LRU when Home KV returns errors.
	client.setErr = errors.New("kv write down")
	client.getErr = errors.New("kv read down")
	sigLocal := signaturetest.AntigravityCAQSWithChannel(503)
	RecordAntigravityCredentialSignature(scopeA, sigLocal)
	if !HasAntigravityCredentialSignature(scopeA, sigLocal) {
		t.Fatal("expected local LRU fallback to retain ownership on Home KV write failure")
	}
	if !IsForeignAntigravityThoughtSignature(ctx, sigLocal, scopeB) {
		t.Fatal("expected local LRU fallback to detect foreign signature on Home KV read failure")
	}
}

type clockedKVEntry struct {
	value     []byte
	expiresAt time.Time
}

type clockedSignatureKVClient struct {
	now         time.Time
	entries     map[string]clockedKVEntry
	getErr      error
	setErr      error
	expireErr   error
	lastSetOpts homekv.KVSetOptions
	expireCalls int
	onGet       func(key string)
	onExpire    func(key string)
}

func newClockedSignatureKVClient(start time.Time) *clockedSignatureKVClient {
	return &clockedSignatureKVClient{
		now:     start,
		entries: make(map[string]clockedKVEntry),
	}
}

func (c *clockedSignatureKVClient) advance(d time.Duration) {
	c.now = c.now.Add(d)
}

func (c *clockedSignatureKVClient) liveEntry(key string) (clockedKVEntry, bool) {
	entry, ok := c.entries[key]
	if !ok {
		return clockedKVEntry{}, false
	}
	if !entry.expiresAt.IsZero() && !c.now.Before(entry.expiresAt) {
		delete(c.entries, key)
		return clockedKVEntry{}, false
	}
	return entry, true
}

func (c *clockedSignatureKVClient) KVGet(_ context.Context, key string) ([]byte, bool, error) {
	if c.onGet != nil {
		c.onGet(key)
	}
	if c.getErr != nil {
		return nil, false, c.getErr
	}
	entry, ok := c.liveEntry(key)
	if !ok {
		return nil, false, nil
	}
	return append([]byte(nil), entry.value...), true, nil
}

func (c *clockedSignatureKVClient) KVSet(_ context.Context, key string, value []byte, opts homekv.KVSetOptions) (bool, error) {
	c.lastSetOpts = opts
	if c.setErr != nil {
		return false, c.setErr
	}
	if opts.EX > 0 && opts.PX > 0 {
		return false, errors.New("home kv: EX and PX are mutually exclusive")
	}
	if opts.NX {
		if _, exists := c.liveEntry(key); exists {
			return false, nil
		}
	}
	var expiresAt time.Time
	switch {
	case opts.EX > 0:
		secs := (opts.EX + time.Second - 1) / time.Second
		expiresAt = c.now.Add(secs * time.Second)
	case opts.PX > 0:
		ms := (opts.PX + time.Millisecond - 1) / time.Millisecond
		expiresAt = c.now.Add(ms * time.Millisecond)
	}
	c.entries[key] = clockedKVEntry{
		value:     append([]byte(nil), value...),
		expiresAt: expiresAt,
	}
	return true, nil
}

func (c *clockedSignatureKVClient) KVDel(_ context.Context, keys ...string) (int64, error) {
	var deleted int64
	for _, key := range keys {
		if _, ok := c.liveEntry(key); ok {
			delete(c.entries, key)
			deleted++
		}
	}
	return deleted, nil
}

func (c *clockedSignatureKVClient) KVExpire(_ context.Context, key string, ttl time.Duration) (bool, error) {
	if c.onExpire != nil {
		c.onExpire(key)
	}
	c.expireCalls++
	if c.expireErr != nil {
		return false, c.expireErr
	}
	entry, ok := c.liveEntry(key)
	if !ok {
		return false, nil
	}
	if ttl > 0 {
		entry.expiresAt = c.now.Add(ttl)
	} else {
		entry.expiresAt = time.Time{}
	}
	c.entries[key] = entry
	return true, nil
}

func TestAntigravitySignatureOwnershipHomeKVActiveHitRefreshesBothTTLs(t *testing.T) {
	ClearAntigravityCredentialSignatures()
	t.Cleanup(ClearAntigravityCredentialSignatures)

	t0 := time.Date(2026, 4, 20, 10, 0, 0, 0, time.UTC)
	client := newClockedSignatureKVClient(t0)
	prev := currentSignatureKVClient
	currentSignatureKVClient = func() (signatureKVClient, bool, error) {
		return client, true, nil
	}
	t.Cleanup(func() {
		currentSignatureKVClient = prev
	})

	ctx := context.Background()
	const (
		scopeA = "clocked-scope-account-a"
		scopeB = "clocked-scope-account-b"
	)
	sigA := signaturetest.AntigravityCAQSWithChannel(601)

	// Node A records sigA at t0 (initial expiry t0 + 3h).
	RecordAntigravityCredentialSignature(scopeA, sigA)

	// Advance to t0 + 2h (before initial expiry); warm Node A hits HasAntigravityCredentialSignature.
	// Both scoped and owner keys in Home KV must refresh to t0 + 5h.
	client.advance(2 * time.Hour)
	if !HasAntigravityCredentialSignature(scopeA, sigA) {
		t.Fatal("warm Node A expected HasAntigravityCredentialSignature == true at t0+2h")
	}

	// Advance to t0 + 4h (past initial 3h TTL); warm Node A hits IsForeignAntigravityThoughtSignature
	// for its own scopeA, refreshing both scoped and owner keys to t0 + 7h.
	client.advance(2 * time.Hour)
	if IsForeignAntigravityThoughtSignature(ctx, sigA, scopeA) {
		t.Fatal("warm Node A must not report own sigA as foreign at t0+4h")
	}

	// Advance to t0 + 6h (past both initial 3h TTL and t0+5h refresh); cold Node B must still see
	// BOTH owner and scoped keys alive in Home KV.
	client.advance(2 * time.Hour)
	ClearAntigravityCredentialSignatures()
	if !IsForeignAntigravityThoughtSignature(ctx, sigA, scopeB) {
		t.Fatal("cold Node B must detect sigA as foreign for scopeB past initial TTL after Node A active hits")
	}
	if !HasAntigravityCredentialSignature(scopeA, sigA) {
		t.Fatal("cold Node B must still recognize sigA as owned by scopeA past initial TTL after Node A active hits")
	}

	// On KV read error, warm local LRU hit still falls back gracefully.
	client.getErr = errors.New("kv read unavailable")
	if !HasAntigravityCredentialSignature(scopeA, sigA) {
		t.Fatal("expected local LRU fallback to return true on Home KV read error")
	}
	if !IsForeignAntigravityThoughtSignature(ctx, sigA, scopeB) {
		t.Fatal("expected local LRU fallback to detect foreign signature on Home KV read error")
	}
	client.getErr = nil

	// After advancing past full SignatureCacheTTL with no activity, Home KV expires both keys
	// and acts as authoritative SSOT even when local LRU still holds the entry.
	client.advance(SignatureCacheTTL + time.Minute)
	if HasAntigravityCredentialSignature(scopeA, sigA) {
		t.Fatal("expected expired Home KV entry to return false as authoritative SSOT")
	}
	if IsForeignAntigravityThoughtSignature(ctx, sigA, scopeB) {
		t.Fatal("expected expired Home KV owner entry to return false as authoritative SSOT")
	}
}

func useClockedOwnershipTestHarness(t *testing.T, start time.Time) (*clockedSignatureKVClient, func(time.Duration)) {
	t.Helper()
	ClearAntigravityCredentialSignatures()
	t.Cleanup(ClearAntigravityCredentialSignatures)

	client := newClockedSignatureKVClient(start)
	prevClient := currentSignatureKVClient
	currentSignatureKVClient = func() (signatureKVClient, bool, error) {
		return client, true, nil
	}
	prevNow := antigravitySignatureOwnershipNow
	antigravitySignatureOwnershipNow = func() time.Time {
		return client.now
	}
	t.Cleanup(func() {
		currentSignatureKVClient = prevClient
		antigravitySignatureOwnershipNow = prevNow
	})
	return client, func(d time.Duration) {
		client.advance(d)
	}
}

func TestAntigravitySignatureOwnershipHomeKVWriteFailThenMissPreservesAndBackfills(t *testing.T) {
	t0 := time.Date(2026, 4, 20, 12, 0, 0, 0, time.UTC)
	client, advance := useClockedOwnershipTestHarness(t, t0)

	ctx := context.Background()
	const (
		scopeA = "unsynced-scope-account-a"
		scopeB = "unsynced-scope-account-b"
	)

	// (1) Both KV writes fail transiently on Node A; Home KV later recovers empty (clean miss)
	// within SignatureCacheTTL. IsForeign must preserve local ownership and backfill KV with remaining TTL.
	sigA := signaturetest.AntigravityCAQSWithChannel(701)
	client.setErr = errors.New("home kv write temporarily unavailable")
	RecordAntigravityCredentialSignature(scopeA, sigA)
	if len(client.entries) != 0 {
		t.Fatalf("expected 0 KV entries after write failure, got %d", len(client.entries))
	}

	advance(time.Hour)
	client.setErr = nil
	if !IsForeignAntigravityThoughtSignature(ctx, sigA, scopeB) {
		t.Fatal("expected unsynced in-TTL local ownership to report sigA as foreign for scopeB on KV clean miss")
	}
	if len(client.entries) != 2 {
		t.Fatalf("expected KV backfill of both owner and scoped keys, got %d entries", len(client.entries))
	}
	wantBackfillExpiry := t0.Add(SignatureCacheTTL)
	for key, entry := range client.entries {
		if !entry.expiresAt.Equal(wantBackfillExpiry) {
			t.Fatalf("backfilled KV key %q expiresAt = %v, want remaining TTL expiry %v", key, entry.expiresAt, wantBackfillExpiry)
		}
	}
	if !HasAntigravityCredentialSignature(scopeA, sigA) {
		t.Fatal("expected Node A HasAntigravityCredentialSignature(scopeA, sigA) == true after backfill")
	}

	// Simulate cold Node B by clearing local LRU; backfilled KV must let Node B detect foreign ownership.
	ClearAntigravityCredentialSignatures()
	if !IsForeignAntigravityThoughtSignature(ctx, sigA, scopeB) {
		t.Fatal("expected cold Node B to detect sigA as foreign for scopeB via backfilled Home KV")
	}
	if !HasAntigravityCredentialSignature(scopeA, sigA) {
		t.Fatal("expected cold Node B to recognize sigA as owned by scopeA via backfilled Home KV")
	}

	// (2) Verify HasAntigravityCredentialSignature called first after write-fail also preserves
	// ownership and backfills both keys with remaining TTL so cold Node B detects foreign ownership.
	sigA2 := signaturetest.AntigravityCAQSWithChannel(702)
	client.setErr = errors.New("home kv write temporarily unavailable")
	RecordAntigravityCredentialSignature(scopeA, sigA2)
	advance(30 * time.Minute)
	client.setErr = nil

	if !HasAntigravityCredentialSignature(scopeA, sigA2) {
		t.Fatal("expected HasAntigravityCredentialSignature(scopeA, sigA2) == true on unsynced in-TTL KV clean miss")
	}
	ClearAntigravityCredentialSignatures()
	if !IsForeignAntigravityThoughtSignature(ctx, sigA2, scopeB) {
		t.Fatal("expected cold Node B to detect sigA2 as foreign after HasAntigravityCredentialSignature backfill")
	}
	// Verify the backfill had not exceeded original expiry before Node B's read refreshed it by
	// testing remaining-TTL expiry on a fresh unsynced backfill without an extra refresh read.
	sigA2TTL := signaturetest.AntigravityCAQSWithChannel(706)
	tStartTTL := client.now
	client.setErr = errors.New("home kv write temporarily unavailable")
	RecordAntigravityCredentialSignature(scopeA, sigA2TTL)
	advance(time.Hour)
	client.setErr = nil
	if !IsForeignAntigravityThoughtSignature(ctx, sigA2TTL, scopeB) {
		t.Fatal("expected IsForeign == true during remaining-TTL backfill")
	}
	// Remaining TTL was 2h (expires at tStartTTL + SignatureCacheTTL); advancing 2h+1m must expire KV without resurrecting.
	advance(SignatureCacheTTL - time.Hour + time.Minute)
	if IsForeignAntigravityThoughtSignature(ctx, sigA2TTL, scopeB) {
		t.Fatalf("expected backfilled entry from %v to expire at %v without extending original TTL", tStartTTL, tStartTTL.Add(SignatureCacheTTL))
	}

	// (3) Unsynced local entry whose TTL has elapsed must NOT be preserved or backfilled on KV clean miss.
	sigExpiredUnsynced := signaturetest.AntigravityCAQSWithChannel(703)
	client.setErr = errors.New("home kv write temporarily unavailable")
	RecordAntigravityCredentialSignature(scopeA, sigExpiredUnsynced)
	advance(SignatureCacheTTL + time.Minute)
	client.setErr = nil
	if IsForeignAntigravityThoughtSignature(ctx, sigExpiredUnsynced, scopeB) {
		t.Fatal("expected expired unsynced local ownership to return false on KV clean miss")
	}
	if HasAntigravityCredentialSignature(scopeA, sigExpiredUnsynced) {
		t.Fatal("expected expired unsynced local ownership Has == false on KV clean miss")
	}
}

func TestAntigravitySignatureOwnershipHomeKVWriteSucceedsPastTTLDoesNotResurrect(t *testing.T) {
	t0 := time.Date(2026, 4, 20, 14, 0, 0, 0, time.UTC)
	client, advance := useClockedOwnershipTestHarness(t, t0)

	ctx := context.Background()
	const (
		scopeA = "synced-scope-account-a"
		scopeB = "synced-scope-account-b"
	)
	sigA := signaturetest.AntigravityCAQSWithChannel(704)

	// Record succeeds in both local LRU and Home KV (syncedToKV = true).
	RecordAntigravityCredentialSignature(scopeA, sigA)
	if len(client.entries) != 2 {
		t.Fatalf("expected 2 synced KV entries, got %d", len(client.entries))
	}

	// Advance both local clock and Home KV clock past SignatureCacheTTL without clearing local LRU.
	advance(SignatureCacheTTL + time.Minute)

	if IsForeignAntigravityThoughtSignature(ctx, sigA, scopeB) {
		t.Fatal("expected expired synced ownership to return IsForeign == false and never resurrect")
	}
	if HasAntigravityCredentialSignature(scopeA, sigA) {
		t.Fatal("expected expired synced ownership to return Has == false and never resurrect")
	}
	if len(client.entries) != 0 {
		t.Fatalf("expected expired synced KV entries to stay absent (not resurrected), got %d entries", len(client.entries))
	}

	// Also verify that if a synced entry is evicted/deleted from Home KV even before local TTL elapses,
	// syncedToKV == true trusts the Home KV clean miss and does not resurrect it.
	sigEvicted := signaturetest.AntigravityCAQSWithChannel(705)
	RecordAntigravityCredentialSignature(scopeA, sigEvicted)
	client.entries = make(map[string]clockedKVEntry)
	if IsForeignAntigravityThoughtSignature(ctx, sigEvicted, scopeB) {
		t.Fatal("expected synced entry missing from Home KV to trust KV clean miss (IsForeign == false)")
	}
	if HasAntigravityCredentialSignature(scopeA, sigEvicted) {
		t.Fatal("expected synced entry missing from Home KV to trust KV clean miss (Has == false)")
	}
	if len(client.entries) != 0 {
		t.Fatalf("expected synced KV miss not to backfill KV, got %d entries", len(client.entries))
	}
}

func TestAntigravitySignatureOwnershipHomeKVBackfillPrecisionAndNeverShortensRemoteLease(t *testing.T) {
	t0 := time.Date(2026, 4, 20, 16, 0, 0, 0, time.UTC)
	client, advance := useClockedOwnershipTestHarness(t, t0)

	ctx := context.Background()
	const (
		scopeA      = "nx-scope-account-a"
		scopeB      = "nx-scope-account-b"
		scopeRemote = "nx-scope-account-remote"
	)
	scopeAHash := homekv.HashKeyPart(scopeA)
	scopeRemoteHash := homekv.HashKeyPart(scopeRemote)

	// (1) Owner key NX conflict: local unsynced entry has 1m remaining TTL while remote owner key
	// in Home KV already holds a fresh 3h lease. Backfill must NOT shorten the 3h remote lease.
	sigOwnerConflict := signaturetest.AntigravityCAQSWithChannel(710)
	ownerNorm := normalizeAntigravityOwnershipSignature(sigOwnerConflict)
	ownerSigHash := sha256.Sum256([]byte(ownerNorm))
	ownerSigHashHex := hex.EncodeToString(ownerSigHash[:])
	ownerKey := antigravitySignatureOwnerKVKey(ownerSigHashHex)
	scopedKeyA := antigravitySignatureScopedKVKey(scopeAHash, ownerSigHashHex)

	client.setErr = errors.New("kv write down")
	RecordAntigravityCredentialSignature(scopeA, sigOwnerConflict)
	advance(SignatureCacheTTL - time.Minute)
	client.setErr = nil
	client.expireCalls = 0

	wantRemoteOwnerExpiry := client.now.Add(SignatureCacheTTL)
	client.entries[ownerKey] = clockedKVEntry{
		value:     []byte(scopeRemoteHash),
		expiresAt: wantRemoteOwnerExpiry,
	}

	if !HasAntigravityCredentialSignature(scopeA, sigOwnerConflict) {
		t.Fatal("expected HasAntigravityCredentialSignature(scopeA) == true for unsynced in-TTL local scoped entry")
	}
	if client.expireCalls != 0 {
		t.Fatalf("expected 0 KVExpire calls on owner NX conflict, got %d", client.expireCalls)
	}
	gotOwnerEntry, okOwner := client.entries[ownerKey]
	if !okOwner {
		t.Fatal("expected remote owner key to remain in Home KV")
	}
	if !gotOwnerEntry.expiresAt.Equal(wantRemoteOwnerExpiry) {
		t.Fatalf("remote owner expiresAt = %v, want untouched 3h lease %v", gotOwnerEntry.expiresAt, wantRemoteOwnerExpiry)
	}
	if string(gotOwnerEntry.value) != scopeRemoteHash {
		t.Fatalf("remote owner value = %q, want untouched %q", string(gotOwnerEntry.value), scopeRemoteHash)
	}
	gotScopedEntry, okScoped := client.entries[scopedKeyA]
	if !okScoped || !gotScopedEntry.expiresAt.Equal(t0.Add(SignatureCacheTTL)) {
		t.Fatalf("backfilled scoped key = (%v, %v), want expiry %v", okScoped, gotScopedEntry.expiresAt, t0.Add(SignatureCacheTTL))
	}

	// (2) Scoped key NX conflict: local unsynced entry has 1m remaining TTL while remote scoped key
	// already holds a fresh 3h lease. Backfill must use NX and NOT overwrite/shorten the 3h lease.
	sigScopedConflict := signaturetest.AntigravityCAQSWithChannel(711)
	scopedNorm := normalizeAntigravityOwnershipSignature(sigScopedConflict)
	scopedSigHash := sha256.Sum256([]byte(scopedNorm))
	scopedSigHashHex := hex.EncodeToString(scopedSigHash[:])
	scopedConflictKeyA := antigravitySignatureScopedKVKey(scopeAHash, scopedSigHashHex)

	tStartScoped := client.now
	client.setErr = errors.New("kv write down")
	RecordAntigravityCredentialSignature(scopeA, sigScopedConflict)
	advance(SignatureCacheTTL - time.Minute)
	client.setErr = nil
	client.expireCalls = 0

	wantRemoteScopedExpiry := client.now.Add(SignatureCacheTTL)
	client.entries[scopedConflictKeyA] = clockedKVEntry{
		value:     []byte("1"),
		expiresAt: wantRemoteScopedExpiry,
	}

	if !IsForeignAntigravityThoughtSignature(ctx, sigScopedConflict, scopeB) {
		t.Fatal("expected IsForeign == true for unsynced in-TTL local owner entry")
	}
	if client.expireCalls != 0 {
		t.Fatalf("expected 0 KVExpire calls on scoped NX conflict, got %d", client.expireCalls)
	}
	gotRemoteScoped, okRemoteScoped := client.entries[scopedConflictKeyA]
	if !okRemoteScoped || !gotRemoteScoped.expiresAt.Equal(wantRemoteScopedExpiry) {
		t.Fatalf("remote scoped key expiresAt = (%v, %v), want untouched 3h lease %v (local deadline was %v)", okRemoteScoped, gotRemoteScoped.expiresAt, wantRemoteScopedExpiry, tStartScoped.Add(SignatureCacheTTL))
	}

	// (3) Sub-second PX precision and post-KVGet recomputation:
	// Remaining 250.5ms must use PX=250ms (never EX rounded up to 1s); remaining <1ms must skip KVSet.
	sigSubSec := signaturetest.AntigravityCAQSWithChannel(712)
	client.setErr = errors.New("kv write down")
	RecordAntigravityCredentialSignature(scopeA, sigSubSec)
	advance(SignatureCacheTTL - 250*time.Millisecond - 500*time.Microsecond)
	client.setErr = nil
	// Simulate 50ms elapsing during KVGet before backfill recomputes remaining TTL.
	onGetFired := false
	client.onGet = func(_ string) {
		if !onGetFired {
			onGetFired = true
			client.advance(50 * time.Millisecond)
		}
	}
	if !IsForeignAntigravityThoughtSignature(ctx, sigSubSec, scopeB) {
		t.Fatal("expected IsForeign == true with 200ms remaining TTL")
	}
	client.onGet = nil
	if client.lastSetOpts.EX != 0 || client.lastSetOpts.PX != 200*time.Millisecond || !client.lastSetOpts.NX {
		t.Fatalf("backfill KVSet opts = %+v, want EX=0 PX=200ms NX=true", client.lastSetOpts)
	}

	sigSubMs := signaturetest.AntigravityCAQSWithChannel(713)
	subMsNorm := normalizeAntigravityOwnershipSignature(sigSubMs)
	subMsHash := sha256.Sum256([]byte(subMsNorm))
	subMsOwnerKey := antigravitySignatureOwnerKVKey(hex.EncodeToString(subMsHash[:]))
	client.setErr = errors.New("kv write down")
	RecordAntigravityCredentialSignature(scopeA, sigSubMs)
	advance(SignatureCacheTTL - 500*time.Microsecond)
	client.setErr = nil
	if !IsForeignAntigravityThoughtSignature(ctx, sigSubMs, scopeB) {
		t.Fatal("expected in-TTL local verdict to hold at 500us remaining")
	}
	if _, wrote := client.entries[subMsOwnerKey]; wrote {
		t.Fatal("expected backfill to be skipped completely when truncated remaining TTL < 1ms")
	}
}

func TestAntigravitySignatureOwnershipNonHomePureLRUUnaffectedByTTL(t *testing.T) {
	ClearAntigravityCredentialSignatures()
	t.Cleanup(ClearAntigravityCredentialSignatures)

	prevClient := currentSignatureKVClient
	currentSignatureKVClient = func() (signatureKVClient, bool, error) {
		return nil, false, nil
	}
	curTime := time.Date(2026, 4, 20, 18, 0, 0, 0, time.UTC)
	prevNow := antigravitySignatureOwnershipNow
	antigravitySignatureOwnershipNow = func() time.Time {
		return curTime
	}
	t.Cleanup(func() {
		currentSignatureKVClient = prevClient
		antigravitySignatureOwnershipNow = prevNow
	})

	ctx := context.Background()
	const (
		scopeA = "non-home-pure-lru-a"
		scopeB = "non-home-pure-lru-b"
	)
	sigA := signaturetest.AntigravityCAQSWithChannel(714)

	RecordAntigravityCredentialSignature(scopeA, sigA)

	// Advance clock well past SignatureCacheTTL; pure-LRU non-Home mode must NOT expire entries by TTL.
	curTime = curTime.Add(SignatureCacheTTL + 24*time.Hour)

	if !HasAntigravityCredentialSignature(scopeA, sigA) {
		t.Fatal("expected non-Home pure-LRU HasAntigravityCredentialSignature == true past SignatureCacheTTL")
	}
	if !IsForeignAntigravityThoughtSignature(ctx, sigA, scopeB) {
		t.Fatal("expected non-Home pure-LRU IsForeignAntigravityThoughtSignature == true past SignatureCacheTTL")
	}
	if IsForeignAntigravityThoughtSignature(ctx, sigA, scopeA) {
		t.Fatal("expected non-Home pure-LRU owner scopeA not to be reported foreign")
	}
}

func TestAntigravitySignatureOwnershipNonHomeKeepsFirstOwnerPastTTL(t *testing.T) {
	ClearAntigravityCredentialSignatures()
	t.Cleanup(ClearAntigravityCredentialSignatures)

	prevClient := currentSignatureKVClient
	currentSignatureKVClient = func() (signatureKVClient, bool, error) {
		return nil, false, nil
	}
	curTime := time.Date(2026, 4, 20, 19, 0, 0, 0, time.UTC)
	prevNow := antigravitySignatureOwnershipNow
	antigravitySignatureOwnershipNow = func() time.Time {
		return curTime
	}
	t.Cleanup(func() {
		currentSignatureKVClient = prevClient
		antigravitySignatureOwnershipNow = prevNow
	})

	ctx := context.Background()
	const (
		scopeA = "non-home-first-owner-a"
		scopeB = "non-home-second-recorder-b"
		scopeC = "non-home-third-caller-c"
	)
	sig := signaturetest.AntigravityCAQSWithChannel(715)
	normSig := normalizeAntigravityOwnershipSignature(sig)
	sigHash := sha256.Sum256([]byte(normSig))
	scopeAHash := homekv.HashKeyPart(scopeA)

	// A records sig first.
	RecordAntigravityCredentialSignature(scopeA, sig)

	// Advance clock well past SignatureCacheTTL, then B records the same sig.
	// In non-Home pure-LRU mode, B must NOT overwrite the first owner A.
	curTime = curTime.Add(SignatureCacheTTL + 24*time.Hour)
	RecordAntigravityCredentialSignature(scopeB, sig)

	antigravitySignatureOwnershipMu.RLock()
	store := antigravitySignatureOwnership
	owners := antigravitySignatureOwners
	antigravitySignatureOwnershipMu.RUnlock()

	ownerEntry, okOwner := owners.Peek(sigHash)
	if !okOwner || ownerEntry == nil {
		t.Fatal("expected owner entry to remain present in non-Home LRU")
	}
	gotOwnerHash, _, _, _ := ownerEntry.snapshot()
	if gotOwnerHash != scopeAHash {
		t.Fatalf("non-Home ownerHash = %q, want preserved first owner %q", gotOwnerHash, scopeAHash)
	}

	if !HasAntigravityCredentialSignature(scopeA, sig) {
		t.Fatal("expected scopeA to still own sig in non-Home pure-LRU mode")
	}
	if !HasAntigravityCredentialSignature(scopeB, sig) {
		t.Fatal("expected scopeB to own sig after recording in non-Home pure-LRU mode")
	}
	if IsForeignAntigravityThoughtSignature(ctx, sig, scopeA) {
		t.Fatal("expected sig not to be foreign for first owner scopeA")
	}
	if IsForeignAntigravityThoughtSignature(ctx, sig, scopeB) {
		t.Fatal("expected sig not to be foreign for scopeB")
	}
	if !IsForeignAntigravityThoughtSignature(ctx, sig, scopeC) {
		t.Fatal("expected sig to be foreign for scopeC")
	}

	// Even if scopeA's scoped entry is later evicted from store while owners still holds sig,
	// scopeA must remain the first owner: not foreign for A, foreign for C, and owners still points to A.
	if !store.Delete(antigravitySignatureOwnershipKey{scopeHash: scopeAHash, sigHash: sigHash}) {
		t.Fatal("expected scopeA scoped entry to exist before simulated eviction")
	}
	if IsForeignAntigravityThoughtSignature(ctx, sig, scopeA) {
		t.Fatal("expected first owner scopeA not to be foreign even after its scoped entry is evicted")
	}
	if IsForeignAntigravityThoughtSignature(ctx, sig, scopeB) {
		t.Fatal("expected scopeB not to be foreign while its scoped entry remains")
	}
	if !IsForeignAntigravityThoughtSignature(ctx, sig, scopeC) {
		t.Fatal("expected scopeC to remain foreign after scopeA scoped entry eviction")
	}
	ownerEntryAfter, okOwnerAfter := owners.Peek(sigHash)
	if !okOwnerAfter || ownerEntryAfter == nil {
		t.Fatal("expected owner entry to remain present after scopeA scoped entry eviction")
	}
	gotOwnerHashAfter, _, _, _ := ownerEntryAfter.snapshot()
	if gotOwnerHashAfter != scopeAHash {
		t.Fatalf("non-Home ownerHash after scoped eviction = %q, want %q", gotOwnerHashAfter, scopeAHash)
	}
}

func TestAntigravitySignatureOwnershipHomeKVReadErrorDoesNotResurrectExpired(t *testing.T) {
	t0 := time.Date(2026, 4, 20, 20, 0, 0, 0, time.UTC)
	client, advance := useClockedOwnershipTestHarness(t, t0)

	ctx := context.Background()
	const (
		scopeA = "home-err-no-resurrect-a"
		scopeB = "home-err-no-resurrect-b"
	)

	// (1) Record A -> advance past SignatureCacheTTL -> healthy KV read returns miss ->
	// transient KV read error must NOT resurrect expired local ownership.
	sigA := signaturetest.AntigravityCAQSWithChannel(716)
	RecordAntigravityCredentialSignature(scopeA, sigA)
	advance(SignatureCacheTTL + time.Minute)

	if HasAntigravityCredentialSignature(scopeA, sigA) {
		t.Fatal("expected healthy Home KV read past TTL to return Has == false")
	}
	if IsForeignAntigravityThoughtSignature(ctx, sigA, scopeB) {
		t.Fatal("expected healthy Home KV read past TTL to return IsForeign == false")
	}

	client.getErr = errors.New("transient home kv read error")
	if HasAntigravityCredentialSignature(scopeA, sigA) {
		t.Fatal("expected transient Home KV read error NOT to resurrect expired Has ownership")
	}
	if IsForeignAntigravityThoughtSignature(ctx, sigA, scopeB) {
		t.Fatal("expected transient Home KV read error NOT to resurrect expired IsForeign ownership")
	}
	client.getErr = nil

	// Also verify client-acquisition error in Home mode does not resurrect expired ownership.
	prevClientFn := currentSignatureKVClient
	currentSignatureKVClient = func() (signatureKVClient, bool, error) {
		return nil, true, errors.New("home kv client unavailable")
	}
	if HasAntigravityCredentialSignature(scopeA, sigA) {
		t.Fatal("expected Home KV client error NOT to resurrect expired Has ownership")
	}
	if IsForeignAntigravityThoughtSignature(ctx, sigA, scopeB) {
		t.Fatal("expected Home KV client error NOT to resurrect expired IsForeign ownership")
	}
	currentSignatureKVClient = prevClientFn

	// (2) Expired local entry with an immediate transient KV read error (without prior healthy miss)
	// must also NOT resurrect.
	sigDirectErr := signaturetest.AntigravityCAQSWithChannel(717)
	RecordAntigravityCredentialSignature(scopeA, sigDirectErr)
	advance(SignatureCacheTTL + time.Minute)
	client.getErr = errors.New("transient home kv read error")
	if HasAntigravityCredentialSignature(scopeA, sigDirectErr) {
		t.Fatal("expected direct Home KV read error past TTL NOT to resurrect Has ownership")
	}
	if IsForeignAntigravityThoughtSignature(ctx, sigDirectErr, scopeB) {
		t.Fatal("expected direct Home KV read error past TTL NOT to resurrect IsForeign ownership")
	}
	client.getErr = nil

	// (3) Synced entry evicted early from Home KV before TTL -> healthy KV miss ->
	// subsequent transient KV read error before TTL must NOT resurrect it either.
	sigEarlyEvict := signaturetest.AntigravityCAQSWithChannel(718)
	RecordAntigravityCredentialSignature(scopeA, sigEarlyEvict)
	advance(10 * time.Minute)
	client.entries = make(map[string]clockedKVEntry)
	if HasAntigravityCredentialSignature(scopeA, sigEarlyEvict) {
		t.Fatal("expected healthy Home KV miss on early-evicted synced entry to return Has == false")
	}
	if IsForeignAntigravityThoughtSignature(ctx, sigEarlyEvict, scopeB) {
		t.Fatal("expected healthy Home KV miss on early-evicted synced entry to return IsForeign == false")
	}
	client.getErr = errors.New("transient home kv read error")
	if HasAntigravityCredentialSignature(scopeA, sigEarlyEvict) {
		t.Fatal("expected transient Home KV read error after healthy miss NOT to resurrect early-evicted Has ownership")
	}
	if IsForeignAntigravityThoughtSignature(ctx, sigEarlyEvict, scopeB) {
		t.Fatal("expected transient Home KV read error after healthy miss NOT to resurrect early-evicted IsForeign ownership")
	}
	client.getErr = nil

	// (4) Unexpired local entry still falls back gracefully on transient KV read error,
	// and Home mode TTL-aware owner turnover still allows B to become owner after A expires.
	sigLive := signaturetest.AntigravityCAQSWithChannel(719)
	RecordAntigravityCredentialSignature(scopeA, sigLive)
	advance(time.Hour)
	client.getErr = errors.New("transient home kv read error")
	if !HasAntigravityCredentialSignature(scopeA, sigLive) {
		t.Fatal("expected unexpired local entry to return Has == true on transient Home KV read error")
	}
	if !IsForeignAntigravityThoughtSignature(ctx, sigLive, scopeB) {
		t.Fatal("expected unexpired local owner entry to return IsForeign == true on transient Home KV read error")
	}
	if IsForeignAntigravityThoughtSignature(ctx, sigLive, scopeA) {
		t.Fatal("expected unexpired local owner entry not to mark scopeA foreign on transient Home KV read error")
	}
	client.getErr = nil

	advance(SignatureCacheTTL)
	RecordAntigravityCredentialSignature(scopeB, sigLive)
	if !HasAntigravityCredentialSignature(scopeB, sigLive) {
		t.Fatal("expected Home mode to record scopeB ownership after scopeA expired")
	}
	if !IsForeignAntigravityThoughtSignature(ctx, sigLive, scopeA) {
		t.Fatal("expected Home mode TTL-aware owner turnover to mark expired scopeA as foreign after scopeB records")
	}
	if IsForeignAntigravityThoughtSignature(ctx, sigLive, scopeB) {
		t.Fatal("expected scopeB not to be foreign after becoming owner in Home mode")
	}
}

func TestAntigravitySignatureOwnershipScopedHitDoesNotOverwriteUnknownOwner(t *testing.T) {
	t0 := time.Date(2026, 4, 20, 21, 0, 0, 0, time.UTC)
	client, advance := useClockedOwnershipTestHarness(t, t0)

	ctx := context.Background()
	const (
		scopeA = "scoped-hit-remote-owner-a"
		scopeB = "scoped-hit-secondary-b"
	)
	scopeAHash := homekv.HashKeyPart(scopeA)
	scopeBHash := homekv.HashKeyPart(scopeB)

	// (1) Cold node: remote KV has ownerKey=A and scopedKey(B)="1".
	// Querying B hits scopedKey(B) and refreshes ownerKey via KVExpire without reading its value.
	// Local owners must NOT be populated with B, so a subsequent KV read error must NOT mark A foreign.
	sig1 := signaturetest.AntigravityCAQSWithChannel(720)
	RecordAntigravityCredentialSignature(scopeA, sig1)
	RecordAntigravityCredentialSignature(scopeB, sig1)
	ClearAntigravityCredentialSignatures()

	if !HasAntigravityCredentialSignature(scopeB, sig1) {
		t.Fatal("cold node expected HasAntigravityCredentialSignature(scopeB) == true via remote scoped key")
	}
	if IsForeignAntigravityThoughtSignature(ctx, sig1, scopeB) {
		t.Fatal("cold node expected IsForeignAntigravityThoughtSignature(scopeB) == false via remote scoped key")
	}

	norm1 := normalizeAntigravityOwnershipSignature(sig1)
	sigHash1 := sha256.Sum256([]byte(norm1))
	antigravitySignatureOwnershipMu.RLock()
	owners1 := antigravitySignatureOwners
	antigravitySignatureOwnershipMu.RUnlock()
	if entry, ok := owners1.Peek(sigHash1); ok && entry != nil {
		gotOwner, _, _, _ := entry.snapshot()
		if gotOwner == scopeBHash {
			t.Fatalf("cold node scoped hit must not assume remote owner is scopeB (%q)", gotOwner)
		}
	}

	client.getErr = errors.New("transient home kv read error")
	if IsForeignAntigravityThoughtSignature(ctx, sig1, scopeA) {
		t.Fatal("transient Home KV read error after cold scoped(B) hit must NOT misclassify true owner scopeA as foreign")
	}
	if !HasAntigravityCredentialSignature(scopeB, sig1) {
		t.Fatal("expected hydrated scoped(B) entry to remain usable during transient Home KV read error")
	}
	client.getErr = nil

	// (2) Warm node whose local owner entry was invalidated (empty ownerHash) after an earlier miss:
	// remote KV subsequently has ownerKey=A and scopedKey(B)="1". Querying B must NOT fill empty
	// local ownerHash with B, so a subsequent KV read error must NOT misclassify A as foreign.
	sig2 := signaturetest.AntigravityCAQSWithChannel(721)
	norm2 := normalizeAntigravityOwnershipSignature(sig2)
	sigHash2 := sha256.Sum256([]byte(norm2))
	sigHash2Hex := hex.EncodeToString(sigHash2[:])

	RecordAntigravityCredentialSignature(scopeA, sig2)
	advance(SignatureCacheTTL + time.Minute)
	if HasAntigravityCredentialSignature(scopeA, sig2) {
		t.Fatal("expected healthy Home KV miss past TTL to return Has == false")
	}

	remoteExpiry := client.now.Add(SignatureCacheTTL)
	client.entries[antigravitySignatureOwnerKVKey(sigHash2Hex)] = clockedKVEntry{
		value:     []byte(scopeAHash),
		expiresAt: remoteExpiry,
	}
	client.entries[antigravitySignatureScopedKVKey(scopeBHash, sigHash2Hex)] = clockedKVEntry{
		value:     []byte("1"),
		expiresAt: remoteExpiry,
	}

	if !HasAntigravityCredentialSignature(scopeB, sig2) {
		t.Fatal("expected HasAntigravityCredentialSignature(scopeB) == true via remote scoped key")
	}
	if IsForeignAntigravityThoughtSignature(ctx, sig2, scopeB) {
		t.Fatal("expected IsForeignAntigravityThoughtSignature(scopeB) == false via remote scoped key")
	}

	antigravitySignatureOwnershipMu.RLock()
	owners2 := antigravitySignatureOwners
	antigravitySignatureOwnershipMu.RUnlock()
	if entry, ok := owners2.Peek(sigHash2); ok && entry != nil {
		gotOwner, _, _, _ := entry.snapshot()
		if gotOwner != "" {
			t.Fatalf("invalidated local ownerHash = %q after scoped(B) hit, want empty", gotOwner)
		}
	}

	client.getErr = errors.New("transient home kv read error")
	if IsForeignAntigravityThoughtSignature(ctx, sig2, scopeA) {
		t.Fatal("transient Home KV read error after scoped(B) hit on invalidated entry must NOT misclassify scopeA as foreign")
	}
	client.getErr = nil
}

func TestAntigravitySignatureOwnershipOwnerHitRestoreFailPreservesFallback(t *testing.T) {
	t0 := time.Date(2026, 4, 20, 22, 0, 0, 0, time.UTC)
	client, advance := useClockedOwnershipTestHarness(t, t0)

	const scopeA = "owner-hit-restore-fail-a"
	scopeAHash := homekv.HashKeyPart(scopeA)
	sig := signaturetest.AntigravityCAQSWithChannel(722)
	normSig := normalizeAntigravityOwnershipSignature(sig)
	sigHash := sha256.Sum256([]byte(normSig))
	sigHashHex := hex.EncodeToString(sigHash[:])
	scopedKeyA := antigravitySignatureScopedKVKey(scopeAHash, sigHashHex)

	// Record A so both local LRU and Home KV hold A's entries, then evict only scopedKey(A)
	// in Home KV while ownerKey == A remains live.
	RecordAntigravityCredentialSignature(scopeA, sig)
	delete(client.entries, scopedKeyA)

	// Fail scoped KVSet restore when Has(A) confirms ownership via remote ownerKey == A.
	client.setErr = errors.New("home kv scoped restore write failed")
	if !HasAntigravityCredentialSignature(scopeA, sig) {
		t.Fatal("expected HasAntigravityCredentialSignature(scopeA) == true when remote ownerKey == scopeA")
	}
	if _, restored := client.entries[scopedKeyA]; restored {
		t.Fatal("expected scopedKey(A) restore in Home KV to have failed under setErr")
	}
	client.setErr = nil

	// Next call encounters a transient KV read error: Has(A) must still return true using
	// the refreshed local fallback preserved when ownerKey == A was confirmed.
	client.getErr = errors.New("transient home kv read error")
	if !HasAntigravityCredentialSignature(scopeA, sig) {
		t.Fatal("expected HasAntigravityCredentialSignature(scopeA) == true on KV read error after remote ownerKey confirmation")
	}

	// Even if local scoped entry is evicted from store while local owners still holds live A,
	// Home KV error fallback must still return true for owner scopeA.
	antigravitySignatureOwnershipMu.RLock()
	store := antigravitySignatureOwnership
	antigravitySignatureOwnershipMu.RUnlock()
	store.Delete(antigravitySignatureOwnershipKey{scopeHash: scopeAHash, sigHash: sigHash})
	if !HasAntigravityCredentialSignature(scopeA, sig) {
		t.Fatal("expected HasAntigravityCredentialSignature(scopeA) == true via live local owner fallback on KV read error")
	}

	// Once clock advances past SignatureCacheTTL, KV read error must NOT resurrect expired ownership.
	advance(SignatureCacheTTL + time.Minute)
	if HasAntigravityCredentialSignature(scopeA, sig) {
		t.Fatal("expected HasAntigravityCredentialSignature(scopeA) == false once owner fallback expires")
	}
	client.getErr = nil
}

func TestAntigravitySignatureOwnershipScopedHitDoesNotExtendExpiredLocalOwner(t *testing.T) {
	t0 := time.Date(2026, 4, 20, 23, 0, 0, 0, time.UTC)
	client, advance := useClockedOwnershipTestHarness(t, t0)

	ctx := context.Background()
	const (
		scopeA = "expired-owner-scope-a"
		scopeB = "remote-owner-scope-b"
		scopeC = "observer-scope-c"
	)
	scopeBHash := homekv.HashKeyPart(scopeB)
	sig := signaturetest.AntigravityCAQSWithChannel(723)
	normSig := normalizeAntigravityOwnershipSignature(sig)
	sigHash := sha256.Sum256([]byte(normSig))
	sigHashHex := hex.EncodeToString(sigHash[:])

	// 1. Node records ownership under scopeA at t0.
	RecordAntigravityCredentialSignature(scopeA, sig)

	// 2. Clock advances past SignatureCacheTTL so local owner A is expired in LRU
	// (without a local miss invalidating it yet).
	advance(SignatureCacheTTL + time.Minute)

	// 3. Another node writes remote owner B and scoped(B) into Home KV.
	remoteExpiry := client.now.Add(SignatureCacheTTL)
	client.entries[antigravitySignatureOwnerKVKey(sigHashHex)] = clockedKVEntry{
		value:     []byte(scopeBHash),
		expiresAt: remoteExpiry,
	}
	client.entries[antigravitySignatureScopedKVKey(scopeBHash, sigHashHex)] = clockedKVEntry{
		value:     []byte("1"),
		expiresAt: remoteExpiry,
	}

	// 4. Node queries Has(B) (and IsForeign(B)): hits scoped(B) and refreshes remote ownerKey
	// via KVExpire without reading its value. Expired local owner A must NOT be extended.
	if !HasAntigravityCredentialSignature(scopeB, sig) {
		t.Fatal("expected HasAntigravityCredentialSignature(scopeB) == true via remote scoped key")
	}
	if IsForeignAntigravityThoughtSignature(ctx, sig, scopeB) {
		t.Fatal("expected IsForeignAntigravityThoughtSignature(scopeB) == false via remote scoped key")
	}

	// 5. Next call encounters a transient KV read error: expired local owner A must NOT
	// be treated as live (Has(A) == false and IsForeign(C) == false), while hydrated scoped(B) holds.
	client.getErr = errors.New("transient home kv read error")
	if HasAntigravityCredentialSignature(scopeA, sig) {
		t.Fatal("expected HasAntigravityCredentialSignature(scopeA) == false on KV read error; expired local owner A must not be extended by scoped(B) hit")
	}
	if IsForeignAntigravityThoughtSignature(ctx, sig, scopeC) {
		t.Fatal("expected IsForeignAntigravityThoughtSignature(scopeC) == false on KV read error; expired local owner A must not be extended")
	}
	if !HasAntigravityCredentialSignature(scopeB, sig) {
		t.Fatal("expected hydrated scoped(B) entry to remain usable on KV read error")
	}
	client.getErr = nil
}

func TestAntigravitySignatureOwnershipScopedHitMidFlightExpiryDoesNotExtendLocalOwner(t *testing.T) {
	t0 := time.Date(2026, 4, 21, 0, 0, 0, 0, time.UTC)
	client, advance := useClockedOwnershipTestHarness(t, t0)

	ctx := context.Background()
	const (
		scopeA = "midflight-expired-owner-a"
		scopeB = "midflight-remote-owner-b"
		scopeC = "midflight-observer-c"
	)
	scopeBHash := homekv.HashKeyPart(scopeB)

	runCase := func(t *testing.T, sig string, trigger func()) {
		t.Helper()
		normSig := normalizeAntigravityOwnershipSignature(sig)
		sigHash := sha256.Sum256([]byte(normSig))
		sigHashHex := hex.EncodeToString(sigHash[:])
		ownerKey := antigravitySignatureOwnerKVKey(sigHashHex)
		scopedKeyB := antigravitySignatureScopedKVKey(scopeBHash, sigHashHex)

		// 1. Node records ownership under scopeA; advance to 1 minute before A's TTL expires.
		RecordAntigravityCredentialSignature(scopeA, sig)
		advance(SignatureCacheTTL - time.Minute)

		// Remote KV has scoped(B) live while A still has 1 minute left at KVGet(scoped(B)) time.
		client.entries[scopedKeyB] = clockedKVEntry{
			value:     []byte("1"),
			expiresAt: client.now.Add(SignatureCacheTTL),
		}

		// 2. Between KVGet(scoped(B)) and KVExpire(ownerKey), clock advances past A's TTL
		// and remote owner switches to B.
		switched := false
		client.onExpire = func(key string) {
			if key == ownerKey && !switched {
				switched = true
				advance(2 * time.Minute)
				client.entries[ownerKey] = clockedKVEntry{
					value:     []byte(scopeBHash),
					expiresAt: client.now.Add(SignatureCacheTTL),
				}
			}
		}
		trigger()
		client.onExpire = nil
		if !switched {
			t.Fatal("expected KVExpire(ownerKey) hook to trigger mid-flight clock advance")
		}

		// 3. Subsequent KV read error must NOT treat mid-flight-expired local owner A as live.
		client.getErr = errors.New("transient home kv read error")
		if HasAntigravityCredentialSignature(scopeA, sig) {
			t.Fatal("expected HasAntigravityCredentialSignature(scopeA) == false on KV read error after mid-flight owner expiry")
		}
		if IsForeignAntigravityThoughtSignature(ctx, sig, scopeC) {
			t.Fatal("expected IsForeignAntigravityThoughtSignature(scopeC) == false on KV read error after mid-flight owner expiry")
		}
		if !HasAntigravityCredentialSignature(scopeB, sig) {
			t.Fatal("expected hydrated scoped(B) entry to remain usable on KV read error")
		}
		client.getErr = nil
	}

	t.Run("HasAntigravityCredentialSignature", func(t *testing.T) {
		sig := signaturetest.AntigravityCAQSWithChannel(724)
		runCase(t, sig, func() {
			if !HasAntigravityCredentialSignature(scopeB, sig) {
				t.Fatal("expected HasAntigravityCredentialSignature(scopeB) == true via remote scoped key")
			}
		})
	})

	t.Run("IsForeignAntigravityThoughtSignature", func(t *testing.T) {
		sig := signaturetest.AntigravityCAQSWithChannel(725)
		runCase(t, sig, func() {
			if IsForeignAntigravityThoughtSignature(ctx, sig, scopeB) {
				t.Fatal("expected IsForeignAntigravityThoughtSignature(scopeB) == false via remote scoped key")
			}
		})
	})
}
