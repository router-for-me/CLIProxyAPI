package helps

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

const (
	// CodexClientVersion is the codex-tui version the Codex executors present.
	// The Codex model list omits models that need a newer client.
	CodexClientVersion = "0.180.0"
	// CodexUserAgent is the User-Agent of the codex-tui version above.
	CodexUserAgent = "codex-tui/" + CodexClientVersion + " (Mac OS 26.5.2; arm64) iTerm.app/3.6.11 (codex-tui; " + CodexClientVersion + ")"
	// CodexOriginator is the Originator header codex-tui sends.
	CodexOriginator = "codex-tui"

	// ModelListMaxBodyBytes caps the size of a provider model list response.
	ModelListMaxBodyBytes = 8 << 20

	claudeModelListAPIVersion = "2023-06-01"
	claudeModelListOAuthBeta  = "oauth-2025-04-20"
)

// NewClaudeModelListRequest builds a request for Anthropic's model list with a
// Claude OAuth access token. It carries the Claude Code identity the executor
// uses by default, including any upstream.claude.header-defaults.
func NewClaudeModelListRequest(ctx context.Context, cfg *config.Config, endpoint, accessToken string) (*http.Request, error) {
	req, errRequest := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if errRequest != nil {
		return nil, fmt.Errorf("create Claude model list request: %w", errRequest)
	}
	ApplyClaudeDefaultDeviceProfileHeaders(req, cfg)
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Anthropic-Version", claudeModelListAPIVersion)
	req.Header.Set("Anthropic-Beta", claudeModelListOAuthBeta)
	return req, nil
}

// NewCodexModelListRequest builds a request for the Codex model list with a
// Codex OAuth access token and the codex-tui identity the executor sends,
// including the configured Codex header-defaults User-Agent.
func NewCodexModelListRequest(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth, endpoint, accessToken string) (*http.Request, error) {
	req, errRequest := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if errRequest != nil {
		return nil, fmt.Errorf("create Codex model list request: %w", errRequest)
	}
	userAgent := CodexUserAgent
	if cfg != nil {
		if configured := strings.TrimSpace(cfg.CodexHeaderDefaults.UserAgent); configured != "" {
			userAgent = configured
		}
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Originator", CodexOriginator)
	if auth != nil && auth.Metadata != nil {
		if accountID, ok := auth.Metadata["account_id"].(string); ok && strings.TrimSpace(accountID) != "" {
			req.Header.Set("Chatgpt-Account-Id", strings.TrimSpace(accountID))
		}
	}
	return req, nil
}

// FetchModelList sends a model list request through the credential's proxy
// settings, with the TLS fingerprint the executors use for the provider host,
// and returns the body of a successful answer. The credential's own header
// overrides are applied last, as the executors do. It sets no deadline of its
// own: the request context ends it.
func FetchModelList(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth, req *http.Request) ([]byte, error) {
	if auth != nil {
		util.ApplyCustomHeadersFromAttrs(req, auth.Attributes)
	}
	resp, errDo := NewUtlsHTTPClient(ctx, cfg, auth, 0).Do(req)
	if errDo != nil {
		return nil, fmt.Errorf("model list request failed: %w", errDo)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Debugf("model list: close response body: %v", errClose)
		}
	}()
	body, errRead := io.ReadAll(io.LimitReader(resp.Body, ModelListMaxBodyBytes+1))
	if errRead != nil {
		return nil, fmt.Errorf("read model list response: %w", errRead)
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("model list request returned status %d", resp.StatusCode)
	}
	if len(body) > ModelListMaxBodyBytes {
		return nil, fmt.Errorf("model list response exceeds %d bytes", ModelListMaxBodyBytes)
	}
	return body, nil
}
