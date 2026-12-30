package auth

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/browser"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

// AntigravityAuthenticator implements OAuth login for the antigravity provider.
type AntigravityAuthenticator struct{}

// NewAntigravityAuthenticator constructs a new authenticator instance.
func NewAntigravityAuthenticator() Authenticator { return &AntigravityAuthenticator{} }

// Provider returns the provider key for antigravity.
func (AntigravityAuthenticator) Provider() string { return "antigravity" }

// RefreshLead instructs the manager to refresh 30 minutes before expiry.
func (AntigravityAuthenticator) RefreshLead() *time.Duration {
	return new(30 * time.Minute)
}

// Login launches a local OAuth flow to obtain antigravity tokens and persists them.
func (AntigravityAuthenticator) Login(ctx context.Context, cfg *config.Config, opts *LoginOptions) (*coreauth.Auth, error) {
	if cfg == nil {
		return nil, fmt.Errorf("cliproxy auth: configuration is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if opts == nil {
		opts = &LoginOptions{}
	}
	// Reject an unusable account type before the browser flow starts.
	selection, errSelection := resolveAntigravityLoginSelection(opts)
	if errSelection != nil {
		return nil, errSelection
	}

	callbackPort := antigravity.CallbackPort
	if opts.CallbackPort > 0 {
		callbackPort = opts.CallbackPort
	}

	authSvc := antigravity.NewAntigravityAuth(cfg, nil)

	state, err := misc.GenerateRandomState()
	if err != nil {
		return nil, fmt.Errorf("antigravity: failed to generate state: %w", err)
	}

	pkceCodes, errPKCE := antigravity.GeneratePKCECodes()
	if errPKCE != nil {
		return nil, fmt.Errorf("antigravity: failed to generate PKCE codes: %w", errPKCE)
	}

	srv, port, cbChan, errServer := startAntigravityCallbackServer(callbackPort, state)
	if errServer != nil {
		return nil, fmt.Errorf("antigravity: failed to start callback server: %w", errServer)
	}
	defer closeAntigravityCallbackServer(srv)

	redirectURI := fmt.Sprintf("http://localhost:%d/oauth-callback", port)
	authURL := authSvc.BuildUnifiedAuthURLWithPKCE(state, redirectURI, pkceCodes.CodeChallenge)

	if !opts.NoBrowser {
		fmt.Println("Opening browser for antigravity authentication")
		if !browser.IsAvailable() {
			log.Warn("No browser available; please open the URL manually")
			util.PrintSSHTunnelInstructions(port)
			fmt.Printf("Visit the following URL to continue authentication:\n%s\n", authURL)
		} else if errOpen := browser.OpenURL(authURL); errOpen != nil {
			log.Warnf("Failed to open browser automatically: %v", errOpen)
			util.PrintSSHTunnelInstructions(port)
			fmt.Printf("Visit the following URL to continue authentication:\n%s\n", authURL)
		}
	} else {
		util.PrintSSHTunnelInstructions(port)
		fmt.Printf("Visit the following URL to continue authentication:\n%s\n", authURL)
	}

	fmt.Println("Waiting for antigravity authentication callback...")

	var cbRes callbackResult
	timeoutTimer := time.NewTimer(5 * time.Minute)
	defer timeoutTimer.Stop()

	var manualPromptTimer *time.Timer
	var manualPromptC <-chan time.Time
	if opts.Prompt != nil {
		manualPromptTimer = time.NewTimer(15 * time.Second)
		manualPromptC = manualPromptTimer.C
		defer manualPromptTimer.Stop()
	}

	var manualInputCh <-chan string
	var manualInputErrCh <-chan error

waitForCallback:
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case res := <-cbChan:
			cbRes = res
			break waitForCallback
		case <-manualPromptC:
			manualPromptC = nil
			if manualPromptTimer != nil {
				manualPromptTimer.Stop()
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case res := <-cbChan:
				cbRes = res
				break waitForCallback
			default:
			}
			manualInputCh, manualInputErrCh = misc.AsyncPrompt(opts.Prompt, "Paste the antigravity callback URL (or press Enter to keep waiting): ")
			continue
		case input := <-manualInputCh:
			manualInputCh = nil
			manualInputErrCh = nil
			parsed, errParse := misc.ParseOAuthCallback(input)
			if errParse != nil {
				return nil, errParse
			}
			if parsed == nil {
				continue
			}
			cbRes = callbackResult{
				Code:  parsed.Code,
				State: parsed.State,
				Error: parsed.Error,
			}
			break waitForCallback
		case errManual := <-manualInputErrCh:
			return nil, errManual
		case <-timeoutTimer.C:
			return nil, fmt.Errorf("antigravity: authentication timed out")
		}
	}

	if cbRes.Error != "" {
		return nil, fmt.Errorf("antigravity: authentication denied")
	}
	if cbRes.State != state {
		return nil, fmt.Errorf("antigravity: invalid state")
	}
	if cbRes.Code == "" {
		return nil, fmt.Errorf("antigravity: missing authorization code")
	}

	closeAntigravityCallbackServer(srv)
	return completeAntigravityLogin(ctx, authSvc, cbRes.Code, redirectURI, pkceCodes.CodeVerifier, true, selection)
}

