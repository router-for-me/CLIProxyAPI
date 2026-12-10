package auth

import "testing"

func TestCredentialModelFamilyGroupingInputPresence(t *testing.T) {
	for _, tc := range []struct {
		payload  string
		complete bool
	}{
		{`{"models":{}}`, false}, {`{"groupedModels":{}}`, false}, {`{"models":{},"groupedModels":{}}`, true},
		{`{"models":{},"groupedModels":null}`, false}, {`{"models":{"gemini-sample":null},"groupedModels":{}}`, false},
		{`{"models":{"gemini-demo-high":{}},"groupedModels":{"gemini-demo":{}}}`, false},
		{`{"models":{},"groupedModels":{"gemini-demo":{"supportedThinkingLevels":[{"thinkingSuffix":"high"}]}}}`, false},
		{`{"models":{"gemini-demo-low":{"disabled":true}},"groupedModels":{"gemini-demo":{"supportedThinkingLevels":[{"thinkingSuffix":"low"}]}}}`, true},
	} {
		h, ok := ParseAntigravityModelCapabilityHints([]byte(tc.payload))
		if ok && h.FamilyCatalogObserved != tc.complete || !ok && tc.complete {
			t.Errorf("%s: ok=%t observed=%t", tc.payload, ok, h.FamilyCatalogObserved)
		}
	}
}

func TestCredentialModelFamilyAICodeDeclarations(t *testing.T) {
	for _, tc := range []struct {
		models   string
		complete bool
	}{
		{`[{"modelId":"gemini-demo-high","clientModelEnumName":"H","outputTokenLimit":6000}]`, false},
		{`[{"modelId":"gemini-demo-high","baseModelId":"gemini-demo","clientModelEnumName":"H","outputTokenLimit":6000}]`, false},
		{`[{"modelId":"gemini-demo","supportedThinkingLevels":[]}]`, true},
		{`[{"modelId":"gemini-demo-high","baseModelId":"gemini-demo","clientModelEnumName":"H","generationConfig":{"maxOutputTokens":6000,"thinkingConfig":{"thinkingLevel":"HIGH"}}}]`, true},
		{`[{"modelId":"gemini-demo-high","baseModelId":"gemini-demo","clientModelEnumName":"H","generationConfig":{"maxOutputTokens":6000,"thinkingConfig":{"thinkingLevel":"LOW"}}}]`, false},
		{`[{"modelId":"gemini-demo","supportedThinkingLevels":["HIGH"]},{"modelId":"gemini-demo-high","clientModelEnumName":"H","outputTokenLimit":6000}]`, true},
		{`[{"modelId":"gemini-demo","supportedThinkingLevels":["HIGH"]},{"modelId":"gemini-demo-high","outputTokenLimit":6000}]`, false},
		{`[{"modelId":"gemini-demo","supportedThinkingLevels":["HIGH"]},{"modelId":"gemini-demo-high","clientModelEnumName":"H","outputTokenLimit":6000},{"modelId":"gemini-demo-high","clientModelEnumName":"X"}]`, false},
	} {
		cfg, ok := ParseAICodeConfig([]byte(`{"availableModels":` + tc.models + `}`))
		if !ok {
			t.Fatal(tc.models)
		}
		h := MergeAICodeConfigIntoCapabilityHints(AntigravityModelCapabilityHints{}, cfg, nil, true)
		if h.FamilyCatalogObserved != tc.complete {
			t.Errorf("%s: observed=%t", tc.models, h.FamilyCatalogObserved)
		}
	}
}
