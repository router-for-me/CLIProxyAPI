package cliproxy

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const catalogRetryDelay = 5 * time.Minute
const catalogWorkers = 4

var errCopilotCatalogSuperseded = errors.New("copilot: catalog refresh superseded")

// Discovery has a separate worker pool. A stalled directory request
// cannot consume the shared credential refresh pool or delay lifecycle hooks.
type catalogRefresher struct {
	coreauth.NoopHook
	provider   string
	service    *Service
	cancel     context.CancelFunc
	done       chan struct{}
	wake       chan struct{}
	jobs       chan *catalogJob
	results    chan *catalogJob
	removeHook func()
	pending    sync.Map // Auth IDs dirtied by lifecycle hooks.
	// Only the scheduler goroutine accesses the following state.
	waiting  []*catalogJob
	states   map[string]*catalogState
	inFlight map[string]*catalogJob
}

type catalogIdentity struct {
	epoch, credentialVersion                     uint64
	account, base, token, grant, proxy, endpoint string
}

func catalogIdentityFor(auth *coreauth.Auth) catalogIdentity {
	account, _ := auth.Metadata["account_id"].(string)
	base, _ := auth.Metadata["base_url"].(string)
	token, _ := auth.Metadata["access_token"].(string)
	grant, _ := auth.Metadata["refresh_token"].(string)
	identity := catalogIdentity{auth.RegistrationEpoch, auth.CredentialVersion, account, base, token, grant, auth.ProxyURL, auth.Attributes["base_url"]}
	if auth.Provider == "codex" {
		// The catalog belongs to the outer login, independently of SIWC.
		identity.credentialVersion, identity.grant = 0, auth.CodexGrantFingerprint(false)
	}
	return identity
}

type catalogState struct {
	identity catalogIdentity
	catalog  *copilot.Catalog
	codex    *coreauth.CodexCatalog
	disabled bool
	refresh  bool
	retryAt  time.Time
}

type catalogJob struct {
	ctx       context.Context
	cancel    context.CancelFunc
	auth      *coreauth.Auth
	identity  catalogIdentity
	retryMeta bool
}

func (s *Service) startCopilotCatalogRefresh(ctx context.Context) *catalogRefresher {
	if s == nil || s.coreManager == nil {
		return nil
	}
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
	if s.copilotCatalogs != nil {
		return s.copilotCatalogs
	}
	s.copilotCatalogs = s.startCatalogRefresh(ctx, copilot.Provider)
	return s.copilotCatalogs
}

// Each provider has its own bounded worker pool and cancellation lifecycle.
func (s *Service) startCatalogRefresh(ctx context.Context, provider string) *catalogRefresher {
	ctx, cancel := context.WithCancel(ctx)
	r := &catalogRefresher{
		provider: provider, service: s, cancel: cancel, done: make(chan struct{}), wake: make(chan struct{}, 1),
		jobs: make(chan *catalogJob, 1), results: make(chan *catalogJob, 1),
		states: make(map[string]*catalogState), inFlight: make(map[string]*catalogJob),
	}
	r.removeHook = s.coreManager.AddHook(r)
	go r.run(ctx)
	return r
}

// The catalog refresher observes credential changes only.
func (*catalogRefresher) NeedsOriginalRequestOnResult() bool { return false }

func (r *catalogRefresher) OnAuthRegistered(ctx context.Context, auth *coreauth.Auth) {
	r.OnAuthUpdated(ctx, auth)
}

