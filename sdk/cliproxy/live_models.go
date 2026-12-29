package cliproxy

import (
	"context"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/modelcatalog/discovery"
	log "github.com/sirupsen/logrus"
)

const (
	// liveModelSyncInterval is how often a credential's model list is read again.
	liveModelSyncInterval = time.Hour
	// liveModelSyncRetryBackoff is the wait before a failed read is retried.
	liveModelSyncRetryBackoff = 10 * time.Minute
	// liveModelSyncTick is how often credentials are checked for a due read,
	// which is also the longest a newly added credential waits for its first.
	liveModelSyncTick = 5 * time.Minute
	// liveModelSyncStartDelay lets the first auth load and token refresh finish.
	liveModelSyncStartDelay = 15 * time.Second
)

// liveModelState holds, per live model key, the models the provider reported
// that the catalog does not list, when the key is next due to be read, and the
// reads still running. Its zero value is ready to use.
type liveModelState struct {
	mu        sync.Mutex
	additions map[string][]*ModelInfo
	next      map[string]time.Time
	// running maps the key of each read in progress to a channel that is
	// closed when the read ends.
	running map[string]chan struct{}
}

func (st *liveModelState) get(key string) []*ModelInfo {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.additions[key]
}

// set stores the additions for a key and reports whether they changed, in
// which models they are or in any model's definition.
func (st *liveModelState) set(key string, additions []*ModelInfo) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	previous := st.additions[key]
	if len(additions) == 0 {
		delete(st.additions, key)
		return len(previous) > 0
	}
	if st.additions == nil {
		st.additions = make(map[string][]*ModelInfo)
	}
	st.additions[key] = additions
	return !reflect.DeepEqual(previous, additions)
}

// begin reports whether the key is due and no earlier read of it is still
// running. When it is, the read is recorded as running.
func (st *liveModelState) begin(key string, now time.Time) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	if _, running := st.running[key]; running {
		return false
	}
	if next, scheduled := st.next[key]; scheduled && now.Before(next) {
		return false
	}
	if st.running == nil {
		st.running = make(map[string]chan struct{})
	}
	st.running[key] = make(chan struct{})
	return true
}

// finish records that the key's read ended and when the key is due again. A
// zero next leaves the key unscheduled, so it is due at once.
func (st *liveModelState) finish(key string, next time.Time) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if done, ok := st.running[key]; ok {
		close(done)
		delete(st.running, key)
	}
	if next.IsZero() {
		delete(st.next, key)
		return
	}
	if st.next == nil {
		st.next = make(map[string]time.Time)
	}
	st.next[key] = next
}

// readDone returns a channel that is closed when no read of the key is
// running.
func (st *liveModelState) readDone(key string) <-chan struct{} {
	st.mu.Lock()
	defer st.mu.Unlock()
	if done, ok := st.running[key]; ok {
		return done
	}
	done := make(chan struct{})
	close(done)
	return done
}

// forget drops the key's additions and schedule, and reports whether it had
// additions.
func (st *liveModelState) forget(key string) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	_, had := st.additions[key]
	delete(st.additions, key)
	delete(st.next, key)
	return had
}

// retain drops the additions and schedule of every key not in active.
func (st *liveModelState) retain(active map[string]struct{}) {
	st.mu.Lock()
	defer st.mu.Unlock()
	for key := range st.additions {
		if _, ok := active[key]; !ok {
			delete(st.additions, key)
		}
	}
	for key := range st.next {
		if _, ok := active[key]; !ok {
			delete(st.next, key)
		}
	}
}

// liveModelsEnabled reports whether live model discovery is on for the provider.
// Home mode never reads them: its credentials are not held by this process.
func liveModelsEnabled(cfg *config.Config, provider string) bool {
	if cfg == nil || cfg.Home.Enabled {
		return false
	}
	switch provider {
	case "claude":
		return cfg.Claude.LiveModels
	case "codex":
		return cfg.Codex.LiveModels
	default:
		return false
	}
}

// liveModelCatalog returns the catalog a credential's discovered models are
// compared with. The registry keeps one definition per model ID and provider for
// every login, so the models of every Codex plan's catalog are shared.
func liveModelCatalog(provider string, listed []*ModelInfo) discovery.Catalog {
	catalog := discovery.Catalog{Listed: listed}
	if provider == "codex" {
		catalog.Shared = discovery.SharedDefinitions(registry.GetCodexProModels(), registry.GetCodexPlusModels(), registry.GetCodexTeamModels(), registry.GetCodexFreeModels())
	}
	return catalog
}

