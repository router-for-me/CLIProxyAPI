package cliproxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	log "github.com/sirupsen/logrus"
)

const (
	codexLiveModelsMaxSize = 8 << 20
	// codexLiveModelsClientVersion is sent as client_version so upstream lists
	// every model. The Codex client still hides models newer than itself
	// through each template's minimal_client_version.
	codexLiveModelsClientVersion = "99.0.0"
	// codexLiveModelsFetchTimeout bounds one fetch, body included, so a stalled
	// upstream cannot stop later retries.
	codexLiveModelsFetchTimeout = 30 * time.Second
)

// These are variables so tests can use a local server and short delays.
var (
	codexLiveModelsURL        = "https://chatgpt.com/backend-api/codex/models"
	codexLiveModelsTTL        = 3 * time.Hour
	codexLiveModelsRetryAfter = 10 * time.Minute
)

type codexLiveModelsEntry struct {
	// account is the ChatGPT account the entries belong to. A credential
	// replaced under the same auth ID with another account starts a new entry.
	account string
	// entries are the accepted upstream templates, converted on each
	// registration so callers get model definitions they may mutate.
	entries []map[string]any
	// due is when the next fetch is needed; zero means never fetched.
	due      time.Time
	fetching bool
	// timer starts the next fetch at due, without waiting for a registration.
	timer *time.Timer
}

// codexLiveModels caches, per Codex OAuth auth ID, the models its account
// lists upstream. Registration merges them with the static plan catalog.
var codexLiveModels = struct {
	sync.Mutex
	byAuth map[string]*codexLiveModelsEntry
}{byAuth: make(map[string]*codexLiveModelsEntry)}

// codexLiveModelsForAuth returns the cached upstream models for a Codex OAuth
// auth and starts a background refresh when the cache is stale. A refresh that
// changes the models re-registers the auth.
func (s *Service) codexLiveModelsForAuth(auth *coreauth.Auth) []*ModelInfo {
	if s == nil || auth == nil || auth.ID == "" || auth.Disabled {
		return nil
	}
	if cfg := s.currentConfig(); cfg != nil && cfg.Home.Enabled {
		return nil
	}
	account := codexAccountID(auth)
	codexLiveModels.Lock()
	defer codexLiveModels.Unlock()
	entry := codexLiveModels.byAuth[auth.ID]
	if entry == nil || entry.account != account {
		if entry != nil && entry.timer != nil {
			entry.timer.Stop()
		}
		entry = &codexLiveModelsEntry{account: account}
		codexLiveModels.byAuth[auth.ID] = entry
	}
	if !time.Now().Before(entry.due) && !entry.fetching && codexAccessToken(auth) != "" {
		entry.fetching = true
		go s.refreshCodexLiveModels(entry, auth.Clone())
	}
	return codexLiveModelInfos(entry.entries)
}

func codexLiveModelInfos(entries []map[string]any) []*ModelInfo {
	var models []*ModelInfo
	for _, entry := range entries {
		if info := registry.CodexModelInfoFromClientEntry(entry); info != nil {
			models = append(models, info)
		}
	}
	return models
}

