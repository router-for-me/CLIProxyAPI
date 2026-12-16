package kvstore

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"go.etcd.io/bbolt"
	bbolterrors "go.etcd.io/bbolt/errors"
)

func TestResolvePath_DefaultRelativeTildeAndAbsolute(t *testing.T) {
	cwd, errGetwd := os.Getwd()
	if errGetwd != nil {
		t.Fatalf("os.Getwd() error = %v", errGetwd)
	}
	wantDefault := filepath.Clean(filepath.Join(cwd, config.DefaultKVStorePath))

	for _, raw := range []string{"", "   ", "\t\n"} {
		got, errResolve := ResolvePath(raw)
		if errResolve != nil {
			t.Fatalf("ResolvePath(%q) error = %v", raw, errResolve)
		}
		if got != wantDefault {
			t.Fatalf("ResolvePath(%q) = %q, want %q", raw, got, wantDefault)
		}
	}

	gotRel, errRel := ResolvePath(" ./data/nested/../custom.db ")
	if errRel != nil {
		t.Fatalf("ResolvePath(relative) error = %v", errRel)
	}
	wantRel := filepath.Clean(filepath.Join(cwd, "data", "custom.db"))
	if gotRel != wantRel {
		t.Fatalf("ResolvePath(relative) = %q, want %q", gotRel, wantRel)
	}

	homeDir, errHome := os.UserHomeDir()
	if errHome != nil {
		t.Fatalf("os.UserHomeDir() error = %v", errHome)
	}
	gotTilde, errTilde := ResolvePath("~/custom/kv.db")
	if errTilde != nil {
		t.Fatalf("ResolvePath(tilde) error = %v", errTilde)
	}
	wantTilde := filepath.Clean(filepath.Join(homeDir, "custom", "kv.db"))
	if gotTilde != wantTilde {
		t.Fatalf("ResolvePath(tilde) = %q, want %q", gotTilde, wantTilde)
	}

	gotHomeOnly, errHomeOnly := ResolvePath("~")
	if errHomeOnly != nil {
		t.Fatalf("ResolvePath(~) error = %v", errHomeOnly)
	}
	if gotHomeOnly != filepath.Clean(homeDir) {
		t.Fatalf("ResolvePath(~) = %q, want %q", gotHomeOnly, filepath.Clean(homeDir))
	}

	absInput := filepath.Join(t.TempDir(), "sub", "kv.db")
	gotAbs, errAbs := ResolvePath(absInput)
	if errAbs != nil {
		t.Fatalf("ResolvePath(abs) error = %v", errAbs)
	}
	if gotAbs != filepath.Clean(absInput) {
		t.Fatalf("ResolvePath(abs) = %q, want %q", gotAbs, filepath.Clean(absInput))
	}

	gotDefaultAuth, errDefaultAuth := ResolvePathWithAuthDir("", "")
	if errDefaultAuth != nil {
		t.Fatalf("ResolvePathWithAuthDir('', '') error = %v", errDefaultAuth)
	}
	wantDefaultAuth := filepath.Clean(filepath.Join(homeDir, ".cli-proxy-api", config.DefaultKVStorePath))
	if gotDefaultAuth != wantDefaultAuth {
		t.Fatalf("ResolvePathWithAuthDir('', '') = %q, want %q", gotDefaultAuth, wantDefaultAuth)
	}

	customAuthDir := filepath.Join(t.TempDir(), "auth-dir")
	gotCustomAuth, errCustomAuth := ResolvePathWithAuthDir("   ", customAuthDir)
	if errCustomAuth != nil {
		t.Fatalf("ResolvePathWithAuthDir(blank, customAuthDir) error = %v", errCustomAuth)
	}
	wantCustomAuth := filepath.Clean(filepath.Join(customAuthDir, config.DefaultKVStorePath))
	if gotCustomAuth != wantCustomAuth {
		t.Fatalf("ResolvePathWithAuthDir(blank, customAuthDir) = %q, want %q", gotCustomAuth, wantCustomAuth)
	}

	explicitOverride := filepath.Join(t.TempDir(), "explicit", "override.db")
	gotOverride, errOverride := ResolvePathWithAuthDir(explicitOverride, customAuthDir)
	if errOverride != nil {
		t.Fatalf("ResolvePathWithAuthDir(explicit, customAuthDir) error = %v", errOverride)
	}
	if gotOverride != filepath.Clean(explicitOverride) {
		t.Fatalf("ResolvePathWithAuthDir(explicit, customAuthDir) = %q, want %q", gotOverride, filepath.Clean(explicitOverride))
	}
}

func TestBuildSetArgsAndDurationCeil(t *testing.T) {
	if got := DurationCeil(0, time.Second); got != 0 {
		t.Fatalf("DurationCeil(0) = %d, want 0", got)
	}
	if got := DurationCeil(1001*time.Millisecond, time.Second); got != 2 {
		t.Fatalf("DurationCeil(1001ms, 1s) = %d, want 2", got)
	}
	if got := DurationCeil(time.Duration(math.MaxInt64), time.Second); got <= 0 {
		t.Fatalf("DurationCeil(MaxInt64, 1s) = %d, want positive int64 without overflow", got)
	}
	if got := DurationCeil(time.Duration(math.MaxInt64), 1); got != math.MaxInt64 {
		t.Fatalf("DurationCeil(MaxInt64, 1ns) = %d, want MaxInt64", got)
	}

	args, errArgs := BuildSetArgs("key", []byte("value"), KVSetOptions{EX: 2 * time.Second, NX: true})
	if errArgs != nil {
		t.Fatalf("BuildSetArgs(EX NX) error = %v", errArgs)
	}
	want := []any{"key", []byte("value"), "EX", int64(2), "NX"}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("BuildSetArgs(EX NX) = %#v, want %#v", args, want)
	}

	args, errArgs = BuildSetArgs("key", []byte("value"), KVSetOptions{PX: 1500 * time.Millisecond, XX: true})
	if errArgs != nil {
		t.Fatalf("BuildSetArgs(PX XX) error = %v", errArgs)
	}
	want = []any{"key", []byte("value"), "PX", int64(1500), "XX"}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("BuildSetArgs(PX XX) = %#v, want %#v", args, want)
	}

	if _, errEmpty := BuildSetArgs("   ", []byte("v"), KVSetOptions{}); errEmpty == nil || errEmpty.Error() != "home kv: key is empty" {
		t.Fatalf("BuildSetArgs(empty key) error = %v, want 'home kv: key is empty'", errEmpty)
	}
	if _, errExPx := BuildSetArgs("k", []byte("v"), KVSetOptions{EX: time.Second, PX: time.Millisecond}); errExPx == nil || errExPx.Error() != "home kv: EX and PX are mutually exclusive" {
		t.Fatalf("BuildSetArgs(EX PX) error = %v, want 'home kv: EX and PX are mutually exclusive'", errExPx)
	}
	if _, errNeg := BuildSetArgs("k", []byte("v"), KVSetOptions{EX: -time.Second}); errNeg == nil || errNeg.Error() != "home kv: ttl must not be negative" {
		t.Fatalf("BuildSetArgs(negative EX) error = %v, want 'home kv: ttl must not be negative'", errNeg)
	}
	if _, errNxXx := BuildSetArgs("k", []byte("v"), KVSetOptions{NX: true, XX: true}); errNxXx == nil || errNxXx.Error() != "home kv: NX and XX are mutually exclusive" {
		t.Fatalf("BuildSetArgs(NX XX) error = %v, want 'home kv: NX and XX are mutually exclusive'", errNxXx)
	}
	if ErrCompareAndSwapUnsupported == nil || ErrCompareAndSwapUnsupported.Error() != "kvstore: compare-and-swap command is not supported" {
		t.Fatalf("ErrCompareAndSwapUnsupported = %v, want 'kvstore: compare-and-swap command is not supported'", ErrCompareAndSwapUnsupported)
	}
}

