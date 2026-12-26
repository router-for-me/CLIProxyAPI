package management

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	opencodeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/opencode"
	xaiauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/xai"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
	log "github.com/sirupsen/logrus"
)

const defaultAPICallTimeout = 60 * time.Second

var antigravityOAuthTokenURL = "https://oauth2.googleapis.com/token"

type apiCallRequest struct {
	AuthIndexSnake  *string           `json:"auth_index"`
	AuthIndexCamel  *string           `json:"authIndex"`
	AuthIndexPascal *string           `json:"AuthIndex"`
	Method          string            `json:"method"`
	URL             string            `json:"url"`
	ProxyURL        string            `json:"proxy_url"`
	Header          map[string]string `json:"header"`
	Data            string            `json:"data"`
}

type apiCallResponse struct {
	StatusCode int                 `json:"status_code"`
	Header     map[string][]string `json:"header"`
	Body       string              `json:"body"`
}

// APICall makes a generic HTTP request on behalf of the management API caller.
// It is protected by the management middleware.
//
// Endpoint:
//
//	POST /v0/management/api-call
//
// Authentication:
//
//	Same as other management APIs (requires a management key and remote-management rules).
//	You can provide the key via:
//	- Authorization: Bearer <key>
//	- X-Management-Key: <key>
//
// Request JSON:
//   - auth_index / authIndex / AuthIndex (optional):
//     The credential "auth_index" from GET /v0/management/auth-files (or other endpoints returning it).
//     If omitted, credential-specific proxy selection is skipped.
//     If "$TOKEN$" is present and the credential or token cannot be resolved, the request fails with HTTP 400.
//   - method (required): HTTP method, e.g. GET, POST, PUT, PATCH, DELETE.
//   - url (required): Absolute URL including scheme and host, e.g. "https://api.example.com/v1/ping".
//   - proxy_url (optional): Proxy used for this request. Supports HTTP, HTTPS, SOCKS5, SOCKS5H,
//     and "direct"/"none" to explicitly bypass proxies. When set, credential and global proxies are ignored.
//   - header (optional): Request headers map.
//     Supports magic variable "$TOKEN$" which is replaced using the selected credential:
//     1) metadata.access_token
//     2) attributes.api_key
//     3) metadata.token / metadata.id_token / metadata.cookie
//     Example: {"Authorization":"Bearer $TOKEN$"}.
//     Note: if you need to override the HTTP Host header, set header["Host"].
//   - data (optional): Raw request body as string (useful for POST/PUT/PATCH).
//
// Proxy selection (highest priority first):
//  1. Request proxy_url (when set, lower-priority proxy settings are ignored)
//  2. Selected credential proxy_url
//  3. Global config proxy-url
//  4. Direct connect (environment proxies are not used)
//
// Response JSON (returned with HTTP 200 when the APICall itself succeeds):
//   - status_code: Upstream HTTP status code.
//   - header: Upstream response headers.
//   - body: Upstream response body as string.
//
// Example:
//
//	curl -sS -X POST "http://127.0.0.1:8317/v0/management/api-call" \
//	  -H "Authorization: Bearer <MANAGEMENT_KEY>" \
//	  -H "Content-Type: application/json" \
//	  -d '{"auth_index":"<AUTH_INDEX>","method":"GET","url":"https://api.example.com/v1/ping","header":{"Authorization":"Bearer $TOKEN$"}}'
//
//	curl -sS -X POST "http://127.0.0.1:8317/v0/management/api-call" \
//	  -H "Authorization: Bearer 831227" \
//	  -H "Content-Type: application/json" \
//	  -d '{"auth_index":"<AUTH_INDEX>","method":"POST","url":"https://api.example.com/v1/fetchAvailableModels","header":{"Authorization":"Bearer $TOKEN$","Content-Type":"application/json","User-Agent":"cliproxyapi"},"data":"{}"}'
func (h *Handler) APICall(c *gin.Context) {
	h.apiCallWithOptions(c, false)
}

// APICallV8 adds OpenCode request validation and no-redirect handling on the v8 route.
func (h *Handler) APICallV8(c *gin.Context) {
	h.apiCallWithOptions(c, true)
}

