package auth

import (
	"context"
	"net/http"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// RefreshCopilot installs the exchanged execution token and invalidates routes when its origin changes.
func RefreshCopilot(ctx context.Context, client *http.Client, auth *cliproxyauth.Auth, githubToken string) (*cliproxyauth.Auth, error) {
	token, err := copilot.Exchange(ctx, client, githubToken)
	if err != nil {
		return nil, err
	}
	base, err := token.API()
	if err != nil {
		return nil, err
	}
	updated := auth.Clone()
	previousBase, _ := updated.Metadata["base_url"].(string)
	updated.Metadata["access_token"] = token.Value
	updated.Metadata["base_url"] = base
	updated.Metadata["expired"] = time.Unix(token.ExpiresAt, 0).UTC().Format(time.RFC3339)
	// Directory discovery runs in the service-owned Copilot queue, never in
	// the shared credential refresh workers. An origin change revokes old routes.
	if previousBase != base && updated.CopilotCatalog != nil {
		updated.CopilotCatalog = copilot.UnavailableCatalog
	}
	if _, exists := updated.Attributes["base_url"]; exists {
		updated.Attributes["base_url"] = base
	}
	return updated, nil
}
