package auth

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
)

// RoutingQuotaFetcher optionally supplies passive quota observations without
// performing inference or changing credential cooldowns.
type RoutingQuotaFetcher interface {
	FetchRoutingQuota(context.Context, *Auth) (http.Header, error)
}

// SetRoutingQuotaProvider connects a host's normalized quota capabilities.
func (m *Manager) SetRoutingQuotaProvider(provider RoutingQuotaProvider) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.routingQuotaProvider = provider
	m.mu.Unlock()
}

const routingQuotaRefreshInterval = 15 * time.Minute

type routingQuotaAttempt struct {
	at      time.Time
	epoch   uint64
	version uint64
}

// routingQuotaPoller owns independent in-flight probes for one auto-refresh run.
// At most one probe runs per credential. A stalled credential cannot consume
// any other credential's scheduling budget.
type routingQuotaPoller struct {
	mu       sync.Mutex
	attempts map[string]routingQuotaAttempt
	inFlight map[string]*routingQuotaProbe
	workers  sync.WaitGroup
}

type routingQuotaProbe struct {
	done   chan struct{}
	auth   *Auth
	cancel context.CancelFunc
}

func newRoutingQuotaPoller() *routingQuotaPoller {
	return &routingQuotaPoller{
		attempts: make(map[string]routingQuotaAttempt),
		inFlight: make(map[string]*routingQuotaProbe),
	}
}

