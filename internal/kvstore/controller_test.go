package kvstore

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func resetControllerForTest(t *testing.T) {
	t.Helper()
	_ = ShutdownLocal()
	RegisterHomeProvider(nil)
	t.Cleanup(func() {
		_ = ShutdownLocal()
		RegisterHomeProvider(nil)
	})
}

func TestControllerDefaultDisabledReturnsNilClient(t *testing.T) {
	resetControllerForTest(t)

	client, kvMode, errClient := CurrentKVClient()
	if errClient != nil {
		t.Fatalf("CurrentKVClient() error = %v, want nil", errClient)
	}
	if kvMode {
		t.Fatalf("CurrentKVClient() kvMode = true, want false")
	}
	if client != nil {
		t.Fatalf("CurrentKVClient() client = %#v, want nil", client)
	}
}

func TestControllerConfigureLocalLifecycleAndReuse(t *testing.T) {
	dir := t.TempDir()
	resetControllerForTest(t)

	dbPath1 := filepath.Join(dir, "kv1.db")
	dbPath2 := filepath.Join(dir, "kv2.db")

	if errCfg := ConfigureLocal(true, dbPath1); errCfg != nil {
		t.Fatalf("ConfigureLocal(true, dbPath1) error = %v", errCfg)
	}

	client1, kvMode1, errClient1 := CurrentKVClient()
	if errClient1 != nil || !kvMode1 || client1 == nil {
		t.Fatalf("CurrentKVClient() = (%v, %v, %v), want (*BoltStore, true, nil)", client1, kvMode1, errClient1)
	}
	bolt1, ok := client1.(*BoltStore)
	if !ok {
		t.Fatalf("CurrentKVClient() type = %T, want *BoltStore", client1)
	}

	// Reconfiguring with the same resolved path must reuse the same *BoltStore instance.
	if errCfgAgain := ConfigureLocal(true, dbPath1); errCfgAgain != nil {
		t.Fatalf("ConfigureLocal(true, dbPath1) second call error = %v", errCfgAgain)
	}
	client1Again, kvMode1Again, errClient1Again := CurrentKVClient()
	if errClient1Again != nil || !kvMode1Again {
		t.Fatalf("CurrentKVClient() after idempotent ConfigureLocal = (%v, %v, %v)", client1Again, kvMode1Again, errClient1Again)
	}
	if client1Again != bolt1 {
		t.Fatalf("ConfigureLocal with identical path did not reuse *BoltStore instance: got %p, want %p", client1Again, bolt1)
	}

	// Switching to a new path must close the old store and open the new one.
	if errCfg2 := ConfigureLocal(true, dbPath2); errCfg2 != nil {
		t.Fatalf("ConfigureLocal(true, dbPath2) error = %v", errCfg2)
	}
	client2, kvMode2, errClient2 := CurrentKVClient()
	if errClient2 != nil || !kvMode2 || client2 == nil {
		t.Fatalf("CurrentKVClient() after path switch = (%v, %v, %v)", client2, kvMode2, errClient2)
	}
	bolt2, ok := client2.(*BoltStore)
	if !ok {
		t.Fatalf("CurrentKVClient() type = %T, want *BoltStore", client2)
	}
	if bolt2 == bolt1 {
		t.Fatalf("ConfigureLocal with new path returned old *BoltStore instance")
	}
	if bolt2.Path() != dbPath2 {
		t.Fatalf("bolt2.Path() = %q, want %q", bolt2.Path(), dbPath2)
	}
	// Old store should be closed; operations on bolt1 must fail.
	if _, _, errOld := bolt1.KVGet(context.Background(), "key"); errOld == nil {
		t.Fatalf("expected old BoltStore to be closed after switching path")
	}

	// Disabling local KV closes the store and resets state to memory mode.
	if errDisable := ConfigureLocal(false, ""); errDisable != nil {
		t.Fatalf("ConfigureLocal(false, \"\") error = %v", errDisable)
	}
	clientDisabled, kvModeDisabled, errDisabled := CurrentKVClient()
	if errDisabled != nil || kvModeDisabled || clientDisabled != nil {
		t.Fatalf("CurrentKVClient() after disable = (%v, %v, %v), want (nil, false, nil)", clientDisabled, kvModeDisabled, errDisabled)
	}
}

func TestControllerConfigureLocalInvalidPathReportsUnavailableError(t *testing.T) {
	resetControllerForTest(t)

	// Passing an existing directory as the database file path causes bbolt.Open to fail.
	invalidPath := t.TempDir()
	errCfg := ConfigureLocal(true, invalidPath)
	if errCfg == nil {
		t.Fatalf("ConfigureLocal(true, directory) error = nil, want error")
	}

	client, kvMode, errClient := CurrentKVClient()
	if !kvMode {
		t.Fatalf("CurrentKVClient() kvMode = false, want true when enabled but open failed")
	}
	if client != nil {
		t.Fatalf("CurrentKVClient() client = %#v, want nil on open failure", client)
	}
	if errClient == nil {
		t.Fatalf("CurrentKVClient() error = nil, want unavailable error")
	}
}

