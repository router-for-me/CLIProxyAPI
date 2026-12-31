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

	const prefix = "issue9461-thinking-levels-"
	const client = "issue9461-thinking-levels-client"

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
		Data []struct {
			ID             string   `json:"id"`
			ThinkingLevels []string `json:"thinking_levels"`
		} `json:"data"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	byID := make(map[string][]string, len(response.Data))
	for _, m := range response.Data {
		byID[m.ID] = m.ThinkingLevels
	}

	if levels, ok := byID[prefix+"with-levels"]; !ok || len(levels) != 2 || levels[0] != "high" || levels[1] != "max" {
		got := byID[prefix+"with-levels"]
		t.Fatalf("with-levels: expected [high max], got %v (ok=%v)", got, ok)
	}

	if levels, ok := byID[prefix+"without-levels"]; ok && len(levels) > 0 {
		t.Fatalf("without-levels: expected no thinking_levels, got %v", levels)
	}

	if levels, ok := byID[prefix+"empty-levels"]; ok && len(levels) > 0 {
		t.Fatalf("empty-levels: expected no thinking_levels, got %v", levels)
	}
}