func TestBoltStore_EnvelopeAndBasicOperations(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	var clockMu sync.RWMutex
	currentNow := func() time.Time {
		clockMu.RLock()
		defer clockMu.RUnlock()
		return now
	}

	dbPath := filepath.Join(t.TempDir(), "nested", "dir", "kv.db")
	store, errOpen := OpenBoltStore(dbPath, WithNowFunc(currentNow), WithSweepInterval(0))
	if errOpen != nil {
		t.Fatalf("OpenBoltStore() error = %v", errOpen)
	}
	t.Cleanup(func() {
		_ = store.Close()
	})

	if store.Path() != filepath.Clean(dbPath) {
		t.Fatalf("store.Path() = %q, want %q", store.Path(), filepath.Clean(dbPath))
	}

	ctx := context.Background()

	// Basic Set & Get
	written, errSet := store.KVSet(ctx, "cpa:test:k1", []byte("val1"), KVSetOptions{})
	if errSet != nil || !written {
		t.Fatalf("KVSet(k1) = %v, %v; want true, nil", written, errSet)
	}
	// Direct 9-byte binary envelope layout assertions (version == 0x01, big-endian expiresAtUnixNano, raw payload)
	if _, errSetTTL := store.KVSet(ctx, "cpa:test:env-ttl", []byte("payload-bytes"), KVSetOptions{EX: 3 * time.Second}); errSetTTL != nil {
		t.Fatalf("KVSet(env-ttl) error = %v", errSetTTL)
	}
	errInspectEnvelope := store.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(boltKVBucket)
		rawNoTTL := b.Get([]byte("cpa:test:k1"))
		if len(rawNoTTL) != envelopeHeaderSize+len("val1") {
			t.Fatalf("rawNoTTL len = %d, want %d", len(rawNoTTL), envelopeHeaderSize+len("val1"))
		}
		if rawNoTTL[0] != envelopeVersionV1 {
			t.Fatalf("rawNoTTL version = 0x%02x, want 0x%02x", rawNoTTL[0], envelopeVersionV1)
		}
		if exp := binary.BigEndian.Uint64(rawNoTTL[1:envelopeHeaderSize]); exp != 0 {
			t.Fatalf("rawNoTTL expiresAt = %d, want 0", exp)
		}
		if string(rawNoTTL[envelopeHeaderSize:]) != "val1" {
			t.Fatalf("rawNoTTL payload = %q, want val1", rawNoTTL[envelopeHeaderSize:])
		}

		rawTTL := b.Get([]byte("cpa:test:env-ttl"))
		wantExp := uint64(now.Add(3 * time.Second).UnixNano())
		if rawTTL[0] != envelopeVersionV1 {
			t.Fatalf("rawTTL version = 0x%02x, want 0x%02x", rawTTL[0], envelopeVersionV1)
		}
		if gotExp := binary.BigEndian.Uint64(rawTTL[1:envelopeHeaderSize]); gotExp != wantExp {
			t.Fatalf("rawTTL expiresAt = %d, want %d", gotExp, wantExp)
		}
		if string(rawTTL[envelopeHeaderSize:]) != "payload-bytes" {
			t.Fatalf("rawTTL payload = %q, want payload-bytes", rawTTL[envelopeHeaderSize:])
		}
		return nil
	})
	if errInspectEnvelope != nil {
		t.Fatalf("inspect binary envelope error = %v", errInspectEnvelope)
	}

	// Explicit KVSetNX and KVCompareAndSwap match/mismatch branches on unexpired keys
	nxOK, errSetNX1 := store.KVSetNX(ctx, "cpa:test:setnx", []byte("first"), 10*time.Second)
	if errSetNX1 != nil || !nxOK {
		t.Fatalf("KVSetNX(first) = %v, %v; want true, nil", nxOK, errSetNX1)
	}
	nxDup, errSetNX2 := store.KVSetNX(ctx, "cpa:test:setnx", []byte("second"), 10*time.Second)
	if errSetNX2 != nil || nxDup {
		t.Fatalf("KVSetNX(duplicate) = %v, %v; want false, nil", nxDup, errSetNX2)
	}
	if casMismatchVal, errCASMismatchVal := store.KVCompareAndSwap(ctx, "cpa:test:setnx", []byte("wrong"), true, []byte("updated"), 10*time.Second); errCASMismatchVal != nil || casMismatchVal {
		t.Fatalf("KVCompareAndSwap(value mismatch) = %v, %v; want false, nil", casMismatchVal, errCASMismatchVal)
	}
	if casMismatchExist, errCASMismatchExist := store.KVCompareAndSwap(ctx, "cpa:test:setnx", nil, false, []byte("updated"), 10*time.Second); errCASMismatchExist != nil || casMismatchExist {
		t.Fatalf("KVCompareAndSwap(exists mismatch) = %v, %v; want false, nil", casMismatchExist, errCASMismatchExist)
	}
	if casMatch, errCASMatch := store.KVCompareAndSwap(ctx, "cpa:test:setnx", []byte("first"), true, []byte("updated"), 10*time.Second); errCASMatch != nil || !casMatch {
		t.Fatalf("KVCompareAndSwap(match) = %v, %v; want true, nil", casMatch, errCASMatch)
	}
	if gotCAS, foundCAS, errGetCAS := store.KVGet(ctx, "cpa:test:setnx"); errGetCAS != nil || !foundCAS || string(gotCAS) != "updated" {
		t.Fatalf("KVGet(setnx) after CAS = %q, %v, %v; want updated, true, nil", gotCAS, foundCAS, errGetCAS)
	}
	got, found, errGet := store.KVGet(ctx, "cpa:test:k1")
	if errGet != nil || !found || string(got) != "val1" {
		t.Fatalf("KVGet(k1) = %q, %v, %v; want val1, true, nil", got, found, errGet)
	}
	// Mutating returned slice must not mutate stored value
	got[0] = 'X'
	gotAgain, foundAgain, errGetAgain := store.KVGet(ctx, "cpa:test:k1")
	if errGetAgain != nil || !foundAgain || string(gotAgain) != "val1" {
		t.Fatalf("KVGet(k1) after caller slice mutation = %q, %v, %v; want val1, true, nil", gotAgain, foundAgain, errGetAgain)
	}

	// Missing key
	missVal, missFound, errMiss := store.KVGet(ctx, "cpa:test:missing")
	if errMiss != nil || missFound || missVal != nil {
		t.Fatalf("KVGet(missing) = %v, %v, %v; want nil, false, nil", missVal, missFound, errMiss)
	}

	// KVMSet & KVMGet
	if errMSet := store.KVMSet(ctx, map[string][]byte{
		"cpa:test:m1": []byte("mv1"),
		"cpa:test:m2": []byte("mv2"),
	}); errMSet != nil {
		t.Fatalf("KVMSet() error = %v", errMSet)
	}
	mvals, mfound, errMGet := store.KVMGet(ctx, "cpa:test:m1", "cpa:test:missing", "cpa:test:m2")
	if errMGet != nil {
		t.Fatalf("KVMGet() error = %v", errMGet)
	}
	if len(mvals) != 3 || len(mfound) != 3 {
		t.Fatalf("KVMGet() lengths = %d, %d; want 3, 3", len(mvals), len(mfound))
	}
	if !mfound[0] || string(mvals[0]) != "mv1" || mfound[1] || mvals[1] != nil || !mfound[2] || string(mvals[2]) != "mv2" {
		t.Fatalf("KVMGet() = %q / %v; unexpected values", mvals, mfound)
	}

	// KVDel
	deleted, errDel := store.KVDel(ctx, "cpa:test:m1", "cpa:test:m1", "cpa:test:missing")
	if errDel != nil || deleted != 1 {
		t.Fatalf("KVDel() = %d, %v; want 1, nil", deleted, errDel)
	}
	_, foundAfterDel, errAfterDel := store.KVGet(ctx, "cpa:test:m1")
	if errAfterDel != nil || foundAfterDel {
		t.Fatalf("KVGet(m1) after KVDel = %v, %v; want false, nil", foundAfterDel, errAfterDel)
	}

	// KVIncrBy & overflow defense
	valIncr, errIncr := store.KVIncrBy(ctx, "cpa:test:counter", 5)
	if errIncr != nil || valIncr != 5 {
		t.Fatalf("KVIncrBy(new, 5) = %d, %v; want 5, nil", valIncr, errIncr)
	}
	valIncr, errIncr = store.KVIncrBy(ctx, "cpa:test:counter", -2)
	if errIncr != nil || valIncr != 3 {
		t.Fatalf("KVIncrBy(existing, -2) = %d, %v; want 3, nil", valIncr, errIncr)
	}
	if _, errNonInt := store.KVIncrBy(ctx, "cpa:test:k1", 1); errNonInt == nil {
		t.Fatal("KVIncrBy(non-integer) error = nil, want error")
	}
	if _, errMaxSet := store.KVSet(ctx, "cpa:test:max", []byte("9223372036854775807"), KVSetOptions{}); errMaxSet != nil {
		t.Fatalf("KVSet(max int64) error = %v", errMaxSet)
	}
	if _, errOverflow := store.KVIncrBy(ctx, "cpa:test:max", 1); errOverflow == nil {
		t.Fatal("KVIncrBy(positive overflow) error = nil, want overflow error")
	}
	if _, errMinSet := store.KVSet(ctx, "cpa:test:min", []byte("-9223372036854775808"), KVSetOptions{}); errMinSet != nil {
		t.Fatalf("KVSet(min int64) error = %v", errMinSet)
	}
	if _, errUnderflow := store.KVIncrBy(ctx, "cpa:test:min", -1); errUnderflow == nil || math.MinInt64 == 0 {
		t.Fatal("KVIncrBy(negative overflow) error = nil, want overflow error")
	}

	// Corrupted envelope defense: length < 9 and unsupported version != 0x01
	errCorruptWrite := store.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(boltKVBucket)
		if errPut := b.Put([]byte("cpa:test:short"), []byte{0x01, 0x02, 0x03}); errPut != nil {
			return errPut
		}
		badVer := make([]byte, envelopeHeaderSize+3)
		badVer[0] = 0x02
		copy(badVer[envelopeHeaderSize:], "abc")
		return b.Put([]byte("cpa:test:badver"), badVer)
	})
	if errCorruptWrite != nil {
		t.Fatalf("inject corrupted entries error = %v", errCorruptWrite)
	}

	if _, _, errShort := store.KVGet(ctx, "cpa:test:short"); errShort == nil || !strings.Contains(errShort.Error(), "corrupted entry") {
		t.Fatalf("KVGet(short envelope) error = %v, want corrupted entry error", errShort)
	}
	if _, _, errBadVer := store.KVGet(ctx, "cpa:test:badver"); errBadVer == nil || !strings.Contains(errBadVer.Error(), "unsupported envelope version") {
		t.Fatalf("KVGet(bad version envelope) error = %v, want unsupported envelope version error", errBadVer)
	}
	if _, _, errTTLShort := store.KVTTL(ctx, "cpa:test:short"); errTTLShort == nil {
		t.Fatal("KVTTL(short envelope) error = nil, want error")
	}
	if _, errIncrShort := store.KVIncrBy(ctx, "cpa:test:short", 1); errIncrShort == nil {
		t.Fatal("KVIncrBy(short envelope) error = nil, want error")
	}

	// Context cancellation check across all KV methods
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, errKVGet := store.KVGet(canceledCtx, "cpa:test:k1"); !errors.Is(errKVGet, context.Canceled) {
		t.Fatalf("KVGet(canceledCtx) error = %v, want context.Canceled", errKVGet)
	}
	if _, errKVSet := store.KVSet(canceledCtx, "cpa:test:k1", []byte("v"), KVSetOptions{}); !errors.Is(errKVSet, context.Canceled) {
		t.Fatalf("KVSet(canceledCtx) error = %v, want context.Canceled", errKVSet)
	}
	if _, errKVSetNX := store.KVSetNX(canceledCtx, "cpa:test:k1", []byte("v"), time.Second); !errors.Is(errKVSetNX, context.Canceled) {
		t.Fatalf("KVSetNX(canceledCtx) error = %v, want context.Canceled", errKVSetNX)
	}
	if _, errKVCAS := store.KVCompareAndSwap(canceledCtx, "cpa:test:k1", nil, false, []byte("v"), 0); !errors.Is(errKVCAS, context.Canceled) {
		t.Fatalf("KVCompareAndSwap(canceledCtx) error = %v, want context.Canceled", errKVCAS)
	}
	if _, errKVDel := store.KVDel(canceledCtx, "cpa:test:k1"); !errors.Is(errKVDel, context.Canceled) {
		t.Fatalf("KVDel(canceledCtx) error = %v, want context.Canceled", errKVDel)
	}
	if _, errKVExpire := store.KVExpire(canceledCtx, "cpa:test:k1", time.Second); !errors.Is(errKVExpire, context.Canceled) {
		t.Fatalf("KVExpire(canceledCtx) error = %v, want context.Canceled", errKVExpire)
	}
	if _, _, errKVTTL := store.KVTTL(canceledCtx, "cpa:test:k1"); !errors.Is(errKVTTL, context.Canceled) {
		t.Fatalf("KVTTL(canceledCtx) error = %v, want context.Canceled", errKVTTL)
	}
	if _, errKVIncrBy := store.KVIncrBy(canceledCtx, "cpa:test:k1", 1); !errors.Is(errKVIncrBy, context.Canceled) {
		t.Fatalf("KVIncrBy(canceledCtx) error = %v, want context.Canceled", errKVIncrBy)
	}
	if _, _, errKVMGet := store.KVMGet(canceledCtx, "cpa:test:k1"); !errors.Is(errKVMGet, context.Canceled) {
		t.Fatalf("KVMGet(canceledCtx) error = %v, want context.Canceled", errKVMGet)
	}
	if errKVMSet := store.KVMSet(canceledCtx, map[string][]byte{"cpa:test:k1": []byte("v")}); !errors.Is(errKVMSet, context.Canceled) {
		t.Fatalf("KVMSet(canceledCtx) error = %v, want context.Canceled", errKVMSet)
	}

	// Idempotent Close
	if errClose1 := store.Close(); errClose1 != nil {
		t.Fatalf("first store.Close() error = %v", errClose1)
	}
	if errClose2 := store.Close(); errClose2 != nil {
		t.Fatalf("second store.Close() error = %v", errClose2)
	}
}

