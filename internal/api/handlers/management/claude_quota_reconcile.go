package management

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func (h *Handler) reconcileClaudeUsageAPICall(
	ctx context.Context,
	auth *coreauth.Auth,
	finalReq *http.Request,
	tokenResolved bool,
	token string,
	statusCode int,
	respBody []byte,
	observedAt time.Time,
) {
	if h == nil || h.authManager == nil || auth == nil || finalReq == nil || !tokenResolved {
		return
	}
	if finalReq.Method != http.MethodGet || statusCode != http.StatusOK {
		return
	}
	if !strings.EqualFold(strings.TrimSpace(auth.Provider), "claude") {
		return
	}
	if !isAnthropicOAuthUsageURL(finalReq.URL) || !isAnthropicHostHeader(finalReq.Host) {
		return
	}
	if !authHeaderMatchesBearerToken(finalReq.Header.Get("Authorization"), token) {
		return
	}
	h.authManager.ReconcileClaudeUsageQuota(ctx, auth, respBody, observedAt)
}

func isAnthropicHostHeader(host string) bool {
	host = strings.TrimSpace(host)
	if host == "" {
		return true
	}
	return strings.EqualFold(host, "api.anthropic.com") || strings.EqualFold(host, "api.anthropic.com:443")
}

func isAnthropicOAuthUsageURL(target *url.URL) bool {
	if target == nil {
		return false
	}
	port := target.Port()
	return strings.EqualFold(target.Scheme, "https") &&
		strings.EqualFold(target.Hostname(), "api.anthropic.com") &&
		(port == "" || port == "443") &&
		target.Path == "/api/oauth/usage"
}

func authHeaderMatchesBearerToken(headerValue, token string) bool {
	if token == "" {
		return false
	}
	trimmed := strings.TrimSpace(headerValue)
	if len(trimmed) < 7 || !strings.EqualFold(trimmed[:7], "bearer ") {
		return false
	}
	return strings.TrimSpace(trimmed[7:]) == token
}
