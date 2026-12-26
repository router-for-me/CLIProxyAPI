package registry

import (
	"testing"
)

func registerUnlistedFixture(r *ModelRegistry) {
	r.RegisterClient("client-1", "siliconflow", []*ModelInfo{
		{ID: "chat-normal", Object: "model", Created: 100, OwnedBy: "siliconflow", Type: "openai-compatibility"},
		// The unlisted model is deliberately the newest one.
		{ID: "bge-m3-free", Object: "model", Created: 900, OwnedBy: "siliconflow", Type: "openai-compatibility", Unlisted: true},
	})
}

func TestCloneModelInfoPreservesUnlisted(t *testing.T) {
	cloned := cloneModelInfo(&ModelInfo{ID: "m", Unlisted: true})
	if cloned == nil || !cloned.Unlisted {
		t.Fatalf("cloneModelInfo dropped Unlisted: %+v", cloned)
	}
	if plain := cloneModelInfo(&ModelInfo{ID: "m"}); plain.Unlisted {
		t.Fatal("cloneModelInfo must not set Unlisted")
	}
}

func TestGetAvailableModelInfosOmitsUnlisted(t *testing.T) {
	r := newTestModelRegistry()
	registerUnlistedFixture(r)

	infos := r.GetAvailableModelInfos()
	if len(infos) != 1 || infos[0].ID != "chat-normal" {
		ids := make([]string, 0, len(infos))
		for _, info := range infos {
			ids = append(ids, info.ID)
		}
		t.Fatalf("GetAvailableModelInfos IDs = %v, want [chat-normal]", ids)
	}
}

func TestGetAvailableModelsOmitsUnlistedForEveryHandler(t *testing.T) {
	for _, handler := range []string{"openai", "claude", "gemini", ""} {
		r := newTestModelRegistry()
		registerUnlistedFixture(r)

		models := r.GetAvailableModels(handler)
		if len(models) != 1 {
			t.Fatalf("handler %q: listing has %d models, want 1: %v", handler, len(models), models)
		}
		for _, model := range models {
			if id, _ := model["id"].(string); id == "bge-m3-free" {
				t.Fatalf("handler %q: unlisted model leaked into listing", handler)
			}
			if name, _ := model["name"].(string); name == "bge-m3-free" || name == "models/bge-m3-free" {
				t.Fatalf("handler %q: unlisted model leaked into listing by name", handler)
			}
		}
	}
}

func TestUnlistedModelRemainsRoutable(t *testing.T) {
	r := newTestModelRegistry()
	registerUnlistedFixture(r)

	providers := r.GetModelProviders("bge-m3-free")
	if len(providers) != 1 || providers[0] != "siliconflow" {
		t.Fatalf("GetModelProviders = %v, want [siliconflow]", providers)
	}
	if count := r.GetModelCount("bge-m3-free"); count != 1 {
		t.Fatalf("GetModelCount = %d, want 1", count)
	}
	info := r.GetModelInfo("bge-m3-free", "siliconflow")
	if info == nil || !info.Unlisted {
		t.Fatalf("GetModelInfo = %+v, want unlisted registration", info)
	}
	if got := r.GetModelInfo("bge-m3-free", ""); got == nil || got.ID != "bge-m3-free" {
		t.Fatalf("GetModelInfo(global) = %+v, want bge-m3-free", got)
	}
	// Provider-scoped lookup still sees it: it is routing metadata, not a catalog listing.
	found := false
	for _, model := range r.GetAvailableModelsByProvider("siliconflow") {
		if model.ID == "bge-m3-free" {
			found = true
		}
	}
	if !found {
		t.Fatal("GetAvailableModelsByProvider must still include the unlisted model")
	}
	// Models of the client are still all registered.
	if got := len(r.GetModelsForClient("client-1")); got != 2 {
		t.Fatalf("GetModelsForClient = %d models, want 2", got)
	}
}

