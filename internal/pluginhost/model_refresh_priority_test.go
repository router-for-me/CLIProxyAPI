package pluginhost

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type mutableStaticCatalog struct {
	mu       sync.RWMutex
	provider string
	models   []pluginapi.ModelInfo
	calls    atomic.Int32
}

func (c *mutableStaticCatalog) RegisterModels(context.Context, pluginapi.ModelRegistrationRequest) (pluginapi.ModelRegistrationResponse, error) {
	c.calls.Add(1)
	c.mu.RLock()
	provider := c.provider
	models := slices.Clone(c.models)
	c.mu.RUnlock()
	return pluginapi.ModelRegistrationResponse{
		Provider: provider,
		Models:   models,
	}, nil
}

func (c *mutableStaticCatalog) set(provider string, modelIDs ...string) {
	c.mu.Lock()
	c.provider = provider
	models := make([]pluginapi.ModelInfo, 0, len(modelIDs))
	for _, id := range modelIDs {
		models = append(models, pluginapi.ModelInfo{ID: id})
	}
	c.models = models
	c.mu.Unlock()
}

func TestEnabledPluginIDsOrdersByDescendingPriorityAndAscendingID(t *testing.T) {
	host := newHostWithRecords(
		capabilityRecord{id: "a-low", priority: 10},
		capabilityRecord{id: "z-high", priority: 20},
		capabilityRecord{id: "m-mid-b", priority: 15},
		capabilityRecord{id: "m-mid-a", priority: 15},
		capabilityRecord{id: "fused-top", priority: 100},
	)
	host.fusePlugin("fused-top", "test", "boom")

	got := host.EnabledPluginIDs()
	want := []string{"z-high", "m-mid-a", "m-mid-b", "a-low"}
	if !slices.Equal(got, want) {
		t.Fatalf("EnabledPluginIDs() = %v, want %v", got, want)
	}
}

