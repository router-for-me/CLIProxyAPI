package auth

import (
	"context"
	"maps"
	"net/http"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/modelconfig"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// CodexSoundModel identifies the hosted tool on the dedicated Sound routes.
// It is not a Responses model and must not be added to the chat catalog.
const CodexSoundModel = "codex-sound"

// CodexSoundCredentials checks the requested route against a credential's
// prefix and exclusions. Tool discovery still determines live entitlement.
func CodexSoundCredentials(ctx context.Context, a *Auth, headers http.Header, model string, forcePrefix bool, excluded []string) (token, accountID string, ok bool) {
	if isAuthDisabled(a) {
		return "", "", false
	}
	prefix := strings.TrimSpace(a.Prefix)
	if model != CodexSoundModel || (forcePrefix && prefix != "") {
		if prefix == "" || model != prefix+"/"+CodexSoundModel {
			return "", "", false
		}
	}
	if own := strings.TrimSpace(a.Attributes["excluded_models"]); own != "" {
		excluded = strings.Split(own, ",")
	}
	for _, pattern := range config.NormalizeExcludedModels(excluded) {
		if modelconfig.MatchExcludedModelPattern(pattern, CodexSoundModel) || modelconfig.MatchExcludedModelPattern(pattern, strings.ToLower(model)) {
			return "", "", false
		}
	}
	return CodexAppsCredentials(ctx, a, headers)
}

// SelectCodexSoundAuth filters before scheduling, so a pool of API keys or
// excluded accounts does not consume selection attempts. The caller must
// check the selected snapshot again before using it, including after refresh.
func (m *Manager) SelectCodexSoundAuth(ctx context.Context, model string, forcePrefix bool, excluded []string, opts executor.Options, tried map[string]struct{}) (*Auth, error) {
	ctx = m.withCodexClientRequest(ctx, false, true, opts.Headers)
	skip := make(map[string]struct{}, len(tried))
	maps.Copy(skip, tried)
	m.mu.RLock()
	for id, a := range m.auths {
		if a.Provider != "codex" {
			continue
		}
		if _, _, ok := CodexSoundCredentials(ctx, a, opts.Headers, model, forcePrefix, excluded); !ok {
			skip[id] = struct{}{}
		}
	}
	m.mu.RUnlock()
	// The tool is independent of the inference model registry.
	return m.SelectAuthExcluding(ctx, "codex", "", opts, skip)
}
