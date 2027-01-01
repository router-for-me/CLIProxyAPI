package registry

import (
	"slices"
	"testing"
	"time"
)

func TestGetAvailableModelsReturnsClonedSnapshots(t *testing.T) {
	r := newTestModelRegistry()
	r.RegisterClient("client-1", "OpenAI", []*ModelInfo{{ID: "m1", OwnedBy: "team-a", DisplayName: "Model One"}})

	first := r.GetAvailableModels("openai")
	if len(first) != 1 {
		t.Fatalf("expected 1 model, got %d", len(first))
	}
	first[0]["id"] = "mutated"
	first[0]["display_name"] = "Mutated"

	second := r.GetAvailableModels("openai")
	if got := second[0]["id"]; got != "m1" {
		t.Fatalf("expected cached snapshot to stay isolated, got id %v", got)
	}
	if got := second[0]["display_name"]; got != "Model One" {
		t.Fatalf("expected cached snapshot to stay isolated, got display_name %v", got)
	}
}

func TestGetAvailableModelsClaudeIncludesTokenLimits(t *testing.T) {
	r := newTestModelRegistry()
	r.RegisterClient("client-1", "Claude", []*ModelInfo{
		{ID: "claude-sonnet-4-6", OwnedBy: "anthropic", Type: "claude", Created: 1771372800, Description: "Anthropic's agentic Sonnet model", ContextLength: 200000, MaxCompletionTokens: 64000},
		{ID: "claude-no-limits", OwnedBy: "anthropic", Type: "claude"},
	})

	models := r.GetAvailableModels("claude")
	byID := make(map[string]map[string]any, len(models))
	for _, m := range models {
		id, _ := m["id"].(string)
		byID[id] = m
	}

	withLimits, ok := byID["claude-sonnet-4-6"]
	if !ok {
		t.Fatalf("expected claude-sonnet-4-6 in available models, got %v", byID)
	}
	if got := withLimits["max_input_tokens"]; got != 200000 {
		t.Fatalf("expected max_input_tokens 200000, got %v", got)
	}
	if got := withLimits["max_tokens"]; got != 64000 {
		t.Fatalf("expected max_tokens 64000, got %v", got)
	}
	if got := withLimits["created_at"]; got != "2026-02-18T00:00:00Z" {
		t.Fatalf("expected created_at as RFC 3339 string, got %v", got)
	}
	if got := withLimits["description"]; got != "Anthropic's agentic Sonnet model" {
		t.Fatalf("expected description to be carried through, got %v", got)
	}

	withDefaults, ok := byID["claude-no-limits"]
	if !ok {
		t.Fatalf("expected claude-no-limits in available models, got %v", byID)
	}
	if got := withDefaults["max_input_tokens"]; got != DefaultClaudeMaxInputTokens {
		t.Fatalf("expected fallback max_input_tokens %d, got %v", DefaultClaudeMaxInputTokens, got)
	}
	if got := withDefaults["max_tokens"]; got != DefaultClaudeMaxOutputTokens {
		t.Fatalf("expected fallback max_tokens %d, got %v", DefaultClaudeMaxOutputTokens, got)
	}
	if got := withDefaults["display_name"]; got != "claude-no-limits" {
		t.Fatalf("expected display_name to fall back to id, got %v", got)
	}
	if got := withDefaults["type"]; got != "model" {
		t.Fatalf("expected type to default to model, got %v", got)
	}
	if _, exists := withDefaults["description"]; exists {
		t.Fatalf("expected description to be omitted when empty, got %v", withDefaults)
	}
}