// AntigravityAuthModeMetadataKey is the LoginOptions.Metadata key that selects
// the account type of an Antigravity login. An enterprise login also needs
// LoginOptions.ProjectID, the Google Cloud project that holds the licence.
const AntigravityAuthModeMetadataKey = "auth_mode"

const (
	// AntigravityAuthModePersonalConsumer selects a consumer Google account.
	AntigravityAuthModePersonalConsumer = antigravity.AuthModePersonalConsumer
	// AntigravityAuthModeBusinessLicensedEnterprise selects a Google enterprise
	// subscription whose licence is bound to LoginOptions.ProjectID.
	AntigravityAuthModeBusinessLicensedEnterprise = antigravity.AuthModeBusinessLicensedEnterprise
)

// antigravityLoginSelection is the account type chosen for a login.
type antigravityLoginSelection struct {
	authMode  string
	projectID string
}

// resolveAntigravityLoginSelection validates the account type requested through
// LoginOptions. The project is read only for an enterprise login, so callers
// that set ProjectID for other providers keep the consumer flow.
func resolveAntigravityLoginSelection(opts *LoginOptions) (antigravityLoginSelection, error) {
	if opts == nil {
		return antigravityLoginSelection{}, nil
	}
	mode, okMode := antigravity.NormalizeLoginAuthMode(opts.Metadata[AntigravityAuthModeMetadataKey])
	if !okMode {
		return antigravityLoginSelection{}, fmt.Errorf("antigravity: invalid auth mode, want %s or %s",
			antigravity.AuthModePersonalConsumer, antigravity.AuthModeBusinessLicensedEnterprise)
	}
	selection := antigravityLoginSelection{authMode: mode}
	if mode != antigravity.AuthModeBusinessLicensedEnterprise {
		return selection, nil
	}
	if strings.TrimSpace(opts.ProjectID) == "" {
		return antigravityLoginSelection{}, fmt.Errorf("antigravity: a project ID is required for enterprise login")
	}
	selection.projectID = antigravity.NormalizeQuotaProjectID(opts.ProjectID)
	if !antigravity.ValidLoginProjectID(selection.projectID) {
		return antigravityLoginSelection{}, fmt.Errorf("antigravity: invalid enterprise project ID")
	}
	return selection, nil
}

func closeAntigravityCallbackServer(srv *http.Server) {
	if errClose := srv.Close(); errClose != nil && !errors.Is(errClose, http.ErrServerClosed) {
		log.Warnf("antigravity callback server close error: %v", errClose)
	}
}

type callbackResult struct {
	Code  string
	Error string
	State string
}

