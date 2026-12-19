package cliproxy

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/home"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
)

func TestServiceApplyKVStoreConfig_LifecycleAndHotReload(t *testing.T) {
	t.Cleanup(func() {
		home.ClearCurrent()
		_ = kvstore.ShutdownLocal()
	})

	dir := t.TempDir()
	authDir := filepath.Join(dir, "auths")
	defaultAuthDBPath := filepath.Join(authDir, config.DefaultKVStorePath)
	dbPath1 := filepath.Join(dir, "kv1.db")
	dbPath2 := filepath.Join(dir, "kv2.db")

	// Unmanaged service (before applyKVStoreConfig / Run) does not open KVStore on applyConfigUpdate.
	unmanagedSvc := &Service{}
	unmanagedSvc.applyConfigUpdate(&config.Config{
		AuthDir: authDir,
	})
	if client, active, errClient := kvstore.CurrentKVClient(); client != nil || active || errClient != nil {
		t.Fatalf("CurrentKVClient(unmanaged applyConfigUpdate) = %v, %v, %v; want nil, false, nil", client, active, errClient)
	}

	// Default configuration (Disabled: false, Path: "") opens <auth-dir>/kv.db.
	svc := &Service{}
	svc.applyKVStoreConfig(&config.Config{
		AuthDir: authDir,
	})
	clientDefault, active, errClient := kvstore.CurrentKVClient()
	if errClient != nil || !active || clientDefault == nil {
		t.Fatalf("CurrentKVClient(default enabled) = %v, %v, %v; want client, true, nil", clientDefault, active, errClient)
	}
	if _, errStat := os.Stat(defaultAuthDBPath); errStat != nil {
		t.Fatalf("expected defaultAuthDBPath %s to exist: %v", defaultAuthDBPath, errStat)
	}

	// Explicit Path overrides AuthDir.
	svc.applyKVStoreConfig(&config.Config{
		AuthDir: authDir,
		KVStore: config.KVStoreConfig{Disabled: false, Path: dbPath1},
	})
	client1, active, errClient := kvstore.CurrentKVClient()
	if errClient != nil || !active || client1 == nil || client1 == clientDefault {
		t.Fatalf("CurrentKVClient(explicit path) = %v, %v, %v; want new client, true, nil", client1, active, errClient)
	}
	if _, errStat := os.Stat(dbPath1); errStat != nil {
		t.Fatalf("expected dbPath1 %s to exist: %v", dbPath1, errStat)
	}

	// Same path reload reuses the store instance.
	svc.applyKVStoreConfig(&config.Config{
		AuthDir: authDir,
		KVStore: config.KVStoreConfig{Disabled: false, Path: dbPath1},
	})
	clientSame, active, errClient := kvstore.CurrentKVClient()
	if errClient != nil || !active || clientSame != client1 {
		t.Fatalf("same path reload did not reuse store: got %v want %v", clientSame, client1)
	}

	// Switching path closes old store and opens new store.
	svc.applyKVStoreConfig(&config.Config{
		KVStore: config.KVStoreConfig{Disabled: false, Path: dbPath2},
	})
	client2, active, errClient := kvstore.CurrentKVClient()
	if errClient != nil || !active || client2 == nil || client2 == client1 {
		t.Fatalf("path switch failed: client=%v active=%v err=%v", client2, active, errClient)
	}

	// Disabling (Disabled: true) closes the local store and falls back to memory mode.
	svc.applyKVStoreConfig(&config.Config{
		KVStore: config.KVStoreConfig{Disabled: true, Path: dbPath2},
	})
	if client, active, errClient := kvstore.CurrentKVClient(); client != nil || active || errClient != nil {
		t.Fatalf("CurrentKVClient(disabled) = %v, %v, %v; want nil, false, nil", client, active, errClient)
	}

	// applyKVStoreConfig(nil) shuts down the local store cleanly.
	svc.applyKVStoreConfig(&config.Config{
		KVStore: config.KVStoreConfig{Disabled: false, Path: dbPath2},
	})
	svc.applyKVStoreConfig(nil)
	if client, active, errClient := kvstore.CurrentKVClient(); client != nil || active || errClient != nil {
		t.Fatalf("CurrentKVClient(nil cfg) = %v, %v, %v; want nil, false, nil", client, active, errClient)
	}

	// applyConfigUpdate hot-reloads KVStore when svc is managed, and Shutdown closes it and resets managed state.
	svc.applyConfigUpdate(&config.Config{
		KVStore: config.KVStoreConfig{Disabled: false, Path: dbPath1},
	})
	if client, active, errClient := kvstore.CurrentKVClient(); errClient != nil || !active || client == nil {
		t.Fatalf("CurrentKVClient(after applyConfigUpdate) = %v, %v, %v; want client, true, nil", client, active, errClient)
	}
	if errShutdown := svc.Shutdown(context.Background()); errShutdown != nil {
		t.Fatalf("Shutdown() error = %v", errShutdown)
	}
	if client, active, errClient := kvstore.CurrentKVClient(); client != nil || active || errClient != nil {
		t.Fatalf("CurrentKVClient(after Shutdown) = %v, %v, %v; want nil, false, nil", client, active, errClient)
	}

	var nilSvc *Service
	nilSvc.applyKVStoreConfig(&config.Config{
		KVStore: config.KVStoreConfig{Disabled: false, Path: dbPath1},
	})
	if errNilShutdown := nilSvc.shutdownKVStore(); errNilShutdown != nil {
		t.Fatalf("nilSvc.shutdownKVStore() error = %v; want nil", errNilShutdown)
	}
}