// runRoutingQuotaRefresh shares the auto-refresh lifetime. Network work stays
// outside the request path and outside manager/scheduler locks.
func (m *Manager) runRoutingQuotaRefresh(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	poller := newRoutingQuotaPoller()
	for {
		m.refreshRoutingQuotas(ctx, poller, time.Now())
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (m *Manager) refreshRoutingQuotas(ctx context.Context, poller *routingQuotaPoller, now time.Time) {
	if ctx.Err() != nil || m.HomeEnabled() || !usesEarliestReset(m.Selector()) {
		return
	}
	type job struct {
		auth       *Auth
		fetcher    RoutingQuotaFetcher
		normalized RoutingQuotaSnapshotFetcher
		fallback   RoutingQuotaSnapshotFetcher
	}
	m.mu.RLock()
	provider := m.routingQuotaProvider
	m.mu.RUnlock()
	jobs := make([]job, 0)
	candidates := make(map[string]*Auth)
	m.mu.RLock()
	for _, candidate := range m.auths {
		if candidate == nil || candidate.Disabled || candidate.RequiresSignIn || candidate.Status == StatusDisabled {
			continue
		}
		exec, ok := m.executorLocked(executorKeyFromAuth(candidate))
		if !ok {
			continue
		}
		fetcher, _ := exec.(RoutingQuotaFetcher)
		normalized, _ := exec.(RoutingQuotaSnapshotFetcher)
		var fallback RoutingQuotaSnapshotFetcher
		if normalized == nil && fetcher == nil {
			normalized = provider
		} else {
			fallback = provider
		}
		if normalized == nil && fetcher == nil {
			continue
		}
		snapshot := candidate.Clone()
		candidates[candidate.ID] = snapshot
		jobs = append(jobs, job{auth: snapshot, fetcher: fetcher, normalized: normalized, fallback: fallback})
	}
	m.mu.RUnlock()
	poller.mu.Lock()
	defer poller.mu.Unlock()
	for id := range poller.attempts {
		if candidates[id] == nil {
			delete(poller.attempts, id)
		}
	}
	for id, probe := range poller.inFlight {
		candidate := candidates[id]
		if candidate == nil || candidate.RegistrationEpoch != probe.auth.RegistrationEpoch || candidate.CredentialVersion != probe.auth.CredentialVersion {
			probe.cancel()
		}
	}
	for _, work := range jobs {
		candidate := work.auth
		if poller.inFlight[candidate.ID] != nil {
			continue
		}
		last := poller.attempts[candidate.ID]
		if last.epoch == candidate.RegistrationEpoch && last.version == candidate.CredentialVersion && now.Sub(last.at) < routingQuotaRefreshInterval {
			continue
		}
		probeCtx, cancel := context.WithCancel(ctx)
		probe := &routingQuotaProbe{auth: candidate, cancel: cancel, done: make(chan struct{})}
		poller.inFlight[candidate.ID] = probe
		poller.attempts[candidate.ID] = routingQuotaAttempt{at: now, epoch: candidate.RegistrationEpoch, version: candidate.CredentialVersion}
		poller.workers.Go(func() {
			defer func() {
				cancel()
				poller.mu.Lock()
				delete(poller.inFlight, candidate.ID)
				poller.mu.Unlock()
				close(probe.done)
			}()
			if probeCtx.Err() != nil {
				return
			}
			started := time.Now()
			var headers http.Header
			var snapshot *RoutingQuotaSnapshot
			var err error
			fetchCtx := m.WithAuthTransport(probeCtx, candidate)
			usedNormalized := work.normalized != nil
			if usedNormalized {
				snapshot, err = work.normalized.FetchRoutingQuotaSnapshot(fetchCtx, candidate)
			} else {
				headers, err = work.fetcher.FetchRoutingQuota(fetchCtx, candidate)
			}
			// A native capability can be unsupported for this credential (for
			// example Codex API keys). Only no-observation success falls back;
			// explicit empty normalized snapshots and probe errors stay authoritative.
			if err == nil && snapshot == nil && len(collectQuotaSignals(candidate.Provider, headers)) == 0 && work.fallback != nil && probeCtx.Err() == nil {
				snapshot, err = work.fallback.FetchRoutingQuotaSnapshot(fetchCtx, candidate)
				usedNormalized = true
			}
			if err != nil {
				// Provider errors can contain private upstream bodies or tokens.
				if probeCtx.Err() == nil {
					log.WithField("provider", candidate.Provider).Debug("routing quota probe failed; retaining last observation")
				}
				return
			}
			if probeCtx.Err() == nil {
				if usedNormalized {
					m.applyRoutingQuotaSnapshot(candidate, snapshot, started, probeCtx)
				} else {
					m.applyRoutingQuota(candidate, headers, started, probeCtx)
				}
			}
		})
	}
}

func (m *Manager) applyRoutingQuota(base *Auth, headers http.Header, observedAt time.Time, contexts ...context.Context) {
	ctx := context.Background()
	if len(contexts) > 0 && contexts[0] != nil {
		ctx = contexts[0]
	}
	release, err := m.lockAuthMutationContext(ctx, base.ID)
	if err != nil {
		return
	}
	defer release()
	var snapshot *Auth
	m.mu.Lock()
	current := m.auths[base.ID]
	if current != nil && current.RegistrationEpoch == base.RegistrationEpoch && current.CredentialVersion == base.CredentialVersion {
		scope := ""
		cfg := m.runtimeConfigSnapshot()
		if strings.EqualFold(current.Provider, "codex") && cfg != nil && cfg.Codex.ModelLevelCooling {
			scope = routingQuotaUnmappedPool
		}
		changed := false
		if strings.EqualFold(current.Provider, "codex") {
			changed = current.Quota.retainCodexRoutingPools(headers, nil, observedAt, scope, "")
		}
		if current.Quota.ObserveResponseHeadersForProvider(current.Provider, headers, observedAt) {
			current.Quota.observationModel = scope
			changed = true
		}
		if changed {
			current.Generation++
			snapshot = current.Clone()
		}
	}
	m.mu.Unlock()
	release()
	if snapshot != nil && m.scheduler != nil {
		m.scheduler.upsertAuth(snapshot)
	}
}

func (m *Manager) applyRoutingQuotaSnapshot(base *Auth, quota *RoutingQuotaSnapshot, observedAt time.Time, contexts ...context.Context) {
	if quota == nil {
		return
	}
	bounded := *quota
	bounded.Windows = quota.Windows[:min(len(quota.Windows), 64)]
	quota = bounded.Clone()
	for i, w := range quota.Windows {
		if w.RemainingFraction != nil {
			quota.Windows[i].RemainingFraction = validRoutingFraction(*w.RemainingFraction)
		}
		if w.ResetAt.Year() < 1 || w.ResetAt.Year() > 9999 {
			quota.Windows[i].ResetAt = time.Time{}
		}
	}
	quota.ObservedAt = observedAt
	ctx := context.Background()
	if len(contexts) > 0 && contexts[0] != nil {
		ctx = contexts[0]
	}
	release, err := m.lockAuthMutationContext(ctx, base.ID)
	if err != nil {
		return
	}
	defer release()
	var snapshot *Auth
	m.mu.Lock()
	current := m.auths[base.ID]
	if current != nil && current.RegistrationEpoch == base.RegistrationEpoch && current.CredentialVersion == base.CredentialVersion &&
		(current.Quota.Routing == nil || !current.Quota.Routing.ObservedAt.After(observedAt)) {
		current.Quota.Routing = mergeRoutingQuotaSnapshot(current.Quota.Routing, quota)
		current.Generation++
		snapshot = current.Clone()
	}
	m.mu.Unlock()
	release()
	if snapshot != nil && m.scheduler != nil {
		m.scheduler.upsertAuth(snapshot)
	}
}