func TestControllerPrioritizesHomeProviderOverLocalBoltStore(t *testing.T) {
	localPath := filepath.Join(t.TempDir(), "local.db")
	resetControllerForTest(t)

	if errCfg := ConfigureLocal(true, localPath); errCfg != nil {
		t.Fatalf("ConfigureLocal(true, localPath) error = %v", errCfg)
	}

	homeStorePath := filepath.Join(t.TempDir(), "home-mock.db")
	homeStore, errOpen := OpenBoltStore(homeStorePath, WithSweepInterval(0))
	if errOpen != nil {
		t.Fatalf("OpenBoltStore(homeStorePath) error = %v", errOpen)
	}
	t.Cleanup(func() {
		_ = homeStore.Close()
	})

	RegisterHomeProvider(func() (KVClient, bool, error) {
		return homeStore, true, nil
	})

	client, kvMode, errClient := CurrentKVClient()
	if errClient != nil || !kvMode {
		t.Fatalf("CurrentKVClient() with active Home provider = (%v, %v, %v), want (homeStore, true, nil)", client, kvMode, errClient)
	}
	if client != homeStore {
		t.Fatalf("CurrentKVClient() returned %p, want Home provider client %p", client, homeStore)
	}

	// When Home provider reports homeMode=true with an error, CurrentKVClient must return that error instead of falling back to local BoltStore.
	expectedErr := errors.New("home kv store unavailable: not connected")
	RegisterHomeProvider(func() (KVClient, bool, error) {
		return nil, true, expectedErr
	})
	clientErr, kvModeErr, errHome := CurrentKVClient()
	if !kvModeErr || clientErr != nil || !errors.Is(errHome, expectedErr) {
		t.Fatalf("CurrentKVClient() with unavailable Home = (%v, %v, %v), want (nil, true, %v)", clientErr, kvModeErr, errHome, expectedErr)
	}

	// When Home provider reports homeMode=false, CurrentKVClient falls back to the enabled local BoltStore.
	RegisterHomeProvider(func() (KVClient, bool, error) {
		return nil, false, nil
	})
	clientLocal, kvModeLocal, errLocal := CurrentKVClient()
	if errLocal != nil || !kvModeLocal || clientLocal == nil {
		t.Fatalf("CurrentKVClient() with inactive Home = (%v, %v, %v), want local BoltStore", clientLocal, kvModeLocal, errLocal)
	}
	if clientLocal == homeStore {
		t.Fatalf("CurrentKVClient() unexpectedly returned homeStore when homeMode=false")
	}
}

func TestControllerHelpersWithLocalBoltStore(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "helpers.db")
	resetControllerForTest(t)

	if errCfg := ConfigureLocal(true, dbPath); errCfg != nil {
		t.Fatalf("ConfigureLocal(true, dbPath) error = %v", errCfg)
	}

	ctx := context.Background()
	type payload struct {
		Name string `json:"name"`
	}

	kvMode, errSet := KVSetJSONRequired(ctx, "cpa:test:json", payload{Name: "alice"}, 10*time.Minute)
	if errSet != nil || !kvMode {
		t.Fatalf("KVSetJSONRequired() = (%v, %v), want (true, nil)", kvMode, errSet)
	}

	var got payload
	kvMode, found, errGet := KVGetJSONRequired(ctx, "cpa:test:json", &got)
	if errGet != nil || !kvMode || !found || got.Name != "alice" {
		t.Fatalf("KVGetJSONRequired() = (%v, %v, %v, %+v), want (true, true, nil, alice)", kvMode, found, errGet, got)
	}

	if !KVSetNXBestEffort(ctx, "cpa:test:nx", []byte("1"), 5*time.Minute) {
		t.Fatalf("first KVSetNXBestEffort() = false, want true")
	}
	if KVSetNXBestEffort(ctx, "cpa:test:nx", []byte("2"), 5*time.Minute) {
		t.Fatalf("second KVSetNXBestEffort() = true, want false")
	}

	if !KVExpireBestEffort(ctx, "cpa:test:json", 20*time.Minute) {
		t.Fatalf("KVExpireBestEffort() = false, want true")
	}
	if !KVDelBestEffort(ctx, "cpa:test:json", "cpa:test:nx") {
		t.Fatalf("KVDelBestEffort() = false, want true")
	}
	var afterDel payload
	if _, foundAfterDel := KVGetJSONBestEffort(ctx, "cpa:test:json", &afterDel); foundAfterDel {
		t.Fatalf("KVGetJSONBestEffort() found deleted key")
	}
}

