package auth

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

type standaloneRenewalPlugin struct {
	checks  atomic.Int32
	calls   atomic.Int32
	decline bool
}

func (p *standaloneRenewalPlugin) CanRefreshAuth(a *Auth) bool {
	p.checks.Add(1)
	return a.Attributes["oauth_provider"] == "test-portal"
}

func (p *standaloneRenewalPlugin) RefreshAuth(_ context.Context, a *Auth) (*Auth, bool, error) {
	p.calls.Add(1)
	if p.decline {
		return nil, false, nil
	}
	a.Metadata["access_token"] = "plugin-renewed"
	a.Metadata["expired"] = time.Now().Add(30 * 24 * time.Hour).Format(time.RFC3339)
	return a, true, nil
}

func TestStandalonePluginRenewal(t *testing.T) {
	for _, provider := range []string{"claude", "codex"} {
		t.Run(provider, func(t *testing.T) {
			now := time.Now()
			m := NewManager(nil, &RoundRobinSelector{}, nil)
			exec := &countingRefreshExecutor{id: provider}
			// Cover both a native executor and an auth-provider-only installation.
			if provider == "claude" {
				m.RegisterExecutor(exec)
			}
			a, err := m.Register(t.Context(), &Auth{
				ID: "owned", Provider: provider, Status: StatusActive,
				Attributes: map[string]string{AttributePluginOwned: "true", "oauth_provider": "test-portal"},
				Metadata:   map[string]any{"access_token": "old", "expired": now.Add(-time.Hour).Format(time.RFC3339)},
			})
			if err != nil {
				t.Fatal(err)
			}
			loop := newAuthAutoRefreshLoop(m, time.Minute, 1)
			m.refreshLoop = loop
			loop.rebuild(now)
			if _, ok := loop.peek(); ok {
				t.Fatal("scheduled without an active plugin")
			}
			plugin := &standaloneRenewalPlugin{}
			m.SetPluginAuthRefresher(plugin)
			loop.applyDirty(now)
			if next, ok := loop.peek(); !ok || next.After(now) || !m.shouldRefresh(a, now) || plugin.calls.Load() != 0 {
				t.Fatalf("plugin reload did not schedule a side-effect-free renewal: next=%v ok=%v calls=%d", next, ok, plugin.calls.Load())
			}
			unmatched := a.Clone()
			unmatched.Attributes["oauth_provider"] = "other"
			if m.shouldRefresh(unmatched, now) {
				t.Fatal("unmatched portal was allowed to renew")
			}
			loop.handleDue(t.Context(), now)
			select {
			case job := <-loop.jobs:
				_, errRefresh := m.refreshAuthForRequestAtEpoch(withBackgroundRefresh(t.Context()), job.id, "", job.registrationEpoch)
				m.finishRefreshJob(job, time.Time{}, false)
				if errRefresh != nil {
					t.Fatal(errRefresh)
				}
			default:
				t.Fatal("plugin renewal was not queued")
			}
			updated, ok := m.GetByID(a.ID)
			if !ok || authAccessToken(updated) != "plugin-renewed" || plugin.calls.Load() != 1 || m.shouldRefresh(updated, now) {
				t.Fatal("plugin result was not committed and rescheduled")
			}
			if results := m.ForceRefreshAll(t.Context()); len(results) != 1 || !results[0].Success || plugin.calls.Load() != 2 {
				t.Fatalf("unexpected forced renewal: %+v", results)
			}
			plugin.decline = true
			if _, errForce := m.ForceRefreshAuth(t.Context(), a.ID); errForce == nil {
				t.Fatal("declined plugin renewal was reported as success")
			}
			if failed, found := m.GetByID(a.ID); !found || failed.NextRefreshAfter.IsZero() || failed.RefreshError == nil {
				t.Fatal("declined renewal did not enter refresh backoff")
			}
			m.SetPluginAuthRefresher(nil)
			loop.applyDirty(now)
			if _, scheduled := loop.peek(); scheduled || exec.refreshCalls.Load() != 0 {
				t.Fatal("missing plugin fell back to an executor without a native grant")
			}
		})
	}
}

func TestStandalonePluginRenewalPreservesExecutorRoutes(t *testing.T) {
	for _, provider := range []string{"claude", "codex"} {
		t.Run(provider, func(t *testing.T) {
			m := NewManager(nil, &RoundRobinSelector{}, nil)
			plugin := &standaloneRenewalPlugin{}
			m.SetPluginAuthRefresher(plugin)
			exec := &countingRefreshExecutor{id: provider}
			m.RegisterExecutor(exec)
			now := time.Now()
			a := &Auth{Provider: provider, Status: StatusActive,
				Attributes: map[string]string{"oauth_provider": "test-portal"},
				Metadata:   map[string]any{"access_token": "old", "expired": now.Add(-time.Hour).Format(time.RFC3339)},
			}
			if m.shouldRefresh(a, now) {
				t.Fatal("portal metadata alone enabled renewal for a native credential")
			}
			a.Attributes[AttributePluginOwned] = "true"
			for _, route := range []string{"grant", "runtime", "home"} {
				candidate := a.Clone()
				candidate.ID = route
				switch route {
				case "grant":
					candidate.Metadata["refresh_token"] = "native"
				case "runtime":
					candidate.Runtime = codexRenewalEvaluator{}
				case "home":
					cfg := &internalconfig.Config{}
					cfg.Home.Enabled = true
					m.SetConfig(cfg)
				}
				if _, errRegister := m.Register(t.Context(), candidate); errRegister != nil {
					t.Fatal(errRegister)
				}
				if _, errForce := m.ForceRefreshAuth(t.Context(), candidate.ID); errForce != nil {
					t.Fatalf("%s: %v", route, errForce)
				}
			}
			if exec.refreshCalls.Load() != 3 || plugin.checks.Load() != 0 || plugin.calls.Load() != 0 {
				t.Fatalf("executor calls=%d plugin checks=%d calls=%d", exec.refreshCalls.Load(), plugin.checks.Load(), plugin.calls.Load())
			}
		})
	}
}