func (h *Handler) apiCallWithOptions(c *gin.Context, v8OpenCode bool) {
	var body apiCallRequest
	if errBindJSON := c.ShouldBindJSON(&body); errBindJSON != nil {
		c.JSON(clienterror.HTTPStatusFromErrorOr(errBindJSON, http.StatusBadRequest), gin.H{"error": "invalid body"})
		return
	}

	method := strings.ToUpper(strings.TrimSpace(body.Method))
	if method == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "missing method"})
		return
	}

	urlStr := strings.TrimSpace(body.URL)
	if urlStr == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "missing url"})
		return
	}
	parsedURL, errParseURL := url.Parse(urlStr)
	if errParseURL != nil || parsedURL.Scheme == "" || parsedURL.Host == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid url"})
		return
	}

	requestProxyURL := strings.TrimSpace(body.ProxyURL)
	if requestProxyURL != "" {
		if _, errParseProxy := proxyutil.Parse(requestProxyURL); errParseProxy != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid proxy_url"})
			return
		}
	}

	authIndex := firstNonEmptyString(body.AuthIndexSnake, body.AuthIndexCamel, body.AuthIndexPascal)
	auth := h.authByIndex(authIndex)

	reqHeaders := body.Header
	if reqHeaders == nil {
		reqHeaders = map[string]string{}
	}

	// /v0/management is deprecated and frozen to legacy Consumer OAuth semantics;
	// Unified OAuth refresh and automatic Account-Track injection apply to /v8/management only.
	isV8 := c.GetBool(ConfigV8ContextKey)
	openCodeAuth := v8OpenCode && auth != nil && strings.EqualFold(strings.TrimSpace(auth.Provider), opencodeauth.ProviderID)
	if openCodeAuth {
		if errValidate := validateOpenCodeAPICall(auth, parsedURL, urlStr, reqHeaders, body.Data); errValidate != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": errValidate.Error()})
			return
		}
	}

	var hostOverride string
	var token string
	var tokenResolved bool
	var tokenErr error
	var validationErr error

	resolveToken := func() error {
		if !tokenResolved {
			if openCodeAuth {
				var prepared *coreauth.Auth
				token, prepared, tokenErr = h.resolveOpenCodeToken(c.Request.Context(), auth, requestProxyURL)
				if tokenErr == nil && prepared != nil {
					if errValidate := validateOpenCodeAPICall(prepared, parsedURL, urlStr, reqHeaders, body.Data); errValidate != nil {
						token = ""
						validationErr = errValidate
					}
				}
			} else {
				token, tokenErr = h.resolveTokenForAuthWithOptions(c.Request.Context(), auth, requestProxyURL, isV8)
			}
			tokenResolved = true
		}
		if token == "" {
			if validationErr != nil {
				return validationErr
			}
			if tokenErr != nil {
				return errors.New("auth token refresh failed")
			}
			if authIndex != "" && auth == nil {
				return errors.New("auth credential not found for auth_index")
			}
			return errors.New("auth token not found")
		}
		return nil
	}

	for key, value := range reqHeaders {
		if !strings.Contains(value, "$TOKEN$") {
			continue
		}
		if errToken := resolveToken(); errToken != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": errToken.Error()})
			return
		}
		reqHeaders[key] = strings.ReplaceAll(value, "$TOKEN$", token)
	}

	if strings.Contains(body.Data, "$TOKEN$") {
		if errToken := resolveToken(); errToken != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": errToken.Error()})
			return
		}
		replacement := token
		if json.Valid([]byte(body.Data)) && strings.ContainsAny(token, "\"\\\r\n\t") {
			if b, errMarshal := json.Marshal(token); errMarshal == nil && len(b) >= 2 {
				replacement = string(b[1 : len(b)-1])
			}
		}
		body.Data = strings.ReplaceAll(body.Data, "$TOKEN$", replacement)
	}

	var requestBody io.Reader
	if body.Data != "" {
		requestBody = strings.NewReader(body.Data)
	}

	req, errNewRequest := http.NewRequestWithContext(c.Request.Context(), method, urlStr, requestBody)
	if errNewRequest != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "failed to build request"})
		return
	}

	for key, value := range reqHeaders {
		if strings.EqualFold(key, "host") {
			hostOverride = strings.TrimSpace(value)
			continue
		}
		req.Header.Set(key, value)
	}
	if hostOverride != "" {
		req.Host = hostOverride
	}
	autoInjectedAccountTrack := false
	if isV8 && auth != nil && strings.EqualFold(strings.TrimSpace(auth.Provider), "antigravity") &&
		isTrustedAntigravityCloudCodeAPICallTarget(req.URL, hostOverride) &&
		req.Header.Get(antigravity.AccountTrackHeader) == "" {
		if track := antigravity.AccountTrackForMetadata(auth.Metadata); track != "" {
			antigravity.ApplyAccountTrackHeader(req.Header, track)
			autoInjectedAccountTrack = true
		}
	}

	httpClient := &http.Client{
		Timeout: defaultAPICallTimeout,
	}
	if autoInjectedAccountTrack {
		httpClient.CheckRedirect = func(nextReq *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			if !isTrustedAntigravityCloudCodeAPICallTarget(nextReq.URL, "") {
				nextReq.Header.Del(antigravity.AccountTrackHeader)
			}
			return nil
		}
	}
	httpClient.Transport = h.apiCallTransport(auth, requestProxyURL)
	if openCodeAuth {
		httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}

	resp, errDo := httpClient.Do(req)
	if errDo != nil {
		log.WithError(errDo).Debug("management APICall request failed")
		c.JSON(http.StatusBadGateway, gin.H{"error": "request failed"})
		return
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("response body close error: %v", errClose)
		}
	}()

	respBody, errReadAll := io.ReadAll(resp.Body)
	if errReadAll != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "failed to read response"})
		return
	}

	c.JSON(http.StatusOK, apiCallResponse{
		StatusCode: resp.StatusCode,
		Header:     resp.Header,
		Body:       string(respBody),
	})
}

func firstNonEmptyString(values ...*string) string {
	for _, v := range values {
		if v == nil {
			continue
		}
		if out := strings.TrimSpace(*v); out != "" {
			return out
		}
	}
	return ""
}

func tokenValueForAuth(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	if v := tokenValueFromMetadata(auth.Metadata); v != "" {
		return v
	}
	if auth.Attributes != nil {
		if v := strings.TrimSpace(auth.Attributes["api_key"]); v != "" {
			return v
		}
		if v := strings.TrimSpace(auth.Attributes["session_token"]); v != "" {
			return v
		}
	}
	return ""
}

func isTrustedAntigravityCloudCodeAPICallTarget(targetURL *url.URL, hostOverride string) bool {
	if targetURL == nil || !strings.EqualFold(targetURL.Scheme, "https") || !strings.HasPrefix(targetURL.Path, "/v1internal") {
		return false
	}
	if !antigravity.IsCloudCodeV1InternalHost(targetURL.Hostname()) {
		return false
	}
	if trimmedOverride := strings.TrimSpace(hostOverride); trimmedOverride != "" {
		overrideHost := trimmedOverride
		if parsed, errParse := url.Parse("https://" + trimmedOverride); errParse == nil && parsed.Hostname() != "" {
			overrideHost = parsed.Hostname()
		}
		if !antigravity.IsCloudCodeV1InternalHost(overrideHost) {
			return false
		}
	}
	return true
}