func TestBoltStore_TTLLazyExpiryAndWriteTimeOverwrite(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	var clockMu sync.RWMutex
	currentNow := func() time.Time {
		clockMu.RLock()
		defer clockMu.RUnlock()
		return now
	}
	advanceClock := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	dbPath := filepath.Join(t.TempDir(), "ttl.db")
	store, errOpen := OpenBoltStore(dbPath, WithNowFunc(currentNow), WithSweepInterval(0))
	if errOpen != nil {
		t.Fatalf("OpenBoltStore() error = %v", errOpen)
	}
	t.Cleanup(func() {
		_ = store.Close()
	})

	ctx := context.Background()

	rawExists := func(key string) bool {
		var exists bool
		_ = store.db.View(func(tx *bbolt.Tx) error {
			b := tx.Bucket(boltKVBucket)
			if b != nil && b.Get([]byte(key)) != nil {
				exists = true
			}
			return nil
		})
		return exists
	}

	// 1. EX and PX expiry on KVGet & KVTTL
	if _, errKVSet := store.KVSet(ctx, "ex-key", []byte("ex-val"), KVSetOptions{EX: 10 * time.Second}); errKVSet != nil {
		t.Fatalf("KVSet(ex-key) error = %v", errKVSet)
	}
	if _, errKVSet := store.KVSet(ctx, "px-key", []byte("px-val"), KVSetOptions{PX: 1500 * time.Millisecond}); errKVSet != nil {
		t.Fatalf("KVSet(px-key) error = %v", errKVSet)
	}
	if _, errKVSet := store.KVSet(ctx, "persist-key", []byte("p-val"), KVSetOptions{}); errKVSet != nil {
		t.Fatalf("KVSet(persist-key) error = %v", errKVSet)
	}

	ttlPersist, okPersist, errTTLPersist := store.KVTTL(ctx, "persist-key")
	if errTTLPersist != nil || !okPersist || ttlPersist != 0 {
		t.Fatalf("KVTTL(persist-key) = %v, %v, %v; want 0, true, nil", ttlPersist, okPersist, errTTLPersist)
	}

	advanceClock(1 * time.Second)
	ttlPX, okPX, errTTLPX := store.KVTTL(ctx, "px-key")
	if errTTLPX != nil || !okPX || ttlPX != 500*time.Millisecond {
		t.Fatalf("KVTTL(px-key) after 1s = %v, %v, %v; want 500ms, true, nil", ttlPX, okPX, errTTLPX)
	}

	advanceClock(500 * time.Millisecond)
	if val, found, errKVGet := store.KVGet(ctx, "px-key"); errKVGet != nil || found || val != nil {
		t.Fatalf("KVGet(px-key) at expiry = %v, %v, %v; want nil, false, nil", val, found, errKVGet)
	}
	if ttl, found, errKVTTL := store.KVTTL(ctx, "px-key"); errKVTTL != nil || found || ttl != 0 {
		t.Fatalf("KVTTL(px-key) at expiry = %v, %v, %v; want 0, false, nil", ttl, found, errKVTTL)
	}

	advanceClock(9 * time.Second) // total 10.5s
	if val, found, errKVGet := store.KVGet(ctx, "ex-key"); errKVGet != nil || found || val != nil {
		t.Fatalf("KVGet(ex-key) after expiry = %v, %v, %v; want nil, false, nil", val, found, errKVGet)
	}
	if ttl, found, errKVTTL := store.KVTTL(ctx, "ex-key"); errKVTTL != nil || found || ttl != 0 {
		t.Fatalf("KVTTL(ex-key) after expiry = %v, %v, %v; want 0, false, nil", ttl, found, errKVTTL)
	}

	// 2. Expired key physically exists -> KVSet(..., NX: true) returns true and writes new value
	if !rawExists("ex-key") {
		t.Fatal("expected expired ex-key to still physically exist before write")
	}
	nxWritten, errNX := store.KVSet(ctx, "ex-key", []byte("nx-new"), KVSetOptions{NX: true, EX: 5 * time.Second})
	if errNX != nil || !nxWritten {
		t.Fatalf("KVSet(expired, NX: true) = %v, %v; want true, nil", nxWritten, errNX)
	}
	if got, found, errKVGet := store.KVGet(ctx, "ex-key"); errKVGet != nil || !found || string(got) != "nx-new" {
		t.Fatalf("KVGet(ex-key) after NX = %q, %v, %v; want nx-new, true, nil", got, found, errKVGet)
	}

	// 3. Expired key physically exists -> KVSet(..., XX: true) returns false and deletes physical record
	if !rawExists("px-key") {
		t.Fatal("expected expired px-key to still physically exist before XX write")
	}
	xxWritten, errXX := store.KVSet(ctx, "px-key", []byte("xx-new"), KVSetOptions{XX: true})
	if errXX != nil || xxWritten {
		t.Fatalf("KVSet(expired, XX: true) = %v, %v; want false, nil", xxWritten, errXX)
	}
	if rawExists("px-key") {
		t.Fatal("expected KVSet(expired, XX: true) to delete physical expired record")
	}

	// 4. Expired key physically exists -> KVCompareAndSwap(..., expectedExists: false) returns true
	advanceClock(6 * time.Second) // ex-key (5s TTL) is now expired
	if !rawExists("ex-key") {
		t.Fatal("expected ex-key to physically exist before CAS")
	}
	casSwapped, errCAS := store.KVCompareAndSwap(ctx, "ex-key", nil, false, []byte("cas-val"), 4*time.Second)
	if errCAS != nil || !casSwapped {
		t.Fatalf("KVCompareAndSwap(expired, expectedExists=false) = %v, %v; want true, nil", casSwapped, errCAS)
	}
	if got, found, errKVGet := store.KVGet(ctx, "ex-key"); errKVGet != nil || !found || string(got) != "cas-val" {
		t.Fatalf("KVGet(ex-key) after CAS = %q, %v, %v; want cas-val, true, nil", got, found, errKVGet)
	}

	// 5. Expired key physically exists -> KVIncrBy starts from 0 and sets expiresAt == 0
	if _, errKVSet := store.KVSet(ctx, "incr-ttl", []byte("100"), KVSetOptions{EX: 3 * time.Second}); errKVSet != nil {
		t.Fatalf("KVSet(incr-ttl) error = %v", errKVSet)
	}
	advanceClock(4 * time.Second) // incr-ttl is now expired
	nextVal, errIncr := store.KVIncrBy(ctx, "incr-ttl", 7)
	if errIncr != nil || nextVal != 7 {
		t.Fatalf("KVIncrBy(expired, 7) = %d, %v; want 7, nil", nextVal, errIncr)
	}
	ttlIncr, foundIncr, errTTLIncr := store.KVTTL(ctx, "incr-ttl")
	if errTTLIncr != nil || !foundIncr || ttlIncr != 0 {
		t.Fatalf("KVTTL(incr-ttl) after expired KVIncrBy = %v, %v, %v; want 0 (no expiry), true, nil", ttlIncr, foundIncr, errTTLIncr)
	}

	// 6. KVExpire semantics:
	// - unexpired key -> returns true and extends TTL
	// - expired/non-existent key -> returns false (and deletes physical expired record)
	// - ttl <= 0 -> immediately deletes key and returns true
	if _, errKVSet := store.KVSet(ctx, "exp-target", []byte("v"), KVSetOptions{EX: 5 * time.Second}); errKVSet != nil {
		t.Fatalf("KVSet(exp-target) error = %v", errKVSet)
	}
	if ok, errKVExpire := store.KVExpire(ctx, "exp-target", 20*time.Second); errKVExpire != nil || !ok {
		t.Fatalf("KVExpire(unexpired, 20s) = %v, %v; want true, nil", ok, errKVExpire)
	}
	if ttl, found, errKVTTL := store.KVTTL(ctx, "exp-target"); errKVTTL != nil || !found || ttl != 20*time.Second {
		t.Fatalf("KVTTL(exp-target) = %v, %v, %v; want 20s, true, nil", ttl, found, errKVTTL)
	}

	if _, errKVSet := store.KVSet(ctx, "exp-stale", []byte("v"), KVSetOptions{EX: 2 * time.Second}); errKVSet != nil {
		t.Fatalf("KVSet(exp-stale) error = %v", errKVSet)
	}
	advanceClock(3 * time.Second)
	if ok, errKVExpire := store.KVExpire(ctx, "exp-stale", 10*time.Second); errKVExpire != nil || ok {
		t.Fatalf("KVExpire(expired) = %v, %v; want false, nil", ok, errKVExpire)
	}
	if rawExists("exp-stale") {
		t.Fatal("expected KVExpire(expired) to delete physical expired record")
	}
	if ok, errKVExpire := store.KVExpire(ctx, "non-existent", 10*time.Second); errKVExpire != nil || ok {
		t.Fatalf("KVExpire(non-existent) = %v, %v; want false, nil", ok, errKVExpire)
	}

	if ok, errKVExpire := store.KVExpire(ctx, "exp-target", 0); errKVExpire != nil || !ok {
		t.Fatalf("KVExpire(ttl=0) = %v, %v; want true, nil", ok, errKVExpire)
	}
	if _, found, errKVGet := store.KVGet(ctx, "exp-target"); errKVGet != nil || found {
		t.Fatalf("KVGet(exp-target) after KVExpire(0) = %v, %v; want false, nil", found, errKVGet)
	}
	if rawExists("exp-target") {
		t.Fatal("expected KVExpire(ttl<=0) to delete physical record")
	}
}

func TestBoltStore_BackgroundSweeperPreservesConcurrentlyRefreshedKeys(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	var clockMu sync.RWMutex
	currentNow := func() time.Time {
		clockMu.RLock()
		defer clockMu.RUnlock()
		return now
	}
	advanceClock := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	dbPath := filepath.Join(t.TempDir(), "sweeper.db")
	store, errOpen := OpenBoltStore(
		dbPath,
		WithNowFunc(currentNow),
		WithSweepBatchSize(2),
		WithSweepInterval(0),
	)
	if errOpen != nil {
		t.Fatalf("OpenBoltStore() error = %v", errOpen)
	}
	t.Cleanup(func() {
		_ = store.Close()
	})

	ctx := context.Background()

	// Write 4 short-TTL keys and 2 long/persistent keys
	for _, k := range []string{"k1", "k2", "k3", "k4"} {
		if _, errKVSet := store.KVSet(ctx, k, []byte("val-"+k), KVSetOptions{EX: 5 * time.Second}); errKVSet != nil {
			t.Fatalf("KVSet(%s) error = %v", k, errKVSet)
		}
	}
	if _, errKVSet := store.KVSet(ctx, "k5-valid", []byte("val-k5"), KVSetOptions{EX: 60 * time.Second}); errKVSet != nil {
		t.Fatalf("KVSet(k5-valid) error = %v", errKVSet)
	}
	if _, errKVSet := store.KVSet(ctx, "k6-persist", []byte("val-k6"), KVSetOptions{}); errKVSet != nil {
		t.Fatalf("KVSet(k6-persist) error = %v", errKVSet)
	}

	// Advance clock by 10s so k1..k4 are expired, while k5-valid and k6-persist remain valid
	advanceClock(10 * time.Second)

	// Simulate concurrent refresh of k2 between scan (db.View) and delete (db.Update)
	var refreshedOnce sync.Once
	var batchesScanned int
	store.beforeSweepDelete = func(batch [][]byte) {
		batchesScanned++
		for _, keyBytes := range batch {
			if bytes.Equal(keyBytes, []byte("k2")) {
				refreshedOnce.Do(func() {
					_, _ = store.KVSet(ctx, "k2", []byte("val-k2-refreshed"), KVSetOptions{EX: 30 * time.Second})
				})
			}
		}
	}

	if errSweep := store.sweepExpired(); errSweep != nil {
		t.Fatalf("sweepExpired() error = %v", errSweep)
	}
	if batchesScanned < 2 {
		t.Fatalf("batchesScanned = %d, want >= 2 (multi-batch sweep with batchSize=2)", batchesScanned)
	}

	// Verify k1, k3, k4 are physically deleted from bbolt bucket
	errCheck := store.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(boltKVBucket)
		for _, deletedKey := range []string{"k1", "k3", "k4"} {
			if b.Get([]byte(deletedKey)) != nil {
				t.Errorf("expected expired key %q to be physically deleted by sweeper", deletedKey)
			}
		}
		for _, keptKey := range []string{"k2", "k5-valid", "k6-persist"} {
			if b.Get([]byte(keptKey)) == nil {
				t.Errorf("expected key %q to be preserved in bucket", keptKey)
			}
		}
		return nil
	})
	if errCheck != nil {
		t.Fatalf("db.View check error = %v", errCheck)
	}

	// Verify k2 has the refreshed value
	gotK2, foundK2, errK2 := store.KVGet(ctx, "k2")
	if errK2 != nil || !foundK2 || string(gotK2) != "val-k2-refreshed" {
		t.Fatalf("KVGet(k2) = %q, %v, %v; want val-k2-refreshed, true, nil", gotK2, foundK2, errK2)
	}
}

