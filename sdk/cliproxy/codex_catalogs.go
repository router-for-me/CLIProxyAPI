package cliproxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

func (s *Service) startCodexCatalogRefresh(ctx context.Context) func() {
	r := s.startCatalogRefresh(ctx, "codex")
	return func() {
		r.cancel()
		<-r.done
	}
}

func (s *Service) fetchCodexCatalog(ctx context.Context, a *coreauth.Auth) error {
	ctx = s.coreManager.WithAuthTransport(ctx, a)
	identity := catalogIdentityFor(a)
	const version = "0.177.1"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://chatgpt.com/backend-api/codex/models?client_version="+version, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+identity.token)
	if account := identity.account; account != "" {
		req.Header.Set("Chatgpt-Account-Id", account)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Originator", "codex_cli_rs")
	req.Header.Set("User-Agent", "codex_cli_rs/"+version)
	client := helps.NewProxyAwareHTTPClient(ctx, s.currentConfig(), a, 0)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Debug("codex: model directory response close failed")
		}
	}()
	var catalog *coreauth.CodexCatalog
	switch resp.StatusCode {
	case http.StatusOK:
		const maxSize = 8 << 20
		body, errRead := io.ReadAll(io.LimitReader(resp.Body, maxSize+1))
		if errRead != nil || len(body) > maxSize {
			return errors.New("cannot read Codex model directory")
		}
		catalog, err = coreauth.ParseCodexCatalog(body, time.Now())
		if err != nil {
			return err
		}
	case http.StatusUnauthorized, http.StatusForbidden:
		// Revoke immediately. A transient failure never extends the snapshot TTL.
		catalog = &coreauth.CodexCatalog{}
	default:
		return errors.New("Codex model directory unavailable")
	}
	_, _, err = s.coreManager.Modify(coreauth.WithSkipPersist(ctx), a.ID, a.RegistrationEpoch, func(current *coreauth.Auth) error {
		if !current.CanDiscoverCodexModels(time.Now()) || catalogIdentityFor(current) != identity || current.CodexCatalog != a.CodexCatalog {
			return errors.New("Codex model directory request superseded")
		}
		current.CodexCatalog = catalog
		return ctx.Err()
	})
	return err
}
