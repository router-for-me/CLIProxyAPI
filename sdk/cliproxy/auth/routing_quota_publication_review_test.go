package auth

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"
)

func TestRoutingQuotaFileReplacementOwnership(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		for _, change := range []string{"renewal", "account", "identity-only", "upstream", "project"} {
			t.Run(provider+"/"+change, func(t *testing.T) {
				ctx := WithSkipPersist(context.Background())
				now := time.Now()
				zero := 0.0
				path := filepath.Join(t.TempDir(), "account.json")
				raw := []byte(`{"type":"` + provider + `"}`)
				if err := os.WriteFile(path, raw, 0600); err != nil {
					t.Fatal(err)
				}
				m := NewManager(nil, &EarliestResetSelector{}, nil)
				base, err := m.Register(ctx, &Auth{ID: t.Name(), Provider: provider, Status: StatusActive, Metadata: map[string]any{"access_token": "old", "refresh_token": "stable", "account_id": "account-a", "email": "a@example.test"}, Attributes: map[string]string{AttributePath: path, "base_url": "https://one.example.test"}})
				if err != nil {
					t.Fatal(err)
				}
				if provider == "codex" {
					m.applyRoutingQuota(base, poolTestHeaders("X-Codex-", 100, now.Add(time.Hour)), now)
				} else {
					m.mu.Lock()
					q := &m.auths[base.ID].Quota
					q.retainRoutingScope("claude", http.Header{"Anthropic-Ratelimit-Unified-5h-Utilization": {"1"}, "Anthropic-Ratelimit-Unified-5h-Reset": {fmt.Sprint(now.Add(time.Hour).Unix())}}, now, "model", "")
					m.mu.Unlock()
				}
				m.applyRoutingQuotaSnapshot(base, &RoutingQuotaSnapshot{Windows: []RoutingQuotaWindow{{PeriodSeconds: 604800, RemainingFraction: &zero, ResetAt: now.Add(24 * time.Hour)}}}, now)
				before, _ := m.GetByID(base.ID)
				incoming := base.Clone()
				incoming.Metadata["access_token"] = "renewed"
				incoming.Quota = QuotaState{}
				if change == "identity-only" {
					incoming.Metadata["account_id"] = "account-b"
					incoming.Metadata["access_token"] = "old"
				}
				if change == "project" {
					incoming.Metadata["project_id"] = "new-project"
				}
				if change == "account" {
					incoming.Metadata["account_id"] = "account-b"
					incoming.Metadata["email"] = "b@example.test"
					incoming.Metadata["refresh_token"] = "replacement"
				}
				if change == "upstream" {
					incoming.Attributes["base_url"] = "https://two.example.test"
				}
				incoming.Generation, incoming.RegistrationEpoch = 0, 0
				incoming.BindFileSnapshot(path, raw)
				got, err := m.Update(ctx, incoming)
				if err != nil {
					t.Fatal(err)
				}
				if blocked := routingQuotaExhausted(got, time.Now(), "model"); blocked != (change == "renewal") {
					t.Fatalf("blocked=%v change=%s", blocked, change)
				}
				m.applyRoutingQuotaSnapshot(before, &RoutingQuotaSnapshot{Windows: []RoutingQuotaWindow{{PeriodSeconds: 604800, RemainingFraction: &zero, ResetAt: now.Add(time.Hour)}}}, now)
				got, _ = m.GetByID(base.ID)
				if change != "renewal" && routingQuotaExhausted(got, time.Now(), "model") {
					t.Fatal("old-account in-flight probe republished quota")
				}
			})
		}
	}
}

func TestRoutingQuotaPublicationSerializesRefreshSave(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		now := time.Now()
		store := &blockingEnrichingAuthStore{entered: make(chan struct{}), release: make(chan struct{})}
		m := NewManager(store, &EarliestResetSelector{}, nil)
		base, err := m.Register(WithSkipPersist(ctx), &Auth{ID: t.Name(), Provider: "devin", Status: StatusActive, Metadata: map[string]any{"api_key": "stable"}, Quota: QuotaState{ObservedAt: now.Add(-time.Minute), Signals: map[string]string{"daily_quota_remaining_percent": "80%", "daily_quota_reset_at": now.Add(time.Hour).Format(time.RFC3339)}}})
		if err != nil {
			t.Fatal(err)
		}
		updated := base.Clone()
		updated.Quota.ObservedAt = now
		updated.Quota.Signals["daily_quota_remaining_percent"] = "0%"
		done := make(chan error, 1)
		go func() { _, err := m.UpdateRefreshedAuth(ctx, base, updated); done <- err }()
		<-store.entered
		probeDone := make(chan struct{})
		go func() {
			defer close(probeDone)
			healthy := 0.5
			m.applyRoutingQuotaSnapshot(base, &RoutingQuotaSnapshot{Windows: []RoutingQuotaWindow{{PeriodSeconds: 604800, RemainingFraction: &healthy, ResetAt: now.Add(24 * time.Hour)}}}, now)
		}()
		synctest.Wait()
		close(store.release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		<-probeDone
		current, _ := m.GetByID(base.ID)
		if current.Quota.Signals["daily_quota_remaining_percent"] != "0%" || !routingQuotaExhausted(current, time.Now(), "model") {
			t.Fatal("concurrent plugin publication overwrote fresh native exhaustion")
		}
		if current.Quota.Routing == nil {
			t.Fatal("serialized probe lost normalized observation")
		}
	})
}

func TestRoutingQuotaPublicationCancelsMutationWait(t *testing.T) {
	for _, normalized := range []bool{false, true} {
		t.Run(fmt.Sprint(normalized), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := NewManager(nil, &EarliestResetSelector{}, nil)
				a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
				if err != nil {
					t.Fatal(err)
				}
				release := m.lockAuthMutation(a.ID)
				defer release()
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				done := make(chan struct{})
				go func() {
					defer close(done)
					if normalized {
						m.applyRoutingQuotaSnapshot(a, &RoutingQuotaSnapshot{}, time.Now(), ctx)
					} else {
						m.applyRoutingQuota(a, poolTestHeaders("X-Codex-", 100, time.Now().Add(time.Hour)), time.Now(), ctx)
					}
				}()
				synctest.Wait()
				select {
				case <-done:
					t.Fatal("publication did not wait for credential mutation")
				default:
				}
				cancel()
				<-done
				release()
				current, _ := m.GetByID(a.ID)
				if !current.Quota.ObservedAt.IsZero() || current.Quota.Routing != nil || len(current.Quota.routingPools) > 0 {
					t.Fatal("canceled publication changed quota")
				}
			})
		})
	}
}