func TestLookupModelInfoResolvesUnlistedGlobalModel(t *testing.T) {
	global := GetGlobalRegistry()
	const clientID = "unlisted-lookup-client"
	const modelID = "unlisted-lookup-model"
	global.RegisterClient(clientID, "unlisted-lookup-provider", []*ModelInfo{{ID: modelID, Object: "model", Unlisted: true}})
	t.Cleanup(func() { global.UnregisterClient(clientID) })

	info := LookupModelInfo(modelID, "unlisted-lookup-provider")
	if info == nil || info.ID != modelID || !info.Unlisted {
		t.Fatalf("LookupModelInfo = %+v, want unlisted registration", info)
	}
	if info := LookupModelInfo(modelID); info == nil || info.ID != modelID {
		t.Fatalf("LookupModelInfo(no provider) = %+v, want %s", info, modelID)
	}
}

func TestGetFirstAvailableModelNeverReturnsUnlisted(t *testing.T) {
	r := newTestModelRegistry()
	registerUnlistedFixture(r)

	got, err := r.GetFirstAvailableModel("")
	if err != nil {
		t.Fatalf("GetFirstAvailableModel unexpected error: %v", err)
	}
	if got != "chat-normal" {
		t.Fatalf("GetFirstAvailableModel = %q, want chat-normal (unlisted newest model must be skipped)", got)
	}
}

func TestGetFirstAvailableModelErrorsWhenOnlyUnlistedModelsExist(t *testing.T) {
	r := newTestModelRegistry()
	r.RegisterClient("client-1", "siliconflow", []*ModelInfo{{ID: "bge-m3-free", Object: "model", Created: 900, Unlisted: true}})

	if got, err := r.GetFirstAvailableModel(""); err == nil {
		t.Fatalf("GetFirstAvailableModel = %q, want error when only unlisted models exist", got)
	}
}

func registerSharedIDClient(r *ModelRegistry, clientID, provider string, unlisted bool, ownedBy string) {
	r.RegisterClient(clientID, provider, []*ModelInfo{{
		ID:       "shared",
		Object:   "model",
		Created:  100,
		OwnedBy:  ownedBy,
		Type:     "openai-compatibility",
		Unlisted: unlisted,
	}})
}

func listingEntry(t *testing.T, r *ModelRegistry, handler, modelID string) (map[string]any, bool) {
	t.Helper()
	for _, model := range r.GetAvailableModels(handler) {
		if id, _ := model["id"].(string); id == modelID {
			return model, true
		}
	}
	return nil, false
}

