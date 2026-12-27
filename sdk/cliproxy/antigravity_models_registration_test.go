package cliproxy

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"os"
	"path/filepath"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/watcher"
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/modelcatalog/publication"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// waitForAntigravityClientModel polls until the registry publishes modelID
// for clientID, bounded so a missing publication fails instead of hanging.
func waitForAntigravityClientModel(t *testing.T, clientID, modelID string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !GlobalModelRegistry().ClientSupportsModel(clientID, modelID) {
		if time.Now().After(deadline) {
			t.Fatalf("client %s model %s was not published within 2s", clientID, modelID)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestAntigravityDynamicRegistrationLifecycle(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)
	const allowed = "gemini-3.1-flash-lite"
	var response atomic.Value
	response.Store(map[string]any{"models": map[string]any{allowed: map[string]any{"maxTokens": 1}, "not-in-static": map[string]any{}}, "webSearchModelIds": []string{allowed}})
	var status atomic.Int32
	status.Store(200)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(int(status.Load()))
		_ = json.NewEncoder(w).Encode(response.Load())
	}))
	defer server.Close()
	cfg := &config.Config{OAuthModelAlias: map[string][]config.OAuthModelAlias{"antigravity": {{Name: allowed, Alias: "my-model"}}}}
	manager := coreauth.NewManager(nil, nil, nil)
	svc := &Service{cfg: cfg, coreManager: manager}
	auth := antigravityTestAuth("dynamic-account", server.URL)
	auth.Prefix = "tenant"
	var err error
	auth, err = manager.Register(t.Context(), auth)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })
	svc.registerModelsForAuth(t.Context(), auth)
	svc.WaitAntigravityProbes()
	assertModels := func(want ...string) {
		t.Helper()
		models := GlobalModelRegistry().GetModelsForClient(auth.ID)
		if len(models) != len(want) {
			t.Fatalf("registered models = %v, want %v", models, want)
		}
		for _, m := range models {
			if !slices.Contains(want, m.ID) {
				t.Fatalf("unentitled model %s", m.ID)
			}
			if (m.ID == "my-model" || m.ID == "tenant/my-model") && (m.ContextLength <= 1 || !m.SupportsWebSearch) {
				t.Fatalf("lost static info or fetched capability: %+v", m)
			}
		}
	}
	assertModels("my-model", "tenant/my-model", "not-in-static", "tenant/not-in-static")
	svc.refreshAntigravityModels(t.Context())
	svc.WaitAntigravityProbes()
	if calls.Load() != 1 {
		t.Fatal("fresh cache probed")
	}
	expire := func() {
		key := svc.antigravityCapabilityKey(auth)
		antigravityCapabilityMu.Lock()
		entry := antigravityCapabilityCache[key]
		entry.expiresAt = time.Time{}
		antigravityCapabilityCache[key] = entry
		antigravityAuthFailureCache = make(map[string]antigravityFailureState)
		antigravityCapabilityMu.Unlock()
	}
	// Errors preserve the last successful account catalog.
	expire()
	status.Store(503)
	svc.refreshAntigravityModels(t.Context())
	svc.WaitAntigravityProbes()
	assertModels("my-model", "tenant/my-model", "not-in-static", "tenant/not-in-static")
	// A successful empty catalog revokes all registrations, without disabling the auth.
	expire()
	status.Store(200)
	response.Store(map[string]any{"models": map[string]any{}})
	svc.refreshAntigravityModels(t.Context())
	svc.WaitAntigravityProbes()
	assertModels()
	current, _ := manager.GetByID(auth.ID)
	if current.Disabled {
		t.Fatal("empty catalog disabled credential")
	}
	// Registration from cache must not temporarily restore static-only models.
	svc.registerModelsForAuth(t.Context(), current)
	svc.WaitAntigravityProbes()
	assertModels()
	expire()
	response.Store(map[string]any{"models": map[string]any{allowed: map[string]any{}}, "webSearchModelIds": []string{allowed}})
	svc.refreshAntigravityModels(t.Context())
	svc.WaitAntigravityProbes()
	assertModels("my-model", "tenant/my-model")
	if len(registry.GetAntigravityModels()) < 3 {
		t.Fatal("static catalog mutated")
	}
}

func TestAntigravityDynamicRegistrationExclusions(t *testing.T) {
	svc := &Service{cfg: &config.Config{OAuthExcludedModels: map[string][]string{"antigravity": {"gemini-3.1-flash-lite"}}}}
	auth := antigravityTestAuth("excluded", "http://127.0.0.1:1")
	hints := antigravityModelCapabilityHints{ModelIDs: map[string]struct{}{"gemini-3.1-flash-lite": {}}}
	if models := svc.antigravityModelsForHints(auth, hints); len(models) != 0 {
		t.Fatalf("excluded models restored: %v", models)
	}
}

func TestAntigravityDynamicRegistrationBatches(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)
	const workers = modelRegistrationMaxWorkersPerCategory
	var active, peak, calls atomic.Int32
	started := make(chan struct{}, workers*2+3)
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		current := active.Add(1)
		defer active.Add(-1)
		calls.Add(1)
		for previous := peak.Load(); current > previous; previous = peak.Load() {
			if peak.CompareAndSwap(previous, current) {
				break
			}
		}
		started <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		_, _ = w.Write([]byte(`{"models":{"gemini-3.1-flash-lite":{}}}`))
	}))
	defer server.Close()
	manager := coreauth.NewManager(nil, nil, nil)
	svc := &Service{cfg: &config.Config{}, coreManager: manager}
	for i := range workers*2 + 3 {
		auth := antigravityTestAuth(fmt.Sprint("batch-", i), server.URL)
		if _, err := manager.Register(t.Context(), auth); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })
	}
	done := make(chan struct{})
	go func() { defer close(done); svc.refreshAntigravityModels(t.Context()) }()
	for range workers {
		<-started
	}
	if peak.Load() > workers {
		t.Fatal("unbounded probes")
	}
	unblock()
	<-done
	svc.WaitAntigravityProbes()
	if calls.Load() != workers*2+3 || peak.Load() > workers {
		t.Fatalf("calls=%d peak=%d", calls.Load(), peak.Load())
	}
	for _, auth := range manager.List() {
		if len(GlobalModelRegistry().GetModelsForClient(auth.ID)) != 1 {
			t.Fatal("batch registration incomplete")
		}
	}
}

func TestAntigravityDynamicRegistrationDropsStaleFullCatalog(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		_, _ = w.Write([]byte(`{"models":{"gemini-3.1-flash-lite":{}}}`))
	}))
	defer server.Close()
	manager := coreauth.NewManager(nil, nil, nil)
	svc := &Service{cfg: &config.Config{}, coreManager: manager}
	auth := antigravityTestAuth("stale-full", server.URL)
	auth, _ = manager.Register(t.Context(), auth)
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })
	svc.registerModelsForAuth(t.Context(), auth)
	<-started
	GlobalModelRegistry().UnregisterClient(auth.ID)
	manager.Remove(context.Background(), auth.ID)
	unblock()
	svc.WaitAntigravityProbes()
	if len(GlobalModelRegistry().GetModelsForClient(auth.ID)) != 0 {
		t.Fatal("removed credential resurrected")
	}
}