func startAntigravityCallbackServer(port int, expectedState string) (*http.Server, int, <-chan callbackResult, error) {
	if port <= 0 {
		port = antigravity.CallbackPort
	}
	addr := net.JoinHostPort("127.0.0.1", fmt.Sprint(port))
	listener, err := net.Listen("tcp4", addr)
	if err != nil {
		return nil, 0, nil, err
	}
	port = listener.Addr().(*net.TCPAddr).Port
	resultCh := make(chan callbackResult, 1)

	mux := http.NewServeMux()
	mux.HandleFunc("/oauth-callback", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		res := callbackResult{
			Code:  strings.TrimSpace(q.Get("code")),
			Error: strings.TrimSpace(q.Get("error")),
			State: strings.TrimSpace(q.Get("state")),
		}
		if r.Method != http.MethodGet || res.State != expectedState {
			http.Error(w, "Invalid OAuth callback", http.StatusBadRequest)
			return
		}
		body := "<h1>Login failed</h1><p>Please check the CLI output.</p>"
		if res.Code != "" && res.Error == "" {
			body = "<h1>Login successful</h1><p>You can close this window.</p>"
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		_, _ = w.Write([]byte(body))
		_ = http.NewResponseController(w).Flush()
		select {
		case resultCh <- res:
		default:
		}
	})

	srv := &http.Server{Handler: mux}
	go func() {
		if errServe := srv.Serve(listener); errServe != nil && !errors.Is(errServe, http.ErrServerClosed) {
			log.Warnf("antigravity callback server error: %v", errServe)
		}
	}()

	return srv, port, resultCh, nil
}

// FetchAntigravityProjectID exposes project discovery for external callers.
func FetchAntigravityProjectID(ctx context.Context, accessToken string, httpClient *http.Client) (string, error) {
	return FetchAntigravityProjectIDForMetadata(ctx, accessToken, nil, httpClient)
}

// FetchAntigravityProjectIDForMetadata exposes project discovery for external callers,
// applying metadata-derived headers such as X-Aicode-Account-Track for Unified OAuth tokens.
func FetchAntigravityProjectIDForMetadata(ctx context.Context, accessToken string, metadata map[string]any, httpClient *http.Client) (string, error) {
	projectID, _, errFetch := FetchAntigravityProjectIDWithTierForMetadata(ctx, accessToken, metadata, httpClient)
	return projectID, errFetch
}

// FetchAntigravityProjectIDWithTier exposes project and paidTier discovery for external callers.
func FetchAntigravityProjectIDWithTier(ctx context.Context, accessToken string, httpClient *http.Client) (string, string, error) {
	return FetchAntigravityProjectIDWithTierForMetadata(ctx, accessToken, nil, httpClient)
}

// FetchAntigravityProjectIDWithTierForMetadata exposes project and paidTier discovery for
// external callers, applying metadata-derived headers such as X-Aicode-Account-Track for
// Unified OAuth tokens.
func FetchAntigravityProjectIDWithTierForMetadata(ctx context.Context, accessToken string, metadata map[string]any, httpClient *http.Client) (string, string, error) {
	cfg := &config.Config{}
	authSvc := antigravity.NewAntigravityAuth(cfg, httpClient)
	authSvc.SetAccountTrack(antigravity.AccountTrackForMetadata(metadata))
	return authSvc.FetchProjectIDWithTier(ctx, accessToken)
}

// AntigravityDefaultCallbackPort is the default local port used for Antigravity OAuth loopback callbacks.
const AntigravityDefaultCallbackPort = antigravity.CallbackPort

// AntigravityTokenResponse captures the tokens returned by Antigravity OAuth exchange.
type AntigravityTokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
	TokenType    string `json:"token_type"`
	Scope        string `json:"scope"`
	OAuthClient  string `json:"oauth_client,omitempty"`
}

// AntigravityDefaultCallbackURI returns the default loopback redirect URI for Antigravity OAuth.
func AntigravityDefaultCallbackURI() string {
	return fmt.Sprintf("http://localhost:%d/oauth-callback", AntigravityDefaultCallbackPort)
}

// AntigravityAccountTrack returns the X-Aicode-Account-Track header value required
// on Cloud Code v1internal requests for Unified OAuth credentials, or empty string
// for legacy Consumer credentials.
func AntigravityAccountTrack(metadata map[string]any) string {
	return antigravity.AccountTrackForMetadata(metadata)
}

// AntigravityUserAgent returns the canonical User-Agent string used by the Antigravity Hub family.
func AntigravityUserAgent() string {
	return misc.AntigravityUserAgent()
}

// StartAntigravityVersionUpdater starts background refresh for the Antigravity Hub version
// using the inherited process environment proxy settings. If an updater is already active,
// this call is a no-op and preserves the active updater and its proxy configuration.
func StartAntigravityVersionUpdater(ctx context.Context) {
	misc.StartAntigravityVersionUpdater(ctx)
}

