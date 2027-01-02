package registry

import "testing"

func TestGetAvailableModelsOpenAIIncludesThinkingLevels(t *testing.T) {
	r := newTestModelRegistry()
	r.RegisterClient("client-thinking-levels", "OpenAI", []*ModelInfo{
		{ID: "model-with-levels", OwnedBy: "team-a", Thinking: &ThinkingSupport{Levels: []string{"low", "high", "max"}}},
		{ID: "model-without-levels", OwnedBy: "team-a"},
		{ID: "model-nil-thinking", OwnedBy: "team-a", Thinking: nil},
	})

	models := r.GetAvailableModels("openai")
	byID := make(map[string]map[string]any, len(models))
	for _, m := range models {
		id, _ := m["id"].(string)
		byID[id] = m
	}

	m1, ok := byID["model-with-levels"]
	if !ok {
		t.Fatalf("model-with-levels not found in openai models")
	}
	levels, ok := m1["thinking_levels"].([]string)
	if !ok {
		t.Fatalf("expected thinking_levels []string, got %T", m1["thinking_levels"])
	}
	if len(levels) != 3 || levels[0] != "low" || levels[1] != "high" || levels[2] != "max" {
		t.Fatalf("thinking_levels = %v, want [low high max]", levels)
	}

	m2, ok := byID["model-without-levels"]
	if !ok {
		t.Fatalf("model-without-levels not found")
	}
	if _, exists := m2["thinking_levels"]; exists {
		t.Fatalf("model-without-levels should not have thinking_levels")
	}

	m3, ok := byID["model-nil-thinking"]
	if !ok {
		t.Fatalf("model-nil-thinking not found")
	}
	if _, exists := m3["thinking_levels"]; exists {
		t.Fatalf("model-nil-thinking should not have thinking_levels")
	}
}

func TestGetAvailableModelsThinkingLevelsDoesNotMutateRegistry(t *testing.T) {
	r := newTestModelRegistry()
	r.RegisterClient("client-snapshot", "OpenAI", []*ModelInfo{
		{ID: "snapshot-model", OwnedBy: "team-a", Thinking: &ThinkingSupport{Levels: []string{"high", "max"}}},
	})

	first := r.GetAvailableModels("openai")
	levels, _ := first[0]["thinking_levels"].([]string)
	levels[0] = "mutated"

	info := r.GetModelInfo("snapshot-model", "")
	if info == nil || info.Thinking == nil {
		t.Fatalf("GetModelInfo returned nil for snapshot-model")
	}
	if got := info.Thinking.Levels[0]; got != "high" {
		t.Fatalf("registry state mutated: Thinking.Levels[0] = %q, want %q", got, "high")
	}
}
