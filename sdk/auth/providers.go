package auth

import (
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/googleultra"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// OAuthProvider describes a built-in grant. BrowserSession is the provider name
// persisted by callback-based hosts. It is empty for non-browser grants.
// An empty RefreshFamily means the provider has no renewable grant.
type OAuthProvider struct {
	Name           string
	BrowserSession string
	RefreshFamily  string
}

var oauthProviders = make(map[string]OAuthProvider)
var callbackNames = make(map[string]string)

// Each manager needs its own authenticators, including mutable login options.
func builtInGrants(register func(Authenticator, string, string, ...string)) {
	register(NewClaudeAuthenticator(), "anthropic", "claude")
	register(NewCodexAuthenticator(), "codex", "codex", "openai")
	register(NewAntigravityAuthenticator(), "antigravity", "antigravity", "anti-gravity")
	register(NewXAIAuthenticator(), "xai", "xai", "x-ai", "x.ai", "grok")
	register(NewDevinAuthenticator(), "devin", "", "cognition")
	register(NewGoogleUltraAuthenticator(), "google-ultra", "google-ultra", "google_ultra", "google-ai-ultra")
	register(NewKimiAuthenticator(), "", "kimi")
	register(NewKimiAIAuthenticator(), "", "kimi")
	register(NewKimiAIDotAuthenticator(), "", "kimi")
	register(NewOpenCodeAuthenticator(), "", "opencode")
	register(CopilotAuthenticator{}, "", "copilot")
	register(NewMetaAuthenticator(), "", "meta")
}

// NewDefaultManager creates the standalone interactive login manager. Copilot
// keeps its explicit device-flow entry point.
func NewDefaultManager(store coreauth.Store) *Manager {
	manager := NewManager(store)
	builtInGrants(func(a Authenticator, _, _ string, _ ...string) {
		if a.Provider() != "copilot" {
			manager.Register(a)
		}
	})
	return manager
}

func init() {
	// Register login, renewal and callback spellings together. Device grants
	// and plugins must never be accepted as browser callback sessions.
	builtInGrants(func(a Authenticator, session, refresh string, aliases ...string) {
		name := a.Provider()
		coreauth.RegisterRefreshLeadProvider(name, a.RefreshLead)
		oauthProviders[name] = OAuthProvider{Name: name, BrowserSession: session, RefreshFamily: refresh}
		if session != "" {
			callbackNames[name] = session
			callbackNames[session] = session
			for _, alias := range aliases {
				callbackNames[alias] = session
			}
		}
	})
	oauthProviders["kimi.com"] = oauthProviders["kimi"]
	coreauth.RegisterRefreshLeadProvider("kimi.com", NewKimiAuthenticator().RefreshLead)
	// Standalone management also normalizes the Meta device-session aliases.
	callbackNames["meta"], callbackNames["muse"] = "meta", "meta"
}

// LookupOAuthProvider looks up an exact credential provider. Callback aliases
// are intentionally separate to avoid capturing plugin names at login time.
func LookupOAuthProvider(name string) (OAuthProvider, bool) {
	p, ok := oauthProviders[strings.ToLower(strings.TrimSpace(name))]
	return p, ok
}

// OAuthSessionProvider normalizes a callback spelling to its stored session name.
func OAuthSessionProvider(name string) string {
	return callbackNames[strings.ToLower(strings.TrimSpace(name))]
}

// IsBrowserSession reports whether a normalized session can exchange a code.
func IsBrowserSession(name string) bool {
	if name == "" {
		return false
	}
	for _, p := range oauthProviders {
		if p.BrowserSession == name {
			return true
		}
	}
	return false
}

// OAuthProviderEnabled checks prerequisites before advertising provider models.
// Unknown provider names remain available for host plugins.
func OAuthProviderEnabled(cfg *config.Config, provider string) bool {
	if strings.EqualFold(strings.TrimSpace(provider), googleultra.ProviderID) {
		_, err := googleultra.ResolveExecutionSettings(cfg)
		return err == nil
	}
	return true
}

// DefaultOAuthModels returns an independent copy of the provider's static
// catalog. Hosts with live catalogs can use it for newly supported providers.
func DefaultOAuthModels(provider string) []*registry.ModelInfo {
	p, ok := LookupOAuthProvider(provider)
	if !ok {
		return nil
	}
	return registry.GetStaticModelDefinitionsByChannel(p.Name)
}
