package gemini

import (
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
)

func TestGeminiModelsResponseUsesConfiguredDisplayName(t *testing.T) {
	const clientID = "gemini-display-name-catalog-test"
	const modelID = "gemini-display-name-catalog-test"
	registryRef := registry.GetGlobalRegistry()
	registryRef.RegisterClient(clientID, "gemini", []*registry.ModelInfo{{
		ID: modelID, Name: modelID, DisplayName: "Configured Gemini Name",
	}})
	t.Cleanup(func() {
		registryRef.UnregisterClient(clientID)
	})

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	NewGeminiAPIHandler(&handlers.BaseAPIHandler{}).GeminiModels(ctx)

	var response struct {
		Models []struct {
			Name        string `json:"name"`
			DisplayName string `json:"displayName"`
		} `json:"models"`
	}
	if errUnmarshal := json.Unmarshal(recorder.Body.Bytes(), &response); errUnmarshal != nil {
		t.Fatalf("decode response: %v", errUnmarshal)
	}
	for _, model := range response.Models {
		if model.Name == "models/"+modelID {
			if model.DisplayName != "Configured Gemini Name" {
				t.Fatalf("displayName = %q, want Configured Gemini Name", model.DisplayName)
			}
			return
		}
	}
	t.Fatalf("model %q not found in response", modelID)
}

func TestGeminiModelsResponseDeterministicOrderAcrossCacheRebuilds(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const prefix = "issue9263-gemini-order-"
	const clientA = "issue9263-gemini-order-client-a"
	const clientB = "issue9263-gemini-order-client-b"

	modelsA := []*registry.ModelInfo{
		{ID: prefix + "gpt-5.6-terra", OwnedBy: "openai"},
		{ID: prefix + "aistudio-helium", OwnedBy: "google"},
		{ID: prefix + "gpt-image-2.6-flare", OwnedBy: "openai"},
		{ID: prefix + "codex-auto-review", OwnedBy: "openai"},
	}
	modelsB := []*registry.ModelInfo{
		{ID: prefix + "zeta", OwnedBy: "google"},
		{ID: prefix + "alpha", Name: "models/" + prefix + "alpha", OwnedBy: "google"},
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
		"models/" + prefix + "aistudio-helium",
		"models/" + prefix + "alpha",
		"models/" + prefix + "beta",
		"models/" + prefix + "codex-auto-review",
		"models/" + prefix + "gpt-5.6-terra",
		"models/" + prefix + "gpt-image-2.6-flare",
		"models/" + prefix + "middle",
		"models/" + prefix + "zeta",
	}

	handler := NewGeminiAPIHandler(&handlers.BaseAPIHandler{})
	for iter := 0; iter < 15; iter++ {
		registryRef.RegisterClient(clientB, "gemini", modelsB)

		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		handler.GeminiModels(ctx)

		var response struct {
			Models []struct {
				Name string `json:"name"`
			} `json:"models"`
		}
		if errUnmarshal := json.Unmarshal(recorder.Body.Bytes(), &response); errUnmarshal != nil {
			t.Fatalf("iter %d decode response: %v", iter, errUnmarshal)
		}

		got := make([]string, 0, len(want))
		for _, model := range response.Models {
			if strings.HasPrefix(model.Name, "models/"+prefix) {
				got = append(got, model.Name)
			}
		}
		if !slices.Equal(got, want) {
			t.Fatalf("iter %d /v1beta/models order = %v, want %v", iter, got, want)
		}
	}
}