func TestRefreshPluginStaticModelsReArbitratesCrossPluginPriority(t *testing.T) {
	modelRegistry := newFakeModelRegistry()
	manager := newFakeExecutorManager()

	highCatalog := &mutableStaticCatalog{}
	highCatalog.set("high-provider", "shared-model")
	lowCatalog := &mutableStaticCatalog{}
	lowCatalog.set("low-provider", "shared-model", "low-only")
	unrelatedCatalog := &mutableStaticCatalog{}
	unrelatedCatalog.set("unrelated-provider", "unrelated-model")

	var lowIdentifierCalls atomic.Int32
	var unrelatedIdentifierCalls atomic.Int32
	var oauthIdentifierCalls atomic.Int32

	highExec := &fakeExecutor{identifier: "high-provider"}
	lowExec := &fakeExecutor{identifierFunc: func() string {
		lowIdentifierCalls.Add(1)
		return "low-provider"
	}}
	unrelatedExec := &fakeExecutor{identifierFunc: func() string {
		unrelatedIdentifierCalls.Add(1)
		return "unrelated-provider"
	}}
	oauthExec := &fakeExecutor{identifierFunc: func() string {
		oauthIdentifierCalls.Add(1)
		return "oauth-provider"
	}}

	host := newHostWithRecords(
		capabilityRecord{
			id:       "a-low",
			priority: 10,
			plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{
				ModelRegistrar: lowCatalog,
				Executor:       lowExec,
			}},
		},
		capabilityRecord{
			id:       "z-high",
			priority: 20,
			plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{
				ModelRegistrar: highCatalog,
				Executor:       highExec,
			}},
		},
		capabilityRecord{
			id:       "unrelated",
			priority: 5,
			plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{
				ModelRegistrar: unrelatedCatalog,
				Executor:       unrelatedExec,
			}},
		},
		capabilityRecord{
			id:       "oauth-peer",
			priority: 15,
			plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{
				AuthProvider:       fakeAuthProvider{identifier: "oauth-provider"},
				Executor:           oauthExec,
				ExecutorModelScope: pluginapi.ExecutorModelScopeOAuth,
			}},
		},
	)

	host.RegisterModels(context.Background(), modelRegistry)
	host.RegisterExecutors(manager, modelRegistry)

	if providers := modelRegistry.GetModelProviders("shared-model"); !slices.Equal(providers, []string{"high-provider"}) {
		t.Fatalf("initial shared-model providers = %v, want [high-provider]", providers)
	}
	if providers := modelRegistry.GetModelProviders("low-only"); !slices.Equal(providers, []string{"low-provider"}) {
		t.Fatalf("initial low-only providers = %v, want [low-provider]", providers)
	}

	lowCatalogCallsBefore := lowCatalog.calls.Load()
	lowIdentCallsBefore := lowIdentifierCalls.Load()
	unrelatedCatalogCallsBefore := unrelatedCatalog.calls.Load()
	unrelatedIdentCallsBefore := unrelatedIdentifierCalls.Load()
	oauthIdentCallsBefore := oauthIdentifierCalls.Load()

	var registeredProviders []string
	manager.onRegister = func(exec coreauth.ProviderExecutor) {
		registeredProviders = append(registeredProviders, exec.Identifier())
	}

	// Scenario 1: z-high removes shared-model; a-low must reclaim it without invoking a-low or disturbing peers.
	highCatalog.set("high-provider")
	resDrop, errDrop := host.RefreshPluginStaticModels(context.Background(), "z-high", manager, modelRegistry, nil)
	if errDrop != nil {
		t.Fatalf("RefreshPluginStaticModels(z-high drop): %v", errDrop)
	}
	if providers := modelRegistry.GetModelProviders("shared-model"); !slices.Equal(providers, []string{"low-provider"}) {
		t.Fatalf("after z-high drop, shared-model providers = %v, want [low-provider]", providers)
	}
	if providers := modelRegistry.GetModelProviders("low-only"); !slices.Equal(providers, []string{"low-provider"}) {
		t.Fatalf("after z-high drop, low-only providers = %v, want [low-provider]", providers)
	}
	if _, okPeer := resDrop.PeerStaticAppendProviders["low-provider"]; !okPeer {
		t.Fatalf("PeerStaticAppendProviders = %v, want low-provider", resDrop.PeerStaticAppendProviders)
	}
	if _, okUnrelated := resDrop.PeerStaticAppendProviders["unrelated-provider"]; okUnrelated {
		t.Fatalf("unexpected unrelated-provider in PeerStaticAppendProviders: %v", resDrop.PeerStaticAppendProviders)
	}
	if lowCatalog.calls.Load() != lowCatalogCallsBefore || lowIdentifierCalls.Load() != lowIdentCallsBefore {
		t.Fatalf("refreshing z-high invoked a-low plugin methods")
	}
	if unrelatedCatalog.calls.Load() != unrelatedCatalogCallsBefore || unrelatedIdentifierCalls.Load() != unrelatedIdentCallsBefore || oauthIdentifierCalls.Load() != oauthIdentCallsBefore {
		t.Fatalf("refreshing z-high invoked unrelated peer plugin methods")
	}
	if slices.Contains(registeredProviders, "oauth-provider") || slices.Contains(registeredProviders, "unrelated-provider") {
		t.Fatalf("unrelated peer executors were unnecessarily re-registered: %v", registeredProviders)
	}

	// Scenario 3 (partial overlap): z-high re-adds shared-model; a-low loses shared-model while keeping low-only.
	registeredProviders = nil
	highCatalog.set("high-provider", "shared-model")
	resReAdd, errReAdd := host.RefreshPluginStaticModels(context.Background(), "z-high", manager, modelRegistry, nil)
	if errReAdd != nil {
		t.Fatalf("RefreshPluginStaticModels(z-high re-add): %v", errReAdd)
	}
	if providers := modelRegistry.GetModelProviders("shared-model"); !slices.Equal(providers, []string{"high-provider"}) {
		t.Fatalf("after z-high re-add, shared-model providers = %v, want [high-provider]", providers)
	}
	if providers := modelRegistry.GetModelProviders("low-only"); !slices.Equal(providers, []string{"low-provider"}) {
		t.Fatalf("after z-high re-add, low-only providers = %v, want [low-provider]", providers)
	}
	if _, okPeer := resReAdd.PeerStaticAppendProviders["low-provider"]; !okPeer {
		t.Fatalf("PeerStaticAppendProviders after re-add = %v, want low-provider", resReAdd.PeerStaticAppendProviders)
	}
	if gotLow := host.ModelsForProvider("low-provider"); len(gotLow) != 1 || gotLow[0].ID != "low-only" {
		t.Fatalf("host.ModelsForProvider(low-provider) = %#v, want [low-only]", gotLow)
	}

	// Scenario 3 (full shadow): z-high adds low-only too; a-low's static client and executor must both be revoked.
	highCatalog.set("high-provider", "shared-model", "low-only")
	if _, errShadowAll := host.RefreshPluginStaticModels(context.Background(), "z-high", manager, modelRegistry, nil); errShadowAll != nil {
		t.Fatalf("RefreshPluginStaticModels(z-high shadow all): %v", errShadowAll)
	}
	if _, okLowExec := manager.Executor("low-provider"); okLowExec {
		t.Fatal("fully shadowed low-provider executor remained registered")
	}
	if _, okLowClient := modelRegistry.clients[pluginExecutorModelClientID("a-low", "low-provider")]; okLowClient {
		t.Fatal("fully shadowed a-low static client remained registered")
	}
	if gotLow := host.ModelsForProvider("low-provider"); len(gotLow) != 0 {
		t.Fatalf("host.ModelsForProvider(low-provider) = %#v, want none", gotLow)
	}
	if providers := modelRegistry.GetModelProviders("low-only"); !slices.Equal(providers, []string{"high-provider"}) {
		t.Fatalf("low-only providers = %v, want [high-provider]", providers)
	}
}

