package auth

import (
	"context"
	"net/http"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
)

// RoutingQuotaFetcher optionally supplies passive quota observations without
// performing inference or changing credential cooldowns.
type RoutingQuotaFetcher interface {
	FetchRoutingQuota(context.Context, *Auth) (http.Header, error)
}

const routingQuotaRefreshInterval = 15 * time.Minute

type routingQuotaAttempt struct {
	at      time.Time
	epoch   uint64
	version uint64
}

// routingQuotaPoller owns independent in-flight probes for one auto-refresh run.
// A stalled account occupies at most one slot and never blocks later sweeps.
type routingQuotaPoller struct {
	mu       sync.Mutex
	attempts map[string]routingQuotaAttempt
	inFlight map[string]*routingQuotaProbe
	slots    chan struct{}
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
		slots:    make(chan struct{}, 4),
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
		auth    *Auth
		fetcher RoutingQuotaFetcher
	}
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
		fetcher, ok := exec.(RoutingQuotaFetcher)
		if !ok {
			continue
		}
		snapshot := candidate.Clone()
		candidates[candidate.ID] = snapshot
		jobs = append(jobs, job{auth: snapshot, fetcher: fetcher})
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
			acquired := false
			defer func() {
				cancel()
				poller.mu.Lock()
				delete(poller.inFlight, candidate.ID)
				if acquired {
					<-poller.slots
				}
				poller.mu.Unlock()
				close(probe.done)
			}()
			select {
			case poller.slots <- struct{}{}:
				acquired = true
			case <-probeCtx.Done():
				return
			}
			if probeCtx.Err() != nil {
				return
			}
			started := time.Now()
			headers, err := work.fetcher.FetchRoutingQuota(m.WithAuthTransport(probeCtx, candidate), candidate)
			if err != nil {
				// Provider errors can contain private upstream bodies or tokens.
				if probeCtx.Err() == nil {
					log.WithField("provider", candidate.Provider).Debug("routing quota probe failed; retaining last observation")
				}
				return
			}
			if probeCtx.Err() == nil {
				m.applyRoutingQuota(candidate, headers, started)
			}
		})
	}
}

func (m *Manager) applyRoutingQuota(base *Auth, headers http.Header, observedAt time.Time) {
	var snapshot *Auth
	m.mu.Lock()
	current := m.auths[base.ID]
	if current != nil && current.RegistrationEpoch == base.RegistrationEpoch && current.CredentialVersion == base.CredentialVersion &&
		!current.Quota.ObservedAt.After(observedAt) && current.Quota.ObserveResponseHeadersForProvider(current.Provider, headers, observedAt) {
		current.Generation++
		snapshot = current.Clone()
	}
	m.mu.Unlock()
	if snapshot != nil && m.scheduler != nil {
		m.scheduler.upsertAuth(snapshot)
	}
}
