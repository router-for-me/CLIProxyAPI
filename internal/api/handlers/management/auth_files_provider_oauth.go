package management

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/googleultra"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/kimi"
	metaauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/meta"
	xaiauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/xai"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	log "github.com/sirupsen/logrus"
)

type codexOAuthService interface {
	GenerateAuthURL(state string, pkceCodes *codex.PKCECodes) (string, error)
	ExchangeCodeForTokens(ctx context.Context, code string, pkceCodes *codex.PKCECodes) (*codex.CodexAuthBundle, error)
	CreateTokenStorage(bundle *codex.CodexAuthBundle) *codex.CodexTokenStorage
}

type antigravityOAuthService interface {
	BuildAuthURL(state, redirectURI string) string
	ExchangeCodeForTokens(ctx context.Context, code, redirectURI string) (*antigravity.TokenResponse, error)
	FetchUserInfo(ctx context.Context, accessToken string) (string, error)
	FetchProjectID(ctx context.Context, accessToken string) (string, error)
}

type antigravityLoginOAuthService interface {
	FetchLoginIdentity(context.Context, string) (email, subject string, err error)
	FetchLoginProject(context.Context, string) (antigravity.LoginProject, error)
}

type antigravityEnterpriseLoginOAuthService interface {
	FetchEnterpriseLoginProject(ctx context.Context, refreshToken, oauthClient, projectID string) (antigravity.LoginProject, error)
}

type antigravityPKCEOAuthService interface {
	BuildAuthURLWithPKCE(state, redirectURI, codeChallenge string) string
	ExchangeCodeForTokensWithPKCE(ctx context.Context, code, redirectURI, codeVerifier string) (*antigravity.TokenResponse, error)
}

type antigravityUnifiedPKCEOAuthService interface {
	BuildUnifiedAuthURLWithPKCE(state, redirectURI, codeChallenge string) string
	ExchangeUnifiedCodeForTokensWithPKCE(ctx context.Context, code, redirectURI, codeVerifier string) (*antigravity.TokenResponse, error)
}

type claudeOAuthService interface {
	GenerateAuthURL(state string, pkceCodes *claude.PKCECodes) (string, string, error)
	ExchangeCodeForTokens(ctx context.Context, code, state string, pkceCodes *claude.PKCECodes) (*claude.ClaudeAuthBundle, error)
	CreateTokenStorage(bundle *claude.ClaudeAuthBundle) *claude.ClaudeTokenStorage
}

type kimiOAuthService interface {
	StartDeviceFlow(ctx context.Context) (*kimi.DeviceCodeResponse, error)
	WaitForAuthorization(ctx context.Context, deviceCode *kimi.DeviceCodeResponse) (*kimi.KimiAuthBundle, error)
	CreateTokenStorage(bundle *kimi.KimiAuthBundle) *kimi.KimiTokenStorage
}

type xaiOAuthService interface {
	StartDeviceFlow(ctx context.Context) (*xaiauth.DeviceCodeResponse, error)
	WaitForAuthorization(ctx context.Context, dc *xaiauth.DeviceCodeResponse) (*xaiauth.AuthBundle, error)
	CreateTokenStorage(bundle *xaiauth.AuthBundle) *xaiauth.TokenStorage
}

type metaOAuthService interface {
	StartDeviceFlow(ctx context.Context) (*metaauth.DeviceCodeResponse, error)
	WaitForAuthorization(ctx context.Context, dc *metaauth.DeviceCodeResponse) (*metaauth.MetaAuthBundle, error)
	CreateTokenStorage(bundle *metaauth.MetaAuthBundle) *metaauth.MetaTokenStorage
}

var (
	newClaudeOAuthService = func(cfg *config.Config, proxyURL string) claudeOAuthService {
		return claude.NewClaudeAuthWithProxyURL(cfg, proxyURL)
	}
	newKimiOAuthService = func(cfg *config.Config, domain string) kimiOAuthService {
		return kimi.NewKimiAuthWithDomain(cfg, domain)
	}
	newXAIOAuthService = func(cfg *config.Config, proxyURL string) xaiOAuthService {
		return xaiauth.NewXAIAuthWithProxyURL(cfg, proxyURL)
	}
	newMetaOAuthService = func(cfg *config.Config, proxyURL string) metaOAuthService {
		return metaauth.NewMetaAuthWithProxyURL(cfg, proxyURL)
	}
)

func bindOAuthSessionTarget(c *gin.Context, state string, respPayload gin.H) (oauthRecoveryTarget, bool) {
	sessionTarget, hasSessionTarget := oauthSessionTargetFromContext(c)
	if !hasSessionTarget {
		return oauthRecoveryTarget{}, false
	}
	SetOAuthSessionTarget(state, sessionTarget)
	if respPayload != nil {
		respPayload["target_auth_id"] = sessionTarget.AuthID
	}
	return sessionTarget, true
}

func (h *Handler) RequestAnthropicToken(c *gin.Context) {
	h.requestAnthropicToken(c, false)
}

func (h *Handler) requestAnthropicToken(c *gin.Context, alwaysTrackOutcome bool) {
	ctx := context.Background()
	ctx = PopulateAuthContext(ctx, c)

	fmt.Println("Initializing Claude authentication...")

	// Generate PKCE codes
	pkceCodes, err := claude.GeneratePKCECodes()
	if err != nil {
		log.Errorf("Failed to generate PKCE codes: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate PKCE codes"})
		return
	}

	// Generate random state parameter
	state, err := claude.GenerateState()
	if err != nil {
		log.Errorf("Failed to generate state parameter: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate state parameter"})
		return
	}

	sessionProxyURL := oauthSessionProxyURLFromContext(c)
	cfg := h.oauthConfigWithProxy(sessionProxyURL)
	// Initialize Claude auth service
	anthropicAuth := newClaudeOAuthService(cfg, sessionProxyURL)

	// Generate authorization URL (then override redirect_uri to reuse server port)
	authURL, state, err := anthropicAuth.GenerateAuthURL(state, pkceCodes)
	if err != nil {
		log.Errorf("Failed to generate authorization URL: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate authorization url"})
		return
	}

	RegisterOAuthSessionWithProxy(state, "anthropic", sessionProxyURL)
	respPayload := gin.H{"status": "ok", "url": authURL, "state": state}
	bindOAuthSessionTarget(c, state, respPayload)

	isWebUI := isWebUIRequest(c)
	var forwarder *callbackForwarder
	if isWebUI {
		targetURL, errTarget := h.managementCallbackURL("/anthropic/callback")
		if errTarget != nil {
			log.WithError(errTarget).Error("failed to compute anthropic callback target")
			c.JSON(http.StatusInternalServerError, gin.H{"error": "callback server unavailable"})
			return
		}
		var errStart error
		if forwarder, errStart = startCallbackForwarder(anthropicCallbackPort, "anthropic", targetURL); errStart != nil {
			log.WithError(errStart).Error("failed to start anthropic callback forwarder")
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to start callback server"})
			return
		}
	}

	go func() {
		if isWebUI {
			defer stopCallbackForwarderInstance(anthropicCallbackPort, forwarder)
		}

		// Helper: wait for callback file
		waitFile := filepath.Join(cfg.AuthDir, fmt.Sprintf(".oauth-anthropic-%s.oauth", state))
		waitForFile := func(path string, timeout time.Duration) (map[string]string, error) {
			deadline := time.Now().Add(timeout)
			for {
				if !IsOAuthSessionPending(state, "anthropic") {
					return nil, errOAuthSessionNotPending
				}
				if time.Now().After(deadline) {
					SetOAuthSessionError(state, "Timeout waiting for OAuth callback")
					return nil, fmt.Errorf("timeout waiting for OAuth callback")
				}
				data, errRead := os.ReadFile(path)
				if errRead == nil {
					var m map[string]string
					_ = json.Unmarshal(data, &m)
					_ = os.Remove(path)
					return m, nil
				}
				time.Sleep(500 * time.Millisecond)
			}
		}

		fmt.Println("Waiting for authentication callback...")
		// Wait up to 5 minutes
		resultMap, errWait := waitForFile(waitFile, 5*time.Minute)
		if errWait != nil {
			if errors.Is(errWait, errOAuthSessionNotPending) {
				return
			}
			authErr := claude.NewAuthenticationError(claude.ErrCallbackTimeout, errWait)
			log.Error(claude.GetUserFriendlyMessage(authErr))
			return
		}
		if errStr := resultMap["error"]; errStr != "" {
			oauthErr := claude.NewOAuthError(errStr, "", http.StatusBadRequest)
			log.Error(claude.GetUserFriendlyMessage(oauthErr))
			SetOAuthSessionError(state, "Bad request")
			return
		}
		if resultMap["state"] != state {
			authErr := claude.NewAuthenticationError(claude.ErrInvalidState, fmt.Errorf("expected %s, got %s", state, resultMap["state"]))
			log.Error(claude.GetUserFriendlyMessage(authErr))
			SetOAuthSessionError(state, "State code error")
			return
		}

		// Parse code (Claude may append state after '#')
		rawCode := resultMap["code"]
		code := strings.Split(rawCode, "#")[0]

		// Exchange code for tokens using internal auth service
		bundle, errExchange := anthropicAuth.ExchangeCodeForTokens(ctx, code, state, pkceCodes)
		if errExchange != nil {
			authErr := claude.NewAuthenticationError(claude.ErrCodeExchangeFailed, errExchange)
			log.Errorf("Failed to exchange authorization code for tokens: %s", redactSessionProxyInString(authErr.Error(), sessionProxyURL))
			SetOAuthSessionError(state, "Failed to exchange authorization code for tokens")
			return
		}

		// Create token storage
		tokenStorage := anthropicAuth.CreateTokenStorage(bundle)
		metadata := map[string]any{"email": tokenStorage.Email}
		if tokenStorage.AccountUUID != "" {
			metadata["account_uuid"] = tokenStorage.AccountUUID
		}
		if tokenStorage.OrganizationUUID != "" {
			metadata["organization_uuid"] = tokenStorage.OrganizationUUID
		}
		if tokenStorage.OrganizationName != "" {
			metadata["organization_name"] = tokenStorage.OrganizationName
		}
		if tokenStorage.OrganizationType != "" {
			metadata["organization_type"] = tokenStorage.OrganizationType
		}
		if tokenStorage.RateLimitTier != "" {
			metadata["rate_limit_tier"] = tokenStorage.RateLimitTier
		}
		if len(tokenStorage.DeviceIDs) > 0 {
			metadata[claude.ClaudeDeviceIDsMetadataKey] = append([]string(nil), tokenStorage.DeviceIDs...)
		}
		fileName := claude.CredentialFileName(tokenStorage.Email, tokenStorage.OrganizationUUID, tokenStorage.AccountUUID)
		record := &coreauth.Auth{
			ID:       fileName,
			Provider: "claude",
			FileName: fileName,
			Storage:  tokenStorage,
			Metadata: metadata,
		}
		savedPath, okSaved := h.commitAndCompleteBuiltinOAuthSession(ctx, state, "anthropic", sessionProxyURL, record, "Failed to save authentication tokens", alwaysTrackOutcome)
		if !okSaved {
			return
		}

		fmt.Printf("Authentication successful! Token saved to %s\n", savedPath)
		if bundle.APIKey != "" {
			fmt.Println("API key obtained and saved")
		}
		fmt.Println("You can now use Claude services through this CLI")
	}()

	c.JSON(200, respPayload)
}