// TestUnlistedSharedIDRemovalIsOrderIndependent covers two clients that publish
// the same model ID with different visibility, in both registration orders.
func TestUnlistedSharedIDRemovalIsOrderIndependent(t *testing.T) {
	t.Run("unlisted first then public, remove public last", func(t *testing.T) {
		r := newTestModelRegistry()
		registerSharedIDClient(r, "client-unlisted", "prov-unlisted", true, "unlisted-owner")
		registerSharedIDClient(r, "client-public", "prov-public", false, "public-owner")

		entry, listed := listingEntry(t, r, "openai", "shared")
		if !listed {
			t.Fatal("a listed registration must keep the shared ID advertised")
		}
		if owner, _ := entry["owned_by"].(string); owner != "public-owner" {
			t.Fatalf("owned_by = %q, want the listed registration owner", owner)
		}

		r.UnregisterClient("client-public")
		if _, listed := listingEntry(t, r, "openai", "shared"); listed {
			t.Fatal("removing the only listed registration must hide the shared ID")
		}
		if got, err := r.GetFirstAvailableModel(""); err == nil {
			t.Fatalf("GetFirstAvailableModel = %q, want error after the only listed source is removed", got)
		}
		// Routing stays independent of listing visibility.
		if providers := r.GetModelProviders("shared"); len(providers) != 1 || providers[0] != "prov-unlisted" {
			t.Fatalf("GetModelProviders = %v, want [prov-unlisted]", providers)
		}
	})

	t.Run("public first then unlisted, remove unlisted", func(t *testing.T) {
		r := newTestModelRegistry()
		registerSharedIDClient(r, "client-public", "prov-public", false, "public-owner")
		registerSharedIDClient(r, "client-unlisted", "prov-unlisted", true, "unlisted-owner")

		entry, listed := listingEntry(t, r, "openai", "shared")
		if !listed {
			t.Fatal("a listed registration must keep the shared ID advertised")
		}
		if owner, _ := entry["owned_by"].(string); owner != "public-owner" {
			t.Fatalf("owned_by = %q, want the listed registration owner", owner)
		}

		r.UnregisterClient("client-unlisted")
		if _, listed := listingEntry(t, r, "openai", "shared"); !listed {
			t.Fatal("removing an unlisted registration must not hide the listed source")
		}
	})

	t.Run("all sources unlisted stays hidden", func(t *testing.T) {
		r := newTestModelRegistry()
		registerSharedIDClient(r, "client-a", "prov-a", true, "owner-a")
		registerSharedIDClient(r, "client-b", "prov-b", true, "owner-b")

		if _, listed := listingEntry(t, r, "openai", "shared"); listed {
			t.Fatal("the shared ID must stay hidden while every registration is unlisted")
		}
		r.UnregisterClient("client-a")
		if _, listed := listingEntry(t, r, "openai", "shared"); listed {
			t.Fatal("removing one unlisted source must not make the ID visible")
		}
	})
}

// TestUnlistedCatalogProjectionIsDeterministic makes two listed clients publish
// the same ID with different metadata and checks the projection does not depend
// on registration order.
func TestUnlistedCatalogProjectionIsDeterministic(t *testing.T) {
	owners := func(order []string) string {
		r := newTestModelRegistry()
		for _, client := range order {
			registerSharedIDClient(r, client, "prov-"+client, false, "owner-"+client)
		}
		entry, listed := listingEntry(t, r, "openai", "shared")
		if !listed {
			t.Fatalf("order %v: shared ID is not listed", order)
		}
		owner, _ := entry["owned_by"].(string)
		return owner
	}

	first := owners([]string{"client-a", "client-b"})
	second := owners([]string{"client-b", "client-a"})
	if first != second {
		t.Fatalf("owned_by depends on registration order: %q vs %q", first, second)
	}
	if first != "owner-client-a" {
		t.Fatalf("owned_by = %q, want the smallest client ID projection", first)
	}
}

// TestUnlistedFlagToggleAfterCacheWarm covers re-registration after the listing
// cache has been populated.
func TestUnlistedFlagToggleAfterCacheWarm(t *testing.T) {
	r := newTestModelRegistry()
	registerSharedIDClient(r, "client-a", "prov-a", false, "owner-a")
	if _, listed := listingEntry(t, r, "openai", "shared"); !listed {
		t.Fatal("model must start listed")
	}

	// Warm the cached listing, then toggle the flag through re-registration.
	_ = r.GetAvailableModels("openai")
	registerSharedIDClient(r, "client-a", "prov-a", true, "owner-a")
	if _, listed := listingEntry(t, r, "openai", "shared"); listed {
		t.Fatal("re-registering as unlisted must hide the model after the cache is warm")
	}

	registerSharedIDClient(r, "client-a", "prov-a", false, "owner-a")
	if _, listed := listingEntry(t, r, "openai", "shared"); !listed {
		t.Fatal("re-registering as listed must restore the model")
	}
}