func TestServiceApplyKVStoreConfig_HomeModeNeverOpensBBolt(t *testing.T) {
	t.Cleanup(func() {
		home.ClearCurrent()
		_ = kvstore.ShutdownLocal()
	})

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "home-should-not-create.db")
	cfg := &config.Config{
		Home:    config.HomeConfig{Enabled: true},
		KVStore: config.KVStoreConfig{Disabled: false, Path: dbPath},
	}
	forceHomeRuntimeConfig(cfg)
	if !cfg.KVStore.Disabled {
		t.Fatal("forceHomeRuntimeConfig did not set KVStore.Disabled = true")
	}

	svc := &Service{}
	svc.applyKVStoreConfig(&config.Config{
		Home:    config.HomeConfig{Enabled: true},
		KVStore: config.KVStoreConfig{Disabled: false, Path: dbPath},
	})
	if _, errStat := os.Stat(dbPath); !os.IsNotExist(errStat) {
		t.Fatalf("Home mode created bbolt file at %s (err=%v)", dbPath, errStat)
	}

	// Active home.Current() must also isolate and shut down any local bbolt store even if Home.Enabled is false.
	localBeforeHomePath := filepath.Join(dir, "local-before-home.db")
	svc.applyKVStoreConfig(&config.Config{
		KVStore: config.KVStoreConfig{Disabled: false, Path: localBeforeHomePath},
	})
	if client, active, errClient := kvstore.CurrentKVClient(); errClient != nil || !active || client == nil {
		t.Fatalf("expected local store active before Home activation, got %v, %v, %v", client, active, errClient)
	}

	homeActivePath := filepath.Join(dir, "home-active-should-not-create.db")
	home.SetCurrent(&home.Client{})
	svc.applyKVStoreConfig(&config.Config{
		KVStore: config.KVStoreConfig{Disabled: false, Path: homeActivePath},
	})
	if _, errStat := os.Stat(homeActivePath); !os.IsNotExist(errStat) {
		t.Fatalf("active home.Current() created bbolt file at %s (err=%v)", homeActivePath, errStat)
	}
	home.ClearCurrent()
	if client, active, errClient := kvstore.CurrentKVClient(); client != nil || active || errClient != nil {
		t.Fatalf("expected local store shut down when home.Current() was active, got %v, %v, %v", client, active, errClient)
	}
}

func TestServiceApplyKVStoreConfig_UpdatesThoughtSignatureTTLAcrossModes(t *testing.T) {
	prevTTL := cache.ThoughtSignatureTTL()
	t.Cleanup(func() {
		cache.SetThoughtSignatureTTL(prevTTL)
		home.ClearCurrent()
		_ = kvstore.ShutdownLocal()
	})

	svc := &Service{}
	// In-memory mode (Disabled: true) still applies the global thought-signature TTL.
	svc.applyKVStoreConfig(&config.Config{
		KVStore: config.KVStoreConfig{Disabled: true, ThoughtSignatureTTL: "36h"},
	})
	if got := cache.ThoughtSignatureTTL(); got != 36*time.Hour {
		t.Fatalf("ThoughtSignatureTTL() in disabled mode = %v, want 36h", got)
	}

	// Home mode also applies the global thought-signature TTL.
	svc.applyKVStoreConfig(&config.Config{
		Home:    config.HomeConfig{Enabled: true},
		KVStore: config.KVStoreConfig{ThoughtSignatureTTL: "72h"},
	})
	if got := cache.ThoughtSignatureTTL(); got != 72*time.Hour {
		t.Fatalf("ThoughtSignatureTTL() in Home mode = %v, want 72h", got)
	}

	// Nil config resets to default TTL.
	svc.applyKVStoreConfig(nil)
	if got := cache.ThoughtSignatureTTL(); got != config.DefaultThoughtSignatureTTL {
		t.Fatalf("ThoughtSignatureTTL() after nil = %v, want %v", got, config.DefaultThoughtSignatureTTL)
	}
}