// StartAntigravityVersionUpdaterWithProxy starts background refresh for the Antigravity Hub
// version using the configured proxyURL. An empty proxyURL inherits process environment proxies,
// while "direct" or "none" bypasses them. A later call cancels any previous updater goroutine
// and binds the new context and proxy URL.
func StartAntigravityVersionUpdaterWithProxy(ctx context.Context, proxyURL string) {
	misc.StartAntigravityVersionUpdaterWithProxy(ctx, proxyURL)
}

// StartAntigravityVersionUpdaterWithProxyProvider starts background refresh for the Antigravity Hub
// version using proxyProvider to resolve the active proxy setting on each fetch. A later call
// cancels any previous updater goroutine and binds the new context and proxy provider.
func StartAntigravityVersionUpdaterWithProxyProvider(ctx context.Context, proxyProvider func() string) {
	misc.StartAntigravityVersionUpdaterWithProxyProvider(ctx, proxyProvider)
}

// AntigravityRequestUserAgent returns the User-Agent for Antigravity runtime requests,
// falling back to AntigravityUserAgent when userAgent is empty.
func AntigravityRequestUserAgent(userAgent string) string {
	return misc.AntigravityRequestUserAgent(userAgent)
}

// AntigravityPKCECodes exposes PKCE S256 verifier and challenge values for Antigravity OAuth.
type AntigravityPKCECodes = antigravity.PKCECodes

// GenerateAntigravityPKCECodes generates a PKCE S256 verifier and challenge pair.
func GenerateAntigravityPKCECodes() (*AntigravityPKCECodes, error) {
	return antigravity.GeneratePKCECodes()
}

// BuildAntigravityAuthURL generates the OAuth authorization URL for Antigravity.
// If redirectURI is empty, the default loopback callback URI is used.
func BuildAntigravityAuthURL(state, redirectURI string) string {
	return BuildAntigravityAuthURLWithPKCE(state, redirectURI, "")
}

// BuildAntigravityAuthURLWithPKCE generates the OAuth authorization URL for Antigravity
// with optional PKCE S256 parameters when codeChallenge is non-empty.
func BuildAntigravityAuthURLWithPKCE(state, redirectURI, codeChallenge string) string {
	authSvc := antigravity.NewAntigravityAuth(nil, nil)
	return authSvc.BuildAuthURLWithPKCE(state, redirectURI, codeChallenge)
}

// BuildAntigravityUnifiedAuthURLWithPKCE generates the Unified OAuth authorization URL
// for Antigravity (884354919052 client + flexible-api scope + PKCE S256).
// If redirectURI is empty, AntigravityDefaultCallbackURI() is used.
func BuildAntigravityUnifiedAuthURLWithPKCE(state, redirectURI, codeChallenge string) string {
	authSvc := antigravity.NewAntigravityAuth(nil, nil)
	return authSvc.BuildUnifiedAuthURLWithPKCE(state, redirectURI, codeChallenge)
}

// ExchangeAntigravityCode exchanges an authorization code for access and refresh tokens.
func ExchangeAntigravityCode(ctx context.Context, code, redirectURI string, httpClient *http.Client) (*AntigravityTokenResponse, error) {
	return ExchangeAntigravityCodeWithPKCE(ctx, code, redirectURI, "", httpClient)
}

// ExchangeAntigravityCodeWithPKCE exchanges an authorization code for access and refresh tokens,
// attaching code_verifier when non-empty.
func ExchangeAntigravityCodeWithPKCE(ctx context.Context, code, redirectURI, codeVerifier string, httpClient *http.Client) (*AntigravityTokenResponse, error) {
	if strings.TrimSpace(redirectURI) == "" {
		redirectURI = AntigravityDefaultCallbackURI()
	}
	authSvc := antigravity.NewAntigravityAuth(nil, httpClient)
	tokenResp, errExchange := authSvc.ExchangeCodeForTokensWithPKCE(ctx, code, redirectURI, codeVerifier)
	if errExchange != nil {
		return nil, errExchange
	}
	if tokenResp == nil {
		return nil, fmt.Errorf("antigravity: empty token response")
	}
	return &AntigravityTokenResponse{
		AccessToken:  tokenResp.AccessToken,
		RefreshToken: tokenResp.RefreshToken,
		ExpiresIn:    tokenResp.ExpiresIn,
		TokenType:    tokenResp.TokenType,
		Scope:        tokenResp.Scope,
		OAuthClient:  tokenResp.OAuthClient,
	}, nil
}

