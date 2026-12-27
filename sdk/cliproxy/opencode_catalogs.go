package cliproxy

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sync"
	"time"

	opencodeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/opencode"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const openCodeCatalogRetryDelay = 5 * time.Minute
const openCodeCatalogWorkers = 4

var errOpenCodeCatalogSuperseded = errors.New("opencode: catalog refresh superseded")

type openCodeCatalogRefresher struct {
	coreauth.NoopHook
	service    *Service
	cancel     context.CancelFunc
	done       chan struct{}
	wake       chan struct{}
	jobs       chan *openCodeCatalogJob
	results    chan *openCodeCatalogJob
	removeHook func()
	pending    sync.Map
	waiting    []*openCodeCatalogJob
	states     map[string]*openCodeCatalogState
	inFlight   map[string]*openCodeCatalogJob
}

type openCodeCatalogIdentity struct {
	epoch, credentialVersion    uint64
	server, orgID, token, grant string
	proxy                       string
}

func openCodeCatalogIdentityFor(auth *coreauth.Auth) openCodeCatalogIdentity {
	server := ""
	if resolved, errServer := sdkauth.ResolveOpenCodeServer(auth); errServer == nil {
		server = resolved
	}
	return openCodeCatalogIdentity{
		epoch:             auth.RegistrationEpoch,
		credentialVersion: auth.CredentialVersion,
		server:            server,
		orgID:             sdkauth.OpenCodeOrgID(auth),
		token:             sdkauth.OpenCodeAccessToken(auth),
		grant:             sdkauth.OpenCodeRefreshToken(auth),
		proxy:             auth.ProxyURL,
	}
}

type openCodeCatalogState struct {
	identity openCodeCatalogIdentity
	catalog  *opencodeauth.Catalog
	disabled bool
	refresh  bool
	retryAt  time.Time
}

type openCodeCatalogJob struct {
	ctx        context.Context
	cancel     context.CancelFunc
	auth       *coreauth.Auth
	identity   openCodeCatalogIdentity
	retryDelay time.Duration
	retry      bool
}

func (s *Service) startOpenCodeCatalogRefresh(ctx context.Context) *openCodeCatalogRefresher {
	if s == nil || s.coreManager == nil {
		return nil
	}
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
	if s.openCodeCatalogs != nil {
		return s.openCodeCatalogs
	}
	ctx, cancel := context.WithCancel(ctx)
	r := &openCodeCatalogRefresher{
		service: s, cancel: cancel, done: make(chan struct{}), wake: make(chan struct{}, 1),
		jobs: make(chan *openCodeCatalogJob, 1), results: make(chan *openCodeCatalogJob, 1),
		states: make(map[string]*openCodeCatalogState), inFlight: make(map[string]*openCodeCatalogJob),
	}
	r.removeHook = s.coreManager.AddHook(r)
	s.openCodeCatalogs = r
	go r.run(ctx)
	return r
}

func (*openCodeCatalogRefresher) NeedsOriginalRequestOnResult() bool { return false }

func (r *openCodeCatalogRefresher) OnAuthRegistered(ctx context.Context, auth *coreauth.Auth) {
	r.OnAuthUpdated(ctx, auth)
}

