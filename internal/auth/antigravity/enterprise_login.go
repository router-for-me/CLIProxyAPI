package antigravity

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	log "github.com/sirupsen/logrus"
)

const (
	// AuthModePersonalConsumer is the auth_mode of a consumer Google account.
	AuthModePersonalConsumer = "personal_consumer"
	// AuthModeBusinessLicensedEnterprise is the auth_mode of a Google enterprise
	// subscription whose licence is bound to a customer Google Cloud project.
	AuthModeBusinessLicensedEnterprise = "business_licensed_enterprise"
	// AICodeFetchLicensesPath is the AICode path that lists the account licences.
	AICodeFetchLicensesPath = "/v1alpha:fetchLicenses"
)

// NormalizeLoginAuthMode validates the auth_mode requested for a login.
// An empty value means the caller did not choose a mode.
func NormalizeLoginAuthMode(raw string) (string, bool) {
	switch mode := strings.ToLower(strings.TrimSpace(raw)); mode {
	case "", AuthModePersonalConsumer, AuthModeBusinessLicensedEnterprise:
		return mode, true
	default:
		return "", false
	}
}

// FetchEnterpriseLoginProject verifies that the account holds an enterprise
// licence usable with projectID. Enterprise accounts are not onboarded through
// loadCodeAssist: the project is supplied by the administrator and the licence
// is read from Business AICode with a downscoped token.
func (o *AntigravityAuth) FetchEnterpriseLoginProject(ctx context.Context, refreshToken, projectID string) (LoginProject, error) {
	projectID = NormalizeQuotaProjectID(projectID)
	if !ValidLoginProjectID(projectID) {
		return LoginProject{}, fmt.Errorf("antigravity: invalid enterprise project ID")
	}
	aicodeToken, errToken := o.ExchangeAICodeAccessToken(ctx, refreshToken)
	if errToken != nil {
		return LoginProject{}, errToken
	}
	tier, errLicense := o.fetchEnterpriseLicenseTier(ctx, aicodeToken, projectID)
	if errLicense != nil {
		return LoginProject{}, errLicense
	}
	return LoginProject{ID: projectID, PaidTier: tier, AuthMode: AuthModeBusinessLicensedEnterprise, AICodeScopeVerified: true}, nil
}

// ExchangeAICodeAccessToken exchanges a refresh token for an access token that
// carries only the AICode scope, the only token AICode hosts accept.
func (o *AntigravityAuth) ExchangeAICodeAccessToken(ctx context.Context, refreshToken string) (string, error) {
	refreshToken = strings.TrimSpace(refreshToken)
	if refreshToken == "" {
		return "", fmt.Errorf("antigravity aicode token exchange: missing refresh token")
	}
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", refreshToken)
	form.Set("client_id", ClientID)
	form.Set("client_secret", ClientSecret)
	form.Set("scope", AICodeScope)

	req, errReq := http.NewRequestWithContext(ctx, http.MethodPost, TokenEndpoint, strings.NewReader(form.Encode()))
	if errReq != nil {
		return "", fmt.Errorf("antigravity aicode token exchange: create request: %w", errReq)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", o.shortUserAgent())

	resp, errDo := noRedirectHTTPClient(o.httpClient).Do(req)
	if errDo != nil {
		return "", fmt.Errorf("antigravity aicode token exchange: execute request: %w", errDo)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("antigravity aicode token exchange: close body error: %v", errClose)
		}
	}()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		bodyBytes, errRead := io.ReadAll(io.LimitReader(resp.Body, maxAntigravityAuthErrorMessageBytes+1))
		if errRead != nil {
			return "", fmt.Errorf("antigravity aicode token exchange: read response: %w", errRead)
		}
		msg := fmt.Sprintf("antigravity aicode token exchange: request failed: status %d", resp.StatusCode)
		if len(bodyBytes) <= maxAntigravityAuthErrorMessageBytes {
			if detail := FormatOAuthErrorBody(bodyBytes); detail != "" {
				msg += ": " + detail
			}
		}
		return "", &HTTPStatusError{StatusCodeValue: resp.StatusCode, Message: msg, RetryAfterValue: retryAfterFromHeaders(resp.Header)}
	}

	body, errRead := readBoundedResponseBody(resp.Body, AICodeTokenMaxResponseBytes)
	if errRead != nil {
		return "", fmt.Errorf("antigravity aicode token exchange: read response: %w", errRead)
	}
	token, _, errGrant := ParseAICodeTokenGrant(body)
	if errGrant != nil {
		return "", fmt.Errorf("antigravity aicode token exchange: %w", errGrant)
	}
	return token, nil
}