// ExchangeAntigravityUnifiedCodeWithPKCE exchanges an authorization code using the Unified
// Antigravity OAuth client (defaulting redirectURI to AntigravityDefaultCallbackURI()).
func ExchangeAntigravityUnifiedCodeWithPKCE(ctx context.Context, code, redirectURI, codeVerifier string, httpClient *http.Client) (*AntigravityTokenResponse, error) {
	if strings.TrimSpace(redirectURI) == "" {
		redirectURI = AntigravityDefaultCallbackURI()
	}
	authSvc := antigravity.NewAntigravityAuth(nil, httpClient)
	tokenResp, errExchange := authSvc.ExchangeUnifiedCodeForTokensWithPKCE(ctx, code, redirectURI, codeVerifier)
	if errExchange != nil {
		return nil, errExchange
	}
	if tokenResp == nil {
		return nil, fmt.Errorf("antigravity: empty token response")
	}
	return &AntigravityTokenResponse{
		AccessToken:  tokenResp.AccessToken,
		RefreshToken: tokenResp.RefreshToken,
		ExpiresIn:    tokenResp.ExpiresIn,
		TokenType:    tokenResp.TokenType,
		Scope:        tokenResp.Scope,
		OAuthClient:  tokenResp.OAuthClient,
	}, nil
}

// FetchAntigravityUserInfo retrieves the user email address using the given access token.
func FetchAntigravityUserInfo(ctx context.Context, accessToken string, httpClient *http.Client) (string, error) {
	authSvc := antigravity.NewAntigravityAuth(nil, httpClient)
	return authSvc.FetchUserInfo(ctx, accessToken)
}

// BuildAntigravityAuth constructs an in-memory *coreauth.Auth object from token credentials and metadata.
func BuildAntigravityAuth(tokenResp *AntigravityTokenResponse, email, projectID string) *coreauth.Auth {
	return BuildAntigravityAuthWithTier(tokenResp, email, projectID, "")
}

// BuildAntigravityAuthWithTier constructs an in-memory *coreauth.Auth object from token
// credentials, email, projectID, and optional resolved paidTierID persisted under metadata["paid_tier"].
func BuildAntigravityAuthWithTier(tokenResp *AntigravityTokenResponse, email, projectID, paidTierID string) *coreauth.Auth {
	if tokenResp == nil || antigravity.CredentialFileName(email) == "" {
		return nil
	}
	now := time.Now()
	metadata := map[string]any{
		"type":          "antigravity",
		"access_token":  tokenResp.AccessToken,
		"refresh_token": tokenResp.RefreshToken,
		"expires_in":    tokenResp.ExpiresIn,
		"timestamp":     now.UnixMilli(),
		"expired":       now.Add(time.Duration(tokenResp.ExpiresIn) * time.Second).Format(time.RFC3339),
	}
	email = strings.TrimSpace(email)
	if email != "" {
		metadata["email"] = email
	}
	projectID = strings.TrimSpace(projectID)
	if projectID != "" {
		metadata["project_id"] = projectID
	}
	if scope := strings.TrimSpace(tokenResp.Scope); scope != "" {
		metadata["scope"] = scope
		metadata["aicode_scope_granted"] = antigravity.HasAICodeScope(scope)
	}
	if oauthClient := strings.TrimSpace(tokenResp.OAuthClient); oauthClient != "" {
		metadata[antigravity.OAuthClientMetadataKey] = oauthClient
	}
	paidTierID = strings.TrimSpace(paidTierID)
	if paidTierID != "" && !strings.EqualFold(paidTierID, "free-tier") {
		metadata["paid_tier"] = paidTierID
	}

	fileName := antigravity.CredentialFileName(email)
	label := email
	if label == "" {
		label = "antigravity"
	}

	return &coreauth.Auth{
		ID:       fileName,
		Provider: "antigravity",
		FileName: fileName,
		Label:    label,
		Metadata: metadata,
	}
}

// CompleteAntigravityOAuth performs code exchange, user identity retrieval, and GCP project discovery
// using an injected HTTP client, returning an assembled *coreauth.Auth without touching the filesystem.
func CompleteAntigravityOAuth(ctx context.Context, code, redirectURI string, httpClient *http.Client) (*coreauth.Auth, error) {
	return CompleteAntigravityOAuthWithPKCE(ctx, code, redirectURI, "", httpClient)
}

