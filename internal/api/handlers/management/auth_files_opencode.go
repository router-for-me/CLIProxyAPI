package management

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	opencodeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/opencode"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	log "github.com/sirupsen/logrus"
)

type openCodeOAuthService interface {
	StartDeviceFlow(ctx context.Context, server string) (*opencodeauth.DeviceCodeResponse, error)
	WaitForAuthorization(ctx context.Context, server string, deviceCode *opencodeauth.DeviceCodeResponse, explicitOrgID string) (*opencodeauth.AuthBundle, error)
}

var newOpenCodeOAuthService = func(cfg *config.Config, proxyURL string) openCodeOAuthService {
	return opencodeauth.NewOpenCodeAuthWithProxyURL(cfg, proxyURL)
}

// RequestOpenCodeToken starts the device OAuth flow for OpenCode.
func (h *Handler) RequestOpenCodeToken(c *gin.Context) {
	ctx := PopulateAuthContext(context.Background(), c)
	sessionProxyURL := oauthSessionProxyURLFromContext(c)
	cfg := h.oauthConfigWithProxy(sessionProxyURL)
	extra := oauthSessionExtraMetadataFromContext(c)

	queryServerRaw := strings.TrimSpace(c.Query("server"))
	explicitServer := ""
	if queryServerRaw != "" {
		normalized, errNormalize := opencodeauth.NormalizeServer(queryServerRaw)
		if errNormalize != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid server"})
			return
		}
		explicitServer = normalized
	}
	if rawServer, exists := extra["server"]; exists {
		value, okString := rawServer.(string)
		if !okString {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid server"})
			return
		}
		bodyServerRaw := strings.TrimSpace(value)
		if bodyServerRaw != "" {
			normalized, errNormalize := opencodeauth.NormalizeServer(bodyServerRaw)
			if errNormalize != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid server"})
				return
			}
			if explicitServer != "" && explicitServer != normalized {
				c.JSON(http.StatusBadRequest, gin.H{"error": "conflicting server parameter"})
				return
			}
			explicitServer = normalized
		}
	}
	target, hasTarget := oauthSessionTargetFromContext(c)
	targetServer := ""
	if hasTarget {
		targetServer = strings.TrimSpace(target.Server)
		if targetServer != "" {
			normalized, errNormalize := opencodeauth.NormalizeServer(targetServer)
			if errNormalize != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid server"})
				return
			}
			targetServer = normalized
		} else if targetAuth, okAuth := h.lookupAuthFile(target.AuthID, ""); okAuth && targetAuth != nil {
			resolved, errResolve := sdkAuth.ResolveOpenCodeServer(targetAuth)
			if errResolve != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid server"})
				return
			}
			targetServer = resolved
		}
	}
	if explicitServer != "" && targetServer != "" && explicitServer != targetServer {
		c.JSON(http.StatusBadRequest, gin.H{"error": "conflicting server parameter"})
		return
	}
	serverRaw := explicitServer
	if serverRaw == "" {
		serverRaw = targetServer
	}
	server, errServer := opencodeauth.NormalizeServer(serverRaw)
	if errServer != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid server"})
		return
	}
	explicitOrgID := strings.TrimSpace(c.Query("org_id"))
	if rawOrg, exists := extra["org_id"]; exists {
		value, okString := rawOrg.(string)
		if !okString {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid org_id"})
			return
		}
		bodyOrgID := strings.TrimSpace(value)
		if bodyOrgID != "" {
			if explicitOrgID != "" && explicitOrgID != bodyOrgID {
				c.JSON(http.StatusBadRequest, gin.H{"error": "conflicting org_id parameter"})
				return
			}
			explicitOrgID = bodyOrgID
		}
	}
	if hasTarget {
		targetOrgID := strings.TrimSpace(target.OrganizationID)
		if explicitOrgID != "" && explicitOrgID != targetOrgID {
			c.JSON(http.StatusBadRequest, gin.H{"error": "conflicting org_id parameter"})
			return
		}
		if explicitOrgID == "" {
			explicitOrgID = targetOrgID
		}
	}
	fmt.Println("Initializing OpenCode authentication...")
	state, errState := misc.GenerateRandomState()
	if errState != nil {
		log.Errorf("Failed to generate state parameter: %v", errState)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate state parameter"})
		return
	}
	authSvc := newOpenCodeOAuthService(cfg, sessionProxyURL)
	deviceFlow, errStart := authSvc.StartDeviceFlow(ctx, server)
	if errStart != nil {
		log.Errorf("Failed to start OpenCode authentication: %s", redactSessionProxyInString(errStart.Error(), sessionProxyURL))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to start authentication"})
		return
	}
	if deviceFlow.ExpiresIn > 0 {
		deviceFlow.ExpiresIn = min(deviceFlow.ExpiresIn, int(oauthSessionTTL/time.Second))
	}
	authURL := strings.TrimSpace(deviceFlow.VerificationURIComplete)
	if authURL == "" {
		authURL = strings.TrimSpace(deviceFlow.VerificationURI)
	}
	RegisterOAuthSessionWithProxy(state, opencodeauth.ProviderID, sessionProxyURL)
	response := gin.H{
		"status": "ok",
		"url":    authURL,
		"state":  state,
		"flow":   "device",
	}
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
		go watchOAuthSessionCancel(pollCtx, cancelPoll, state, opencodeauth.ProviderID)
		fmt.Println("Waiting for OpenCode authentication...")
		bundle, errWait := authSvc.WaitForAuthorization(pollCtx, server, deviceFlow, explicitOrgID)
		if errWait != nil {
			if !IsOAuthSessionPending(state, opencodeauth.ProviderID) {
				return
			}
			SetOAuthSessionError(state, redactSessionProxyInString(oauthSessionErrorWithCause("Authentication failed", errWait), sessionProxyURL))
			fmt.Printf("OpenCode authentication failed: %s\n", redactSessionProxyInString(errWait.Error(), sessionProxyURL))
			return
		}
		if !IsOAuthSessionPending(state, opencodeauth.ProviderID) {
			return
		}
		record, errBuild := sdkAuth.BuildOpenCodeLoginRecord(bundle)
		if errBuild != nil {
			SetOAuthSessionError(state, redactSessionProxyInString(oauthSessionErrorWithCause("Failed to build credential record", errBuild), sessionProxyURL))
			return
		}
		savedPath, okSaved := h.commitAndCompleteBuiltinOAuthSession(ctx, state, opencodeauth.ProviderID, sessionProxyURL, record, "Failed to save authentication tokens", false)
		if !okSaved {
			return
		}
		fmt.Printf("Authentication successful! Token saved to %s\n", savedPath)
	}()
	c.JSON(http.StatusOK, response)
}
