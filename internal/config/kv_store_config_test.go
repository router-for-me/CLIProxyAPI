package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

func TestParseConfigBytes_ServerKVStoreV8AndLegacy(t *testing.T) {
	v8YAML := []byte("config-version: 8\nserver:\n  kv-store:\n    disabled: true\n    path: ./data/kv.db\n")
	if errValidate := ValidateV8Config(v8YAML); errValidate != nil {
		t.Fatalf("ValidateV8Config() error = %v", errValidate)
	}
	cfg, errParse := ParseConfigBytes(v8YAML)
	if errParse != nil {
		t.Fatalf("ParseConfigBytes(v8) error = %v", errParse)
	}
	if !cfg.KVStore.Disabled || cfg.KVStore.Path != "./data/kv.db" {
		t.Fatalf("cfg.KVStore = %+v, want {Disabled:true Path:./data/kv.db}", cfg.KVStore)
	}

	cloned := cfg.CloneForRuntime()
	if !cloned.KVStore.Disabled || cloned.KVStore.Path != "./data/kv.db" {
		t.Fatalf("cloned.KVStore = %+v, want {Disabled:true Path:./data/kv.db}", cloned.KVStore)
	}

	legacyYAML := []byte("kv-store:\n  disabled: true\n  path: /var/lib/cpa/kv.db\n")
	migrated, changed, errNorm := NormalizeConfigLayout(legacyYAML, true)
	if errNorm != nil || !changed {
		t.Fatalf("NormalizeConfigLayout() changed=%v err=%v", changed, errNorm)
	}
	var tree map[string]any
	if errUnmarshal := yaml.Unmarshal(migrated, &tree); errUnmarshal != nil {
		t.Fatalf("yaml.Unmarshal(migrated) error = %v", errUnmarshal)
	}
	serverMap, okServer := tree["server"].(map[string]any)
	if !okServer {
		t.Fatalf("migrated server section missing: %#v", tree)
	}
	kvMap, okKV := serverMap["kv-store"].(map[string]any)
	if !okKV || kvMap["disabled"] != true || kvMap["path"] != "/var/lib/cpa/kv.db" {
		t.Fatalf("migrated server.kv-store = %#v", serverMap["kv-store"])
	}
}