func (r *catalogRefresher) OnAuthUpdated(_ context.Context, auth *coreauth.Auth) {
	if auth == nil || auth.Provider != r.provider {
		return
	}
	r.pending.Store(auth.ID, struct{}{})
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

func (r *catalogRefresher) run(ctx context.Context) {
	var workers sync.WaitGroup
	for range catalogWorkers {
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
	// The independent clock refreshes long-lived credentials' catalogs and
	// revokes expired models even while the discovery worker is blocked.
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	r.reconcile(ctx, time.Now())
	for {
		var jobs chan *catalogJob
		var next *catalogJob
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

func (r *catalogRefresher) finish(job *catalogJob, now time.Time) {
	if r.inFlight[job.auth.ID] != job {
		return
	}
	delete(r.inFlight, job.auth.ID)
	if state := r.states[job.auth.ID]; state != nil && state.identity == job.identity && !state.refresh {
		state.retryAt = now.Add(catalogRetryDelay)
		state.refresh = state.refresh || job.retryMeta
	}
}

func (r *catalogRefresher) cancelJob(id string) {
	job := r.inFlight[id]
	if job == nil {
		return
	}
	job.cancel()
	if i := slices.Index(r.waiting, job); i >= 0 {
		r.waiting = slices.Delete(r.waiting, i, i+1)
		delete(r.inFlight, id)
	}
	// Dispatched jobs stay tracked until the worker reports completion.
}

func (r *catalogRefresher) reconcile(ctx context.Context, now time.Time) {
	seen := make(map[string]bool)
	for _, id := range r.service.coreManager.IDsByProvider(r.provider) {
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

func (r *catalogRefresher) reconcileID(ctx context.Context, id string, now time.Time) {
	auth, found := r.service.coreManager.GetByID(id)
	if !found || auth.Provider != r.provider || (r.provider == copilot.Provider && r.service.copilotPluginExecutes()) {
		delete(r.states, id)
		r.cancelJob(id)
		return
	}
	identity := catalogIdentityFor(auth)
	disabled := auth.Disabled || auth.Status == coreauth.StatusDisabled
	state := r.states[auth.ID]
	publish := state == nil || state.identity.epoch != identity.epoch || state.disabled != disabled
	if state == nil {
		state = &catalogState{identity: identity}
		r.states[auth.ID] = state
	} else if state.identity != identity || (r.provider == "codex" && state.disabled != disabled) {
		state.identity, state.refresh, state.retryAt = identity, true, time.Time{}
	}
	state.disabled = disabled
	var due time.Time
	var eligible bool
	if r.provider == "codex" {
		catalog := auth.ActiveCodexCatalog(now)
		publish = state.codex != catalog
		state.codex = catalog
		eligible = auth.CanDiscoverCodexModels(now)
		due = catalog.RefreshAt()
	} else {
		catalog := auth.ActiveCopilotCatalog(now)
		publish = publish || !state.catalog.SameModels(catalog)
		state.catalog = catalog
		eligible = !disabled && auth.HasValidAccessToken(now) && copilot.TrustedAPI(identity.base)
		due = catalog.ExpiresAt().Add(-copilot.CatalogMaxAge / 2)
	}
	if publish {
		r.service.refreshModelRegistrationForAuthWithContext(ctx, auth, nil)
	}
	if job := r.inFlight[auth.ID]; job != nil {
		if disabled || identity != job.identity || (r.provider == "codex" && !eligible) {
			job.cancel()
		}
		return
	}
	if !eligible || now.Before(state.retryAt) || (!state.refresh && now.Before(due)) {
		return
	}
	jobCtx, cancel := context.WithCancel(ctx)
	job := &catalogJob{ctx: jobCtx, cancel: cancel, auth: auth, identity: identity}
	select {
	case r.jobs <- job:
	default:
		r.waiting = append(r.waiting, job)
	}
	r.inFlight[auth.ID] = job
	state.refresh = false

}

func (r *catalogRefresher) fetch(job *catalogJob) error {
	if err := job.ctx.Err(); err != nil {
		return err
	}
	if r.provider == "codex" {
		return r.service.fetchCodexCatalog(job.ctx, job.auth)
	}
	ctx := r.service.coreManager.WithAuthTransport(job.ctx, job.auth)
	client := helps.NewProxyAwareHTTPClient(ctx, r.service.currentConfig(), job.auth, 0)
	catalog, errFetch := copilot.FetchCatalog(ctx, client, job.identity.base, job.identity.token)
	var status copilot.HTTPError
	if errFetch != nil && !(errors.As(errFetch, &status) && (status.Code == http.StatusUnauthorized || status.Code == http.StatusForbidden)) {
		// Retain the previous snapshot only until its original hard TTL. Failed
		// discovery must not move that clock or roll back refreshed credentials.
		return errFetch
	}
	if errFetch != nil {
		// Record an authoritative denial even if this was the very first request.
		// A zero timestamp makes discovery retry independently of the normal refresh age.
		catalog = copilot.UnavailableCatalog
	} else {
		meta, errMeta := copilot.FetchAutoMetadata(ctx, client, job.identity.base, job.identity.token, job.identity.grant)
		switch {
		case errMeta == nil:
			catalog = catalog.WithAuto(meta)
		case errors.As(errMeta, &status) && (status.Code == http.StatusUnauthorized || status.Code == http.StatusForbidden || status.Code == http.StatusNotFound):
			// This credential has no Auto route. Its concrete models are still current.
		default:
			catalog = catalog.WithPreviousAuto(job.auth.ActiveCopilotCatalog(time.Now()))
			job.retryMeta = true
		}
	}
	_, _, errCommit := r.service.coreManager.Modify(coreauth.WithSkipPersist(job.ctx), job.auth.ID, job.identity.epoch, func(current *coreauth.Auth) error {
		if current.Provider != copilot.Provider || current.Disabled || current.Status == coreauth.StatusDisabled || catalogIdentityFor(current) != job.identity || current.CopilotCatalog != job.auth.CopilotCatalog {
			return errCopilotCatalogSuperseded
		}
		if current.CopilotCatalog == catalog {
			return errCopilotCatalogSuperseded
		}
		current.CopilotCatalog = catalog
		return nil
	})
	return errCommit
}
