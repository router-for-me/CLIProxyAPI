package openai

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
)

func TestOpenAIModelsIncludesThinkingLevels(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const prefix = "pr9461-thinking-levels-"
	const client = "pr9461-thinking-levels-client"

	models := []*registry.ModelInfo{
		{ID: prefix + "with-levels", OwnedBy: "team-a", Thinking: &registry.ThinkingSupport{Levels: []string{"high", "max"}}},
		{ID: prefix + "without-levels", OwnedBy: "team-a"},
		{ID: prefix + "empty-levels", OwnedBy: "team-a", Thinking: &registry.ThinkingSupport{}},
	}

	registryRef := registry.GetGlobalRegistry()
	registryRef.RegisterClient(client, "openai", models)
	t.Cleanup(func() {
		registryRef.UnregisterClient(client)
	})

	handler := NewOpenAIAPIHandler(&handlers.BaseAPIHandler{})

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	handler.OpenAIModels(ctx)

	var response struct {
		Data []map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	byID := make(map[string]map[string]json.RawMessage, len(response.Data))
	for _, m := range response.Data {
		var id string
		if rawID, ok := m["id"]; ok {
			_ = json.Unmarshal(rawID, &id)
		}
		byID[id] = m
	}

	m1, ok := byID[prefix+"with-levels"]
	if !ok {
		t.Fatalf("with-levels not found in response")
	}
	rawLevels, exists := m1["thinking_levels"]
	if !exists {
		t.Fatalf("with-levels: thinking_levels key missing from response")
	}
	var levels []string
	if err := json.Unmarshal(rawLevels, &levels); err != nil {
		t.Fatalf("with-levels: decode thinking_levels: %v", err)
	}
	if len(levels) != 2 || levels[0] != "high" || levels[1] != "max" {
		t.Fatalf("with-levels: thinking_levels = %v, want [high max]", levels)
	}

	m2, ok := byID[prefix+"without-levels"]
	if !ok {
		t.Fatalf("without-levels not found in response")
	}
	if _, exists := m2["thinking_levels"]; exists {
		t.Fatalf("without-levels: thinking_levels key should be absent")
	}

	m3, ok := byID[prefix+"empty-levels"]
	if !ok {
		t.Fatalf("empty-levels not found in response")
	}
	if _, exists := m3["thinking_levels"]; exists {
		t.Fatalf("empty-levels: thinking_levels key should be absent")
	}
}