func TestAntigravityRestartRejectsExpiredCatalogEvenWhenProbeFails(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)

	baseTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	var nowUnix atomic.Int64
	nowUnix.Store(baseTime.UnixNano())
	prevNow := antigravityNowFunc
	antigravityNowFunc = func() time.Time { return time.Unix(0, nowUnix.Load()).UTC() }
	t.Cleanup(func() { antigravityNowFunc = prevNow })

	var status atomic.Int32
	status.Store(http.StatusOK)
	var blockProbe atomic.Bool
	probeStarted := make(chan struct{}, 4)
	releaseProbe := make(chan struct{})
	var once sync.Once
	unblockProbe := func() { once.Do(func() { close(releaseProbe) }) }

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if blockProbe.Load() {
			probeStarted <- struct{}{}
			select {
			case <-releaseProbe:
			case <-r.Context().Done():
				return
			}
		}
		w.WriteHeader(int(status.Load()))
		_, _ = w.Write([]byte(`{"models":{"gemini-3-flash":{},"gemini-3.1-flash-lite":{}},"webSearchModelIds":["gemini-3-flash"]}`))
	}))
	defer server.Close()
	t.Setenv("ANTIGRAVITY_MODEL_ENDPOINT_URL", server.URL)
	defer unblockProbe()

	authDir := t.TempDir()
	store := sdkAuth.NewFileTokenStore()
	store.SetBaseDir(authDir)

	manager := coreauth.NewManager(store, nil, nil)
	svc := &Service{cfg: &config.Config{AuthDir: authDir}, coreManager: manager}
	auth := &coreauth.Auth{
		ID:       "antigravity-restart.json",
		FileName: "antigravity-restart.json",
		Provider: "antigravity",
		Attributes: map[string]string{
			coreauth.AttributePath:          filepath.Join(authDir, "antigravity-restart.json"),
			coreauth.AttributeSource:        filepath.Join(authDir, "antigravity-restart.json"),
			coreauth.AttributeSourceBackend: coreauth.AuthSourceFile,
		},
		Metadata: map[string]any{
			"type":         "antigravity",
			"access_token": "token-restart",
			"project_id":   "project-restart",
		},
	}
	auth, errRegister := manager.Register(t.Context(), auth)
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })

	svc.registerModelsForAuth(t.Context(), auth)
	svc.WaitAntigravityProbes()
	if !GlobalModelRegistry().ClientSupportsModel(auth.ID, "gemini-3-flash") {
		t.Fatal("initial probe did not register gemini-3-flash")
	}

	// Simulate process restart after the persisted hints TTL has elapsed: clear in-memory
	// registry and capability caches, then reload the auth file from disk.
	nowUnix.Store(baseTime.Add(antigravityCapabilityCacheTTL + time.Minute).UnixNano())
	GlobalModelRegistry().UnregisterClient(auth.ID)
	resetAntigravityCapabilityCache()
	blockProbe.Store(true)
	status.Store(http.StatusServiceUnavailable)

	restartedManager := coreauth.NewManager(store, nil, nil)
	if errLoad := restartedManager.Load(t.Context()); errLoad != nil {
		t.Fatal(errLoad)
	}
	loadedAuth, ok := restartedManager.GetByID(auth.ID)
	if !ok || loadedAuth == nil {
		t.Fatal("restarted manager did not load auth from disk")
	}
	restartedSvc := &Service{cfg: &config.Config{AuthDir: authDir}, coreManager: restartedManager}

	restartedSvc.registerModelsForAuth(t.Context(), loadedAuth)
	<-probeStarted

	// Expired persisted authorization cannot make the account routable on startup.
	if GlobalModelRegistry().ClientSupportsModel(loadedAuth.ID, "gemini-3-flash") {
		t.Fatal("expired catalog was registered before startup probe answered")
	}
	unblockProbe()
	restartedSvc.WaitAntigravityProbes()
	if GlobalModelRegistry().ClientSupportsModel(loadedAuth.ID, "gemini-3-flash") {
		t.Fatal("failed startup probe restored an expired catalog")
	}

	// Changing project_id or base_url on a cold cache must not reuse hints from the old route.
	GlobalModelRegistry().UnregisterClient(loadedAuth.ID)
	resetAntigravityCapabilityCache()
	changedProjectAuth := loadedAuth.Clone()
	changedProjectAuth.Metadata["project_id"] = "different-project"
	if hints := restartedSvc.cachedAntigravityHints(changedProjectAuth); hints.ModelIDs != nil {
		t.Fatalf("expected project change to ignore persisted hints, got %v", hints)
	}
	changedEndpointAuth := loadedAuth.Clone()
	changedEndpointAuth.Attributes["base_url"] = "https://different-endpoint.invalid"
	if hints := restartedSvc.cachedAntigravityHints(changedEndpointAuth); hints.ModelIDs != nil {
		t.Fatalf("expected endpoint change to ignore persisted hints, got %v", hints)
	}
}

func TestAntigravityRestartReusesFreshPersistedHintsWithoutImmediateProbe(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)

	baseTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	var nowUnix atomic.Int64
	nowUnix.Store(baseTime.UnixNano())
	prevNow := antigravityNowFunc
	antigravityNowFunc = func() time.Time { return time.Unix(0, nowUnix.Load()).UTC() }
	t.Cleanup(func() { antigravityNowFunc = prevNow })

	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"models":{"gemini-3-flash":{},"gemini-3.1-flash-lite":{}},"webSearchModelIds":["gemini-3-flash"]}`))
	}))
	defer server.Close()
	t.Setenv("ANTIGRAVITY_MODEL_ENDPOINT_URL", server.URL)

	authDir := t.TempDir()
	store := sdkAuth.NewFileTokenStore()
	store.SetBaseDir(authDir)

	manager := coreauth.NewManager(store, nil, nil)
	svc := &Service{cfg: &config.Config{AuthDir: authDir}, coreManager: manager}
	auth := &coreauth.Auth{
		ID:       "antigravity-fresh-restart.json",
		FileName: "antigravity-fresh-restart.json",
		Provider: "antigravity",
		Attributes: map[string]string{
			coreauth.AttributePath:          filepath.Join(authDir, "antigravity-fresh-restart.json"),
			coreauth.AttributeSource:        filepath.Join(authDir, "antigravity-fresh-restart.json"),
			coreauth.AttributeSourceBackend: coreauth.AuthSourceFile,
		},
		Metadata: map[string]any{
			"type":         "antigravity",
			"access_token": "token-fresh-restart",
			"project_id":   "project-fresh-restart",
		},
	}
	auth, errRegister := manager.Register(t.Context(), auth)
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })

	// Initial startup probes once and persists capability hints with freshness metadata.
	svc.registerModelsForAuth(t.Context(), auth)
	svc.WaitAntigravityProbes()
	if calls.Load() != 1 {
		t.Fatalf("initial probe calls = %d, want 1", calls.Load())
	}
	if !GlobalModelRegistry().ClientSupportsModel(auth.ID, "gemini-3-flash") {
		t.Fatal("initial probe did not register gemini-3-flash")
	}

	// Simulate process restart 5 minutes later (well within antigravityCapabilityCacheTTL).
	nowUnix.Store(baseTime.Add(5 * time.Minute).UnixNano())
	GlobalModelRegistry().UnregisterClient(auth.ID)
	resetAntigravityCapabilityCache()

	restartedManager := coreauth.NewManager(store, nil, nil)
	if errLoad := restartedManager.Load(t.Context()); errLoad != nil {
		t.Fatal(errLoad)
	}
	loadedAuth, ok := restartedManager.GetByID(auth.ID)
	if !ok || loadedAuth == nil {
		t.Fatal("restarted manager did not load auth from disk")
	}
	restartedSvc := &Service{cfg: &config.Config{AuthDir: authDir}, coreManager: restartedManager}

	restartedSvc.registerModelsForAuth(t.Context(), loadedAuth)
	restartedSvc.WaitAntigravityProbes()

	if !GlobalModelRegistry().ClientSupportsModel(loadedAuth.ID, "gemini-3-flash") {
		t.Fatal("restarted service did not register persisted models")
	}
	if calls.Load() != 1 {
		t.Fatalf("fresh persisted hints triggered immediate restart probe: calls = %d, want 1", calls.Load())
	}

	key := restartedSvc.antigravityCapabilityKey(loadedAuth)
	antigravityCapabilityMu.RLock()
	entry := antigravityCapabilityCache[key]
	antigravityCapabilityMu.RUnlock()
	wantExpiry := baseTime.Add(antigravityCapabilityCacheTTL)
	if !entry.expiresAt.Equal(wantExpiry) {
		t.Fatalf("seeded entry.expiresAt = %v, want %v", entry.expiresAt, wantExpiry)
	}

	// Periodic refresh before expiry must still skip probing.
	restartedSvc.refreshAntigravityModels(t.Context())
	restartedSvc.WaitAntigravityProbes()
	if calls.Load() != 1 {
		t.Fatalf("refresh before expiry triggered probe: calls = %d, want 1", calls.Load())
	}

	// Advancing past TTL triggers the scheduled refresh probe.
	nowUnix.Store(wantExpiry.Add(time.Second).UnixNano())
	restartedSvc.refreshAntigravityModels(t.Context())
	restartedSvc.WaitAntigravityProbes()
	if calls.Load() != 2 {
		t.Fatalf("refresh after expiry did not probe: calls = %d, want 2", calls.Load())
	}
}

func TestAntigravityRestartRefreshesCatalogMissingDynamicDescriptors(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)
	const dynamicID = "restart-dynamic-model"
	const project = "project-restart-dynamic"
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(`{"models":{"restart-dynamic-model":{"displayName":"Dynamic Model","maxTokens":4096}}}`))
	}))
	defer server.Close()
	t.Setenv("ANTIGRAVITY_MODEL_ENDPOINT_URL", server.URL)
	cfg := &config.Config{}
	cfg.Antigravity.AICodeEndpointMode = "v1internal"
	svc := &Service{cfg: cfg}
	auth := &coreauth.Auth{ID: t.Name(), Provider: "antigravity", Metadata: map[string]any{
		"access_token": "fixture-token", "refresh_token": "fixture-grant", "project_id": project,
	}}
	now := antigravityNowFunc()
	endpoint := effectiveAntigravityV1InternalEndpoint(auth)
	route := antigravityCapabilityRouteFingerprintWithAICode(auth, antigravityModelFetchProxyURLWithConfig(auth, cfg), resolveAntigravityModelUserAgent(auth), cfg.Antigravity.AICodeEndpointMode)
	auth.Metadata[antigravityPersistedHintsMetaKey] = buildPersistedAntigravityCapabilityHintsValue(project, endpoint, antigravityModelCapabilityHints{
		ModelIDs: map[string]struct{}{dynamicID: {}}, routeFingerprint: route, grantFingerprint: coreauth.AntigravityAuthGrantFingerprint(auth),
		updatedAt: now.Add(-time.Minute), expiresAt: now.Add(time.Hour),
	})
	hints := svc.fetchAntigravityModelCapabilityHintsForAuth(t.Context(), auth)
	if calls.Load() != 1 || hints.catalogModels[dynamicID].InputTokenLimit != 4096 {
		t.Fatalf("fresh persisted IDs suppressed descriptor discovery: calls=%d descriptors=%+v", calls.Load(), hints.catalogModels)
	}
}

func TestAntigravityRegistrationEpochAdvanceReusesFreshPersistedHints(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)

	baseTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	var nowUnix atomic.Int64
	nowUnix.Store(baseTime.UnixNano())
	prevNow := antigravityNowFunc
	antigravityNowFunc = func() time.Time { return time.Unix(0, nowUnix.Load()).UTC() }
	t.Cleanup(func() { antigravityNowFunc = prevNow })

	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"models":{"gemini-3-flash":{}}}`))
	}))
	defer server.Close()
	t.Setenv("ANTIGRAVITY_MODEL_ENDPOINT_URL", server.URL)

	authDir := t.TempDir()
	store := sdkAuth.NewFileTokenStore()
	store.SetBaseDir(authDir)

	manager := coreauth.NewManager(store, nil, nil)
	svc := &Service{cfg: &config.Config{AuthDir: authDir}, coreManager: manager}
	auth := &coreauth.Auth{
		ID:       "antigravity-epoch-advance.json",
		FileName: "antigravity-epoch-advance.json",
		Provider: "antigravity",
		Attributes: map[string]string{
			coreauth.AttributePath:          filepath.Join(authDir, "antigravity-epoch-advance.json"),
			coreauth.AttributeSource:        filepath.Join(authDir, "antigravity-epoch-advance.json"),
			coreauth.AttributeSourceBackend: coreauth.AuthSourceFile,
		},
		Metadata: map[string]any{
			"type":         "antigravity",
			"access_token": "token-epoch",
			"project_id":   "project-epoch",
		},
	}
	auth, errRegister := manager.Register(t.Context(), auth)
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })

	svc.registerModelsForAuth(t.Context(), auth)
	svc.WaitAntigravityProbes()
	if calls.Load() != 1 {
		t.Fatalf("initial probe calls = %d, want 1", calls.Load())
	}
	initialEpoch := auth.RegistrationEpoch

	// Manager.Load advances RegistrationEpoch across retained auths, invalidating the old cache key.
	nowUnix.Store(baseTime.Add(10 * time.Minute).UnixNano())
	if errLoad := manager.Load(t.Context()); errLoad != nil {
		t.Fatal(errLoad)
	}
	reloaded, ok := manager.GetByID(auth.ID)
	if !ok || reloaded == nil {
		t.Fatal("reloaded auth missing after Manager.Load")
	}
	if reloaded.RegistrationEpoch <= initialEpoch {
		t.Fatalf("RegistrationEpoch = %d, want > %d", reloaded.RegistrationEpoch, initialEpoch)
	}

	svc.registerModelsForAuth(t.Context(), reloaded)
	svc.WaitAntigravityProbes()
	if calls.Load() != 1 {
		t.Fatalf("RegistrationEpoch advance triggered probe burst: calls = %d, want 1", calls.Load())
	}
	if !GlobalModelRegistry().ClientSupportsModel(reloaded.ID, "gemini-3-flash") {
		t.Fatal("reloaded auth missing gemini-3-flash")
	}
}

