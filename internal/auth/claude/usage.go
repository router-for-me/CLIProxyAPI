package claude

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	log "github.com/sirupsen/logrus"
)

const (
	// UsageURL is Anthropic's OAuth usage endpoint returning live 5h and 7d window utilization.
	UsageURL = "https://api.anthropic.com/api/oauth/usage"

	claudeOAuthUsageUserAgent = "claude-cli/2.1.280 (external, cli)"
	claudeOAuthUsageBeta      = "oauth-2025-04-20"
)

// FetchOAuthUsage retrieves the raw JSON response from Anthropic's OAuth usage endpoint.
func (o *ClaudeAuth) FetchOAuthUsage(ctx context.Context, accessToken string) ([]byte, error) {
	if o == nil || o.httpClient == nil {
		return nil, fmt.Errorf("fetch Claude OAuth usage: HTTP client is nil")
	}
	accessToken = strings.TrimSpace(accessToken)
	if accessToken == "" {
		return nil, fmt.Errorf("fetch Claude OAuth usage: access token is empty")
	}
	req, errRequest := http.NewRequestWithContext(ctx, http.MethodGet, UsageURL, nil)
	if errRequest != nil {
		return nil, fmt.Errorf("create Claude OAuth usage request: %w", errRequest)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", claudeOAuthUsageUserAgent)
	req.Header.Set("anthropic-beta", claudeOAuthUsageBeta)
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Cache-Control", "no-cache")
	req.Header.Set("Connection", "close")
	req.Close = true

	resp, errDo := o.httpClient.Do(req)
	if errDo != nil {
		return nil, fmt.Errorf("fetch Claude OAuth usage: %w", errDo)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("failed to close Claude OAuth usage response body: %v", errClose)
		}
	}()
	body, errRead := readClaudeOAuthResponseBody(resp)
	if errRead != nil {
		return nil, fmt.Errorf("read Claude OAuth usage response: %w", errRead)
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("fetch Claude OAuth usage failed with status %d", resp.StatusCode)
	}
	if resp.Request == nil || resp.Request.URL == nil ||
		!strings.EqualFold(resp.Request.URL.Scheme, "https") ||
		!strings.EqualFold(resp.Request.URL.Hostname(), "api.anthropic.com") ||
		(resp.Request.URL.Port() != "" && resp.Request.URL.Port() != "443") ||
		resp.Request.URL.Path != "/api/oauth/usage" {
		return nil, fmt.Errorf("fetch Claude OAuth usage redirected off endpoint")
	}
	return body, nil
}
