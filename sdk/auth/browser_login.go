package auth

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/googleultra"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

const (
	xaiBrowserRedirect   = "http://127.0.0.1:56121/callback"
	devinBrowserRedirect = "http://127.0.0.1:57121/callback"
)

// ErrLoginNotConfigured identifies missing provider-wide client settings.
var ErrLoginNotConfigured = googleultra.ErrNotConfigured

// BrowserLogin holds the URL and the private data for a single pending
// authorization. Hosts must persist SessionData server-side, bound to state.
// A zero Lifetime leaves expiry to the host's normal session policy.
type BrowserLogin struct {
	URL             string
	SessionProvider string
	SessionData     map[string]any `json:"-"`
	Lifetime        time.Duration
}

// BeginBrowserLogin starts a built-in authorization-code flow without opening
// a browser or writing any files. The host generates and validates state.
func BeginBrowserLogin(ctx context.Context, cfg *config.Config, provider, state string, forceConsent bool) (*BrowserLogin, error) {
	return BeginBrowserLoginWithOptions(ctx, cfg, provider, state, forceConsent, nil)
}

// BeginBrowserLoginWithOptions is BeginBrowserLogin for the account type selected
// by opts. Only antigravity reads opts: Metadata[AntigravityAuthModeMetadataKey]
// and, for an enterprise login, ProjectID. The validated choice is kept in
// SessionData, so CompleteBrowserLogin finishes the same kind of login.
func BeginBrowserLoginWithOptions(ctx context.Context, cfg *config.Config, provider, state string, forceConsent bool, opts *LoginOptions) (*BrowserLogin, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	p, ok := LookupOAuthProvider(provider)
	if !ok || p.BrowserSession == "" {
		return nil, errors.New("unsupported browser login provider")
	}
	if strings.TrimSpace(state) == "" {
		return nil, errors.New("missing OAuth state")
	}
	data := make(map[string]any)
	login := &BrowserLogin{SessionProvider: p.BrowserSession, SessionData: data}
	setPKCE := func(verifier, challenge string) {
		data["code_verifier"], data["code_challenge"] = verifier, challenge
	}
	var errURL error
	switch p.Name {
	case "claude":
		pkce, err := claude.GeneratePKCECodes()
		if err != nil {
			return nil, err
		}
		setPKCE(pkce.CodeVerifier, pkce.CodeChallenge)
		login.URL, _, errURL = NewClaudeGrantClient(cfg, "", nil).GenerateAuthURL(state, pkce)
	case "codex":
		pkce, err := codex.GeneratePKCECodes()
		if err != nil {
			return nil, err
		}
		setPKCE(pkce.CodeVerifier, pkce.CodeChallenge)
		login.URL, errURL = NewCodexGrantClient(cfg, "", nil).GenerateAuthURL(state, pkce)
	case "antigravity":
		selection, errSelection := resolveAntigravityLoginSelection(opts)
		if errSelection != nil {
			return nil, errSelection
		}
		if selection.authMode != "" {
			data[AntigravityAuthModeMetadataKey] = selection.authMode
		}
		if selection.projectID != "" {
			data["project_id"] = selection.projectID
		}
		pkce, err := GenerateAntigravityPKCECodes()
		if err != nil {
			return nil, err
		}
		setPKCE(pkce.CodeVerifier, pkce.CodeChallenge)
		redirect := AntigravityDefaultCallbackURI()
		data["redirect_uri"] = redirect
		data[antigravity.OAuthClientMetadataKey] = antigravity.OAuthClientUnified
		login.URL = BuildAntigravityUnifiedAuthURLWithPKCE(state, redirect, pkce.CodeChallenge)
	case "xai":
		pkce, err := codex.GeneratePKCECodes()
		if err != nil {
			return nil, err
		}
		setPKCE(pkce.CodeVerifier, pkce.CodeChallenge)
		discovery, errDiscover := NewXAIBrowserLogin(cfg).DiscoverBrowser(ctx)
		if errDiscover != nil {
			return nil, errDiscover
		}
		nonce := rand.Text()
		data["redirect_uri"], data["nonce"] = xaiBrowserRedirect, nonce
		data["authorization_endpoint"], data["token_endpoint"] = discovery.AuthorizationEndpoint, discovery.TokenEndpoint
		login.URL, errURL = BuildXAIAuthorizationURL(discovery.AuthorizationEndpoint, xaiBrowserRedirect, pkce.CodeChallenge, state, nonce)
	case "devin":
		pkce, err := GenerateDevinPKCE()
		if err != nil {
			return nil, err
		}
		setPKCE(pkce.CodeVerifier, pkce.CodeChallenge)
		data["redirect_uri"] = devinBrowserRedirect
		login.URL = NewDevinLogin(nil).BuildAuthorizationURL(devinBrowserRedirect, pkce.CodeChallenge, state)
	case "google-ultra":
		if _, err := googleultra.ResolveClientSettings(cfg); err != nil {
			return nil, err
		}
		pkce, err := googleultra.GeneratePKCECodes()
		if err != nil {
			return nil, err
		}
		setPKCE(pkce.CodeVerifier, pkce.CodeChallenge)
		nonce, errNonce := googleultra.GenerateNonce()
		if errNonce != nil {
			return nil, errNonce
		}
		redirect := fmt.Sprintf("http://127.0.0.1:%d%s", googleultra.CallbackPort, googleultra.CallbackPath)
		data["redirect_uri"], data["nonce"] = redirect, nonce
		login.URL = googleultra.NewGoogleUltraAuth(cfg, nil).BuildAuthURL(state, nonce, redirect, pkce.CodeChallenge, forceConsent)
		login.Lifetime = googleultra.SignInTimeout
	default:
		return nil, errors.New("unsupported browser login provider")
	}
	if errURL != nil {
		return nil, errURL
	}
	return login, nil
}

