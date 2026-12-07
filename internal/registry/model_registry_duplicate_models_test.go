package registry

import "testing"

func TestRegisterClientDeduplicatesDuplicateModels(t *testing.T) {
	t.Run("initial registration with duplicates", func(t *testing.T) {
		r := newTestModelRegistry()
		r.RegisterClient("client-1", "openai", []*ModelInfo{
			{ID: "dup-model", OwnedBy: "openai", DisplayName: "First"},
			{ID: "dup-model", OwnedBy: "openai", DisplayName: "Second"},
		})

		reg := r.models["dup-model"]
		if reg == nil {
			t.Fatal("expected dup-model registration to exist")
		}
		if reg.Count != 1 {
			t.Fatalf("registration.Count = %d, want 1", reg.Count)
		}
		if got := reg.Providers["openai"]; got != 1 {
			t.Fatalf("registration.Providers[openai] = %d, want 1", got)
		}
		if got := len(r.clientModels["client-1"]); got != 1 {
			t.Fatalf("len(clientModels[client-1]) = %d, want 1", got)
		}
		if got := r.GetModelCount("dup-model"); got != 1 {
			t.Fatalf("GetModelCount(dup-model) = %d, want 1", got)
		}

		// Suspending the sole client must hide the model in every availability view.
		r.SuspendClientModel("client-1", "dup-model", "manual")
		if got := r.GetModelCount("dup-model"); got != 0 {
			t.Fatalf("GetModelCount after suspension = %d, want 0", got)
		}
		if got := len(r.GetAvailableModels("openai")); got != 0 {
			t.Fatalf("GetAvailableModels after suspension = %d, want 0", got)
		}
		if got := len(r.GetAvailableModelInfos()); got != 0 {
			t.Fatalf("GetAvailableModelInfos after suspension = %d, want 0", got)
		}
		if got := len(r.GetAvailableModelsByProvider("openai")); got != 0 {
			t.Fatalf("GetAvailableModelsByProvider after suspension = %d, want 0", got)
		}

		// Quota exhaustion on the sole client must also reduce available count to 0.
		r.ResumeClientModel("client-1", "dup-model")
		r.SetModelQuotaExceeded("client-1", "dup-model")
		if got := r.GetModelCount("dup-model"); got != 0 {
			t.Fatalf("GetModelCount after quota exceeded = %d, want 0", got)
		}

		r.UnregisterClient("client-1")
		if _, exists := r.models["dup-model"]; exists {
			t.Fatal("expected dup-model to be removed after sole client unregisters")
		}
	})

	t.Run("reconciliation and replace with duplicates", func(t *testing.T) {
		r := newTestModelRegistry()
		r.RegisterClient("client-1", "openai", []*ModelInfo{
			{ID: "dup-model", OwnedBy: "openai"},
		})

		// Re-registering with duplicate entries must not inflate counts.
		r.RegisterClient("client-1", "openai", []*ModelInfo{
			{ID: "dup-model", OwnedBy: "openai"},
			{ID: "dup-model", OwnedBy: "openai"},
			{ID: "added-model", OwnedBy: "openai"},
			{ID: "added-model", OwnedBy: "openai"},
		})

		for _, id := range []string{"dup-model", "added-model"} {
			reg := r.models[id]
			if reg == nil {
				t.Fatalf("expected %s registration to exist", id)
			}
			if reg.Count != 1 {
				t.Fatalf("%s registration.Count = %d, want 1", id, reg.Count)
			}
			if got := reg.Providers["openai"]; got != 1 {
				t.Fatalf("%s registration.Providers[openai] = %d, want 1", id, got)
			}
		}

		// Conditional replacement with duplicates preserves suspension and keeps count accurate.
		epoch := r.ClientRegistrationEpoch("client-1")
		if !r.ApplyClientModelProjections("client-1", epoch, 1, []ClientModelProjection{
			{ModelID: "dup-model", Suspended: true, SuspendReason: "disabled"},
		}) {
			t.Fatal("expected projection to apply")
		}
		if _, ok := r.ReplaceClientModels("client-1", "openai", epoch, []*ModelInfo{
			{ID: "dup-model", OwnedBy: "openai"},
			{ID: "dup-model", OwnedBy: "openai"},
		}); !ok {
			t.Fatal("expected ReplaceClientModels to succeed")
		}
		if reg := r.models["dup-model"]; reg == nil || reg.Count != 1 {
			t.Fatalf("dup-model Count after ReplaceClientModels = %v, want 1", reg)
		}
		if _, exists := r.models["added-model"]; exists {
			t.Fatal("expected added-model to be removed after ReplaceClientModels")
		}
		if got := len(r.GetAvailableModels("openai")); got != 0 {
			t.Fatalf("GetAvailableModels after disabled replacement = %d, want 0", got)
		}
		if got := len(r.GetAvailableModelsByProvider("openai")); got != 0 {
			t.Fatalf("GetAvailableModelsByProvider after disabled replacement = %d, want 0", got)
		}

		// Provider change with duplicate entries migrates provider count cleanly.
		r.RegisterClient("client-1", "claude", []*ModelInfo{
			{ID: "dup-model", OwnedBy: "anthropic"},
			{ID: "dup-model", OwnedBy: "anthropic"},
		})
		reg := r.models["dup-model"]
		if reg == nil || reg.Count != 1 {
			t.Fatalf("dup-model Count after provider switch = %v, want 1", reg)
		}
		if _, hasOld := reg.Providers["openai"]; hasOld {
			t.Fatalf("expected old provider openai to be removed, got %v", reg.Providers)
		}
		if got := reg.Providers["claude"]; got != 1 {
			t.Fatalf("registration.Providers[claude] = %d, want 1", got)
		}
	})

	t.Run("multiple clients with duplicate models", func(t *testing.T) {
		r := newTestModelRegistry()
		r.RegisterClient("client-1", "openai", []*ModelInfo{
			{ID: "shared", OwnedBy: "openai"},
			{ID: "shared", OwnedBy: "openai"},
		})
		r.RegisterClient("client-2", "openai", []*ModelInfo{
			{ID: "shared", OwnedBy: "openai"},
		})

		if got := r.GetModelCount("shared"); got != 2 {
			t.Fatalf("GetModelCount(shared) = %d, want 2", got)
		}
		r.SuspendClientModel("client-1", "shared", "manual")
		if got := r.GetModelCount("shared"); got != 1 {
			t.Fatalf("GetModelCount(shared) after client-1 suspended = %d, want 1", got)
		}
		r.SuspendClientModel("client-2", "shared", "manual")
		if got := r.GetModelCount("shared"); got != 0 {
			t.Fatalf("GetModelCount(shared) after both suspended = %d, want 0", got)
		}
		if got := len(r.GetAvailableModels("openai")); got != 0 {
			t.Fatalf("GetAvailableModels(openai) after both suspended = %d, want 0", got)
		}
	})
}
