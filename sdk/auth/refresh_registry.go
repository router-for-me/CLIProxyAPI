package auth

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/googleultra"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// Each supported provider registers its refresh lead and grant family together.
// Devin uses a permanent session and revalidates quota separately.
var refreshFamilies = make(map[string]string)

func init() {
	for _, provider := range []Authenticator{
		NewCodexAuthenticator(), NewClaudeAuthenticator(), NewAntigravityAuthenticator(),
		NewKimiAuthenticator(), NewKimiAIAuthenticator(), NewKimiAIDotAuthenticator(),
		NewXAIAuthenticator(), CopilotAuthenticator{}, NewMetaAuthenticator(), NewGoogleUltraAuthenticator(),
	} {
		name := provider.Provider()
		cliproxyauth.RegisterRefreshLeadProvider(name, provider.RefreshLead)
		refreshFamilies[name] = name
		if _, ok := provider.(*KimiAuthenticator); ok {
			refreshFamilies[name] = "kimi"
		}
	}
	refreshFamilies["kimi.com"] = "kimi"
	cliproxyauth.RegisterRefreshLeadProvider("kimi.com", NewKimiAuthenticator().RefreshLead)
	cliproxyauth.RegisterRefreshLeadProvider("devin", NewDevinAuthenticator().RefreshLead)
}

// GrantRefreshResult distinguishes an unsupported grant, a skipped check and
// an acquisition. A partial rotation must be persisted even on error.
type GrantRefreshResult struct {
	Auth              *cliproxyauth.Auth
	Acquired          bool
	UnsupportedReason string
}

// BuiltInRefreshReason returns an empty string when the provider has a usable
// acquisition path. It does not imply that the grant is due for rotation.
func BuiltInRefreshReason(a *cliproxyauth.Auth) string {
	if a == nil {
		return "no_refresh_handler"
	}
	switch refreshFamilies[strings.ToLower(strings.TrimSpace(a.Provider))] {
	case "codex":
		if _, ok, _ := cliproxyauth.CodexSIWCNeedsRefresh(a, time.Now()); ok {
			return ""
		}
	case "claude":
		if grantString(a.Metadata, "refreshToken") != "" {
			return ""
		}
	case "meta":
		if MetaDCAToken(a) == "" {
			return "missing_dca_token"
		}
		return ""
	case "google-ultra":
		if GoogleUltraRefreshToken(a) == "" {
			return "missing_refresh_token"
		}
		return ""
	case "":
		return "no_refresh_handler"
	}
	if grantString(a.Metadata, "refresh_token") == "" {
		return "missing_refresh_token"
	}
	return ""
}

// RefreshCredential acquires grants on the authoritative host. The caller
// supplies a private snapshot and may provide a proxy-aware acquisition client.
func RefreshCredential(ctx context.Context, cfg *config.Config, a *cliproxyauth.Auth, client *http.Client) (GrantRefreshResult, error) {
	if a != nil && a.AllRefreshGrantsRejected() {
		if a.RefreshError != nil && cliproxyauth.IsTerminalCredentialRefresh(a, a.RefreshError) {
			return GrantRefreshResult{}, a.RefreshError
		}
		return GrantRefreshResult{}, &cliproxyauth.Error{Code: "unauthorized", HTTPStatus: http.StatusUnauthorized, Message: "refresh token is invalid; sign-in required"}
	}
	if reason := BuiltInRefreshReason(a); reason != "" {
		// Like the Meta executor, keep an existing API key when no device
		// grant is present. No acquisition occurred, so no success is due.
		if reason == "missing_dca_token" {
			if _, key := MetaCredentials(a); key != "" {
				return GrantRefreshResult{}, nil
			}
		}
		return GrantRefreshResult{UnsupportedReason: reason}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	provider := refreshFamilies[strings.ToLower(strings.TrimSpace(a.Provider))]
	if client == nil && (provider == "copilot" || provider == "antigravity" || provider == "google-ultra") {
		var proxy config.SDKConfig
		if cfg != nil {
			proxy = cfg.SDKConfig
		}
		if a.ProxyURL != "" {
			proxy.ProxyURL = a.ProxyURL
		}
		timeout := 30 * time.Second
		if provider == "google-ultra" {
			timeout = googleultra.TokenTimeout
		}
		client = util.SetProxy(&proxy, &http.Client{Timeout: timeout})
	}
	var updated *cliproxyauth.Auth
	var err error
	switch provider {
	case "codex":
		acquired, errRefresh := RefreshCodexGrants(ctx, NewCodexGrantClient(cfg, a.ProxyURL, client), a, time.Now())
		if !acquired {
			return GrantRefreshResult{}, errRefresh
		}
		if errRefresh == nil {
			delete(a.Metadata, CodexRefreshOutcomeMetadataKey)
		}
		return GrantRefreshResult{Auth: a, Acquired: true}, errRefresh
	case "antigravity":
		isolated, cleanup := AntigravityOAuthClient(client)
		defer cleanup()
		grant, errGrant := ExchangeAntigravityGrant(ctx, isolated, grantString(a.Metadata, "refresh_token"), time.Now)
		if errGrant != nil {
			return GrantRefreshResult{}, errGrant
		}
		ApplyAntigravityGrant(a.Metadata, grant)
		updated = a
	case "claude":
		updated, err = RefreshClaude(ctx, cfg, a, client, nil)
	case "kimi":
		updated, err = RefreshKimi(ctx, cfg, a, client)
	case "xai":
		updated, err = RefreshXAI(ctx, cfg, a, client)
	case "meta":
		updated, err = RefreshMeta(ctx, cfg, a, MetaDCAToken(a), client)
	case "copilot":
		updated, err = RefreshCopilot(ctx, client, a, grantString(a.Metadata, "refresh_token"))
	case "google-ultra":
		updated, err = RefreshGoogleUltra(ctx, cfg, a, client, "")
	}
	return GrantRefreshResult{Auth: updated, Acquired: updated != nil && err == nil}, err
}
