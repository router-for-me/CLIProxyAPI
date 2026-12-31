package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/home"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

func TestHomeModelsIncludeThinkingLevels(t *testing.T) {
	payload := `{"openai":[
		{"id":"home-with-levels","name":"home-with-levels","owned_by":"team-a","thinking":{"levels":["high","max"]}},
		{"id":"home-empty-thinking","name":"home-empty-thinking","owned_by":"team-a","thinking":{}},
		{"id":"home-no-thinking","name":"home-no-thinking","owned_by":"team-b"}
	]}`

	server := newTestServer(t)
	server.cfg.Home.Enabled = true
	engine := gin.New()
	engine.GET("/v1/models", server.unifiedModelsHandler(nil, nil))

	client := newHomeCatalogClient(t, payload)
	previousHome := home.Current()
	home.SetCurrent(client)
	t.Cleanup(func() { home.SetCurrent(previousHome) })

	registry.GetGlobalRegistry().RegisterClient("home-thinking-levels-local", "codex", []*registry.ModelInfo{{ID: "local-only-model"}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient("home-thinking-levels-local") })

	recorder := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	engine.ServeHTTP(recorder, req)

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

	m1, ok := byID["home-with-levels"]
	if !ok {
		t.Fatalf("home-with-levels not found in response")
	}
	rawLevels, exists := m1["thinking_levels"]
	if !exists {
		t.Fatalf("home-with-levels: thinking_levels key missing from response")
	}
	var levels []string
	if err := json.Unmarshal(rawLevels, &levels); err != nil {
		t.Fatalf("home-with-levels: decode thinking_levels: %v", err)
	}
	if len(levels) != 2 || levels[0] != "high" || levels[1] != "max" {
		t.Fatalf("home-with-levels: thinking_levels = %v, want [high max]", levels)
	}

	m2, ok := byID["home-empty-thinking"]
	if !ok {
		t.Fatalf("home-empty-thinking not found in response")
	}
	if _, exists := m2["thinking_levels"]; exists {
		t.Fatalf("home-empty-thinking: thinking_levels key should be absent")
	}

	m3, ok := byID["home-no-thinking"]
	if !ok {
		t.Fatalf("home-no-thinking not found in response")
	}
	if _, exists := m3["thinking_levels"]; exists {
		t.Fatalf("home-no-thinking: thinking_levels key should be absent")
	}
}