// liveModelAdditions builds definitions for the discovered models that the
// catalog list for this credential does not carry.
func liveModelAdditions(provider string, auth *coreauth.Auth, discovered []discovery.Model) []*ModelInfo {
	plan := discovery.Plan(auth)
	var listed []*ModelInfo
	switch provider {
	case "claude":
		listed = registry.GetClaudeModels()
	case "codex":
		listed = coreauth.CodexModelsForPlan(plan,
			registry.GetCodexProModels, registry.GetCodexPlusModels, registry.GetCodexTeamModels, registry.GetCodexFreeModels)
	}
	return discovery.Additions(provider, plan, discovered, liveModelCatalog(provider, listed))
}

// withLiveModels appends the models the provider reported for the credential
// that the catalog list does not carry. A catalog entry always wins for a model
// both know, so curated metadata is never replaced.
func (s *Service) withLiveModels(cfg *config.Config, auth *coreauth.Auth, models []*ModelInfo) []*ModelInfo {
	if s == nil {
		return models
	}
	provider, ok := discovery.Provider(auth)
	if !ok || !liveModelsEnabled(cfg, provider) {
		return models
	}
	additions := s.liveModels.get(discovery.CredentialKey(auth))
	if len(additions) == 0 {
		return models
	}
	return discovery.Merge(additions, liveModelCatalog(provider, models))
}

// startLiveModelSync keeps the models of Claude and Codex OAuth credentials in
// step with what the provider reports for each account until ctx ends.
func (s *Service) startLiveModelSync(ctx context.Context) {
	if s == nil || s.coreManager == nil {
		return
	}
	go func() {
		timer := time.NewTimer(liveModelSyncStartDelay)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			}
			s.syncLiveModels(ctx, time.Now())
			timer.Reset(liveModelSyncTick)
		}
	}()
}

// syncLiveModels starts a read of the provider model list for every credential
// that is due. Each read runs on its own goroutine, and a credential whose last
// read is still running is skipped, so a provider that is slow to answer holds
// up only its own credential. The reads carry no deadline of their own; ctx
// ends them when the service stops.
func (s *Service) syncLiveModels(ctx context.Context, now time.Time) {
	if s == nil || s.coreManager == nil {
		return
	}
	cfg := s.currentConfig()
	active := make(map[string]struct{})
	type read struct {
		auth     *coreauth.Auth
		provider string
		key      string
	}
	var reads []read
	for _, auth := range s.coreManager.List() {
		provider, ok := discovery.Provider(auth)
		if !ok {
			continue
		}
		key := discovery.CredentialKey(auth)
		if !liveModelsEnabled(cfg, provider) {
			if s.liveModels.forget(key) {
				s.refreshModelRegistrationForAuth(auth)
			}
			continue
		}
		active[key] = struct{}{}
		if s.liveModels.begin(key, now) {
			reads = append(reads, read{auth: auth, provider: provider, key: key})
		}
	}
	// Credentials removed, disabled, or replaced by another login lose what
	// was read for them, and are read afresh if they come back.
	s.liveModels.retain(active)
	for _, r := range reads {
		go s.readLiveModels(ctx, r.provider, r.auth, r.key, now)
	}
}

// readLiveModels reads one credential's model list and re-registers the
// credential when the models the catalog does not list changed. key is the
// credential's live model key when the read started. The read counts as
// running until the registration is done. A read whose credential or setting
// changed meanwhile is discarded and leaves no schedule behind.
func (s *Service) readLiveModels(ctx context.Context, provider string, auth *coreauth.Auth, key string, now time.Time) {
	var next time.Time
	defer func() { s.liveModels.finish(key, next) }()
	discovered, errFetch := discovery.Fetch(s.coreManager.WithAuthTransport(ctx, auth), s.currentConfig(), auth)

	// Discovery may have been turned off while the read ran, or the credential
	// removed, disabled, or replaced; what was read then belongs to no one.
	current, ok := s.coreManager.GetByID(auth.ID)
	if !ok {
		return
	}
	if currentProvider, eligible := discovery.Provider(current); !eligible || currentProvider != provider || discovery.CredentialKey(current) != key {
		return
	}
	if !liveModelsEnabled(s.currentConfig(), provider) {
		return
	}
	if errFetch != nil {
		next = now.Add(liveModelSyncRetryBackoff)
		log.WithFields(log.Fields{"provider": provider, "auth_id": auth.ID}).Debugf("live models: read failed, keeping the models found before: %v", errFetch)
		return
	}
	next = now.Add(liveModelSyncInterval)
	additions := liveModelAdditions(provider, current, discovered)
	if !s.liveModels.set(key, additions) {
		return
	}
	ids := make([]string, 0, len(additions))
	for _, addition := range additions {
		ids = append(ids, addition.ID)
	}
	log.WithFields(log.Fields{"provider": provider, "auth_id": auth.ID}).Infof("live models: credential adds %d model(s) the catalog does not list: %s", len(ids), strings.Join(ids, ", "))
	s.refreshModelRegistrationForAuth(current)
}
