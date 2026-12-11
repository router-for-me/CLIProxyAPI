package auth

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"
)

type routingQuotaTestExecutor struct {
	schedulerTestExecutor
	fetch func(context.Context, *Auth) (http.Header, error)
}

func (e *routingQuotaTestExecutor) FetchRoutingQuota(ctx context.Context, a *Auth) (http.Header, error) {
	return e.fetch(ctx, a)
}

func TestRoutingQuotaRefreshOptInThrottleAndFailure(t *testing.T) {
	m := NewManager(nil, &RoundRobinSelector{}, nil)
	a, err := m.Register(context.Background(), resetTestAuth("a", 24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	m.RegisterExecutor(&routingQuotaTestExecutor{schedulerTestExecutor: schedulerTestExecutor{provider: "codex"}, fetch: func(context.Context, *Auth) (http.Header, error) {
		calls++
		return nil, errors.New("test probe unavailable")
	}})
	attempts := newRoutingQuotaPoller()
	now := time.Now()
	m.refreshRoutingQuotas(context.Background(), attempts, now)
	attempts.workers.Wait()
	if calls != 0 {
		t.Fatal("probe ran for round-robin")
	}
	m.SetSelector(&EarliestResetSelector{})
	m.refreshRoutingQuotas(context.Background(), attempts, now)
	attempts.workers.Wait()
	m.refreshRoutingQuotas(context.Background(), attempts, now.Add(15*time.Minute-time.Second))
	attempts.workers.Wait()
	if calls != 1 {
		t.Fatalf("failed probe calls = %d, want 1", calls)
	}
	after, _ := m.GetByID(a.ID)
	if !after.Quota.ObservedAt.Equal(a.Quota.ObservedAt) || after.Quota.Exceeded {
		t.Fatal("failed probe changed observation or cooldown")
	}
	m.refreshRoutingQuotas(context.Background(), attempts, now.Add(15*time.Minute))
	attempts.workers.Wait()
	if calls != 2 {
		t.Fatalf("retry calls = %d", calls)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	m.refreshRoutingQuotas(ctx, attempts, now.Add(30*time.Minute))
	attempts.workers.Wait()
	if calls != 2 {
		t.Fatal("probe ran after cancellation")
	}
}

func TestRoutingQuotaObservationRejectsStaleAndReplacedCredentials(t *testing.T) {
	m := NewManager(nil, &EarliestResetSelector{}, nil)
	a, err := m.Register(context.Background(), resetTestAuth("a", 24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	headers := http.Header{"X-Codex-Secondary-Window-Minutes": {"10080"}, "X-Codex-Secondary-Reset-At": {"2000000000"}}
	m.applyRoutingQuota(a, headers, now.Add(-time.Hour))
	after, _ := m.GetByID(a.ID)
	if !after.Quota.ObservedAt.Equal(a.Quota.ObservedAt) {
		t.Fatal("stale probe overwrote newer observation")
	}
	wrong := a.Clone()
	wrong.CredentialVersion++
	m.applyRoutingQuota(wrong, headers, now)
	wrong = a.Clone()
	wrong.RegistrationEpoch++
	m.applyRoutingQuota(wrong, headers, now)
	after, _ = m.GetByID(a.ID)
	if !after.Quota.ObservedAt.Equal(a.Quota.ObservedAt) {
		t.Fatal("superseded probe overwrote current credential")
	}
	m.applyRoutingQuota(a, headers, now)
	after, _ = m.GetByID(a.ID)
	if !after.Quota.ObservedAt.Equal(now) || after.Generation <= a.Generation {
		t.Fatal("fresh probe was not published")
	}
}

func TestRoutingQuotaFreshnessSpansPollingAndTransientFailures(t *testing.T) {
	observedAt := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	candidate := &Auth{Provider: "codex"}
	candidate.Quota.ObserveResponseHeadersForProvider("codex", poolTestHeaders("X-Codex-", 20, observedAt.Add(time.Hour)), observedAt)
	for _, age := range []time.Duration{15 * time.Minute, 30 * time.Minute, 45*time.Minute - time.Second} {
		if routingSnapshotForAuth(candidate, observedAt.Add(age)) == nil {
			t.Fatalf("quota expired at %v before retries could complete", age)
		}
	}
	if routingSnapshotForAuth(candidate, observedAt.Add(45*time.Minute)) != nil {
		t.Fatal("quota remained fresh after 45 minutes without an observation")
	}
}