func TestBoltStore_InTransactionTimeSamplingAndTTLOverflowGuard(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	var clockMu sync.RWMutex
	var holdingWriteLock atomic.Bool
	var sampledWhileWriteLockHeld atomic.Bool

	currentNow := func() time.Time {
		if holdingWriteLock.Load() {
			sampledWhileWriteLockHeld.Store(true)
		}
		clockMu.RLock()
		defer clockMu.RUnlock()
		return now
	}
	advanceClock := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	dbPath := filepath.Join(t.TempDir(), "tx-time-and-overflow.db")
	store, errOpen := OpenBoltStore(dbPath, WithNowFunc(currentNow), WithSweepInterval(0))
	if errOpen != nil {
		t.Fatalf("OpenBoltStore() error = %v", errOpen)
	}
	t.Cleanup(func() {
		_ = store.Close()
	})

	ctx := context.Background()

	// 1. Write a key with 5s TTL at t0.
	if _, errKVSet := store.KVSet(ctx, "contended-key", []byte("old-val"), KVSetOptions{EX: 5 * time.Second}); errKVSet != nil {
		t.Fatalf("KVSet(contended-key) error = %v", errKVSet)
	}

	// 2. Hold db.Update lock in tx1 and invoke KVSet with a new value (bypassing the same-value fast path).
	// When s.update invokes store.runUpdate(txFn), all code outside the transaction callback txFn has
	// already completed while tx1 holds the lock at +0s, and txFn (which samples s.now()) has not started yet.
	txLocked := make(chan struct{})
	releaseTx := make(chan struct{})
	holderDone := make(chan error, 1)
	go func() {
		holderDone <- store.db.Update(func(tx *bbolt.Tx) error {
			holdingWriteLock.Store(true)
			close(txLocked)
			<-releaseTx
			holdingWriteLock.Store(false)
			return nil
		})
	}()

	<-txLocked
	origRunUpdate := store.runUpdate
	store.runUpdate = func(txFn func(*bbolt.Tx) error) error {
		// At this exact point, KVSet has already invoked s.update -> runUpdate(txFn),
		// so any pre-transaction code has ALREADY executed while tx1 holds the lock and clock is +0s.
		// Now advance the clock by 6s and release tx1 before entering bbolt's db.Update(txFn).
		advanceClock(6 * time.Second)
		close(releaseTx)
		return origRunUpdate(txFn)
	}
	contenderWritten, contenderErr := store.KVSet(ctx, "contended-key", []byte("fresh"), KVSetOptions{EX: 10 * time.Second})
	store.runUpdate = origRunUpdate

	if errHolder := <-holderDone; errHolder != nil {
		t.Fatalf("holder db.Update error = %v", errHolder)
	}
	if sampledWhileWriteLockHeld.Load() {
		t.Fatal("nowFunc was sampled outside db.Update while another write transaction held the lock")
	}
	if contenderErr != nil || !contenderWritten {
		t.Fatalf("contender KVSet = %v, %v; want true, nil (sampled post-lock time)", contenderWritten, contenderErr)
	}
	if gotFresh, foundFresh, errGetFresh := store.KVGet(ctx, "contended-key"); errGetFresh != nil || !foundFresh || string(gotFresh) != "fresh" {
		t.Fatalf("KVGet(contended-key) = %q, %v, %v; want fresh, true, nil", gotFresh, foundFresh, errGetFresh)
	}
	if ttlAfter, foundAfter, errTTLAfter := store.KVTTL(ctx, "contended-key"); errTTLAfter != nil || !foundAfter || ttlAfter != 10*time.Second {
		t.Fatalf("KVTTL(contended-key) = %v, %v, %v; want 10s, true, nil", ttlAfter, foundAfter, errTTLAfter)
	}

	// 2b. Verify time.Unix(0, 0) (UnixNano == 0) is accepted when computing positive expiresAt.
	clockMu.Lock()
	savedNow := now
	now = time.Unix(0, 0).UTC()
	clockMu.Unlock()
	if writtenEpoch, errEpoch := store.KVSet(ctx, "epoch-key", []byte("epoch-val"), KVSetOptions{EX: 5 * time.Second}); errEpoch != nil || !writtenEpoch {
		t.Fatalf("KVSet(at Unix(0,0)) = %v, %v; want true, nil", writtenEpoch, errEpoch)
	}
	if ttlEpoch, foundEpoch, errTTLEpoch := store.KVTTL(ctx, "epoch-key"); errTTLEpoch != nil || !foundEpoch || ttlEpoch != 5*time.Second {
		t.Fatalf("KVTTL(epoch-key at Unix(0,0)) = %v, %v, %v; want 5s, true, nil", ttlEpoch, foundEpoch, errTTLEpoch)
	}
	clockMu.Lock()
	now = savedNow
	clockMu.Unlock()

	// 3. TTL arithmetic overflow guard: huge TTLs must return an error and never become permanent (expiresAt <= 0).
	if _, errOverflowEX := store.KVSet(ctx, "overflow-ex", []byte("v"), KVSetOptions{EX: time.Duration(math.MaxInt64)}); errOverflowEX == nil {
		t.Fatal("KVSet(EX=MaxInt64) error = nil, want overflow error")
	}
	maxWholeSecondsTTL := time.Duration((math.MaxInt64 / int64(time.Second)) * int64(time.Second))
	if _, errOverflowAddEX := store.KVSet(ctx, "overflow-add-ex", []byte("v"), KVSetOptions{EX: maxWholeSecondsTTL}); errOverflowAddEX == nil {
		t.Fatal("KVSet(now+EX > MaxInt64) error = nil, want overflow error")
	}
	if _, errOverflowPX := store.KVSet(ctx, "overflow-px", []byte("v"), KVSetOptions{PX: time.Duration(math.MaxInt64)}); errOverflowPX == nil {
		t.Fatal("KVSet(PX=MaxInt64) error = nil, want overflow error")
	}
	if _, errOverflowCAS := store.KVCompareAndSwap(ctx, "overflow-cas", nil, false, []byte("v"), time.Duration(math.MaxInt64)); errOverflowCAS == nil {
		t.Fatal("KVCompareAndSwap(ttl=MaxInt64) error = nil, want overflow error")
	}
	if _, errOverflowAddCAS := store.KVCompareAndSwap(ctx, "overflow-add-cas", nil, false, []byte("v"), maxWholeSecondsTTL); errOverflowAddCAS == nil {
		t.Fatal("KVCompareAndSwap(now+ttl > MaxInt64) error = nil, want overflow error")
	}
	if _, errKVSet := store.KVSet(ctx, "overflow-exp", []byte("v"), KVSetOptions{EX: 10 * time.Second}); errKVSet != nil {
		t.Fatalf("KVSet(overflow-exp) error = %v", errKVSet)
	}
	if _, errOverflowExpire := store.KVExpire(ctx, "overflow-exp", time.Duration(math.MaxInt64)); errOverflowExpire == nil {
		t.Fatal("KVExpire(ttl=MaxInt64) error = nil, want overflow error")
	}
}

func TestBoltStore_DefaultPeriodicAndExplicitSyncBehavior(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	var clockMu sync.RWMutex
	currentNow := func() time.Time {
		clockMu.RLock()
		defer clockMu.RUnlock()
		return now
	}

	// Default OpenBoltStore uses periodic sync (5s) and 0.5 TTL refresh threshold.
	defaultPath := filepath.Join(t.TempDir(), "default-periodic.db")
	defaultStore, errDefault := OpenBoltStore(defaultPath, WithNowFunc(currentNow), WithSweepInterval(0))
	if errDefault != nil {
		t.Fatalf("OpenBoltStore(default) error = %v", errDefault)
	}
	t.Cleanup(func() {
		_ = defaultStore.Close()
	})
	if defaultStore.SyncMode() != config.KVStoreSyncModePeriodic {
		t.Fatalf("default SyncMode() = %q, want %q", defaultStore.SyncMode(), config.KVStoreSyncModePeriodic)
	}
	if defaultStore.SyncInterval() != config.DefaultKVStoreSyncInterval {
		t.Fatalf("default SyncInterval() = %v, want %v", defaultStore.SyncInterval(), config.DefaultKVStoreSyncInterval)
	}
	if defaultStore.TTLRefreshThreshold() != config.DefaultKVStoreTTLRefreshThreshold {
		t.Fatalf("default TTLRefreshThreshold() = %v, want %v", defaultStore.TTLRefreshThreshold(), config.DefaultKVStoreTTLRefreshThreshold)
	}
	if !defaultStore.db.NoSync || !defaultStore.db.NoFreelistSync {
		t.Fatalf("default bbolt options = NoSync:%v NoFreelistSync:%v, want both true", defaultStore.db.NoSync, defaultStore.db.NoFreelistSync)
	}

	// Explicit sync mode + threshold 0 opts back into strict per-write fsync and unthrottled TTL refreshes.
	dbPath := filepath.Join(t.TempDir(), "explicit-sync.db")
	store, errOpen := OpenBoltStore(
		dbPath,
		WithNowFunc(currentNow),
		WithSweepInterval(0),
		WithSyncMode(config.KVStoreSyncModeSync),
		WithTTLRefreshThreshold(0),
	)
	if errOpen != nil {
		t.Fatalf("OpenBoltStore(sync) error = %v", errOpen)
	}
	t.Cleanup(func() {
		_ = store.Close()
	})

	if store.SyncMode() != config.KVStoreSyncModeSync {
		t.Fatalf("SyncMode() = %q, want %q", store.SyncMode(), config.KVStoreSyncModeSync)
	}
	if store.SyncInterval() != 0 {
		t.Fatalf("SyncInterval() = %v, want 0 in sync mode", store.SyncInterval())
	}
	if store.TTLRefreshThreshold() != 0 {
		t.Fatalf("TTLRefreshThreshold() = %v, want 0", store.TTLRefreshThreshold())
	}
	if store.db.NoSync || store.db.NoFreelistSync {
		t.Fatalf("explicit sync bbolt options = NoSync:%v NoFreelistSync:%v, want both false", store.db.NoSync, store.db.NoFreelistSync)
	}

	ctx := context.Background()
	if _, errSet := store.KVSet(ctx, "sig", []byte("owner"), KVSetOptions{EX: 100 * time.Second}); errSet != nil {
		t.Fatalf("KVSet() error = %v", errSet)
	}
	clockMu.Lock()
	now = now.Add(10 * time.Second)
	clockMu.Unlock()

	// With explicit threshold 0, KVExpire, same-value KVSet, and same-value CAS always refresh TTL.
	if ok, errExp := store.KVExpire(ctx, "sig", 100*time.Second); errExp != nil || !ok {
		t.Fatalf("KVExpire() = %v, %v; want true, nil", ok, errExp)
	}
	if ttl, found, errTTL := store.KVTTL(ctx, "sig"); errTTL != nil || !found || ttl != 100*time.Second {
		t.Fatalf("KVTTL() after KVExpire = %v, %v, %v; want 100s, true, nil", ttl, found, errTTL)
	}

	clockMu.Lock()
	now = now.Add(10 * time.Second)
	clockMu.Unlock()
	if written, errSetSame := store.KVSet(ctx, "sig", []byte("owner"), KVSetOptions{EX: 100 * time.Second}); errSetSame != nil || !written {
		t.Fatalf("KVSet(same) = %v, %v; want true, nil", written, errSetSame)
	}
	if ttl, found, errTTL := store.KVTTL(ctx, "sig"); errTTL != nil || !found || ttl != 100*time.Second {
		t.Fatalf("KVTTL() after same-value KVSet = %v, %v, %v; want 100s, true, nil", ttl, found, errTTL)
	}

	clockMu.Lock()
	now = now.Add(10 * time.Second)
	clockMu.Unlock()
	if swapped, errCAS := store.KVCompareAndSwap(ctx, "sig", []byte("owner"), true, []byte("owner"), 100*time.Second); errCAS != nil || !swapped {
		t.Fatalf("KVCompareAndSwap() = %v, %v; want true, nil", swapped, errCAS)
	}
	if ttl, found, errTTL := store.KVTTL(ctx, "sig"); errTTL != nil || !found || ttl != 100*time.Second {
		t.Fatalf("KVTTL() after CAS = %v, %v, %v; want 100s, true, nil", ttl, found, errTTL)
	}
}