func TestParseConfigBytes_ServerKVStoreDefaultsAndEffectivePath(t *testing.T) {
	wantDefaultAuthPath := filepath.Join(DefaultAuthDir, DefaultKVStorePath)

	// Omitted kv-store section defaults to Disabled=false and Path="" (resolving to <auth-dir>/kv.db).
	omittedCfg, errOmitted := ParseConfigBytes([]byte("config-version: 8\nserver:\n  port: 8317\n"))
	if errOmitted != nil {
		t.Fatalf("ParseConfigBytes(omitted) error = %v", errOmitted)
	}
	if omittedCfg.KVStore.Disabled || omittedCfg.KVStore.Path != "" {
		t.Fatalf("omittedCfg.KVStore = %+v, want {Disabled:false Path:\"\"}", omittedCfg.KVStore)
	}
	if got := omittedCfg.KVStore.EffectivePath(); got != DefaultKVStorePath {
		t.Fatalf("omittedCfg.KVStore.EffectivePath() = %q, want %q", got, DefaultKVStorePath)
	}
	if got := omittedCfg.EffectiveKVStorePath(); got != wantDefaultAuthPath {
		t.Fatalf("omittedCfg.EffectiveKVStorePath() = %q, want %q", got, wantDefaultAuthPath)
	}

	// Custom auth-dir with omitted kv-store.path resolves to <auth-dir>/kv.db.
	customAuthCfg, errCustomAuth := ParseConfigBytes([]byte("config-version: 8\noauth:\n  auth-dir: /tmp/custom-auth\n"))
	if errCustomAuth != nil {
		t.Fatalf("ParseConfigBytes(custom auth-dir) error = %v", errCustomAuth)
	}
	wantCustomAuthPath := filepath.Join("/tmp/custom-auth", DefaultKVStorePath)
	if got := customAuthCfg.EffectiveKVStorePath(); got != wantCustomAuthPath {
		t.Fatalf("customAuthCfg.EffectiveKVStorePath() = %q, want %q", got, wantCustomAuthPath)
	}

	// Explicit kv-store.path overrides auth-dir.
	explicitPathCfg, errExplicitPath := ParseConfigBytes([]byte("config-version: 8\noauth:\n  auth-dir: /tmp/custom-auth\nserver:\n  kv-store:\n    path: /var/data/custom.db\n"))
	if errExplicitPath != nil {
		t.Fatalf("ParseConfigBytes(explicit path) error = %v", errExplicitPath)
	}
	if explicitPathCfg.KVStore.Disabled || explicitPathCfg.KVStore.Path != "/var/data/custom.db" {
		t.Fatalf("explicitPathCfg.KVStore = %+v, want {Disabled:false Path:/var/data/custom.db}", explicitPathCfg.KVStore)
	}
	if got := explicitPathCfg.EffectiveKVStorePath(); got != "/var/data/custom.db" {
		t.Fatalf("explicitPathCfg.EffectiveKVStorePath() = %q, want /var/data/custom.db", got)
	}

	// Whitespace-only path is trimmed to "" (not overwritten with "kv.db") in ParseConfigBytes and LoadConfigOptional.
	blankYAML := "config-version: 8\noauth:\n  auth-dir: /tmp/blank-auth\nserver:\n  kv-store:\n    disabled: false\n    path: \"   \"\n"
	blankCfg, errBlank := ParseConfigBytes([]byte(blankYAML))
	if errBlank != nil {
		t.Fatalf("ParseConfigBytes(blank path) error = %v", errBlank)
	}
	if blankCfg.KVStore.Disabled || blankCfg.KVStore.Path != "" {
		t.Fatalf("blankCfg.KVStore = %+v, want {Disabled:false Path:\"\"}", blankCfg.KVStore)
	}
	wantBlankAuthPath := filepath.Join("/tmp/blank-auth", DefaultKVStorePath)
	if got := blankCfg.EffectiveKVStorePath(); got != wantBlankAuthPath {
		t.Fatalf("blankCfg.EffectiveKVStorePath() = %q, want %q", got, wantBlankAuthPath)
	}

	configFile := writeUploadTestConfig(t, blankYAML)
	loadedCfg, errLoad := LoadConfigOptional(configFile, false)
	if errLoad != nil {
		t.Fatalf("LoadConfigOptional(blank path) error = %v", errLoad)
	}
	if loadedCfg.KVStore.Disabled || loadedCfg.KVStore.Path != "" {
		t.Fatalf("loadedCfg.KVStore = %+v, want {Disabled:false Path:\"\"}", loadedCfg.KVStore)
	}
	if got := loadedCfg.EffectiveKVStorePath(); got != wantBlankAuthPath {
		t.Fatalf("loadedCfg.EffectiveKVStorePath() = %q, want %q", got, wantBlankAuthPath)
	}

	// Nil *Config EffectiveKVStorePath fallback.
	var nilCfg *Config
	if got := nilCfg.EffectiveKVStorePath(); got != wantDefaultAuthPath {
		t.Fatalf("nilCfg.EffectiveKVStorePath() = %q, want %q", got, wantDefaultAuthPath)
	}

	// EffectivePath and EffectivePathForAuthDir helpers.
	if got := (KVStoreConfig{Path: "   "}).EffectivePath(); got != DefaultKVStorePath {
		t.Fatalf("EffectivePath(blank) = %q, want %q", got, DefaultKVStorePath)
	}
	if got := (KVStoreConfig{Path: " ./custom/kv.db "}).EffectivePath(); got != "./custom/kv.db" {
		t.Fatalf("EffectivePath(custom) = %q, want %q", got, "./custom/kv.db")
	}
	if got := (KVStoreConfig{Path: " ./custom/kv.db "}).EffectivePathForAuthDir("/ignored"); got != "./custom/kv.db" {
		t.Fatalf("EffectivePathForAuthDir(custom) = %q, want %q", got, "./custom/kv.db")
	}
}

