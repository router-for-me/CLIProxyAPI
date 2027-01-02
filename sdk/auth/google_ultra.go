package auth

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/googleultra"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/browser"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/constant"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

// GoogleUltraDefaultCallbackPort is the default loopback port for Google AI Ultra OAuth callbacks.
const GoogleUltraDefaultCallbackPort = googleultra.CallbackPort

const (
	googleUltraSignInNote = `Sign in with the Google account that has your Google AI Ultra plan, and keep "Use your Google Account to access generative AI capabilities" checked.`
	googleUltraAccessNote = `If Google shows an "Access blocked" page for this app, this Google account is not enabled for Google AI Ultra plan sign-in yet.`
)

// GoogleUltraAuthenticator implements OAuth login with PKCE + RFC 9449 DPoP for the google-ultra provider.
type GoogleUltraAuthenticator struct{}

// NewGoogleUltraAuthenticator constructs a new Google AI Ultra authenticator instance.
func NewGoogleUltraAuthenticator() Authenticator {
	return &GoogleUltraAuthenticator{}
}

// Provider returns the provider key for Google AI Ultra.
func (GoogleUltraAuthenticator) Provider() string {
	return constant.GoogleUltra
}

// RefreshLead instructs the manager to refresh 15 minutes before access token expiry.
func (GoogleUltraAuthenticator) RefreshLead() *time.Duration {
	return new(15 * time.Minute)
}

// Login launches a loopback OAuth flow to obtain Google AI Ultra tokens bound to a P-256 DPoP key.
func (GoogleUltraAuthenticator) Login(ctx context.Context, cfg *config.Config, opts *LoginOptions) (*coreauth.Auth, error) {
	if cfg == nil {
		return nil, fmt.Errorf("cliproxy auth: configuration is required")
	}
	if _, errCfg := googleultra.ResolveClientSettings(cfg); errCfg != nil {
		return nil, errCfg
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if opts == nil {
		opts = &LoginOptions{}
	}

	callbackPort := googleultra.CallbackPort
	explicitPort := false
	if opts.CallbackPort > 0 {
		callbackPort = opts.CallbackPort
		explicitPort = true
	}

	authSvc := googleultra.NewGoogleUltraAuth(cfg, nil)

	state, errState := misc.GenerateRandomState()
	if errState != nil {
		return nil, fmt.Errorf("google-ultra: failed to generate state: %w", errState)
	}
	nonce, errNonce := googleultra.GenerateNonce()
	if errNonce != nil {
		return nil, fmt.Errorf("google-ultra: failed to generate nonce: %w", errNonce)
	}
	pkceCodes, errPKCE := googleultra.GeneratePKCECodes()
	if errPKCE != nil {
		return nil, fmt.Errorf("google-ultra: failed to generate PKCE codes: %w", errPKCE)
	}

	srv, port, cbChan, errServer := startGoogleUltraCallbackServer(opts.CallbackHost, callbackPort, state)
	if errServer != nil && !explicitPort {
		srv, port, cbChan, errServer = startGoogleUltraCallbackServer(opts.CallbackHost, 0, state)
	}
	if errServer != nil {
		return nil, fmt.Errorf("google-ultra: failed to start callback server: %w", errServer)
	}
	defer closeGoogleUltraCallbackServer(srv)

	redirectURI := fmt.Sprintf("http://127.0.0.1:%d%s", port, googleultra.CallbackPath)
	reconsent := googleultra.ShouldForceReconsent(cfg.AuthDir)
	authURL := authSvc.BuildAuthURL(state, nonce, redirectURI, pkceCodes.CodeChallenge, reconsent)

	fmt.Println(googleUltraSignInNote)
	fmt.Println(googleUltraAccessNote)
	if !opts.NoBrowser {
		fmt.Println("Opening browser for Google AI Ultra authentication")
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

	fmt.Println("Waiting for Google AI Ultra authentication callback...")

	var cbRes callbackResult
	timeoutTimer := time.NewTimer(googleultra.SignInTimeout)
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
			manualInputCh, manualInputErrCh = misc.AsyncPrompt(opts.Prompt, "Paste the Google AI Ultra callback URL (or press Enter to keep waiting): ")
			continue
		case input := <-manualInputCh:
			manualInputCh = nil
			manualInputErrCh = nil
			if isGoogleAccessBlockedURL(input) {
				return nil, fmt.Errorf("google-ultra: %s", googleUltraAccessNote)
			}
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
			return nil, fmt.Errorf("google-ultra: authentication timed out")
		}
	}

	if cbRes.Error != "" {
		return nil, fmt.Errorf("google-ultra: authentication denied (%s)", cbRes.Error)
	}
	if cbRes.State != state {
		return nil, fmt.Errorf("google-ultra: invalid state")
	}
	if cbRes.Code == "" {
		return nil, fmt.Errorf("google-ultra: missing authorization code")
	}

	closeGoogleUltraCallbackServer(srv)

	tokenResp, dpopJWK, identity, errExchange := authSvc.ExchangeCode(ctx, cbRes.Code, pkceCodes.CodeVerifier, redirectURI, nonce)
	if errExchange != nil {
		if errors.Is(errExchange, googleultra.ErrScopeMissing) || errors.Is(errExchange, googleultra.ErrMissingRefreshToken) {
			googleultra.MarkReconsentRequired(cfg.AuthDir)
		}
		return nil, errExchange
	}
	googleultra.ClearReconsentRequired(cfg.AuthDir)

	return BuildGoogleUltraLoginAuth(tokenResp, dpopJWK, identity), nil
}