func (h *Handler) RequestCodexToken(c *gin.Context) {
	ctx := context.Background()
	ctx = PopulateAuthContext(ctx, c)

	fmt.Println("Initializing Codex authentication...")

	// Generate PKCE codes
	pkceCodes, err := codex.GeneratePKCECodes()
	if err != nil {
		log.Errorf("Failed to generate PKCE codes: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate PKCE codes"})
		return
	}

	// Generate random state parameter
	state, err := misc.GenerateRandomState()
	if err != nil {
		log.Errorf("Failed to generate state parameter: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate state parameter"})
		return
	}

	sessionProxyURL := oauthSessionProxyURLFromContext(c)
	cfg := h.oauthConfigWithProxy(sessionProxyURL)
	// Initialize Codex auth service
	openaiAuth := newCodexOAuthService(cfg)

	// Generate authorization URL
	authURL, err := openaiAuth.GenerateAuthURL(state, pkceCodes)
	if err != nil {
		log.Errorf("Failed to generate authorization URL: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate authorization url"})
		return
	}

	RegisterOAuthSessionWithProxy(state, "codex", sessionProxyURL)
	sessionTarget, hasSessionTarget := oauthSessionTargetFromContext(c)
	if hasSessionTarget {
		SetOAuthSessionTarget(state, sessionTarget)
	}

	isWebUI := isWebUIRequest(c)
	callbackPort := codexCallbackPort
	var forwarder *callbackForwarder
	if isWebUI {
		targetURL, errTarget := h.managementCallbackURL("/codex/callback")
		if errTarget != nil {
			log.WithError(errTarget).Error("failed to compute codex callback target")
			c.JSON(http.StatusInternalServerError, gin.H{"error": "callback server unavailable"})
			return
		}
		siwcTargetURL, errSIWCTarget := h.managementCallbackURL("/v8/management/oauth/callback")
		if errSIWCTarget != nil {
			log.WithError(errSIWCTarget).Error("failed to compute SIWC callback target")
			c.JSON(http.StatusInternalServerError, gin.H{"error": "callback server unavailable"})
			return
		}
		var errStart error
		if forwarder, errStart = startCallbackForwarderWithTargetResolver(callbackPort, "codex", func(r *http.Request) string {
			return h.resolveCodexCallbackForwardTarget(r, targetURL, siwcTargetURL)
		}); errStart != nil {
			log.WithError(errStart).Error("failed to start codex callback forwarder")
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to start callback server"})
			return
		}
	}

	go func() {
		if isWebUI {
			defer stopCallbackForwarderInstance(callbackPort, forwarder)
		}

		// Wait for callback file
		waitFile := filepath.Join(cfg.AuthDir, fmt.Sprintf(".oauth-codex-%s.oauth", state))
		deadline := time.Now().Add(5 * time.Minute)
		var code string
		for {
			if !IsOAuthSessionPending(state, "codex") {
				return
			}
			if time.Now().After(deadline) {
				authErr := codex.NewAuthenticationError(codex.ErrCallbackTimeout, fmt.Errorf("timeout waiting for OAuth callback"))
				log.Error(codex.GetUserFriendlyMessage(authErr))
				SetOAuthSessionError(state, "Timeout waiting for OAuth callback")
				return
			}
			if data, errR := os.ReadFile(waitFile); errR == nil {
				var m map[string]string
				_ = json.Unmarshal(data, &m)
				_ = os.Remove(waitFile)
				if errStr := m["error"]; errStr != "" {
					oauthErr := codex.NewOAuthError(errStr, "", http.StatusBadRequest)
					log.Error(codex.GetUserFriendlyMessage(oauthErr))
					SetOAuthSessionError(state, "Bad Request")
					return
				}
				if m["state"] != state {
					authErr := codex.NewAuthenticationError(codex.ErrInvalidState, fmt.Errorf("expected %s, got %s", state, m["state"]))
					SetOAuthSessionError(state, "State code error")
					log.Error(codex.GetUserFriendlyMessage(authErr))
					return
				}
				code = m["code"]
				break
			}
			time.Sleep(500 * time.Millisecond)
		}

		log.Debug("Authorization code received, exchanging for tokens...")
		// Exchange code for tokens using internal auth service
		bundle, errExchange := openaiAuth.ExchangeCodeForTokens(ctx, code, pkceCodes)
		if errExchange != nil {
			authErr := codex.NewAuthenticationError(codex.ErrCodeExchangeFailed, errExchange)
			SetOAuthSessionError(state, redactSessionProxyInString(oauthSessionErrorWithCause("Failed to exchange authorization code for tokens", errExchange), sessionProxyURL))
			log.Errorf("Failed to exchange authorization code for tokens: %s", redactSessionProxyInString(authErr.Error(), sessionProxyURL))
			return
		}

		// Extract additional info for filename generation
		claims, _ := codex.ParseJWTToken(bundle.TokenData.IDToken)
		planType := ""
		if bundle != nil && strings.TrimSpace(bundle.TokenData.PlanType) != "" {
			planType = strings.TrimSpace(bundle.TokenData.PlanType)
		}
		hashAccountID := ""
		if claims != nil {
			if pt := strings.TrimSpace(claims.CodexAuthInfo.ChatgptPlanType); pt != "" {
				planType = pt
			}
			if accountID := claims.GetAccountID(); accountID != "" {
				digest := sha256.Sum256([]byte(accountID))
				hashAccountID = hex.EncodeToString(digest[:])[:8]
			}
		}
		if planType == "" {
			planType = codex.DefaultPlanType
		}

		// Create token storage and persist
		tokenStorage := openaiAuth.CreateTokenStorage(bundle)
		tokenStorage.PlanType = planType
		fileName := codex.CredentialFileName(tokenStorage.Email, planType, hashAccountID, true)
		record := &coreauth.Auth{
			ID:       fileName,
			Provider: "codex",
			FileName: fileName,
			Storage:  tokenStorage,
			Metadata: map[string]any{
				"email":      tokenStorage.Email,
				"account_id": tokenStorage.AccountID,
				"plan_type":  planType,
			},
			Attributes: map[string]string{
				"plan_type": planType,
			},
		}
		savedPath, okSaved := h.commitAndCompleteBuiltinOAuthSession(ctx, state, "codex", sessionProxyURL, record, "Failed to save authentication tokens", true)
		if !okSaved {
			return
		}
		fmt.Printf("Authentication successful! Token saved to %s\n", savedPath)
		if bundle.APIKey != "" {
			fmt.Println("API key obtained and saved")
		}
		fmt.Println("You can now use Codex services through this CLI")
	}()

	respPayload := gin.H{"status": "ok", "url": authURL, "state": state}
	if hasSessionTarget {
		respPayload["target_auth_id"] = sessionTarget.AuthID
	}
	c.JSON(200, respPayload)
}

func isIdentitylessOAuthProvider(provider string) bool {
	trimmed := strings.ToLower(strings.TrimSpace(provider))
	return trimmed == "kimi" || trimmed == "kimi-ai"
}

func matchesOAuthRecoveryTarget(target oauthRecoveryTarget, email, accountID, candidateFileName string) bool {
	return matchesOAuthRecoveryTargetWithOrg(target, email, accountID, "", candidateFileName)
}

func matchesOAuthRecoveryTargetWithOrg(target oauthRecoveryTarget, email, accountID, organizationID, candidateFileName string) bool {
	targetAccountID := strings.TrimSpace(target.AccountID)
	targetEmail := strings.TrimSpace(target.Email)
	targetOrgID := strings.TrimSpace(target.OrganizationID)
	gotAccountID := strings.TrimSpace(accountID)
	gotEmail := strings.TrimSpace(email)
	gotOrgID := strings.TrimSpace(organizationID)

	if targetOrgID != "" {
		if gotOrgID == "" || !strings.EqualFold(gotOrgID, targetOrgID) {
			return false
		}
	}

	if strings.EqualFold(strings.TrimSpace(target.Provider), "xai") && (targetEmail != "" || targetAccountID != "") {
		emailMatches := targetEmail != "" && gotEmail != "" && strings.EqualFold(targetEmail, gotEmail)
		emailConflicts := targetEmail != "" && gotEmail != "" && !strings.EqualFold(targetEmail, gotEmail)
		subjectMatches := targetAccountID != "" && gotAccountID != "" && targetAccountID == gotAccountID
		subjectConflicts := targetAccountID != "" && gotAccountID != "" && targetAccountID != gotAccountID
		return (emailMatches || subjectMatches) && !emailConflicts && !subjectConflicts
	}

	if targetAccountID != "" {
		if gotAccountID == "" || !strings.EqualFold(gotAccountID, targetAccountID) {
			return false
		}
	}
	if targetEmail != "" {
		if gotEmail == "" || !strings.EqualFold(gotEmail, targetEmail) {
			return false
		}
	}
	if targetAccountID == "" && targetEmail == "" {
		if gotAccountID == "" && gotEmail == "" {
			return isIdentitylessOAuthProvider(target.Provider)
		}
		if target.FileName != "" && candidateFileName != target.FileName && candidateFileName != target.AuthID {
			return false
		}
	}
	return true
}

func applyOAuthRecoveryTargetToRecord(target oauthRecoveryTarget, record *coreauth.Auth) bool {
	if record == nil || strings.TrimSpace(target.AuthID) == "" {
		return false
	}
	gotEmail, gotAccountID := authIdentityEmailAndAccountID(record)
	gotOrgID := authIdentityOrganizationID(record)
	candidateFileName := coreauth.EnsureAuthJSONFileName(firstNonEmpty(strings.TrimSpace(record.FileName), strings.TrimSpace(record.ID)))

	if !matchesOAuthRecoveryTargetWithOrg(target, gotEmail, gotAccountID, gotOrgID, candidateFileName) {
		return false
	}

	if strings.EqualFold(strings.TrimSpace(record.Provider), "xai") {
		if gotEmail == "" && strings.TrimSpace(target.Email) != "" {
			preservedEmail := strings.TrimSpace(target.Email)
			if record.Metadata == nil {
				record.Metadata = make(map[string]any)
			}
			record.Metadata["email"] = preservedEmail
			if storage, ok := record.Storage.(*xaiauth.TokenStorage); ok && storage != nil {
				storage.Email = preservedEmail
			}
			if record.Label == "" || record.Label == "xAI" {
				record.Label = preservedEmail
			}
		}
		if gotAccountID == "" && strings.TrimSpace(target.AccountID) != "" {
			preservedSub := strings.TrimSpace(target.AccountID)
			if record.Metadata == nil {
				record.Metadata = make(map[string]any)
			}
			record.Metadata["sub"] = preservedSub
			if storage, ok := record.Storage.(*xaiauth.TokenStorage); ok && storage != nil {
				storage.Subject = preservedSub
			}
		}
	}

	record.ID = target.AuthID
	targetFileName := strings.TrimSpace(target.FileName)
	if targetFileName == "" {
		targetFileName = target.AuthID
	}
	targetPath := strings.TrimSpace(target.Path)
	if targetPath == "" && strings.ContainsAny(target.AuthID, "/\\") {
		targetFileName = target.AuthID
	}
	record.FileName = targetFileName
	if record.Attributes == nil {
		record.Attributes = make(map[string]string)
	}
	if targetPath != "" {
		record.Attributes[coreauth.AttributePath] = targetPath
		record.Attributes[coreauth.AttributeSource] = targetPath
	} else {
		delete(record.Attributes, coreauth.AttributePath)
		record.Attributes[coreauth.AttributeSource] = targetFileName
	}
	return true
}

func (h *Handler) commitAndCompleteBuiltinOAuthSession(ctx context.Context, state, sessionProvider, sessionProxyURL string, record *coreauth.Auth, failSaveMessage string, alwaysTrackOutcome bool) (string, bool) {
	if record == nil {
		SetOAuthSessionError(state, failSaveMessage)
		return "", false
	}
	target, hasTarget := GetOAuthSessionTarget(state)
	isTargeted := hasTarget && strings.TrimSpace(target.AuthID) != ""
	if isTargeted {
		if strings.TrimSpace(target.Provider) != "" && strings.TrimSpace(record.Provider) != "" &&
			!h.oauthTargetProviderMatches(target.Provider, record.Provider) {
			SetOAuthSessionError(state, "Authenticated account does not match target credential")
			log.Warnf("%s OAuth recovery rejected for %s: provider %s does not match target provider %s", record.Provider, target.AuthID, record.Provider, target.Provider)
			return "", false
		}
		if !applyOAuthRecoveryTargetToRecord(target, record) {
			SetOAuthSessionError(state, "Authenticated account does not match target credential")
			log.Warnf("%s OAuth recovery rejected for %s: authenticated account does not match target credential", record.Provider, target.AuthID)
			return "", false
		}
		ctx = withTargetedOAuthSave(ctx)
	}

	var hadPrevAuth bool
	var prevVersion uint64
	var prevEpoch uint64
	if h != nil && h.authManager != nil {
		if existing, okExisting := h.authManager.GetByID(record.ID); okExisting && existing != nil {
			hadPrevAuth = true
			prevVersion = existing.CredentialVersion
			prevEpoch = existing.RegistrationEpoch
		}
	}

	applySessionProxyToAuthRecord(record, sessionProxyURL)
	if errGuard := claimOAuthSessionCommit(state, sessionProvider); errGuard != nil {
		return "", false
	}
	savedPath, errSave := h.saveTokenRecord(ctx, record)
	if !alwaysTrackOutcome && !isTargeted {
		if errSave != nil {
			log.Errorf("%s: %v", failSaveMessage, errSave)
			FailOAuthSessionCommit(state, oauthSaveFailureSessionError(failSaveMessage, errSave))
			return "", false
		}
		CompleteOAuthSession(state)
		return savedPath, true
	}

	if errSave != nil && strings.TrimSpace(savedPath) == "" {
		FailOAuthSessionCommit(state, oauthSaveFailureSessionError(failSaveMessage, errSave))
		log.Errorf("%s: %v", failSaveMessage, errSave)
		return "", false
	}

	authID := firstNonEmpty(strings.TrimSpace(record.ID), strings.TrimSpace(record.FileName))
	if authID == "" && strings.TrimSpace(savedPath) != "" {
		authID = strings.TrimSpace(h.authIDForPath(savedPath))
	}

	savedGrantHash := authGrantFingerprint(record)
	var adopted bool
	var adoptedVersion uint64
	var adoptedEpoch uint64
	var adoptErr string
	if errSave != nil {
		adoptErr = "Credential saved to storage, but runtime adoption failed"
		log.Errorf("%s credential saved to %s, but runtime adoption failed: %v", record.Provider, savedPath, errSave)
	} else if h != nil && h.authManager != nil {
		if runtimeAuth, okRuntime := h.lookupRuntimeAuthForOAuthOutcome(authID, savedGrantHash); okRuntime && runtimeAuth != nil {
			if authGrantFingerprint(runtimeAuth) == savedGrantHash || runtimeAuth.AdoptedGrantHash == savedGrantHash {
				if resolvedID := strings.TrimSpace(runtimeAuth.ID); resolvedID != "" {
					authID = resolvedID
				}
				adopted = true
				adoptedVersion = runtimeAuth.CredentialVersion
				adoptedEpoch = runtimeAuth.RegistrationEpoch
			} else {
				adoptErr = "Credential saved to storage, but runtime did not adopt the new credential version"
			}
		} else {
			adoptErr = "Credential saved to storage, but was not registered in active runtime"
		}
	}

	var verifyErr string
	if adopted && isTargeted && target.VerifyAfterLogin && h != nil && h.authManager != nil {
		if _, errVerify := h.authManager.VerifyInference(ctx, authID, target.VerifyModel); errVerify != nil {
			verifyErr = coreauth.SanitizeRenewalMessage(errVerify.Error())
		}
	}

	CompleteOAuthSessionWithOutcome(state, authID, savedGrantHash, strings.TrimSpace(savedPath) != "", adopted, hadPrevAuth, prevVersion, prevEpoch, adoptedVersion, adoptedEpoch, adoptErr, verifyErr)
	return savedPath, true
}

