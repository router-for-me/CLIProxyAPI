package cliproxy

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestVertexAPIKeyMaxContextLength(t *testing.T) {
	const yamlConfig = `api-keys:
  vertex:
    - name: vertex-1
      models:
        - name: gemini-3.5-pro
          alias: gemini-pro
          max-context-length: 400000
        - name: gemini-2.5-flash
      keys:
        - api-key: test-key
`
	cfg, errParse := config.ParseConfigBytes([]byte(yamlConfig))
	if errParse != nil {
		t.Fatalf("parse config: %v", errParse)
	}
	if len(cfg.VertexCompatAPIKey) != 1 {
		t.Fatalf("vertex keys = %d, want 1", len(cfg.VertexCompatAPIKey))
	}
	models := buildVertexCompatConfigModels(&cfg.VertexCompatAPIKey[0])
	if len(models) != 2 {
		t.Fatalf("vertex models = %d, want 2", len(models))
	}
	if got := models[0]; got.ID != "gemini-pro" || got.ContextLength != 400000 || got.MaxContextLength != 400000 {
		t.Errorf("model %q: context length = %d, max context length = %d; want gemini-pro with both set to 400000", got.ID, got.ContextLength, got.MaxContextLength)
	}
	if got := models[1].MaxContextLength; got != 0 {
		t.Errorf("unconfigured model max context length = %d, want 0", got)
	}
}

func TestBuildConfigModelsPropagatesMaxContextLength(t *testing.T) {
	const want = 1048576

	tests := []struct {
		name string
		got  func() *ModelInfo
	}{
		{
			name: "codex",
			got: func() *ModelInfo {
				return buildCodexConfigModels(&config.CodexKey{
					Models: []config.CodexModel{{
						Name: "codex-upstream", Alias: "codex-alias", MaxContextLength: want,
					}},
				})[0]
			},
		},
		{
			name: "claude",
			got: func() *ModelInfo {
				return buildClaudeConfigModels(&config.ClaudeKey{
					Models: []config.ClaudeModel{{
						Name: "claude-upstream", Alias: "claude-alias", MaxContextLength: want,
					}},
				})[0]
			},
		},
		{
			name: "gemini",
			got: func() *ModelInfo {
				return buildGeminiConfigModels(&config.GeminiKey{
					Models: []config.GeminiModel{{
						Name: "gemini-upstream", Alias: "gemini-alias", MaxContextLength: want,
					}},
				})[0]
			},
		},
		{
			name: "interactions",
			got: func() *ModelInfo {
				return buildGeminiConfigModels(&config.GeminiKey{
					Models: []config.GeminiModel{{
						Name: "interactions-upstream", Alias: "interactions-alias", MaxContextLength: want,
					}},
				})[0]
			},
		},
		{
			name: "xai",
			got: func() *ModelInfo {
				return buildXAIConfigModels(&config.XAIKey{
					Models: []config.XAIModel{{
						Name: "xai-upstream", Alias: "xai-alias", MaxContextLength: want,
					}},
				})[0]
			},
		},
		{
			name: "openai compatibility",
			got: func() *ModelInfo {
				return buildOpenAICompatibilityConfigModels(&config.OpenAICompatibility{
					Models: []config.OpenAICompatibilityModel{{
						Name: "compat-upstream", Alias: "compat-alias", MaxContextLength: want,
					}},
				})[0]
			},
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			model := testCase.got()
			if model == nil {
				t.Fatal("model = nil")
			}
			if model.ContextLength != want {
				t.Errorf("context length = %d, want %d", model.ContextLength, want)
			}
			if model.MaxContextLength != want {
				t.Errorf("max context length = %d, want %d", model.MaxContextLength, want)
			}
		})
	}
}
