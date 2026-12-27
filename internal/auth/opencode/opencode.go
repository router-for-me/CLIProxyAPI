package opencode

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	"golang.org/x/sync/singleflight"
)

// RefreshError describes a terminal OAuth refresh failure.
type RefreshError struct {
	Code       string
	Message    string
	HTTPStatus int
	Retryable  bool
}

func (e *RefreshError) Error() string {
	if e == nil {
		return "opencode: refresh failed"
	}
	if e.Code == "" {
		return e.Message
	}
	return e.Code + ": " + e.Message
}

// StatusCode exposes the HTTP status associated with the refresh failure.
func (e *RefreshError) StatusCode() int {
	if e == nil {
		return 0
	}
	return e.HTTPStatus
}

const (
	defaultPollInterval = 5 * time.Second
	maxPollDuration     = 30 * time.Minute
)

var (
	errAuthorizationPending = errors.New("opencode: authorization pending")
	errSlowDown             = errors.New("opencode: slow down polling")
	openCodeRefreshGroup    singleflight.Group
)

// OpenCodeAuth performs OpenCode device login, refresh, and revocation.
type OpenCodeAuth struct {
	httpClient      *http.Client
	nowFunc         func() time.Time
	pollWait        func(context.Context, time.Duration) error
	minPollInterval time.Duration
}

// NewOpenCodeAuth creates an OAuth helper using config proxy settings.
func NewOpenCodeAuth(cfg *config.Config) *OpenCodeAuth {
	return NewOpenCodeAuthWithProxyURL(cfg, "")
}

// NewOpenCodeAuthWithProxyURL creates an OpenCode OAuth helper with an explicit proxy URL.
func NewOpenCodeAuthWithProxyURL(cfg *config.Config, proxyURL string) *OpenCodeAuth {
	effectiveProxyURL := strings.TrimSpace(proxyURL)
	var sdkCfg config.SDKConfig
	if cfg != nil {
		sdkCfg = cfg.SDKConfig
		if effectiveProxyURL == "" {
			effectiveProxyURL = strings.TrimSpace(cfg.ProxyURL)
		}
	}
	sdkCfg.ProxyURL = effectiveProxyURL
	client := util.SetProxy(&sdkCfg, &http.Client{Timeout: httpTimeout})
	return &OpenCodeAuth{httpClient: client, nowFunc: time.Now, pollWait: defaultPollWait}
}

// NewOpenCodeAuthWithHTTPClient creates an OAuth helper with a caller-supplied HTTP client.
func NewOpenCodeAuthWithHTTPClient(client *http.Client) *OpenCodeAuth {
	if client == nil {
		client = &http.Client{Timeout: httpTimeout}
	}
	return &OpenCodeAuth{httpClient: client, nowFunc: time.Now, pollWait: defaultPollWait}
}

// SetHTTPClient overrides the OAuth HTTP client.
func (a *OpenCodeAuth) SetHTTPClient(client *http.Client) {
	if a != nil && client != nil {
		a.httpClient = client
	}
}

// SetNowFunc injects a clock for deterministic expiry and refresh behavior.
func (a *OpenCodeAuth) SetNowFunc(now func() time.Time) {
	if a != nil && now != nil {
		a.nowFunc = now
	}
}

// SetPollWait injects the wait function used between device token polls.
func (a *OpenCodeAuth) SetPollWait(wait func(context.Context, time.Duration) error) {
	if a != nil && wait != nil {
		a.pollWait = wait
	}
}

// SetMinPollInterval overrides the minimum device token polling interval.
func (a *OpenCodeAuth) SetMinPollInterval(interval time.Duration) {
	if a != nil && interval >= 0 {
		a.minPollInterval = interval
	}
}

func (a *OpenCodeAuth) now() time.Time {
	if a != nil && a.nowFunc != nil {
		return a.nowFunc()
	}
	return time.Now()
}