func (o *AntigravityAuth) fetchEnterpriseLicenseTier(ctx context.Context, aicodeToken, projectID string) (string, error) {
	endpointURL := BusinessAICodeAPIEndpoint + AICodeFetchLicensesPath
	req, errReq := http.NewRequestWithContext(ctx, http.MethodGet, endpointURL, nil)
	if errReq != nil {
		return "", fmt.Errorf("antigravity enterprise licence: create request: %w", errReq)
	}
	req.Header.Set("Authorization", "Bearer "+aicodeToken)
	req.Header.Set("User-Agent", o.shortUserAgent())
	if !ShouldOmitAntigravityUserProjectHeader(AuthModeBusinessLicensedEnterprise, endpointURL) {
		req.Header.Set("X-Goog-User-Project", projectID)
	}

	resp, errDo := noRedirectHTTPClient(o.httpClient).Do(req)
	if errDo != nil {
		return "", fmt.Errorf("antigravity enterprise licence: execute request: %w", errDo)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("antigravity enterprise licence: close body error: %v", errClose)
		}
	}()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		bodyBytes, errRead := io.ReadAll(io.LimitReader(resp.Body, maxAntigravityAuthErrorBodyBytes))
		if errRead != nil {
			return "", fmt.Errorf("antigravity enterprise licence: read response: %w", errRead)
		}
		detail := truncateUTF8Bytes(strings.TrimSpace(util.RedactCredentialSecrets(string(bodyBytes))), maxAntigravityAuthErrorMessageBytes)
		return "", &HTTPStatusError{
			StatusCodeValue: resp.StatusCode,
			Message:         fmt.Sprintf("antigravity enterprise licence: request failed with status %d: %s", resp.StatusCode, detail),
			RetryAfterValue: retryAfterFromHeaders(resp.Header),
			Body:            append([]byte(nil), bodyBytes...),
		}
	}

	body, errRead := readBoundedResponseBody(resp.Body, maxAntigravityAuthResponseBytes)
	if errRead != nil {
		return "", fmt.Errorf("antigravity enterprise licence: read response: %w", errRead)
	}
	if rpcErr, hasErr := ParseGoogleInBandRPCError(body); hasErr {
		return "", &HTTPStatusError{
			StatusCodeValue: MapGoogleRPCErrorToHTTPCode(rpcErr.Code, rpcErr.Status, rpcErr.IsScopeInsufficient),
			Message:         fmt.Sprintf("antigravity enterprise licence: in-band RPC error (%s)", rpcErr.Summary()),
			RetryAfterValue: retryAfterFromHeaders(resp.Header),
			Body:            append([]byte(nil), body...),
		}
	}
	tier := enterpriseLicenseTier(body)
	if tier == "" {
		return "", fmt.Errorf("antigravity enterprise licence: no licence returned for the account")
	}
	return tier, nil
}

// enterpriseLicenseTier returns the first licence userTier, falling back to the
// top-level userTier. A free tier is not an enterprise licence.
func enterpriseLicenseTier(body []byte) string {
	if !ojson.ValidBytes(body) {
		return ""
	}
	root := ojson.ParseBytes(body)
	if !root.IsObject() {
		return ""
	}
	candidates := make([]ojson.Result, 0, 4)
	if licenses := root.Get("licenses"); licenses.IsArray() {
		candidates = append(candidates, licenses.Array()...)
	}
	candidates = append(candidates, root)
	for _, candidate := range candidates {
		for _, field := range []string{"userTier", "user_tier"} {
			tier := strings.TrimSpace(candidate.Get(field).String())
			if tier == "" || strings.EqualFold(tier, "free-tier") || !loginMetadataIDPattern.MatchString(tier) {
				continue
			}
			return tier
		}
	}
	return ""
}