func TestAntigravitySeededPersistedHintsClampsExpiryAndHandlesLegacyMetadata(t *testing.T) {
	baseTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	currentRouteFP := sdkAuth.AntigravityCapabilityRouteFingerprint("", antigravityModelUserAgent())

	cases := []struct {
		name      string
		persisted map[string]any
		wantExp   time.Time
		wantCalls int32
	}{
		{
			name: "far future expires_at is clamped to antigravityCapabilityCacheTTL",
			persisted: map[string]any{
				"project_id":        "project-clamp",
				"endpoint":          "https://clamp.invalid",
				"model_ids":         []any{"gemini-3-flash"},
				"route_fingerprint": currentRouteFP,
				"expires_at":        baseTime.Add(48 * time.Hour).Format(time.RFC3339),
			},
			wantExp:   baseTime.Add(antigravityCapabilityCacheTTL),
			wantCalls: 0,
		},
		{
			name: "expires_at beyond updated_at plus TTL is capped by updated_at plus TTL",
			persisted: map[string]any{
				"project_id":        "project-clamp",
				"endpoint":          "https://clamp.invalid",
				"model_ids":         []any{"gemini-3-flash"},
				"route_fingerprint": currentRouteFP,
				"updated_at":        baseTime.Add(-2 * time.Hour).Format(time.RFC3339),
				"expires_at":        baseTime.Add(10 * time.Hour).Format(time.RFC3339),
			},
			wantExp:   baseTime.Add(-2 * time.Hour).Add(antigravityCapabilityCacheTTL),
			wantCalls: 0,
		},
		{
			name: "updated_at without expires_at derives expiry from TTL",
			persisted: map[string]any{
				"project_id":        "project-clamp",
				"endpoint":          "https://clamp.invalid",
				"model_ids":         []any{"gemini-3-flash"},
				"route_fingerprint": currentRouteFP,
				"updated_at":        baseTime.Add(-30 * time.Minute).Format(time.RFC3339),
			},
			wantExp:   baseTime.Add(-30 * time.Minute).Add(antigravityCapabilityCacheTTL),
			wantCalls: 0,
		},
		{
			name: "legacy persisted metadata without timestamps cannot authorize models",
			persisted: map[string]any{
				"project_id": "project-clamp",
				"endpoint":   "https://clamp.invalid",
				"model_ids":  []any{"gemini-3-flash"},
			},
			wantExp:   time.Time{},
			wantCalls: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetAntigravityCapabilityCache()
			t.Cleanup(resetAntigravityCapabilityCache)

			prevNow := antigravityNowFunc
			antigravityNowFunc = func() time.Time { return baseTime }
			t.Cleanup(func() { antigravityNowFunc = prevNow })

			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"models":{"gemini-3-flash":{}}}`))
			}))
			defer server.Close()

			tc.persisted["endpoint"] = server.URL
			tc.persisted["grant_fingerprint"] = coreauth.AntigravityCredentialGrantFingerprint("", "token-clamp")
			svc := &Service{cfg: &config.Config{}}
			auth := &coreauth.Auth{
				ID:         "antigravity-clamp.json",
				Provider:   "antigravity",
				Attributes: map[string]string{"base_url": server.URL},
				Metadata: map[string]any{
					"access_token":                   "token-clamp",
					"project_id":                     "project-clamp",
					antigravityPersistedHintsMetaKey: tc.persisted,
				},
			}

			seededHints := svc.cachedAntigravityHints(auth)
			if _, seeded := seededHints.ModelIDs["gemini-3-flash"]; seeded != (tc.wantCalls == 0) {
				t.Fatalf("unexpected pre-probe catalog: %+v", seededHints)
			}
			key := svc.antigravityCapabilityKey(auth)
			antigravityCapabilityMu.RLock()
			entry := antigravityCapabilityCache[key]
			antigravityCapabilityMu.RUnlock()
			if !entry.expiresAt.Equal(tc.wantExp) {
				t.Fatalf("seeded entry.expiresAt = %v, want %v", entry.expiresAt, tc.wantExp)
			}

			verified := svc.fetchAntigravityModelCapabilityHintsForAuth(t.Context(), auth)
			if _, ok := verified.ModelIDs["gemini-3-flash"]; !ok {
				t.Fatal("expected the authorized probe or fresh cache to supply gemini-3-flash")
			}
			if calls.Load() != tc.wantCalls {
				t.Fatalf("fetch calls = %d, want %d", calls.Load(), tc.wantCalls)
			}
		})
	}
}

func TestAntigravityProxyChangeReprobesWithoutRestoringAnotherRoute(t *testing.T) {
	t.Setenv("ANTIGRAVITY_MODEL_ENDPOINT_URL", "http://127.0.0.1:1")
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)

	baseTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	var nowUnix atomic.Int64
	nowUnix.Store(baseTime.UnixNano())
	prevNow := antigravityNowFunc
	antigravityNowFunc = func() time.Time { return time.Unix(0, nowUnix.Load()).UTC() }
	t.Cleanup(func() { antigravityNowFunc = prevNow })

	var callsA, callsB atomic.Int32
	var statusB atomic.Int32
	statusB.Store(http.StatusServiceUnavailable)

	proxyA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callsA.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"models":{"gemini-3-flash":{}}}`))
	}))
	defer proxyA.Close()

	proxyB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callsB.Add(1)
		status := int(statusB.Load())
		w.WriteHeader(status)
		if status == http.StatusOK {
			_, _ = w.Write([]byte(`{"models":{"gemini-3.1-flash-lite":{}}}`))
		}
	}))
	defer proxyB.Close()

	authDir := t.TempDir()
	store := sdkAuth.NewFileTokenStore()
	store.SetBaseDir(authDir)

	manager := coreauth.NewManager(store, nil, nil)
	svc := &Service{cfg: &config.Config{AuthDir: authDir}, coreManager: manager}
	auth := &coreauth.Auth{
		ID:       "antigravity-proxy-switch.json",
		FileName: "antigravity-proxy-switch.json",
		Provider: "antigravity",
		ProxyURL: proxyA.URL,
		Attributes: map[string]string{
			coreauth.AttributePath:          filepath.Join(authDir, "antigravity-proxy-switch.json"),
			coreauth.AttributeSource:        filepath.Join(authDir, "antigravity-proxy-switch.json"),
			coreauth.AttributeSourceBackend: coreauth.AuthSourceFile,
		},
		Metadata: map[string]any{
			"type":         "antigravity",
			"access_token": "token-proxy-switch",
			"project_id":   "project-proxy-switch",
		},
	}
	auth, errRegister := manager.Register(t.Context(), auth)
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })

	// Initial probe through proxy A succeeds and persists hints.
	svc.registerModelsForAuth(t.Context(), auth)
	svc.WaitAntigravityProbes()
	if callsA.Load() != 1 || callsB.Load() != 0 {
		t.Fatalf("initial probe counts: proxyA=%d proxyB=%d, want 1 and 0", callsA.Load(), callsB.Load())
	}
	if !GlobalModelRegistry().ClientSupportsModel(auth.ID, "gemini-3-flash") {
		t.Fatal("initial probe via proxy A did not register gemini-3-flash")
	}

	// Switching proxy to proxy B within TTL must NOT treat proxy A's persisted hints as fresh.
	// A transient failure on proxy B cannot restore proxy A's catalog.
	nowUnix.Store(baseTime.Add(5 * time.Minute).UnixNano())
	updatedAuth, ok := manager.GetByID(auth.ID)
	if !ok || updatedAuth == nil {
		t.Fatal("auth missing before proxy switch")
	}
	updatedAuth = updatedAuth.Clone()
	updatedAuth.ProxyURL = proxyB.URL
	updatedAuth, errUpdate := manager.Update(t.Context(), updatedAuth)
	if errUpdate != nil {
		t.Fatal(errUpdate)
	}

	svc.registerModelsForAuth(t.Context(), updatedAuth)
	svc.WaitAntigravityProbes()
	if callsB.Load() != 1 {
		t.Fatalf("proxy switch to proxy B did not probe new route: proxyA=%d proxyB=%d", callsA.Load(), callsB.Load())
	}
	if GlobalModelRegistry().ClientSupportsModel(updatedAuth.ID, "gemini-3-flash") {
		t.Fatal("failed proxy B probe restored a different route's catalog")
	}
	keyB := svc.antigravityCapabilityKey(updatedAuth)
	antigravityCapabilityMu.RLock()
	entryB := antigravityCapabilityCache[keyB]
	antigravityCapabilityMu.RUnlock()
	if !entryB.expiresAt.IsZero() {
		t.Fatalf("proxy A persisted hints marked fresh for proxy B: expiresAt=%v", entryB.expiresAt)
	}

	// Once proxy B recovers and backoff elapses, the new route's catalog replaces the fallback.
	statusB.Store(http.StatusOK)
	nowUnix.Store(baseTime.Add(10 * time.Minute).UnixNano())
	svc.refreshAntigravityModels(t.Context())
	svc.WaitAntigravityProbes()
	if callsB.Load() != 2 {
		t.Fatalf("proxy B recovery probe count = %d, want 2", callsB.Load())
	}
	if !GlobalModelRegistry().ClientSupportsModel(updatedAuth.ID, "gemini-3.1-flash-lite") {
		t.Fatal("proxy B catalog did not register gemini-3.1-flash-lite")
	}
	if GlobalModelRegistry().ClientSupportsModel(updatedAuth.ID, "gemini-3-flash") {
		t.Fatal("stale proxy A model remained registered after proxy B probe succeeded")
	}

	// Restarting with proxy B still configured reuses proxy B's fresh persisted hints with 0 probes.
	nowUnix.Store(baseTime.Add(15 * time.Minute).UnixNano())
	GlobalModelRegistry().UnregisterClient(updatedAuth.ID)
	resetAntigravityCapabilityCache()
	restartedManager := coreauth.NewManager(store, nil, nil)
	if errLoad := restartedManager.Load(t.Context()); errLoad != nil {
		t.Fatal(errLoad)
	}
	reloaded, ok := restartedManager.GetByID(auth.ID)
	if !ok || reloaded == nil {
		t.Fatal("reloaded auth missing after restart")
	}
	reloaded = reloaded.Clone()
	reloaded.ProxyURL = proxyB.URL
	reloaded, errUpdate = restartedManager.Update(t.Context(), reloaded)
	if errUpdate != nil {
		t.Fatal(errUpdate)
	}
	restartedSvc := &Service{cfg: &config.Config{AuthDir: authDir}, coreManager: restartedManager}
	restartedSvc.registerModelsForAuth(t.Context(), reloaded)
	restartedSvc.WaitAntigravityProbes()
	if callsB.Load() != 2 {
		t.Fatalf("restart on unchanged proxy B triggered probe: proxyB=%d, want 2", callsB.Load())
	}
	if !GlobalModelRegistry().ClientSupportsModel(reloaded.ID, "gemini-3.1-flash-lite") {
		t.Fatal("restarted service on proxy B missing persisted gemini-3.1-flash-lite")
	}
}

