package registry

import (
	"reflect"
	"testing"
	"time"
)

func TestModelRegistryGetAvailableModelCatalog(t *testing.T) {
	baseNow := time.Date(2026, 12, 21, 2, 0, 0, 0, time.UTC)
	mockNow := baseNow

	r := newTestModelRegistry()
	r.nowFunc = func() time.Time { return mockNow }

	r.RegisterClient("claude-1", "claude", []*ModelInfo{
		{
			ID:                  "shared-model",
			DisplayName:         "Shared Model",
			OwnedBy:             "anthropic",
			SupportedParameters: []string{"temperature"},
		},
		{
			ID:          "alpha-model",
			DisplayName: "Alpha Model",
			OwnedBy:     "anthropic",
		},
	})
	r.RegisterClient("openai-1", "openai", []*ModelInfo{
		{
			ID:                  "shared-model",
			DisplayName:         "Shared Model",
			OwnedBy:             "openai",
			SupportedParameters: []string{"temperature"},
		},
	})
	r.RegisterClient("openai-2", "openai", []*ModelInfo{
		{
			ID:                  "shared-model",
			DisplayName:         "Shared Model",
			OwnedBy:             "openai",
			SupportedParameters: []string{"temperature"},
		},
	})
	r.RegisterClient("disabled-only", "gemini", []*ModelInfo{
		{
			ID:          "disabled-model",
			DisplayName: "Disabled Model",
		},
	})
	r.SuspendClientModel("disabled-only", "disabled-model", "disabled")

	r.RegisterClient("quota-only", "codex", []*ModelInfo{
		{
			ID:          "quota-model",
			DisplayName: "Quota Model",
		},
	})
	r.SetModelQuotaExceeded("quota-only", "quota-model")

	// Suspend one provider on shared-model to confirm only available providers are listed.
	r.SuspendClientModel("claude-1", "shared-model", "disabled")

	entries := r.GetAvailableModelCatalog()
	ids := make([]string, 0, len(entries))
	byID := make(map[string]AvailableModelCatalogEntry, len(entries))
	for _, entry := range entries {
		ids = append(ids, entry.Info.ID)
		byID[entry.Info.ID] = entry
	}
	wantIDs := []string{"alpha-model", "quota-model", "shared-model"}
	if !reflect.DeepEqual(ids, wantIDs) {
		t.Fatalf("catalog IDs = %v, want %v", ids, wantIDs)
	}
	if !reflect.DeepEqual(byID["shared-model"].Providers, []string{"openai"}) {
		t.Fatalf("shared-model providers = %v, want [openai]", byID["shared-model"].Providers)
	}
	if !reflect.DeepEqual(byID["quota-model"].Providers, []string{"codex"}) {
		t.Fatalf("quota-model providers = %v, want [codex]", byID["quota-model"].Providers)
	}

	// Resume claude-1 and verify provider ordering puts openai (2 clients) ahead of claude (1 client).
	r.ResumeClientModel("claude-1", "shared-model")
	entriesResumed := r.GetAvailableModelCatalog()
	var sharedEntry AvailableModelCatalogEntry
	for _, entry := range entriesResumed {
		if entry.Info.ID == "shared-model" {
			sharedEntry = entry
			break
		}
	}
	if !reflect.DeepEqual(sharedEntry.Providers, []string{"openai", "claude"}) {
		t.Fatalf("resumed shared-model providers = %v, want [openai claude]", sharedEntry.Providers)
	}

	// Verify bounded transient suspension excludes model before deadline and restores it after.
	deadline := baseNow.Add(time.Minute)
	epoch := r.ClientRegistrationEpoch("claude-1")
	if !r.ApplyClientModelProjections("claude-1", epoch, 1, []ClientModelProjection{
		{ModelID: "alpha-model", Suspended: true, SuspendReason: "transient", SuspendUntil: deadline},
		{ModelID: "shared-model"},
	}) {
		t.Fatal("expected projection to apply")
	}
	for _, entry := range r.GetAvailableModelCatalog() {
		if entry.Info.ID == "alpha-model" {
			t.Fatal("alpha-model should be hidden during active transient suspension")
		}
	}
	mockNow = deadline
	foundAlpha := false
	for _, entry := range r.GetAvailableModelCatalog() {
		if entry.Info.ID == "alpha-model" {
			foundAlpha = true
			break
		}
	}
	if !foundAlpha {
		t.Fatal("alpha-model should be restored once transient suspension deadline expires")
	}

	// Verify provider-filtered catalog stays a strict subset of globally published models:
	// provider A in quota cooldown + provider B disabled hides the model globally, so filtering
	// by provider A must also exclude it.
	r.RegisterClient("mixed-prov-a", "provider-a", []*ModelInfo{
		{ID: "mixed-hidden-model", DisplayName: "Mixed Hidden A"},
	})
	r.RegisterClient("mixed-prov-b", "provider-b", []*ModelInfo{
		{ID: "mixed-hidden-model", DisplayName: "Mixed Hidden B"},
	})
	r.SetModelQuotaExceeded("mixed-prov-a", "mixed-hidden-model")
	r.SuspendClientModel("mixed-prov-b", "mixed-hidden-model", "disabled")
	for _, entry := range r.GetAvailableModelCatalog() {
		if entry.Info.ID == "mixed-hidden-model" {
			t.Fatal("mixed-hidden-model should be hidden from global catalog")
		}
	}
	if provAEntries := r.GetAvailableModelCatalogByProvider("provider-a"); len(provAEntries) != 0 {
		t.Fatalf("GetAvailableModelCatalogByProvider(provider-a) = %+v, want empty when globally hidden", provAEntries)
	}

	// Verify provider-filtered catalog returns deterministic provider metadata across repeated calls
	// even when multiple credentials under the same provider register different metadata.
	r.RegisterClient("multi-cred-1", "custom-prov", []*ModelInfo{
		{
			ID:            "multi-cred-model",
			DisplayName:   "First Credential Metadata",
			ContextLength: 100000,
			Thinking:      &ThinkingSupport{Levels: []string{"low"}, Modes: []string{"standard"}},
		},
	})
	r.RegisterClient("multi-cred-2", "custom-prov", []*ModelInfo{
		{
			ID:            "multi-cred-model",
			DisplayName:   "Second Credential Metadata",
			ContextLength: 200000,
			Thinking:      &ThinkingSupport{Levels: []string{"low", "high"}, Modes: []string{"ultra", "persistent"}},
		},
	})
	for i := 0; i < 20; i++ {
		provEntries := r.GetAvailableModelCatalogByProvider("custom-prov")
		if len(provEntries) != 1 ||
			provEntries[0].Info.DisplayName != "Second Credential Metadata" ||
			provEntries[0].Info.ContextLength != 200000 ||
			provEntries[0].Info.Thinking == nil ||
			!reflect.DeepEqual(provEntries[0].Info.Thinking.Modes, []string{"ultra", "persistent"}) ||
			!reflect.DeepEqual(provEntries[0].Providers, []string{"custom-prov"}) {
			t.Fatalf("iteration %d: unstable provider catalog metadata = %+v", i, provEntries)
		}
	}

	// Mutating returned entry must not affect subsequent catalog calls.
	sharedEntry.Info.DisplayName = "mutated"
	sharedEntry.Info.SupportedParameters[0] = "mutated"
	sharedEntry.Providers[0] = "mutated"
	for _, entry := range r.GetAvailableModelCatalog() {
		if entry.Info.ID == "shared-model" {
			if entry.Info.DisplayName != "Shared Model" {
				t.Fatalf("registry DisplayName mutated to %q", entry.Info.DisplayName)
			}
			if len(entry.Info.SupportedParameters) != 1 || entry.Info.SupportedParameters[0] != "temperature" {
				t.Fatalf("registry SupportedParameters mutated to %v", entry.Info.SupportedParameters)
			}
			if !reflect.DeepEqual(entry.Providers, []string{"openai", "claude"}) {
				t.Fatalf("registry Providers mutated to %v", entry.Providers)
			}
		}
	}
}
