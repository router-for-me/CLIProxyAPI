package management

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	googleaiplan "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/googleaiplan"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

// googleAIPlanOAuthService abstracts the plan OAuth calls for tests.
type googleAIPlanOAuthService interface {
	BuildAuthorizationURL(clientID, authorizeEndpoint, redirectURI, codeChallenge, state string) string
	ExchangeCode(ctx context.Context, httpClient *http.Client, req googleaiplan.ExchangeRequest) (*googleaiplan.RefreshResult, error)
	GeneratePKCECodes() (*googleaiplan.PKCECodes, error)
	GenerateDPoPKey() (*googleaiplan.DPoPKey, error)
	CreateAuthRecord(req googleaiplan.RecordRequest) (*coreauth.Auth, error)
}

type googleAIPlanAuthService struct{}

func (googleAIPlanAuthService) BuildAuthorizationURL(clientID, authorizeEndpoint, redirectURI, codeChallenge, state string) string {
	return googleaiplan.BuildAuthorizationURL(clientID, authorizeEndpoint, redirectURI, codeChallenge, state)
}

func (googleAIPlanAuthService) ExchangeCode(ctx context.Context, httpClient *http.Client, req googleaiplan.ExchangeRequest) (*googleaiplan.RefreshResult, error) {
	return googleaiplan.ExchangeCode(ctx, httpClient, req)
}

func (googleAIPlanAuthService) GeneratePKCECodes() (*googleaiplan.PKCECodes, error) {
	return googleaiplan.GeneratePKCECodes()
}

func (googleAIPlanAuthService) GenerateDPoPKey() (*googleaiplan.DPoPKey, error) {
	return googleaiplan.GenerateDPoPKey()
}

func (googleAIPlanAuthService) CreateAuthRecord(req googleaiplan.RecordRequest) (*coreauth.Auth, error) {
	return googleaiplan.CreateAuthRecord(req)
}

var newGoogleAIPlanOAuthService = func() googleAIPlanOAuthService {
	return googleAIPlanAuthService{}
}

// RequestGoogleAIPlanToken starts the WebUI sign-in flow for the Google AI
// plan per-user-quota provider.
func (h *Handler) RequestGoogleAIPlanToken(c *gin.Context) {
	cfg := h.oauthConfigWithProxy(oauthSessionProxyURLFromContext(c))
	if cfg == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "configuration is unavailable"})
		return
	}
	clientID := strings.TrimSpace(cfg.GoogleAIPlan.ClientID)
	if clientID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "google-ai-plan client-id is not configured; set google-ai-plan.client-id in the config file"})
		return
	}

	sessionProxyURL := oauthSessionProxyURLFromContext(c)
	redirectURI, errRedirect := h.googleAIPlanCallbackURL()
	if errRedirect != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "callback server unavailable"})
		return
	}
	authSvc := newGoogleAIPlanOAuthService()
	pkceCodes, errPKCE := authSvc.GeneratePKCECodes()
	if errPKCE != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate PKCE codes"})
		return
	}
	state, errState := misc.GenerateRandomState()
	if errState != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate state parameter"})
		return
	}
	dpopKey, errKey := authSvc.GenerateDPoPKey()
	if errKey != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate DPoP key"})
		return
	}

	authURL := authSvc.BuildAuthorizationURL(clientID, strings.TrimSpace(cfg.GoogleAIPlan.AuthorizeEndpoint), redirectURI, pkceCodes.CodeChallenge, state)
	RegisterOAuthSessionWithProxy(state, "google-ai-plan", sessionProxyURL)
	respPayload := gin.H{"status": "ok", "url": authURL, "state": state}
	bindOAuthSessionTarget(c, state, respPayload)
	// Do not inherit the HTTP request cancellation: login continues after returning the URL.
	ctx := PopulateAuthContext(context.Background(), c)
	authDir := ""
	if cfg != nil {
		authDir = cfg.AuthDir
	}
	go h.completeGoogleAIPlanOAuth(ctx, authDir, cfg, state, redirectURI, pkceCodes.CodeVerifier, dpopKey, authSvc)
	c.JSON(http.StatusOK, respPayload)
}

// googleAIPlanCallbackURL builds the loopback callback URL the plan flow
// registers with Google. It routes through the server's own /callback handler,
// mirroring the Devin WebUI flow.
func (h *Handler) googleAIPlanCallbackURL() (string, error) {
	cfg := h.configSnapshot()
	if h == nil || cfg == nil || cfg.Port <= 0 {
		return "", fmt.Errorf("server port is not configured")
	}
	return fmt.Sprintf("http://127.0.0.1:%d/google-ai-plan/callback", cfg.Port), nil
}

