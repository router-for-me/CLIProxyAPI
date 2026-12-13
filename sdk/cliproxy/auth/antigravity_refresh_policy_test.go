package auth

import (
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestAntigravityLazyRefreshSchedule(t *testing.T) {
	m := NewManager(nil, nil, nil)
	cfg := &config.Config{}
	cfg.Antigravity.RefreshMode = "lazy"
	cfg.Antigravity.RefreshLead = "250s"
	m.SetConfig(cfg)
	now := time.Now()
	a := &Auth{ID: "a", Provider: "antigravity", Metadata: map[string]any{"expired": now.Add(time.Minute).Format(time.RFC3339Nano)}}
	if _, scheduled := m.nextRefreshCheckAt(now, a, time.Minute); scheduled || m.shouldRefresh(a, now) {
		t.Fatal("lazy credential enrolled in background refresh")
	}
	c := cfg.CloneForRuntime()
	c.Antigravity.RefreshMode = "proactive"
	m.SetConfig(c)
	if next, ok := m.nextRefreshCheckAt(now, a, time.Minute); !ok || !next.Equal(now) || !m.shouldRefresh(a, now) {
		t.Fatalf("proactive refresh not restored: next=%v ok=%v", next, ok)
	}
}

func TestLazyBlockedRefreshCanRunAfterBackoff(t *testing.T) {
	m := NewManager(nil, nil, nil)
	cfg := &config.Config{}
	cfg.Antigravity.RefreshMode = "lazy"
	m.SetConfig(cfg)
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	retry := now.Add(time.Minute)
	a := &Auth{ID: "blocked", Provider: "antigravity", Status: StatusError, Unavailable: true,
		RefreshError: &Error{HTTPStatus: 503, Retryable: true}, NextRefreshAfter: retry}
	m.auths[a.ID] = a
	if next, ok := m.nextRefreshCheckAt(now, a, time.Minute); !ok || !next.Equal(retry) || m.shouldRefresh(a, now) {
		t.Fatalf("blocked lazy credential scheduled at %v before retry %v", next, retry)
	}
	if !m.shouldRefresh(a, retry) {
		t.Fatal("blocked credential cannot retry")
	}
	job := m.markRefreshPending(nil, a.ID, a.RegistrationEpoch, retry)
	if job == nil {
		t.Fatal("recovery job was rejected")
	}
	release, ok := m.beginAutoRefreshJob(t.Context(), job)
	if !ok {
		t.Fatal("worker refused recovery job")
	}
	release()
	a.Unavailable, a.RefreshError, a.NextRefreshAfter = false, nil, time.Time{}
	if _, ok := m.nextRefreshCheckAt(retry, a, time.Minute); ok || m.shouldRefresh(a, retry) {
		t.Fatal("successful recovery enrolled the credential in proactive refresh")
	}
}
