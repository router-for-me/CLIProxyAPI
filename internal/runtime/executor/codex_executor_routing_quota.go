package executor

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

// FetchRoutingQuota queries ChatGPT usage using the original OAuth partition,
// even when inference uses SIWC. API-key accounts have no ChatGPT quota probe.
func (e *CodexExecutor) FetchRoutingQuota(ctx context.Context, auth *cliproxyauth.Auth) (http.Header, error) {
	if auth == nil || codexAuthUsesAPIKey(auth) {
		return nil, nil
	}
	token, _ := auth.Metadata["access_token"].(string)
	if strings.TrimSpace(token) == "" {
		return nil, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://chatgpt.com/backend-api/wham/usage", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "codex_cli_rs")
	accountID, _ := auth.Metadata["account_id"].(string)
	if accountID == "" {
		if idToken, _ := auth.Metadata["id_token"].(string); idToken != "" {
			if claims, errParse := codex.ParseJWTToken(idToken); errParse == nil {
				accountID = claims.GetAccountID()
			}
		}
	}
	if accountID != "" {
		req.Header.Set("ChatGPT-Account-Id", accountID)
	}
	client := *helps.NewUtlsHTTPClient(ctx, e.cfg, auth, 0)
	// Do not forward OAuth material to a redirect target.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Debug("codex routing quota: failed to close response body")
		}
	}()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("codex routing quota: HTTP %d", resp.StatusCode)
	}
	const maxQuotaBody = 1024 * 1024
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxQuotaBody+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxQuotaBody {
		return nil, fmt.Errorf("codex routing quota: response too large")
	}
	return helps.ParseCodexUsageRoutingHeaders(body)
}

func (e *CodexAutoExecutor) FetchRoutingQuota(ctx context.Context, auth *cliproxyauth.Auth) (http.Header, error) {
	return e.httpExec.FetchRoutingQuota(ctx, auth)
}

var _ cliproxyauth.RoutingQuotaFetcher = (*CodexAutoExecutor)(nil)