func (a *OpenCodeAuth) wait(ctx context.Context, d time.Duration) error {
	if a != nil && a.pollWait != nil {
		return a.pollWait(ctx, d)
	}
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func defaultPollWait(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
			return nil
		}
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (a *OpenCodeAuth) client() *http.Client {
	if a != nil && a.httpClient != nil {
		return a.httpClient
	}
	return &http.Client{Timeout: httpTimeout}
}

func newJSONRequest(method, endpoint string, payload any) (*http.Request, error) {
	body, errMarshal := json.Marshal(payload)
	if errMarshal != nil {
		return nil, fmt.Errorf("opencode: encode request: %w", errMarshal)
	}
	req, err := http.NewRequest(method, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("opencode: create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", UserAgent)
	return req, nil
}

// StartDeviceFlow initiates the OpenCode device authorization flow.
func (a *OpenCodeAuth) StartDeviceFlow(ctx context.Context, server string) (*DeviceCodeResponse, error) {
	normalized, errServer := NormalizeServer(server)
	if errServer != nil {
		return nil, errServer
	}
	payload := map[string]any{
		"client_id":          ClientID,
		"supports_org_scope": true,
	}
	req, err := newJSONRequest(http.MethodPost, ServerEndpoint(normalized, "/auth/device/code"), payload)
	if err != nil {
		return nil, err
	}
	var code DeviceCodeResponse
	if _, _, _, errReq := doJSONRequest(ctx, a.client(), req, &code); errReq != nil {
		return nil, fmt.Errorf("opencode: device code request failed: %w", errReq)
	}
	if strings.TrimSpace(code.DeviceCode) == "" {
		return nil, fmt.Errorf("opencode: device code response missing device_code")
	}
	if strings.TrimSpace(code.UserCode) == "" {
		return nil, fmt.Errorf("opencode: device code response missing user_code")
	}
	if code.ExpiresIn <= 0 {
		return nil, fmt.Errorf("opencode: device code response missing expires_in")
	}
	if code.Interval <= 0 {
		code.Interval = int(defaultPollInterval / time.Second)
	}
	verificationURI, errVerification := ResolveAndValidateVerificationURL(normalized, code.VerificationURI)
	if errVerification != nil {
		return nil, fmt.Errorf("opencode: invalid verification URI: %w", errVerification)
	}
	verificationComplete, errComplete := ResolveAndValidateVerificationURL(normalized, code.VerificationURIComplete)
	if errComplete != nil {
		return nil, fmt.Errorf("opencode: invalid verification URI: %w", errComplete)
	}
	code.VerificationURI = verificationURI
	code.VerificationURIComplete = verificationComplete
	if code.VerificationURIComplete == "" {
		code.VerificationURIComplete = code.VerificationURI
	}
	if code.VerificationURIComplete == "" {
		return nil, fmt.Errorf("opencode: device code response missing verification URI")
	}
	return &code, nil
}

// WaitForAuthorization polls for the device grant, then fetches identity and organizations.
func (a *OpenCodeAuth) WaitForAuthorization(ctx context.Context, server string, code *DeviceCodeResponse, explicitOrgID string) (*AuthBundle, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	normalized, errServer := NormalizeServer(server)
	if errServer != nil {
		return nil, errServer
	}
	if code == nil {
		return nil, fmt.Errorf("opencode: device code is nil")
	}
	tokenData, errToken := a.PollForToken(ctx, normalized, code)
	if errToken != nil {
		return nil, errToken
	}
	identity, orgs, errLookup := a.lookupIdentityAndOrgs(ctx, normalized, tokenData.AccessToken)
	if errLookup != nil {
		return nil, errLookup
	}
	org, errSelect := SelectOrganization(orgs, explicitOrgID, tokenData.OrgID)
	if errSelect != nil {
		return nil, errSelect
	}
	return &AuthBundle{TokenData: tokenData, Identity: identity, Organization: org, Server: normalized}, nil
}

// PollForToken polls the device token endpoint until complete, expired, or cancelled.
func (a *OpenCodeAuth) PollForToken(ctx context.Context, server string, code *DeviceCodeResponse) (*TokenData, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	normalized, errServer := NormalizeServer(server)
	if errServer != nil {
		return nil, errServer
	}
	if code == nil {
		return nil, fmt.Errorf("opencode: device code is nil")
	}
	minInterval := a.minPollInterval
	if minInterval <= 0 {
		minInterval = 0
	}
	interval := time.Duration(code.Interval) * time.Second
	if interval <= 0 {
		interval = defaultPollInterval
	}
	if interval < minInterval {
		interval = minInterval
	}
	deadline := a.now().Add(maxPollDuration)
	if code.ExpiresIn > 0 {
		codeDeadline := a.now().Add(time.Duration(code.ExpiresIn) * time.Second)
		if codeDeadline.Before(deadline) {
			deadline = codeDeadline
		}
	}
	for {
		if errWait := a.wait(ctx, interval); errWait != nil {
			return nil, fmt.Errorf("opencode: device authorization cancelled: %w", errWait)
		}
		if !a.now().Before(deadline) {
			return nil, fmt.Errorf("opencode: device code expired")
		}
		token, errExchange := a.exchangeDeviceCode(ctx, normalized, code.DeviceCode)
		if errExchange == nil {
			return token, nil
		}
		if errors.Is(errExchange, errAuthorizationPending) {
			continue
		}
		if errors.Is(errExchange, errSlowDown) {
			interval += 5 * time.Second
			continue
		}
		return nil, errExchange
	}
}

func (a *OpenCodeAuth) exchangeDeviceCode(ctx context.Context, server, deviceCode string) (*TokenData, error) {
	payload := map[string]any{
		"grant_type":  deviceCodeGrantType,
		"device_code": strings.TrimSpace(deviceCode),
		"client_id":   ClientID,
	}
	req, err := newJSONRequest(http.MethodPost, ServerEndpoint(server, "/auth/device/token"), payload)
	if err != nil {
		return nil, err
	}
	body, _, _, errDo := doJSONRequest(ctx, a.client(), req, nil)
	if oauthErr, ok := parseOAuthError(body); ok {
		switch oauthErr.Error {
		case "authorization_pending":
			return nil, errAuthorizationPending
		case "slow_down":
			return nil, errSlowDown
		case "expired_token":
			return nil, fmt.Errorf("opencode: device code expired")
		case "access_denied":
			return nil, fmt.Errorf("opencode: authorization denied")
		default:
			if errDo != nil {
				return nil, fmt.Errorf("opencode: device authorization failed: %s", sanitizeOAuthCode(oauthErr.Error))
			}
		}
	}
	if errDo != nil {
		return nil, errDo
	}
	var token TokenData
	if errUnmarshal := json.Unmarshal(body, &token); errUnmarshal != nil {
		return nil, fmt.Errorf("opencode: invalid device token response")
	}
	return a.completeToken(&token)
}

func (a *OpenCodeAuth) completeToken(token *TokenData) (*TokenData, error) {
	if token == nil || strings.TrimSpace(token.AccessToken) == "" {
		return nil, fmt.Errorf("opencode: token response missing access_token")
	}
	if token.ExpiresIn > 0 {
		token.ExpiresAt = a.now().Unix() + token.ExpiresIn
	}
	return token, nil
}

type oauthErrorPayload struct {
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

func parseOAuthError(body []byte) (oauthErrorPayload, bool) {
	var payload oauthErrorPayload
	if len(body) == 0 || !ojson.ValidBytes(body) {
		return payload, false
	}
	if errUnmarshal := json.Unmarshal(body, &payload); errUnmarshal != nil || strings.TrimSpace(payload.Error) == "" {
		return payload, false
	}
	return payload, true
}

func sanitizeOAuthCode(code string) string {
	code = strings.ToLower(strings.TrimSpace(code))
	var b strings.Builder
	for _, r := range code {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "unknown_error"
	}
	return b.String()
}

// RefreshToken rotates an OpenCode refresh token with singleflight serialization.
func (a *OpenCodeAuth) RefreshToken(ctx context.Context, server, refreshToken string) (*TokenData, error) {
	normalized, errServer := NormalizeServer(server)
	if errServer != nil {
		return nil, errServer
	}
	refreshToken = strings.TrimSpace(refreshToken)
	if refreshToken == "" {
		return nil, fmt.Errorf("opencode: refresh token is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	key := normalized + "\x00" + refreshToken
	result, err, _ := openCodeRefreshGroup.Do(key, func() (any, error) {
		return a.refreshTokenOnce(context.WithoutCancel(ctx), normalized, refreshToken)
	})
	if err != nil {
		return nil, err
	}
	token, ok := result.(*TokenData)
	if !ok || token == nil {
		return nil, fmt.Errorf("opencode: refresh failed")
	}
	return token, nil
}

func (a *OpenCodeAuth) refreshTokenOnce(ctx context.Context, server, refreshToken string) (*TokenData, error) {
	payload := map[string]any{
		"grant_type":    "refresh_token",
		"refresh_token": refreshToken,
		"client_id":     ClientID,
	}
	req, err := newJSONRequest(http.MethodPost, ServerEndpoint(server, "/auth/device/token"), payload)
	if err != nil {
		return nil, err
	}
	body, status, _, errDo := doJSONRequest(ctx, a.client(), req, nil)
	if errDo != nil {
		if status == http.StatusBadRequest {
			if oauthErr, ok := parseOAuthError(body); ok && strings.EqualFold(strings.TrimSpace(oauthErr.Error), "invalid_grant") {
				return nil, &RefreshError{
					Code:       "invalid_grant",
					Message:    "invalid_grant",
					HTTPStatus: http.StatusUnauthorized,
					Retryable:  false,
				}
			}
		}
		var httpErr *HTTPError
		if errors.As(errDo, &httpErr) && httpErr != nil && httpErr.Status == http.StatusUnauthorized {
			return nil, &RefreshError{
				Code:       "unauthorized",
				Message:    "unauthorized",
				HTTPStatus: http.StatusUnauthorized,
				Retryable:  false,
			}
		}
		return nil, errDo
	}
	var token TokenData
	if errUnmarshal := json.Unmarshal(body, &token); errUnmarshal != nil {
		return nil, fmt.Errorf("opencode: invalid refresh response")
	}
	return a.completeToken(&token)
}

// Revoke revokes a refresh token at the OpenCode console.
func (a *OpenCodeAuth) Revoke(ctx context.Context, server, refreshToken string) error {
	normalized, errServer := NormalizeServer(server)
	if errServer != nil {
		return errServer
	}
	refreshToken = strings.TrimSpace(refreshToken)
	if refreshToken == "" {
		return fmt.Errorf("opencode: refresh token is required")
	}
	form := url.Values{}
	form.Set("token", refreshToken)
	form.Set("token_type_hint", "refresh_token")
	form.Set("client_id", ClientID)
	if ctx == nil {
		ctx = context.Background()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ServerEndpoint(normalized, "/auth/oauth/revoke"), strings.NewReader(form.Encode()))
	if err != nil {
		return fmt.Errorf("opencode: create revoke request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", UserAgent)
	_, _, _, errDo := doJSONRequest(ctx, a.client(), req, nil)
	return errDo
}

func (a *OpenCodeAuth) lookupIdentityAndOrgs(ctx context.Context, server, accessToken string) (Identity, []Organization, error) {
	var (
		wg       sync.WaitGroup
		identity Identity
		orgs     []Organization
		userErr  error
		orgsErr  error
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		identity, userErr = a.FetchIdentity(ctx, server, accessToken)
	}()
	go func() {
		defer wg.Done()
		orgs, orgsErr = a.FetchOrganizations(ctx, server, accessToken)
	}()
	wg.Wait()
	if userErr != nil {
		return Identity{}, nil, userErr
	}
	if orgsErr != nil {
		return Identity{}, nil, orgsErr
	}
	return identity, orgs, nil
}

// FetchIdentity loads the authenticated user profile.
func (a *OpenCodeAuth) FetchIdentity(ctx context.Context, server, accessToken string) (Identity, error) {
	normalized, errServer := NormalizeServer(server)
	if errServer != nil {
		return Identity{}, errServer
	}
	if strings.TrimSpace(accessToken) == "" {
		return Identity{}, fmt.Errorf("opencode: access token is required")
	}
	req, err := http.NewRequest(http.MethodGet, ServerEndpoint(normalized, "/api/user"), nil)
	if err != nil {
		return Identity{}, fmt.Errorf("opencode: create user request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(accessToken))
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", UserAgent)
	var identity Identity
	if _, _, _, errDo := doJSONRequest(ctx, a.client(), req, &identity); errDo != nil {
		return Identity{}, fmt.Errorf("opencode: user lookup failed: %w", errDo)
	}
	identity.ID = strings.TrimSpace(identity.ID)
	identity.Email = strings.TrimSpace(identity.Email)
	if identity.ID == "" {
		return Identity{}, fmt.Errorf("opencode: user lookup returned no id")
	}
	return identity, nil
}

// FetchOrganizations loads the user's organizations.
func (a *OpenCodeAuth) FetchOrganizations(ctx context.Context, server, accessToken string) ([]Organization, error) {
	normalized, errServer := NormalizeServer(server)
	if errServer != nil {
		return nil, errServer
	}
	if strings.TrimSpace(accessToken) == "" {
		return nil, fmt.Errorf("opencode: access token is required")
	}
	req, err := http.NewRequest(http.MethodGet, ServerEndpoint(normalized, "/api/orgs"), nil)
	if err != nil {
		return nil, fmt.Errorf("opencode: create orgs request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(accessToken))
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", UserAgent)
	var orgs []Organization
	if _, _, _, errDo := doJSONRequest(ctx, a.client(), req, &orgs); errDo != nil {
		return nil, fmt.Errorf("opencode: organizations lookup failed: %w", errDo)
	}
	out := make([]Organization, 0, len(orgs))
	for _, org := range orgs {
		org.ID = strings.TrimSpace(org.ID)
		org.Name = strings.TrimSpace(org.Name)
		if org.ID != "" {
			out = append(out, org)
		}
	}
	return out, nil
}

// SelectOrganization resolves the credential organization using grant scope, explicit selection, then sorted order.
func SelectOrganization(orgs []Organization, explicitOrgID, grantOrgID string) (Organization, error) {
	explicitOrgID = strings.TrimSpace(explicitOrgID)
	grantOrgID = strings.TrimSpace(grantOrgID)
	find := func(id string) (Organization, bool) {
		for _, org := range orgs {
			if strings.TrimSpace(org.ID) == id {
				return org, true
			}
		}
		return Organization{}, false
	}
	if grantOrgID != "" {
		org, ok := find(grantOrgID)
		if !ok {
			return Organization{}, fmt.Errorf("opencode: token organization %q is not available", grantOrgID)
		}
		if explicitOrgID != "" && explicitOrgID != grantOrgID {
			return Organization{}, fmt.Errorf("opencode: selected organization %q does not match token organization %q", explicitOrgID, grantOrgID)
		}
		return org, nil
	}
	if explicitOrgID != "" {
		org, ok := find(explicitOrgID)
		if !ok {
			return Organization{}, fmt.Errorf("opencode: selected organization %q is not available", explicitOrgID)
		}
		return org, nil
	}
	if len(orgs) == 0 {
		return Organization{}, nil
	}
	sorted := append([]Organization(nil), orgs...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].Name != sorted[j].Name {
			return sorted[i].Name < sorted[j].Name
		}
		return sorted[i].ID < sorted[j].ID
	})
	return sorted[0], nil
}