func TestGetAvailableModelsGeminiIncludesTokenLimits(t *testing.T) {
	r := newTestModelRegistry()
	r.RegisterClient("client-1", "gemini", []*ModelInfo{
		{
			ID:                  "gemini-3.8-flash",
			Name:                "models/gemini-3.8-flash",
			DisplayName:         "Gemini 3.8 Flash",
			ContextLength:       1048576,
			MaxCompletionTokens: 65536,
		},
		{
			ID:               "gemini-2.5-pro",
			Name:             "models/gemini-2.5-pro",
			DisplayName:      "Gemini 2.5 Pro",
			InputTokenLimit:  1048576,
			OutputTokenLimit: 65536,
		},
		{
			ID:   "gemini-no-limits",
			Name: "models/gemini-no-limits",
		},
	})

	models := r.GetAvailableModels("gemini")
	byName := make(map[string]map[string]any, len(models))
	for _, m := range models {
		name, _ := m["name"].(string)
		byName[name] = m
	}

	fromContext, ok := byName["models/gemini-3.8-flash"]
	if !ok {
		t.Fatalf("expected models/gemini-3.8-flash in available models, got %v", byName)
	}
	if got := fromContext["inputTokenLimit"]; got != 1048576 {
		t.Fatalf("gemini-3.8-flash inputTokenLimit = %v, want 1048576", got)
	}
	if got := fromContext["outputTokenLimit"]; got != 65536 {
		t.Fatalf("gemini-3.8-flash outputTokenLimit = %v, want 65536", got)
	}

	fromExplicit, ok := byName["models/gemini-2.5-pro"]
	if !ok {
		t.Fatalf("expected models/gemini-2.5-pro in available models, got %v", byName)
	}
	if got := fromExplicit["inputTokenLimit"]; got != 1048576 {
		t.Fatalf("gemini-2.5-pro inputTokenLimit = %v, want 1048576", got)
	}
	if got := fromExplicit["outputTokenLimit"]; got != 65536 {
		t.Fatalf("gemini-2.5-pro outputTokenLimit = %v, want 65536", got)
	}

	noLimits, ok := byName["models/gemini-no-limits"]
	if !ok {
		t.Fatalf("expected models/gemini-no-limits in available models, got %v", byName)
	}
	if _, exists := noLimits["inputTokenLimit"]; exists {
		t.Fatalf("expected inputTokenLimit to be omitted when unknown, got %v", noLimits)
	}
	if _, exists := noLimits["outputTokenLimit"]; exists {
		t.Fatalf("expected outputTokenLimit to be omitted when unknown, got %v", noLimits)
	}
}

func TestGetAvailableModelsInvalidatesCacheOnRegistryChanges(t *testing.T) {
	r := newTestModelRegistry()
	r.RegisterClient("client-1", "OpenAI", []*ModelInfo{{ID: "m1", OwnedBy: "team-a", DisplayName: "Model One"}})

	models := r.GetAvailableModels("openai")
	if len(models) != 1 {
		t.Fatalf("expected 1 model, got %d", len(models))
	}
	if got := models[0]["display_name"]; got != "Model One" {
		t.Fatalf("expected initial display_name Model One, got %v", got)
	}

	r.RegisterClient("client-1", "OpenAI", []*ModelInfo{{ID: "m1", OwnedBy: "team-a", DisplayName: "Model One Updated"}})
	models = r.GetAvailableModels("openai")
	if got := models[0]["display_name"]; got != "Model One Updated" {
		t.Fatalf("expected updated display_name after cache invalidation, got %v", got)
	}

	r.SuspendClientModel("client-1", "m1", "manual")
	models = r.GetAvailableModels("openai")
	if len(models) != 0 {
		t.Fatalf("expected no available models after suspension, got %d", len(models))
	}

	r.ResumeClientModel("client-1", "m1")
	models = r.GetAvailableModels("openai")
	if len(models) != 1 {
		t.Fatalf("expected model to reappear after resume, got %d", len(models))
	}
}