// BuildGoogleUltraLoginAuth builds a persistable Auth record from a verified Google AI Ultra login exchange.
func BuildGoogleUltraLoginAuth(tokenResp *googleultra.TokenResponse, dpopJWK *googleultra.DPoPJWK, identity *googleultra.Identity) *coreauth.Auth {
	if tokenResp == nil || dpopJWK == nil || identity == nil || strings.TrimSpace(tokenResp.AccessToken) == "" {
		return nil
	}

	now := time.Now()
	expiredAt := now.Add(time.Duration(tokenResp.ExpiresIn) * time.Second).Format(time.RFC3339)
	lastRefresh := now.Format(time.RFC3339)

	var refreshExpiresAt int64
	if tokenResp.RefreshTokenExpiresIn > 0 {
		refreshExpiresAt = now.Add(time.Duration(tokenResp.RefreshTokenExpiresIn) * time.Second).UnixMilli()
	}

	email := strings.TrimSpace(identity.Email)
	accountID := strings.TrimSpace(identity.Sub)
	fileName := googleultra.CredentialFileName(email, accountID)
	label := email
	if label == "" {
		label = accountID
	}
	if label == "" {
		label = constant.GoogleUltra
	}

	// Sign-in and refresh use separate server nonces; do not store the exchange nonce.
	dpopCfg := &googleultra.DPoPConfig{JWK: dpopJWK}

	storage := &googleultra.GoogleUltraTokenStorage{
		AccessToken:      tokenResp.AccessToken,
		RefreshToken:     tokenResp.RefreshToken,
		TokenType:        tokenResp.TokenType,
		ExpiresIn:        tokenResp.ExpiresIn,
		Timestamp:        now.UnixMilli(),
		Expired:          expiredAt,
		LastRefresh:      lastRefresh,
		RefreshExpiresAt: refreshExpiresAt,
		Email:            email,
		AccountID:        accountID,
		SubscriptionType: googleultra.SubscriptionType,
		Scope:            tokenResp.Scope,
		DPoP:             dpopCfg,
		Type:             constant.GoogleUltra,
	}

	metadata := map[string]any{
		"type":              constant.GoogleUltra,
		"access_token":      tokenResp.AccessToken,
		"refresh_token":     tokenResp.RefreshToken,
		"expires_in":        tokenResp.ExpiresIn,
		"timestamp":         now.UnixMilli(),
		"expired":           expiredAt,
		"last_refresh":      lastRefresh,
		"subscription_type": googleultra.SubscriptionType,
		"dpop":              googleultra.DPoPToMetadataMap(dpopCfg),
	}
	if tokenResp.TokenType != "" {
		metadata["token_type"] = tokenResp.TokenType
	}
	if refreshExpiresAt > 0 {
		metadata["refresh_expires_at"] = refreshExpiresAt
	}
	if email != "" {
		metadata["email"] = email
	}
	if accountID != "" {
		metadata["account_id"] = accountID
	}
	if tokenResp.Scope != "" {
		metadata["scope"] = tokenResp.Scope
	}

	attrs := map[string]string{
		"auth_kind": "oauth",
	}
	if email != "" {
		attrs["email"] = email
	}
	if accountID != "" {
		attrs["account_id"] = accountID
	}

	return &coreauth.Auth{
		ID:         fileName,
		Provider:   constant.GoogleUltra,
		FileName:   fileName,
		Label:      label,
		Storage:    storage,
		Metadata:   metadata,
		Attributes: attrs,
	}
}