// resolveTokenForAuth preserves frozen /v0/management legacy Consumer refresh behavior.
func (h *Handler) resolveTokenForAuth(ctx context.Context, auth *coreauth.Auth, requestProxyURL string) (string, error) {
	return h.resolveTokenForAuthWithOptions(ctx, auth, requestProxyURL, false)
}

func (h *Handler) resolveTokenForAuthWithOptions(ctx context.Context, auth *coreauth.Auth, requestProxyURL string, allowUnifiedAntigravity bool) (string, error) {
	if auth == nil {
		return "", nil
	}

	if strings.EqualFold(strings.TrimSpace(auth.Provider), "antigravity") {
		token, errToken := h.refreshAntigravityOAuthAccessTokenWithOptions(ctx, auth, requestProxyURL, allowUnifiedAntigravity)
		return token, errToken
	}

	if strings.EqualFold(strings.TrimSpace(auth.Provider), "meta") {
		token, errToken := h.resolveMetaToken(ctx, auth, requestProxyURL)
		return token, errToken
	}

	if strings.EqualFold(strings.TrimSpace(auth.Provider), "xai") {
		token, errToken := h.resolveXAIToken(ctx, auth, requestProxyURL)
		return token, errToken
	}

	return tokenValueForAuth(auth), nil
}

func validateOpenCodeAPICall(auth *coreauth.Auth, parsedURL *url.URL, rawURL string, reqHeaders map[string]string, data string) error {
	if auth == nil || parsedURL == nil {
		return errors.New("missing OpenCode credential or url")
	}
	if parsedURL.User != nil {
		return errors.New("url must not contain user information")
	}
	server, errServer := sdkauth.ResolveOpenCodeServer(auth)
	if errServer != nil {
		return errors.New("credential server is invalid")
	}
	scheme := strings.ToLower(strings.TrimSpace(parsedURL.Scheme))
	if scheme != "http" && scheme != "https" {
		return errors.New("url must use http or https")
	}
	if parsedURL.Fragment != "" {
		return errors.New("url must not contain a fragment")
	}
	if strings.Contains(rawURL, "$TOKEN$") {
		return errors.New("$TOKEN$ is only allowed in the Authorization header")
	}
	serverURL, errParse := url.Parse(server)
	if errParse != nil || serverURL == nil {
		return errors.New("credential server is invalid")
	}
	targetPath := parsedURL.EscapedPath()
	if !opencodeauth.AllowedAPICallPath(serverURL.Path, targetPath) {
		return errors.New("url path is not allowed for OpenCode credentials")
	}
	usagePath := opencodeauth.IsUsageAPICallPath(targetPath)
	originAllowed := opencodeauth.SameOrigin(rawURL, server)
	if !originAllowed && usagePath {
		if catalog := helps.ActiveOpenCodeCatalog(auth, time.Now()); catalog != nil {
			for _, route := range catalog.Routes() {
				if opencodeauth.SameOrigin(rawURL, route.BaseURL) {
					originAllowed = true
					break
				}
			}
		}
	}
	if !originAllowed {
		if usagePath {
			return errors.New("url origin is not the credential server or an active catalog origin")
		}
		return errors.New("url origin must match the credential server")
	}
	var hostKeys int
	var orgHeaderKey, orgHeaderValue string
	var orgHeaderCount int
	for key, value := range reqHeaders {
		trimmedKey := strings.TrimSpace(key)
		if strings.EqualFold(trimmedKey, "host") {
			hostKeys++
		}
		isOrg := strings.EqualFold(trimmedKey, "x-opencode-org-id") || strings.EqualFold(trimmedKey, "x-org-id")
		if isOrg {
			orgHeaderCount++
			orgHeaderKey = key
			orgHeaderValue = strings.TrimSpace(value)
		}
		if strings.Contains(value, "$TOKEN$") && !strings.EqualFold(trimmedKey, "authorization") {
			return errors.New("$TOKEN$ is only allowed in the Authorization header")
		}
	}
	if hostKeys > 0 {
		return errors.New("Host header override is not allowed for OpenCode credentials")
	}
	if strings.Contains(data, "$TOKEN$") {
		return errors.New("$TOKEN$ is only allowed in the Authorization header")
	}
	if orgHeaderCount > 1 {
		return errors.New("duplicate organization header variants are not allowed")
	}
	canonicalOrgHeader := "x-opencode-org-id"
	if !usagePath {
		canonicalOrgHeader = "x-org-id"
	}
	orgID := sdkauth.OpenCodeOrgID(auth)
	if orgHeaderCount == 1 {
		if orgID == "" || orgHeaderValue == "" || orgHeaderValue != orgID {
			return errors.New("organization header does not match the credential organization")
		}
		if orgHeaderKey != canonicalOrgHeader {
			delete(reqHeaders, orgHeaderKey)
			reqHeaders[canonicalOrgHeader] = orgHeaderValue
		}
	} else if orgID != "" {
		reqHeaders[canonicalOrgHeader] = orgID
	}
	return nil
}

type openCodeManagementPreparer struct {
	executor *executor.OpenCodeExecutor
	proxyURL string
}

func (p openCodeManagementPreparer) ShouldPrepareRequestAuth(auth *coreauth.Auth) bool {
	return p.executor != nil && p.executor.ShouldPrepareRequestAuth(auth)
}

func (p openCodeManagementPreparer) PrepareRequestAuth(ctx context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	if p.executor == nil {
		return auth, nil
	}
	proxyURL := auth.ProxyURL
	if strings.TrimSpace(p.proxyURL) != "" {
		auth.ProxyURL = p.proxyURL
	}
	updated, err := p.executor.PrepareRequestAuth(ctx, auth)
	if updated != nil {
		updated.ProxyURL = proxyURL
	}
	return updated, err
}

