package auth

import (
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"testing"
	"time"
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
