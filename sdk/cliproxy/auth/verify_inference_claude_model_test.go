package auth

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

// The sign-in check sends one request to a model it picks from the Claude
// catalog. Anthropic retired claude-3-5-haiku-20241022, so a pick of that
// model fails every Claude sign-in check with not_found_error.
func TestSelectVerifyInferenceModelClaudeCatalogPicksCurrentModel(t *testing.T) {
	got := selectVerifyInferenceModel(registry.GetClaudeModels())
	if got == "" {
		t.Fatal("selectVerifyInferenceModel() = empty, want a Claude model")
	}
	if got == "claude-3-5-haiku-20241022" {
		t.Fatalf("selectVerifyInferenceModel() = %q, a retired model", got)
	}
	t.Logf("sign-in check model: %s", got)
}