func TestBoltStore_PeriodicSyncModeAndCloseFlush(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "periodic.db")
	tickCh := make(chan time.Time)
	syncedCh := make(chan int32, 8)
	var syncCalls atomic.Int32
	var failNextSync atomic.Bool

	var store *BoltStore
	var errOpen error
	store, errOpen = OpenBoltStore(
		dbPath,
		WithSweepInterval(0),
		WithSyncMode(config.KVStoreSyncModePeriodic),
		WithSyncInterval(5*time.Second),
		func(s *BoltStore) {
			s.syncTickCh = tickCh
			s.runSync = func() error {
				callNum := syncCalls.Add(1)
				if failNextSync.Swap(false) {
					syncedCh <- -callNum
					return errors.New("injected sync error")
				}
				errReal := s.db.Sync()
				syncedCh <- callNum
				return errReal
			}
		},
	)
	if errOpen != nil {
		t.Fatalf("OpenBoltStore(periodic) error = %v", errOpen)
	}

	if store.SyncMode() != config.KVStoreSyncModePeriodic || store.SyncInterval() != 5*time.Second {
		t.Fatalf("periodic metadata = mode:%q interval:%v, want periodic/5s", store.SyncMode(), store.SyncInterval())
	}
	if !store.db.NoSync || !store.db.NoFreelistSync {
		t.Fatalf("periodic bbolt options = NoSync:%v NoFreelistSync:%v, want both true", store.db.NoSync, store.db.NoFreelistSync)
	}
	// Bucket initialization performs one initial sync.
	if got := syncCalls.Load(); got != 1 {
		t.Fatalf("initial syncCalls = %d, want 1", got)
	}
	<-syncedCh

	ctx := context.Background()
	// Idle tick and no-op conditional writes must not trigger db.Sync or mark dirty.
	if _, errSet := store.KVSet(ctx, "missing-xx", []byte("v"), KVSetOptions{XX: true}); errSet != nil {
		t.Fatalf("KVSet(XX missing) error = %v", errSet)
	}
	if _, errCAS := store.KVCompareAndSwap(ctx, "missing-cas", []byte("x"), true, []byte("y"), time.Minute); errCAS != nil {
		t.Fatalf("KVCompareAndSwap(missing) error = %v", errCAS)
	}
	if _, errDel := store.KVDel(ctx, "missing-del"); errDel != nil {
		t.Fatalf("KVDel(missing) error = %v", errDel)
	}
	if _, errExp := store.KVExpire(ctx, "missing-exp", time.Minute); errExp != nil {
		t.Fatalf("KVExpire(missing) error = %v", errExp)
	}
	if store.dirty.Load() {
		t.Fatal("dirty = true after no-op writes, want false")
	}
	// Synchronously invoke syncIfDirty while clean to avoid racing with background tick scheduling.
	if errIdleSync := store.syncIfDirty(); errIdleSync != nil {
		t.Fatalf("syncIfDirty() while clean error = %v", errIdleSync)
	}
	if got := syncCalls.Load(); got != 1 {
		t.Fatalf("syncCalls after idle syncIfDirty = %d, want 1", got)
	}

	// Real write marks dirty and triggers sync on the next tick.
	if written, errSet := store.KVSet(ctx, "k1", []byte("v1"), KVSetOptions{EX: time.Hour}); errSet != nil || !written {
		t.Fatalf("KVSet(k1) = %v, %v; want true, nil", written, errSet)
	}
	// Duplicate NX on existing unexpired key is a no-op; verify after syncing k1 that it stays clean.
	failNextSync.Store(true)
	tickCh <- time.Now()
	if gotEvent := <-syncedCh; gotEvent >= 0 {
		t.Fatalf("expected failed sync event, got %d", gotEvent)
	}
	// Failed sync must keep dirty=true and retry on the next tick.
	tickCh <- time.Now()
	if gotEvent := <-syncedCh; gotEvent != 3 {
		t.Fatalf("retry sync event = %d, want 3", gotEvent)
	}
	if store.dirty.Load() {
		t.Fatal("dirty = true after successful periodic sync, want false")
	}
	if writtenDup, errDup := store.KVSetNX(ctx, "k1", []byte("v2"), time.Hour); errDup != nil || writtenDup {
		t.Fatalf("KVSetNX(duplicate) = %v, %v; want false, nil", writtenDup, errDup)
	}
	if store.dirty.Load() {
		t.Fatal("dirty = true after no-op duplicate KVSetNX, want false")
	}

	// Write another key and Close without ticking: Close must explicitly flush via db.Sync.
	if written, errSet := store.KVSet(ctx, "k2", []byte("v2"), KVSetOptions{}); errSet != nil || !written {
		t.Fatalf("KVSet(k2) = %v, %v; want true, nil", written, errSet)
	}
	if errClose := store.Close(); errClose != nil {
		t.Fatalf("store.Close() error = %v", errClose)
	}
	if got := syncCalls.Load(); got != 4 {
		t.Fatalf("syncCalls after Close = %d, want 4", got)
	}

	// Reopen in strict sync mode (NoFreelistSync=false) and verify all persisted data survives.
	reopened, errReopen := OpenBoltStore(dbPath, WithSweepInterval(0), WithSyncMode(config.KVStoreSyncModeSync))
	if errReopen != nil {
		t.Fatalf("reopen in sync mode error = %v", errReopen)
	}
	t.Cleanup(func() {
		_ = reopened.Close()
	})
	for k, want := range map[string]string{"k1": "v1", "k2": "v2"} {
		got, found, errGet := reopened.KVGet(ctx, k)
		if errGet != nil || !found || string(got) != want {
			t.Fatalf("reopened KVGet(%s) = %q, %v, %v; want %q, true, nil", k, got, found, errGet, want)
		}
	}
}

func TestBoltStore_PeriodicCloseWaitsForInFlightWriteAndBlocksNewWrites(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "periodic-close-inflight.db")
	enteredTx := make(chan struct{})
	releaseTx := make(chan struct{})
	finalSyncStarted := make(chan struct{}, 1)
	var txCommitted atomic.Bool
	var committedBeforeFinalSync atomic.Bool
	var syncCount atomic.Int32

	store, errOpen := OpenBoltStore(
		dbPath,
		WithSweepInterval(0),
		WithSyncMode(config.KVStoreSyncModePeriodic),
		WithSyncInterval(time.Hour),
		func(s *BoltStore) {
			s.runSync = func() error {
				if syncCount.Add(1) > 1 {
					committedBeforeFinalSync.Store(txCommitted.Load())
					select {
					case finalSyncStarted <- struct{}{}:
					default:
					}
				}
				return s.db.Sync()
			}
		},
	)
	if errOpen != nil {
		t.Fatalf("OpenBoltStore(periodic) error = %v", errOpen)
	}

	origRunUpdate := store.runUpdate
	var hookOnce sync.Once
	store.runUpdate = func(fn func(*bbolt.Tx) error) error {
		hookOnce.Do(func() {
			close(enteredTx)
			<-releaseTx
		})
		errUpd := origRunUpdate(fn)
		if errUpd == nil {
			txCommitted.Store(true)
		}
		return errUpd
	}

	ctx := context.Background()
	writeErrCh := make(chan error, 1)
	go func() {
		_, errSet := store.KVSet(ctx, "in-flight", []byte("durable"), KVSetOptions{})
		writeErrCh <- errSet
	}()
	<-enteredTx

	closeErrCh := make(chan error, 1)
	go func() {
		closeErrCh <- store.Close()
	}()
	// Wait until Close() has entered shutdown (stopCh closed).
	<-store.stopCh

	// While the foreground write is paused inside runUpdate, Close() must not run its final sync yet.
	select {
	case <-finalSyncStarted:
		t.Fatal("Close() ran final sync before in-flight foreground write committed")
	default:
	}

	close(releaseTx)
	if errWrite := <-writeErrCh; errWrite != nil {
		t.Fatalf("in-flight KVSet() error = %v", errWrite)
	}
	if errClose := <-closeErrCh; errClose != nil {
		t.Fatalf("Close() error = %v", errClose)
	}
	if !committedBeforeFinalSync.Load() {
		t.Fatal("final sync ran before in-flight foreground write finished committing")
	}

	// New writes after Close() must be rejected before touching bbolt.
	if _, errAfterClose := store.KVSet(ctx, "after-close", []byte("nope"), KVSetOptions{}); !errors.Is(errAfterClose, bbolterrors.ErrDatabaseNotOpen) {
		t.Fatalf("KVSet() after Close() error = %v, want %v", errAfterClose, bbolterrors.ErrDatabaseNotOpen)
	}

	// Reopen and verify the in-flight write survived flush + close.
	reopened, errReopen := OpenBoltStore(dbPath, WithSweepInterval(0))
	if errReopen != nil {
		t.Fatalf("reopen error = %v", errReopen)
	}
	t.Cleanup(func() {
		_ = reopened.Close()
	})
	got, found, errGet := reopened.KVGet(ctx, "in-flight")
	if errGet != nil || !found || string(got) != "durable" {
		t.Fatalf("reopened KVGet(in-flight) = %q, %v, %v; want durable, true, nil", got, found, errGet)
	}
}

func TestBoltStore_BatchSyncModeCoalescesConcurrentWrites(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "batch.db")
	store, errOpen := OpenBoltStore(
		dbPath,
		WithSweepInterval(0),
		WithSyncMode(config.KVStoreSyncModeBatch),
	)
	if errOpen != nil {
		t.Fatalf("OpenBoltStore(batch) error = %v", errOpen)
	}
	t.Cleanup(func() {
		_ = store.Close()
	})

	if store.SyncMode() != config.KVStoreSyncModeBatch || !store.batchWrites {
		t.Fatalf("SyncMode()/batchWrites = %q/%v, want %q/true", store.SyncMode(), store.batchWrites, config.KVStoreSyncModeBatch)
	}
	if store.db.NoSync || store.db.NoFreelistSync {
		t.Fatalf("batch bbolt options = NoSync:%v NoFreelistSync:%v, want both false", store.db.NoSync, store.db.NoFreelistSync)
	}

	ctx := context.Background()
	if _, errSeed := store.KVSet(ctx, "not-an-int", []byte("abc"), KVSetOptions{}); errSeed != nil {
		t.Fatalf("KVSet(seed) error = %v", errSeed)
	}

	// Exercise concurrent writes alongside an erroring write (forcing db.Batch solo retry and sibling re-execution).
	const workers = 16
	start := make(chan struct{})
	errCh := make(chan error, workers+1)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			key := "batch-k-" + strconv.Itoa(idx)
			written, errSet := store.KVSet(ctx, key, []byte("val-"+strconv.Itoa(idx)), KVSetOptions{EX: time.Minute})
			if errSet != nil {
				errCh <- errSet
				return
			}
			if !written {
				errCh <- errors.New("expected written=true for " + key)
			}
		}(i)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		if _, errBad := store.KVIncrBy(ctx, "not-an-int", 1); errBad == nil {
			errCh <- errors.New("expected error for KVIncrBy(not-an-int)")
		}
	}()
	close(start)
	wg.Wait()
	close(errCh)
	for errWorker := range errCh {
		t.Fatalf("concurrent batch worker error: %v", errWorker)
	}
	for i := 0; i < workers; i++ {
		key := "batch-k-" + strconv.Itoa(i)
		want := "val-" + strconv.Itoa(i)
		got, found, errGet := store.KVGet(ctx, key)
		if errGet != nil || !found || string(got) != want {
			t.Fatalf("KVGet(%s) = %q, %v, %v; want %q, true, nil", key, got, found, errGet, want)
		}
	}
}