func TestParseConfigBytes_ServerKVStoreThoughtSignatureTTL(t *testing.T) {
	// Default when omitted.
	omittedCfg, errOmitted := ParseConfigBytes([]byte("config-version: 8\nserver:\n  port: 8317\n"))
	if errOmitted != nil {
		t.Fatalf("ParseConfigBytes(omitted) error = %v", errOmitted)
	}
	if got := omittedCfg.EffectiveThoughtSignatureTTL(); got != DefaultThoughtSignatureTTL {
		t.Fatalf("omitted EffectiveThoughtSignatureTTL() = %v, want %v", got, DefaultThoughtSignatureTTL)
	}

	// Explicit v8 duration string with surrounding whitespace.
	v8YAML := []byte("config-version: 8\nserver:\n  kv-store:\n    thought-signature-ttl: \" 48h \"\n")
	if errValidate := ValidateV8Config(v8YAML); errValidate != nil {
		t.Fatalf("ValidateV8Config(v8) error = %v", errValidate)
	}
	cfg, errParse := ParseConfigBytes(v8YAML)
	if errParse != nil {
		t.Fatalf("ParseConfigBytes(v8) error = %v", errParse)
	}
	if cfg.KVStore.ThoughtSignatureTTL != "48h" {
		t.Fatalf("cfg.KVStore.ThoughtSignatureTTL = %q, want %q", cfg.KVStore.ThoughtSignatureTTL, "48h")
	}
	if got := cfg.EffectiveThoughtSignatureTTL(); got != 48*time.Hour {
		t.Fatalf("EffectiveThoughtSignatureTTL() = %v, want 48h", got)
	}
	if cloned := cfg.CloneForRuntime(); cloned.EffectiveThoughtSignatureTTL() != 48*time.Hour {
		t.Fatalf("cloned EffectiveThoughtSignatureTTL() = %v, want 48h", cloned.EffectiveThoughtSignatureTTL())
	}

	// Legacy top-level kv-store.thought-signature-ttl migrates to server.kv-store.thought-signature-ttl.
	legacyYAML := []byte("kv-store:\n  thought-signature-ttl: 720h\n")
	migrated, changed, errNorm := NormalizeConfigLayout(legacyYAML, true)
	if errNorm != nil || !changed {
		t.Fatalf("NormalizeConfigLayout() changed=%v err=%v", changed, errNorm)
	}
	if errValidate := ValidateV8Config(migrated); errValidate != nil {
		t.Fatalf("ValidateV8Config(migrated) error = %v", errValidate)
	}
	var tree map[string]any
	if errUnmarshal := yaml.Unmarshal(migrated, &tree); errUnmarshal != nil {
		t.Fatalf("yaml.Unmarshal(migrated) error = %v", errUnmarshal)
	}
	serverMap, _ := tree["server"].(map[string]any)
	kvMap, _ := serverMap["kv-store"].(map[string]any)
	if kvMap["thought-signature-ttl"] != "720h" {
		t.Fatalf("migrated server.kv-store.thought-signature-ttl = %#v, want 720h", kvMap["thought-signature-ttl"])
	}

	// Minimum valid whole-second duration (1s) must be accepted.
	minYAML := []byte("config-version: 8\nserver:\n  kv-store:\n    thought-signature-ttl: 1s\n")
	if errValidate := ValidateV8Config(minYAML); errValidate != nil {
		t.Fatalf("ValidateV8Config(1s) error = %v", errValidate)
	}
	minCfg, errMin := ParseConfigBytes(minYAML)
	if errMin != nil || minCfg.EffectiveThoughtSignatureTTL() != time.Second {
		t.Fatalf("ParseConfigBytes(1s) = %v (ttl=%v), want 1s", errMin, minCfg.EffectiveThoughtSignatureTTL())
	}

	// Invalid, non-positive, and sub-second values must be rejected.
	for _, raw := range []string{
		"config-version: 8\nserver:\n  kv-store:\n    thought-signature-ttl: invalid\n",
		"config-version: 8\nserver:\n  kv-store:\n    thought-signature-ttl: 0s\n",
		"config-version: 8\nserver:\n  kv-store:\n    thought-signature-ttl: -5m\n",
		"config-version: 8\nserver:\n  kv-store:\n    thought-signature-ttl: 500ms\n",
		"config-version: 8\nserver:\n  kv-store:\n    thought-signature-ttl: 500us\n",
		"config-version: 8\nserver:\n  kv-store:\n    thought-signature-ttl: 1500ms\n",
	} {
		if errValidate := ValidateV8Config([]byte(raw)); errValidate == nil {
			t.Fatalf("ValidateV8Config() accepted invalid thought-signature-ttl:\n%s", raw)
		}
		if _, errInvalid := ParseConfigBytes([]byte(raw)); errInvalid == nil {
			t.Fatalf("ParseConfigBytes() accepted invalid thought-signature-ttl:\n%s", raw)
		}
	}

	// Nil *Config fallback.
	var nilCfg *Config
	if got := nilCfg.EffectiveThoughtSignatureTTL(); got != DefaultThoughtSignatureTTL {
		t.Fatalf("nilCfg.EffectiveThoughtSignatureTTL() = %v, want %v", got, DefaultThoughtSignatureTTL)
	}
}