// CompleteAntigravityOAuthWithPKCE performs PKCE-authenticated code exchange, user identity retrieval,
// and GCP project discovery using an injected HTTP client.
func CompleteAntigravityOAuthWithPKCE(ctx context.Context, code, redirectURI, codeVerifier string, httpClient *http.Client) (*coreauth.Auth, error) {
	return CompleteAntigravityOAuthWithOptions(ctx, code, redirectURI, codeVerifier, nil, httpClient)
}

// CompleteAntigravityOAuthWithOptions is CompleteAntigravityOAuthWithPKCE for the account type
// selected by opts. Only Metadata[AntigravityAuthModeMetadataKey] and ProjectID are read, as in
// AntigravityAuthenticator.Login: an enterprise login verifies the licence for ProjectID instead
// of running consumer project discovery. Unusable options fail before the code is exchanged.
func CompleteAntigravityOAuthWithOptions(ctx context.Context, code, redirectURI, codeVerifier string, opts *LoginOptions, httpClient *http.Client) (*coreauth.Auth, error) {
	return completeAntigravityLoginWithOptions(ctx, code, redirectURI, codeVerifier, false, opts, httpClient)
}

// CompleteAntigravityUnifiedOAuthWithPKCE performs Unified PKCE-authenticated code exchange,
// user identity retrieval, and GCP project discovery using an injected HTTP client.
func CompleteAntigravityUnifiedOAuthWithPKCE(ctx context.Context, code, redirectURI, codeVerifier string, httpClient *http.Client) (*coreauth.Auth, error) {
	return CompleteAntigravityUnifiedOAuthWithOptions(ctx, code, redirectURI, codeVerifier, nil, httpClient)
}

// CompleteAntigravityUnifiedOAuthWithOptions is CompleteAntigravityOAuthWithOptions for a code
// issued to the Unified OAuth client.
func CompleteAntigravityUnifiedOAuthWithOptions(ctx context.Context, code, redirectURI, codeVerifier string, opts *LoginOptions, httpClient *http.Client) (*coreauth.Auth, error) {
	return completeAntigravityLoginWithOptions(ctx, code, redirectURI, codeVerifier, true, opts, httpClient)
}

func completeAntigravityLoginWithOptions(ctx context.Context, code, redirectURI, codeVerifier string, unified bool, opts *LoginOptions, httpClient *http.Client) (*coreauth.Auth, error) {
	selection, errSelection := resolveAntigravityLoginSelection(opts)
	if errSelection != nil {
		return nil, errSelection
	}
	if strings.TrimSpace(redirectURI) == "" {
		redirectURI = AntigravityDefaultCallbackURI()
	}
	return completeAntigravityLogin(ctx, antigravity.NewAntigravityAuth(nil, httpClient), code, redirectURI, codeVerifier, unified, selection)
}

func completeAntigravityUnifiedLogin(ctx context.Context, authSvc *antigravity.AntigravityAuth, code, redirectURI, codeVerifier string) (*coreauth.Auth, error) {
	return completeAntigravityLogin(ctx, authSvc, code, redirectURI, codeVerifier, true, antigravityLoginSelection{})
}