func TestBoltStore_TTLRefreshThresholdSkipsRedundantWrites(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	var clockMu sync.RWMutex
	currentNow := func() time.Time {
		clockMu.RLock()
		defer clockMu.RUnlock()
		return now
	}
	advanceClock := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	dbPath := filepath.Join(t.TempDir(), "ttl-threshold.db")
	var updateCalls atomic.Int32
	store, errOpen := OpenBoltStore(
		dbPath,
		WithNowFunc(currentNow),
		WithSweepInterval(0),
		WithTTLRefreshThreshold(0.5),
	)
	if errOpen != nil {
		t.Fatalf("OpenBoltStore(threshold=0.5) error = %v", errOpen)
	}
	t.Cleanup(func() {
		_ = store.Close()
	})
	origRunUpdate := store.runUpdate
	store.runUpdate = func(fn func(*bbolt.Tx) error) error {
		updateCalls.Add(1)
		return origRunUpdate(fn)
	}

	if store.TTLRefreshThreshold() != 0.5 {
		t.Fatalf("TTLRefreshThreshold() = %v, want 0.5", store.TTLRefreshThreshold())
	}

	ctx := context.Background()
	// 1. Seed key with 100s TTL.
	if _, errSet := store.KVSet(ctx, "k-expire", []byte("v1"), KVSetOptions{EX: 100 * time.Second}); errSet != nil {
		t.Fatalf("KVSet(k-expire) error = %v", errSet)
	}
	if _, errSet := store.KVSet(ctx, "k-cas", []byte("owner-a"), KVSetOptions{EX: 100 * time.Second}); errSet != nil {
		t.Fatalf("KVSet(k-cas) error = %v", errSet)
	}
	if _, errSet := store.KVSet(ctx, "k-perm", []byte("perm"), KVSetOptions{}); errSet != nil {
		t.Fatalf("KVSet(k-perm) error = %v", errSet)
	}
	updateCalls.Store(0)

	// 2. Advance 40s (remaining 60s >= 50s threshold): both KVExpire and same-value CAS skip write transactions.
	advanceClock(40 * time.Second)
	if ok, errExp := store.KVExpire(ctx, "k-expire", 100*time.Second); errExp != nil || !ok {
		t.Fatalf("KVExpire(60s remaining) = %v, %v; want true, nil", ok, errExp)
	}
	if swapped, errCAS := store.KVCompareAndSwap(ctx, "k-cas", []byte("owner-a"), true, []byte("owner-a"), 100*time.Second); errCAS != nil || !swapped {
		t.Fatalf("KVCompareAndSwap(60s remaining) = %v, %v; want true, nil", swapped, errCAS)
	}
	// Missing key in KVExpire also skips write tx.
	if ok, errExp := store.KVExpire(ctx, "missing-key", 100*time.Second); errExp != nil || ok {
		t.Fatalf("KVExpire(missing) = %v, %v; want false, nil", ok, errExp)
	}
	if got := updateCalls.Load(); got != 0 {
		t.Fatalf("updateCalls while remaining >= 50%% = %d, want 0", got)
	}
	if ttl, found, errTTL := store.KVTTL(ctx, "k-expire"); errTTL != nil || !found || ttl != 60*time.Second {
		t.Fatalf("KVTTL(k-expire) after skipped refresh = %v, %v, %v; want 60s, true, nil", ttl, found, errTTL)
	}

	// 3. Advance 11s more (total 51s elapsed, remaining 49s < 50s threshold): both must refresh back to 100s.
	advanceClock(11 * time.Second)
	if ok, errExp := store.KVExpire(ctx, "k-expire", 100*time.Second); errExp != nil || !ok {
		t.Fatalf("KVExpire(49s remaining) = %v, %v; want true, nil", ok, errExp)
	}
	if swapped, errCAS := store.KVCompareAndSwap(ctx, "k-cas", []byte("owner-a"), true, []byte("owner-a"), 100*time.Second); errCAS != nil || !swapped {
		t.Fatalf("KVCompareAndSwap(49s remaining) = %v, %v; want true, nil", swapped, errCAS)
	}
	if got := updateCalls.Load(); got != 2 {
		t.Fatalf("updateCalls after dropping below 50%% = %d, want 2", got)
	}
	if ttl, found, errTTL := store.KVTTL(ctx, "k-expire"); errTTL != nil || !found || ttl != 100*time.Second {
		t.Fatalf("KVTTL(k-expire) after refresh = %v, %v, %v; want 100s, true, nil", ttl, found, errTTL)
	}
	if ttl, found, errTTL := store.KVTTL(ctx, "k-cas"); errTTL != nil || !found || ttl != 100*time.Second {
		t.Fatalf("KVTTL(k-cas) after refresh = %v, %v, %v; want 100s, true, nil", ttl, found, errTTL)
	}

	// 4. Shortening TTL (remaining 100s > requested 20s) must never be skipped.
	if ok, errExp := store.KVExpire(ctx, "k-expire", 20*time.Second); errExp != nil || !ok {
		t.Fatalf("KVExpire(shorten to 20s) = %v, %v; want true, nil", ok, errExp)
	}
	if ttl, found, errTTL := store.KVTTL(ctx, "k-expire"); errTTL != nil || !found || ttl != 20*time.Second {
		t.Fatalf("KVTTL(k-expire) after shorten = %v, %v, %v; want 20s, true, nil", ttl, found, errTTL)
	}

	// 5. Adding TTL to a permanent key (expiresAt == 0) must never be skipped.
	if ok, errExp := store.KVExpire(ctx, "k-perm", 30*time.Second); errExp != nil || !ok {
		t.Fatalf("KVExpire(permanent -> 30s) = %v, %v; want true, nil", ok, errExp)
	}
	if ttl, found, errTTL := store.KVTTL(ctx, "k-perm"); errTTL != nil || !found || ttl != 30*time.Second {
		t.Fatalf("KVTTL(k-perm) = %v, %v, %v; want 30s, true, nil", ttl, found, errTTL)
	}

	// 6. ttl <= 0 must still delete immediately.
	if ok, errExp := store.KVExpire(ctx, "k-perm", 0); errExp != nil || !ok {
		t.Fatalf("KVExpire(ttl=0) = %v, %v; want true, nil", ok, errExp)
	}
	if _, found, errGet := store.KVGet(ctx, "k-perm"); errGet != nil || found {
		t.Fatalf("KVGet(k-perm) after KVExpire(0) = %v, %v; want false, nil", found, errGet)
	}

	// 7. Expired key must still be physically deleted on KVExpire.
	advanceClock(25 * time.Second) // k-expire (20s) is now expired
	if ok, errExp := store.KVExpire(ctx, "k-expire", 100*time.Second); errExp != nil || ok {
		t.Fatalf("KVExpire(expired) = %v, %v; want false, nil", ok, errExp)
	}
	var rawPresent bool
	_ = store.db.View(func(tx *bbolt.Tx) error {
		rawPresent = tx.Bucket(boltKVBucket).Get([]byte("k-expire")) != nil
		return nil
	})
	if rawPresent {
		t.Fatal("expected KVExpire(expired) with threshold to physically delete expired record")
	}

	// 8. Overflowing TTLs must still return errors even with threshold enabled.
	if _, errOverflow := store.KVExpire(ctx, "k-cas", time.Duration(math.MaxInt64)); errOverflow == nil {
		t.Fatal("KVExpire(MaxInt64) with threshold = nil, want overflow error")
	}
	if _, errOverflowCAS := store.KVCompareAndSwap(ctx, "k-cas", []byte("owner-a"), true, []byte("owner-a"), time.Duration(math.MaxInt64)); errOverflowCAS == nil {
		t.Fatal("KVCompareAndSwap(MaxInt64) with threshold = nil, want overflow error")
	}
}

func currentBoltTxID(t *testing.T, store *BoltStore) int {
	t.Helper()
	var txid int
	if errView := store.db.View(func(tx *bbolt.Tx) error {
		txid = tx.ID()
		return nil
	}); errView != nil {
		t.Fatalf("db.View(tx.ID) error = %v", errView)
	}
	return txid
}

func TestBoltStore_CorruptDBQuarantineAndRecovery(t *testing.T) {
	t.Run("garbage_bytes_and_backup_pruning", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "kv.db")
		unrelatedPath := filepath.Join(dir, "kv.db.keep")
		if errWrite := os.WriteFile(unrelatedPath, []byte("keep-me"), 0o600); errWrite != nil {
			t.Fatalf("write unrelated file error = %v", errWrite)
		}
		symlinkTarget := filepath.Join(dir, "symlink-target.bin")
		if errWrite := os.WriteFile(symlinkTarget, []byte("target"), 0o600); errWrite != nil {
			t.Fatalf("write symlink target error = %v", errWrite)
		}
		corruptSymlink := filepath.Join(dir, "kv.db.corrupt.20200101T000000Z")
		if errLink := os.Symlink(symlinkTarget, corruptSymlink); errLink != nil {
			t.Skipf("symlink creation unavailable: %v", errLink)
		}

		// Corrupt and reopen 4 times with advancing clock; at most 2 newest regular backups survive.
		baseTime := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
		for i := 0; i < 4; i++ {
			ts := baseTime.Add(time.Duration(i) * time.Minute)
			if errCorrupt := os.WriteFile(dbPath, []byte(fmt.Sprintf("not-a-valid-bolt-file-%d", i)), 0o644); errCorrupt != nil {
				t.Fatalf("write corrupt db #%d error = %v", i, errCorrupt)
			}
			store, errOpen := OpenBoltStore(dbPath, WithSweepInterval(0), WithNowFunc(func() time.Time { return ts }))
			if errOpen != nil {
				t.Fatalf("OpenBoltStore(corrupt #%d) error = %v", i, errOpen)
			}
			if ok, errSet := store.KVSet(context.Background(), "recovered", []byte("yes"), KVSetOptions{}); errSet != nil || !ok {
				_ = store.Close()
				t.Fatalf("KVSet after recovery #%d = %v, %v", i, ok, errSet)
			}
			if errClose := store.Close(); errClose != nil {
				t.Fatalf("Close after recovery #%d error = %v", i, errClose)
			}
		}

		matches, errGlob := filepath.Glob(dbPath + ".corrupt.*")
		if errGlob != nil {
			t.Fatalf("Glob error = %v", errGlob)
		}
		var regularBackups []string
		var symlinkSurvived bool
		for _, m := range matches {
			fi, errLstat := os.Lstat(m)
			if errLstat != nil {
				t.Fatalf("Lstat(%s) error = %v", m, errLstat)
			}
			if fi.Mode()&os.ModeSymlink != 0 {
				if m == corruptSymlink {
					symlinkSurvived = true
				}
				continue
			}
			if fi.Mode().IsRegular() {
				regularBackups = append(regularBackups, filepath.Base(m))
				if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
					t.Fatalf("quarantined backup %s perm = %o, want 0600", m, fi.Mode().Perm())
				}
			}
		}
		if len(regularBackups) != maxCorruptBackups {
			t.Fatalf("regular corrupt backups = %v (count %d), want %d", regularBackups, len(regularBackups), maxCorruptBackups)
		}
		if !symlinkSurvived {
			t.Fatalf("corrupt-named symlink %s was unexpectedly removed", corruptSymlink)
		}
		if _, errStat := os.Stat(unrelatedPath); errStat != nil {
			t.Fatalf("unrelated file %s disappeared: %v", unrelatedPath, errStat)
		}
	})

	t.Run("truncated_small_and_midsize", func(t *testing.T) {
		for _, truncSize := range []int64{17, 4096} {
			dir := t.TempDir()
			dbPath := filepath.Join(dir, fmt.Sprintf("trunc-%d.db", truncSize))
			seed, errSeed := OpenBoltStore(dbPath, WithSweepInterval(0), WithSyncMode(config.KVStoreSyncModeSync))
			if errSeed != nil {
				t.Fatalf("seed OpenBoltStore error = %v", errSeed)
			}
			if _, errSet := seed.KVSet(context.Background(), "k", []byte("v"), KVSetOptions{}); errSet != nil {
				_ = seed.Close()
				t.Fatalf("seed KVSet error = %v", errSet)
			}
			if errClose := seed.Close(); errClose != nil {
				t.Fatalf("seed Close error = %v", errClose)
			}
			if errTrunc := os.Truncate(dbPath, truncSize); errTrunc != nil {
				t.Fatalf("os.Truncate(%d) error = %v", truncSize, errTrunc)
			}
			recovered, errOpen := OpenBoltStore(dbPath, WithSweepInterval(0))
			if errOpen != nil {
				t.Fatalf("OpenBoltStore(truncated %d) error = %v", truncSize, errOpen)
			}
			if _, found, errGet := recovered.KVGet(context.Background(), "k"); errGet != nil || found {
				_ = recovered.Close()
				t.Fatalf("expected fresh empty db after truncation %d, got found=%v err=%v", truncSize, found, errGet)
			}
			_ = recovered.Close()
			backups, _ := filepath.Glob(dbPath + ".corrupt.*")
			if len(backups) != 1 {
				t.Fatalf("truncated(%d) backups = %v, want 1", truncSize, backups)
			}
		}
	})

	t.Run("bad_checksum_on_both_meta_pages", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "bad-checksum.db")
		seed, errSeed := OpenBoltStore(dbPath, WithSweepInterval(0), WithSyncMode(config.KVStoreSyncModeSync))
		if errSeed != nil {
			t.Fatalf("seed OpenBoltStore error = %v", errSeed)
		}
		if _, errSet := seed.KVSet(context.Background(), "k", []byte("v"), KVSetOptions{}); errSet != nil {
			_ = seed.Close()
			t.Fatalf("seed KVSet error = %v", errSet)
		}
		if errClose := seed.Close(); errClose != nil {
			t.Fatalf("seed Close error = %v", errClose)
		}

		raw, errRead := os.ReadFile(dbPath)
		if errRead != nil {
			t.Fatalf("ReadFile error = %v", errRead)
		}
		// Page header is 16 bytes; meta struct layout: magic(4) version(4) pageSize(4) flags(4) root(16) freelist(8) pgid(8) txid(8) checksum(8).
		pageSize := int(binary.LittleEndian.Uint32(raw[24:28]))
		if pageSize <= 0 || len(raw) < pageSize*2 {
			t.Fatalf("unexpected bbolt file layout: pageSize=%d len=%d", pageSize, len(raw))
		}
		// Flip checksum bits in both page 0 and page 1 while keeping magic/version valid.
		raw[72] ^= 0xff
		raw[pageSize+72] ^= 0xff
		if errWrite := os.WriteFile(dbPath, raw, 0o600); errWrite != nil {
			t.Fatalf("WriteFile(corrupted checksum) error = %v", errWrite)
		}

		// Confirm raw bbolt.Open reports ErrChecksum before OpenBoltStore recovers it.
		if probeDB, errProbe := bbolt.Open(dbPath, 0o600, &bbolt.Options{Timeout: time.Second}); errProbe == nil {
			_ = probeDB.Close()
			t.Fatal("expected raw bbolt.Open on corrupted checksum file to fail")
		} else if !errors.Is(errProbe, bbolterrors.ErrChecksum) {
			t.Fatalf("raw bbolt.Open error = %v, want ErrChecksum", errProbe)
		}

		recovered, errOpen := OpenBoltStore(dbPath, WithSweepInterval(0))
		if errOpen != nil {
			t.Fatalf("OpenBoltStore(bad checksum) error = %v", errOpen)
		}
		defer func() { _ = recovered.Close() }()
		if ok, errSet := recovered.KVSet(context.Background(), "fresh", []byte("ok"), KVSetOptions{}); errSet != nil || !ok {
			t.Fatalf("KVSet after checksum recovery = %v, %v", ok, errSet)
		}
		backups, _ := filepath.Glob(dbPath + ".corrupt.*")
		if len(backups) != 1 {
			t.Fatalf("checksum recovery backups = %v, want 1", backups)
		}
	})

	t.Run("symlink_refused", func(t *testing.T) {
		dir := t.TempDir()
		targetPath := filepath.Join(dir, "real-corrupt.db")
		linkPath := filepath.Join(dir, "kv-link.db")
		if errWrite := os.WriteFile(targetPath, []byte("corrupt-data"), 0o600); errWrite != nil {
			t.Fatalf("write target error = %v", errWrite)
		}
		if errLink := os.Symlink(targetPath, linkPath); errLink != nil {
			t.Skipf("symlink creation unavailable: %v", errLink)
		}
		if store, errOpen := OpenBoltStore(linkPath, WithSweepInterval(0)); errOpen == nil {
			_ = store.Close()
			t.Fatal("OpenBoltStore(corrupt symlink) succeeded, want error")
		}
		// Symlink and target must both remain untouched and no corrupt backup created.
		if fi, errLstat := os.Lstat(linkPath); errLstat != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("symlink %s was altered: info=%v err=%v", linkPath, fi, errLstat)
		}
		if backups, _ := filepath.Glob(linkPath + ".corrupt.*"); len(backups) != 0 {
			t.Fatalf("unexpected backups created for symlink: %v", backups)
		}
	})

	t.Run("lock_timeout_not_quarantined", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "locked.db")
		holder, errHold := OpenBoltStore(dbPath, WithSweepInterval(0))
		if errHold != nil {
			t.Fatalf("holder OpenBoltStore error = %v", errHold)
		}
		defer func() { _ = holder.Close() }()

		contender, errContend := OpenBoltStore(dbPath, WithSweepInterval(0), func(s *BoltStore) {
			s.openTimeout = 100 * time.Millisecond
		})
		if errContend == nil {
			_ = contender.Close()
			t.Fatal("contender OpenBoltStore succeeded while locked, want ErrTimeout")
		}
		if !errors.Is(errContend, bbolterrors.ErrTimeout) {
			t.Fatalf("contender error = %v, want ErrTimeout", errContend)
		}
		if backups, _ := filepath.Glob(dbPath + ".corrupt.*"); len(backups) != 0 {
			t.Fatalf("lock timeout must NEVER quarantine db; found backups: %v", backups)
		}
	})

	t.Run("permission_denied_not_quarantined", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("POSIX non-root permission test only")
		}
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "noperm.db")
		if errWrite := os.WriteFile(dbPath, []byte("unreadable-not-bolt"), 0o000); errWrite != nil {
			t.Fatalf("write noperm file error = %v", errWrite)
		}
		t.Cleanup(func() { _ = os.Chmod(dbPath, 0o600) })

		store, errOpen := OpenBoltStore(dbPath, WithSweepInterval(0))
		if errOpen == nil {
			_ = store.Close()
			t.Fatal("OpenBoltStore(0000 file) succeeded, want permission error")
		}
		if !errors.Is(errOpen, os.ErrPermission) {
			t.Fatalf("OpenBoltStore(0000 file) error = %v, want os.ErrPermission", errOpen)
		}
		if backups, _ := filepath.Glob(dbPath + ".corrupt.*"); len(backups) != 0 {
			t.Fatalf("permission error must NEVER quarantine db; found backups: %v", backups)
		}
	})
}

