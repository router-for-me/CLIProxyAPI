package discovery

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

const (
	// Default provider addresses. A credential's base_url attribute takes their
	// place, as it does for the executors, so its token goes only where its
	// model requests go.
	claudeBaseURL = "https://api.anthropic.com"
	codexBaseURL  = "https://chatgpt.com/backend-api/codex"

	// claudePageSize is the largest page Anthropic's model list serves.
	claudePageSize = 1000
	// claudeMaxPages bounds how many pages one read follows.
	claudeMaxPages = 20
)

// Fetch reads the provider's model list with the credential, through its proxy
// settings and with the client identity its model requests carry. cfg may be nil.
// Fetch sets no deadline of its own: ctx ends it.
func Fetch(ctx context.Context, cfg *config.Config, auth *coreauth.Auth) ([]Model, error) {
	provider, ok := Provider(auth)
	if !ok {
		return nil, fmt.Errorf("the credential has no model list to read")
	}
	if provider == "codex" {
		return fetchCodex(ctx, cfg, auth)
	}
	return fetchClaude(ctx, cfg, auth)
}

func fetchClaude(ctx context.Context, cfg *config.Config, auth *coreauth.Auth) ([]Model, error) {
	endpoint := baseURL(auth, claudeBaseURL) + "/v1/models"
	var models []Model
	afterID := ""
	for page := 0; page < claudeMaxPages; page++ {
		query := url.Values{"limit": {fmt.Sprint(claudePageSize)}}
		if afterID != "" {
			query.Set("after_id", afterID)
		}
		req, errRequest := helps.NewClaudeModelListRequest(ctx, cfg, endpoint+"?"+query.Encode(), accessToken(auth))
		if errRequest != nil {
			return nil, errRequest
		}
		body, errFetch := helps.FetchModelList(ctx, cfg, auth, req)
		if errFetch != nil {
			return nil, errFetch
		}
		pageModels, nextID, errParse := ParseClaude(body)
		if errParse != nil {
			return nil, errParse
		}
		models = append(models, pageModels...)
		if nextID == "" {
			return models, nil
		}
		if nextID == afterID {
			return nil, fmt.Errorf("model list page after %q did not advance", afterID)
		}
		afterID = nextID
	}
	return nil, fmt.Errorf("model list has more than %d pages", claudeMaxPages)
}

func fetchCodex(ctx context.Context, cfg *config.Config, auth *coreauth.Auth) ([]Model, error) {
	query := url.Values{"client_version": {helps.CodexClientVersion}}
	endpoint := baseURL(auth, codexBaseURL) + "/models?" + query.Encode()
	req, errRequest := helps.NewCodexModelListRequest(ctx, cfg, auth, endpoint, accessToken(auth))
	if errRequest != nil {
		return nil, errRequest
	}
	body, errFetch := helps.FetchModelList(ctx, cfg, auth, req)
	if errFetch != nil {
		return nil, errFetch
	}
	return ParseCodex(body)
}

func baseURL(auth *coreauth.Auth, defaultBaseURL string) string {
	base := defaultBaseURL
	if configured := strings.TrimSpace(auth.Attributes["base_url"]); configured != "" {
		base = configured
	}
	return strings.TrimRight(base, "/")
}