func TestControllerConfigureLocalReconfiguresOnOptionsChange(t *testing.T) {
	dir := t.TempDir()
	resetControllerForTest(t)

	dbPath := filepath.Join(dir, "kv-opts.db")
	if errCfg := ConfigureLocal(true, dbPath); errCfg != nil {
		t.Fatalf("ConfigureLocal(default) error = %v", errCfg)
	}
	c1, _, err1 := CurrentKVClient()
	if err1 != nil || c1 == nil {
		t.Fatalf("CurrentKVClient(1) = %v, %v", c1, err1)
	}
	b1 := c1.(*BoltStore)
	if b1.SyncMode() != config.KVStoreSyncModePeriodic ||
		b1.SyncInterval() != config.DefaultKVStoreSyncInterval ||
		b1.TTLRefreshThreshold() != config.DefaultKVStoreTTLRefreshThreshold {
		t.Fatalf("b1 config = mode:%q interval:%v threshold:%v", b1.SyncMode(), b1.SyncInterval(), b1.TTLRefreshThreshold())
	}

	// Re-applying identical default periodic options reuses b1.
	if errSame := ConfigureLocal(true, dbPath, WithSyncMode(config.KVStoreSyncModePeriodic), WithSyncInterval(config.DefaultKVStoreSyncInterval), WithTTLRefreshThreshold(config.DefaultKVStoreTTLRefreshThreshold)); errSame != nil {
		t.Fatalf("ConfigureLocal(same effective options) error = %v", errSame)
	}
	cSame, _, _ := CurrentKVClient()
	if cSame != b1 {
		t.Fatalf("expected same *BoltStore when effective periodic options match")
	}

	// Switching to explicit sync mode with threshold 0 on the same path closes old store and opens new store.
	if errSync := ConfigureLocal(true, dbPath, WithSyncMode(config.KVStoreSyncModeSync), WithTTLRefreshThreshold(0)); errSync != nil {
		t.Fatalf("ConfigureLocal(sync) error = %v", errSync)
	}
	cSync, _, errSyncClient := CurrentKVClient()
	if errSyncClient != nil || cSync == nil || cSync == b1 {
		t.Fatalf("expected new *BoltStore after sync mode change, got %v (err=%v)", cSync, errSyncClient)
	}
	bSync := cSync.(*BoltStore)
	if bSync.SyncMode() != config.KVStoreSyncModeSync || bSync.SyncInterval() != 0 || bSync.TTLRefreshThreshold() != 0 {
		t.Fatalf("bSync config = mode:%q interval:%v threshold:%v", bSync.SyncMode(), bSync.SyncInterval(), bSync.TTLRefreshThreshold())
	}

	// Changing sync-interval while staying in sync mode reuses the same instance.
	if errSyncSame := ConfigureLocal(true, dbPath, WithSyncMode(config.KVStoreSyncModeSync), WithSyncInterval(15*time.Second), WithTTLRefreshThreshold(0)); errSyncSame != nil {
		t.Fatalf("ConfigureLocal(sync different interval) error = %v", errSyncSame)
	}
	cSyncSame, _, _ := CurrentKVClient()
	if cSyncSame != bSync {
		t.Fatalf("expected same *BoltStore when sync-interval changed in sync mode")
	}

	// Switching to periodic mode with custom interval on the same path opens a new store.
	if errPeriodic := ConfigureLocal(true, dbPath, WithSyncMode(config.KVStoreSyncModePeriodic), WithSyncInterval(3*time.Second), WithTTLRefreshThreshold(0.5)); errPeriodic != nil {
		t.Fatalf("ConfigureLocal(periodic) error = %v", errPeriodic)
	}
	c2, _, err2 := CurrentKVClient()
	if err2 != nil || c2 == nil || c2 == bSync {
		t.Fatalf("expected new *BoltStore after mode change, got %v (err=%v)", c2, err2)
	}
	b2 := c2.(*BoltStore)
	if b2.SyncMode() != config.KVStoreSyncModePeriodic || b2.SyncInterval() != 3*time.Second || b2.TTLRefreshThreshold() != 0.5 {
		t.Fatalf("b2 config = mode:%q interval:%v threshold:%v", b2.SyncMode(), b2.SyncInterval(), b2.TTLRefreshThreshold())
	}

	// Re-applying identical periodic options reuses b2.
	if errPeriodicSame := ConfigureLocal(true, dbPath, WithSyncMode(config.KVStoreSyncModePeriodic), WithSyncInterval(3*time.Second), WithTTLRefreshThreshold(0.5)); errPeriodicSame != nil {
		t.Fatalf("ConfigureLocal(periodic same) error = %v", errPeriodicSame)
	}
	c2Again, _, _ := CurrentKVClient()
	if c2Again != b2 {
		t.Fatalf("expected identical periodic options to reuse *BoltStore")
	}

	// Changing sync-interval in periodic mode reopens with the new interval.
	if errInterval := ConfigureLocal(true, dbPath, WithSyncMode(config.KVStoreSyncModePeriodic), WithSyncInterval(10*time.Second), WithTTLRefreshThreshold(0.5)); errInterval != nil {
		t.Fatalf("ConfigureLocal(periodic new interval) error = %v", errInterval)
	}
	c3, _, _ := CurrentKVClient()
	if c3 == b2 || c3.(*BoltStore).SyncInterval() != 10*time.Second {
		t.Fatalf("expected new *BoltStore with 10s interval, got %v", c3)
	}
}