var isWindowsRuntime = func() bool {
	return runtime.GOOS == "windows"
}

func isFileBackedRuntimeAuth(auth *coreauth.Auth) bool {
	if auth == nil || len(auth.Attributes) == 0 || isRuntimeOnlyAuth(auth) {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(auth.Attributes[coreauth.AttributeSourceBackend]), coreauth.AuthSourceFile) {
		return true
	}
	return strings.TrimSpace(auth.Attributes[coreauth.AttributePath]) != ""
}

// lookupRuntimeAuthForOAuthOutcome resolves the runtime auth entry for a saved OAuth credential.
// Exact stored ID lookup always takes precedence; on Windows, if the file watcher normalized a
// mixed-case file credential ID to lowercase, fall back to the lowercased ID only when the
// candidate is file-backed and matches the saved grant fingerprint.
func (h *Handler) lookupRuntimeAuthForOAuthOutcome(authID, savedGrantHash string) (*coreauth.Auth, bool) {
	if h == nil || h.authManager == nil {
		return nil, false
	}
	authID = strings.TrimSpace(authID)
	if authID == "" {
		return nil, false
	}
	if candidate, ok := h.authManager.GetByID(authID); ok && candidate != nil {
		return candidate, true
	}
	savedGrantHash = strings.TrimSpace(savedGrantHash)
	if !isWindowsRuntime() || savedGrantHash == "" {
		return nil, false
	}
	lowerID := strings.ToLower(authID)
	if lowerID == authID {
		return nil, false
	}
	candidate, ok := h.authManager.GetByID(lowerID)
	if !ok || candidate == nil || !isFileBackedRuntimeAuth(candidate) {
		return nil, false
	}
	if authGrantFingerprint(candidate) == savedGrantHash || candidate.AdoptedGrantHash == savedGrantHash {
		return candidate, true
	}
	return nil, false
}

func oauthSaveFailureSessionError(failSaveMessage string, errSave error) string {
	if errors.Is(errSave, sdkAuth.ErrAntigravityLoginRecovery) {
		return fmt.Sprintf("%s: existing Antigravity credential could not be verified automatically; retry with targeted credential recovery (pass name or auth_index to /v8/management/oauth/auth-url)", failSaveMessage)
	}
	if errors.Is(errSave, sdkAuth.ErrAntigravityEnterpriseLoginRequired) {
		return fmt.Sprintf("%s: this account is stored as an enterprise subscription; sign in again with auth_mode business_licensed_enterprise and its project_id", failSaveMessage)
	}
	if errors.Is(errSave, errAntigravityQuotaProjectConflict) {
		return antigravityQuotaProjectConflictMessage
	}
	return failSaveMessage
}

func oauthGrantFingerprint(accessToken, refreshToken, email, accountID string) string {
	return coreauth.OAuthGrantFingerprint(accessToken, refreshToken, email, accountID)
}

func authGrantFingerprint(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	var accessToken, refreshToken, accountID string
	email := authEmail(auth)
	switch storage := auth.Storage.(type) {
	case *codex.CodexTokenStorage:
		if storage != nil {
			accessToken = strings.TrimSpace(storage.AccessToken)
			refreshToken = strings.TrimSpace(storage.RefreshToken)
			accountID = strings.TrimSpace(storage.AccountID)
			if email == "" {
				email = strings.TrimSpace(storage.Email)
			}
		}
	case *claude.ClaudeTokenStorage:
		if storage != nil {
			accessToken = strings.TrimSpace(storage.AccessToken)
			refreshToken = strings.TrimSpace(storage.RefreshToken)
			if email == "" {
				email = strings.TrimSpace(storage.Email)
			}
		}
	case *kimi.KimiTokenStorage:
		if storage != nil {
			accessToken = strings.TrimSpace(storage.AccessToken)
			refreshToken = strings.TrimSpace(storage.RefreshToken)
		}
	case *xaiauth.TokenStorage:
		if storage != nil {
			accessToken = strings.TrimSpace(storage.AccessToken)
			refreshToken = strings.TrimSpace(storage.RefreshToken)
			if email == "" {
				email = strings.TrimSpace(storage.Email)
			}
		}
	case *metaauth.MetaTokenStorage:
		if storage != nil {
			accessToken = strings.TrimSpace(storage.AccessToken)
			if email == "" {
				email = strings.TrimSpace(storage.Email)
			}
		}
	}
	if auth.Metadata != nil {
		if accessToken == "" {
			accessToken, _ = auth.Metadata["access_token"].(string)
		}
		if accessToken == "" {
			accessToken, _ = auth.Metadata["api_key"].(string)
		}
		if accessToken == "" {
			accessToken, _ = auth.Metadata["session_token"].(string)
		}
		if refreshToken == "" {
			refreshToken, _ = auth.Metadata["refresh_token"].(string)
		}
		if accountID == "" {
			accountID, _ = auth.Metadata["account_id"].(string)
		}
	}
	if auth.Attributes != nil {
		if accessToken == "" {
			accessToken = strings.TrimSpace(auth.Attributes["api_key"])
		}
		if accessToken == "" {
			accessToken = strings.TrimSpace(auth.Attributes["session_token"])
		}
		if accountID == "" {
			accountID = strings.TrimSpace(auth.Attributes["account_id"])
		}
	}
	if (accessToken == "" || refreshToken == "" || accountID == "" || email == "") && auth.Storage != nil {
		if rawer, ok := auth.Storage.(interface{ RawJSON() []byte }); ok {
			if raw := rawer.RawJSON(); len(raw) > 0 {
				var rawMap map[string]any
				if json.Unmarshal(raw, &rawMap) == nil {
					if accessToken == "" {
						accessToken, _ = rawMap["access_token"].(string)
					}
					if accessToken == "" {
						accessToken, _ = rawMap["api_key"].(string)
					}
					if accessToken == "" {
						accessToken, _ = rawMap["session_token"].(string)
					}
					if refreshToken == "" {
						refreshToken, _ = rawMap["refresh_token"].(string)
					}
					if accountID == "" {
						accountID, _ = rawMap["account_id"].(string)
					}
					if email == "" {
						email, _ = rawMap["email"].(string)
					}
				}
			}
		}
	}
	return oauthGrantFingerprint(accessToken, refreshToken, email, accountID)
}

func (h *Handler) RequestAntigravityToken(c *gin.Context) {
	h.requestAntigravityToken(c, false)
}

// antigravityLoginOptions is the account type chosen for a v8 Antigravity login.
type antigravityLoginOptions struct {
	authMode  string
	projectID string
}

// resolveAntigravityLoginOptions reads auth_mode and project_id from the v8
// login request. A targeted re-login without an explicit mode keeps the
// enterprise mode and project of the credential being recovered.
func (h *Handler) resolveAntigravityLoginOptions(c *gin.Context) (antigravityLoginOptions, error) {
	extra := oauthSessionExtraMetadataFromContext(c)
	read := func(key string) (string, error) {
		if raw, exists := extra[key]; exists && raw != nil {
			value, ok := raw.(string)
			if !ok {
				return "", fmt.Errorf("invalid %s", key)
			}
			return strings.TrimSpace(value), nil
		}
		return strings.TrimSpace(c.Query(key)), nil
	}
	rawMode, errMode := read("auth_mode")
	if errMode != nil {
		return antigravityLoginOptions{}, errMode
	}
	rawProject, errProject := read("project_id")
	if errProject != nil {
		return antigravityLoginOptions{}, errProject
	}
	mode, okMode := antigravity.NormalizeLoginAuthMode(rawMode)
	if !okMode {
		return antigravityLoginOptions{}, fmt.Errorf("invalid auth_mode")
	}
	opts := antigravityLoginOptions{authMode: mode}
	var existing *coreauth.Auth
	if h != nil && h.authManager != nil {
		if target, hasTarget := oauthSessionTargetFromContext(c); hasTarget {
			existing, _ = h.authManager.GetByID(target.AuthID)
		}
	}
	if mode == "" && coreauth.IsAntigravityEnterpriseAuth(existing) {
		opts.authMode = antigravity.AuthModeBusinessLicensedEnterprise
		if rawProject == "" {
			rawProject = coreauth.ResolveAntigravityAICodeQuotaProject(existing)
		}
	}
	if opts.authMode != antigravity.AuthModeBusinessLicensedEnterprise {
		return opts, nil
	}
	if rawProject == "" {
		return antigravityLoginOptions{}, fmt.Errorf("project_id is required for enterprise login")
	}
	opts.projectID = antigravity.NormalizeQuotaProjectID(rawProject)
	if !antigravity.ValidLoginProjectID(opts.projectID) {
		return antigravityLoginOptions{}, fmt.Errorf("invalid project_id")
	}
	if antigravityQuotaProjectAttributeConflict(existing, opts.projectID) {
		return antigravityLoginOptions{}, errors.New(antigravityQuotaProjectConflictMessage)
	}
	return opts, nil
}

const antigravityQuotaProjectConflictMessage = "project_id conflicts with the quota_project configured for this credential"

// errAntigravityQuotaProjectConflict fails a save whose final credential has an
// administrator quota_project other than the project the login verified.
var errAntigravityQuotaProjectConflict = errors.New(antigravityQuotaProjectConflictMessage)

// antigravityCredentialForSubject returns the registered Antigravity credential
// bound to the verified Google subject. A login is saved over that credential
// whatever its file is called, so the ID a first login would get does not find
// it. Email never identifies it. More than one match returns nil; the save then
// fails with the recovery error.
func (h *Handler) antigravityCredentialForSubject(subject string) *coreauth.Auth {
	binding := antigravity.LoginAccountBinding(subject)
	if binding == "" || h == nil || h.authManager == nil {
		return nil
	}
	var found *coreauth.Auth
	for _, candidate := range h.authManager.List() {
		if candidate == nil || !strings.EqualFold(strings.TrimSpace(candidate.Provider), "antigravity") {
			continue
		}
		if stored, _ := candidate.Metadata[antigravity.LoginAccountBindingKey].(string); strings.TrimSpace(stored) != binding {
			continue
		}
		if found != nil {
			return nil
		}
		found = candidate
	}
	return found
}

// antigravityLoginSaveQuotaProjectConflict is the last check before an
// untargeted login is written. Only here is the credential the save replaces
// final, because the store may adopt a record it proved to be the same account
// under another file name.
func (h *Handler) antigravityLoginSaveQuotaProjectConflict(prepared *coreauth.Auth) error {
	if h == nil || h.authManager == nil || prepared == nil || !coreauth.IsAntigravityEnterpriseAuth(prepared) {
		return nil
	}
	existing, ok := h.authManager.GetByID(prepared.ID)
	if !ok {
		return nil
	}
	verified, _ := prepared.Metadata["project_id"].(string)
	if antigravityQuotaProjectAttributeConflict(existing, antigravity.NormalizeQuotaProjectID(verified)) {
		return errAntigravityQuotaProjectConflict
	}
	return nil
}

// antigravityQuotaProjectAttributeConflict reports whether an administrator
// quota_project attribute on the runtime credential would override projectID.
// Attributes outrank everything a login persists, so a different value would
// send requests to a project whose licence the login never verified.
func antigravityQuotaProjectAttributeConflict(existing *coreauth.Auth, projectID string) bool {
	if existing == nil {
		return false
	}
	pinned := antigravity.NormalizeQuotaProjectID(existing.Attributes["quota_project"])
	return pinned != "" && pinned != projectID
}