func (h *Handler) resolveOpenCodeToken(ctx context.Context, auth *coreauth.Auth, requestProxyURL string) (string, *coreauth.Auth, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if auth == nil {
		return "", nil, nil
	}
	if auth.AuthKind() == coreauth.AuthKindAPIKey {
		return tokenValueForAuth(auth), auth, nil
	}
	var cfg *config.Config
	if h != nil {
		cfg = h.cfg
	}
	preparer := openCodeManagementPreparer{executor: executor.NewOpenCodeExecutor(cfg), proxyURL: requestProxyURL}
	if !preparer.ShouldPrepareRequestAuth(auth) {
		if token := sdkauth.OpenCodeAccessToken(auth); token != "" {
			return token, auth, nil
		}
		return tokenValueForAuth(auth), auth, nil
	}
	if h != nil && h.authManager != nil && strings.TrimSpace(auth.ID) != "" {
		updated, errPrepare := h.authManager.PrepareRequestAuthAtVersion(ctx, preparer, auth, auth.RegistrationEpoch, auth.CredentialVersion)
		if errPrepare != nil {
			return "", nil, errPrepare
		}
		token := sdkauth.OpenCodeAccessToken(updated)
		if token == "" {
			return "", updated, fmt.Errorf("opencode oauth token refresh returned empty access_token")
		}
		return token, updated, nil
	}
	updated, errPrepare := preparer.PrepareRequestAuth(ctx, auth.Clone())
	if errPrepare != nil {
		return "", nil, errPrepare
	}
	token := sdkauth.OpenCodeAccessToken(updated)
	if token == "" {
		return "", updated, fmt.Errorf("opencode oauth token refresh returned empty access_token")
	}
	return token, updated, nil
}

func (h *Handler) resolveXAIToken(ctx context.Context, auth *coreauth.Auth, requestProxyURL string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if auth == nil {
		return "", nil
	}
	if auth.AuthKind() == coreauth.AuthKindAPIKey {
		return xaiTokenValue(auth), nil
	}

	current := xaiTokenValue(auth)
	if current != "" && !xaiOAuthTokenNeedsRefresh(auth) {
		return current, nil
	}

	refreshToken := xaiRefreshToken(auth)
	if refreshToken == "" {
		return current, nil
	}

	base := auth.Clone()
	proxyURL := strings.TrimSpace(requestProxyURL)
	if proxyURL == "" {
		proxyURL = strings.TrimSpace(auth.ProxyURL)
	}
	var cfg *config.Config
	if h != nil {
		cfg = h.cfg
	}
	svc := xaiauth.NewXAIAuthWithProxyURL(cfg, proxyURL)
	tokenEndpoint := xaiTokenEndpoint(auth)
	td, errRefresh := svc.RefreshTokens(ctx, refreshToken, tokenEndpoint)
	if errRefresh != nil {
		return "", errRefresh
	}
	if td == nil || strings.TrimSpace(td.AccessToken) == "" {
		return "", fmt.Errorf("xai oauth token refresh returned empty access_token")
	}

	now := time.Now()
	updated := auth.Clone()
	metadata := make(map[string]any, len(updated.Metadata)+10)
	if updated.Metadata != nil {
		for k, v := range updated.Metadata {
			metadata[k] = v
		}
	}
	metadata["type"] = "xai"
	metadata["auth_kind"] = "oauth"
	metadata["access_token"] = strings.TrimSpace(td.AccessToken)
	if strings.TrimSpace(td.RefreshToken) != "" {
		metadata["refresh_token"] = strings.TrimSpace(td.RefreshToken)
	}
	if strings.TrimSpace(td.IDToken) != "" {
		metadata["id_token"] = strings.TrimSpace(td.IDToken)
	}
	if strings.TrimSpace(td.TokenType) != "" {
		metadata["token_type"] = strings.TrimSpace(td.TokenType)
	}
	if td.ExpiresIn > 0 {
		metadata["expires_in"] = td.ExpiresIn
	}
	if strings.TrimSpace(td.Expire) != "" {
		metadata["expired"] = strings.TrimSpace(td.Expire)
	}
	if strings.TrimSpace(td.Email) != "" {
		metadata["email"] = strings.TrimSpace(td.Email)
	}
	if strings.TrimSpace(td.Subject) != "" {
		metadata["sub"] = strings.TrimSpace(td.Subject)
	}
	if tokenEndpoint != "" {
		metadata["token_endpoint"] = tokenEndpoint
	}
	if stringValue(metadata, "base_url") == "" {
		metadata["base_url"] = xaiauth.DefaultAPIBaseURL
	}
	metadata["last_refresh"] = now.UTC().Format(time.RFC3339)
	updated.Metadata = metadata

	attributes := make(map[string]string, len(updated.Attributes)+2)
	if updated.Attributes != nil {
		for k, v := range updated.Attributes {
			attributes[k] = v
		}
	}
	attributes["auth_kind"] = "oauth"
	if strings.TrimSpace(attributes["base_url"]) == "" {
		attributes["base_url"] = xaiauth.DefaultAPIBaseURL
	}
	updated.Attributes = attributes

	if ts := xaiTokenStorage(updated); ts != nil {
		copyStorage := *ts
		copyStorage.AccessToken = strings.TrimSpace(td.AccessToken)
		if strings.TrimSpace(td.RefreshToken) != "" {
			copyStorage.RefreshToken = strings.TrimSpace(td.RefreshToken)
		}
		if strings.TrimSpace(td.IDToken) != "" {
			copyStorage.IDToken = strings.TrimSpace(td.IDToken)
		}
		if strings.TrimSpace(td.TokenType) != "" {
			copyStorage.TokenType = strings.TrimSpace(td.TokenType)
		}
		if td.ExpiresIn > 0 {
			copyStorage.ExpiresIn = td.ExpiresIn
		}
		if strings.TrimSpace(td.Expire) != "" {
			copyStorage.Expire = strings.TrimSpace(td.Expire)
		}
		if strings.TrimSpace(td.Email) != "" {
			copyStorage.Email = strings.TrimSpace(td.Email)
		}
		if strings.TrimSpace(td.Subject) != "" {
			copyStorage.Subject = strings.TrimSpace(td.Subject)
		}
		copyStorage.LastRefresh = now.UTC().Format(time.RFC3339)
		updated.Storage = &copyStorage
	}

	if h != nil && h.authManager != nil {
		updated.LastRefreshedAt = now
		updated.UpdatedAt = now
		committed, errUpdate := h.authManager.UpdateRefreshedAuth(ctx, base, updated)
		if errUpdate != nil {
			log.WithError(errUpdate).Warn("management APICall: failed to update refreshed xai oauth credential in manager")
			return "", fmt.Errorf("xai credential changed or removed during oauth token refresh: %w", errUpdate)
		}
		if committed == nil {
			return "", fmt.Errorf("xai credential removed during oauth token refresh")
		}
		if committed.AuthKind() == coreauth.AuthKindAPIKey {
			return "", fmt.Errorf("xai credential switched to apikey during oauth token refresh")
		}
	} else if store := h.tokenStoreWithBaseDir(); store != nil && !coreauth.IsConfigAPIKeyAuth(updated) && updated.AuthKind() != coreauth.AuthKindAPIKey {
		if _, errSave := store.Save(ctx, updated); errSave != nil {
			log.WithError(errSave).Warn("management APICall: failed to persist refreshed xai oauth token")
		}
	}

	return strings.TrimSpace(td.AccessToken), nil
}

