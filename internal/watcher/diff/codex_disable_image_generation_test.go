package diff

import (
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func disableImageGenPtr(m config.DisableImageGenerationMode) *config.DisableImageGenerationMode {
	return &m
}

func TestBuildConfigChangeDetails_CodexKey_DisableImageGeneration(t *testing.T) {
	tests := []struct {
		name      string
		oldVal    *config.DisableImageGenerationMode
		newVal    *config.DisableImageGenerationMode
		want      string
		wantEmpty bool
	}{
		{
			name:   "inherit to chat",
			oldVal: nil,
			newVal: disableImageGenPtr(config.DisableImageGenerationChat),
			want:   "codex[0].disable-image-generation: inherit -> chat",
		},
		{
			name:   "chat to false",
			oldVal: disableImageGenPtr(config.DisableImageGenerationChat),
			newVal: disableImageGenPtr(config.DisableImageGenerationOff),
			want:   "codex[0].disable-image-generation: chat -> false",
		},
		{
			name:   "passthrough to inherit",
			oldVal: disableImageGenPtr(config.DisableImageGenerationPassthrough),
			newVal: nil,
			want:   "codex[0].disable-image-generation: passthrough -> inherit",
		},
		{
			name:      "unchanged",
			oldVal:    disableImageGenPtr(config.DisableImageGenerationChat),
			newVal:    disableImageGenPtr(config.DisableImageGenerationChat),
			wantEmpty: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			oldCfg := &config.Config{CodexKey: []config.CodexKey{{APIKey: "key", BaseURL: "https://azure.example.invalid/openai/v1", DisableImageGeneration: tc.oldVal}}}
			newCfg := &config.Config{CodexKey: []config.CodexKey{{APIKey: "key", BaseURL: "https://azure.example.invalid/openai/v1", DisableImageGeneration: tc.newVal}}}
			changes := strings.Join(BuildConfigChangeDetails(oldCfg, newCfg), "\n")
			if tc.wantEmpty {
				if strings.Contains(changes, "disable-image-generation") {
					t.Fatalf("unexpected disable-image-generation diff: %q", changes)
				}
				return
			}
			if !strings.Contains(changes, tc.want) {
				t.Fatalf("BuildConfigChangeDetails() = %q, want substring %q", changes, tc.want)
			}
		})
	}
}
