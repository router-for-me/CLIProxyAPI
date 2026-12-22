package openai

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
)

func TestOpenAIModelsResponseDeterministicOrderAcrossCacheRebuilds(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const prefix = "issue9263-openai-order-"
	const clientA = "issue9263-openai-order-client-a"
	const clientB = "issue9263-openai-order-client-b"

	modelsA := []*registry.ModelInfo{
		{ID: prefix + "gpt-5.6-terra", OwnedBy: "openai"},
		{ID: prefix + "aistudio-helium", OwnedBy: "google"},
		{ID: prefix + "gpt-image-2.6-flare", OwnedBy: "openai"},
		{ID: prefix + "codex-auto-review", OwnedBy: "openai"},
	}
	modelsB := []*registry.ModelInfo{
		{ID: prefix + "zeta", OwnedBy: "google"},
		{ID: prefix + "alpha", OwnedBy: "google"},
		{ID: prefix + "middle", OwnedBy: "google"},
		{ID: prefix + "beta", OwnedBy: "google"},
	}

	registryRef := registry.GetGlobalRegistry()
	registryRef.RegisterClient(clientA, "codex", modelsA)
	registryRef.RegisterClient(clientB, "gemini", modelsB)
	t.Cleanup(func() {
		registryRef.UnregisterClient(clientA)
		registryRef.UnregisterClient(clientB)
	})

	want := []string{
		prefix + "aistudio-helium",
		prefix + "alpha",
		prefix + "beta",
		prefix + "codex-auto-review",
		prefix + "gpt-5.6-terra",
		prefix + "gpt-image-2.6-flare",
		prefix + "middle",
		prefix + "zeta",
	}

	handler := NewOpenAIAPIHandler(&handlers.BaseAPIHandler{})
	for iter := 0; iter < 15; iter++ {
		registryRef.RegisterClient(clientB, "gemini", modelsB)

		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Request = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		handler.OpenAIModels(ctx)

		var response struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		if errUnmarshal := json.Unmarshal(recorder.Body.Bytes(), &response); errUnmarshal != nil {
			t.Fatalf("iter %d decode response: %v", iter, errUnmarshal)
		}

		got := make([]string, 0, len(want))
		for _, model := range response.Data {
			if strings.HasPrefix(model.ID, prefix) {
				got = append(got, model.ID)
			}
		}
		if !slices.Equal(got, want) {
			t.Fatalf("iter %d /v1/models order = %v, want %v", iter, got, want)
		}
	}
}