// CompleteBrowserLogin exchanges a code for a credential after the host has
// matched the callback to a pending session. Pass the stored SessionProvider
// and SessionData, never parameters supplied by the callback itself. Pass nil
// for client to use each provider's default proxy-aware transport.
func CompleteBrowserLogin(ctx context.Context, cfg *config.Config, session, state, code string, data map[string]any, client *http.Client) (*coreauth.Auth, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(state) == "" {
		return nil, errors.New("missing OAuth state")
	}
	code = strings.TrimSpace(code)
	if code == "" {
		return nil, errors.New("missing authorization code")
	}
	verifier := grantString(data, "code_verifier")
	if verifier == "" {
		return nil, errors.New("missing PKCE verifier")
	}
	redirect := grantString(data, "redirect_uri")
	// These providers accept only an HTTP client, without a config argument.
	if client == nil && (session == "antigravity" || session == "devin") {
		client = &http.Client{Timeout: 60 * time.Second}
		if cfg != nil {
			client = util.SetProxy(&cfg.SDKConfig, client)
		}
	}
	switch session {
	case "anthropic":
		return CompleteClaudeCode(ctx, NewClaudeGrantClient(cfg, "", client), code, state, &ClaudePKCE{CodeVerifier: verifier})
	case "codex":
		return CompleteCodexCode(ctx, NewCodexGrantClient(cfg, "", client), code, codex.RedirectURI, &CodexPKCE{CodeVerifier: verifier})
	case "antigravity":
		isolated, cleanup := AntigravityOAuthClient(client)
		defer cleanup()
		opts := &LoginOptions{
			ProjectID: grantString(data, "project_id"),
			Metadata:  map[string]string{AntigravityAuthModeMetadataKey: grantString(data, AntigravityAuthModeMetadataKey)},
		}
		if strings.EqualFold(grantString(data, antigravity.OAuthClientMetadataKey), antigravity.OAuthClientUnified) {
			return CompleteAntigravityUnifiedOAuthWithOptions(ctx, code, redirect, verifier, opts, isolated)
		}
		return CompleteAntigravityOAuthWithOptions(ctx, code, redirect, verifier, opts, isolated)
	case "xai":
		if redirect == "" {
			redirect = xaiBrowserRedirect
		}
		svc := NewXAIBrowserLogin(cfg)
		if client != nil {
			svc.SetHTTPClient(client)
		}
		return CompleteXAIBrowserCode(ctx, svc, code, redirect, verifier, grantString(data, "token_endpoint"))
	case "devin":
		svc := NewDevinLogin(client)
		token, err := svc.ExchangeCodeForToken(ctx, code, verifier)
		if err != nil {
			return nil, err
		}
		return svc.CreateAuthRecord(ctx, token)
	case "google-ultra":
		nonce := grantString(data, "nonce")
		if nonce == "" || redirect == "" {
			return nil, errors.New("incomplete Google AI Ultra authorization session")
		}
		ctx, cancel := context.WithTimeout(ctx, googleultra.TokenTimeout)
		defer cancel()
		token, key, identity, err := googleultra.NewGoogleUltraAuth(cfg, client).ExchangeCode(ctx, code, verifier, redirect, nonce)
		if err != nil {
			return nil, err
		}
		if errContext := ctx.Err(); errContext != nil {
			return nil, errContext
		}
		record := BuildGoogleUltraLoginAuth(token, key, identity)
		if record == nil {
			return nil, errors.New("incomplete Google AI Ultra authorization")
		}
		return record, nil
	default:
		return nil, errors.New("unsupported browser login provider")
	}
}