func TestParseConfigBytes_ServerKVStoreSyncAndTTLRefreshOptions(t *testing.T) {
	// Default behavior uses periodic sync (5s) and 0.5 TTL refresh threshold when options are omitted.
	omittedCfg, errOmitted := ParseConfigBytes([]byte("config-version: 8\nserver:\n  port: 8317\n"))
	if errOmitted != nil {
		t.Fatalf("ParseConfigBytes(omitted) error = %v", errOmitted)
	}
	if omittedCfg.KVStore.TTLRefreshThreshold != nil {
		t.Fatalf("omitted KVStore.TTLRefreshThreshold = %v, want nil", omittedCfg.KVStore.TTLRefreshThreshold)
	}
	if got := omittedCfg.EffectiveKVStoreSyncMode(); got != KVStoreSyncModePeriodic {
		t.Fatalf("omitted EffectiveKVStoreSyncMode() = %q, want %q", got, KVStoreSyncModePeriodic)
	}
	if got := omittedCfg.EffectiveKVStoreSyncInterval(); got != DefaultKVStoreSyncInterval {
		t.Fatalf("omitted EffectiveKVStoreSyncInterval() = %v, want %v", got, DefaultKVStoreSyncInterval)
	}
	if got := omittedCfg.EffectiveKVStoreTTLRefreshThreshold(); got != DefaultKVStoreTTLRefreshThreshold {
		t.Fatalf("omitted EffectiveKVStoreTTLRefreshThreshold() = %v, want %v", got, DefaultKVStoreTTLRefreshThreshold)
	}

	// Explicit ttl-refresh-threshold: 0 disables throttling and survives YAML marshaling / comment-preserving save.
	optOutYAML := []byte("config-version: 8\nserver:\n  kv-store:\n    sync-mode: sync\n    ttl-refresh-threshold: 0\n")
	if errValidate := ValidateV8Config(optOutYAML); errValidate != nil {
		t.Fatalf("ValidateV8Config(opt-out) error = %v", errValidate)
	}
	optOutCfg, errOptOut := ParseConfigBytes(optOutYAML)
	if errOptOut != nil {
		t.Fatalf("ParseConfigBytes(opt-out) error = %v", errOptOut)
	}
	if optOutCfg.KVStore.SyncMode != KVStoreSyncModeSync {
		t.Fatalf("optOutCfg.KVStore.SyncMode = %q, want %q", optOutCfg.KVStore.SyncMode, KVStoreSyncModeSync)
	}
	if optOutCfg.KVStore.TTLRefreshThreshold == nil || *optOutCfg.KVStore.TTLRefreshThreshold != 0 {
		t.Fatalf("optOutCfg.KVStore.TTLRefreshThreshold = %v, want pointer to 0", optOutCfg.KVStore.TTLRefreshThreshold)
	}
	if got := optOutCfg.EffectiveKVStoreSyncMode(); got != KVStoreSyncModeSync {
		t.Fatalf("optOutCfg.EffectiveKVStoreSyncMode() = %q, want %q", got, KVStoreSyncModeSync)
	}
	if got := optOutCfg.EffectiveKVStoreTTLRefreshThreshold(); got != 0 {
		t.Fatalf("optOutCfg.EffectiveKVStoreTTLRefreshThreshold() = %v, want 0", got)
	}
	marshaledOptOut, errMarshal := yaml.Marshal(optOutCfg.KVStore)
	if errMarshal != nil {
		t.Fatalf("yaml.Marshal(optOutCfg.KVStore) error = %v", errMarshal)
	}
	var roundTripped KVStoreConfig
	if errUnmarshal := yaml.Unmarshal(marshaledOptOut, &roundTripped); errUnmarshal != nil {
		t.Fatalf("yaml.Unmarshal(marshaledOptOut) error = %v", errUnmarshal)
	}
	if roundTripped.TTLRefreshThreshold == nil || *roundTripped.TTLRefreshThreshold != 0 {
		t.Fatalf("roundTripped.TTLRefreshThreshold = %v, want pointer to 0 (yaml:\n%s)", roundTripped.TTLRefreshThreshold, marshaledOptOut)
	}

	// SaveConfigPreserveComments preserves explicit ttl-refresh-threshold: 0 when absent from destination file.
	zeroThreshold := 0.0
	savePath := writeUploadTestConfig(t, "config-version: 8\nserver:\n  port: 8317\n")
	saveCfg := &Config{
		Port: 8317,
		KVStore: KVStoreConfig{
			TTLRefreshThreshold: &zeroThreshold,
		},
	}
	if errSave := SaveConfigPreserveComments(savePath, saveCfg); errSave != nil {
		t.Fatalf("SaveConfigPreserveComments(explicit 0) error = %v", errSave)
	}
	reloadedOptOut, errReload := LoadConfigOptional(savePath, false)
	if errReload != nil {
		t.Fatalf("LoadConfigOptional(saved explicit 0) error = %v", errReload)
	}
	if reloadedOptOut.KVStore.TTLRefreshThreshold == nil || *reloadedOptOut.KVStore.TTLRefreshThreshold != 0 {
		t.Fatalf("reloaded TTLRefreshThreshold = %v, want explicit 0", reloadedOptOut.KVStore.TTLRefreshThreshold)
	}

	// Explicit v8 options normalize whitespace and case.
	v8YAML := []byte("config-version: 8\nserver:\n  kv-store:\n    sync-mode: \" Periodic \"\n    sync-interval: \" 10s \"\n    ttl-refresh-threshold: 0.25\n")
	if errValidate := ValidateV8Config(v8YAML); errValidate != nil {
		t.Fatalf("ValidateV8Config(v8) error = %v", errValidate)
	}
	cfg, errParse := ParseConfigBytes(v8YAML)
	if errParse != nil {
		t.Fatalf("ParseConfigBytes(v8) error = %v", errParse)
	}
	if cfg.KVStore.SyncMode != KVStoreSyncModePeriodic {
		t.Fatalf("cfg.KVStore.SyncMode = %q, want %q", cfg.KVStore.SyncMode, KVStoreSyncModePeriodic)
	}
	if cfg.KVStore.SyncInterval != "10s" {
		t.Fatalf("cfg.KVStore.SyncInterval = %q, want 10s", cfg.KVStore.SyncInterval)
	}
	if cfg.KVStore.TTLRefreshThreshold == nil || *cfg.KVStore.TTLRefreshThreshold != 0.25 {
		t.Fatalf("cfg.KVStore.TTLRefreshThreshold = %v, want 0.25", cfg.KVStore.TTLRefreshThreshold)
	}
	if got := cfg.EffectiveKVStoreSyncMode(); got != KVStoreSyncModePeriodic {
		t.Fatalf("EffectiveKVStoreSyncMode() = %q, want %q", got, KVStoreSyncModePeriodic)
	}
	if got := cfg.EffectiveKVStoreSyncInterval(); got != 10*time.Second {
		t.Fatalf("EffectiveKVStoreSyncInterval() = %v, want 10s", got)
	}
	if got := cfg.EffectiveKVStoreTTLRefreshThreshold(); got != 0.25 {
		t.Fatalf("EffectiveKVStoreTTLRefreshThreshold() = %v, want 0.25", got)
	}
	cloned := cfg.CloneForRuntime()
	if cloned.EffectiveKVStoreSyncMode() != KVStoreSyncModePeriodic ||
		cloned.EffectiveKVStoreSyncInterval() != 10*time.Second ||
		cloned.EffectiveKVStoreTTLRefreshThreshold() != 0.25 {
		t.Fatalf("cloned KVStore options mismatch: %+v", cloned.KVStore)
	}
	if cloned.KVStore.TTLRefreshThreshold == cfg.KVStore.TTLRefreshThreshold {
		t.Fatal("cloned KVStore.TTLRefreshThreshold shares pointer with source config")
	}
	*cloned.KVStore.TTLRefreshThreshold = 0.75
	if *cfg.KVStore.TTLRefreshThreshold != 0.25 {
		t.Fatalf("mutating cloned TTLRefreshThreshold mutated source: got %v, want 0.25", *cfg.KVStore.TTLRefreshThreshold)
	}

	// Batch mode and minimum sync interval (100ms) are accepted.
	batchYAML := []byte("config-version: 8\nserver:\n  kv-store:\n    sync-mode: batch\n    sync-interval: 100ms\n    ttl-refresh-threshold: 0.75\n")
	if errValidate := ValidateV8Config(batchYAML); errValidate != nil {
		t.Fatalf("ValidateV8Config(batch) error = %v", errValidate)
	}
	batchCfg, errBatch := ParseConfigBytes(batchYAML)
	if errBatch != nil {
		t.Fatalf("ParseConfigBytes(batch) error = %v", errBatch)
	}
	if batchCfg.EffectiveKVStoreSyncMode() != KVStoreSyncModeBatch ||
		batchCfg.EffectiveKVStoreSyncInterval() != 100*time.Millisecond ||
		batchCfg.EffectiveKVStoreTTLRefreshThreshold() != 0.75 {
		t.Fatalf("batchCfg.KVStore = %+v", batchCfg.KVStore)
	}

	// Legacy top-level kv-store migrates new fields to server.kv-store.
	legacyYAML := []byte("kv-store:\n  sync-mode: periodic\n  sync-interval: 3s\n  ttl-refresh-threshold: 0.5\n")
	migrated, changed, errNorm := NormalizeConfigLayout(legacyYAML, true)
	if errNorm != nil || !changed {
		t.Fatalf("NormalizeConfigLayout() changed=%v err=%v", changed, errNorm)
	}
	if errValidate := ValidateV8Config(migrated); errValidate != nil {
		t.Fatalf("ValidateV8Config(migrated) error = %v", errValidate)
	}
	var tree map[string]any
	if errUnmarshal := yaml.Unmarshal(migrated, &tree); errUnmarshal != nil {
		t.Fatalf("yaml.Unmarshal(migrated) error = %v", errUnmarshal)
	}
	serverMap, _ := tree["server"].(map[string]any)
	kvMap, _ := serverMap["kv-store"].(map[string]any)
	if kvMap["sync-mode"] != "periodic" || kvMap["sync-interval"] != "3s" || kvMap["ttl-refresh-threshold"] != 0.5 {
		t.Fatalf("migrated server.kv-store = %#v", kvMap)
	}

	// Invalid values must be rejected in both ValidateV8Config and ParseConfigBytes.
	for _, raw := range []string{
		"config-version: 8\nserver:\n  kv-store:\n    sync-mode: invalid\n",
		"config-version: 8\nserver:\n  kv-store:\n    sync-interval: invalid\n",
		"config-version: 8\nserver:\n  kv-store:\n    sync-interval: 0s\n",
		"config-version: 8\nserver:\n  kv-store:\n    sync-interval: -1s\n",
		"config-version: 8\nserver:\n  kv-store:\n    sync-interval: 50ms\n",
		"config-version: 8\nserver:\n  kv-store:\n    ttl-refresh-threshold: -0.1\n",
		"config-version: 8\nserver:\n  kv-store:\n    ttl-refresh-threshold: 1\n",
		"config-version: 8\nserver:\n  kv-store:\n    ttl-refresh-threshold: 1.5\n",
		"config-version: 8\nserver:\n  kv-store:\n    ttl-refresh-threshold: .nan\n",
		"config-version: 8\nserver:\n  kv-store:\n    ttl-refresh-threshold: .inf\n",
	} {
		if errValidate := ValidateV8Config([]byte(raw)); errValidate == nil {
			t.Fatalf("ValidateV8Config() accepted invalid kv-store config:\n%s", raw)
		}
		if _, errInvalid := ParseConfigBytes([]byte(raw)); errInvalid == nil {
			t.Fatalf("ParseConfigBytes() accepted invalid kv-store config:\n%s", raw)
		}
	}

	// Nil *Config fallbacks.
	var nilCfg *Config
	if got := nilCfg.EffectiveKVStoreSyncMode(); got != DefaultKVStoreSyncMode {
		t.Fatalf("nilCfg.EffectiveKVStoreSyncMode() = %q, want %q", got, DefaultKVStoreSyncMode)
	}
	if got := nilCfg.EffectiveKVStoreSyncInterval(); got != DefaultKVStoreSyncInterval {
		t.Fatalf("nilCfg.EffectiveKVStoreSyncInterval() = %v, want %v", got, DefaultKVStoreSyncInterval)
	}
	if got := nilCfg.EffectiveKVStoreTTLRefreshThreshold(); got != DefaultKVStoreTTLRefreshThreshold {
		t.Fatalf("nilCfg.EffectiveKVStoreTTLRefreshThreshold() = %v, want %v", got, DefaultKVStoreTTLRefreshThreshold)
	}
}