func TestBoltStore_KVSetSameValueTTLRefreshThrottling(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	var clockMu sync.RWMutex
	currentNow := func() time.Time {
		clockMu.RLock()
		defer clockMu.RUnlock()
		return now
	}
	advanceClock := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	dbPath := filepath.Join(t.TempDir(), "kvset-throttle.db")
	var updateCalls atomic.Int32
	store, errOpen := OpenBoltStore(
		dbPath,
		WithNowFunc(currentNow),
		WithSweepInterval(0),
		WithSyncMode(config.KVStoreSyncModeSync),
		WithTTLRefreshThreshold(0.5),
	)
	if errOpen != nil {
		t.Fatalf("OpenBoltStore error = %v", errOpen)
	}
	t.Cleanup(func() { _ = store.Close() })
	origRunUpdate := store.runUpdate
	store.runUpdate = func(fn func(*bbolt.Tx) error) error {
		updateCalls.Add(1)
		return origRunUpdate(fn)
	}

	ctx := context.Background()
	if ok, errSet := store.KVSet(ctx, "sig-k", []byte("sig-val"), KVSetOptions{EX: 100 * time.Second}); errSet != nil || !ok {
		t.Fatalf("initial KVSet = %v, %v", ok, errSet)
	}
	if ok, errSet := store.KVSet(ctx, "perm-k", []byte("perm-val"), KVSetOptions{}); errSet != nil || !ok {
		t.Fatalf("initial permanent KVSet = %v, %v", ok, errSet)
	}
	updateCalls.Store(0)
	txBefore := currentBoltTxID(t, store)

	// Remaining 60s >= 50s threshold, byte-identical value -> ZERO db.Update and ZERO txid delta.
	advanceClock(40 * time.Second)
	if ok, errSet := store.KVSet(ctx, "sig-k", []byte("sig-val"), KVSetOptions{EX: 100 * time.Second}); errSet != nil || !ok {
		t.Fatalf("same-value KVSet(60s remaining) = %v, %v; want true, nil", ok, errSet)
	}
	if ok, errSet := store.KVSet(ctx, "sig-k", []byte("sig-val"), KVSetOptions{XX: true, EX: 100 * time.Second}); errSet != nil || !ok {
		t.Fatalf("same-value KVSet(XX, 60s remaining) = %v, %v; want true, nil", ok, errSet)
	}
	if got := updateCalls.Load(); got != 0 {
		t.Fatalf("updateCalls on throttled same-value KVSet = %d, want 0", got)
	}
	if gotTx := currentBoltTxID(t, store); gotTx != txBefore {
		t.Fatalf("txid after throttled same-value KVSet = %d, want %d", gotTx, txBefore)
	}
	if ttl, found, errTTL := store.KVTTL(ctx, "sig-k"); errTTL != nil || !found || ttl != 60*time.Second {
		t.Fatalf("KVTTL(sig-k) = %v, %v, %v; want 60s, true, nil", ttl, found, errTTL)
	}

	// Remaining 49s < 50s threshold -> writes and refreshes TTL back to 100s.
	advanceClock(11 * time.Second)
	if ok, errSet := store.KVSet(ctx, "sig-k", []byte("sig-val"), KVSetOptions{EX: 100 * time.Second}); errSet != nil || !ok {
		t.Fatalf("same-value KVSet(49s remaining) = %v, %v; want true, nil", ok, errSet)
	}
	if got := updateCalls.Load(); got != 1 {
		t.Fatalf("updateCalls after dropping below 50%% = %d, want 1", got)
	}
	if ttl, found, errTTL := store.KVTTL(ctx, "sig-k"); errTTL != nil || !found || ttl != 100*time.Second {
		t.Fatalf("KVTTL(sig-k) after refresh = %v, %v, %v; want 100s, true, nil", ttl, found, errTTL)
	}

	// Different value always writes even when remaining TTL is 100%.
	if ok, errSet := store.KVSet(ctx, "sig-k", []byte("sig-val-2"), KVSetOptions{EX: 100 * time.Second}); errSet != nil || !ok {
		t.Fatalf("changed-value KVSet = %v, %v; want true, nil", ok, errSet)
	}
	if got, found, errGet := store.KVGet(ctx, "sig-k"); errGet != nil || !found || string(got) != "sig-val-2" {
		t.Fatalf("KVGet(sig-k) = %q, %v, %v; want sig-val-2", got, found, errGet)
	}

	// Shortening TTL on same value must write.
	if ok, errSet := store.KVSet(ctx, "sig-k", []byte("sig-val-2"), KVSetOptions{EX: 20 * time.Second}); errSet != nil || !ok {
		t.Fatalf("shorten-TTL KVSet = %v, %v; want true, nil", ok, errSet)
	}
	if ttl, found, errTTL := store.KVTTL(ctx, "sig-k"); errTTL != nil || !found || ttl != 20*time.Second {
		t.Fatalf("KVTTL(sig-k) after shorten = %v, %v, %v; want 20s", ttl, found, errTTL)
	}

	// Adding TTL to permanent key with same value must write.
	if ok, errSet := store.KVSet(ctx, "perm-k", []byte("perm-val"), KVSetOptions{EX: 60 * time.Second}); errSet != nil || !ok {
		t.Fatalf("permanent->TTL KVSet = %v, %v; want true, nil", ok, errSet)
	}
	if ttl, found, errTTL := store.KVTTL(ctx, "perm-k"); errTTL != nil || !found || ttl != 60*time.Second {
		t.Fatalf("KVTTL(perm-k) = %v, %v, %v; want 60s", ttl, found, errTTL)
	}

	// Removing TTL (EX: 0) with same value must write.
	if ok, errSet := store.KVSet(ctx, "perm-k", []byte("perm-val"), KVSetOptions{}); errSet != nil || !ok {
		t.Fatalf("TTL->permanent KVSet = %v, %v; want true, nil", ok, errSet)
	}
	if ttl, found, errTTL := store.KVTTL(ctx, "perm-k"); errTTL != nil || !found || ttl != 0 {
		t.Fatalf("KVTTL(perm-k) after persist = %v, %v, %v; want 0, true, nil", ttl, found, errTTL)
	}

	// TOCTOU protection: if another writer inserts identical key+value between s.view and s.update,
	// s.update rolls back with errNoMutation and leaves txid unchanged.
	var injectedOnce sync.Once
	var txAfterInject int
	store.runUpdate = func(fn func(*bbolt.Tx) error) error {
		injectedOnce.Do(func() {
			if errSeed := store.db.Update(func(tx *bbolt.Tx) error {
				exp, errExp := computeExpiresAtUnixNano(currentNow(), 100*time.Second)
				if errExp != nil {
					return errExp
				}
				return tx.Bucket(boltKVBucket).Put([]byte("toctou-k"), encodeEnvelope([]byte("same"), exp))
			}); errSeed != nil {
				t.Errorf("concurrent seed error = %v", errSeed)
			}
			txAfterInject = currentBoltTxID(t, store)
		})
		return origRunUpdate(fn)
	}
	if ok, errSet := store.KVSet(ctx, "toctou-k", []byte("same"), KVSetOptions{EX: 100 * time.Second}); errSet != nil || !ok {
		t.Fatalf("TOCTOU KVSet = %v, %v; want true, nil", ok, errSet)
	}
	if gotTx := currentBoltTxID(t, store); gotTx != txAfterInject {
		t.Fatalf("TOCTOU same-value KVSet incremented txid from %d to %d, want rollback (no commit)", txAfterInject, gotTx)
	}
}