func TestRefreshPluginStaticModelsReArbitratesChainSkippingFusedMiddlePlugin(t *testing.T) {
	modelRegistry := newFakeModelRegistry()
	manager := newFakeExecutorManager()

	highCatalog := &mutableStaticCatalog{}
	highCatalog.set("high-provider", "shared-model")
	midCatalog := &mutableStaticCatalog{}
	midCatalog.set("mid-provider", "shared-model")
	lowCatalog := &mutableStaticCatalog{}
	lowCatalog.set("low-provider", "shared-model")

	host := newHostWithRecords(
		capabilityRecord{
			id:       "high",
			priority: 30,
			plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{
				ModelRegistrar: highCatalog,
				Executor:       &fakeExecutor{identifier: "high-provider"},
			}},
		},
		capabilityRecord{
			id:       "mid",
			priority: 20,
			plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{
				ModelRegistrar: midCatalog,
				Executor:       &fakeExecutor{identifier: "mid-provider"},
			}},
		},
		capabilityRecord{
			id:       "low",
			priority: 10,
			plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{
				ModelRegistrar: lowCatalog,
				Executor:       &fakeExecutor{identifier: "low-provider"},
			}},
		},
	)

	host.RegisterModels(context.Background(), modelRegistry)
	host.RegisterExecutors(manager, modelRegistry)

	// Fuse mid so high dropping shared-model must skip mid and promote low.
	host.fusePlugin("mid", "test", "panic")

	highCatalog.set("high-provider")
	if _, errRefresh := host.RefreshPluginStaticModels(context.Background(), "high", manager, modelRegistry, nil); errRefresh != nil {
		t.Fatalf("RefreshPluginStaticModels(high): %v", errRefresh)
	}
	if providers := modelRegistry.GetModelProviders("shared-model"); !slices.Equal(providers, []string{"low-provider"}) {
		t.Fatalf("shared-model providers = %v, want [low-provider]", providers)
	}
	if _, okMid := manager.Executor("mid-provider"); okMid {
		t.Fatal("fused mid-provider executor should not be registered")
	}
	if _, okLow := manager.Executor("low-provider"); !okLow {
		t.Fatal("low-provider executor was not registered")
	}
}

