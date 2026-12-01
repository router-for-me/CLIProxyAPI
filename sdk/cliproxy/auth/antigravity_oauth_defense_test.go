package auth

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestAntigravityRefreshStopsOnlyForExplicitGrantDenial(t *testing.T) {
	for _, tc := range []struct {
		name     string
		err      error
		terminal bool
	}{
		{"revoked", antigravity.TerminalOAuthGrantError("invalid_grant"), true},
		{"reauthentication", antigravity.TerminalOAuthGrantError("invalid_rapt"), true},
		{"ambiguous", &Error{HTTPStatus: http.StatusBadRequest, Message: "invalid_grant: Bad Request"}, false},
		{"diagnostic", errors.New("upstream request failed, see status 401 documentation"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewManager(nil, &RoundRobinSelector{}, nil)
			e := &unauthorizedRefreshExecutor{id: "antigravity", refreshErr: tc.err}
			m.RegisterExecutor(e)
			account := &Auth{ID: t.Name(), Provider: "antigravity", Metadata: map[string]any{"refresh_token": "mock-refresh-token"}}
			if _, err := m.Register(t.Context(), account); err != nil {
				t.Fatal(err)
			}
			if _, err := m.ForceRefreshAuth(t.Context(), account.ID); err == nil {
				t.Fatal("expected refresh failure")
			}
			current, _ := m.GetByID(account.ID)
			if current.RequiresSignIn != tc.terminal || current.NextRefreshAfter.IsZero() != tc.terminal || (current.RejectedRefreshToken != "") != tc.terminal {
				t.Fatalf("unexpected refresh state: sign-in=%v next-refresh=%v rejected=%v", current.RequiresSignIn, current.NextRefreshAfter, current.RejectedRefreshToken != "")
			}
			if tc.terminal && m.shouldRefresh(current, time.Now()) {
				t.Fatal("terminally denied grant stayed due for refresh")
			}
		})
	}
}

func TestAntigravityBulkRefreshRespectsTOSWithoutBlockingExplicitRefresh(t *testing.T) {
	m := NewManager(nil, &RoundRobinSelector{}, nil)
	e := &countingRefreshExecutor{id: "antigravity"}
	cfg := &internalconfig.Config{}
	cfg.Antigravity.SkipRefreshOnTOSViolation = true
	m.SetConfig(cfg)
	m.RegisterExecutor(e)
	for _, account := range []*Auth{
		{ID: "paused", Provider: "antigravity", Status: StatusError, Metadata: map[string]any{"refresh_token": "paused-refresh", "tos_violation": true}},
		{ID: "ready", Provider: "antigravity", Status: StatusActive, Metadata: map[string]any{"refresh_token": "ready-refresh"}},
	} {
		if _, err := m.Register(t.Context(), account); err != nil {
			t.Fatal(err)
		}
	}
	results := m.ForceRefreshAll(t.Context())
	if len(results) != 1 || results[0].ID != "ready" || !results[0].Success || e.refreshCalls.Load() != 1 {
		t.Fatalf("bulk refresh result = %+v; expected only the unpaused account", results)
	}
	if _, err := m.ForceRefreshAuth(t.Context(), "paused"); err != nil || e.refreshCalls.Load() != 2 {
		t.Fatalf("explicit refresh did not reach the provider: %v", err)
	}
}
