package auth

import (
	"context"
	"errors"
	"net/url"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// ClaudeCodeModel is one row of the model list Claude Code shows for a login.
type ClaudeCodeModel = claude.CodeModel

// ClaudeCodeModelList is the model list of one login with the ETag that revalidates it.
type ClaudeCodeModelList = claude.CodeModelList

// ClaudeCodeModelListStatusError is an HTTP status that carries no model list.
type ClaudeCodeModelListStatusError = claude.CodeModelListStatusError

// IsClaudeCodeLogin reports whether auth is a claude.ai login that talks to
// Anthropic directly. Claude Code requests a model list for no other credential.
func IsClaudeCodeLogin(auth *coreauth.Auth) bool {
	if auth == nil || !strings.EqualFold(strings.TrimSpace(auth.Provider), "claude") || auth.AuthKind() != coreauth.AuthKindOAuth {
		return false
	}
	if base := strings.TrimSpace(auth.Attributes["base_url"]); base != "" {
		parsed, errParse := url.Parse(base)
		if errParse != nil || !claude.IsAnthropicUpstreamURL(parsed) {
			return false
		}
	}
	return strings.Contains(claude.ReadMetadataString(&auth.Metadata, "access_token"), "sk-ant-oat")
}

// ClaudeOrganizationUUID returns the organization a Claude login belongs to, or an
// empty string while it is unknown.
func ClaudeOrganizationUUID(auth *coreauth.Auth) string {
	return claude.ReadMetadataString(&auth.Metadata, "organization_uuid")
}

// FetchClaudeCodeModels requests the model list of a Claude Code login through the
// login's proxy, using Claude Code's own request and TLS fingerprint. userAgent is
// the Claude Code User-Agent used for the login's other requests. previous may be
// nil; otherwise it is revalidated and returned if it is unchanged.
func FetchClaudeCodeModels(ctx context.Context, cfg *config.Config, auth *coreauth.Auth, userAgent string, previous *ClaudeCodeModelList) (*ClaudeCodeModelList, error) {
	if !IsClaudeCodeLogin(auth) {
		return nil, errors.New("claude models: credential is not a Claude Code login")
	}
	accessToken := claude.ReadMetadataString(&auth.Metadata, "access_token")
	service := claude.NewClaudeAuthWithProxyURL(cfg, auth.ProxyURL)
	return service.FetchCodeModels(ctx, accessToken, ClaudeOrganizationUUID(auth), userAgent, previous)
}