func TestRefreshPluginStaticModelsReArbitratesSameProviderOwnershipTransfer(t *testing.T) {
	modelRegistry := newFakeModelRegistry()
	manager := newFakeExecutorManager()

	highCatalog := &mutableStaticCatalog{}
	highCatalog.set("shared-provider", "m1")
	lowCatalog := &mutableStaticCatalog{}
	lowCatalog.set("shared-provider", "m1", "m2")

	highExec := &fakeExecutor{identifier: "shared-provider"}
	lowExec := &fakeExecutor{identifier: "shared-provider"}

	host := newHostWithRecords(
		capabilityRecord{
			id:       "high",
			priority: 20,
			plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{
				ModelRegistrar: highCatalog,
				Executor:       highExec,
			}},
		},
		capabilityRecord{
			id:       "low",
			priority: 10,
			plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{
				ModelRegistrar: lowCatalog,
				Executor:       lowExec,
			}},
		},
	)

	host.RegisterModels(context.Background(), modelRegistry)
	host.RegisterExecutors(manager, modelRegistry)

	// high migrates to other-provider while keeping m1; low must inherit shared-provider for m2.
	highCatalog.set("other-provider", "m1")
	if _, errRefresh := host.RefreshPluginStaticModels(context.Background(), "high", manager, modelRegistry, nil); errRefresh != nil {
		t.Fatalf("RefreshPluginStaticModels(high migrate): %v", errRefresh)
	}
	exec, okExec := manager.Executor("shared-provider")
	if !okExec || exec == nil {
		t.Fatal("shared-provider executor was not transferred to low")
	}
	adapter, okAdapter := exec.(*executorAdapter)
	if !okAdapter || adapter.pluginID != "low" {
		t.Fatalf("shared-provider executor owner = %#v, want low", exec)
	}
	if providers := modelRegistry.GetModelProviders("m1"); !slices.Equal(providers, []string{"other-provider"}) {
		t.Fatalf("m1 providers = %v, want [other-provider]", providers)
	}
	if providers := modelRegistry.GetModelProviders("m2"); !slices.Equal(providers, []string{"shared-provider"}) {
		t.Fatalf("m2 providers = %v, want [shared-provider]", providers)
	}
	if _, okStale := modelRegistry.clients[pluginExecutorModelClientID("high", "shared-provider")]; okStale {
		t.Fatal("stale high shared-provider static client remained registered")
	}
}

func TestRefreshPluginStaticModelsReArbitratesNativeCatalogPriority(t *testing.T) {
	modelRegistry := newFakeModelRegistry()
	manager := newFakeExecutorManager()
	native := &fakeProviderExecutor{provider: "native-provider"}
	manager.RegisterExecutor(native)

	nativeCatalog := &mutableStaticCatalog{}
	nativeCatalog.set("native-provider", "shared-model")
	competingCatalog := &mutableStaticCatalog{}
	competingCatalog.set("plugin-provider", "shared-model")

	host := newHostWithRecords(
		capabilityRecord{
			id:       "native-catalog",
			priority: 10,
			plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{
				ModelRegistrar: nativeCatalog,
			}},
		},
		capabilityRecord{
			id:       "competing",
			priority: 20,
			plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{
				ModelRegistrar: competingCatalog,
				Executor:       &fakeExecutor{identifier: "plugin-provider"},
			}},
		},
	)

	host.RegisterModels(context.Background(), modelRegistry)
	host.RegisterExecutors(manager, modelRegistry)

	if _, okCompeting := manager.Executor("plugin-provider"); okCompeting {
		t.Fatal("competing executor should initially be shadowed by native catalog")
	}

	// Removing shared-model from native catalog releases it to competing static executor.
	nativeCatalog.set("native-provider")
	if _, errDrop := host.RefreshPluginStaticModels(context.Background(), "native-catalog", manager, modelRegistry, nil); errDrop != nil {
		t.Fatalf("RefreshPluginStaticModels(native-catalog drop): %v", errDrop)
	}
	if _, okCompeting := manager.Executor("plugin-provider"); !okCompeting {
		t.Fatal("competing executor was not promoted after native catalog dropped shared-model")
	}
	if providers := modelRegistry.GetModelProviders("shared-model"); !slices.Equal(providers, []string{"plugin-provider"}) {
		t.Fatalf("shared-model providers after native catalog drop = %v, want [plugin-provider]", providers)
	}

	// Re-adding shared-model to native catalog revokes competing static executor again.
	nativeCatalog.set("native-provider", "shared-model")
	if _, errAdd := host.RefreshPluginStaticModels(context.Background(), "native-catalog", manager, modelRegistry, nil); errAdd != nil {
		t.Fatalf("RefreshPluginStaticModels(native-catalog re-add): %v", errAdd)
	}
	if _, okCompeting := manager.Executor("plugin-provider"); okCompeting {
		t.Fatal("competing executor was not revoked after native catalog reclaimed shared-model")
	}
	if providers := modelRegistry.GetModelProviders("shared-model"); len(providers) != 0 {
		t.Fatalf("shared-model providers after native catalog reclaim = %v, want none", providers)
	}
}