func TestBoltStore_NoOpOperationsZeroTxIDAcrossAllSyncModes(t *testing.T) {
	modes := []string{
		config.KVStoreSyncModeSync,
		config.KVStoreSyncModeBatch,
		config.KVStoreSyncModePeriodic,
	}
	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			now := time.Unix(1700000000, 0).UTC()
			var clockMu sync.RWMutex
			currentNow := func() time.Time {
				clockMu.RLock()
				defer clockMu.RUnlock()
				return now
			}

			dbPath := filepath.Join(t.TempDir(), "noop-"+mode+".db")
			var updateCalls atomic.Int32
			var syncCalls atomic.Int32
			store, errOpen := OpenBoltStore(
				dbPath,
				WithNowFunc(currentNow),
				WithSweepInterval(0),
				WithSyncMode(mode),
				WithSyncInterval(time.Hour),
				WithTTLRefreshThreshold(0),
				func(s *BoltStore) {
					s.runSync = func() error {
						syncCalls.Add(1)
						return s.db.Sync()
					}
				},
			)
			if errOpen != nil {
				t.Fatalf("OpenBoltStore(%s) error = %v", mode, errOpen)
			}
			t.Cleanup(func() { _ = store.Close() })

			ctx := context.Background()
			if ok, errSet := store.KVSet(ctx, "existing", []byte("v1"), KVSetOptions{EX: 60 * time.Second}); errSet != nil || !ok {
				t.Fatalf("seed KVSet = %v, %v", ok, errSet)
			}
			if mode == config.KVStoreSyncModePeriodic {
				if errFlush := store.syncIfDirty(); errFlush != nil {
					t.Fatalf("syncIfDirty() error = %v", errFlush)
				}
			}

			origRunUpdate := store.runUpdate
			store.runUpdate = func(fn func(*bbolt.Tx) error) error {
				updateCalls.Add(1)
				return origRunUpdate(fn)
			}
			txBefore := currentBoltTxID(t, store)
			syncBefore := syncCalls.Load()

			// 1. KVSet(NX) hit on existing unexpired key
			if ok, err := store.KVSet(ctx, "existing", []byte("v2"), KVSetOptions{NX: true, EX: 60 * time.Second}); err != nil || ok {
				t.Fatalf("KVSet(NX existing) = %v, %v; want false, nil", ok, err)
			}
			// 2. KVSet(XX) miss on missing key
			if ok, err := store.KVSet(ctx, "missing-xx", []byte("v2"), KVSetOptions{XX: true, EX: 60 * time.Second}); err != nil || ok {
				t.Fatalf("KVSet(XX missing) = %v, %v; want false, nil", ok, err)
			}
			// 3. KVCompareAndSwap mismatches (missing when expectedExists=true, existing when expectedExists=false, wrong value)
			if ok, err := store.KVCompareAndSwap(ctx, "missing-cas", []byte("x"), true, []byte("y"), time.Minute); err != nil || ok {
				t.Fatalf("KVCompareAndSwap(missing, expectedExists=true) = %v, %v; want false, nil", ok, err)
			}
			if ok, err := store.KVCompareAndSwap(ctx, "existing", nil, false, []byte("y"), time.Minute); err != nil || ok {
				t.Fatalf("KVCompareAndSwap(existing, expectedExists=false) = %v, %v; want false, nil", ok, err)
			}
			if ok, err := store.KVCompareAndSwap(ctx, "existing", []byte("wrong"), true, []byte("y"), time.Minute); err != nil || ok {
				t.Fatalf("KVCompareAndSwap(wrong value) = %v, %v; want false, nil", ok, err)
			}
			// 4. KVDel missing keys and blank keys
			if n, err := store.KVDel(ctx, "missing-1", "   ", "missing-2"); err != nil || n != 0 {
				t.Fatalf("KVDel(missing) = %d, %v; want 0, nil", n, err)
			}
			// 5. KVExpire missing key
			if ok, err := store.KVExpire(ctx, "missing-exp", time.Minute); err != nil || ok {
				t.Fatalf("KVExpire(missing) = %v, %v; want false, nil", ok, err)
			}

			if gotUpdates := updateCalls.Load(); gotUpdates != 0 {
				t.Fatalf("[%s] updateCalls after no-ops = %d, want 0", mode, gotUpdates)
			}
			if gotTx := currentBoltTxID(t, store); gotTx != txBefore {
				t.Fatalf("[%s] txid after no-ops = %d, want %d", mode, gotTx, txBefore)
			}
			if gotSync := syncCalls.Load(); gotSync != syncBefore {
				t.Fatalf("[%s] syncCalls after no-ops = %d, want %d", mode, gotSync, syncBefore)
			}
			if store.dirty.Load() {
				t.Fatalf("[%s] dirty = true after no-ops, want false", mode)
			}

			// 6. TOCTOU no-op inside s.update (key concurrently deleted between view and update) must also
			// roll back with zero txid increment in sync and periodic modes.
			if mode != config.KVStoreSyncModeBatch {
				store.runUpdate = origRunUpdate
				if _, errSet := store.KVSet(ctx, "race-del", []byte("tmp"), KVSetOptions{EX: 5 * time.Second}); errSet != nil {
					t.Fatalf("seed race-del error = %v", errSet)
				}
				var txAfterConcurrentDel int
				var once sync.Once
				store.runUpdate = func(fn func(*bbolt.Tx) error) error {
					once.Do(func() {
						_ = store.db.Update(func(tx *bbolt.Tx) error {
							return tx.Bucket(boltKVBucket).Delete([]byte("race-del"))
						})
						txAfterConcurrentDel = currentBoltTxID(t, store)
					})
					return origRunUpdate(fn)
				}
				if n, errDel := store.KVDel(ctx, "race-del"); errDel != nil || n != 0 {
					t.Fatalf("[%s] TOCTOU KVDel = %d, %v; want 0, nil", mode, n, errDel)
				}
				if gotTx := currentBoltTxID(t, store); gotTx != txAfterConcurrentDel {
					t.Fatalf("[%s] TOCTOU KVDel incremented txid from %d to %d", mode, txAfterConcurrentDel, gotTx)
				}

				// 7. Empty sweepExpired (key refreshed before sweep delete tx) rolls back with zero txid increment.
				store.runUpdate = origRunUpdate
				if _, errSet := store.KVSet(ctx, "sweep-race", []byte("v"), KVSetOptions{EX: 5 * time.Second}); errSet != nil {
					t.Fatalf("seed sweep-race error = %v", errSet)
				}
				clockMu.Lock()
				now = now.Add(10 * time.Second)
				clockMu.Unlock()
				var txAfterRefresh int
				store.beforeSweepDelete = func(_ [][]byte) {
					_, _ = store.KVSet(ctx, "sweep-race", []byte("refreshed"), KVSetOptions{EX: 60 * time.Second})
					txAfterRefresh = currentBoltTxID(t, store)
				}
				if errSweep := store.sweepExpired(); errSweep != nil {
					t.Fatalf("[%s] sweepExpired() error = %v", mode, errSweep)
				}
				store.beforeSweepDelete = nil
				if gotTx := currentBoltTxID(t, store); gotTx != txAfterRefresh {
					t.Fatalf("[%s] empty sweepExpired incremented txid from %d to %d", mode, txAfterRefresh, gotTx)
				}
			}
		})
	}
}

func TestBoltStore_AntigravityWorkloadWriteAmplificationComparison(t *testing.T) {
	// Simulates 200 multi-signature Antigravity turns over a 168h TTL:
	// - 10 cached thought signatures initially written (KVSet) + ownership leases (KVSetNX)
	// - 200 turns where each turn touches 5 existing signatures (KVExpire + same-value KVSet + same-value CAS lease renewal + duplicate KVSetNX)
	//   plus 1 fresh signature write every 10 turns.
	runWorkload := func(t *testing.T, mode string, threshold float64) (txidDelta int, fsyncs int32) {
		t.Helper()
		now := time.Unix(1700000000, 0).UTC()
		var clockMu sync.RWMutex
		currentNow := func() time.Time {
			clockMu.RLock()
			defer clockMu.RUnlock()
			return now
		}

		dbPath := filepath.Join(t.TempDir(), fmt.Sprintf("workload-%s-%.2f.db", mode, threshold))
		var periodicSyncCalls atomic.Int32
		var syncCommits atomic.Int32
		store, errOpen := OpenBoltStore(
			dbPath,
			WithNowFunc(currentNow),
			WithSweepInterval(0),
			WithSyncMode(mode),
			WithSyncInterval(5*time.Second),
			WithTTLRefreshThreshold(threshold),
			func(s *BoltStore) {
				s.syncTickCh = make(chan time.Time)
				s.runSync = func() error {
					periodicSyncCalls.Add(1)
					return s.db.Sync()
				}
			},
		)
		if errOpen != nil {
			t.Fatalf("OpenBoltStore(%s, %v) error = %v", mode, threshold, errOpen)
		}
		if mode == config.KVStoreSyncModeSync {
			origUpdate := store.runUpdate
			store.runUpdate = func(fn func(*bbolt.Tx) error) error {
				txBefore := currentBoltTxID(t, store)
				errUpd := origUpdate(fn)
				if errUpd == nil && currentBoltTxID(t, store) > txBefore {
					syncCommits.Add(1)
				}
				return errUpd
			}
		}

		ctx := context.Background()
		const sigTTL = 168 * time.Hour
		const seedCount = 10
		for i := 0; i < seedCount; i++ {
			sigKey := fmt.Sprintf("cpa:sig:%d", i)
			leaseKey := fmt.Sprintf("cpa:lease:%d", i)
			if _, err := store.KVSet(ctx, sigKey, []byte("sig-payload-bytes"), KVSetOptions{EX: sigTTL}); err != nil {
				t.Fatalf("seed KVSet error = %v", err)
			}
			if _, err := store.KVSetNX(ctx, leaseKey, []byte("acct-1"), sigTTL); err != nil {
				t.Fatalf("seed KVSetNX error = %v", err)
			}
		}
		if mode == config.KVStoreSyncModePeriodic {
			if err := store.syncIfDirty(); err != nil {
				t.Fatalf("seed syncIfDirty error = %v", err)
			}
		}
		txStart := currentBoltTxID(t, store)
		periodicStart := periodicSyncCalls.Load()
		syncCommits.Store(0)

		const turns = 200
		for turn := 0; turn < turns; turn++ {
			clockMu.Lock()
			now = now.Add(2 * time.Second)
			clockMu.Unlock()
			for s := 0; s < 5; s++ {
				idx := (turn + s) % seedCount
				sigKey := fmt.Sprintf("cpa:sig:%d", idx)
				leaseKey := fmt.Sprintf("cpa:lease:%d", idx)
				if _, err := store.KVExpire(ctx, sigKey, sigTTL); err != nil {
					t.Fatalf("KVExpire error = %v", err)
				}
				if _, err := store.KVSet(ctx, sigKey, []byte("sig-payload-bytes"), KVSetOptions{EX: sigTTL}); err != nil {
					t.Fatalf("KVSet(same) error = %v", err)
				}
				if _, err := store.KVCompareAndSwap(ctx, leaseKey, []byte("acct-1"), true, []byte("acct-1"), sigTTL); err != nil {
					t.Fatalf("KVCompareAndSwap(same) error = %v", err)
				}
				if _, err := store.KVSetNX(ctx, leaseKey, []byte("acct-1"), sigTTL); err != nil {
					t.Fatalf("KVSetNX(dup) error = %v", err)
				}
			}
			if turn%10 == 0 {
				newKey := fmt.Sprintf("cpa:sig:new:%d", turn)
				if _, err := store.KVSet(ctx, newKey, []byte("fresh-sig"), KVSetOptions{EX: sigTTL}); err != nil {
					t.Fatalf("KVSet(new) error = %v", err)
				}
			}
			// Simulate periodic 5s ticker firing every 3 turns (~6s simulated elapsed).
			if mode == config.KVStoreSyncModePeriodic && turn%3 == 2 {
				if err := store.syncIfDirty(); err != nil {
					t.Fatalf("periodic syncIfDirty error = %v", err)
				}
			}
		}

		txDelta := currentBoltTxID(t, store) - txStart
		if errClose := store.Close(); errClose != nil {
			t.Fatalf("Close() error = %v", errClose)
		}
		if mode == config.KVStoreSyncModeSync {
			return txDelta, syncCommits.Load()
		}
		return txDelta, periodicSyncCalls.Load() - periodicStart
	}

	oldTxDelta, oldFsyncs := runWorkload(t, config.KVStoreSyncModeSync, 0)
	newTxDelta, newFsyncs := runWorkload(t, config.KVStoreSyncModePeriodic, config.DefaultKVStoreTTLRefreshThreshold)

	t.Logf("200-turn multi-sig Antigravity workload: OLD(sync, threshold=0) txid_delta=%d fsyncs=%d | NEW(periodic/5s, threshold=0.5) txid_delta=%d fsyncs=%d",
		oldTxDelta, oldFsyncs, newTxDelta, newFsyncs)

	if newTxDelta >= oldTxDelta/50 {
		t.Fatalf("expected >=50x txid reduction: old=%d new=%d", oldTxDelta, newTxDelta)
	}
	if newFsyncs >= oldFsyncs/50 {
		t.Fatalf("expected >=50x fsync reduction: old=%d new=%d", oldFsyncs, newFsyncs)
	}
}