func (h *Handler) requestAntigravityToken(c *gin.Context, v8Login bool) {
	ctx := context.Background()
	ctx = PopulateAuthContext(ctx, c)

	var loginOpts antigravityLoginOptions
	if v8Login {
		var errOptions error
		if loginOpts, errOptions = h.resolveAntigravityLoginOptions(c); errOptions != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": errOptions.Error()})
			return
		}
	}

	fmt.Println("Initializing Antigravity authentication...")

	sessionProxyURL := oauthSessionProxyURLFromContext(c)
	cfg := h.oauthConfigWithProxy(sessionProxyURL)
	authSvc := newAntigravityOAuthService(cfg)

	state, errState := misc.GenerateRandomState()
	if errState != nil {
		log.Errorf("Failed to generate state parameter: %v", errState)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate state parameter"})
		return
	}

	var (
		unifiedSvc      antigravityUnifiedPKCEOAuthService
		supportsUnified bool
		pkceSvc         antigravityPKCEOAuthService
		supportsPKCE    bool
		pkceCodes       *antigravity.PKCECodes
	)
	if v8Login {
		unifiedSvc, supportsUnified = authSvc.(antigravityUnifiedPKCEOAuthService)
		pkceSvc, supportsPKCE = authSvc.(antigravityPKCEOAuthService)
		if supportsUnified || supportsPKCE {
			var errPKCE error
			pkceCodes, errPKCE = antigravity.GeneratePKCECodes()
			if errPKCE != nil {
				log.Errorf("Failed to generate PKCE codes: %v", errPKCE)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate PKCE codes"})
				return
			}
		}
	}

	redirectURI := fmt.Sprintf("http://localhost:%d/oauth-callback", antigravity.CallbackPort)
	var authURL string
	switch {
	case supportsUnified:
		authURL = unifiedSvc.BuildUnifiedAuthURLWithPKCE(state, redirectURI, pkceCodes.CodeChallenge)
	case supportsPKCE:
		authURL = pkceSvc.BuildAuthURLWithPKCE(state, redirectURI, pkceCodes.CodeChallenge)
	default:
		authURL = authSvc.BuildAuthURL(state, redirectURI)
	}

	RegisterOAuthSessionWithProxy(state, "antigravity", sessionProxyURL)
	respPayload := gin.H{"status": "ok", "url": authURL, "state": state}
	// Acknowledge the account type this session completes. A server that
	// predates these options accepts and ignores them, so a client that asked
	// for an enterprise login treats a response without the acknowledgment as
	// a consumer login and refuses it.
	if loginOpts.authMode != "" {
		respPayload["auth_mode"] = loginOpts.authMode
	}
	if loginOpts.projectID != "" {
		respPayload["project_id"] = loginOpts.projectID
	}
	bindOAuthSessionTarget(c, state, respPayload)

	isWebUI := isWebUIRequest(c)
	var forwarder *callbackForwarder
	if isWebUI {
		targetURL, errTarget := h.managementCallbackURL("/antigravity/callback")
		if errTarget != nil {
			if v8Login {
				CancelOAuthSession(state)
			}
			log.WithError(errTarget).Error("failed to compute antigravity callback target")
			c.JSON(http.StatusInternalServerError, gin.H{"error": "callback server unavailable"})
			return
		}
		var errStart error
		if forwarder, errStart = startCallbackForwarder(antigravity.CallbackPort, "antigravity", targetURL); errStart != nil {
			if v8Login {
				CancelOAuthSession(state)
			}
			log.WithError(errStart).Error("failed to start antigravity callback forwarder")
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to start callback server"})
			return
		}
	}

	go func() {
		if isWebUI {
			defer stopCallbackForwarderInstance(antigravity.CallbackPort, forwarder)
		}

		waitFile := filepath.Join(cfg.AuthDir, fmt.Sprintf(".oauth-antigravity-%s.oauth", state))
		if v8Login {
			defer func() {
				if errRemove := os.Remove(waitFile); errRemove != nil && !errors.Is(errRemove, os.ErrNotExist) {
					log.Warn("Failed to clean up Antigravity OAuth callback file")
				}
			}()
		}
		deadline := time.Now().Add(5 * time.Minute)
		var authCode string
		for {
			if !IsOAuthSessionPending(state, "antigravity") {
				return
			}
			if time.Now().After(deadline) {
				log.Error("oauth flow timed out")
				SetOAuthSessionError(state, "OAuth flow timed out")
				return
			}
			if data, errReadFile := os.ReadFile(waitFile); errReadFile == nil {
				var payload map[string]string
				_ = json.Unmarshal(data, &payload)
				_ = os.Remove(waitFile)
				if errStr := strings.TrimSpace(payload["error"]); errStr != "" {
					if !v8Login {
						log.Errorf("Authentication failed: %s", errStr)
					}
					SetOAuthSessionError(state, "Authentication failed")
					return
				}
				if payloadState := strings.TrimSpace(payload["state"]); payloadState != "" && payloadState != state {
					log.Errorf("Authentication failed: state mismatch")
					SetOAuthSessionError(state, "Authentication failed: state mismatch")
					return
				}
				authCode = strings.TrimSpace(payload["code"])
				if authCode == "" {
					log.Error("Authentication failed: code not found")
					SetOAuthSessionError(state, "Authentication failed: code not found")
					return
				}
				break
			}
			time.Sleep(500 * time.Millisecond)
		}

		credentialCtx := ctx
		if v8Login {
			var cancel context.CancelFunc
			credentialCtx, cancel = context.WithTimeout(ctx, antigravity.OAuthLoginTimeout)
			defer cancel()
		}
		var tokenResp *antigravity.TokenResponse
		var errToken error
		switch {
		case supportsUnified:
			tokenResp, errToken = unifiedSvc.ExchangeUnifiedCodeForTokensWithPKCE(credentialCtx, authCode, redirectURI, pkceCodes.CodeVerifier)
		case supportsPKCE:
			tokenResp, errToken = pkceSvc.ExchangeCodeForTokensWithPKCE(credentialCtx, authCode, redirectURI, pkceCodes.CodeVerifier)
		default:
			tokenResp, errToken = authSvc.ExchangeCodeForTokens(credentialCtx, authCode, redirectURI)
		}
		if errToken != nil {
			if !v8Login {
				log.Errorf("Failed to exchange token: %s", redactSessionProxyInString(errToken.Error(), sessionProxyURL))
			}
			SetOAuthSessionError(state, "Failed to exchange token")
			return
		}

		if tokenResp == nil {
			SetOAuthSessionError(state, "Failed to exchange token")
			return
		}
		accessToken := strings.TrimSpace(tokenResp.AccessToken)
		if accessToken == "" {
			log.Error("antigravity: token exchange returned empty access token")
			SetOAuthSessionError(state, "Failed to exchange token")
			return
		}

		if v8Login {
			h.completeAntigravityV8Login(ctx, credentialCtx, authSvc, tokenResp, state, sessionProxyURL, loginOpts)
			return
		}

		email, errInfo := authSvc.FetchUserInfo(ctx, accessToken)
		if errInfo != nil {
			log.Errorf("Failed to fetch user info: %s", redactSessionProxyInString(errInfo.Error(), sessionProxyURL))
			SetOAuthSessionError(state, "Failed to fetch user info")
			return
		}
		email = strings.TrimSpace(email)
		if email == "" {
			log.Error("antigravity: user info returned empty email")
			SetOAuthSessionError(state, "Failed to fetch user info")
			return
		}

		fetchedProjectID, errProject := authSvc.FetchProjectID(ctx, accessToken)
		if errProject != nil {
			log.Errorf("antigravity: failed to fetch project ID: %s", redactSessionProxyInString(errProject.Error(), sessionProxyURL))
			SetOAuthSessionError(state, "Failed to fetch project ID")
			return
		}
		projectID := strings.TrimSpace(fetchedProjectID)
		if projectID == "" {
			log.Error("antigravity: project ID discovery returned empty project")
			SetOAuthSessionError(state, "Failed to fetch project ID")
			return
		}
		log.Infof("antigravity: obtained project ID %s", util.HideAPIKey(projectID))

		now := time.Now()
		metadata := map[string]any{
			"type":          "antigravity",
			"access_token":  tokenResp.AccessToken,
			"refresh_token": tokenResp.RefreshToken,
			"expires_in":    tokenResp.ExpiresIn,
			"timestamp":     now.UnixMilli(),
			"expired":       now.Add(time.Duration(tokenResp.ExpiresIn) * time.Second).Format(time.RFC3339),
		}
		if email != "" {
			metadata["email"] = email
		}
		if projectID != "" {
			metadata["project_id"] = projectID
		}

		fileName := antigravity.CredentialFileName(email)
		label := strings.TrimSpace(email)
		if label == "" {
			label = "antigravity"
		}

		record := &coreauth.Auth{
			ID:       fileName,
			Provider: "antigravity",
			FileName: fileName,
			Label:    label,
			Metadata: metadata,
		}
		savedPath, okSaved := h.commitAndCompleteBuiltinOAuthSession(ctx, state, "antigravity", sessionProxyURL, record, "Failed to save token to file", false)
		if !okSaved {
			return
		}

		fmt.Printf("Authentication successful! Token saved to %s\n", savedPath)
		if projectID != "" {
			fmt.Printf("Using GCP project: %s\n", util.HideAPIKey(projectID))
		}
		fmt.Println("You can now use Antigravity services through this CLI")
	}()

	c.JSON(200, respPayload)
}

// inheritStoredAntigravityEnterpriseLogin gives an untargeted login that named
// no account type the enterprise mode and project of the credential already
// stored for the signed-in account, as a targeted re-login does. Without it the
// login would verify a consumer project while the save keeps the stored
// enterprise route.
func (h *Handler) inheritStoredAntigravityEnterpriseLogin(opts antigravityLoginOptions, subject string) antigravityLoginOptions {
	if opts.authMode != "" {
		return opts
	}
	existing := h.antigravityCredentialForSubject(subject)
	if !coreauth.IsAntigravityEnterpriseAuth(existing) {
		return opts
	}
	projectID := antigravity.NormalizeQuotaProjectID(coreauth.ResolveAntigravityAICodeQuotaProject(existing))
	if !antigravity.ValidLoginProjectID(projectID) {
		return opts
	}
	return antigravityLoginOptions{authMode: antigravity.AuthModeBusinessLicensedEnterprise, projectID: projectID}
}

func (h *Handler) completeAntigravityV8Login(ctx, credentialCtx context.Context, authSvc antigravityOAuthService, token *antigravity.TokenResponse, state, sessionProxyURL string, opts antigravityLoginOptions) {
	service, ok := authSvc.(antigravityLoginOAuthService)
	if !ok {
		SetOAuthSessionError(state, "Antigravity login verification unavailable")
		return
	}
	accessToken := strings.TrimSpace(token.AccessToken)
	email, subject, errIdentity := service.FetchLoginIdentity(credentialCtx, accessToken)
	if errIdentity != nil {
		SetOAuthSessionError(state, "Failed to verify Google account identity")
		return
	}
	opts = h.inheritStoredAntigravityEnterpriseLogin(opts, subject)
	var project antigravity.LoginProject
	if opts.authMode == antigravity.AuthModeBusinessLicensedEnterprise {
		enterpriseSvc, okEnterprise := authSvc.(antigravityEnterpriseLoginOAuthService)
		if !okEnterprise {
			SetOAuthSessionError(state, "Antigravity enterprise login verification unavailable")
			return
		}
		var errEnterprise error
		project, errEnterprise = enterpriseSvc.FetchEnterpriseLoginProject(credentialCtx, token.RefreshToken, token.OAuthClient, opts.projectID)
		if errEnterprise != nil || !antigravity.ValidLoginProjectID(project.ID) {
			if errEnterprise != nil {
				log.Warnf("antigravity: enterprise licence verification failed: %s", redactSessionProxyInString(errEnterprise.Error(), sessionProxyURL))
			}
			SetOAuthSessionError(state, "Failed to verify the enterprise licence for this project")
			return
		}
	} else {
		var errProject error
		project, errProject = service.FetchLoginProject(credentialCtx, accessToken)
		if errProject != nil || !antigravity.ValidLoginProjectID(project.ID) {
			SetOAuthSessionError(state, "Failed to verify project or account eligibility")
			return
		}
		project.AuthMode = opts.authMode
	}
	record := sdkAuth.BuildAntigravityLoginAuth(token, email, subject, project)
	if record == nil || credentialCtx.Err() != nil {
		SetOAuthSessionError(state, "Incomplete or expired login credential")
		return
	}
	if opts.authMode == antigravity.AuthModeBusinessLicensedEnterprise {
		// An untargeted login resolves its credential only once the account is
		// known. The save rechecks the credential it finally replaces.
		if antigravityQuotaProjectAttributeConflict(h.antigravityCredentialForSubject(subject), project.ID) {
			SetOAuthSessionError(state, antigravityQuotaProjectConflictMessage)
			return
		}
	}
	commitCtx := withAntigravityLoginIdentityFetcher(ctx, service.FetchLoginIdentity)
	if _, okSaved := h.commitAndCompleteBuiltinOAuthSession(commitCtx, state, "antigravity", sessionProxyURL, record, "Failed to save token to file", true); okSaved {
		fmt.Println("Antigravity authentication successful")
	}
}