func xaiTokenValue(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	if auth.Attributes != nil {
		if v := strings.TrimSpace(auth.Attributes["api_key"]); v != "" {
			return v
		}
	}
	if auth.Metadata != nil {
		if v := stringValue(auth.Metadata, "api_key"); v != "" {
			return v
		}
		if v := stringValue(auth.Metadata, "access_token"); v != "" {
			return v
		}
		if v := stringValue(auth.Metadata, "accessToken"); v != "" {
			return v
		}
	}
	if ts := xaiTokenStorage(auth); ts != nil {
		if v := strings.TrimSpace(ts.AccessToken); v != "" {
			return v
		}
	}
	return ""
}

func xaiRefreshToken(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	if v := stringValue(auth.Metadata, "refresh_token"); v != "" {
		return v
	}
	if ts := xaiTokenStorage(auth); ts != nil {
		return strings.TrimSpace(ts.RefreshToken)
	}
	return ""
}

func xaiTokenEndpoint(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	if v := stringValue(auth.Metadata, "token_endpoint"); v != "" {
		return v
	}
	if ts := xaiTokenStorage(auth); ts != nil {
		return strings.TrimSpace(ts.TokenEndpoint)
	}
	return ""
}

func xaiTokenStorage(auth *coreauth.Auth) *xaiauth.TokenStorage {
	if auth == nil {
		return nil
	}
	ts, ok := auth.Storage.(*xaiauth.TokenStorage)
	if !ok {
		return nil
	}
	return ts
}

func xaiOAuthTokenNeedsRefresh(auth *coreauth.Auth) bool {
	if auth == nil {
		return true
	}
	tokenStr := xaiTokenValue(auth)
	if tokenStr == "" {
		return true
	}

	lead := xaiauth.RefreshLead()
	now := time.Now()
	if lead > 0 {
		now = now.Add(lead)
	}

	temp := auth.Clone()
	if temp.Metadata == nil {
		temp.Metadata = make(map[string]any)
	}
	if stringValue(temp.Metadata, "access_token") == "" {
		temp.Metadata["access_token"] = tokenStr
	}
	if ts := xaiTokenStorage(auth); ts != nil {
		if stringValue(temp.Metadata, "expired") == "" && strings.TrimSpace(ts.Expire) != "" {
			temp.Metadata["expired"] = strings.TrimSpace(ts.Expire)
		}
		if _, ok := temp.Metadata["expires_in"]; !ok && ts.ExpiresIn > 0 {
			temp.Metadata["expires_in"] = ts.ExpiresIn
		}
		if stringValue(temp.Metadata, "last_refresh") == "" && strings.TrimSpace(ts.LastRefresh) != "" {
			temp.Metadata["last_refresh"] = strings.TrimSpace(ts.LastRefresh)
		}
	}

	return !temp.HasValidAccessToken(now)
}

// refreshAntigravityOAuthAccessToken preserves frozen /v0/management legacy Consumer refresh behavior.
func (h *Handler) refreshAntigravityOAuthAccessToken(ctx context.Context, auth *coreauth.Auth, requestProxyURL string) (string, error) {
	return h.refreshAntigravityOAuthAccessTokenWithOptions(ctx, auth, requestProxyURL, false)
}