func TestSaveConfigPreserveComments_ClearKVStoreTTLRefreshThresholdToNil(t *testing.T) {
	cases := []struct {
		name    string
		initial string
		wantKey string
	}{
		{
			name:    "v8_with_sibling_keys",
			initial: "config-version: 8\nserver:\n  port: 8317\n  kv-store:\n    sync-mode: sync\n    ttl-refresh-threshold: 0\n",
			wantKey: "sync-mode: sync",
		},
		{
			name:    "v8_only_threshold",
			initial: "config-version: 8\nserver:\n  port: 8317\n  kv-store:\n    ttl-refresh-threshold: 0\n",
		},
		{
			name:    "legacy_with_sibling_keys",
			initial: "port: 8317\nkv-store:\n  sync-mode: sync\n  ttl-refresh-threshold: 0\n",
			wantKey: "sync-mode: sync",
		},
		{
			name:    "legacy_only_threshold",
			initial: "port: 8317\nkv-store:\n  ttl-refresh-threshold: 0\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfgPath := writeUploadTestConfig(t, tc.initial)
			loaded, errLoad := LoadConfigOptional(cfgPath, false)
			if errLoad != nil {
				t.Fatalf("initial LoadConfigOptional error = %v", errLoad)
			}
			if loaded.KVStore.TTLRefreshThreshold == nil || *loaded.KVStore.TTLRefreshThreshold != 0 {
				t.Fatalf("initial TTLRefreshThreshold = %v, want explicit 0", loaded.KVStore.TTLRefreshThreshold)
			}

			// Clearing back to nil must remove ttl-refresh-threshold on disk so default 0.5 takes effect.
			loaded.KVStore.TTLRefreshThreshold = nil
			if errSave := SaveConfigPreserveComments(cfgPath, loaded); errSave != nil {
				t.Fatalf("SaveConfigPreserveComments(clear to nil) error = %v", errSave)
			}
			savedRaw, errRead := os.ReadFile(cfgPath)
			if errRead != nil {
				t.Fatalf("os.ReadFile(saved) error = %v", errRead)
			}
			if strings.Contains(string(savedRaw), "ttl-refresh-threshold") {
				t.Fatalf("saved YAML still contains ttl-refresh-threshold:\n%s", savedRaw)
			}
			if strings.HasPrefix(tc.name, "v8_") {
				if errVal := ValidateV8Config(savedRaw); errVal != nil {
					t.Fatalf("ValidateV8Config(saved) error = %v\n%s", errVal, savedRaw)
				}
			}

			reloaded, errReload := LoadConfigOptional(cfgPath, false)
			if errReload != nil {
				t.Fatalf("reloaded LoadConfigOptional error = %v", errReload)
			}
			if reloaded.KVStore.TTLRefreshThreshold != nil {
				t.Fatalf("reloaded TTLRefreshThreshold = %v, want nil", *reloaded.KVStore.TTLRefreshThreshold)
			}
			if got := reloaded.EffectiveKVStoreTTLRefreshThreshold(); got != DefaultKVStoreTTLRefreshThreshold {
				t.Fatalf("reloaded EffectiveKVStoreTTLRefreshThreshold() = %v, want %v", got, DefaultKVStoreTTLRefreshThreshold)
			}
			if tc.wantKey != "" && reloaded.KVStore.SyncMode != KVStoreSyncModeSync {
				t.Fatalf("reloaded SyncMode = %q, want %q", reloaded.KVStore.SyncMode, KVStoreSyncModeSync)
			}
		})
	}
}