func TestAntigravityAuthUpdateWithSkipPersistStillPersistsHintsAcrossRestart(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"models":{"gemini-3-flash":{}}}`))
	}))
	defer server.Close()
	t.Setenv("ANTIGRAVITY_MODEL_ENDPOINT_URL", server.URL)

	authDir := t.TempDir()
	authPath := filepath.Join(authDir, "antigravity-watcher.json")
	initialJSON := fmt.Sprintf(`{"type":"antigravity","access_token":"token-watcher","project_id":"project-watcher","base_url":%q}`, server.URL)
	if errWrite := os.WriteFile(authPath, []byte(initialJSON), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}

	store := sdkAuth.NewFileTokenStore()
	store.SetBaseDir(authDir)
	manager := coreauth.NewManager(store, nil, nil)
	svc := &Service{cfg: &config.Config{AuthDir: authDir}, coreManager: manager}
	auth := &coreauth.Auth{
		ID:       "antigravity-watcher.json",
		FileName: "antigravity-watcher.json",
		Provider: "antigravity",
		Attributes: map[string]string{
			"base_url":                      server.URL,
			coreauth.AttributePath:          authPath,
			coreauth.AttributeSource:        authPath,
			coreauth.AttributeSourceBackend: coreauth.AuthSourceFile,
		},
		Metadata: map[string]any{
			"type":         "antigravity",
			"access_token": "token-watcher",
			"project_id":   "project-watcher",
		},
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })

	// Exercise the real consumeAuthUpdates / runtimeAuthSyncHook path which wraps ctx with WithSkipPersist.
	svc.handleAuthUpdate(coreauth.WithSkipPersist(t.Context()), watcher.AuthUpdate{
		Action: watcher.AuthUpdateActionAdd,
		ID:     auth.ID,
		Auth:   auth,
	})
	svc.WaitAntigravityProbes()
	if !GlobalModelRegistry().ClientSupportsModel(auth.ID, "gemini-3-flash") {
		t.Fatal("initial watcher auth update did not register gemini-3-flash")
	}

	// Simulate restart and verify hints were written to disk despite WithSkipPersist on the auth update.
	GlobalModelRegistry().UnregisterClient(auth.ID)
	resetAntigravityCapabilityCache()
	restartedManager := coreauth.NewManager(store, nil, nil)
	if errLoad := restartedManager.Load(t.Context()); errLoad != nil {
		t.Fatal(errLoad)
	}
	loadedAuth, ok := restartedManager.GetByID(auth.ID)
	if !ok || loadedAuth == nil {
		t.Fatal("restarted manager did not load auth")
	}
	restartedSvc := &Service{cfg: &config.Config{AuthDir: authDir}, coreManager: restartedManager}
	if hints := restartedSvc.cachedAntigravityHints(loadedAuth); hints.ModelIDs == nil {
		t.Fatal("expected capability hints to be persisted to disk when auth was registered via WithSkipPersist")
	}
}

type flakyAntigravityHintStore struct {
	*sdkAuth.FileTokenStore
	saveMu           sync.Mutex
	failSaves        atomic.Bool
	blockFirst       atomic.Bool
	blockAll         atomic.Bool
	ignoreCtxOnBlock atomic.Bool
	firstSaveIn      chan struct{}
	saveEntered      chan string
	releaseSave      chan struct{}
	remoteMu         sync.Mutex
	remoteFiles      map[string][]byte
}

func (s *flakyAntigravityHintStore) Save(ctx context.Context, auth *coreauth.Auth) (string, error) {
	if s.blockAll.Load() && s.saveEntered != nil && auth != nil {
		s.saveEntered <- auth.ID
	}
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	path, errSave := s.FileTokenStore.Save(ctx, auth)
	if errSave != nil {
		return "", errSave
	}
	if s.blockFirst.CompareAndSwap(true, false) {
		close(s.firstSaveIn)
		if s.ignoreCtxOnBlock.Load() {
			<-s.releaseSave
		} else {
			select {
			case <-s.releaseSave:
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
	}
	if s.blockAll.Load() {
		if s.ignoreCtxOnBlock.Load() {
			<-s.releaseSave
		} else {
			select {
			case <-s.releaseSave:
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
	}
	if s.failSaves.Load() {
		return "", fmt.Errorf("simulated remote store write failure")
	}
	if path != "" {
		if data, errRead := os.ReadFile(path); errRead == nil {
			s.remoteMu.Lock()
			if s.remoteFiles == nil {
				s.remoteFiles = make(map[string][]byte)
			}
			s.remoteFiles[path] = data
			s.remoteMu.Unlock()
		}
	}
	return path, nil
}

func (s *flakyAntigravityHintStore) restoreRemoteToDisk() error {
	s.remoteMu.Lock()
	defer s.remoteMu.Unlock()
	for path, data := range s.remoteFiles {
		if errWrite := os.WriteFile(path, data, 0o600); errWrite != nil {
			return errWrite
		}
	}
	return nil
}

func TestAntigravityPersistedHintsFencesStaleRevision(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)

	authDir := t.TempDir()
	baseStore := sdkAuth.NewFileTokenStore()
	baseStore.SetBaseDir(authDir)
	store := &flakyAntigravityHintStore{
		FileTokenStore: baseStore,
		firstSaveIn:    make(chan struct{}),
		releaseSave:    make(chan struct{}),
	}

	t.Setenv("ANTIGRAVITY_MODEL_ENDPOINT_URL", "https://daily.invalid")
	manager := coreauth.NewManager(store, nil, nil)
	svc := &Service{cfg: &config.Config{AuthDir: authDir}, coreManager: manager}
	auth := &coreauth.Auth{
		ID:       "antigravity-fence-persist.json",
		FileName: "antigravity-fence-persist.json",
		Provider: "antigravity",
		Attributes: map[string]string{
			coreauth.AttributePath:          filepath.Join(authDir, "antigravity-fence-persist.json"),
			coreauth.AttributeSource:        filepath.Join(authDir, "antigravity-fence-persist.json"),
			coreauth.AttributeSourceBackend: coreauth.AuthSourceFile,
		},
		Metadata: map[string]any{
			"type":         "antigravity",
			"access_token": "token-fence-persist",
			"project_id":   "project-fence-persist",
		},
	}
	auth, errRegister := manager.Register(t.Context(), auth)
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })

	key := svc.antigravityCapabilityKey(auth)
	verifiedAt := antigravityNowFunc()
	route := sdkAuth.AntigravityCapabilityRouteFingerprint("", antigravityModelUserAgent())
	oldHints := antigravityModelCapabilityHints{
		ModelIDs: map[string]struct{}{"gemini-3-flash": {}},
		revision: 1, updatedAt: verifiedAt, expiresAt: verifiedAt.Add(antigravityCapabilityCacheTTL), routeFingerprint: route,
	}
	newHints := antigravityModelCapabilityHints{
		ModelIDs: map[string]struct{}{"gemini-3.1-flash-lite": {}},
		revision: 2, updatedAt: verifiedAt, expiresAt: verifiedAt.Add(antigravityCapabilityCacheTTL), routeFingerprint: route,
	}

	// Revision 1 starts persisting first and blocks inside Store.Save.
	antigravityCapabilityMu.Lock()
	antigravityCapabilityCache[key] = antigravityCapabilityCacheEntry{
		hints:     oldHints.clone(),
		expiresAt: time.Now().Add(antigravityCapabilityCacheTTL),
	}
	antigravityCapabilityMu.Unlock()
	store.blockFirst.Store(true)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		svc.persistAntigravityCapabilityHints(t.Context(), auth, key, "https://daily.invalid", oldHints)
	}()
	<-store.firstSaveIn

	// Revision 2 publishes to the cache while revision 1 is stalled in Store.Save.
	antigravityCapabilityMu.Lock()
	antigravityCapabilityCache[key] = antigravityCapabilityCacheEntry{
		hints:     newHints.clone(),
		expiresAt: time.Now().Add(antigravityCapabilityCacheTTL),
	}
	antigravityCapabilityMu.Unlock()
	go func() {
		defer wg.Done()
		svc.persistAntigravityCapabilityHints(t.Context(), auth, key, "https://daily.invalid", newHints)
	}()
	close(store.releaseSave)
	wg.Wait()

	// A delayed caller from revision 1 also attempts to persist afterward.
	svc.persistAntigravityCapabilityHints(t.Context(), auth, key, "https://daily.invalid", oldHints)

	resetAntigravityCapabilityCache()
	restartedManager := coreauth.NewManager(baseStore, nil, nil)
	if errLoad := restartedManager.Load(t.Context()); errLoad != nil {
		t.Fatal(errLoad)
	}
	loadedAuth, _ := restartedManager.GetByID(auth.ID)
	restartedSvc := &Service{cfg: &config.Config{AuthDir: authDir}, coreManager: restartedManager}
	hints := restartedSvc.cachedAntigravityHints(loadedAuth)
	if _, ok := hints.ModelIDs["gemini-3.1-flash-lite"]; !ok || len(hints.ModelIDs) != 1 {
		t.Fatalf("stale revision overwrote newer persisted hints: got %v", hints.ModelIDs)
	}
}

func TestAntigravityPersistedHintsRetriesAfterTransientStoreFailure(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"models":{"gemini-3-flash":{}}}`))
	}))
	defer server.Close()
	t.Setenv("ANTIGRAVITY_MODEL_ENDPOINT_URL", server.URL)

	authDir := t.TempDir()
	baseStore := sdkAuth.NewFileTokenStore()
	baseStore.SetBaseDir(authDir)
	store := &flakyAntigravityHintStore{FileTokenStore: baseStore}

	manager := coreauth.NewManager(store, nil, nil)
	svc := &Service{cfg: &config.Config{AuthDir: authDir}, coreManager: manager}
	auth := &coreauth.Auth{
		ID:       "antigravity-retry-persist.json",
		FileName: "antigravity-retry-persist.json",
		Provider: "antigravity",
		Attributes: map[string]string{
			"base_url":                      server.URL,
			coreauth.AttributePath:          filepath.Join(authDir, "antigravity-retry-persist.json"),
			coreauth.AttributeSource:        filepath.Join(authDir, "antigravity-retry-persist.json"),
			coreauth.AttributeSourceBackend: coreauth.AuthSourceFile,
		},
		Metadata: map[string]any{
			"type":         "antigravity",
			"access_token": "token-retry-persist",
			"project_id":   "project-retry-persist",
		},
	}
	auth, errRegister := manager.Register(t.Context(), auth)
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })

	// Fail store writes during the initial probe.
	store.failSaves.Store(true)
	svc.registerModelsForAuth(t.Context(), auth)
	svc.WaitAntigravityProbes()

	// Restore store and run a refresh/registration pass with the same cached hints.
	store.failSaves.Store(false)
	svc.refreshAntigravityModels(t.Context())
	svc.WaitAntigravityProbes()

	// Simulate remote-backed restart (e.g. Postgres/ObjectStore resetting local spool from remote)
	// and verify hints were persisted to remote once store recovered.
	if errRemove := os.RemoveAll(authDir); errRemove != nil {
		t.Fatal(errRemove)
	}
	if errMkdir := os.MkdirAll(authDir, 0o700); errMkdir != nil {
		t.Fatal(errMkdir)
	}
	if errRestore := store.restoreRemoteToDisk(); errRestore != nil {
		t.Fatal(errRestore)
	}
	GlobalModelRegistry().UnregisterClient(auth.ID)
	resetAntigravityCapabilityCache()
	restartedManager := coreauth.NewManager(baseStore, nil, nil)
	if errLoad := restartedManager.Load(t.Context()); errLoad != nil {
		t.Fatal(errLoad)
	}
	loadedAuth, _ := restartedManager.GetByID(auth.ID)
	restartedSvc := &Service{cfg: &config.Config{AuthDir: authDir}, coreManager: restartedManager}
	if hints := restartedSvc.cachedAntigravityHints(loadedAuth); hints.ModelIDs == nil {
		t.Fatal("expected identical hints to be persisted after transient store failure recovered")
	}
}