func (h *Handler) RequestXAIToken(c *gin.Context) {
	ctx := context.Background()
	ctx = PopulateAuthContext(ctx, c)

	fmt.Println("Initializing xAI authentication...")

	sessionProxyURL := oauthSessionProxyURLFromContext(c)
	cfg := h.oauthConfigWithProxy(sessionProxyURL)
	state := fmt.Sprintf("xai-%d", time.Now().UnixNano())
	authSvc := newXAIOAuthService(cfg, sessionProxyURL)

	deviceFlow, errStartDeviceFlow := authSvc.StartDeviceFlow(ctx)
	if errStartDeviceFlow != nil {
		log.Errorf("Failed to start xAI device flow: %s", redactSessionProxyInString(errStartDeviceFlow.Error(), sessionProxyURL))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to start device authorization flow"})
		return
	}
	authURL := strings.TrimSpace(deviceFlow.VerificationURIComplete)
	if authURL == "" {
		authURL = strings.TrimSpace(deviceFlow.VerificationURI)
	}

	RegisterOAuthSessionWithProxy(state, "xai", sessionProxyURL)
	response := gin.H{"status": "ok", "url": authURL, "state": state, "flow": "device"}
	if userCode := strings.TrimSpace(deviceFlow.UserCode); userCode != "" {
		response["user_code"] = userCode
	}
	if deviceFlow.ExpiresIn > 0 {
		response["expires_in"] = deviceFlow.ExpiresIn
	} else {
		response["expires_in"] = int(xaiauth.MaxPollDuration / time.Second)
	}
	bindOAuthSessionTarget(c, state, response)

	go func() {
		pollCtx, cancelPoll := context.WithCancel(ctx)
		defer cancelPoll()
		go watchOAuthSessionCancel(pollCtx, cancelPoll, state, "xai")

		fmt.Println("Waiting for xAI authentication...")
		bundle, errWaitForAuthorization := authSvc.WaitForAuthorization(pollCtx, deviceFlow)
		if errWaitForAuthorization != nil {
			if !IsOAuthSessionPending(state, "xai") {
				return
			}
			log.Errorf("xAI authentication failed: %s", redactSessionProxyInString(errWaitForAuthorization.Error(), sessionProxyURL))
			SetOAuthSessionError(state, redactSessionProxyInString(oauthSessionErrorWithCause("Authentication failed", errWaitForAuthorization), sessionProxyURL))
			return
		}
		if !IsOAuthSessionPending(state, "xai") {
			return
		}

		tokenStorage := authSvc.CreateTokenStorage(bundle)
		if tokenStorage == nil || strings.TrimSpace(tokenStorage.AccessToken) == "" {
			log.Error("xAI token exchange returned empty access token")
			SetOAuthSessionError(state, "Failed to exchange token")
			return
		}

		fileName := xaiauth.CredentialFileName(tokenStorage.Email, tokenStorage.Subject)
		label := strings.TrimSpace(tokenStorage.Email)
		if label == "" {
			label = "xAI"
		}

		metadata := map[string]any{
			"type":           "xai",
			"access_token":   tokenStorage.AccessToken,
			"refresh_token":  tokenStorage.RefreshToken,
			"id_token":       tokenStorage.IDToken,
			"token_type":     tokenStorage.TokenType,
			"expires_in":     tokenStorage.ExpiresIn,
			"expired":        tokenStorage.Expire,
			"last_refresh":   tokenStorage.LastRefresh,
			"base_url":       tokenStorage.BaseURL,
			"token_endpoint": tokenStorage.TokenEndpoint,
			"auth_kind":      "oauth",
		}
		if tokenStorage.Email != "" {
			metadata["email"] = tokenStorage.Email
		}
		if tokenStorage.Subject != "" {
			metadata["sub"] = tokenStorage.Subject
		}

		record := &coreauth.Auth{
			ID:       fileName,
			Provider: "xai",
			FileName: fileName,
			Label:    label,
			Storage:  tokenStorage,
			Metadata: metadata,
			Attributes: map[string]string{
				"auth_kind": "oauth",
				"base_url":  tokenStorage.BaseURL,
			},
		}
		savedPath, okSaved := h.commitAndCompleteBuiltinOAuthSession(ctx, state, "xai", sessionProxyURL, record, "Failed to save token to file", false)
		if !okSaved {
			return
		}

		fmt.Printf("Authentication successful! Token saved to %s\n", savedPath)
		fmt.Println("You can now use xAI services through this CLI")
	}()

	c.JSON(200, response)
}

func (h *Handler) RequestMetaToken(c *gin.Context) {
	ctx := context.Background()
	ctx = PopulateAuthContext(ctx, c)

	fmt.Println("Initializing Meta authentication...")

	sessionProxyURL := oauthSessionProxyURLFromContext(c)
	cfg := h.oauthConfigWithProxy(sessionProxyURL)
	state := fmt.Sprintf("meta-%d", time.Now().UnixNano())
	authSvc := newMetaOAuthService(cfg, sessionProxyURL)

	deviceFlow, errStartDeviceFlow := authSvc.StartDeviceFlow(ctx)
	if errStartDeviceFlow != nil {
		log.Errorf("Failed to start Meta device flow: %s", redactSessionProxyInString(errStartDeviceFlow.Error(), sessionProxyURL))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to start device authorization flow"})
		return
	}
	authURL := strings.TrimSpace(deviceFlow.VerificationURIComplete)
	if authURL == "" {
		authURL = strings.TrimSpace(deviceFlow.VerificationURI)
	}

	RegisterOAuthSessionWithProxy(state, "meta", sessionProxyURL)
	response := gin.H{"status": "ok", "url": authURL, "state": state, "flow": "device"}
	if userCode := strings.TrimSpace(deviceFlow.UserCode); userCode != "" {
		response["user_code"] = userCode
	}
	if deviceFlow.ExpiresIn > 0 {
		response["expires_in"] = deviceFlow.ExpiresIn
	} else {
		response["expires_in"] = int(metaauth.MaxPollDuration / time.Second)
	}
	bindOAuthSessionTarget(c, state, response)

	go func() {
		pollCtx, cancelPoll := context.WithCancel(ctx)
		defer cancelPoll()
		go watchOAuthSessionCancel(pollCtx, cancelPoll, state, "meta")

		fmt.Println("Waiting for Meta authentication...")
		bundle, errWaitForAuthorization := authSvc.WaitForAuthorization(pollCtx, deviceFlow)
		if errWaitForAuthorization != nil {
			if !IsOAuthSessionPending(state, "meta") {
				return
			}
			log.Errorf("Meta authentication failed: %s", redactSessionProxyInString(errWaitForAuthorization.Error(), sessionProxyURL))
			SetOAuthSessionError(state, redactSessionProxyInString(oauthSessionErrorWithCause("Authentication failed", errWaitForAuthorization), sessionProxyURL))
			return
		}
		if !IsOAuthSessionPending(state, "meta") {
			return
		}

		tokenStorage := authSvc.CreateTokenStorage(bundle)
		if tokenStorage == nil || strings.TrimSpace(tokenStorage.AccessToken) == "" {
			log.Error("Meta token exchange returned empty access token")
			SetOAuthSessionError(state, "Failed to exchange token")
			return
		}

		record := buildMetaAuthRecord(bundle, tokenStorage)
		savedPath, okSaved := h.commitAndCompleteBuiltinOAuthSession(ctx, state, "meta", sessionProxyURL, record, "Failed to save token to file", false)
		if !okSaved {
			return
		}

		fmt.Printf("Authentication successful! Token saved to %s\n", savedPath)
		fmt.Println("You can now use Meta services through this CLI")
	}()

	c.JSON(200, response)
}

func buildMetaAuthRecord(bundle *metaauth.MetaAuthBundle, tokenStorage *metaauth.MetaTokenStorage) *coreauth.Auth {
	fileName := metaauth.CredentialFileName(tokenStorage.Email, tokenStorage.DCAToken)
	label := strings.TrimSpace(tokenStorage.Email)
	if label == "" {
		label = "Meta"
	}

	metadata := map[string]any{
		"type":         "meta",
		"access_token": tokenStorage.AccessToken,
		"token_type":   tokenStorage.TokenType,
		"expires_in":   tokenStorage.ExpiresIn,
		"expired":      tokenStorage.Expired,
		"last_refresh": tokenStorage.LastRefresh,
		"base_url":     tokenStorage.BaseURL,
		"auth_kind":    "oauth",
	}
	if tokenStorage.DCAExpired != "" {
		metadata["dca_expired"] = tokenStorage.DCAExpired
	}
	if tokenStorage.DCAExpiresAt > 0 {
		metadata["dca_expires_at"] = tokenStorage.DCAExpiresAt
	}
	if tokenStorage.APIKey != "" {
		metadata["api_key"] = tokenStorage.APIKey
	}
	if tokenStorage.DCAToken != "" {
		metadata["dca_token"] = tokenStorage.DCAToken
	}
	if tokenStorage.Email != "" {
		metadata["email"] = tokenStorage.Email
	}
	if tokenStorage.Name != "" {
		metadata["name"] = tokenStorage.Name
	}
	if bundle != nil && bundle.MintedKey != nil {
		metadata["subs_tier_name"] = bundle.MintedKey.SubsTierName
		metadata["subs_tier_id"] = bundle.MintedKey.SubsTierID
		metadata["is_subs_active"] = bundle.MintedKey.IsSubsActive
		metadata["has_payment_method"] = bundle.MintedKey.HasPaymentMethod
	}

	attrs := map[string]string{
		"auth_kind": "oauth",
		"base_url":  tokenStorage.BaseURL,
	}
	if tokenStorage.APIKey != "" {
		attrs["api_key"] = tokenStorage.APIKey
	}
	if tokenStorage.DCAToken != "" {
		attrs["dca_token"] = tokenStorage.DCAToken
	}
	if tokenStorage.Email != "" {
		attrs["email"] = tokenStorage.Email
	}

	return &coreauth.Auth{
		ID:         fileName,
		Provider:   "meta",
		FileName:   fileName,
		Label:      label,
		Storage:    tokenStorage,
		Metadata:   metadata,
		Attributes: attrs,
	}
}

func (h *Handler) RequestKimiToken(c *gin.Context) {
	domain := kimi.KimiDefaultDomain
	if qDomain := strings.TrimSpace(c.Query("domain")); qDomain != "" {
		domain = qDomain
	} else if qChan := strings.TrimSpace(c.Query("channel")); qChan != "" {
		domain = qChan
	} else if bodyDomain := oauthSessionDomainFromContext(c); bodyDomain != "" {
		domain = bodyDomain
	}
	h.requestKimiTokenWithDomain(c, domain)
}

func (h *Handler) RequestKimiAIToken(c *gin.Context) {
	h.requestKimiTokenWithDomain(c, kimi.KimiAIDomain)
}

func (h *Handler) requestKimiTokenWithDomain(c *gin.Context, domain string) {
	ctx := context.Background()
	ctx = PopulateAuthContext(ctx, c)

	isAI := kimi.IsKimiAIDomain(domain)
	displayName := "Kimi"
	providerName := "kimi"
	filePrefix := "kimi"
	statePrefix := "kmi"
	baseURL := kimi.KimiAPIBaseURL
	if isAI {
		displayName = "Kimi.ai"
		providerName = "kimi-ai"
		filePrefix = "kimi-ai"
		statePrefix = "kmi-ai"
		baseURL = kimi.KimiAIAPIBaseURL
	}

	fmt.Printf("Initializing %s authentication...\n", displayName)

	sessionProxyURL := oauthSessionProxyURLFromContext(c)
	cfg := h.oauthConfigWithProxy(sessionProxyURL)
	state := fmt.Sprintf("%s-%d", statePrefix, time.Now().UnixNano())
	// Initialize Kimi auth service
	kimiAuth := newKimiOAuthService(cfg, domain)

	// Generate authorization URL
	deviceFlow, errStartDeviceFlow := kimiAuth.StartDeviceFlow(ctx)
	if errStartDeviceFlow != nil {
		log.Errorf("Failed to generate authorization URL: %s", redactSessionProxyInString(errStartDeviceFlow.Error(), sessionProxyURL))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate authorization url"})
		return
	}
	authURL := deviceFlow.VerificationURIComplete
	if authURL == "" {
		authURL = deviceFlow.VerificationURI
	}

	RegisterOAuthSessionWithProxy(state, providerName, sessionProxyURL)
	response := gin.H{"status": "ok", "url": authURL, "state": state, "flow": "device"}
	if userCode := strings.TrimSpace(deviceFlow.UserCode); userCode != "" {
		response["user_code"] = userCode
	}
	if deviceFlow.ExpiresIn > 0 {
		response["expires_in"] = deviceFlow.ExpiresIn
	}
	bindOAuthSessionTarget(c, state, response)

	go func() {
		pollCtx, cancelPoll := context.WithCancel(ctx)
		defer cancelPoll()
		go watchOAuthSessionCancel(pollCtx, cancelPoll, state, providerName)

		fmt.Printf("Waiting for %s authentication...\n", displayName)
		authBundle, errWaitForAuthorization := kimiAuth.WaitForAuthorization(pollCtx, deviceFlow)
		if errWaitForAuthorization != nil {
			if !IsOAuthSessionPending(state, providerName) {
				return
			}
			SetOAuthSessionError(state, redactSessionProxyInString(oauthSessionErrorWithCause("Authentication failed", errWaitForAuthorization), sessionProxyURL))
			fmt.Printf("%s authentication failed: %s\n", displayName, redactSessionProxyInString(errWaitForAuthorization.Error(), sessionProxyURL))
			return
		}
		if !IsOAuthSessionPending(state, providerName) {
			return
		}

		// Create token storage
		tokenStorage := kimiAuth.CreateTokenStorage(authBundle)
		if isAI {
			tokenStorage.Type = providerName
		}

		metadata := map[string]any{
			"type":          providerName,
			"access_token":  authBundle.TokenData.AccessToken,
			"refresh_token": authBundle.TokenData.RefreshToken,
			"token_type":    authBundle.TokenData.TokenType,
			"scope":         authBundle.TokenData.Scope,
			"timestamp":     time.Now().UnixMilli(),
			"domain":        domain,
			"base_url":      baseURL,
		}
		if authBundle.TokenData.ExpiresAt > 0 {
			expired := time.Unix(authBundle.TokenData.ExpiresAt, 0).UTC().Format(time.RFC3339)
			metadata["expired"] = expired
		}
		if strings.TrimSpace(authBundle.DeviceID) != "" {
			metadata["device_id"] = strings.TrimSpace(authBundle.DeviceID)
		}

		fileName := fmt.Sprintf("%s-%d.json", filePrefix, time.Now().UnixMilli())
		record := &coreauth.Auth{
			ID:       fileName,
			Provider: providerName,
			FileName: fileName,
			Label:    fmt.Sprintf("%s User", displayName),
			Storage:  tokenStorage,
			Metadata: metadata,
			Attributes: map[string]string{
				"base_url": baseURL,
				"domain":   domain,
			},
		}
		savedPath, okSaved := h.commitAndCompleteBuiltinOAuthSession(ctx, state, providerName, sessionProxyURL, record, "Failed to save authentication tokens", false)
		if !okSaved {
			return
		}

		fmt.Printf("Authentication successful! Token saved to %s\n", savedPath)
		fmt.Printf("You can now use %s services through this CLI\n", displayName)
	}()

	c.JSON(200, response)
}