func (h *Handler) refreshAntigravityOAuthAccessTokenWithOptions(ctx context.Context, auth *coreauth.Auth, requestProxyURL string, allowUnified bool) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if auth == nil {
		return "", nil
	}
	if auth.AuthKind() == coreauth.AuthKindAPIKey {
		return tokenValueForAuth(auth), nil
	}

	metadata := auth.Metadata
	if len(metadata) == 0 {
		return "", fmt.Errorf("antigravity oauth metadata missing")
	}

	current := strings.TrimSpace(tokenValueFromMetadata(metadata))
	if current != "" && !antigravityTokenNeedsRefresh(metadata) {
		return current, nil
	}

	refreshToken := stringValue(metadata, "refresh_token")
	if refreshToken == "" {
		return "", fmt.Errorf("antigravity refresh token missing")
	}

	tokenURL := strings.TrimSpace(antigravityOAuthTokenURL)
	if tokenURL == "" {
		tokenURL = "https://oauth2.googleapis.com/token"
	}
	clientID, clientSecret := antigravity.ClientID, antigravity.ClientSecret
	if allowUnified {
		clientID, clientSecret = antigravity.OAuthClientCredentials(metadata)
	}
	form := url.Values{}
	form.Set("client_id", clientID)
	form.Set("client_secret", clientSecret)
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", refreshToken)
	if allowUnified {
		if scope := antigravity.UnifiedRefreshScopeForMetadata(metadata); scope != "" {
			form.Set("scope", scope)
		}
	}

	base := auth.Clone()
	httpClient := &http.Client{
		Timeout:   defaultAPICallTimeout,
		Transport: h.apiCallTransport(auth, requestProxyURL),
	}
	doTokenForm := func(values url.Values) (int, []byte, error) {
		req, errReq := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(values.Encode()))
		if errReq != nil {
			return 0, nil, errReq
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, errDo := httpClient.Do(req)
		if errDo != nil {
			return 0, nil, errDo
		}
		defer func() {
			if errClose := resp.Body.Close(); errClose != nil {
				log.Errorf("response body close error: %v", errClose)
			}
		}()
		body, errRead := io.ReadAll(resp.Body)
		if errRead != nil {
			return 0, nil, errRead
		}
		return resp.StatusCode, body, nil
	}

	statusCode, bodyBytes, errRefresh := doTokenForm(form)
	if errRefresh != nil {
		return "", errRefresh
	}
	if allowUnified &&
		(statusCode < http.StatusOK || statusCode >= http.StatusMultipleChoices) &&
		antigravity.HasAICodeScope(form.Get("scope")) &&
		antigravity.IsUnifiedOAuthScopeRefusal(statusCode, bodyBytes) {
		fallbackForm := url.Values{}
		for k, v := range form {
			fallbackForm[k] = append([]string(nil), v...)
		}
		fallbackForm.Set("scope", strings.Join(antigravity.UnifiedBusinessScopes, " "))
		statusCode, bodyBytes, errRefresh = doTokenForm(fallbackForm)
		if errRefresh != nil {
			return "", errRefresh
		}
	}
	if statusCode < http.StatusOK || statusCode >= http.StatusMultipleChoices {
		return "", fmt.Errorf("antigravity oauth token refresh failed: status %d: %s", statusCode, strings.TrimSpace(string(bodyBytes)))
	}

	var tokenResp struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
		TokenType    string `json:"token_type"`
	}
	if errUnmarshal := json.Unmarshal(bodyBytes, &tokenResp); errUnmarshal != nil {
		return "", errUnmarshal
	}

	if strings.TrimSpace(tokenResp.AccessToken) == "" {
		return "", fmt.Errorf("antigravity oauth token refresh returned empty access_token")
	}

	updated := auth.Clone()
	if updated.Metadata == nil {
		updated.Metadata = make(map[string]any)
	}
	now := time.Now()
	updated.Metadata["access_token"] = strings.TrimSpace(tokenResp.AccessToken)
	if strings.TrimSpace(tokenResp.RefreshToken) != "" {
		updated.Metadata["refresh_token"] = strings.TrimSpace(tokenResp.RefreshToken)
	}
	if tokenResp.ExpiresIn > 0 {
		updated.Metadata["expires_in"] = tokenResp.ExpiresIn
		updated.Metadata["timestamp"] = now.UnixMilli()
		updated.Metadata["expired"] = now.Add(time.Duration(tokenResp.ExpiresIn) * time.Second).Format(time.RFC3339)
	}
	updated.Metadata["type"] = "antigravity"

	if h != nil && h.authManager != nil {
		updated.LastRefreshedAt = now
		updated.UpdatedAt = now
		committed, errUpdate := h.authManager.UpdateRefreshedAuth(ctx, base, updated)
		if errUpdate != nil {
			return "", fmt.Errorf("antigravity credential changed or removed during oauth token refresh: %w", errUpdate)
		}
		if committed == nil {
			return "", fmt.Errorf("antigravity credential removed during oauth token refresh")
		}
		if committed.AuthKind() == coreauth.AuthKindAPIKey {
			return "", fmt.Errorf("antigravity credential switched to apikey during oauth token refresh")
		}
	}

	return strings.TrimSpace(tokenResp.AccessToken), nil
}

func metaTokenFromAuth(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	if auth.Metadata != nil {
		if k, ok := auth.Metadata["api_key"].(string); ok && strings.TrimSpace(k) != "" && !strings.HasPrefix(strings.TrimSpace(k), "dca:") {
			return strings.TrimSpace(k)
		}
		if t, ok := auth.Metadata["access_token"].(string); ok && strings.TrimSpace(t) != "" && !strings.HasPrefix(strings.TrimSpace(t), "dca:") {
			return strings.TrimSpace(t)
		}
	}
	if auth.Attributes != nil {
		if k := strings.TrimSpace(auth.Attributes["api_key"]); k != "" && !strings.HasPrefix(k, "dca:") {
			return k
		}
		if t := strings.TrimSpace(auth.Attributes["access_token"]); t != "" && !strings.HasPrefix(t, "dca:") {
			return t
		}
	}
	return ""
}

// metaManagementPreparer applies the tool's proxy override only to acquisition.
// The saved credential retains its configured proxy.
type metaManagementPreparer struct {
	executor *executor.MetaExecutor
	proxyURL string
}