func isGoogleAccessBlockedURL(raw string) bool {
	trimmed := strings.Trim(strings.TrimSpace(raw), "\"'`")
	if trimmed == "" {
		return false
	}
	parsed, errParse := url.Parse(trimmed)
	if errParse != nil || parsed == nil {
		return false
	}
	return strings.EqualFold(parsed.Hostname(), "accounts.google.com") &&
		strings.HasPrefix(parsed.Path, "/signin/oauth/error")
}

func closeGoogleUltraCallbackServer(srv *http.Server) {
	if srv == nil {
		return
	}
	if errClose := srv.Close(); errClose != nil && !errors.Is(errClose, http.ErrServerClosed) {
		log.Warnf("google-ultra callback server close error: %v", errClose)
	}
}

func startGoogleUltraCallbackServer(host string, port int, expectedState string) (*http.Server, int, <-chan callbackResult, error) {
	listener, errListen := listenOAuthCallback(host, port)
	if errListen != nil {
		return nil, 0, nil, errListen
	}
	actualPort := listener.Addr().(*net.TCPAddr).Port
	resultCh := make(chan callbackResult, 1)

	mux := http.NewServeMux()
	mux.HandleFunc(googleultra.CallbackPath, func(w http.ResponseWriter, r *http.Request) {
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
			log.Warnf("google-ultra callback server error: %v", errServe)
		}
	}()

	return srv, actualPort, resultCh, nil
}

// GoogleUltraRefreshToken resolves the device grant from metadata or login storage.
func GoogleUltraRefreshToken(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	if auth.Metadata != nil {
		if token, ok := auth.Metadata["refresh_token"].(string); ok && strings.TrimSpace(token) != "" {
			return strings.TrimSpace(token)
		}
	}
	if ts, ok := auth.Storage.(*googleultra.GoogleUltraTokenStorage); ok && ts != nil {
		return strings.TrimSpace(ts.RefreshToken)
	}
	return ""
}

