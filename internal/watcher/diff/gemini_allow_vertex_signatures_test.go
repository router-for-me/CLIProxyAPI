package diff

import (
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestBuildConfigChangeDetailsIncludesAllowVertexSignatures(t *testing.T) {
	tests := []struct {
		name   string
		oldCfg *config.Config
		newCfg *config.Config
		want   string
	}{
		{
			name:   "gemini false to true",
			oldCfg: &config.Config{GeminiKey: []config.GeminiKey{{APIKey: "gemini-key"}}},
			newCfg: &config.Config{GeminiKey: []config.GeminiKey{{APIKey: "gemini-key", AllowVertexSignatures: true}}},
			want:   "gemini[0].allow-vertex-signatures: false -> true",
		},
		{
			name:   "interactions true to false",
			oldCfg: &config.Config{InteractionsKey: []config.GeminiKey{{APIKey: "inter-key", AllowVertexSignatures: true}}},
			newCfg: &config.Config{InteractionsKey: []config.GeminiKey{{APIKey: "inter-key", AllowVertexSignatures: false}}},
			want:   "interactions[0].allow-vertex-signatures: true -> false",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			changes := strings.Join(BuildConfigChangeDetails(tc.oldCfg, tc.newCfg), "\n")
			if !strings.Contains(changes, tc.want) {
				t.Fatalf("BuildConfigChangeDetails() = %q, want substring %q", changes, tc.want)
			}
		})
	}
}
