package cliproxy

import (
	"reflect"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/modelconfig"
)

func TestBuildConfiguredModelInfoPreservesClaudeInputModalities(t *testing.T) {
	model := config.ClaudeModel{
		Name:            "glm-5",
		Alias:           "glm-5",
		InputModalities: []string{" Text ", "IMAGE", "text"},
	}
	info := buildConfiguredModelInfo(model, "zhipu", "claude", 1, "", false)
	if info == nil {
		t.Fatal("buildConfiguredModelInfo() = nil")
	}
	if !info.ExplicitInputModalities {
		t.Fatal("ExplicitInputModalities = false, want true")
	}
	want := []string{"text", "image"}
	if !reflect.DeepEqual(info.SupportedInputModalities, want) {
		t.Fatalf("SupportedInputModalities = %v, want %v", info.SupportedInputModalities, want)
	}

	h1 := modelconfig.ComputeClaudeModelsHash([]config.ClaudeModel{{Name: "glm-5", Alias: "glm-5"}})
	h2 := modelconfig.ComputeClaudeModelsHash([]config.ClaudeModel{model})
	if h1 == h2 {
		t.Fatal("ComputeClaudeModelsHash did not change when InputModalities changed")
	}
}