// RefreshGoogleUltra rotates the device-bound grant, preserving the key and
// adopting the new server nonce. An empty tokenURL uses the provider default.
func RefreshGoogleUltra(ctx context.Context, cfg *config.Config, auth *coreauth.Auth, httpClient *http.Client, tokenURL string) (*coreauth.Auth, error) {
	if auth == nil {
		return nil, errors.New("google-ultra: missing credential")
	}
	refreshToken := GoogleUltraRefreshToken(auth)
	dpopCfg := googleultra.ExtractDPoPConfig(auth.Metadata)
	if dpopCfg == nil {
		if ts, ok := auth.Storage.(*googleultra.GoogleUltraTokenStorage); ok && ts != nil && ts.DPoP != nil {
			dpopCfg = ts.DPoP
		}
	}

	authSvc := googleultra.NewGoogleUltraAuth(cfg, httpClient)
	if strings.TrimSpace(tokenURL) != "" {
		authSvc.SetTokenURL(tokenURL)
	}
	tokenResp, errRefresh := authSvc.RefreshTokens(ctx, refreshToken, dpopCfg)
	if errRefresh != nil {
		return nil, errRefresh
	}

	updated := auth.Clone()
	if updated.Metadata == nil {
		updated.Metadata = make(map[string]any)
	}
	now := time.Now()
	expiredAt := now.Add(time.Duration(tokenResp.ExpiresIn) * time.Second)
	nextRefreshToken := refreshToken
	if tokenResp.RefreshToken != "" {
		nextRefreshToken = tokenResp.RefreshToken
	}

	updated.Metadata["type"] = constant.GoogleUltra
	updated.Metadata["access_token"] = tokenResp.AccessToken
	updated.Metadata["refresh_token"] = nextRefreshToken
	updated.Metadata["expires_in"] = tokenResp.ExpiresIn
	updated.Metadata["timestamp"] = now.UnixMilli()
	updated.Metadata["expired"] = expiredAt.Format(time.RFC3339)
	updated.Metadata["last_refresh"] = now.Format(time.RFC3339)
	if tokenResp.TokenType != "" {
		updated.Metadata["token_type"] = tokenResp.TokenType
	}
	if tokenResp.Scope != "" {
		updated.Metadata["scope"] = tokenResp.Scope
	}
	var refreshExpiresAt int64
	if tokenResp.RefreshTokenExpiresIn > 0 {
		refreshExpiresAt = now.Add(time.Duration(tokenResp.RefreshTokenExpiresIn) * time.Second).UnixMilli()
		updated.Metadata["refresh_expires_at"] = refreshExpiresAt
	}
	nextDPoP := &googleultra.DPoPConfig{
		JWK:   dpopCfg.JWK,
		Nonce: strings.TrimSpace(tokenResp.DPoPNonce),
	}
	updated.Metadata["dpop"] = googleultra.DPoPToMetadataMap(nextDPoP)

	if prevStorage, ok := updated.Storage.(*googleultra.GoogleUltraTokenStorage); ok && prevStorage != nil {
		// Clone into a fresh storage instance so auth.Clone() never mutates the caller's snapshot.
		nextStorage := *prevStorage
		nextStorage.AccessToken = tokenResp.AccessToken
		nextStorage.RefreshToken = nextRefreshToken
		nextStorage.ExpiresIn = tokenResp.ExpiresIn
		nextStorage.Timestamp = now.UnixMilli()
		nextStorage.Expired = expiredAt.Format(time.RFC3339)
		nextStorage.LastRefresh = now.Format(time.RFC3339)
		if tokenResp.TokenType != "" {
			nextStorage.TokenType = tokenResp.TokenType
		}
		if tokenResp.Scope != "" {
			nextStorage.Scope = tokenResp.Scope
		}
		if refreshExpiresAt > 0 {
			nextStorage.RefreshExpiresAt = refreshExpiresAt
		}
		nextStorage.DPoP = &googleultra.DPoPConfig{
			JWK: &googleultra.DPoPJWK{
				Kty: nextDPoP.JWK.Kty,
				Crv: nextDPoP.JWK.Crv,
				X:   nextDPoP.JWK.X,
				Y:   nextDPoP.JWK.Y,
				D:   nextDPoP.JWK.D,
			},
			Nonce: nextDPoP.Nonce,
		}
		nextStorage.SetMetadata(updated.Metadata)
		updated.Storage = &nextStorage
	}

	updated.LastRefreshedAt = now
	updated.UpdatedAt = now
	return updated, nil
}