// liveModelsContext is canceled when the service shuts down. Live model
// discovery for Codex and Devin runs under it.
func (s *Service) liveModelsContext() context.Context {
	s.cfgMu.RLock()
	ctx := s.antigravityContext
	s.cfgMu.RUnlock()
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func (s *Service) refreshCodexLiveModels(entry *codexLiveModelsEntry, auth *coreauth.Auth) {
	ctx := s.liveModelsContext()
	fetchCtx, cancel := context.WithTimeout(ctx, codexLiveModelsFetchTimeout)
	if s.coreManager != nil {
		fetchCtx = s.coreManager.WithAuthTransport(fetchCtx, auth)
	}
	entries, errFetch := fetchCodexLiveModels(fetchCtx, s.currentConfig(), auth)
	cancel()

	codexLiveModels.Lock()
	entry.fetching = false
	if ctx.Err() != nil || codexLiveModels.byAuth[auth.ID] != entry {
		// Shut down, or the auth was removed or now belongs to another account.
		codexLiveModels.Unlock()
		return
	}
	var accepted []map[string]any
	if errFetch == nil {
		// Only routable models that pass catalog validation are served, so a
		// registered model always has its own client template. Merging under
		// the lock keeps a replaced account's response out of the catalog.
		eligible := make([]map[string]any, 0, len(entries))
		for _, item := range entries {
			if registry.CodexModelInfoFromClientEntry(item) != nil {
				eligible = append(eligible, item)
			}
		}
		accepted = registry.MergeCodexClientLiveModels(eligible)
	}
	changed := false
	// Keep the last good list after a failure and retry sooner than the TTL.
	delay := codexLiveModelsRetryAfter
	if errFetch == nil {
		delay = codexLiveModelsTTL
		changed = !reflect.DeepEqual(codexLiveModelInfos(entry.entries), codexLiveModelInfos(accepted))
		entry.entries = accepted
	}
	entry.due = time.Now().Add(delay)
	if entry.timer != nil {
		entry.timer.Stop()
	}
	authID := auth.ID
	entry.timer = time.AfterFunc(delay, func() { s.codexLiveModelsDue(authID) })
	codexLiveModels.Unlock()

	if errFetch != nil {
		log.Warnf("codex live models: fetch for auth %s failed: %v", auth.ID, errFetch)
		return
	}
	if !changed {
		return
	}
	log.Infof("codex live models: auth %s now lists %d upstream models", auth.ID, len(accepted))
	if latest, ok := s.latestAuthForModelRegistration(auth.ID); ok && !latest.Disabled {
		s.refreshModelRegistrationForAuth(latest)
	}
}

// codexLiveModelsDue refreshes an auth's live models when its timer fires,
// and forgets auths that were removed or disabled.
func (s *Service) codexLiveModelsDue(authID string) {
	if s.liveModelsContext().Err() != nil {
		return
	}
	latest, ok := s.latestAuthForModelRegistration(authID)
	if !ok || latest.Disabled || !strings.EqualFold(latest.Provider, "codex") {
		codexLiveModels.Lock()
		delete(codexLiveModels.byAuth, authID)
		codexLiveModels.Unlock()
		return
	}
	s.codexLiveModelsForAuth(latest)
}

// fetchCodexLiveModels reads the account's model list from the Codex models
// API. It never refreshes tokens; an expired token is retried after the auth
// refresher re-registers the auth.
func fetchCodexLiveModels(ctx context.Context, cfg *config.Config, auth *coreauth.Auth) ([]map[string]any, error) {
	accessToken := codexAccessToken(auth)
	if accessToken == "" {
		return nil, fmt.Errorf("no usable access token")
	}
	req, errReq := http.NewRequestWithContext(ctx, http.MethodGet, codexLiveModelsURL+"?client_version="+codexLiveModelsClientVersion, nil)
	if errReq != nil {
		return nil, errReq
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Originator", "codex_cli_rs")
	if accountID := codexAccountID(auth); accountID != "" {
		req.Header.Set("Chatgpt-Account-Id", accountID)
	}

	resp, errDo := helps.NewProxyAwareHTTPClient(ctx, cfg, auth, 0).Do(req)
	if errDo != nil {
		return nil, errDo
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Debugf("codex live models: close response body: %v", errClose)
		}
	}()
	body, errRead := io.ReadAll(io.LimitReader(resp.Body, codexLiveModelsMaxSize))
	if errRead != nil {
		return nil, errRead
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	var payload struct {
		Models []map[string]any `json:"models"`
	}
	if errDecode := json.Unmarshal(body, &payload); errDecode != nil {
		return nil, fmt.Errorf("decode models: %w", errDecode)
	}
	if payload.Models == nil {
		return nil, fmt.Errorf("response has no models array")
	}
	return payload.Models, nil
}

// codexAccessToken returns the auth's access token when it has not expired.
func codexAccessToken(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	token, _ := auth.Metadata["access_token"].(string)
	token = strings.TrimSpace(token)
	if token == "" {
		return ""
	}
	if expiresAt, ok := auth.OuterExpirationTime(); ok && time.Now().After(expiresAt) {
		return ""
	}
	return token
}

func codexAccountID(auth *coreauth.Auth) string {
	accountID, _ := auth.Metadata["account_id"].(string)
	return strings.TrimSpace(accountID)
}