// watchOAuthSessionCancel cancels pollCtx once the OAuth session is no longer pending.
func watchOAuthSessionCancel(pollCtx context.Context, cancel context.CancelFunc, state, provider string) {
	if cancel == nil {
		return
	}
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-pollCtx.Done():
			return
		case <-ticker.C:
			if !IsOAuthSessionPending(state, provider) {
				cancel()
				return
			}
		}
	}
}

// CancelAuthSession cancels a pending OAuth session identified by state.
// Protected by management auth. Safe for both callback and device-code flows:
// waiters check IsOAuthSessionPending and exit without saving credentials.
func (h *Handler) CancelAuthSession(c *gin.Context) {
	state := strings.TrimSpace(c.Query("state"))
	if state == "" {
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "error": "missing state"})
		return
	}
	if err := ValidateOAuthState(state); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "error": "invalid state"})
		return
	}
	cancelled := CancelOAuthSession(state)
	c.JSON(http.StatusOK, gin.H{"status": "ok", "cancelled": cancelled})
}

func (h *Handler) GetAuthStatus(c *gin.Context) {
	state := strings.TrimSpace(c.Query("state"))
	if state == "" {
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
		return
	}
	if err := ValidateOAuthState(state); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "error": "invalid state"})
		return
	}

	session, ok := oauthSessions.Get(state)
	if !ok {
		c.JSON(http.StatusOK, gin.H{"status": "error", "error": "unknown or expired state"})
		return
	}
	if session.Completed {
		h.writeCompletedOAuthStatus(c, state, session)
		return
	}
	if session.Status != "" {
		c.JSON(http.StatusOK, gin.H{"status": "error", "error": session.Status})
		return
	}
	if session.Committing || session.SIWCCommitting {
		c.JSON(http.StatusOK, gin.H{"status": "wait"})
		return
	}
	provider := session.Provider
	isPlugin := session.Source == oauthSessionSourcePlugin
	metadata := session.Metadata
	sessionProxyURL := strings.TrimSpace(session.ProxyURL)
	h.mu.Lock()
	host := h.pluginHost
	h.mu.Unlock()
	if isPlugin && host != nil && host.HasAuthProvider(provider) {
		ctx := PopulateAuthContext(context.Background(), c)
		if sessionProxyURL != "" {
			ctx = pluginhost.WithOAuthProxyURL(ctx, sessionProxyURL)
		}
		resp, handled, errPoll := host.PollLogin(ctx, provider, state, metadata)
		if handled {
			if errPoll != nil {
				message := redactSessionProxyInString(strings.TrimSpace(errPoll.Error()), sessionProxyURL)
				writePluginPollFailureStatus(c, state, message)
				return
			}
			switch resp.Status {
			case "", pluginapi.AuthLoginStatusPending:
				writeNonCommitPluginPollStatus(c, state, true)
				return
			case pluginapi.AuthLoginStatusError:
				message := redactSessionProxyInString(strings.TrimSpace(resp.Message), sessionProxyURL)
				writePluginPollFailureStatus(c, state, message)
				return
			case pluginapi.AuthLoginStatusSuccess:
				if errGuard := claimOAuthSessionCommit(state, provider); errGuard != nil {
					writeNonCommitPluginPollStatus(c, state, false)
					return
				}
				records := pluginLoginPollAuthsWithProvider(host, provider, resp)
				authDir := h.currentHandlerAuthDir()
				for _, record := range records {
					coreauth.NormalizePluginPersistFileName(authDir, record)
				}
				if len(records) == 0 {
					FailOAuthSessionCommit(state, "Authentication failed")
					c.JSON(http.StatusOK, gin.H{"status": "error", "error": "Authentication failed"})
					return
				}
				target, hasTarget := GetOAuthSessionTarget(state)
				isTargeted := hasTarget && strings.TrimSpace(target.AuthID) != ""
				if isTargeted {
					if !applyPluginOAuthRecoveryTarget(target, provider, records) {
						FailOAuthSessionCommit(state, "Authenticated account does not match target credential")
						c.JSON(http.StatusOK, gin.H{"status": "error", "error": "Authenticated account does not match target credential"})
						return
					}
					ctx = withTargetedOAuthSave(ctx)
				}
				var hadPrevAuth bool
				var prevVersion uint64
				var prevEpoch uint64
				if isTargeted && len(records) == 1 && records[0] != nil && h != nil && h.authManager != nil {
					if existing, okExisting := h.authManager.GetByID(records[0].ID); okExisting && existing != nil {
						hadPrevAuth = true
						prevVersion = existing.CredentialVersion
						prevEpoch = existing.RegistrationEpoch
					}
				}
				for _, record := range records {
					applySessionProxyToAuthRecord(record, sessionProxyURL)
				}
				if errSave := h.savePluginLoginRecords(ctx, records); errSave != nil {
					log.WithError(errSave).WithField("provider", provider).Error("failed to save plugin auth tokens")
					FailOAuthSessionCommit(state, "Failed to save authentication tokens")
					c.JSON(http.StatusOK, gin.H{"status": "error", "error": "Failed to save authentication tokens"})
					return
				}
				if isTargeted && len(records) == 1 && records[0] != nil {
					record := records[0]
					savedGrantHash := authGrantFingerprint(record)
					var adopted bool
					var adoptedVersion uint64
					var adoptedEpoch uint64
					var adoptErr string
					if h != nil && h.authManager != nil {
						if runtimeAuth, okRuntime := h.authManager.GetByID(record.ID); okRuntime && runtimeAuth != nil {
							if authGrantFingerprint(runtimeAuth) == savedGrantHash || runtimeAuth.AdoptedGrantHash == savedGrantHash {
								adopted = true
								adoptedVersion = runtimeAuth.CredentialVersion
								adoptedEpoch = runtimeAuth.RegistrationEpoch
							} else {
								adoptErr = "Credential saved to storage, but runtime did not adopt the new credential version"
							}
						} else {
							adoptErr = "Credential saved to storage, but was not registered in active runtime"
						}
					}
					var verifyErr string
					if adopted && target.VerifyAfterLogin && h != nil && h.authManager != nil {
						if _, errVerify := h.authManager.VerifyInference(ctx, record.ID, target.VerifyModel); errVerify != nil {
							verifyErr = coreauth.SanitizeRenewalMessage(errVerify.Error())
						}
					}
					CompleteOAuthSessionWithOutcome(state, record.ID, savedGrantHash, true, adopted, hadPrevAuth, prevVersion, prevEpoch, adoptedVersion, adoptedEpoch, adoptErr, verifyErr)
					if completedSession, okSession := oauthSessions.Get(state); okSession {
						h.writeCompletedOAuthStatus(c, state, completedSession)
						return
					}
				}
				CompleteOAuthSession(state)
				c.JSON(http.StatusOK, gin.H{"status": "ok"})
				return
			default:
				c.JSON(http.StatusOK, gin.H{"status": "wait"})
				return
			}
		}
	}
	c.JSON(http.StatusOK, gin.H{"status": "wait"})
}

func (h *Handler) writeCompletedOAuthStatus(c *gin.Context, state string, session oauthSession) {
	resp := gin.H{"status": "ok"}
	if session.AuthID != "" {
		resp["auth_id"] = session.AuthID
		resp["saved"] = session.Saved
		var adoptedAuth *coreauth.Auth
		var adoptErr string
		if h != nil && h.authManager != nil {
			if candidate, okAuth := h.lookupRuntimeAuthForOAuthOutcome(session.AuthID, session.SavedGrantHash); okAuth && candidate != nil {
				if session.SavedGrantHash != "" {
					if authGrantFingerprint(candidate) == session.SavedGrantHash ||
						candidate.AdoptedGrantHash == session.SavedGrantHash {
						adoptedAuth = candidate
						resolvedID := strings.TrimSpace(candidate.ID)
						idChanged := resolvedID != "" && resolvedID != session.AuthID
						if idChanged {
							session.AuthID = resolvedID
							resp["auth_id"] = resolvedID
						}
						if !session.Adopted || idChanged {
							oauthSessions.MarkAdoptedWithAuthID(state, session.AuthID, candidate.CredentialVersion, candidate.RegistrationEpoch)
							session.Adopted = true
							session.AdoptedVersion = candidate.CredentialVersion
							session.AdoptedEpoch = candidate.RegistrationEpoch
							session.AdoptError = ""
						}
					} else if session.Adopted {
						adoptErr = "Credential was replaced in active runtime after login"
					}
				} else if session.Adopted {
					if (session.AdoptedVersion == 0 && session.AdoptedEpoch == 0) ||
						(candidate.RegistrationEpoch == session.AdoptedEpoch && candidate.CredentialVersion == session.AdoptedVersion) {
						adoptedAuth = candidate
					}
				}
			}
		}
		if adoptErr == "" {
			adoptErr = session.AdoptError
		}
		if adoptedAuth != nil {
			nowUTC := time.Now().UTC()
			resp["adopted"] = true
			resp["recovery_stage"] = adoptedAuth.RecoveryStageAt(nowUTC)
			resp["renewal_state"] = adoptedAuth.RenewalStateAt(nowUTC)
			resp["requires_sign_in"] = adoptedAuth.RequiresSignIn
			resp["inference_verified"] = adoptedAuth.InferenceVerified
			resp["renewal_verified"] = adoptedAuth.RenewalVerified
			resp["quota_blocked"] = adoptedAuth.RecoveryStageAt(nowUTC) == coreauth.RecoveryStageQuotaBlocked
		} else if session.Saved {
			resp["adopted"] = false
			resp["recovery_stage"] = coreauth.RecoveryStageCredentialSaved
			if adoptErr != "" {
				resp["adoption_error"] = adoptErr
			}
		}
		if session.VerifyError != "" {
			resp["verification_error"] = session.VerifyError
		}
	}
	c.JSON(http.StatusOK, resp)
}