func TestAntigravityBlockedHintPersistenceDoesNotBlockPublicationOrOtherAccounts(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)

	var authAModel atomic.Value
	authAModel.Store("gemini-3-flash")
	authBProbed := make(chan struct{}, 2)
	authARefreshed := make(chan struct{}, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer token-slow-b" {
			_, _ = w.Write([]byte(`{"models":{"gemini-3-flash":{}}}`))
			authBProbed <- struct{}{}
			// Hold the response briefly after the server-side signal so the client
			// deterministically receives and publishes it well after authBProbed
			// fires; waiting only on that signal would race the probe result
			// against later authB updates.
			time.Sleep(200 * time.Millisecond)
			return
		}
		model := authAModel.Load().(string)
		_, _ = fmt.Fprintf(w, `{"models":{%q:{}}}`, model)
		if model == "gemini-3.1-flash-lite" {
			authARefreshed <- struct{}{}
		}
	}))
	defer server.Close()

	authDir := t.TempDir()
	baseStore := sdkAuth.NewFileTokenStore()
	baseStore.SetBaseDir(authDir)
	store := &flakyAntigravityHintStore{
		FileTokenStore: baseStore,
		firstSaveIn:    make(chan struct{}),
		saveEntered:    make(chan string, 8),
		releaseSave:    make(chan struct{}),
	}

	lifetime, cancelLifetime := context.WithCancel(t.Context())
	defer cancelLifetime()
	manager := coreauth.NewManager(store, nil, nil)
	svc := &Service{cfg: &config.Config{AuthDir: authDir}, coreManager: manager, antigravityContext: lifetime}

	authA := &coreauth.Auth{
		ID:       "antigravity-slow-save-a.json",
		FileName: "antigravity-slow-save-a.json",
		Provider: "antigravity",
		Attributes: map[string]string{
			"base_url":                      server.URL,
			coreauth.AttributePath:          filepath.Join(authDir, "antigravity-slow-save-a.json"),
			coreauth.AttributeSource:        filepath.Join(authDir, "antigravity-slow-save-a.json"),
			coreauth.AttributeSourceBackend: coreauth.AuthSourceFile,
		},
		Metadata: map[string]any{
			"type":         "antigravity",
			"access_token": "token-slow-a",
			"project_id":   "project-slow-a",
		},
	}
	authB := &coreauth.Auth{
		ID:       "antigravity-slow-save-b.json",
		FileName: "antigravity-slow-save-b.json",
		Provider: "antigravity",
		Attributes: map[string]string{
			"base_url":                      server.URL,
			coreauth.AttributePath:          filepath.Join(authDir, "antigravity-slow-save-b.json"),
			coreauth.AttributeSource:        filepath.Join(authDir, "antigravity-slow-save-b.json"),
			coreauth.AttributeSourceBackend: coreauth.AuthSourceFile,
		},
		Metadata: map[string]any{
			"type":         "antigravity",
			"access_token": "token-slow-b",
			"project_id":   "project-slow-b",
		},
	}
	authA, _ = manager.Register(t.Context(), authA)
	authB, _ = manager.Register(t.Context(), authB)
	t.Cleanup(func() {
		GlobalModelRegistry().UnregisterClient(authA.ID)
		GlobalModelRegistry().UnregisterClient(authB.ID)
	})

	// Block all subsequent store Save calls (holding store-wide saveMu).
	store.blockAll.Store(true)
	svc.registerModelsForAuth(t.Context(), authA)
	if got := <-store.saveEntered; got != authA.ID {
		t.Fatalf("first saveEntered = %q, want %q", got, authA.ID)
	}

	// Even while authA's metadata persistence is blocked in Store.Save, its models must already be published.
	if !GlobalModelRegistry().ClientSupportsModel(authA.ID, "gemini-3-flash") {
		cancelLifetime()
		svc.WaitAntigravityProbes()
		t.Fatal("blocked metadata persistence delayed model publication to registry")
	}

	// Refreshing models must not block on authA's stalled persistence, must still publish authB,
	// and must allow authA to run a subsequent probe when its cache expires.
	keyA := svc.antigravityCapabilityKey(authA)
	antigravityCapabilityMu.Lock()
	entryA := antigravityCapabilityCache[keyA]
	entryA.expiresAt = time.Time{}
	antigravityCapabilityCache[keyA] = entryA
	antigravityCapabilityMu.Unlock()
	authAModel.Store("gemini-3.1-flash-lite")

	svc.refreshAntigravityModels(t.Context())
	select {
	case <-authBProbed:
	case <-time.After(time.Second):
		cancelLifetime()
		svc.WaitAntigravityProbes()
		t.Fatal("stalled persistence on authA blocked authB probe")
	}
	select {
	case <-authARefreshed:
	case <-time.After(time.Second):
		cancelLifetime()
		svc.WaitAntigravityProbes()
		t.Fatal("stalled persistence on authA blocked subsequent probe for authA")
	}
	// authBProbed only proves the handler wrote the response; the probe may not
	// have parsed it or published the catalog yet. Wait for actual registry
	// publication before any authB update below, otherwise that update changes
	// authB's model settings and correctly discards the late probe result.
	waitForAntigravityClientModel(t, authB.ID, "gemini-3-flash")
	// Wait for authA's refreshed persistence to preempt authA's first Save and enter Save
	// (which happens after applyAntigravityModelHints published authA's updated catalog).
	select {
	case <-store.saveEntered:
	case <-time.After(time.Second):
		cancelLifetime()
		svc.WaitAntigravityProbes()
		t.Fatal("subsequent persistence task did not start after registry publication")
	}
	// While authA's background Save is blocked holding store.saveMu, a normal persisting
	// foreground Update on authB must preempt authA's background Save and succeed.
	store.blockAll.Store(false)
	updateBDone := make(chan error, 1)
	go func() {
		updatedB := authB.Clone()
		updatedB.Prefix = "b-prefix"
		_, errUpdateB := manager.Update(t.Context(), updatedB)
		updateBDone <- errUpdateB
	}()
	select {
	case errUpdateB := <-updateBDone:
		if errUpdateB != nil {
			cancelLifetime()
			svc.WaitAntigravityProbes()
			t.Fatal(errUpdateB)
		}
	case <-time.After(time.Second):
		cancelLifetime()
		svc.WaitAntigravityProbes()
		t.Fatal("persisting Update on authB blocked while store Save was stalled on authA")
	}
	// Also verify that if a store ignores context cancellation during a background Save on authA,
	// a foreground persisting Update on authB still honors its own context cancellation.
	svc.WaitAntigravityProbes()
	store.firstSaveIn = make(chan struct{})
	store.releaseSave = make(chan struct{})
	store.ignoreCtxOnBlock.Store(true)
	store.blockFirst.Store(true)
	newerHintsA := antigravityModelCapabilityHints{
		ModelIDs: map[string]struct{}{"gemini-3-flash": {}},
		revision: 99,
	}
	antigravityCapabilityMu.Lock()
	antigravityCapabilityCache[keyA] = antigravityCapabilityCacheEntry{
		hints:     newerHintsA.clone(),
		expiresAt: time.Now().Add(antigravityCapabilityCacheTTL),
	}
	antigravityCapabilityMu.Unlock()
	svc.queueAntigravityHintPersistence(t.Context(), authA, keyA, server.URL, newerHintsA)
	<-store.firstSaveIn

	ctxB, cancelB := context.WithCancel(t.Context())
	canceledUpdateBDone := make(chan error, 1)
	go func() {
		currentB, _ := manager.GetByID(authB.ID)
		nextB := currentB.Clone()
		nextB.Prefix = "b-prefix-2"
		_, errUpdate := manager.Update(ctxB, nextB)
		canceledUpdateBDone <- errUpdate
	}()
	cancelB()
	select {
	case <-canceledUpdateBDone:
	case <-time.After(time.Second):
		close(store.releaseSave)
		cancelLifetime()
		svc.WaitAntigravityProbes()
		t.Fatal("canceled foreground Update on authB remained stuck on authA's uncancelable store Save")
	}
	close(store.releaseSave)
	if !GlobalModelRegistry().ClientSupportsModel(authB.ID, "gemini-3-flash") {
		cancelLifetime()
		svc.WaitAntigravityProbes()
		t.Fatal("authB models were not published while authA persistence was stalled")
	}
	if !GlobalModelRegistry().ClientSupportsModel(authA.ID, "gemini-3.1-flash-lite") {
		cancelLifetime()
		svc.WaitAntigravityProbes()
		t.Fatal("authA updated models were not published while authA initial persistence was stalled")
	}

	// Canceling service lifetime must unblock the stalled persistence without closing releaseSave.
	cancelLifetime()
	doneWait := make(chan struct{})
	go func() {
		defer close(doneWait)
		svc.WaitAntigravityProbes()
	}()
	select {
	case <-doneWait:
	case <-time.After(time.Second):
		close(store.releaseSave)
		t.Fatal("service context cancellation did not cancel blocked metadata persistence")
	}
}

