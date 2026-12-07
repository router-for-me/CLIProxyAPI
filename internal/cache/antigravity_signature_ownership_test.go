package cache

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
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
	RecordAntigravityCredentialSignature("scope-b", sigA)
	if !HasAntigravityCredentialSignature("scope-a", sigA) || HasAntigravityCredentialSignature("scope-b", sigA) {
		t.Fatal("a second observation must not transfer or share ownership")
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
	onGet       func(ctx context.Context, key string)
	onSet       func(ctx context.Context, key string)
	onCAS       func(context.Context, string)
	casErr      error
	lastCASTTL  time.Duration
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

func (c *clockedSignatureKVClient) KVGet(ctx context.Context, key string) ([]byte, bool, error) {
	if c.onGet != nil {
		c.onGet(ctx, key)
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

func (c *clockedSignatureKVClient) KVSet(ctx context.Context, key string, value []byte, opts homekv.KVSetOptions) (bool, error) {
	if c.onSet != nil {
		c.onSet(ctx, key)
	}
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

func (c *clockedSignatureKVClient) KVCompareAndSwap(ctx context.Context, key string, expected []byte, expectedExists bool, value []byte, ttl time.Duration) (bool, error) {
	if c.onCAS != nil {
		c.onCAS(ctx, key)
	}
	if c.casErr != nil {
		return false, c.casErr
	}
	current, found := c.liveEntry(key)
	if found != expectedExists || (found && !bytes.Equal(current.value, expected)) {
		return false, nil
	}
	c.lastCASTTL = ttl
	c.entries[key] = clockedKVEntry{value: bytes.Clone(value), expiresAt: c.now.Add(ttl)}
	return true, nil
}

func installOwnershipTestClock(t *testing.T, kv *clockedSignatureKVClient, homeMode bool) {
	t.Helper()
	ClearAntigravityCredentialSignatures()
	previousClient, previousClock := currentSignatureKVClient, antigravitySignatureOwnershipNow
	currentSignatureKVClient = func() (signatureKVClient, bool, error) { return kv, homeMode, nil }
	antigravitySignatureOwnershipNow = func() time.Time { return kv.now }
	t.Cleanup(func() {
		ClearAntigravityCredentialSignatures()
		currentSignatureKVClient, antigravitySignatureOwnershipNow = previousClient, previousClock
	})
}

func ownershipTestKey(sig string) string {
	hash := sha256.Sum256([]byte(sig))
	return antigravitySignatureOwnerKVKey(hex.EncodeToString(hash[:]))
}

func TestAntigravityOwnershipLocalExpiryRequiresNewPositiveEvidence(t *testing.T) {
	kv := newClockedSignatureKVClient(time.Unix(1000, 0))
	installOwnershipTestClock(t, kv, false)
	sig := signaturetest.AntigravityCAQSWithChannel(25)
	RecordAntigravityCredentialSignatureContext(t.Context(), "account-a", sig)
	kv.advance(SignatureCacheTTL - time.Millisecond)
	if !HasAntigravityCredentialSignatureContext(t.Context(), "account-a", sig) {
		t.Fatal("same account lost ownership before TTL")
	}
	// After sliding renewal on the owner hit above, advancing a full idle TTL expires ownership.
	kv.advance(SignatureCacheTTL)
	if HasAntigravityCredentialSignatureContext(t.Context(), "account-a", sig) || HasAntigravityCredentialSignatureContext(t.Context(), "account-b", sig) {
		t.Fatal("expiration alone authorized an account")
	}
	RecordAntigravityCredentialSignatureContext(t.Context(), "account-b", sig)
	if HasAntigravityCredentialSignatureContext(t.Context(), "account-a", sig) || !HasAntigravityCredentialSignatureContext(t.Context(), "account-b", sig) {
		t.Fatal("the expired owner blocked a new positive upstream observation")
	}
}

func TestAntigravityOwnershipLocalSlidingTTLOnOwnerHit(t *testing.T) {
	kv := newClockedSignatureKVClient(time.Unix(1000, 0))
	installOwnershipTestClock(t, kv, false)
	ctx := t.Context()
	sig := signaturetest.AntigravityCAQSWithChannel(35)

	RecordAntigravityCredentialSignatureContext(ctx, "account-a", sig)
	kv.advance(SignatureCacheTTL - time.Millisecond)
	if !HasAntigravityCredentialSignatureContext(ctx, "account-a", sig) {
		t.Fatal("same account lost ownership before initial TTL")
	}

	// Crossing the original deadline must remain valid because the owner hit slid expiresAt.
	kv.advance(time.Millisecond)
	if !HasAntigravityCredentialSignatureContext(ctx, "account-a", sig) {
		t.Fatal("positive owner hit in Standalone mode did not renew local TTL")
	}

	// Non-owner and foreign lookups must not extend the owner's local lease.
	kv.advance(SignatureCacheTTL - time.Millisecond)
	if HasAntigravityCredentialSignatureContext(ctx, "account-b", sig) {
		t.Fatal("non-owner was authorized while owner lease was live")
	}
	if !IsForeignAntigravityThoughtSignature(ctx, sig, "account-b") {
		t.Fatal("live owner entry was not reported foreign for another account")
	}

	kv.advance(time.Millisecond)
	if HasAntigravityCredentialSignatureContext(ctx, "account-a", sig) {
		t.Fatal("non-owner or foreign lookup improperly extended Standalone local TTL")
	}
	if IsForeignAntigravityThoughtSignature(ctx, sig, "account-b") {
		t.Fatal("expired Standalone entry was still reported foreign")
	}
}

func TestAntigravityOwnershipHomeNXAdoptsOwnerAndStopsLocalFallback(t *testing.T) {
	kv := newClockedSignatureKVClient(time.Unix(1000, 0))
	installOwnershipTestClock(t, kv, true)
	sig := signaturetest.AntigravityCAQSWithChannel(26)
	ctx := t.Context()
	key := ownershipTestKey(sig)
	remote := homekv.HashKeyPart("account-b")
	if _, err := kv.KVSet(ctx, key, []byte(remote), homekv.KVSetOptions{EX: time.Minute}); err != nil {
		t.Fatal(err)
	}
	RecordAntigravityCredentialSignatureContext(ctx, "account-a", sig)
	if HasAntigravityCredentialSignatureContext(ctx, "account-a", sig) {
		t.Fatal("a conflicting claim overrode the remote owner")
	}
	if expires := kv.entries[key].expiresAt; !expires.Equal(kv.now.Add(time.Minute)) {
		t.Fatal("an observation by a different owner changed the remote lease")
	}
	if !HasAntigravityCredentialSignatureContext(ctx, "account-b", sig) {
		t.Fatal("the conflicting Home owner must be the sole authority")
	}
	kv.getErr = errors.New("KV unavailable")
	if HasAntigravityCredentialSignatureContext(ctx, "account-a", sig) || HasAntigravityCredentialSignatureContext(ctx, "account-b", sig) {
		t.Fatal("a Home error must not authorize a local fallback")
	}
	kv.getErr = nil
	kv.advance(SignatureCacheTTL)
	if HasAntigravityCredentialSignatureContext(ctx, "account-a", sig) || HasAntigravityCredentialSignatureContext(ctx, "account-b", sig) {
		t.Fatal("the caller must not backfill stale ownership after an NX conflict or remote expiry")
	}
}

func TestAntigravityOwnershipHomeBackfillRequiresLiveEvidenceAndSuccessfulNX(t *testing.T) {
	kv := newClockedSignatureKVClient(time.Unix(1000, 0))
	installOwnershipTestClock(t, kv, true)
	ctx := t.Context()
	sig := signaturetest.AntigravityCAQSWithChannel(27)
	kv.setErr = errors.New("temporary write failure")
	RecordAntigravityCredentialSignatureContext(ctx, "account-a", sig)
	if HasAntigravityCredentialSignatureContext(ctx, "account-a", sig) {
		t.Fatal("unsynced local evidence was authorized during a write failure")
	}
	kv.advance(SignatureCacheTTL - 247*time.Millisecond)
	kv.setErr = nil
	if !HasAntigravityCredentialSignatureContext(ctx, "account-a", sig) {
		t.Fatal("live evidence was not backfilled")
	}
	if got := kv.lastSetOpts; !got.NX || got.PX != 247*time.Millisecond || got.EX != 0 {
		t.Fatalf("backfill options = %+v, want NX and the remaining 247ms TTL", got)
	}
	ClearAntigravityCredentialSignatures()
	if !HasAntigravityCredentialSignatureContext(ctx, "account-a", sig) || HasAntigravityCredentialSignatureContext(ctx, "account-b", sig) {
		t.Fatal("another node did not respect the authoritative owner")
	}
	kv.advance(SignatureCacheTTL)
	if HasAntigravityCredentialSignatureContext(ctx, "account-a", sig) {
		t.Fatal("an expired remote lease was still authorized")
	}
}

func TestAntigravityOwnershipHomeCancellationUsesRequestContext(t *testing.T) {
	kv := newClockedSignatureKVClient(time.Unix(1000, 0))
	installOwnershipTestClock(t, kv, true)
	ctx := t.Context()
	sig := signaturetest.AntigravityCAQSWithChannel(28)
	writeCtx, cancelWrite := context.WithCancel(ctx)
	defer cancelWrite()
	kv.onSet = func(got context.Context, _ string) {
		if got != writeCtx {
			t.Fatal("KV SET did not receive the request context")
		}
		cancelWrite()
		kv.setErr = got.Err()
	}
	RecordAntigravityCredentialSignatureContext(writeCtx, "account-a", sig)
	kv.onSet, kv.setErr = nil, nil
	if _, exists := kv.entries[ownershipTestKey(sig)]; exists {
		t.Fatal("canceled ownership record reached Home")
	}
	RecordAntigravityCredentialSignatureContext(ctx, "account-a", sig)
	readCtx, cancelRead := context.WithCancel(ctx)
	defer cancelRead()
	kv.onGet = func(got context.Context, _ string) {
		if got != readCtx {
			t.Fatal("KV GET did not receive the request context")
		}
		cancelRead()
	}
	if HasAntigravityCredentialSignatureContext(readCtx, "account-a", sig) {
		t.Fatal("a positive reply after cancellation authorized replay")
	}
}

func TestAntigravityOwnershipHomeUnreadableConflictCannotBackfillLater(t *testing.T) {
	kv := newClockedSignatureKVClient(time.Unix(1000, 0))
	installOwnershipTestClock(t, kv, true)
	ctx := t.Context()
	sig := signaturetest.AntigravityCAQSWithChannel(30)
	if _, err := kv.KVSet(ctx, ownershipTestKey(sig), []byte(homekv.HashKeyPart("account-b")), homekv.KVSetOptions{EX: time.Second}); err != nil {
		t.Fatal(err)
	}
	kv.getErr = errors.New("cannot read conflicting owner")
	RecordAntigravityCredentialSignatureContext(ctx, "account-a", sig)
	kv.getErr = nil
	kv.advance(time.Second)
	if HasAntigravityCredentialSignatureContext(ctx, "account-a", sig) {
		t.Fatal("an earlier unreadable NX conflict was improperly backfilled after expiration")
	}
}

func TestAntigravityHomeOwnershipCASRenewsOnlyUnchangedOwner(t *testing.T) {
	kv := newClockedSignatureKVClient(time.Unix(1000, 0))
	installOwnershipTestClock(t, kv, true)
	ctx := t.Context()
	sig := signaturetest.AntigravityCAQSWithChannel(31)
	key := ownershipTestKey(sig)
	RecordAntigravityCredentialSignatureContext(ctx, "account-a", sig)
	kv.advance(SignatureCacheTTL - time.Millisecond)
	if !HasAntigravityCredentialSignatureContext(ctx, "account-a", sig) || kv.lastCASTTL != SignatureCacheTTL || kv.expireCalls != 0 {
		t.Fatalf("live ownership renewal did not use the full millisecond CAS lease: ttl=%v expire=%d", kv.lastCASTTL, kv.expireCalls)
	}
	kv.advance(time.Millisecond)
	if !HasAntigravityCredentialSignatureContext(ctx, "account-a", sig) {
		t.Fatal("recent hit did not renew the lease")
	}
	kv.onCAS = func(got context.Context, gotKey string) {
		if got != ctx || gotKey != key {
			t.Fatal("CAS did not receive the request context and exact owner key")
		}
		kv.entries[key] = clockedKVEntry{value: []byte(homekv.HashKeyPart("account-b")), expiresAt: kv.now.Add(time.Minute)}
	}
	if HasAntigravityCredentialSignatureContext(ctx, "account-a", sig) || !kv.entries[key].expiresAt.Equal(kv.now.Add(time.Minute)) {
		t.Fatal("a simultaneous owner replacement was authorized or renewed")
	}
	kv.onCAS = nil
	if !HasAntigravityCredentialSignatureContext(ctx, "account-b", sig) {
		t.Fatal("current remote owner was not recognized")
	}
	kv.onCAS = func(context.Context, string) { delete(kv.entries, key) }
	if HasAntigravityCredentialSignatureContext(ctx, "account-b", sig) {
		t.Fatal("a deleted owner was authorized after CAS")
	}
	kv.onCAS = nil
	if HasAntigravityCredentialSignatureContext(ctx, "account-a", sig) || HasAntigravityCredentialSignatureContext(ctx, "account-b", sig) || len(kv.entries) != 0 {
		t.Fatal("a previously synchronized owner was resurrected after deletion")
	}
}

func TestAntigravityOwnershipExpiredHomeOwnerDoesNotBlockNewObservation(t *testing.T) {
	kv := newClockedSignatureKVClient(time.Unix(1000, 0))
	installOwnershipTestClock(t, kv, true)
	ctx := t.Context()
	sig := signaturetest.AntigravityCAQSWithChannel(33)
	key := ownershipTestKey(sig)
	if _, err := kv.KVSet(ctx, key, []byte(homekv.HashKeyPart("account-a")), homekv.KVSetOptions{EX: time.Second}); err != nil {
		t.Fatal(err)
	}
	RecordAntigravityCredentialSignatureContext(ctx, "account-b", sig)
	kv.advance(time.Second)
	if HasAntigravityCredentialSignatureContext(ctx, "account-b", sig) {
		t.Fatal("the earlier rejected claim was resurrected")
	}
	RecordAntigravityCredentialSignatureContext(ctx, "account-b", sig)
	if !HasAntigravityCredentialSignatureContext(ctx, "account-b", sig) || HasAntigravityCredentialSignatureContext(ctx, "account-a", sig) {
		t.Fatal("the new observation was blocked by the expired remote lease")
	}
}

func TestAntigravityOwnershipRespectsConfiguredThoughtSignatureTTL(t *testing.T) {
	prevTTL := ThoughtSignatureTTL()
	t.Cleanup(func() { SetThoughtSignatureTTL(prevTTL) })

	customTTL := 48 * time.Hour
	SetThoughtSignatureTTL(customTTL)
	if got := ThoughtSignatureTTL(); got != customTTL {
		t.Fatalf("ThoughtSignatureTTL() = %v, want %v", got, customTTL)
	}

	kv := newClockedSignatureKVClient(time.Unix(1000, 0))
	installOwnershipTestClock(t, kv, true)
	ctx := t.Context()
	sig := signaturetest.AntigravityCAQSWithChannel(34)

	RecordAntigravityCredentialSignatureContext(ctx, "account-a", sig)
	// Survives well beyond the previous hardcoded 3-hour limit.
	kv.advance(24 * time.Hour)
	if !HasAntigravityCredentialSignatureContext(ctx, "account-a", sig) {
		t.Fatal("ownership expired before configured 48h TTL")
	}
	if kv.lastCASTTL != customTTL {
		t.Fatalf("CAS renewal TTL = %v, want %v", kv.lastCASTTL, customTTL)
	}

	// Expires right at the configured TTL boundary after renewal.
	kv.advance(customTTL)
	if HasAntigravityCredentialSignatureContext(ctx, "account-a", sig) {
		t.Fatal("ownership remained valid past configured 48h TTL")
	}

	// Standalone mode must also honor and slide the configured TTL on owner hits.
	standaloneKV := newClockedSignatureKVClient(time.Unix(2000, 0))
	installOwnershipTestClock(t, standaloneKV, false)
	standaloneSig := signaturetest.AntigravityCAQSWithChannel(36)
	RecordAntigravityCredentialSignatureContext(ctx, "account-a", standaloneSig)
	standaloneKV.advance(24 * time.Hour)
	if !HasAntigravityCredentialSignatureContext(ctx, "account-a", standaloneSig) {
		t.Fatal("Standalone ownership expired before configured 48h TTL")
	}
	standaloneKV.advance(customTTL - time.Millisecond)
	if !HasAntigravityCredentialSignatureContext(ctx, "account-a", standaloneSig) {
		t.Fatal("Standalone owner hit did not slide configured 48h TTL")
	}
	standaloneKV.advance(customTTL)
	if HasAntigravityCredentialSignatureContext(ctx, "account-a", standaloneSig) {
		t.Fatal("Standalone ownership remained valid past configured 48h TTL")
	}

	// Sub-second values round up to whole seconds so all backends agree.
	SetThoughtSignatureTTL(500 * time.Millisecond)
	if got := ThoughtSignatureTTL(); got != time.Second {
		t.Fatalf("ThoughtSignatureTTL(500ms) = %v, want 1s", got)
	}
	SetThoughtSignatureTTL(1500 * time.Millisecond)
	if got := ThoughtSignatureTTL(); got != 2*time.Second {
		t.Fatalf("ThoughtSignatureTTL(1500ms) = %v, want 2s", got)
	}

	// Non-positive values reset to the default TTL.
	SetThoughtSignatureTTL(0)
	if got := ThoughtSignatureTTL(); got != SignatureCacheTTL {
		t.Fatalf("ThoughtSignatureTTL() after reset = %v, want %v", got, SignatureCacheTTL)
	}
}

func TestAntigravityOwnershipStandaloneRecordsOnCanceledContext(t *testing.T) {
	kv := newClockedSignatureKVClient(time.Unix(3000, 0))
	installOwnershipTestClock(t, kv, false)

	liveCtx := t.Context()
	canceledCtx, cancel := context.WithCancel(liveCtx)
	cancel()

	sig := signaturetest.AntigravityCAQSWithChannel(37)
	RecordAntigravityCredentialSignatureContext(canceledCtx, "account-a", sig)

	if !HasAntigravityCredentialSignatureContext(liveCtx, "account-a", sig) {
		t.Fatal("Standalone LRU did not record signature ownership when request ctx was already canceled")
	}
	if HasAntigravityCredentialSignatureContext(liveCtx, "account-b", sig) {
		t.Fatal("non-owner account-b must not own sig recorded under account-a")
	}
	if !IsForeignAntigravityThoughtSignature(liveCtx, sig, "account-b") {
		t.Fatal("sig recorded under canceled ctx must be reported foreign for account-b")
	}

	sigNilCtx := signaturetest.AntigravityCAQSWithChannel(38)
	RecordAntigravityCredentialSignatureContext(nil, "account-a", sigNilCtx)
	if !HasAntigravityCredentialSignatureContext(liveCtx, "account-a", sigNilCtx) {
		t.Fatal("Standalone LRU did not record signature ownership when ctx was nil")
	}
}

func TestAntigravityOwnershipHomeSkipsPublishOnCanceledContextAndBackfillsOnLiveHit(t *testing.T) {
	kv := newClockedSignatureKVClient(time.Unix(4000, 0))
	installOwnershipTestClock(t, kv, true)

	liveCtx := t.Context()
	canceledCtx, cancel := context.WithCancel(liveCtx)
	cancel()

	setCalls := 0
	kv.onSet = func(context.Context, string) {
		setCalls++
	}

	sig := signaturetest.AntigravityCAQSWithChannel(39)
	RecordAntigravityCredentialSignatureContext(canceledCtx, "account-a", sig)

	if setCalls != 0 {
		t.Fatalf("Home KVSet calls on canceled ctx = %d, want 0", setCalls)
	}
	if _, exists := kv.entries[ownershipTestKey(sig)]; exists {
		t.Fatal("canceled ownership record must not publish to Home KV")
	}
	if HasAntigravityCredentialSignatureContext(liveCtx, "account-b", sig) {
		t.Fatal("non-owner must not be authorized or trigger backfill from pending local evidence")
	}
	if setCalls != 0 {
		t.Fatalf("non-owner lookup triggered %d Home KVSet calls, want 0", setCalls)
	}
	if !HasAntigravityCredentialSignatureContext(liveCtx, "account-a", sig) {
		t.Fatal("owner live lookup did not backfill pending evidence recorded under canceled ctx")
	}
	if setCalls != 1 {
		t.Fatalf("Home KVSet calls after live owner backfill = %d, want 1", setCalls)
	}
}