func TestRefreshPluginStaticModelsRetriesWhenPeerFusesConcurrently(t *testing.T) {
	modelRegistry := newFakeModelRegistry()
	manager := newFakeExecutorManager()

	highCatalog := &mutableStaticCatalog{}
	highCatalog.set("high-provider", "shared-model")
	midCatalog := &mutableStaticCatalog{}
	midCatalog.set("mid-provider", "shared-model")
	lowCatalog := &mutableStaticCatalog{}
	lowCatalog.set("low-provider", "shared-model")

	host := newHostWithRecords(
		capabilityRecord{
			id:       "high",
			priority: 30,
			plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{
				ModelRegistrar: highCatalog,
				Executor:       &fakeExecutor{identifier: "high-provider"},
			}},
		},
		capabilityRecord{
			id:       "mid",
			priority: 20,
			plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{
				ModelRegistrar: midCatalog,
				Executor:       &fakeExecutor{identifier: "mid-provider"},
			}},
		},
		capabilityRecord{
			id:       "low",
			priority: 10,
			plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{
				ModelRegistrar: lowCatalog,
				Executor:       &fakeExecutor{identifier: "low-provider"},
			}},
		},
	)

	host.RegisterModels(context.Background(), modelRegistry)
	host.RegisterExecutors(manager, modelRegistry)

	// Inject a concurrent fuse of mid after arbitration starts (while h.mu is released)
	// and before commit acquires h.mu. The commit loop must detect the fuse change,
	// recompute, skip mid, and promote low instead.
	var injected atomic.Bool
	manager.onExecutor = func(provider string) {
		if provider == "mid-provider" && injected.CompareAndSwap(false, true) {
			host.fusePlugin("mid", "concurrent-test", "panic during arbitration")
		}
	}

	highCatalog.set("high-provider")
	if _, errRefresh := host.RefreshPluginStaticModels(context.Background(), "high", manager, modelRegistry, nil); errRefresh != nil {
		t.Fatalf("RefreshPluginStaticModels(high): %v", errRefresh)
	}
	if !injected.Load() {
		t.Fatal("expected concurrent fuse hook to trigger during arbitration")
	}
	if providers := modelRegistry.GetModelProviders("shared-model"); !slices.Equal(providers, []string{"low-provider"}) {
		t.Fatalf("shared-model providers = %v, want [low-provider]", providers)
	}
	if _, okMid := manager.Executor("mid-provider"); okMid {
		t.Fatal("concurrently fused mid-provider executor must not be registered")
	}
	if _, okLow := manager.Executor("low-provider"); !okLow {
		t.Fatal("low-provider executor was not promoted after concurrent mid fuse")
	}
}

type observingModelRegistry struct {
	*fakeModelRegistry
	onAfterMutate func()
}

func (r *observingModelRegistry) RegisterClient(clientID, clientProvider string, models []*registry.ModelInfo) {
	r.fakeModelRegistry.RegisterClient(clientID, clientProvider, models)
	if r.onAfterMutate != nil {
		r.onAfterMutate()
	}
}

func (r *observingModelRegistry) UnregisterClient(clientID string) {
	r.fakeModelRegistry.UnregisterClient(clientID)
	if r.onAfterMutate != nil {
		r.onAfterMutate()
	}
}