func TestControllerConfigureLocalSamePathReconfigureFailureRestoresPrevious(t *testing.T) {
	dir := t.TempDir()
	resetControllerForTest(t)

	origOpen := openBoltStoreFunc
	t.Cleanup(func() {
		controllerMu.Lock()
		openBoltStoreFunc = origOpen
		controllerMu.Unlock()
	})

	dbPath := filepath.Join(dir, "kv-rollback.db")
	if errInit := ConfigureLocal(true, dbPath, WithSyncMode(config.KVStoreSyncModeSync), WithTTLRefreshThreshold(0.25)); errInit != nil {
		t.Fatalf("ConfigureLocal(init) error = %v", errInit)
	}
	ctx := context.Background()
	c1, _, errC1 := CurrentKVClient()
	if errC1 != nil || c1 == nil {
		t.Fatalf("CurrentKVClient(init) = %v, %v", c1, errC1)
	}
	if _, errSet := c1.KVSet(ctx, "k", []byte("before"), KVSetOptions{}); errSet != nil {
		t.Fatalf("KVSet(before) error = %v", errSet)
	}

	// Fail only the new periodic open; rollback open with previous options succeeds.
	injectedErr := errors.New("injected periodic open failure")
	controllerMu.Lock()
	openBoltStoreFunc = func(path string, opts ...BoltStoreOption) (*BoltStore, error) {
		cfg := resolveBoltStoreConfig(opts...)
		if cfg.syncMode == config.KVStoreSyncModePeriodic {
			return nil, injectedErr
		}
		return origOpen(path, opts...)
	}
	controllerMu.Unlock()

	errReconf := ConfigureLocal(true, dbPath, WithSyncMode(config.KVStoreSyncModePeriodic), WithSyncInterval(5*time.Second))
	if !errors.Is(errReconf, injectedErr) {
		t.Fatalf("ConfigureLocal(failing periodic) error = %v, want %v", errReconf, injectedErr)
	}

	// Previous working options must be restored so KV operations remain available.
	cRestored, active, errRestored := CurrentKVClient()
	if errRestored != nil || !active || cRestored == nil {
		t.Fatalf("CurrentKVClient(after failed reconfigure) = %v, %v, %v; want healthy restored store", cRestored, active, errRestored)
	}
	boltRestored := cRestored.(*BoltStore)
	if boltRestored.SyncMode() != config.KVStoreSyncModeSync || boltRestored.TTLRefreshThreshold() != 0.25 {
		t.Fatalf("restored BoltStore = mode:%q threshold:%v, want sync/0.25", boltRestored.SyncMode(), boltRestored.TTLRefreshThreshold())
	}
	got, found, errGet := cRestored.KVGet(ctx, "k")
	if errGet != nil || !found || string(got) != "before" {
		t.Fatalf("KVGet(k) after rollback = %q, %v, %v; want before, true, nil", got, found, errGet)
	}

	// Once the transient failure clears, re-applying periodic mode must actually reopen (not treat periodic as already applied).
	controllerMu.Lock()
	openBoltStoreFunc = origOpen
	controllerMu.Unlock()
	if errRetry := ConfigureLocal(true, dbPath, WithSyncMode(config.KVStoreSyncModePeriodic), WithSyncInterval(5*time.Second)); errRetry != nil {
		t.Fatalf("ConfigureLocal(retry periodic) error = %v", errRetry)
	}
	cPeriodic, _, errPeriodic := CurrentKVClient()
	if errPeriodic != nil || cPeriodic.(*BoltStore).SyncMode() != config.KVStoreSyncModePeriodic {
		t.Fatalf("CurrentKVClient(after retry) = %v, %v; want periodic", cPeriodic, errPeriodic)
	}
}