func (r *openCodeCatalogRefresher) OnAuthUpdated(_ context.Context, auth *coreauth.Auth) {
	if auth == nil || auth.Provider != opencodeauth.ProviderID {
		return
	}
	r.pending.Store(auth.ID, struct{}{})
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

func (r *openCodeCatalogRefresher) run(ctx context.Context) {
	var workers sync.WaitGroup
	for range openCodeCatalogWorkers {
		workers.Go(func() {
			for {
				select {
				case <-ctx.Done():
					return
				case job := <-r.jobs:
					_ = r.fetch(job)
					job.cancel()
					select {
					case r.results <- job:
					case <-ctx.Done():
						return
					}
				}
			}
		})
	}
	defer func() {
		r.removeHook()
		r.cancel()
		workers.Wait()
		close(r.done)
	}()
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	r.reconcile(ctx, time.Now())
	for {
		var jobs chan *openCodeCatalogJob
		var next *openCodeCatalogJob
		if len(r.waiting) != 0 {
			jobs, next = r.jobs, r.waiting[0]
		}
		select {
		case <-ctx.Done():
			return
		case jobs <- next:
			r.waiting[0] = nil
			r.waiting = r.waiting[1:]
		case <-r.wake:
			r.pending.Range(func(key, _ any) bool {
				r.pending.Delete(key)
				r.reconcileID(ctx, key.(string), time.Now())
				return ctx.Err() == nil
			})
		case now := <-ticker.C:
			r.reconcile(ctx, now)
		case job := <-r.results:
			now := time.Now()
			r.finish(job, now)
			r.reconcileID(ctx, job.auth.ID, now)
		}
	}
}

func (r *openCodeCatalogRefresher) finish(job *openCodeCatalogJob, now time.Time) {
	if r.inFlight[job.auth.ID] != job {
		return
	}
	delete(r.inFlight, job.auth.ID)
	if state := r.states[job.auth.ID]; state != nil && state.identity == job.identity {
		if !job.retry {
			state.retryAt = time.Time{}
			state.refresh = false
			return
		}
		delay := openCodeCatalogRetryDelay
		if job.retryDelay > 0 {
			delay = job.retryDelay
		}
		state.retryAt = now.Add(delay)
		state.refresh = true
	}
}

func (r *openCodeCatalogRefresher) cancelJob(id string) {
	job := r.inFlight[id]
	if job == nil {
		return
	}
	job.cancel()
	if i := slices.Index(r.waiting, job); i >= 0 {
		r.waiting = slices.Delete(r.waiting, i, i+1)
		delete(r.inFlight, id)
	}
}

func (r *openCodeCatalogRefresher) reconcile(ctx context.Context, now time.Time) {
	seen := make(map[string]bool)
	for _, id := range r.service.coreManager.IDsByProvider(opencodeauth.ProviderID) {
		if ctx.Err() != nil {
			return
		}
		seen[id] = true
		r.reconcileID(ctx, id, now)
	}
	for id := range r.states {
		if !seen[id] {
			delete(r.states, id)
			r.cancelJob(id)
		}
	}
}

func (r *openCodeCatalogRefresher) reconcileID(ctx context.Context, id string, now time.Time) {
	auth, found := r.service.coreManager.GetByID(id)
	if !found || auth.Provider != opencodeauth.ProviderID || r.service.openCodePluginExecutes() {
		delete(r.states, id)
		r.cancelJob(id)
		return
	}
	identity := openCodeCatalogIdentityFor(auth)
	_, errServer := sdkauth.ResolveOpenCodeServer(auth)
	disabled := auth.Disabled || auth.Status == coreauth.StatusDisabled || errServer != nil
	catalog := helps.ActiveOpenCodeCatalog(auth, now)
	state := r.states[auth.ID]
	publish := state == nil || state.identity.epoch != identity.epoch || state.disabled != disabled || !sameOpenCodeCatalog(state.catalog, catalog)
	if state == nil {
		state = &openCodeCatalogState{identity: identity}
		r.states[auth.ID] = state
	} else if state.identity != identity {
		state.identity, state.refresh, state.retryAt = identity, true, time.Time{}
	}
	state.catalog, state.disabled = catalog, disabled
	if publish {
		r.service.refreshModelRegistrationForAuthWithContext(ctx, auth, nil)
	}
	if job := r.inFlight[auth.ID]; job != nil {
		if disabled || identity != job.identity {
			job.cancel()
		}
		return
	}
	if disabled || !auth.HasValidAccessToken(now) || sdkauth.OpenCodeAccessToken(auth) == "" || now.Before(state.retryAt) {
		return
	}
	if !state.refresh && catalog != nil && !catalog.ExpiresAt().IsZero() && now.Before(catalog.ExpiresAt().Add(-opencodeauth.CatalogMaxAge/2)) {
		return
	}
	jobCtx, cancel := context.WithCancel(ctx)
	job := &openCodeCatalogJob{ctx: jobCtx, cancel: cancel, auth: auth, identity: identity}
	select {
	case r.jobs <- job:
	default:
		r.waiting = append(r.waiting, job)
	}
	r.inFlight[auth.ID] = job
	state.refresh = false
}

func openCodeCatalogSnapshot(auth *coreauth.Auth) *opencodeauth.Catalog {
	if auth == nil || auth.OpenCodeCatalog == nil {
		return nil
	}
	if catalog, ok := auth.OpenCodeCatalog.(*opencodeauth.Catalog); ok {
		return catalog
	}
	return opencodeauth.UnavailableCatalog
}

func sameOpenCodeCatalog(left, right *opencodeauth.Catalog) bool {
	if left == right {
		return true
	}
	if left == nil || right == nil {
		return false
	}
	return left.SameRoutes(right)
}

func (s *Service) openCodePluginExecutes() bool {
	if s == nil || s.pluginHost == nil || s.coreManager == nil {
		return false
	}
	exec, _ := s.coreManager.Executor(opencodeauth.ProviderID)
	return s.pluginHost.OwnsExecutor(exec)
}

func (r *openCodeCatalogRefresher) fetch(job *openCodeCatalogJob) error {
	if err := job.ctx.Err(); err != nil {
		return err
	}
	ctx := r.service.coreManager.WithAuthTransport(job.ctx, job.auth)
	client := helps.NewProxyAwareHTTPClient(ctx, r.service.currentConfig(), job.auth, 0)
	catalog, errFetch := opencodeauth.FetchCatalog(ctx, client, job.identity.server, job.identity.orgID, job.identity.token, time.Now())
	var throttle *opencodeauth.ThrottleError
	var status *opencodeauth.HTTPError
	if errFetch != nil {
		job.retry = true
		switch {
		case errors.As(errFetch, &throttle) && throttle != nil:
			job.retryDelay = throttle.RetryAfter
			return errFetch
		case errors.As(errFetch, &status) && status != nil && (status.Status == http.StatusUnauthorized || status.Status == http.StatusForbidden):
			catalog = opencodeauth.UnavailableCatalog
		default:
			job.retryDelay = openCodeCatalogRetryDelay
			return errFetch
		}
	}
	if catalog == nil {
		job.retry = true
		job.retryDelay = openCodeCatalogRetryDelay
		return errors.New("opencode: catalog fetch returned nil")
	}
	if catalog == opencodeauth.UnavailableCatalog {
		job.retry = true
		job.retryDelay = openCodeCatalogRetryDelay
	}
	_, _, errCommit := r.service.coreManager.Modify(coreauth.WithSkipPersist(ctx), job.auth.ID, job.identity.epoch, func(current *coreauth.Auth) error {
		if current.Provider != opencodeauth.ProviderID || current.Disabled || current.Status == coreauth.StatusDisabled ||
			openCodeCatalogIdentityFor(current) != job.identity || current.OpenCodeCatalog != job.auth.OpenCodeCatalog {
			return errOpenCodeCatalogSuperseded
		}
		current.OpenCodeCatalog = catalog
		return nil
	})
	if errors.Is(errCommit, errOpenCodeCatalogSuperseded) {
		return nil
	}
	return errCommit
}