func TestRefreshPluginStaticModelsZeroGapDuringPartialRemovalAndSwap(t *testing.T) {
	baseRegistry := newFakeModelRegistry()
	modelRegistry := &observingModelRegistry{fakeModelRegistry: baseRegistry}
	manager := newFakeExecutorManager()

	highCatalog := &mutableStaticCatalog{}
	highCatalog.set("high-provider", "shared-model", "high-only")
	lowCatalog := &mutableStaticCatalog{}
	lowCatalog.set("low-provider", "shared-model")

	host := newHostWithRecords(
		capabilityRecord{
			id:       "high",
			priority: 20,
			plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{
				ModelRegistrar: highCatalog,
				Executor:       &fakeExecutor{identifier: "high-provider"},
			}},
		},
		capabilityRecord{
			id:       "low",
			priority: 10,
			plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{
				ModelRegistrar: lowCatalog,
				Executor:       &fakeExecutor{identifier: "low-provider"},
			}},
		},
	)

	host.RegisterModels(context.Background(), modelRegistry)
	host.RegisterExecutors(manager, modelRegistry)

	// Partial removal: high drops shared-model while keeping high-only.
	// shared-model must never drop to zero providers during registry updates.
	var mutationCount int
	modelRegistry.onAfterMutate = func() {
		mutationCount++
		if providers := baseRegistry.GetModelProviders("shared-model"); len(providers) == 0 {
			t.Fatalf("mutation %d: shared-model dropped to zero providers during partial removal", mutationCount)
		}
		if providers := baseRegistry.GetModelProviders("high-only"); len(providers) == 0 {
			t.Fatalf("mutation %d: high-only dropped to zero providers during partial removal", mutationCount)
		}
	}
	highCatalog.set("high-provider", "high-only")
	if _, errPartial := host.RefreshPluginStaticModels(context.Background(), "high", manager, modelRegistry, nil); errPartial != nil {
		t.Fatalf("RefreshPluginStaticModels(partial removal): %v", errPartial)
	}
	modelRegistry.onAfterMutate = nil
	if mutationCount < 2 {
		t.Fatalf("expected at least 2 registry mutations during partial removal, got %d", mutationCount)
	}
	if providers := baseRegistry.GetModelProviders("shared-model"); !slices.Equal(providers, []string{"low-provider"}) {
		t.Fatalf("final shared-model providers = %v, want [low-provider]", providers)
	}

	// Simultaneous swap: set up high=[model-a], low=[model-a, model-b] (so low serves model-b),
	// then high switches to [model-b] (so low takes model-a and yields model-b).
	// Neither model-a nor model-b may drop to zero providers at any intermediate step.
	highCatalog.set("high-provider", "model-a")
	lowCatalog.set("low-provider", "model-a", "model-b")
	host.RegisterModels(context.Background(), modelRegistry)
	host.RegisterExecutors(manager, modelRegistry)

	mutationCount = 0
	modelRegistry.onAfterMutate = func() {
		mutationCount++
		if providers := baseRegistry.GetModelProviders("model-a"); len(providers) == 0 {
			t.Fatalf("swap mutation %d: model-a dropped to zero providers", mutationCount)
		}
		if providers := baseRegistry.GetModelProviders("model-b"); len(providers) == 0 {
			t.Fatalf("swap mutation %d: model-b dropped to zero providers", mutationCount)
		}
	}
	highCatalog.set("high-provider", "model-b")
	if _, errSwap := host.RefreshPluginStaticModels(context.Background(), "high", manager, modelRegistry, nil); errSwap != nil {
		t.Fatalf("RefreshPluginStaticModels(swap): %v", errSwap)
	}
	modelRegistry.onAfterMutate = nil
	if providers := baseRegistry.GetModelProviders("model-a"); !slices.Equal(providers, []string{"low-provider"}) {
		t.Fatalf("final model-a providers = %v, want [low-provider]", providers)
	}
	if providers := baseRegistry.GetModelProviders("model-b"); !slices.Equal(providers, []string{"high-provider"}) {
		t.Fatalf("final model-b providers = %v, want [high-provider]", providers)
	}
}