func TestGetAvailableModelsReturnsDeterministicOrderAcrossCacheRebuilds(t *testing.T) {
	baseNow := time.Date(2026, 12, 22, 8, 0, 0, 0, time.UTC)
	mockNow := baseNow

	r := newTestModelRegistry()
	r.nowFunc = func() time.Time { return mockNow }

	geminiModels := []*ModelInfo{
		{ID: "gemini-helium", Name: "models/gemini-helium", OwnedBy: "google"},
		{ID: "aistudio-helium", OwnedBy: "google"},
		{ID: "gemini-2.5-pro", Name: "models/gemini-2.5-pro", OwnedBy: "google"},
	}
	codexModels := []*ModelInfo{
		{ID: "gpt-5.6-terra", OwnedBy: "openai"},
		{ID: "gpt-image-2.6-flare", OwnedBy: "openai"},
		{ID: "codex-auto-review", OwnedBy: "openai"},
	}
	claudeModels := []*ModelInfo{
		{ID: "claude-opus-5.6", OwnedBy: "anthropic"},
		{ID: "zeta-model", OwnedBy: "anthropic"},
		{ID: "alpha-model", OwnedBy: "anthropic"},
		{ID: "beta-model", OwnedBy: "anthropic"},
		{ID: " beta-model ", OwnedBy: "anthropic"},
	}

	r.RegisterClient("gemini-client", "gemini", geminiModels)
	r.RegisterClient("codex-client", "codex", codexModels)
	r.RegisterClient("claude-client", "claude", claudeModels)

	wantIDs := []string{
		"aistudio-helium",
		"alpha-model",
		" beta-model ",
		"beta-model",
		"claude-opus-5.6",
		"codex-auto-review",
		"gemini-2.5-pro",
		"gemini-helium",
		"gpt-5.6-terra",
		"gpt-image-2.6-flare",
		"zeta-model",
	}
	wantGeminiNames := []string{
		"aistudio-helium",
		"alpha-model",
		" beta-model ",
		"beta-model",
		"claude-opus-5.6",
		"codex-auto-review",
		"models/gemini-2.5-pro",
		"models/gemini-helium",
		"gpt-5.6-terra",
		"gpt-image-2.6-flare",
		"zeta-model",
	}

	extractField := func(models []map[string]any, field string) []string {
		out := make([]string, 0, len(models))
		for _, m := range models {
			val, _ := m[field].(string)
			out = append(out, val)
		}
		return out
	}

	for iter := 0; iter < 20; iter++ {
		// Simulate periodic credential refresh with an unchanged model set,
		// which invalidates availableModelsCache.
		r.RegisterClient("gemini-client", "gemini", geminiModels)

		for _, tc := range []struct {
			handlerType string
			field       string
			want        []string
		}{
			{handlerType: "openai", field: "id", want: wantIDs},
			{handlerType: "gemini", field: "name", want: wantGeminiNames},
			{handlerType: "claude", field: "id", want: wantIDs},
			{handlerType: "custom", field: "id", want: wantIDs},
		} {
			got := extractField(r.GetAvailableModels(tc.handlerType), tc.field)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("iter %d handlerType=%q order = %v, want %v", iter, tc.handlerType, got, tc.want)
			}
		}
	}

	// Verify unavailable models with bounded suspension deadlines still govern cache expiry
	// and return in their deterministic sorted position once the deadline passes.
	deadline := baseNow.Add(time.Minute)
	epoch := r.ClientRegistrationEpoch("codex-client")
	if !r.ApplyClientModelProjections("codex-client", epoch, 1, []ClientModelProjection{
		{ModelID: "gpt-5.6-terra"},
		{ModelID: "gpt-image-2.6-flare"},
		{ModelID: "codex-auto-review", Suspended: true, SuspendReason: "transient", SuspendUntil: deadline},
	}) {
		t.Fatal("expected projection to apply")
	}

	duringIDs := extractField(r.GetAvailableModels("openai"), "id")
	wantDuring := []string{
		"aistudio-helium",
		"alpha-model",
		" beta-model ",
		"beta-model",
		"claude-opus-5.6",
		"gemini-2.5-pro",
		"gemini-helium",
		"gpt-5.6-terra",
		"gpt-image-2.6-flare",
		"zeta-model",
	}
	if !slices.Equal(duringIDs, wantDuring) {
		t.Fatalf("during suspension order = %v, want %v", duringIDs, wantDuring)
	}
	if cached := r.availableModelsCache["openai"]; !cached.expiresAt.Equal(deadline) {
		t.Fatalf("availableModelsCache expiresAt = %v, want %v", cached.expiresAt, deadline)
	}

	mockNow = deadline
	afterIDs := extractField(r.GetAvailableModels("openai"), "id")
	if !slices.Equal(afterIDs, wantIDs) {
		t.Fatalf("after deadline order = %v, want %v", afterIDs, wantIDs)
	}
}