func writePluginPollFailureStatus(c *gin.Context, state, message string) {
	errStatus, completed, committing, ok := oauthSessions.FailPendingPoll(state, message)
	if !ok {
		c.JSON(http.StatusOK, gin.H{"status": "error", "error": "unknown or expired state"})
		return
	}
	if completed {
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
		return
	}
	if committing {
		c.JSON(http.StatusOK, gin.H{"status": "wait"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "error", "error": errStatus})
}

func writeNonCommitPluginPollStatus(c *gin.Context, state string, allowPendingWait bool) {
	session, ok := oauthSessions.Get(state)
	if !ok {
		c.JSON(http.StatusOK, gin.H{"status": "error", "error": "unknown or expired state"})
		return
	}
	if session.Completed {
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
		return
	}
	if session.Status != "" {
		c.JSON(http.StatusOK, gin.H{"status": "error", "error": session.Status})
		return
	}
	if session.Committing || session.SIWCCommitting || allowPendingWait {
		c.JSON(http.StatusOK, gin.H{"status": "wait"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "error", "error": "unknown or expired state"})
}

func pluginLoginPollAuths(host *pluginhost.Host, resp pluginapi.AuthLoginPollResponse) []*coreauth.Auth {
	return pluginLoginPollAuthsWithProvider(host, "", resp)
}

func pluginLoginPollAuthsWithProvider(host *pluginhost.Host, provider string, resp pluginapi.AuthLoginPollResponse) []*coreauth.Auth {
	if host == nil {
		return nil
	}
	authDatas := resp.Auths
	if len(authDatas) == 0 {
		authDatas = []pluginapi.AuthData{resp.Auth}
	}
	records := make([]*coreauth.Auth, 0, len(authDatas))
	trimmedSessionProvider := strings.ToLower(strings.TrimSpace(provider))
	for _, authData := range authDatas {
		if strings.TrimSpace(authData.Provider) == "" && trimmedSessionProvider != "" {
			authData.Provider = trimmedSessionProvider
		}
		effectivePortal := trimmedSessionProvider
		hasExplicitHint := false
		for _, key := range []string{"oauth_provider", "portal"} {
			if authData.Attributes != nil {
				if v := strings.ToLower(strings.TrimSpace(authData.Attributes[key])); v != "" {
					effectivePortal = v
					hasExplicitHint = true
					break
				}
			}
			if authData.Metadata != nil {
				if raw, ok := authData.Metadata[key].(string); ok {
					if v := strings.ToLower(strings.TrimSpace(raw)); v != "" {
						effectivePortal = v
						hasExplicitHint = true
						break
					}
				}
			}
		}
		if !hasExplicitHint && ojson.ValidBytes(authData.StorageJSON) {
			for _, key := range []string{"oauth_provider", "portal"} {
				value := ojson.GetBytes(authData.StorageJSON, key)
				if value.Type == ojson.String {
					if hint := strings.ToLower(strings.TrimSpace(value.String())); hint != "" {
						effectivePortal = hint
						hasExplicitHint = true
						break
					}
				}
			}
		}
		isMultiEntry := host.HasMultipleAuthProviders(effectivePortal) || host.HasMultipleAuthProviders(authData.Provider)
		if effectivePortal != "" && (!strings.EqualFold(strings.TrimSpace(authData.Provider), effectivePortal) || hasExplicitHint || isMultiEntry) {
			if authData.Metadata == nil {
				authData.Metadata = make(map[string]any)
			}
			authData.Metadata["oauth_provider"] = effectivePortal
			if authData.Attributes == nil {
				authData.Attributes = make(map[string]string)
			}
			authData.Attributes["oauth_provider"] = effectivePortal
		}
		record := host.AuthDataToCoreAuth(authData, "", "")
		if record == nil {
			return nil
		}
		records = append(records, record)
	}
	return records
}

var authIdentityAccountIDKeys = []string{"account_id", "account_uuid", "sub", "user_id", "user_name"}

func authIdentityEmailAndAccountID(auth *coreauth.Auth) (email string, accountID string) {
	if auth == nil {
		return "", ""
	}
	if auth.Metadata != nil {
		for _, key := range authIdentityAccountIDKeys {
			if raw, ok := auth.Metadata[key].(string); ok {
				if trimmed := strings.TrimSpace(raw); trimmed != "" {
					accountID = trimmed
					break
				}
			}
		}
	}
	if accountID == "" && auth.Attributes != nil {
		for _, key := range authIdentityAccountIDKeys {
			if trimmed := strings.TrimSpace(auth.Attributes[key]); trimmed != "" {
				accountID = trimmed
				break
			}
		}
	}
	email = strings.TrimSpace(authEmail(auth))
	if auth.Storage != nil {
		switch storage := auth.Storage.(type) {
		case *codex.CodexTokenStorage:
			if storage != nil {
				if accountID == "" {
					accountID = strings.TrimSpace(storage.AccountID)
				}
				if email == "" {
					email = strings.TrimSpace(storage.Email)
				}
			}
		case *claude.ClaudeTokenStorage:
			if storage != nil {
				if accountID == "" {
					accountID = strings.TrimSpace(storage.AccountUUID)
				}
				if email == "" {
					email = strings.TrimSpace(storage.Email)
				}
			}
		case *xaiauth.TokenStorage:
			if storage != nil {
				if accountID == "" {
					accountID = strings.TrimSpace(storage.Subject)
				}
				if email == "" {
					email = strings.TrimSpace(storage.Email)
				}
			}
		case *metaauth.MetaTokenStorage:
			if storage != nil && email == "" {
				email = strings.TrimSpace(storage.Email)
			}
		}
	}
	if (accountID == "" || email == "") && auth.Storage != nil {
		if rawer, ok := auth.Storage.(interface{ RawJSON() []byte }); ok {
			if raw := rawer.RawJSON(); len(raw) > 0 {
				var rawMap map[string]any
				if json.Unmarshal(raw, &rawMap) == nil {
					if accountID == "" {
						for _, key := range authIdentityAccountIDKeys {
							if rawAcc, okAcc := rawMap[key].(string); okAcc {
								if trimmed := strings.TrimSpace(rawAcc); trimmed != "" {
									accountID = trimmed
									break
								}
							}
						}
					}
					if email == "" {
						rawEmail, _ := rawMap["email"].(string)
						email = strings.TrimSpace(rawEmail)
					}
				}
			}
		}
	}
	return email, accountID
}

func authIdentityOrganizationID(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	if auth.Metadata != nil {
		if raw, ok := auth.Metadata["organization_uuid"].(string); ok {
			if trimmed := strings.TrimSpace(raw); trimmed != "" {
				return trimmed
			}
		}
	}
	if auth.Attributes != nil {
		if trimmed := strings.TrimSpace(auth.Attributes["organization_uuid"]); trimmed != "" {
			return trimmed
		}
	}
	if storage, ok := auth.Storage.(*claude.ClaudeTokenStorage); ok && storage != nil {
		if trimmed := strings.TrimSpace(storage.OrganizationUUID); trimmed != "" {
			return trimmed
		}
	}
	if auth.Storage != nil {
		if rawer, ok := auth.Storage.(interface{ RawJSON() []byte }); ok {
			if raw := rawer.RawJSON(); len(raw) > 0 {
				var rawMap map[string]any
				if json.Unmarshal(raw, &rawMap) == nil {
					if rawOrg, okOrg := rawMap["organization_uuid"].(string); okOrg {
						if trimmed := strings.TrimSpace(rawOrg); trimmed != "" {
							return trimmed
						}
					}
				}
			}
		}
	}
	return ""
}

func applyPluginOAuthRecoveryTarget(target oauthRecoveryTarget, provider string, records []*coreauth.Auth) bool {
	if len(records) != 1 || records[0] == nil {
		return false
	}
	record := records[0]
	if !applyOAuthRecoveryTargetToRecord(target, record) {
		return false
	}
	if trimmedProvider := strings.ToLower(strings.TrimSpace(provider)); trimmedProvider != "" {
		if record.Metadata == nil {
			record.Metadata = make(map[string]any)
		}
		record.Metadata["oauth_provider"] = trimmedProvider
		record.Attributes["oauth_provider"] = trimmedProvider
		if setter, ok := record.Storage.(interface{ SetMetadata(map[string]any) }); ok {
			setter.SetMetadata(record.Metadata)
		}
	}
	return true
}

type savedPluginRecordRollback struct {
	savedPath          string
	diskPath           string
	existedOnDisk      bool
	prevDiskBytes      []byte
	savedDiskBytes     []byte
	hadRuntimeAuth     bool
	hadRecordIDAuth    bool
	hadFileDerivedAuth bool
	prevAuth           *coreauth.Auth
	record             *coreauth.Auth
}

func (h *Handler) candidatePluginRecordPath(record *coreauth.Auth) string {
	if h == nil || record == nil {
		return ""
	}
	if record.Attributes != nil {
		if p := strings.TrimSpace(record.Attributes[coreauth.AttributePath]); p != "" {
			return p
		}
	}
	name := coreauth.EnsureAuthJSONFileName(firstNonEmpty(strings.TrimSpace(record.FileName), strings.TrimSpace(record.ID)))
	if name == "" {
		return ""
	}
	if filepath.IsAbs(name) {
		return name
	}
	if cfg := h.configSnapshot(); cfg != nil && strings.TrimSpace(cfg.AuthDir) != "" {
		return filepath.Join(cfg.AuthDir, name)
	}
	return ""
}

func (h *Handler) savePluginLoginRecords(ctx context.Context, records []*coreauth.Auth) error {
	if h != nil {
		h.pluginLoginSaveMu.Lock()
		defer h.pluginLoginSaveMu.Unlock()
	}
	rollbacks := make([]savedPluginRecordRollback, 0, len(records))
	for _, record := range records {
		var rb savedPluginRecordRollback
		candidatePath := h.candidatePluginRecordPath(record)
		if candidatePath != "" {
			prevBytes, errRead := os.ReadFile(candidatePath)
			if errRead == nil {
				rb.existedOnDisk = true
				rb.prevDiskBytes = prevBytes
			} else if !os.IsNotExist(errRead) {
				h.rollbackSavedPluginLoginRecords(ctx, rollbacks)
				return fmt.Errorf("read existing auth file %s: %w", candidatePath, errRead)
			}
		}
		if h != nil && h.authManager != nil && record != nil {
			if recID := strings.TrimSpace(record.ID); recID != "" {
				if _, ok := h.authManager.GetByID(recID); ok {
					rb.hadRecordIDAuth = true
				}
			}
			if fileID := h.authIDForPath(candidatePath); fileID != "" {
				if _, ok := h.authManager.GetByID(fileID); ok {
					rb.hadFileDerivedAuth = true
				}
			}
			for _, candidateID := range []string{strings.TrimSpace(record.ID), h.authIDForPath(candidatePath)} {
				if candidateID == "" {
					continue
				}
				if existing, ok := h.authManager.GetByID(candidateID); ok && existing != nil {
					rb.hadRuntimeAuth = true
					rb.prevAuth = existing.Clone()
					break
				}
			}
		}
		savedPath, errSave := h.saveTokenRecord(ctx, record)
		rb.savedPath = strings.TrimSpace(savedPath)
		rb.diskPath = firstNonEmpty(rb.savedPath, candidatePath)
		rb.record = record
		if record != nil && record.Storage != nil {
			if rawer, ok := record.Storage.(interface{ RawJSON() []byte }); ok {
				rb.savedDiskBytes = rawer.RawJSON()
			}
		}
		if rb.savedPath != "" || rb.existedOnDisk || rb.hadRuntimeAuth {
			rollbacks = append(rollbacks, rb)
		}
		if errSave != nil {
			h.rollbackSavedPluginLoginRecords(ctx, rollbacks)
			return errSave
		}
	}
	return nil
}

func jsonPayloadsEqualOrBytesEqual(left, right []byte) bool {
	if strings.TrimSpace(string(left)) == strings.TrimSpace(string(right)) {
		return true
	}
	var leftVal, rightVal any
	if json.Unmarshal(left, &leftVal) != nil || json.Unmarshal(right, &rightVal) != nil {
		return false
	}
	return reflect.DeepEqual(leftVal, rightVal)
}

var errPluginRollbackSuperseded = errors.New("plugin login rollback superseded")

const maxPluginRollbackSymlinkDepth = 40

func splitRawPathParentAndBase(rawPath string) (parent, base string, ok bool) {
	if rawPath == "" || os.IsPathSeparator(rawPath[len(rawPath)-1]) {
		return "", "", false
	}
	volLen := len(filepath.VolumeName(rawPath))
	sepIdx := -1
	for i := len(rawPath) - 1; i >= volLen; i-- {
		if os.IsPathSeparator(rawPath[i]) {
			sepIdx = i
			break
		}
	}
	if sepIdx < volLen {
		base = rawPath[volLen:]
		if base == "" || base == "." || base == ".." {
			return "", "", false
		}
		if volLen > 0 {
			return rawPath[:volLen] + ".", base, true
		}
		return ".", base, true
	}
	base = rawPath[sepIdx+1:]
	if base == "" || base == "." || base == ".." {
		return "", "", false
	}
	return rawPath[:sepIdx+1], base, true
}

func resolveParentThenJoinBase(baseDir, rawPath string) (string, error) {
	rawParent, base, ok := splitRawPathParentAndBase(rawPath)
	if !ok {
		return "", fmt.Errorf("invalid rollback target path %q", rawPath)
	}
	candidateParent := rawParent
	if !filepath.IsAbs(rawPath) && len(filepath.VolumeName(rawPath)) == 0 && !os.IsPathSeparator(rawPath[0]) {
		if baseDir == "" {
			baseDir = "."
		}
		if rawParent == "." {
			candidateParent = baseDir
		} else if os.IsPathSeparator(baseDir[len(baseDir)-1]) {
			candidateParent = baseDir + rawParent
		} else {
			candidateParent = baseDir + string(os.PathSeparator) + rawParent
		}
	}
	resolvedParent, errParent := filepath.EvalSymlinks(candidateParent)
	if errParent != nil {
		return "", errParent
	}
	parentInfo, errStat := os.Stat(resolvedParent)
	if errStat != nil {
		return "", errStat
	}
	if !parentInfo.IsDir() {
		return "", fmt.Errorf("parent path %q is not a directory", resolvedParent)
	}
	return filepath.Join(resolvedParent, base), nil
}

func resolvePluginRollbackTargetPath(diskPath string) (string, error) {
	info, errLstat := os.Lstat(diskPath)
	if errLstat != nil {
		if os.IsNotExist(errLstat) {
			if resolved, errParent := resolveParentThenJoinBase("", diskPath); errParent == nil {
				return resolved, nil
			}
			return diskPath, nil
		}
		return "", errLstat
	}
	if info.Mode()&os.ModeSymlink == 0 {
		if resolved, errParent := resolveParentThenJoinBase("", diskPath); errParent == nil {
			return resolved, nil
		}
		return diskPath, nil
	}
	resolved, errEval := filepath.EvalSymlinks(diskPath)
	if errEval == nil {
		return resolved, nil
	}
	if !os.IsNotExist(errEval) {
		return "", errEval
	}

	current, errInit := resolveParentThenJoinBase("", diskPath)
	if errInit != nil {
		return "", errInit
	}
	for depth := 0; depth < maxPluginRollbackSymlinkDepth; depth++ {
		stepInfo, errStep := os.Lstat(current)
		if errStep != nil {
			if os.IsNotExist(errStep) {
				return current, nil
			}
			return "", errStep
		}
		if stepInfo.Mode()&os.ModeSymlink == 0 {
			return current, nil
		}
		linkTarget, errReadlink := os.Readlink(current)
		if errReadlink != nil {
			return "", errReadlink
		}
		nextPath, errNext := resolveParentThenJoinBase(filepath.Dir(current), linkTarget)
		if errNext != nil {
			return "", errNext
		}
		current = nextPath
	}
	return "", fmt.Errorf("too many symbolic links resolving %s", diskPath)
}

func (h *Handler) restoreOverwrittenPluginRecord(ctx context.Context, rb savedPluginRecordRollback, diskPath string) {
	diskPath = strings.TrimSpace(diskPath)
	if diskPath != "" && len(rb.prevDiskBytes) > 0 {
		targetPath, errResolve := resolvePluginRollbackTargetPath(diskPath)
		if errResolve != nil {
			log.WithError(errResolve).WithField("path", diskPath).Warn("failed to restore overwritten plugin auth token")
		} else if errWrite := misc.WriteFileAtomic(targetPath, rb.prevDiskBytes, 0o600); errWrite != nil {
			log.WithError(errWrite).WithField("path", diskPath).Warn("failed to restore overwritten plugin auth token")
		}
	}
	if h == nil || (rb.prevAuth == nil && len(rb.prevDiskBytes) == 0) {
		return
	}
	store := h.tokenStoreWithBaseDir()
	if store == nil {
		return
	}
	if _, isFileStore := store.(*sdkAuth.FileTokenStore); isFileStore && diskPath != "" && len(rb.prevDiskBytes) > 0 {
		return
	}
	var diskMeta map[string]any
	if len(rb.prevDiskBytes) > 0 {
		_ = json.Unmarshal(rb.prevDiskBytes, &diskMeta)
	}
	var restoreRecord *coreauth.Auth
	if rb.prevAuth != nil {
		restoreRecord = rb.prevAuth.Clone()
		if len(diskMeta) > 0 {
			restoreRecord.Metadata = diskMeta
		}
	} else {
		provider := ""
		if diskMeta != nil {
			provider, _ = diskMeta["type"].(string)
		}
		if provider == "" && rb.record != nil {
			provider = rb.record.Provider
		}
		fileName := filepath.Base(diskPath)
		id := h.authIDForPath(diskPath)
		if rb.record != nil {
			if fileName == "" || fileName == "." {
				fileName = rb.record.FileName
			}
			if id == "" {
				id = rb.record.ID
			}
		}
		restoreRecord = &coreauth.Auth{
			ID:       firstNonEmpty(id, fileName),
			FileName: fileName,
			Provider: provider,
			Metadata: diskMeta,
			Attributes: map[string]string{
				coreauth.AttributePath: diskPath,
			},
		}
	}
	if len(diskMeta) > 0 {
		if disabled, ok := diskMeta["disabled"].(bool); ok {
			restoreRecord.Disabled = disabled
			if disabled {
				restoreRecord.Status = coreauth.StatusDisabled
			} else if restoreRecord.Status == coreauth.StatusDisabled {
				restoreRecord.Status = coreauth.StatusActive
			}
		}
	}
	if host := h.pluginHostSnapshot(); len(rb.prevDiskBytes) > 0 && host != nil {
		if restored := host.AuthDataToCoreAuth(pluginapi.AuthData{
			Provider:    restoreRecord.Provider,
			ID:          restoreRecord.ID,
			FileName:    restoreRecord.FileName,
			Label:       restoreRecord.Label,
			Prefix:      restoreRecord.Prefix,
			ProxyURL:    restoreRecord.ProxyURL,
			Disabled:    restoreRecord.Disabled,
			StorageJSON: rb.prevDiskBytes,
			Metadata:    restoreRecord.Metadata,
			Attributes:  restoreRecord.Attributes,
		}, diskPath, restoreRecord.FileName); restored != nil {
			restoreRecord.Storage = restored.Storage
		}
	}
	if _, errRestore := store.Save(ctx, restoreRecord); errRestore != nil {
		log.WithError(errRestore).WithField("path", diskPath).Warn("failed to restore overwritten plugin auth token in store")
	}
}

func (h *Handler) rollbackSavedPluginLoginRecords(ctx context.Context, rollbacks []savedPluginRecordRollback) {
	for i := len(rollbacks) - 1; i >= 0; i-- {
		rb := rollbacks[i]
		diskPath := strings.TrimSpace(rb.diskPath)
		savedPath := strings.TrimSpace(rb.savedPath)
		if rb.hadRuntimeAuth && rb.prevAuth != nil && h != nil && h.authManager != nil {
			_, _, errModify := h.authManager.Modify(coreauth.WithSkipPersist(ctx), rb.prevAuth.ID, 0, func(current *coreauth.Auth) error {
				currFP := authGrantFingerprint(current)
				if currFP != "" && currFP != authGrantFingerprint(rb.record) && currFP != authGrantFingerprint(rb.prevAuth) {
					return errPluginRollbackSuperseded
				}
				if rb.existedOnDisk && diskPath != "" {
					currentBytes, errRead := os.ReadFile(diskPath)
					if errRead != nil {
						return errPluginRollbackSuperseded
					}
					matchesSaved := len(rb.savedDiskBytes) == 0 || jsonPayloadsEqualOrBytesEqual(currentBytes, rb.savedDiskBytes)
					if !matchesSaved && !jsonPayloadsEqualOrBytesEqual(currentBytes, rb.prevDiskBytes) {
						return errPluginRollbackSuperseded
					}
					if matchesSaved {
						h.restoreOverwrittenPluginRecord(ctx, rb, diskPath)
					}
				} else if savedPath != "" {
					if diskPath != "" {
						if currentBytes, errRead := os.ReadFile(diskPath); errRead == nil && len(rb.savedDiskBytes) > 0 && !jsonPayloadsEqualOrBytesEqual(currentBytes, rb.savedDiskBytes) {
							return errPluginRollbackSuperseded
						}
					}
					h.restoreOverwrittenPluginRecord(ctx, rb, diskPath)
				}
				*current = *rb.prevAuth.Clone()
				return nil
			})
			if !errors.Is(errModify, errPluginRollbackSuperseded) {
				removeNewID := func(extraID string) {
					if extraID == "" || extraID == rb.prevAuth.ID {
						return
					}
					_ = h.authManager.RemoveIf(ctx, extraID, func(current *coreauth.Auth) bool {
						if current == nil {
							return false
						}
						currFP := authGrantFingerprint(current)
						return currFP == "" || currFP == authGrantFingerprint(rb.record)
					})
				}
				if !rb.hadFileDerivedAuth {
					removeNewID(h.authIDForPath(savedPath))
				}
				if !rb.hadRecordIDAuth && rb.record != nil {
					removeNewID(strings.TrimSpace(rb.record.ID))
				}
			}
			continue
		}

		if !rb.hadRuntimeAuth && h != nil && h.authManager != nil && rb.record != nil {
			primaryID := firstNonEmpty(h.authIDForPath(savedPath), strings.TrimSpace(rb.record.ID))
			if primaryID != "" {
				superseded := false
				diskHandled := false
				removeMatching := func(current *coreauth.Auth) bool {
					if current != nil {
						currFP := authGrantFingerprint(current)
						if currFP != "" && currFP != authGrantFingerprint(rb.record) {
							superseded = true
							return false
						}
					}
					if !diskHandled {
						if rb.existedOnDisk && diskPath != "" {
							if currentBytes, errRead := os.ReadFile(diskPath); errRead == nil {
								matchesSaved := len(rb.savedDiskBytes) == 0 || jsonPayloadsEqualOrBytesEqual(currentBytes, rb.savedDiskBytes)
								if !matchesSaved && !jsonPayloadsEqualOrBytesEqual(currentBytes, rb.prevDiskBytes) {
									superseded = true
									return false
								}
								if matchesSaved {
									h.restoreOverwrittenPluginRecord(ctx, rb, diskPath)
								}
							}
						} else if savedPath != "" {
							if diskPath != "" {
								if currentBytes, errRead := os.ReadFile(diskPath); errRead == nil && len(rb.savedDiskBytes) > 0 && !jsonPayloadsEqualOrBytesEqual(currentBytes, rb.savedDiskBytes) {
									superseded = true
									return false
								}
							}
							if errDelete := h.deleteTokenRecord(ctx, savedPath); errDelete != nil {
								log.WithError(errDelete).WithField("path", savedPath).Warn("failed to roll back plugin auth token")
							}
						}
						diskHandled = true
					}
					return current != nil
				}
				_ = h.authManager.RemoveIf(ctx, primaryID, removeMatching)
				if !superseded {
					if altID := strings.TrimSpace(rb.record.ID); altID != "" && altID != primaryID {
						_ = h.authManager.RemoveIf(ctx, altID, removeMatching)
					}
				}
				continue
			}
		}

		diskSuperseded := false
		if rb.existedOnDisk && diskPath != "" {
			currentBytes, errRead := os.ReadFile(diskPath)
			if errRead == nil {
				matchesSaved := len(rb.savedDiskBytes) == 0 || jsonPayloadsEqualOrBytesEqual(currentBytes, rb.savedDiskBytes)
				if !matchesSaved {
					if !jsonPayloadsEqualOrBytesEqual(currentBytes, rb.prevDiskBytes) {
						diskSuperseded = true
					}
				} else {
					h.restoreOverwrittenPluginRecord(ctx, rb, diskPath)
				}
			}
		} else if savedPath != "" {
			if diskPath != "" {
				if currentBytes, errRead := os.ReadFile(diskPath); errRead == nil && len(rb.savedDiskBytes) > 0 && !jsonPayloadsEqualOrBytesEqual(currentBytes, rb.savedDiskBytes) {
					diskSuperseded = true
				}
			}
			if !diskSuperseded {
				if errDelete := h.deleteTokenRecord(ctx, savedPath); errDelete != nil {
					log.WithError(errDelete).WithField("path", savedPath).Warn("failed to roll back plugin auth token")
				}
			}
		}
		if !diskSuperseded && !rb.hadRuntimeAuth && savedPath != "" {
			h.removeAuthsForPath(ctx, savedPath, savedPath)
		}
	}
}

// RequestGoogleUltraToken initiates the Google AI Ultra OAuth flow with PKCE and RFC 9449 DPoP.
func (h *Handler) RequestGoogleUltraToken(c *gin.Context) {
	ctx := context.Background()
	ctx = PopulateAuthContext(ctx, c)

	fmt.Println("Initializing Google AI Ultra authentication...")

	sessionProxyURL := oauthSessionProxyURLFromContext(c)
	cfg := h.oauthConfigWithProxy(sessionProxyURL)
	state, errState := misc.GenerateRandomState()
	if errState != nil {
		log.Errorf("Failed to generate state parameter: %v", errState)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate state parameter"})
		return
	}
	login, errLogin := sdkAuth.BeginBrowserLogin(ctx, cfg, "google-ultra", state, cfg != nil && googleultra.ShouldForceReconsent(cfg.AuthDir))
	if errLogin != nil {
		if errors.Is(errLogin, sdkAuth.ErrLoginNotConfigured) {
			c.JSON(http.StatusBadRequest, gin.H{"status": "error", "error": errLogin.Error()})
		} else {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate authorization URL"})
		}
		return
	}
	RegisterOAuthSessionWithProxy(state, "google-ultra", sessionProxyURL)
	respPayload := gin.H{"status": "ok", "url": login.URL, "state": state, "expires_in": int(login.Lifetime.Seconds())}
	bindOAuthSessionTarget(c, state, respPayload)

	isWebUI := isWebUIRequest(c)
	var forwarder *callbackForwarder
	if isWebUI {
		targetURL, errTarget := h.managementCallbackURL("/google-ultra/callback")
		if errTarget != nil {
			CancelOAuthSession(state)
			log.WithError(errTarget).Error("failed to compute google-ultra callback target")
			c.JSON(http.StatusInternalServerError, gin.H{"error": "callback server unavailable"})
			return
		}
		var errStart error
		if forwarder, errStart = startCallbackForwarder(googleultra.CallbackPort, "google-ultra", targetURL); errStart != nil {
			CancelOAuthSession(state)
			log.WithError(errStart).Error("failed to start google-ultra callback forwarder")
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to start callback server"})
			return
		}
	}

	go func() {
		if isWebUI {
			defer stopCallbackForwarderInstance(googleultra.CallbackPort, forwarder)
		}

		waitFile := filepath.Join(cfg.AuthDir, fmt.Sprintf(".oauth-google-ultra-%s.oauth", state))
		defer func() {
			if errRemove := os.Remove(waitFile); errRemove != nil && !errors.Is(errRemove, os.ErrNotExist) {
				log.Warn("Failed to clean up Google AI Ultra OAuth callback file")
			}
		}()

		deadline := time.Now().Add(login.Lifetime)
		var authCode string
		for {
			if !IsOAuthSessionPending(state, "google-ultra") {
				return
			}
			if time.Now().After(deadline) {
				log.Error("google-ultra oauth flow timed out")
				SetOAuthSessionError(state, "OAuth flow timed out")
				return
			}
			if data, errReadFile := os.ReadFile(waitFile); errReadFile == nil {
				var payload map[string]string
				_ = json.Unmarshal(data, &payload)
				_ = os.Remove(waitFile)
				if errStr := strings.TrimSpace(payload["error"]); errStr != "" {
					SetOAuthSessionError(state, "Authentication failed")
					return
				}
				if payloadState := strings.TrimSpace(payload["state"]); payloadState != "" && payloadState != state {
					log.Errorf("google-ultra authentication failed: state mismatch")
					SetOAuthSessionError(state, "Authentication failed: state mismatch")
					return
				}
				authCode = strings.TrimSpace(payload["code"])
				if authCode == "" {
					log.Error("google-ultra authentication failed: code not found")
					SetOAuthSessionError(state, "Authentication failed: code not found")
					return
				}
				break
			}
			time.Sleep(500 * time.Millisecond)
		}

		record, errExchange := sdkAuth.CompleteBrowserLogin(ctx, cfg, login.SessionProvider, state, authCode, login.SessionData, nil)
		if errExchange != nil {
			if errors.Is(errExchange, googleultra.ErrScopeMissing) || errors.Is(errExchange, googleultra.ErrMissingRefreshToken) {
				googleultra.MarkReconsentRequired(cfg.AuthDir)
			}
			log.Error("google-ultra token exchange failed")
			SetOAuthSessionError(state, "Failed to exchange token")
			return
		}
		googleultra.ClearReconsentRequired(cfg.AuthDir)

		if _, okSaved := h.commitAndCompleteBuiltinOAuthSession(ctx, state, "google-ultra", sessionProxyURL, record, "Failed to save token to file", false); okSaved {
			fmt.Println("Google AI Ultra authentication successful")
		}
	}()

	c.JSON(http.StatusOK, respPayload)
}

// PopulateAuthContext extracts request info and adds it to the context
func PopulateAuthContext(ctx context.Context, c *gin.Context) context.Context {
	info := &coreauth.RequestInfo{
		Query:   c.Request.URL.Query(),
		Headers: c.Request.Header,
	}
	return coreauth.WithRequestInfo(ctx, info)
}
