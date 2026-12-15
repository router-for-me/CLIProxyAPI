package main

import (
	"reflect"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

func TestSplitDevinUID(t *testing.T) {
	tests := []struct {
		uid        string
		wantBase   string
		wantEffort string
	}{
		{"claude-opus-5-low-fast", "claude-opus-5", "low"},
		{"claude-opus-5-max-fast", "claude-opus-5", "max"},
		{"gpt-6-astra-low-priority", "gpt-6-astra", "low"},
		{"gpt-6-astra-high", "gpt-6-astra", "high"},
		{"MODEL_GPT_5_2_LOW", "MODEL_GPT_5_2", "low"},
		{"MODEL_GPT_5_2_HIGH", "MODEL_GPT_5_2", "high"},
		{"MODEL_GOOGLE_GEMINI_3_0_FLASH_MINIMAL", "MODEL_GOOGLE_GEMINI_3_0_FLASH", "minimal"},
		{"claude-opus-4-6-thinking", "claude-opus-4-6", ""},
		{"claude-opus-4-6-thinking-1m", "claude-opus-4-6-1m", ""},
		{"glm-5-2-max-1m", "glm-5-2-1m", "max"},
		{"swe-1-6-slow", "swe-1-6-slow", ""},
		{"swe-1-6-fast", "swe-1-6", ""},
		{"swe-2", "swe-2", ""},
		{"swe-2-medium-lightning", "swe-2-lightning", "medium"},
		{"swe-2-high-lightning", "swe-2-lightning", "high"},
		{"swe-2-max-lightning", "swe-2-lightning", "max"},
	}

	for _, tt := range tests {
		t.Run(tt.uid, func(t *testing.T) {
			base, effort := registry.SplitDevinModelID(tt.uid)
			if base != tt.wantBase {
				t.Errorf("SplitDevinModelID(%q) base = %q, want %q", tt.uid, base, tt.wantBase)
			}
			if effort != tt.wantEffort {
				t.Errorf("SplitDevinModelID(%q) effort = %q, want %q", tt.uid, effort, tt.wantEffort)
			}
		})
	}
}

func TestAggregateModelsPriorityRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  []rawDevinModel
		want []string
	}{
		{"missing", []rawDevinModel{{UID: "gpt-6-astra-high"}}, nil},
		{"partial", []rawDevinModel{{UID: "gpt-6-astra-high-priority"}}, []string{"gpt-6-astra-high-priority"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := json.Marshal(devinCatalogOutput{Devin: aggregateModels(tc.raw)})
			if err != nil {
				t.Fatal(err)
			}
			models, errValidate := registry.ValidateDevinModelsJSON(data)
			if errValidate != nil || len(models) != 1 || !reflect.DeepEqual(models[0].DevinPriorityUIDs, tc.want) {
				t.Fatalf("unexpected priority variants after loading %s: %v, err = %v", data, models, errValidate)
			}
		})
	}
}

func TestAggregateModels_MergesThinkingVariants_Issue6141(t *testing.T) {
	raw := []rawDevinModel{
		{
			UID:           "test-opus-model",
			Label:         "Test Opus Model",
			ContextLength: 1000000,
			Multimodal:    true,
			VendorID:      3,
		},
		{
			UID:           "test-opus-model-low-fast",
			Label:         "Test Opus Model Low Fast",
			ContextLength: 1000000,
			Multimodal:    true,
			VendorID:      3,
		},
		{
			UID:           "test-opus-model-high-fast",
			Label:         "Test Opus Model High Fast",
			ContextLength: 1000000,
			Multimodal:    true,
			VendorID:      3,
		},
		{
			UID:           "test-astra-model-low-priority",
			Label:         "Test Astra Model Low Thinking Fast",
			ContextLength: 1000000,
			Multimodal:    true,
			VendorID:      2,
		},
		{
			UID:           "test-astra-model-high-priority",
			Label:         "Test Astra Model High Thinking Fast",
			ContextLength: 1000000,
			Multimodal:    true,
			VendorID:      2,
		},
	}

	aggregated := aggregateModels(raw)
	if len(aggregated) != 2 {
		t.Fatalf("expected 2 aggregated models, got %d: %+v", len(aggregated), aggregated)
	}

	// Verify test-opus-model
	opus := aggregated[0]
	if !reflect.DeepEqual(opus.PriorityUIDs, []string{"test-opus-model-low-fast", "test-opus-model-high-fast"}) {
		t.Errorf("unexpected Fast UIDs: %v", opus.PriorityUIDs)
	}
	if opus.ID != "test-opus-model" {
		t.Errorf("expected ID test-opus-model, got %q", opus.ID)
	}
	if opus.DisplayName != "Test Opus Model" {
		t.Errorf("expected DisplayName 'Test Opus Model', got %q", opus.DisplayName)
	}
	if opus.Thinking == nil {
		t.Fatalf("expected Thinking to be populated for test-opus-model")
	}
	wantOpusLevels := []string{"low", "high"}
	if !reflect.DeepEqual(opus.Thinking.Levels, wantOpusLevels) {
		t.Errorf("test-opus-model levels = %v, want %v", opus.Thinking.Levels, wantOpusLevels)
	}

	// Verify test-astra-model
	astra := aggregated[1]
	if !reflect.DeepEqual(astra.PriorityUIDs, []string{"test-astra-model-low-priority", "test-astra-model-high-priority"}) {
		t.Errorf("unexpected Priority UIDs: %v", astra.PriorityUIDs)
	}
	if astra.ID != "test-astra-model" {
		t.Errorf("expected ID test-astra-model, got %q", astra.ID)
	}
	if astra.DisplayName != "Test Astra Model" {
		t.Errorf("expected DisplayName 'Test Astra Model', got %q", astra.DisplayName)
	}
	if astra.Thinking == nil {
		t.Fatalf("expected Thinking to be populated for test-astra-model")
	}
	wantAstraLevels := []string{"low", "high"}
	if !reflect.DeepEqual(astra.Thinking.Levels, wantAstraLevels) {
		t.Errorf("test-astra-model levels = %v, want %v", astra.Thinking.Levels, wantAstraLevels)
	}
}

func TestAggregateModelsPreservesKnownLightningEfforts(t *testing.T) {
	// The current Devin catalog lists all five variants, even when a
	// particular account only reports one of them.
	models := aggregateModels([]rawDevinModel{{UID: "swe-2-1-high-lightning"}})
	want := []string{"low", "medium", "high", "xhigh", "max"}
	if len(models) != 1 || models[0].ID != "swe-2-1-lightning" || models[0].Thinking == nil || !reflect.DeepEqual(models[0].Thinking.Levels, want) {
		t.Fatalf("unexpected Lightning models: %+v", models)
	}
}

func TestAggregateModels_PreservesCatalogThinkingLevels(t *testing.T) {
	raw := []rawDevinModel{
		{
			UID:           "claude-fable-5-1",
			Label:         "Claude Fable 5.1",
			ContextLength: 1000000,
			Multimodal:    true,
			VendorID:      3,
		},
	}
	aggregated := aggregateModels(raw)
	if len(aggregated) != 1 {
		t.Fatalf("expected 1 model, got %d", len(aggregated))
	}
	if aggregated[0].Thinking == nil || len(aggregated[0].Thinking.Levels) == 0 {
		t.Fatalf("expected thinking levels seeded from catalog for claude-fable-5-1, got nil")
	}
}
