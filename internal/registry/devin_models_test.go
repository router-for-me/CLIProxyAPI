package registry

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestValidateDevinModelsJSONAggregatesLightning(t *testing.T) {
	data := []byte(`{
		"devin": [
			{"id": "swe-2-medium-lightning", "display_name": "SWE-2 Medium Lightning", "owned_by": "cognition"},
			{"id": "swe-2-high-lightning", "display_name": "SWE-2 High Lightning", "owned_by": "cognition"},
			{"id": "swe-2-max-lightning", "display_name": "SWE-2 Max Lightning", "owned_by": "cognition"}
		]
	}`)
	models, err := ValidateDevinModelsJSON(data)
	if err != nil {
		t.Fatalf("expected valid, got error: %v", err)
	}
	if len(models) != 1 {
		t.Fatalf("expected 3 lightning UIDs to aggregate into 1 model, got %d: %+v", len(models), models)
	}
	m := models[0]
	if m.ID != "swe-2-lightning" {
		t.Errorf("aggregated ID = %q, want swe-2-lightning", m.ID)
	}
	if m.DisplayName != "SWE-2 Lightning" {
		t.Errorf("aggregated DisplayName = %q, want SWE-2 Lightning", m.DisplayName)
	}
	if m.Thinking == nil {
		t.Fatal("expected Thinking levels on aggregated lightning model")
	}
	wantLevels := []string{"medium", "high", "max"}
	if !reflect.DeepEqual(m.Thinking.Levels, wantLevels) {
		t.Errorf("Thinking.Levels = %v, want %v", m.Thinking.Levels, wantLevels)
	}
}

func TestValidateDevinModelsJSON(t *testing.T) {
	t.Run("valid envelope devin", func(t *testing.T) {
		data := []byte(`{
			"devin": [
				{
					"id": "devin/swe-2",
					"display_name": "SWE-2",
					"owned_by": "cognition",
					"context_length": 262000
				}
			]
		}`)
		models, err := ValidateDevinModelsJSON(data)
		if err != nil {
			t.Fatalf("expected valid, got error: %v", err)
		}
		if len(models) != 1 || models[0].ID != "swe-2" {
			t.Fatalf("unexpected models: %+v", models)
		}
		if models[0].Type != "devin" {
			t.Errorf("expected type 'devin', got %q", models[0].Type)
		}
	})

	t.Run("valid envelope models", func(t *testing.T) {
		data := []byte(`{
			"models": [
				{
					"id": "devin/glm-5-2",
					"display_name": "GLM-5.2"
				}
			]
		}`)
		models, err := ValidateDevinModelsJSON(data)
		if err != nil {
			t.Fatalf("expected valid, got error: %v", err)
		}
		if len(models) != 1 || models[0].ID != "glm-5-2" {
			t.Fatalf("unexpected models: %+v", models)
		}
	})

	t.Run("valid direct array", func(t *testing.T) {
		data := []byte(`[
			{
				"id": "devin/deepseek-v4-flash",
				"display_name": "DeepSeek V4 Flash"
			}
		]`)
		models, err := ValidateDevinModelsJSON(data)
		if err != nil {
			t.Fatalf("expected valid, got error: %v", err)
		}
		if len(models) != 1 || models[0].ID != "deepseek-v4-flash" {
			t.Fatalf("unexpected models: %+v", models)
		}
	})

	t.Run("bare id stays bare", func(t *testing.T) {
		data := []byte(`{
			"devin": [
				{
					"id": "swe-2",
					"display_name": "SWE-2"
				}
			]
		}`)
		models, err := ValidateDevinModelsJSON(data)
		if err != nil {
			t.Fatalf("expected valid, got error: %v", err)
		}
		if len(models) != 1 || models[0].ID != "swe-2" {
			t.Fatalf("expected swe-2, got: %q", models[0].ID)
		}
	})

	t.Run("empty payload", func(t *testing.T) {
		_, err := ValidateDevinModelsJSON([]byte(`   `))
		if err == nil {
			t.Fatal("expected error on empty payload, got nil")
		}
	})

	t.Run("empty model id", func(t *testing.T) {
		data := []byte(`{"devin": [{"id": "", "display_name": "No ID"}]}`)
		_, err := ValidateDevinModelsJSON(data)
		if err == nil {
			t.Fatal("expected error on empty model id, got nil")
		}
	})

	for name, data := range map[string][]byte{
		"exact duplicate":    []byte(`{"devin": [{"id": "devin/swe-2"}, {"id": "devin/swe-2"}]}`),
		"case duplicate":     []byte(`{"devin": [{"id": "devin/SWE-2"}, {"id": "devin/swe-2"}]}`),
		"bare and qualified": []byte(`{"devin": [{"id": "swe-2"}, {"id": "Devin/SWE-2"}]}`),
	} {
		t.Run("duplicate model id/"+name, func(t *testing.T) {
			_, err := ValidateDevinModelsJSON(data)
			if err == nil {
				t.Fatal("expected error on duplicate model id, got nil")
			}
		})
	}
}

