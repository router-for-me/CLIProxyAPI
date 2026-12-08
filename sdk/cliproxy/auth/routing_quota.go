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

// runRoutingQuotaRefresh shares the auto-refresh lifetime. Network work stays
// outside the request path and outside manager/scheduler locks.
func (m *Manager) runRoutingQuotaRefresh(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	attempts := make(map[string]routingQuotaAttempt)
	for {
		m.refreshRoutingQuotas(ctx, attempts, time.Now())
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (m *Manager) refreshRoutingQuotas(ctx context.Context, attempts map[string]routingQuotaAttempt, now time.Time) {
	if ctx.Err() != nil || m.HomeEnabled() || !usesEarliestReset(m.Selector()) {
		return
	}
	type job struct {
		auth    *Auth
		fetcher RoutingQuotaFetcher
	}
	jobs := make([]job, 0)
	m.mu.RLock()
	for id := range attempts {
		if m.auths[id] == nil {
			delete(attempts, id)
		}
	}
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
		last := attempts[candidate.ID]
		if last.epoch == candidate.RegistrationEpoch && last.version == candidate.CredentialVersion && now.Sub(last.at) < routingQuotaRefreshInterval {
			continue
		}
		attempts[candidate.ID] = routingQuotaAttempt{at: now, epoch: candidate.RegistrationEpoch, version: candidate.CredentialVersion}
		jobs = append(jobs, job{auth: candidate.Clone(), fetcher: fetcher})
	}
	m.mu.RUnlock()
	queue := make(chan job)
	var workers sync.WaitGroup
	for range min(4, len(jobs)) {
		workers.Go(func() {
			for work := range queue {
				started := time.Now()
				headers, err := work.fetcher.FetchRoutingQuota(m.WithAuthTransport(ctx, work.auth), work.auth)
				if err != nil {
					// Provider errors can contain private upstream bodies or tokens.
					if ctx.Err() == nil {
						log.WithField("provider", work.auth.Provider).Debug("routing quota probe failed; retaining last observation")
					}
					continue
				}
				if ctx.Err() == nil {
					m.applyRoutingQuota(work.auth, headers, started)
				}
			}
		})
	}
send:
	for _, work := range jobs {
		select {
		case queue <- work:
		case <-ctx.Done():
			break send
		}
	}
	close(queue)
	workers.Wait()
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