func TestAntigravityConcurrentAuthUpdatePreservesBothNewTokenAndPersistedHints(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"models":{"gemini-3-flash":{}}}`))
	}))
	defer server.Close()
	t.Setenv("ANTIGRAVITY_MODEL_ENDPOINT_URL", server.URL)

	authDir := t.TempDir()
	baseStore := sdkAuth.NewFileTokenStore()
	baseStore.SetBaseDir(authDir)
	store := &flakyAntigravityHintStore{
		FileTokenStore: baseStore,
		firstSaveIn:    make(chan struct{}),
		releaseSave:    make(chan struct{}),
	}

	manager := coreauth.NewManager(store, nil, nil)
	svc := &Service{cfg: &config.Config{AuthDir: authDir}, coreManager: manager}
	auth := &coreauth.Auth{
		ID:       "antigravity-concurrent-update.json",
		FileName: "antigravity-concurrent-update.json",
		Provider: "antigravity",
		Attributes: map[string]string{
			"base_url":                      server.URL,
			coreauth.AttributePath:          filepath.Join(authDir, "antigravity-concurrent-update.json"),
			coreauth.AttributeSource:        filepath.Join(authDir, "antigravity-concurrent-update.json"),
			coreauth.AttributeSourceBackend: coreauth.AuthSourceFile,
		},
		Metadata: map[string]any{
			"type":          "antigravity",
			"access_token":  "initial-token",
			"refresh_token": "refresh-concurrent",
			"project_id":    "project-concurrent",
		},
	}
	auth, errRegister := manager.Register(t.Context(), auth)
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })

	// Capture a pre-probe auth snapshot before hints are persisted.
	staleSnapshot := auth.Clone()

	// 1. Interleave an active Update (saving rotated-token-1) with concurrent hint persistence.
	store.blockFirst.Store(true)
	staleSnapshot.Metadata["access_token"] = "rotated-token-1"
	updateDone := make(chan error, 1)
	go func() {
		_, errUpdate := manager.Update(t.Context(), staleSnapshot)
		updateDone <- errUpdate
	}()
	<-store.firstSaveIn

	key := svc.antigravityCapabilityKey(auth)
	verifiedAt := antigravityNowFunc()
	route := sdkAuth.AntigravityCapabilityRouteFingerprint("", antigravityModelUserAgent())
	hints := antigravityModelCapabilityHints{
		ModelIDs: map[string]struct{}{"gemini-3-flash": {}},
		revision: 1, updatedAt: verifiedAt, expiresAt: verifiedAt.Add(antigravityCapabilityCacheTTL), routeFingerprint: route,
	}
	antigravityCapabilityMu.Lock()
	antigravityCapabilityCache[key] = antigravityCapabilityCacheEntry{
		hints:     hints.clone(),
		expiresAt: time.Now().Add(antigravityCapabilityCacheTTL),
	}
	antigravityCapabilityMu.Unlock()

	persistDone := make(chan struct{})
	go func() {
		defer close(persistDone)
		svc.persistAntigravityCapabilityHints(t.Context(), auth, key, server.URL, hints)
	}()
	close(store.releaseSave)
	if errUpdate := <-updateDone; errUpdate != nil {
		t.Fatal(errUpdate)
	}
	<-persistDone
	svc.WaitAntigravityProbes()

	// 2. Capture a snapshot that already contains version 1 hints ("gemini-3-flash"),
	// then persist version 2 hints ("gemini-3-flash", "gemini-3.1-flash-lite") while blocked,
	// and trigger manager.Update with the version-1 snapshot to preempt and then retry version 2.
	snapshotWithOldHints, _ := manager.GetByID(auth.ID)
	snapshotWithOldHints = snapshotWithOldHints.Clone()
	snapshotWithOldHints.Metadata["access_token"] = "rotated-token-2"

	store.firstSaveIn = make(chan struct{})
	store.releaseSave = make(chan struct{})
	store.blockFirst.Store(true)

	newerHints := antigravityModelCapabilityHints{
		ModelIDs: map[string]struct{}{
			"gemini-3-flash":        {},
			"gemini-3.1-flash-lite": {},
		},
		revision: 2, updatedAt: verifiedAt, expiresAt: verifiedAt.Add(antigravityCapabilityCacheTTL), routeFingerprint: route,
	}
	antigravityCapabilityMu.Lock()
	antigravityCapabilityCache[key] = antigravityCapabilityCacheEntry{
		hints:             newerHints.clone(),
		persistedRevision: 1,
		expiresAt:         time.Now().Add(antigravityCapabilityCacheTTL),
	}
	antigravityCapabilityMu.Unlock()

	svc.queueAntigravityHintPersistence(t.Context(), auth, key, server.URL, newerHints)
	<-store.firstSaveIn

	// Update must preempt the blocked hint persistence without closing store.releaseSave,
	// and the preempted persistence must re-queue and save version 2 hints.
	if _, errUpdate := manager.Update(t.Context(), snapshotWithOldHints); errUpdate != nil {
		t.Fatal(errUpdate)
	}
	svc.WaitAntigravityProbes()

	// A subsequent Update carrying version-1 hints in its snapshot must also preserve version 2 hints.
	snapshotWithOldHints.Metadata["access_token"] = "rotated-token-2"
	if _, errUpdate := manager.Update(t.Context(), snapshotWithOldHints); errUpdate != nil {
		t.Fatal(errUpdate)
	}

	// Simulate restart and verify both rotated-token-2 and version 2 hints survived on disk.
	GlobalModelRegistry().UnregisterClient(auth.ID)
	resetAntigravityCapabilityCache()
	restartedManager := coreauth.NewManager(baseStore, nil, nil)
	if errLoad := restartedManager.Load(t.Context()); errLoad != nil {
		t.Fatal(errLoad)
	}
	loadedAuth, ok := restartedManager.GetByID(auth.ID)
	if !ok || loadedAuth == nil {
		t.Fatal("restarted manager did not load auth")
	}
	if gotToken, _ := loadedAuth.Metadata["access_token"].(string); gotToken != "rotated-token-2" {
		t.Fatalf("loaded access_token = %q, want rotated-token-2", gotToken)
	}
	restartedSvc := &Service{cfg: &config.Config{AuthDir: authDir}, coreManager: restartedManager}
	loadedHints := restartedSvc.cachedAntigravityHints(loadedAuth)
	if _, ok := loadedHints.ModelIDs["gemini-3.1-flash-lite"]; !ok || len(loadedHints.ModelIDs) != 2 {
		t.Fatalf("expected version 2 hints to survive preemption and stale-snapshot Update, got %v", loadedHints.ModelIDs)
	}
}

func TestAntigravityCatalogThinkingVariantsInheritStaticWebSearch(t *testing.T) {
	auth := &coreauth.Auth{ID: "ag-catalog-ws-inherit", Provider: "antigravity"}
	baseHints := func() antigravityModelCapabilityHints {
		return antigravityModelCapabilityHints{
			ModelIDs: map[string]struct{}{
				"gemini-4-neon-xhigh":       {},
				"gemini-4-neon-high":        {},
				"gemini-4-neon-low":         {},
				"gemini-4-neon-ultra-turbo": {},
				"gemini-4-neon-extra_high":  {},
				"claude-opus-5-5-high":      {},
				"claude-opus-5-5-low":       {},
				"gemini-3.5-flash-lite":     {},
			},
			WebSearchModelIDs: map[string]struct{}{
				"gemini-3.5-flash-lite": {},
			},
			catalogModels: map[string]sdkAuth.AntigravityCatalogModel{
				"gemini-4-neon-high":        {DisplayName: "Gemini 4 Neon (High)"},
				"gemini-4-neon-low":         {DisplayName: "Gemini 4 Neon (Low)"},
				"gemini-4-neon-ultra-turbo": {DisplayName: "Gemini 4 Neon (Ultra Turbo)"},
				"gemini-4-neon-extra_high":  {DisplayName: "Gemini 4 Neon (Invalid Underscore)"},
				"claude-opus-5-5-low":       {DisplayName: "Claude Opus 5.5 (Low)"},
			},
		}
	}
	groups := map[string]map[string]int{
		"gemini-4-neon": {
			"low":         262144,
			"high":        262144,
			"ultra-turbo": 262144,
			"xhigh":       262144,
		},
		"claude-opus-5-5": {
			"low":  64000,
			"high": 64000,
		},
	}
	svc := &Service{}

	for _, tc := range []struct {
		name  string
		build func() antigravityModelCapabilityHints
	}{
		{
			name: "direct_thinking_groups",
			build: func() antigravityModelCapabilityHints {
				h := baseHints()
				h.thinkingGroups = groups
				return h
			},
		},
		{
			name: "extracted_and_cloned_after_group_clear",
			build: func() antigravityModelCapabilityHints {
				h := baseHints()
				h.thinkingGroupWebSearch = publication.AntigravityGroupWebSearch(registry.GetAntigravityModels(), groups)
				return h.clone()
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			models, _ := svc.antigravityModelsAndCandidatesForHintsWithConfig(auth, tc.build(), &config.Config{})
			byID := make(map[string]*ModelInfo, len(models))
			for _, m := range models {
				byID[m.ID] = m
			}
			for _, id := range []string{"gemini-4-neon-xhigh", "gemini-4-neon-high", "gemini-4-neon-low", "gemini-4-neon-ultra-turbo"} {
				m := byID[id]
				if m == nil {
					t.Fatalf("missing model %s in registered list", id)
				}
				if !m.SupportsWebSearch || m.NativeCapabilities == nil || m.NativeCapabilities.WebSearch == nil || !*m.NativeCapabilities.WebSearch {
					t.Fatalf("model %s = SupportsWebSearch:%v NativeCapabilities:%+v, want web search enabled", id, m.SupportsWebSearch, m.NativeCapabilities)
				}
			}
			for _, id := range []string{"gemini-4-neon-extra_high", "claude-opus-5-5-low"} {
				m := byID[id]
				if m == nil || m.SupportsWebSearch || (m.NativeCapabilities != nil && m.NativeCapabilities.WebSearch != nil && *m.NativeCapabilities.WebSearch) {
					t.Fatalf("%s should not inherit web search: %+v", id, m)
				}
			}
		})
	}

	t.Run("explicit_false_overrides_both_static_and_dynamic_including_web_search_ids", func(t *testing.T) {
		h := baseHints()
		h.WebSearchModelIDs["gemini-4-neon-high"] = struct{}{}
		h.thinkingGroupWebSearch = publication.AntigravityGroupWebSearch(registry.GetAntigravityModels(), groups)
		h.explicitThinkingWebSearch = publication.NormalizeAntigravityThinkingWebSearch(map[string]bool{
			"gemini-4-neon-xhigh": false,
			"gemini-4-neon-high":  false,
		})
		models, _ := svc.antigravityModelsAndCandidatesForHintsWithConfig(auth, h.clone(), &config.Config{})
		byID := make(map[string]*ModelInfo, len(models))
		for _, m := range models {
			byID[m.ID] = m
		}
		for _, id := range []string{"gemini-4-neon-xhigh", "gemini-4-neon-high"} {
			m := byID[id]
			if m == nil {
				t.Fatalf("missing %s in registered models", id)
			}
			if m.SupportsWebSearch || m.NativeCapabilities == nil || m.NativeCapabilities.WebSearch == nil || *m.NativeCapabilities.WebSearch {
				t.Fatalf("model %s = SupportsWebSearch:%v NativeCapabilities:%+v, want explicit false", id, m.SupportsWebSearch, m.NativeCapabilities)
			}
		}
	})

	t.Run("declared_group_negative_result_not_overridden_by_name_fallback_and_longest_group_wins", func(t *testing.T) {
		hNeg := baseHints()
		hNeg.thinkingGroupWebSearch = publication.AntigravityGroupWebSearch(registry.GetAntigravityModels(), map[string]map[string]int{
			"gemini-4": {"neon-high": 262144},
		})
		modelsNeg, _ := svc.antigravityModelsAndCandidatesForHintsWithConfig(auth, hNeg, &config.Config{})
		var negHigh *ModelInfo
		for _, m := range modelsNeg {
			if m.ID == "gemini-4-neon-high" {
				negHigh = m
				break
			}
		}
		if negHigh == nil {
			t.Fatal("missing gemini-4-neon-high in registered models")
		}
		if negHigh.SupportsWebSearch || (negHigh.NativeCapabilities != nil && negHigh.NativeCapabilities.WebSearch != nil && *negHigh.NativeCapabilities.WebSearch) {
			t.Fatalf("declared negative group gemini-4/neon-high must not fall back to name heuristic: %+v", negHigh)
		}

		hOverlap := baseHints()
		hOverlap.thinkingGroupWebSearch = publication.AntigravityGroupWebSearch(registry.GetAntigravityModels(), map[string]map[string]int{
			"gemini-4":      {"neon-high": 262144},
			"gemini-4-neon": {"high": 262144},
		})
		modelsOverlap, _ := svc.antigravityModelsAndCandidatesForHintsWithConfig(auth, hOverlap, &config.Config{})
		var overlapHigh *ModelInfo
		for _, m := range modelsOverlap {
			if m.ID == "gemini-4-neon-high" {
				overlapHigh = m
				break
			}
		}
		if overlapHigh == nil || !overlapHigh.SupportsWebSearch || overlapHigh.NativeCapabilities == nil || overlapHigh.NativeCapabilities.WebSearch == nil || !*overlapHigh.NativeCapabilities.WebSearch {
			t.Fatalf("overlapping longest group gemini-4-neon/high should inherit web search: %+v", overlapHigh)
		}
	})

	t.Run("persisted_hints_round_trip_preserves_custom_suffix_reroute_web_search", func(t *testing.T) {
		t.Setenv("USE_AICODE", "")
		persistAuth := &coreauth.Auth{
			ID:       "ag-persist-custom-reroute-ws",
			Provider: "antigravity",
			Metadata: map[string]any{
				"access_token":  "at-persist",
				"refresh_token": "rt-persist",
				"project_id":    "proj-persist",
			},
		}
		h := baseHints()
		h.deprecatedModelReroutes = map[string]string{
			"legacy-neon-custom": "gemini-4-neon-ultra-turbo",
		}
		h.deprecatedModelEnums = map[string]string{
			"legacy-neon-custom": "MODEL_PLACEHOLDER_M539",
		}
		h.thinkingGroupWebSearch = publication.AntigravityGroupWebSearch(registry.GetAntigravityModels(), groups)
		h.grantFingerprint = coreauth.AntigravityAuthGrantFingerprint(persistAuth)
		h.routeFingerprint = sdkAuth.AntigravityCapabilityRouteFingerprint("", sdkAuth.AntigravityUserAgent())
		h.expiresAt = time.Now().Add(time.Hour)

		endpoint := sdkAuth.AntigravityModelBaseURLDaily
		persistedVal := buildPersistedAntigravityCapabilityHintsValue("proj-persist", endpoint, h.clone())
		persistAuth.Metadata[antigravityPersistedHintsMetaKey] = persistedVal

		parsed, okParsed := parsePersistedAntigravityCapabilityHints(persistAuth.Metadata, "proj-persist", endpoint)
		if !okParsed {
			t.Fatal("parsePersistedAntigravityCapabilityHints() = false")
		}
		if _, ok := parsed.WebSearchModelIDs["gemini-4-neon-ultra-turbo"]; !ok {
			t.Fatalf("persisted WebSearchModelIDs = %v, want gemini-4-neon-ultra-turbo", parsed.WebSearchModelIDs)
		}

		sel := coreauth.SelectAntigravityModel(t.Context(), persistAuth, "legacy-neon-custom", "", nil)
		if sel.ID != "gemini-4-neon-ultra-turbo" || sel.Enum != "MODEL_PLACEHOLDER_M539" || !sel.WebSearch {
			t.Fatalf("SelectAntigravityModel(persisted custom reroute) = %+v, want ID=gemini-4-neon-ultra-turbo Enum=MODEL_PLACEHOLDER_M539 WebSearch=true", sel)
		}
	})

	t.Run("persisted_hints_round_trip_preserves_explicit_false_veto_on_reroute", func(t *testing.T) {
		t.Setenv("USE_AICODE", "")
		vetoAuth := &coreauth.Auth{
			ID:       "ag-persist-explicit-veto-ws",
			Provider: "antigravity",
			Metadata: map[string]any{
				"access_token":  "at-veto",
				"refresh_token": "rt-veto",
				"project_id":    "proj-veto",
			},
		}
		h := baseHints()
		h.deprecatedModelReroutes = map[string]string{
			"legacy-neon-veto": "gemini-4-neon-high",
		}
		h.deprecatedModelEnums = map[string]string{
			"legacy-neon-veto": "MODEL_PLACEHOLDER_M532",
		}
		h.thinkingGroupWebSearch = publication.AntigravityGroupWebSearch(registry.GetAntigravityModels(), groups)
		h.explicitThinkingWebSearch = publication.NormalizeAntigravityThinkingWebSearch(map[string]bool{
			"gemini-4-neon-high": false,
		})
		h.grantFingerprint = coreauth.AntigravityAuthGrantFingerprint(vetoAuth)
		h.routeFingerprint = sdkAuth.AntigravityCapabilityRouteFingerprint("", sdkAuth.AntigravityUserAgent())
		h.expiresAt = time.Now().Add(time.Hour)

		endpoint := sdkAuth.AntigravityModelBaseURLDaily
		vetoAuth.Metadata[antigravityPersistedHintsMetaKey] = buildPersistedAntigravityCapabilityHintsValue("proj-veto", endpoint, h.clone())

		parsed, okParsed := parsePersistedAntigravityCapabilityHints(vetoAuth.Metadata, "proj-veto", endpoint)
		if !okParsed {
			t.Fatal("parsePersistedAntigravityCapabilityHints() = false")
		}
		if enabled, exists := parsed.explicitThinkingWebSearch["gemini-4-neon-high"]; !exists || enabled {
			t.Fatalf("parsed explicitThinkingWebSearch = %v, want gemini-4-neon-high=false", parsed.explicitThinkingWebSearch)
		}
		sel := coreauth.SelectAntigravityModel(t.Context(), vetoAuth, "legacy-neon-veto", "", nil)
		if sel.ID != "gemini-4-neon-high" || sel.Enum != "MODEL_PLACEHOLDER_M532" || sel.WebSearch || !sel.WebSearchExplicit {
			t.Fatalf("SelectAntigravityModel(persisted explicit false reroute) = %+v, want ID=gemini-4-neon-high WebSearch=false WebSearchExplicit=true", sel)
		}
		selDirect := coreauth.SelectAntigravityModel(t.Context(), vetoAuth, "gemini-4-neon-high", "", nil)
		if selDirect.ID != "gemini-4-neon-high" || selDirect.WebSearch || !selDirect.WebSearchExplicit {
			t.Fatalf("SelectAntigravityModel(persisted explicit false direct) = %+v, want WebSearch=false WebSearchExplicit=true", selDirect)
		}
	})

	t.Run("persisted_hints_round_trip_preserves_declared_group_negative_on_reroute", func(t *testing.T) {
		t.Setenv("USE_AICODE", "")
		negAuth := &coreauth.Auth{
			ID:       "ag-persist-group-neg-ws",
			Provider: "antigravity",
			Metadata: map[string]any{
				"access_token":  "at-neg",
				"refresh_token": "rt-neg",
				"project_id":    "proj-neg",
			},
		}
		h := baseHints()
		h.deprecatedModelReroutes = map[string]string{
			"legacy-neon-neg": "gemini-4-neon-high",
		}
		h.deprecatedModelEnums = map[string]string{
			"legacy-neon-neg": "MODEL_PLACEHOLDER_M532",
		}
		h.thinkingGroupWebSearch = publication.AntigravityGroupWebSearch(registry.GetAntigravityModels(), map[string]map[string]int{
			"gemini-4": {"neon-high": 262144},
		})
		h.grantFingerprint = coreauth.AntigravityAuthGrantFingerprint(negAuth)
		h.routeFingerprint = sdkAuth.AntigravityCapabilityRouteFingerprint("", sdkAuth.AntigravityUserAgent())
		h.expiresAt = time.Now().Add(time.Hour)

		endpoint := sdkAuth.AntigravityModelBaseURLDaily
		negAuth.Metadata[antigravityPersistedHintsMetaKey] = buildPersistedAntigravityCapabilityHintsValue("proj-neg", endpoint, h.clone())

		parsed, okParsed := parsePersistedAntigravityCapabilityHints(negAuth.Metadata, "proj-neg", endpoint)
		if !okParsed {
			t.Fatal("parsePersistedAntigravityCapabilityHints() = false")
		}
		if enabled, exists := parsed.thinkingGroupWebSearch["gemini-4-neon-high"]; !exists || enabled {
			t.Fatalf("parsed thinkingGroupWebSearch = %v, want gemini-4-neon-high=false", parsed.thinkingGroupWebSearch)
		}
		sel := coreauth.SelectAntigravityModel(t.Context(), negAuth, "legacy-neon-neg", "", nil)
		if sel.ID != "gemini-4-neon-high" || sel.Enum != "MODEL_PLACEHOLDER_M532" || sel.WebSearch || !sel.WebSearchExplicit {
			t.Fatalf("SelectAntigravityModel(persisted group negative reroute) = %+v, want ID=gemini-4-neon-high WebSearch=false WebSearchExplicit=true", sel)
		}
	})
}