func TestServiceApplyKVStoreConfig_AppliesSyncAndTTLRefreshOptions(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "kv-options.db")
	t.Cleanup(func() {
		home.ClearCurrent()
		_ = kvstore.ShutdownLocal()
	})
	svc := &Service{}

	// Default config uses periodic sync mode (5s) and 0.5 TTL refresh threshold.
	if errApply := svc.applyKVStoreConfig(&config.Config{
		KVStore: config.KVStoreConfig{Path: dbPath},
	}); errApply != nil {
		t.Fatalf("applyKVStoreConfig(default) error = %v", errApply)
	}
	clientDefault, active, errDefault := kvstore.CurrentKVClient()
	if errDefault != nil || !active || clientDefault == nil {
		t.Fatalf("CurrentKVClient(default) = %v, %v, %v", clientDefault, active, errDefault)
	}
	boltDefault := clientDefault.(*kvstore.BoltStore)
	if boltDefault.SyncMode() != config.KVStoreSyncModePeriodic ||
		boltDefault.SyncInterval() != config.DefaultKVStoreSyncInterval ||
		boltDefault.TTLRefreshThreshold() != config.DefaultKVStoreTTLRefreshThreshold {
		t.Fatalf("default BoltStore = mode:%q interval:%v threshold:%v",
			boltDefault.SyncMode(), boltDefault.SyncInterval(), boltDefault.TTLRefreshThreshold())
	}

	// Hot-reloading explicit sync mode + ttl-refresh-threshold: 0 opt-out reconfigures BoltStore.
	zeroThreshold := 0.0
	svc.applyConfigUpdate(&config.Config{
		KVStore: config.KVStoreConfig{
			Path:                dbPath,
			SyncMode:            config.KVStoreSyncModeSync,
			TTLRefreshThreshold: &zeroThreshold,
		},
	})
	clientSync, active, errSync := kvstore.CurrentKVClient()
	if errSync != nil || !active || clientSync == nil || clientSync == clientDefault {
		t.Fatalf("CurrentKVClient(sync) = %v, %v, %v; want new instance", clientSync, active, errSync)
	}
	boltSync := clientSync.(*kvstore.BoltStore)
	if boltSync.SyncMode() != config.KVStoreSyncModeSync ||
		boltSync.SyncInterval() != 0 ||
		boltSync.TTLRefreshThreshold() != 0 {
		t.Fatalf("sync BoltStore = mode:%q interval:%v threshold:%v",
			boltSync.SyncMode(), boltSync.SyncInterval(), boltSync.TTLRefreshThreshold())
	}

	// Hot-reloading periodic mode with custom sync interval and threshold reconfigures BoltStore.
	customThreshold := 0.25
	svc.applyConfigUpdate(&config.Config{
		KVStore: config.KVStoreConfig{
			Path:                dbPath,
			SyncMode:            config.KVStoreSyncModePeriodic,
			SyncInterval:        "10s",
			TTLRefreshThreshold: &customThreshold,
		},
	})
	clientPeriodic, active, errPeriodic := kvstore.CurrentKVClient()
	if errPeriodic != nil || !active || clientPeriodic == nil || clientPeriodic == clientSync {
		t.Fatalf("CurrentKVClient(periodic) = %v, %v, %v; want new instance", clientPeriodic, active, errPeriodic)
	}
	boltPeriodic := clientPeriodic.(*kvstore.BoltStore)
	if boltPeriodic.SyncMode() != config.KVStoreSyncModePeriodic ||
		boltPeriodic.SyncInterval() != 10*time.Second ||
		boltPeriodic.TTLRefreshThreshold() != 0.25 {
		t.Fatalf("periodic BoltStore = mode:%q interval:%v threshold:%v",
			boltPeriodic.SyncMode(), boltPeriodic.SyncInterval(), boltPeriodic.TTLRefreshThreshold())
	}
}
