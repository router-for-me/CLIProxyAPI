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
