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

func TestCredentialModelFamilyRepeatedAICodeLevelSets(t *testing.T) {
	members := `{"modelId":"gemini-demo-low","clientModelEnumName":"L","outputTokenLimit":100},{"modelId":"gemini-demo-high","clientModelEnumName":"H","outputTokenLimit":200}`
	for _, tc := range []struct {
		name, first, second string
		complete            bool
	}{
		{"disjoint", `["HIGH"]`, `["LOW"]`, false},
		{"explicit empty", `["HIGH"]`, `[]`, false},
		{"identical", `["HIGH"]`, `["HIGH"]`, true},
		{"permuted and normalized", `["LOW","HIGH"]`, `[4,2]`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, pair := range [][2]string{{tc.first, tc.second}, {tc.second, tc.first}} {
				first := `{"modelId":"gemini-demo","supportedThinkingLevels":` + pair[0] + `}`
				second := `{"modelId":"gemini-demo","supportedThinkingLevels":` + pair[1] + `}`
				for _, payload := range []string{`{"availableModels":[` + members + `,` + first + `,` + second + `]}`, `{"availableModels":[` + members + `,` + first + `],"availableExperiences":[{"model":` + second + `}]}`} {
					cfg, ok := ParseAICodeConfig([]byte(payload))
					if !ok {
						t.Fatal(payload)
					}
					h := MergeAICodeConfigIntoCapabilityHints(AntigravityModelCapabilityHints{}, cfg, nil, true)
					if h.FamilyCatalogObserved != tc.complete {
						t.Fatalf("observed=%t; %s", h.FamilyCatalogObserved, payload)
					}
					if tc.complete {
						delete(h.ThinkingGroups["gemini-demo"], "high")
						if aicodeFamilyInputsObserved(cfg, h) {
							t.Fatal("accepted an offered declaration dropped by the merge")
						}
					}
				}
			}
		})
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