func TestUnlistedSharedIDAdditionalRemovalOrders(t *testing.T) {
	t.Run("unlisted first, remove unlisted", func(t *testing.T) {
		r := newTestModelRegistry()
		registerSharedIDClient(r, "client-unlisted", "prov-unlisted", true, "unlisted-owner")
		registerSharedIDClient(r, "client-public", "prov-public", false, "public-owner")

		r.UnregisterClient("client-unlisted")
		entry, listed := listingEntry(t, r, "openai", "shared")
		if !listed {
			t.Fatal("removing an unlisted registration must keep the listed source visible")
		}
		if owner, _ := entry["owned_by"].(string); owner != "public-owner" {
			t.Fatalf("owned_by = %q, want the public owner", owner)
		}
	})

	t.Run("public first, remove public", func(t *testing.T) {
		r := newTestModelRegistry()
		registerSharedIDClient(r, "client-public", "prov-public", false, "public-owner")
		registerSharedIDClient(r, "client-unlisted", "prov-unlisted", true, "unlisted-owner")

		r.UnregisterClient("client-public")
		if _, listed := listingEntry(t, r, "openai", "shared"); listed {
			t.Fatal("removing the only listed registration must hide the shared ID")
		}
	})
}

func TestUnlistedProjectionFallsBackAfterSourceRemoval(t *testing.T) {
	r := newTestModelRegistry()
	registerSharedIDClient(r, "client-a", "prov-a", false, "owner-a")
	registerSharedIDClient(r, "client-b", "prov-b", false, "owner-b")

	entry, listed := listingEntry(t, r, "openai", "shared")
	if !listed {
		t.Fatal("shared ID must be listed")
	}
	if owner, _ := entry["owned_by"].(string); owner != "owner-a" {
		t.Fatalf("owned_by = %q, want the smallest client projection", owner)
	}

	r.UnregisterClient("client-a")
	entry, listed = listingEntry(t, r, "openai", "shared")
	if !listed {
		t.Fatal("shared ID must stay listed after the source client is removed")
	}
	if owner, _ := entry["owned_by"].(string); owner != "owner-b" {
		t.Fatalf("owned_by = %q, want the projection to fall back to client-b", owner)
	}
}

func TestUnlistedSharedIDFlagToggleAfterCacheWarm(t *testing.T) {
	r := newTestModelRegistry()
	registerSharedIDClient(r, "client-a", "prov-a", false, "owner-a")
	registerSharedIDClient(r, "client-b", "prov-b", false, "owner-b")
	if _, listed := listingEntry(t, r, "openai", "shared"); !listed {
		t.Fatal("shared ID must start listed")
	}

	// Warming the cache, then turning the current source unlisted must fall back
	// to the other listed client.
	_ = r.GetAvailableModels("openai")
	registerSharedIDClient(r, "client-a", "prov-a", true, "owner-a")
	entry, listed := listingEntry(t, r, "openai", "shared")
	if !listed {
		t.Fatal("shared ID must stay listed while client-b is listed")
	}
	if owner, _ := entry["owned_by"].(string); owner != "owner-b" {
		t.Fatalf("owned_by = %q, want client-b after the source turned unlisted", owner)
	}

	// Unlisting the last listed client hides the ID; making it listed again
	// restores it through the cache.
	registerSharedIDClient(r, "client-b", "prov-b", true, "owner-b")
	if _, listed := listingEntry(t, r, "openai", "shared"); listed {
		t.Fatal("all sources unlisted must hide the shared ID")
	}
	registerSharedIDClient(r, "client-b", "prov-b", false, "owner-b")
	if _, listed := listingEntry(t, r, "openai", "shared"); !listed {
		t.Fatal("listing the last source again must restore the shared ID")
	}
}

func TestUnlistedWebSearchAggregateIsOrderIndependent(t *testing.T) {
	owners := func(order []string) bool {
		r := newTestModelRegistry()
		flags := map[string]bool{"client-a": false, "client-b": true}
		for _, client := range order {
			r.RegisterClient(client, "prov-"+client, []*ModelInfo{{
				ID:                "shared",
				Object:            "model",
				OwnedBy:           "owner-" + client,
				SupportsWebSearch: flags[client],
			}})
		}
		for _, info := range r.GetAvailableModelInfos() {
			if info.ID == "shared" {
				return info.SupportsWebSearch
			}
		}
		t.Fatalf("order %v: shared ID missing from listing", order)
		return false
	}

	first := owners([]string{"client-a", "client-b"})
	second := owners([]string{"client-b", "client-a"})
	if first != second {
		t.Fatalf("aggregate web search depends on registration order: %v vs %v", first, second)
	}
	if !first {
		t.Fatal("aggregate web search must be true when any listed client supports it")
	}
}

