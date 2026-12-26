package main

import (
	"bytes"
	"os"
	"reflect"
	"slices"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"google.golang.org/protobuf/encoding/protowire"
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
		{"selectable variants only", []rawDevinModel{
			{UID: "gpt-6-astra-medium-priority", Disabled: true},
			{UID: "gpt-6-astra-high-priority"},
			{UID: "gpt-6-astra-high-priority"},
		}, []string{"gpt-6-astra-high-priority"}},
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

func TestResolveCredentialsFromEnvironment(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("DEVIN_API_KEY", " eyJtest.payload.signature ")
	_, auth, key, err := resolveCredentials(t.Context(), "", "")
	if err != nil || auth != nil || key != "devin-session-token$eyJtest.payload.signature" {
		t.Fatalf("expected normalized environment credential without config or auth files: %v", err)
	}

	t.Setenv("DEVIN_API_KEY", " ")
	if _, _, _, err := resolveCredentials(t.Context(), "", ""); err == nil {
		t.Fatal("empty environment credential should not select a local account")
	}
}

func TestResolveCredentialsFromFiles(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("DEVIN_API_KEY", "")
	if err := os.Unsetenv("DEVIN_API_KEY"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("config.yaml", []byte("auth-dir: .\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("devin.json", []byte(`{"type":"devin","api_key":"devin-session-token$test"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, auth, key, err := resolveCredentials(t.Context(), "", "")
	if err != nil || auth == nil || key != "devin-session-token$test" {
		t.Fatalf("expected stored Devin credential: %v", err)
	}
}

func bytesField(num protowire.Number, value []byte) []byte {
	return protowire.AppendBytes(protowire.AppendTag(nil, num, protowire.BytesType), value)
}

func varintField(num protowire.Number, value uint64) []byte {
	return protowire.AppendVarint(protowire.AppendTag(nil, num, protowire.VarintType), value)
}

func TestDevinCatalogLimitsAndFeatures(t *testing.T) {
	// Put model_info first to verify precedence is independent of wire order.
	info := bytes.Join([][]byte{varintField(4, 1048576), varintField(13, 384000), bytesField(6, varintField(11, 1))}, nil)
	model := append(bytesField(23, info), bytesField(22, []byte("deepseek-v4-1-flash-1214-high"))...)
	raw, err := parseRawDevinModelsProto(bytesField(1, model))
	if err != nil || len(raw) != 1 {
		t.Fatalf("parse model config: %v, got %d entries", err, len(raw))
	}
	for _, models := range [][]devinModelJSON{formatRawModels(raw), aggregateModels(raw)} {
		if len(models) != 1 || models[0].ContextLength != 1048576 || models[0].MaxCompletionTokens != 384000 ||
			!slices.Equal(models[0].SupportedInputModalities, []string{"text", "image"}) {
			t.Fatalf("unexpected catalog capabilities: %+v", models)
		}
	}
	encoded, err := json.Marshal(devinCatalogOutput{Devin: aggregateModels(raw)})
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := registry.ValidateDevinModelsJSON(encoded)
	if err != nil || len(catalog) != 1 || catalog[0].ID != "deepseek-v4-1-flash-1214" ||
		catalog[0].InputTokenLimit != 1048576 || catalog[0].OutputTokenLimit != 384000 {
		t.Fatalf("unexpected registry catalog: %+v, %v", catalog, err)
	}
}

func TestDevinModelInfoPrecedence(t *testing.T) {
	legacy := append(varintField(5, 1), varintField(18, 262144)...)
	info := append(varintField(4, 200000), bytesField(6, nil)...)
	m, err := parseSingleModelConfig(append(bytesField(23, info), legacy...))
	if err != nil || m.ContextLength != 262144 || m.Multimodal {
		t.Fatalf("top-level context and nested features should win: %+v, %v", m, err)
	}
	m, err = parseSingleModelConfig(legacy)
	if err != nil || !m.Multimodal || m.catalogModel().MaxCompletionTokens != 64000 {
		t.Fatalf("legacy fields and missing output limit: %+v, %v", m, err)
	}
}

func TestDevinIncompleteCatalog(t *testing.T) {
	good := bytesField(1, bytesField(22, []byte("valid")))
	truncated := bytesField(1, bytesField(23, []byte{0x68, 0x80}))
	if models, err := parseRawDevinModelsProto(append(good, truncated...)); err == nil || len(models) != 0 {
		t.Fatal("malformed model info must not produce a partial catalog")
	}
}

func TestDevinFamilyMetadata(t *testing.T) {
	entry := func(key, name string, order uint64) []byte {
		value := append(bytesField(2, []byte(name)), varintField(1, order)...)
		return bytesField(2, append(bytesField(1, []byte(key)), bytesField(2, value)...))
	}
	family := append(entry("Reasoning Effort", "High", 2), entry("1M Context", "On", 1)...)
	m, err := parseSingleModelConfig(bytesField(30, family))
	if err != nil || m.EffortTier != "high" || !m.OneMillionContext {
		t.Fatalf("unexpected family metadata: %+v, %v", m, err)
	}
	m.UID, m.Label = "example-1m", "Example High 1M"
	models := aggregateModels([]rawDevinModel{m, {UID: "example-max-1m", MaxCompletionTokens: 8192}})
	if len(models) != 1 || models[0].DisplayName != "Example 1M" || models[0].MaxCompletionTokens != 8192 ||
		models[0].Thinking == nil || !slices.Equal(models[0].Thinking.Levels, []string{"high", "max"}) {
		t.Fatalf("unexpected family: %+v", models)
	}
	m, err = parseSingleModelConfig(bytesField(30, append(entry("Thinking", "Off", 0), family...)))
	if err != nil || m.EffortTier != "none" {
		t.Fatalf("explicit thinking switch must override the effort label: %+v, %v", m, err)
	}
}

func TestDevinSelectableModels(t *testing.T) {
	raw := []rawDevinModel{
		{UID: "disabled", Disabled: true},
		{UID: "review", DisplayOption: 4},
		{UID: "internal", DisplayOption: 6},
		{UID: "adaptive", DisplayOption: 3},
		{UID: "router", IsRouter: true},
		{UID: "fusion-lead-sidekick-other"},
		{UID: "fusion-sidekick-other", IsRouter: true, HasHarness: true},
		{UID: "fusion-sidekick-other", Multimodal: true},
		{UID: "swe-1-6", Multimodal: true},
	}
	got := aggregateModels(raw)
	if len(got) != 2 || got[0].ID != "fusion-sidekick-other" || got[1].ID != "swe-1-6" ||
		len(got[0].SupportedInputModalities) != 1 || len(got[1].SupportedInputModalities) != 1 {
		t.Fatalf("unexpected selectable models: %+v", got)
	}
	if len(formatRawModels(raw)) != len(raw) {
		t.Fatal("raw mode must keep all configurations")
	}
}
