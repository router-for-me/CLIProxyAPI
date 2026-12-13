package cliproxy

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	log "github.com/sirupsen/logrus"
)

const (
	devinLiveModelsMaxSize = 8 << 20
	// devinLiveModelsFetchTimeout bounds one fetch, body included, so a stalled
	// upstream cannot stop later retries.
	devinLiveModelsFetchTimeout = 30 * time.Second
)

// These are variables so tests can use short delays.
var (
	devinLiveModelsTTL        = 3 * time.Hour
	devinLiveModelsRetryAfter = 10 * time.Minute
)

type devinLiveModelsEntry struct {
	// key identifies the credential (API key and base URL). A credential
	// replaced under the same auth ID starts a new entry.
	key string
	// models is the account's last good model list; nil until fetched.
	models []*ModelInfo
	// due is when the next fetch is needed; zero means never fetched.
	due      time.Time
	fetching bool
	// timer starts the next fetch at due, without waiting for a registration.
	timer *time.Timer
}

// devinLiveModels caches, per Devin auth ID, the models Devin's API lists for
// that account. Registration uses it in place of the static catalog.
var devinLiveModels = struct {
	sync.Mutex
	byAuth map[string]*devinLiveModelsEntry
}{byAuth: make(map[string]*devinLiveModelsEntry)}

// devinModelsForAuth returns the models Devin lists for the auth, or the
// static catalog until the first fetch succeeds. It starts a background
// refresh when the cache is stale; a refresh that changes the list
// re-registers the auth.
func (s *Service) devinModelsForAuth(auth *coreauth.Auth) []*ModelInfo {
	if live := s.devinLiveModelsForAuth(auth); live != nil {
		return live
	}
	return registry.GetDevinModels()
}

func (s *Service) devinLiveModelsForAuth(auth *coreauth.Auth) []*ModelInfo {
	if s == nil || auth == nil || auth.ID == "" || auth.Disabled {
		return nil
	}
	if cfg := s.currentConfig(); cfg != nil && cfg.Home.Enabled {
		return nil
	}
	key := devinCredentialKey(auth)
	if key == "" {
		return nil
	}
	devinLiveModels.Lock()
	defer devinLiveModels.Unlock()
	entry := devinLiveModels.byAuth[auth.ID]
	if entry == nil || entry.key != key {
		if entry != nil && entry.timer != nil {
			entry.timer.Stop()
		}
		entry = &devinLiveModelsEntry{key: key}
		devinLiveModels.byAuth[auth.ID] = entry
	}
	if !time.Now().Before(entry.due) && !entry.fetching {
		entry.fetching = true
		go s.refreshDevinLiveModels(entry, auth.Clone())
	}
	return withDevinStaticMetadata(entry.models)
}

// withDevinStaticMetadata returns copies of live models, using the static
// catalog's definition where one exists. Static entries carry curated
// thinking levels that the live configs cannot express.
func withDevinStaticMetadata(live []*ModelInfo) []*ModelInfo {
	if live == nil {
		return nil
	}
	out := make([]*ModelInfo, 0, len(live))
	for _, model := range live {
		if static := registry.LookupDevinModel(model.ID); static != nil && static.ID == model.ID {
			out = append(out, static)
			continue
		}
		clone := *model
		out = append(out, &clone)
	}
	// Built-ins such as swe-1-6-slow stay listed even though upstream omits them.
	return registry.WithDevinBuiltins(out)
}

func (s *Service) refreshDevinLiveModels(entry *devinLiveModelsEntry, auth *coreauth.Auth) {
	ctx := s.liveModelsContext()
	fetchCtx, cancel := context.WithTimeout(ctx, devinLiveModelsFetchTimeout)
	if s.coreManager != nil {
		fetchCtx = s.coreManager.WithAuthTransport(fetchCtx, auth)
	}
	models, errFetch := fetchDevinLiveModels(fetchCtx, s.currentConfig(), auth)
	cancel()

	devinLiveModels.Lock()
	entry.fetching = false
	if ctx.Err() != nil || devinLiveModels.byAuth[auth.ID] != entry {
		// Shut down, or the auth was removed or its credential replaced.
		devinLiveModels.Unlock()
		return
	}
	changed := false
	// Keep the last good list after a failure and retry sooner than the TTL.
	delay := devinLiveModelsRetryAfter
	if errFetch == nil {
		// Merging under the lock keeps a replaced credential's list out of
		// the catalog the executor resolves wire UIDs from.
		registry.MergeDevinLiveModels(models)
		delay = devinLiveModelsTTL
		changed = !reflect.DeepEqual(entry.models, models)
		entry.models = models
	}
	entry.due = time.Now().Add(delay)
	if entry.timer != nil {
		entry.timer.Stop()
	}
	authID := auth.ID
	entry.timer = time.AfterFunc(delay, func() { s.devinLiveModelsDue(authID) })
	devinLiveModels.Unlock()

	if errFetch != nil {
		log.Warnf("devin live models: fetch for auth %s failed: %v", auth.ID, errFetch)
		return
	}
	if !changed {
		return
	}
	log.Infof("devin live models: auth %s now lists %d upstream models", auth.ID, len(models))
	if latest, ok := s.latestAuthForModelRegistration(auth.ID); ok && !latest.Disabled {
		s.refreshModelRegistrationForAuth(latest)
	}
}

// devinLiveModelsDue refreshes an auth's live models when its timer fires,
// and forgets auths that were removed or disabled.
func (s *Service) devinLiveModelsDue(authID string) {
	if s.liveModelsContext().Err() != nil {
		return
	}
	latest, ok := s.latestAuthForModelRegistration(authID)
	if !ok || latest.Disabled || !strings.EqualFold(latest.Provider, "devin") {
		devinLiveModels.Lock()
		delete(devinLiveModels.byAuth, authID)
		devinLiveModels.Unlock()
		return
	}
	s.devinLiveModelsForAuth(latest)
}

// fetchDevinLiveModels reads the account's model list from Devin's
// GetCliModelConfigs API.
func fetchDevinLiveModels(ctx context.Context, cfg *config.Config, auth *coreauth.Auth) ([]*ModelInfo, error) {
	apiKey, baseURL, _ := helps.DevinAuthCredentials(auth)
	if apiKey == "" {
		return nil, fmt.Errorf("no api key")
	}
	req, errReq := helps.NewDevinCliModelConfigsRequest(ctx, baseURL, apiKey)
	if errReq != nil {
		return nil, errReq
	}
	resp, errDo := helps.NewProxyAwareHTTPClient(ctx, cfg, auth, 0).Do(req)
	if errDo != nil {
		return nil, errDo
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Debugf("devin live models: close response body: %v", errClose)
		}
	}()
	body, errRead := io.ReadAll(io.LimitReader(resp.Body, devinLiveModelsMaxSize))
	if errRead != nil {
		return nil, errRead
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	configs, errParse := registry.ParseDevinModelConfigs(body)
	if errParse != nil {
		return nil, fmt.Errorf("decode model configs: %w", errParse)
	}
	return registry.DevinModelsFromConfigs(configs)
}

// devinCredentialKey fingerprints the credential so a cached list never
// outlives the API key it was fetched with.
func devinCredentialKey(auth *coreauth.Auth) string {
	apiKey, baseURL, _ := helps.DevinAuthCredentials(auth)
	if apiKey == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(baseURL + "\x00" + apiKey))
	return fmt.Sprintf("%x", sum[:8])
}