func (p metaManagementPreparer) ShouldPrepareRequestAuth(auth *coreauth.Auth) bool {
	return p.executor.ShouldPrepareRequestAuth(auth)
}

func (p metaManagementPreparer) PrepareRequestAuth(ctx context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	proxyURL := auth.ProxyURL
	if strings.TrimSpace(p.proxyURL) != "" {
		auth.ProxyURL = p.proxyURL
	}
	updated, err := p.executor.PrepareRequestAuth(ctx, auth)
	if updated != nil {
		updated.ProxyURL = proxyURL
	}
	return updated, err
}

func (h *Handler) resolveMetaToken(ctx context.Context, auth *coreauth.Auth, requestProxyURL string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if auth == nil {
		return "", nil
	}
	if token := metaTokenFromAuth(auth); token != "" {
		return token, nil
	}
	if coreauth.IsConfigAPIKeyAuth(auth) || coreauth.IsExplicitAPIKeyAuth(auth) {
		return "", nil
	}
	var cfg *config.Config
	if h != nil {
		cfg = h.cfg
	}
	preparer := metaManagementPreparer{executor: executor.NewMetaExecutor(cfg), proxyURL: requestProxyURL}
	if !preparer.ShouldPrepareRequestAuth(auth) {
		return "", nil
	}
	if h == nil || h.authManager == nil || auth.ID == "" {
		return "", fmt.Errorf("meta token mint requires a registered credential")
	}
	updated, err := h.authManager.PrepareRequestAuth(ctx, preparer, auth)
	if err != nil {
		return "", err
	}
	return metaTokenFromAuth(updated), nil
}

func antigravityTokenNeedsRefresh(metadata map[string]any) bool {
	// Refresh a bit early to avoid requests racing token expiry.
	const skew = 30 * time.Second

	if metadata == nil {
		return true
	}
	if expStr, ok := metadata["expired"].(string); ok {
		if ts, errParse := time.Parse(time.RFC3339, strings.TrimSpace(expStr)); errParse == nil {
			return !ts.After(time.Now().Add(skew))
		}
	}
	expiresIn := int64Value(metadata["expires_in"])
	timestampMs := int64Value(metadata["timestamp"])
	if expiresIn > 0 && timestampMs > 0 {
		exp := time.UnixMilli(timestampMs).Add(time.Duration(expiresIn) * time.Second)
		return !exp.After(time.Now().Add(skew))
	}
	return true
}

func int64Value(raw any) int64 {
	switch typed := raw.(type) {
	case int:
		return int64(typed)
	case int32:
		return int64(typed)
	case int64:
		return typed
	case uint:
		return int64(typed)
	case uint32:
		return int64(typed)
	case uint64:
		if typed > uint64(^uint64(0)>>1) {
			return 0
		}
		return int64(typed)
	case float32:
		return int64(typed)
	case float64:
		return int64(typed)
	case json.Number:
		if i, errParse := typed.Int64(); errParse == nil {
			return i
		}
	case string:
		if s := strings.TrimSpace(typed); s != "" {
			if i, errParse := json.Number(s).Int64(); errParse == nil {
				return i
			}
		}
	}
	return 0
}

func stringValue(metadata map[string]any, key string) string {
	if len(metadata) == 0 || key == "" {
		return ""
	}
	if v, ok := metadata[key].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

func tokenValueFromMetadata(metadata map[string]any) string {
	if len(metadata) == 0 {
		return ""
	}
	if v, ok := metadata["accessToken"].(string); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	if v, ok := metadata["access_token"].(string); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	if tokenRaw, ok := metadata["token"]; ok && tokenRaw != nil {
		switch typed := tokenRaw.(type) {
		case string:
			if v := strings.TrimSpace(typed); v != "" {
				return v
			}
		case map[string]any:
			if v, ok := typed["access_token"].(string); ok && strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v)
			}
			if v, ok := typed["accessToken"].(string); ok && strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v)
			}
		case map[string]string:
			if v := strings.TrimSpace(typed["access_token"]); v != "" {
				return v
			}
			if v := strings.TrimSpace(typed["accessToken"]); v != "" {
				return v
			}
		}
	}
	if v, ok := metadata["token"].(string); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	if v, ok := metadata["id_token"].(string); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	if v, ok := metadata["api_key"].(string); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	if v, ok := metadata["session_token"].(string); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	if v, ok := metadata["cookie"].(string); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return ""
}

func (h *Handler) authByIndex(authIndex string) *coreauth.Auth {
	authIndex = strings.TrimSpace(authIndex)
	if authIndex == "" || h == nil || h.authManager == nil {
		return nil
	}
	auths := h.authManager.List()
	for _, auth := range auths {
		if auth == nil {
			continue
		}
		auth.EnsureIndex()
		if auth.Index == authIndex {
			return auth
		}
	}
	return nil
}

func (h *Handler) apiCallTransport(auth *coreauth.Auth, requestProxyURL string) http.RoundTripper {
	if proxyStr := strings.TrimSpace(requestProxyURL); proxyStr != "" {
		if transport := buildProxyTransport(proxyStr); transport != nil {
			return transport
		}
		return directAPICallTransport()
	}

	var proxyCandidates []string
	if auth != nil {
		if proxyStr := strings.TrimSpace(auth.ProxyURL); proxyStr != "" {
			proxyCandidates = append(proxyCandidates, proxyStr)
		}
		if h != nil && h.cfg != nil {
			if proxyStr := strings.TrimSpace(proxyURLFromAPIKeyConfig(h.cfg, auth)); proxyStr != "" {
				proxyCandidates = append(proxyCandidates, proxyStr)
			}
		}
	}
	if h != nil && h.cfg != nil {
		if proxyStr := strings.TrimSpace(h.cfg.ProxyURL); proxyStr != "" {
			proxyCandidates = append(proxyCandidates, proxyStr)
		}
	}

	for _, proxyStr := range proxyCandidates {
		if transport := buildProxyTransport(proxyStr); transport != nil {
			return transport
		}
	}

	return directAPICallTransport()
}

