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
// is read from Business AICode with the downscoped token that host accepts.
func (o *AntigravityAuth) FetchEnterpriseLoginProject(ctx context.Context, refreshToken, oauthClient, projectID string) (LoginProject, error) {
	projectID = NormalizeQuotaProjectID(projectID)
	if !ValidLoginProjectID(projectID) {
		return LoginProject{}, fmt.Errorf("antigravity: invalid enterprise project ID")
	}
	businessToken, errToken := o.exchangeBusinessAICodeAccessToken(ctx, refreshToken, oauthClient)
	if errToken != nil {
		return LoginProject{}, errToken
	}
	tier, location, errLicense := o.fetchEnterpriseLicense(ctx, businessToken, projectID)
	if errLicense != nil {
		return LoginProject{}, errLicense
	}
	return LoginProject{
		ID:              projectID,
		PaidTier:        tier,
		AuthMode:        AuthModeBusinessLicensedEnterprise,
		LicenseLocation: location,
	}, nil
}

// exchangeBusinessAICodeAccessToken exchanges a refresh token for an access
// token limited to BusinessAICodeScope, the scope Business AICode requires.
func (o *AntigravityAuth) exchangeBusinessAICodeAccessToken(ctx context.Context, refreshToken, oauthClient string) (string, error) {
	refreshToken = strings.TrimSpace(refreshToken)
	if refreshToken == "" {
		return "", fmt.Errorf("antigravity aicode token exchange: missing refresh token")
	}
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", refreshToken)
	// A refresh token is only redeemable by the OAuth client that issued it.
	clientID, clientSecret := OAuthClientCredentials(map[string]any{OAuthClientMetadataKey: oauthClient})
	form.Set("client_id", clientID)
	form.Set("client_secret", clientSecret)
	form.Set("scope", BusinessAICodeScope)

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
	token, _, errGrant := ParseAICodeTokenGrantForScope(body, BusinessAICodeScope)
	if errGrant != nil {
		return "", fmt.Errorf("antigravity aicode token exchange: %w", errGrant)
	}
	return token, nil
}

func (o *AntigravityAuth) fetchEnterpriseLicense(ctx context.Context, businessToken, projectID string) (tier, location string, err error) {
	endpointURL := BusinessAICodeAPIEndpoint + BusinessAICodeFetchLicensesPath
	req, errReq := http.NewRequestWithContext(ctx, http.MethodGet, endpointURL, nil)
	if errReq != nil {
		return "", "", fmt.Errorf("antigravity enterprise licence: create request: %w", errReq)
	}
	req.Header.Set("Authorization", "Bearer "+businessToken)
	req.Header.Set("User-Agent", o.shortUserAgent())
	if !ShouldOmitAntigravityUserProjectHeader(AuthModeBusinessLicensedEnterprise, endpointURL) {
		req.Header.Set("X-Goog-User-Project", projectID)
	}

	resp, errDo := noRedirectHTTPClient(o.httpClient).Do(req)
	if errDo != nil {
		return "", "", fmt.Errorf("antigravity enterprise licence: execute request: %w", errDo)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("antigravity enterprise licence: close body error: %v", errClose)
		}
	}()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		bodyBytes, errRead := io.ReadAll(io.LimitReader(resp.Body, maxAntigravityAuthErrorBodyBytes))
		if errRead != nil {
			return "", "", fmt.Errorf("antigravity enterprise licence: read response: %w", errRead)
		}
		detail := truncateUTF8Bytes(strings.TrimSpace(util.RedactCredentialSecrets(string(bodyBytes))), maxAntigravityAuthErrorMessageBytes)
		return "", "", &HTTPStatusError{
			StatusCodeValue: resp.StatusCode,
			Message:         fmt.Sprintf("antigravity enterprise licence: request failed with status %d: %s", resp.StatusCode, detail),
			RetryAfterValue: retryAfterFromHeaders(resp.Header),
			Body:            append([]byte(nil), bodyBytes...),
		}
	}

	body, errRead := readBoundedResponseBody(resp.Body, maxAntigravityAuthResponseBytes)
	if errRead != nil {
		return "", "", fmt.Errorf("antigravity enterprise licence: read response: %w", errRead)
	}
	if rpcErr, hasErr := ParseGoogleInBandRPCError(body); hasErr {
		return "", "", &HTTPStatusError{
			StatusCodeValue: MapGoogleRPCErrorToHTTPCode(rpcErr.Code, rpcErr.Status, rpcErr.IsScopeInsufficient),
			Message:         fmt.Sprintf("antigravity enterprise licence: in-band RPC error (%s)", rpcErr.Summary()),
			RetryAfterValue: retryAfterFromHeaders(resp.Header),
			Body:            append([]byte(nil), body...),
		}
	}
	tier, location = enterpriseLicense(body, projectID)
	if tier == "" {
		return "", "", fmt.Errorf("antigravity enterprise licence: the account holds no licence for this project")
	}
	return tier, location, nil
}

// enterpriseLicense returns the userTier and location of the licence that
// proves projectID is entitled, as SelectBusinessLicense decides. Only string
// tiers count, and a free tier is not an enterprise licence.
func enterpriseLicense(body []byte, projectID string) (tier, location string) {
	if !ojson.ValidBytes(body) {
		return "", ""
	}
	root := ojson.ParseBytes(body)
	if !root.IsObject() {
		return "", ""
	}
	usableTier := func(candidate ojson.Result) string {
		for _, field := range []string{"userTier", "user_tier"} {
			node := candidate.Get(field)
			if node.Type != ojson.String {
				continue
			}
			value := strings.TrimSpace(node.Str)
			if value == "" || strings.EqualFold(value, "free-tier") || !loginMetadataIDPattern.MatchString(value) {
				continue
			}
			return value
		}
		return ""
	}
	var licenses []BusinessLicense
	if node := root.Get("licenses"); node.IsArray() {
		for _, license := range node.Array() {
			entry := BusinessLicense{UserTier: usableTier(license), Location: DefaultBusinessLicenseLocation}
			for _, field := range []string{"projectId", "project_id"} {
				project := license.Get(field)
				if !project.Exists() || project.Type == ojson.Null {
					continue
				}
				// A project of any other JSON type still names one, and is never
				// the requested project.
				entry.ProjectID = strings.TrimSpace(project.Raw)
				if project.Type == ojson.String {
					entry.ProjectID = BusinessLicenseProjectID(project.Str)
				}
				if entry.ProjectID != "" {
					break
				}
			}
			if node := license.Get("location"); node.Type == ojson.String {
				entry.Location = NormalizeBusinessLicenseLocation(node.Str)
			}
			licenses = append(licenses, entry)
		}
	}
	selected, ok := SelectBusinessLicense(licenses, usableTier(root), projectID)
	if !ok {
		return "", ""
	}
	return selected.UserTier, selected.Location
}
