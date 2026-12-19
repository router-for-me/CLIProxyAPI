package executor

import (
	"context"
	"fmt"
	"io"
	"net/http"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

func (e *CodexAutoExecutor) FetchResetHeaders(ctx context.Context, a *auth.Auth) (http.Header, error) {
	return e.httpExec.FetchResetHeaders(ctx, a)
}

// FetchResetHeaders reads account usage using the original OAuth grant, even
// when inference uses a delegated token. Never follow a redirect with it.
func (e *CodexExecutor) FetchResetHeaders(ctx context.Context, a *auth.Auth) (http.Header, error) {
	token, _ := a.Metadata["access_token"].(string)
	if token == "" || codexAuthUsesAPIKey(a) {
		return nil, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://chatgpt.com/backend-api/wham/usage", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "codex_cli_rs")
	req.Header.Set("Authorization", "Bearer "+token)
	id, _ := a.Metadata["account_id"].(string)
	if id == "" {
		if raw, ok := a.Metadata["id_token"].(string); ok {
			if claims, errParse := codex.ParseJWTToken(raw); errParse == nil {
				id = claims.GetAccountID()
			}
		}
	}
	if id != "" {
		req.Header.Set("ChatGPT-Account-Id", id)
	}
	client := *helps.NewUtlsHTTPClient(ctx, e.cfg, a, 0)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Debug("closing usage response failed")
		}
	}()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("usage status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	return helps.ParseCodexUsageHeaders(body), nil
}