func TestEmbeddedDevinModelsLoadedOnStartup(t *testing.T) {
	models := GetDevinModels()
	if len(models) < 30 {
		t.Fatalf("expected at least 30 embedded Devin models, got %d", len(models))
	}

	foundMap := make(map[string]bool)
	for _, m := range models {
		foundMap[m.ID] = true
	}

	expectedIDs := []string{
		"swe-2",
		"swe-2-lightning",
		"glm-5-2",
		"glm-5-3",
		"deepseek-v4-flash",
		"deepseek-v4-1-flash-1017",
		"gemini-3-8-flash",
		"grok-4-6",
		"claude-fable-5-1",
		"gpt-6-astra",
	}

	for _, id := range expectedIDs {
		if !foundMap[id] {
			t.Errorf("expected embedded catalog to contain %q", id)
		}
	}
}

func TestDevinModelsRemoteFetchFallback(t *testing.T) {
	// Test remote failure maintains existing embedded data
	origURLs := devinModelsURLs
	defer func() { devinModelsURLs = origURLs }()

	// Point to failing server
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "server error", http.StatusInternalServerError)
	}))
	defer ts.Close()

	devinModelsURLs = []string{ts.URL + "/devin_models.json"}

	initialCount := len(GetDevinModels())
	if initialCount == 0 {
		t.Fatal("expected non-empty initial Devin models")
	}

	// Attempt refresh from failing remote
	tryRefreshDevinModels(context.Background(), "test failing refresh")

	afterCount := len(GetDevinModels())
	if afterCount != initialCount {
		t.Fatalf("expected catalog to remain intact with %d models, got %d", initialCount, afterCount)
	}

	// Point to succeeding server with valid update
	validUpdate := []byte(`{
		"devin": [
			{
				"id": "devin/custom-test-model",
				"display_name": "Custom Test Model",
				"owned_by": "custom"
			}
		]
	}`)

	tsValid := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(validUpdate)
	}))
	defer tsValid.Close()

	devinModelsURLs = []string{tsValid.URL + "/devin_models.json"}
	tryRefreshDevinModels(context.Background(), "test succeeding refresh")

	updatedModels := GetDevinModels()
	foundCustom := false
	foundRemovedSlow := false
	for _, m := range updatedModels {
		if m != nil && m.ID == "custom-test-model" {
			foundCustom = true
		}
		if m != nil && m.ID == "swe-1-6-slow" {
			foundRemovedSlow = true
		}
	}
	if !foundCustom {
		t.Fatalf("expected catalog to be updated to include custom-test-model, got: %+v", updatedModels)
	}
	if foundRemovedSlow {
		t.Fatalf("expected catalog to drop removed model swe-1-6-slow, got: %+v", updatedModels)
	}

	// Restore original embedded data for following tests
	_, _ = loadDevinModelsFromBytes(embeddedDevinModelsJSON, "restore-embed")
}