func (h *Handler) completeGoogleAIPlanOAuth(ctx context.Context, authDir string, cfg *config.Config, state, redirectURI, codeVerifier string, dpopKey *googleaiplan.DPoPKey, authSvc googleAIPlanOAuthService) {
	sessionProxyURL := GetOAuthSessionProxyURL(state)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	go watchOAuthSessionCancel(ctx, cancel, state, "google-ai-plan")

	waitFile := filepath.Join(authDir, fmt.Sprintf(".oauth-google-ai-plan-%s.oauth", state))
	defer func() {
		if errRemove := os.Remove(waitFile); errRemove != nil && !errors.Is(errRemove, os.ErrNotExist) {
			log.Warn("failed to remove Google AI plan OAuth callback file")
		}
	}()
	result, errWait := waitGoogleAIPlanOAuthCallback(ctx, waitFile, state)
	if errWait != nil {
		if IsOAuthSessionPending(state, "google-ai-plan") {
			SetOAuthSessionError(state, errWait.Error())
		}
		return
	}
	if !IsOAuthSessionPending(state, "google-ai-plan") {
		return
	}
	if result.State != state {
		SetOAuthSessionError(state, "State code error")
		return
	}
	if result.Error != "" {
		SetOAuthSessionError(state, "Google AI plan authorization denied")
		return
	}
	if strings.TrimSpace(result.Code) == "" {
		SetOAuthSessionError(state, "Missing authorization code")
		return
	}

	httpClient := util.SetProxy(&cfg.SDKConfig, &http.Client{Timeout: 30 * time.Second})
	token, errExchange := authSvc.ExchangeCode(ctx, httpClient, googleaiplan.ExchangeRequest{
		Code:          result.Code,
		CodeVerifier:  codeVerifier,
		RedirectURI:   redirectURI,
		ClientID:      strings.TrimSpace(cfg.GoogleAIPlan.ClientID),
		ClientSecret:  strings.TrimSpace(cfg.GoogleAIPlan.ClientSecret),
		DPoPKey:       dpopKey,
		TokenEndpoint: strings.TrimSpace(cfg.GoogleAIPlan.TokenEndpoint),
	})
	if errExchange != nil {
		// Upstream errors can contain tokens or authorization codes; never expose them.
		if IsOAuthSessionPending(state, "google-ai-plan") {
			SetOAuthSessionError(state, "Failed to exchange authorization code for tokens")
		}
		return
	}
	if !IsOAuthSessionPending(state, "google-ai-plan") {
		return
	}
	record, errRecord := authSvc.CreateAuthRecord(googleaiplan.RecordRequest{
		Token:         token,
		DPoPKey:       dpopKey,
		IDToken:       token.IDToken,
		ClientID:      strings.TrimSpace(cfg.GoogleAIPlan.ClientID),
		ClientSecret:  strings.TrimSpace(cfg.GoogleAIPlan.ClientSecret),
		TokenEndpoint: strings.TrimSpace(cfg.GoogleAIPlan.TokenEndpoint),
		BaseURL:       strings.TrimSpace(cfg.GoogleAIPlan.BaseURL),
	})
	if errRecord != nil {
		if IsOAuthSessionPending(state, "google-ai-plan") {
			SetOAuthSessionError(state, "Failed to create Google AI plan authentication record")
		}
		return
	}
	if _, okSaved := h.commitAndCompleteBuiltinOAuthSession(ctx, state, "google-ai-plan", sessionProxyURL, record, "Failed to save authentication tokens", false); !okSaved {
		return
	}
	log.Info("Google AI plan authentication successful")
}

func waitGoogleAIPlanOAuthCallback(ctx context.Context, path, state string) (*oauthCallbackFilePayload, error) {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		if !IsOAuthSessionPending(state, "google-ai-plan") {
			return nil, errOAuthSessionNotPending
		}
		if ctx.Err() != nil {
			return nil, errors.New("Timeout waiting for OAuth callback")
		}
		data, errRead := os.ReadFile(path)
		if errRead == nil {
			var result oauthCallbackFilePayload
			if errDecode := json.Unmarshal(data, &result); errDecode != nil {
				return nil, errors.New("Invalid OAuth callback")
			}
			return &result, nil
		}
		if !errors.Is(errRead, os.ErrNotExist) {
			return nil, errors.New("Failed to read OAuth callback")
		}
		select {
		case <-ctx.Done():
			return nil, errors.New("Timeout waiting for OAuth callback")
		case <-ticker.C:
		}
	}
}