func directAPICallTransport() http.RoundTripper {
	transport, ok := http.DefaultTransport.(*http.Transport)
	if !ok || transport == nil {
		return &http.Transport{Proxy: nil}
	}
	clone := transport.Clone()
	clone.Proxy = nil
	return clone
}

type apiKeyConfigEntry interface {
	GetAPIKey() string
	GetBaseURL() string
}

func resolveAPIKeyConfig[T apiKeyConfigEntry](entries []T, auth *coreauth.Auth) *T {
	if auth == nil || len(entries) == 0 {
		return nil
	}
	attrKey, attrBase := "", ""
	if auth.Attributes != nil {
		attrKey = strings.TrimSpace(auth.Attributes["api_key"])
		attrBase = strings.TrimSpace(auth.Attributes["base_url"])
	}
	for i := range entries {
		entry := &entries[i]
		cfgKey := strings.TrimSpace((*entry).GetAPIKey())
		cfgBase := strings.TrimSpace((*entry).GetBaseURL())
		if attrKey != "" && attrBase != "" {
			if strings.EqualFold(cfgKey, attrKey) && strings.EqualFold(cfgBase, attrBase) {
				return entry
			}
			continue
		}
		if attrKey != "" && strings.EqualFold(cfgKey, attrKey) {
			if cfgBase == "" || strings.EqualFold(cfgBase, attrBase) {
				return entry
			}
		}
		if attrKey == "" && attrBase != "" && strings.EqualFold(cfgBase, attrBase) {
			return entry
		}
	}
	if attrKey != "" {
		for i := range entries {
			entry := &entries[i]
			if strings.EqualFold(strings.TrimSpace((*entry).GetAPIKey()), attrKey) {
				return entry
			}
		}
	}
	return nil
}

func proxyURLFromAPIKeyConfig(cfg *config.Config, auth *coreauth.Auth) string {
	if cfg == nil || auth == nil || auth.AuthSourceKind() == coreauth.AuthSourceFile {
		return ""
	}
	authKind, authAccount := auth.AccountInfo()
	if !strings.EqualFold(strings.TrimSpace(authKind), "api_key") {
		return ""
	}

	attrs := auth.Attributes
	compatName := ""
	providerKey := ""
	if len(attrs) > 0 {
		compatName = strings.TrimSpace(attrs["compat_name"])
		providerKey = strings.TrimSpace(attrs["provider_key"])
	}
	if compatName != "" || strings.EqualFold(strings.TrimSpace(auth.Provider), "openai-compatibility") {
		return resolveOpenAICompatAPIKeyProxyURL(cfg, auth, strings.TrimSpace(authAccount), providerKey, compatName)
	}

	switch strings.ToLower(strings.TrimSpace(auth.Provider)) {
	case "gemini":
		if entry := resolveAPIKeyConfig(cfg.GeminiKey, auth); entry != nil {
			return strings.TrimSpace(entry.ProxyURL)
		}
	case "gemini-interactions":
		if entry := resolveAPIKeyConfig(cfg.InteractionsKey, auth); entry != nil {
			return strings.TrimSpace(entry.ProxyURL)
		}
	case "claude":
		if entry := resolveAPIKeyConfig(cfg.ClaudeKey, auth); entry != nil {
			return strings.TrimSpace(entry.ProxyURL)
		}
	case "codex":
		if entry := resolveAPIKeyConfig(cfg.CodexKey, auth); entry != nil {
			return strings.TrimSpace(entry.ProxyURL)
		}
	case "xai":
		if entry := resolveAPIKeyConfig(cfg.XAIKey, auth); entry != nil {
			return strings.TrimSpace(entry.ProxyURL)
		}
	case "meta":
		if entry := resolveAPIKeyConfig(cfg.MetaKey, auth); entry != nil {
			return strings.TrimSpace(entry.ProxyURL)
		}
	}
	return ""
}

func resolveOpenAICompatAPIKeyProxyURL(cfg *config.Config, auth *coreauth.Auth, apiKey, providerKey, compatName string) string {
	if cfg == nil || auth == nil {
		return ""
	}
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return ""
	}
	candidates := make([]string, 0, 3)
	if v := strings.TrimSpace(compatName); v != "" {
		candidates = append(candidates, v)
	}
	if v := strings.TrimSpace(providerKey); v != "" {
		candidates = append(candidates, v)
	}
	if v := strings.TrimSpace(auth.Provider); v != "" {
		candidates = append(candidates, v)
	}

	for i := range cfg.OpenAICompatibility {
		compat := &cfg.OpenAICompatibility[i]
		if compat.Disabled {
			continue
		}
		for _, candidate := range candidates {
			if candidate != "" && strings.EqualFold(strings.TrimSpace(candidate), compat.Name) {
				for j := range compat.APIKeyEntries {
					entry := &compat.APIKeyEntries[j]
					if strings.EqualFold(strings.TrimSpace(entry.APIKey), apiKey) {
						return strings.TrimSpace(entry.ProxyURL)
					}
				}
				return ""
			}
		}
	}
	return ""
}

func buildProxyTransport(proxyStr string) *http.Transport {
	transport, _, errBuild := proxyutil.BuildHTTPTransport(proxyStr)
	if errBuild != nil {
		log.WithError(errBuild).Debug("build proxy transport failed")
		return nil
	}
	return transport
}