func TestFetchDevinModelsFromRemote_ContextNotCanceledBeforeRead_Issue6095(t *testing.T) {
	origURLs := devinModelsURLs
	defer func() { devinModelsURLs = origURLs }()

	headerFlushed := make(chan struct{})
	sendBody := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		close(headerFlushed)
		<-sendBody
		_, _ = w.Write([]byte(`{"devin": [{"id": "devin/swe-2"}]}`))
	}))
	defer ts.Close()

	go func() {
		<-headerFlushed
		// Yield briefly to let client.Do return and advance to body reading before streaming body chunks.
		time.Sleep(20 * time.Millisecond)
		close(sendBody)
	}()

	devinModelsURLs = []string{ts.URL + "/devin_models.json"}

	body, source := fetchDevinModelsFromRemote(context.Background())
	if body == nil || source == "" {
		t.Fatalf("expected successful fetch of devin models, got nil body (source=%q)", source)
	}
	expectedBody := `{"devin": [{"id": "devin/swe-2"}]}`
	if string(body) != expectedBody {
		t.Fatalf("expected body %q, got %q", expectedBody, string(body))
	}
	expectedSource := ts.URL + "/devin_models.json"
	if source != expectedSource {
		t.Fatalf("expected source %q, got %q", expectedSource, source)
	}
}

func TestEmbeddedDevinModels_NoThinkingSuffixes_Issue6141(t *testing.T) {
	models := GetDevinModels()
	disallowedSuffixes := []string{
		"-low-fast", "-medium-fast", "-high-fast", "-xhigh-fast", "-max-fast",
		"-none-fast", "-minimal-lightning", "-low-lightning", "-medium-lightning",
		"-high-lightning", "-xhigh-lightning", "-max-lightning", "-none-lightning",
		"-low", "-medium", "-high", "-xhigh", "-max", "-none",
		"-thinking-1m", "-thinking", "_none", "_minimal", "_low", "_medium",
		"_high", "_xhigh", "_max", "_thinking",
	}
	var exposedThinkingVariants []string
	for _, m := range models {
		cleanID := m.ID
		for _, s := range disallowedSuffixes {
			if strings.HasSuffix(cleanID, s) {
				exposedThinkingVariants = append(exposedThinkingVariants, m.ID)
				break
			}
		}
	}
	if len(exposedThinkingVariants) > 0 {
		t.Fatalf("Devin catalog exposes thinking-parameter model variants (count=%d): %v", len(exposedThinkingVariants), exposedThinkingVariants)
	}
}

func TestValidateDevinModelsJSON_AggregatesThinkingVariants_Issue6141(t *testing.T) {
	payload := []byte(`{
		"devin": [
			{
				"id": "claude-opus-5",
				"display_name": "Claude Opus 5",
				"owned_by": "anthropic",
				"thinking": {"levels": ["medium"]}
			},
			{
				"id": "claude-opus-5-low-fast",
				"display_name": "Claude Opus 5 Low Fast",
				"owned_by": "anthropic"
			},
			{
				"id": "claude-opus-5-high-fast",
				"display_name": "Claude Opus 5 High Fast",
				"owned_by": "anthropic"
			}
		]
	}`)
	models, err := ValidateDevinModelsJSON(payload)
	if err != nil {
		t.Fatalf("ValidateDevinModelsJSON failed: %v", err)
	}
	if len(models) != 1 {
		t.Fatalf("expected 1 aggregated model, got %d: %+v", len(models), models)
	}
	if models[0].ID != "claude-opus-5" {
		t.Errorf("expected ID claude-opus-5, got %q", models[0].ID)
	}
	if models[0].Thinking == nil {
		t.Fatalf("expected Thinking to be populated")
	}
	expectedLevels := []string{"low", "medium", "high"}
	if !reflect.DeepEqual(models[0].Thinking.Levels, expectedLevels) {
		t.Fatalf("expected thinking levels %v, got %v", expectedLevels, models[0].Thinking.Levels)
	}
}
