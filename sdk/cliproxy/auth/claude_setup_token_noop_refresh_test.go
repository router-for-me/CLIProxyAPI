package auth

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// noopClaudeRefreshExecutor mirrors RefreshClaude for a setup-token credential:
// with no refresh token it returns the auth unchanged and a nil error.
type noopClaudeRefreshExecutor struct {
	countingRefreshExecutor
	calls atomic.Int32
}

func (e *noopClaudeRefreshExecutor) Identifier() string { return "claude" }

func (e *noopClaudeRefreshExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) {
	e.calls.Add(1)
	return auth, nil
}

func TestClaudeSetupTokenWithoutRefreshTokenIsNotAutoRefreshed(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name    string
		meta    map[string]any
		home    bool
		runtime any
		want    bool
	}{
		{name: "missing refresh token", meta: map[string]any{"access_token": "setup", "is_setup_token": true}},
		{name: "empty refresh token", meta: map[string]any{"access_token": "setup", "refresh_token": "", "is_setup_token": true}},
		{name: "refresh_token present", meta: map[string]any{"access_token": "oauth", "refresh_token": "refresh"}, want: true},
		{name: "refreshToken present", meta: map[string]any{"access_token": "oauth", "refreshToken": "refresh"}, want: true},
		{name: "Home renewal", meta: map[string]any{"access_token": "setup", "is_setup_token": true}, home: true, want: true},
		{name: "runtime renewal", meta: map[string]any{"access_token": "setup", "is_setup_token": true}, runtime: codexRenewalEvaluator{}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewManager(nil, &RoundRobinSelector{}, nil)
			if tc.home {
				cfg := &internalconfig.Config{}
				cfg.Home.Enabled = true
				m.SetConfig(cfg)
			}
			a := &Auth{ID: "claude-setup", Provider: "claude", Runtime: tc.runtime, Metadata: tc.meta}
			a.Metadata["expired"] = now.Add(-time.Hour).Format(time.RFC3339)
			if got := m.shouldRefresh(a, now); got != tc.want {
				t.Fatalf("shouldRefresh=%v, want %v", got, tc.want)
			}
			if _, got := m.nextRefreshCheckAt(now, a, time.Second); got != tc.want {
				t.Fatalf("scheduled=%v, want %v", got, tc.want)
			}
		})
	}
}

func TestClaudeRevokedSetupTokenStaysUnavailableWhenAnotherCredentialReschedules(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	m := NewManager(nil, &RoundRobinSelector{}, nil)
	exec := &noopClaudeRefreshExecutor{}
	m.RegisterExecutor(exec)
	a, err := m.Register(ctx, &Auth{
		ID:       "claude-a.json",
		Provider: "claude",
		Metadata: map[string]any{
			"access_token":   "revoked-setup-token",
			"refresh_token":  "",
			"is_setup_token": true,
			"type":           "claude",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	m.MarkResult(ctx, Result{
		AuthID:   a.ID,
		Provider: "claude",
		Model:    "claude-opus-5-5",
		Success:  false,
		Error:    &Error{HTTPStatus: http.StatusUnauthorized, Code: "unauthorized", Message: "OAuth access token has been revoked."},
	})
	before, ok := m.GetByID(a.ID)
	if !ok {
		t.Fatal("missing auth")
	}
	if before.Status != StatusError || !before.Unavailable {
		t.Fatalf("setup did not mark credential unavailable: status=%s unavailable=%v", before.Status, before.Unavailable)
	}

	// Enabling another Claude credential re-registers the executor, which reschedules refreshes.
	m.RegisterExecutor(&noopClaudeRefreshExecutor{})
	loop := newAuthAutoRefreshLoop(m, time.Second, 1)
	loop.rebuild(now)
	loop.upsert(a.ID, now)
	loop.queueReschedule(a.ID)
	loop.applyDirty(now)
	loop.handleDue(ctx, now)
	if len(loop.jobs) != 0 {
		t.Fatal("setup-token credential without a refresh token was submitted for refresh")
	}

	after, _ := m.GetByID(a.ID)
	if after.Status != StatusError || !after.Unavailable || after.RejectedAccessToken != "revoked-setup-token" {
		t.Fatalf("revoked setup-token lost its rejection: status=%s unavailable=%v rejected=%q", after.Status, after.Unavailable, after.RejectedAccessToken)
	}
	if exec.calls.Load() != 0 {
		t.Fatalf("refresh calls=%d, want 0", exec.calls.Load())
	}
}
