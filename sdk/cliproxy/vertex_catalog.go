package cliproxy

import (
	"context"
	"crypto/sha256"
	"slices"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

type vertexCatalogKey struct {
	epoch, version uint64
	digest         [sha256.Size]byte
}

func vertexKey(a *coreauth.Auth, cfg *config.Config) (vertexCatalogKey, bool) {
	if a == nil || a.Disabled || a.Status == coreauth.StatusDisabled || !strings.EqualFold(strings.TrimSpace(a.Provider), "vertex") {
		return vertexCatalogKey{}, false
	}
	if (cfg != nil && cfg.Home.Enabled) || !sdkAuth.OAuthProviderEnabled(cfg, "vertex") || a.AuthKind() == coreauth.AuthKindAPIKey {
		return vertexCatalogKey{}, false
	}
	sa, _ := a.Metadata["service_account"].(map[string]any)
	if len(sa) == 0 || resolveConfigVertexCompatKeyForConfig(cfg, a) != nil {
		return vertexCatalogKey{}, false
	}
	// CredentialVersion does not track edits to the service account JSON or proxy.
	proxy := strings.TrimSpace(a.ProxyURL)
	if proxy == "" && cfg != nil {
		proxy = strings.TrimSpace(cfg.ProxyURL)
	}
	data, errMarshal := json.Marshal([]any{sa, a.Metadata["project_id"], a.Metadata["project"], a.Metadata["location"], proxy})
	if errMarshal != nil {
		return vertexCatalogKey{}, false
	}
	return vertexCatalogKey{a.RegistrationEpoch, a.CredentialVersion, sha256.Sum256(data)}, true
}

// Entries are immutable. A pending refresh carries the previous matching IDs.
type vertexCatalog struct {
	key     vertexCatalogKey
	expires time.Time
	ids     []string
	cancel  context.CancelFunc
}

func (c *vertexCatalog) needsRefresh(key vertexCatalogKey) bool {
	return c == nil || c.key != key || (c.cancel == nil && !time.Now().Before(c.expires))
}

func (s *Service) vertexCatalog(id string) *vertexCatalog {
	s.vertexMu.Lock()
	defer s.vertexMu.Unlock()
	return s.vertexCatalogs[id]
}

func (s *Service) currentVertexAuth(id string, key vertexCatalogKey) (*coreauth.Auth, *config.Config) {
	a, _ := s.latestAuthForModelRegistration(id)
	cfg := s.currentConfig()
	if current, ok := vertexKey(a, cfg); !ok || current != key {
		return nil, nil
	}
	return a, cfg
}

func (s *Service) cancelStaleVertexCatalog(id string) {
	if s == nil {
		return
	}
	s.vertexMu.Lock()
	defer s.vertexMu.Unlock()
	c := s.vertexCatalogs[id]
	if c == nil {
		return
	}
	// A delayed removal or disabled snapshot must not cancel a new registration.
	if a, _ := s.currentVertexAuth(id, c.key); a == nil {
		delete(s.vertexCatalogs, id)
		if c.cancel != nil {
			c.cancel()
		}
	}
}

func (s *Service) startVertexDiscovery(ctx context.Context, id string, key vertexCatalogKey) {
	s.cfgMu.RLock()
	if s.antigravityContext != nil {
		ctx = s.antigravityContext // Service.Run owns background model probes.
	}
	s.cfgMu.RUnlock()

	s.vertexMu.Lock()
	defer s.vertexMu.Unlock()
	previous := s.vertexCatalogs[id]
	if s.shutdownCleanupStarted.Load() || ctx.Err() != nil || !previous.needsRefresh(key) {
		return
	}
	if previous != nil && previous.key != key {
		// Only a current registration may replace another credential's lookup.
		if a, _ := s.currentVertexAuth(id, key); a == nil {
			return
		}
		if previous.cancel != nil {
			previous.cancel()
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	pending := &vertexCatalog{key: key, cancel: cancel}
	if previous != nil && previous.key == key {
		pending.ids = previous.ids
	}
	if s.vertexCatalogs == nil {
		s.vertexCatalogs = make(map[string]*vertexCatalog)
	}
	if s.vertexSlots == nil {
		s.vertexSlots = make(chan struct{}, modelRegistrationMaxWorkersPerCategory)
	}
	s.vertexCatalogs[id] = pending
	s.vertexWorkers.Go(func() {
		defer cancel()
		s.discoverVertexModels(ctx, id, pending)
	})
}

func (s *Service) discoverVertexModels(ctx context.Context, id string, pending *vertexCatalog) {
	// Limit OAuth and listing together without blocking model registration.
	var ids []string
	select {
	case s.vertexSlots <- struct{}{}:
		// Credentials and proxy settings may have changed while queued.
		if a, cfg := s.currentVertexAuth(id, pending.key); a != nil && ctx.Err() == nil {
			var errList error
			ids, errList = executor.NewGeminiVertexExecutor(cfg).ListModels(s.coreManager.WithAuthTransport(ctx, a), a)
			if errList != nil && ctx.Err() == nil {
				log.WithError(errList).Debug("vertex: publisher discovery failed")
			}
		}
		<-s.vertexSlots
	case <-ctx.Done():
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	a, _ := s.currentVertexAuth(id, pending.key)
	s.vertexMu.Lock()
	if s.vertexCatalogs[id] != pending {
		s.vertexMu.Unlock()
		return
	}
	if a == nil || ctx.Err() != nil {
		delete(s.vertexCatalogs, id)
		if a != nil && len(pending.ids) != 0 {
			// A cancelled registration can retry without losing its last complete catalog.
			s.vertexCatalogs[id] = &vertexCatalog{key: pending.key, ids: pending.ids}
		}
		s.vertexMu.Unlock()
		return
	}
	ttl := registry.ModelsRefreshInterval
	if len(ids) == 0 {
		ttl = 5 * time.Minute
	}
	s.vertexCatalogs[id] = &vertexCatalog{key: pending.key, ids: ids, expires: time.Now().Add(ttl)}
	s.vertexMu.Unlock()
	if !slices.Equal(ids, pending.ids) {
		s.completeModelRegistrationForAuth(ctx, a)
	}
}

func (s *Service) stopVertexDiscovery(ctx context.Context) error {
	// Shutdown sets shutdownCleanupStarted before taking vertexMu, so no
	// worker can be added once draining begins, even without Service.Run.
	s.vertexMu.Lock()
	if s.vertexCatalogs == nil {
		s.vertexMu.Unlock()
		return nil
	}
	for _, c := range s.vertexCatalogs {
		if c.cancel != nil {
			c.cancel()
		}
	}
	s.vertexCatalogs = nil
	s.vertexMu.Unlock()

	done := make(chan struct{})
	go func() {
		s.vertexWorkers.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