func TestUnlistedReplaceClientModelsToggle(t *testing.T) {
	r := newTestModelRegistry()
	epoch, ok := r.ReplaceClientModels("client-a", "prov-a", 0, []*ModelInfo{{
		ID: "shared", Object: "model", OwnedBy: "owner-a",
	}})
	if !ok {
		t.Fatal("ReplaceClientModels failed")
	}
	if _, listed := listingEntry(t, r, "openai", "shared"); !listed {
		t.Fatal("model must be listed after the first replace")
	}

	if _, ok := r.ReplaceClientModels("client-a", "prov-a", epoch, []*ModelInfo{{
		ID: "shared", Object: "model", OwnedBy: "owner-a", Unlisted: true,
	}}); !ok {
		t.Fatal("ReplaceClientModels (unlisted) failed")
	}
	if _, listed := listingEntry(t, r, "openai", "shared"); listed {
		t.Fatal("replacing with an unlisted model must hide it")
	}

	if _, ok := r.ReplaceClientModels("client-a", "prov-a", epoch+1, []*ModelInfo{{
		ID: "shared", Object: "model", OwnedBy: "owner-a",
	}}); !ok {
		t.Fatal("ReplaceClientModels (listed) failed")
	}
	if _, listed := listingEntry(t, r, "openai", "shared"); !listed {
		t.Fatal("replacing back with a listed model must show it")
	}
}

func TestUnlistedSourceStaysInvalidatedForLateListedClient(t *testing.T) {
	run := func(withRead bool) (string, bool) {
		r := newTestModelRegistry()
		registerSharedIDClient(r, "client-a", "prov-a", false, "owner-a")
		registerSharedIDClient(r, "client-b", "prov-b", false, "owner-b")
		r.UnregisterClient("client-a")
		if withRead {
			if _, listed := listingEntry(t, r, "openai", "shared"); !listed {
				t.Fatal("client-b must stay listed after client-a is removed")
			}
		}
		// client-z is larger than client-b: caching it would depend on whether a
		// listing happened between the removal and this registration.
		registerSharedIDClient(r, "client-z", "prov-z", false, "owner-z")
		entry, listed := listingEntry(t, r, "openai", "shared")
		owner, _ := entry["owned_by"].(string)
		return owner, listed
	}

	ownerWithoutRead, listedWithoutRead := run(false)
	ownerWithRead, listedWithRead := run(true)
	if !listedWithoutRead || !listedWithRead {
		t.Fatal("shared ID must stay listed in both sequences")
	}
	if ownerWithoutRead != ownerWithRead {
		t.Fatalf("projection depends on an intermediate listing: %q vs %q", ownerWithoutRead, ownerWithRead)
	}
	if ownerWithoutRead != "owner-b" {
		t.Fatalf("owned_by = %q, want the smallest listed client (client-b)", ownerWithoutRead)
	}
}

func TestUnlistedSourceInvalidatedLateSmallerClientWins(t *testing.T) {
	r := newTestModelRegistry()
	registerSharedIDClient(r, "client-b", "prov-b", false, "owner-b")
	registerSharedIDClient(r, "client-c", "prov-c", false, "owner-c")
	r.UnregisterClient("client-b")
	registerSharedIDClient(r, "client-a", "prov-a", false, "owner-a")

	entry, listed := listingEntry(t, r, "openai", "shared")
	if !listed {
		t.Fatal("shared ID must be listed")
	}
	if owner, _ := entry["owned_by"].(string); owner != "owner-a" {
		t.Fatalf("owned_by = %q, want the smallest listed client (client-a)", owner)
	}
}