func completeAntigravityLogin(ctx context.Context, authSvc *antigravity.AntigravityAuth, code, redirectURI, codeVerifier string, unified bool, selection antigravityLoginSelection) (*coreauth.Auth, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, antigravity.OAuthLoginTimeout)
	defer cancel()

	var (
		token       *antigravity.TokenResponse
		errExchange error
	)
	if unified {
		token, errExchange = authSvc.ExchangeUnifiedCodeForTokensWithPKCE(ctx, code, redirectURI, codeVerifier)
	} else {
		token, errExchange = authSvc.ExchangeCodeForTokensWithPKCE(ctx, code, redirectURI, codeVerifier)
	}
	if errExchange != nil {
		return nil, fmt.Errorf("antigravity: token exchange failed: %w", errExchange)
	}
	if token == nil || strings.TrimSpace(token.AccessToken) == "" {
		return nil, fmt.Errorf("antigravity: token exchange returned empty access token")
	}
	authSvc.SetAccountTrack(antigravity.AccountTrackForMetadata(map[string]any{
		antigravity.OAuthClientMetadataKey: token.OAuthClient,
	}))
	email, subject, errUserInfo := authSvc.FetchLoginIdentity(ctx, token.AccessToken)
	if errUserInfo != nil {
		return nil, fmt.Errorf("antigravity: fetch user info failed: %w", errUserInfo)
	}
	var project antigravity.LoginProject
	if selection.authMode == antigravity.AuthModeBusinessLicensedEnterprise {
		// Enterprise accounts are not onboarded through loadCodeAssist: the
		// licence is verified against the project the administrator supplied.
		var errLicence error
		project, errLicence = authSvc.FetchEnterpriseLoginProject(ctx, token.RefreshToken, token.OAuthClient, selection.projectID)
		if errLicence != nil {
			if errCtx := ctx.Err(); errCtx != nil {
				return nil, errCtx
			}
			return nil, fmt.Errorf("antigravity: enterprise licence verification failed for project %s: %w", selection.projectID, errLicence)
		}
	} else {
		var errProject error
		project, errProject = authSvc.FetchLoginProject(ctx, strings.TrimSpace(token.AccessToken))
		if errProject != nil {
			if errCtx := ctx.Err(); errCtx != nil {
				return nil, errCtx
			}
			return nil, fmt.Errorf("antigravity: project or account eligibility verification failed")
		}
		project.AuthMode = selection.authMode
	}
	record := BuildAntigravityLoginAuth(token, email, subject, project)
	if record == nil {
		return nil, fmt.Errorf("antigravity: incomplete login credential")
	}
	return record, nil
}

// AntigravityLoginCredentialID returns the ID a login stores the credential of
// the Google account subject under, or "" when the subject is unusable.
func AntigravityLoginCredentialID(subject string) string {
	binding := antigravity.LoginAccountBinding(subject)
	if binding == "" {
		return ""
	}
	return "antigravity-" + binding + ".json"
}

// BuildAntigravityLoginAuth builds a credential using an already verified Google account.
func BuildAntigravityLoginAuth(token *antigravity.TokenResponse, email, subject string, project antigravity.LoginProject) *coreauth.Auth {
	binding := antigravity.LoginAccountBinding(subject)
	if binding == "" || !antigravity.ValidLoginProjectID(project.ID) || token == nil ||
		strings.TrimSpace(token.AccessToken) == "" || strings.TrimSpace(token.RefreshToken) == "" || token.ExpiresIn <= 0 || token.ExpiresIn > 24*60*60 {
		return nil
	}
	record := BuildAntigravityAuthWithTier((*AntigravityTokenResponse)(token), email, project.ID, project.PaidTier)
	if record == nil {
		return nil
	}
	record.FileName = AntigravityLoginCredentialID(subject)
	record.ID = record.FileName
	record.Label = "antigravity"
	record.Metadata[antigravity.LoginAccountBindingKey] = binding
	record.Metadata["scope"] = token.Scope
	// This flag describes the auth/aicode scope only. A Business AICode route
	// needs cloud-platform, which the persisted scope string answers.
	record.Metadata["aicode_scope_granted"] = antigravity.HasAICodeScope(token.Scope)
	// Empty values clear stale discovery metadata on re-login.
	if paidTier := strings.TrimSpace(project.PaidTier); strings.EqualFold(paidTier, "free-tier") {
		record.Metadata["paid_tier"] = ""
	} else {
		record.Metadata["paid_tier"] = paidTier
	}
	record.Metadata["current_tier"] = project.CurrentTier
	record.Metadata["region"] = project.Region
	// An unspecified mode keeps whatever the stored credential already has.
	if authMode := strings.TrimSpace(project.AuthMode); authMode != "" {
		record.Metadata["auth_mode"] = authMode
	}
	if strings.EqualFold(strings.TrimSpace(project.AuthMode), antigravity.AuthModeBusinessLicensedEnterprise) {
		// The licence was verified against project.ID. A stored quota_project
		// outranks project_id, so clear it instead of letting the save merge
		// restore a project the licence was never checked against.
		record.Metadata["quota_project"] = ""
		// Business AICode binds the licence location in every request path.
		record.Metadata["license_location"] = antigravity.NormalizeBusinessLicenseLocation(project.LicenseLocation)
	}
	return record
}
