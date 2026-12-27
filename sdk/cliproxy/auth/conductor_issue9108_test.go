package auth

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	baseauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

func setupInfoTestLoggerHook(t *testing.T) *logtest.Hook {
	t.Helper()
	_, hook := logtest.NewNullLogger()
	oldLevel := log.GetLevel()
	log.SetLevel(log.InfoLevel)

	savedHooks := make(log.LevelHooks)
	for lvl, hs := range log.StandardLogger().Hooks {
		savedHooks[lvl] = append([]log.Hook(nil), hs...)
	}

	log.AddHook(hook)
	t.Cleanup(func() {
		log.SetLevel(oldLevel)
		log.StandardLogger().ReplaceHooks(savedHooks)
	})
	return hook
}

type issue9108TrafficExecutor struct {
	id                  string
	mu                  sync.Mutex
	refreshErr          error
	refreshes           int
	countTokensUpstream bool
}

func (e *issue9108TrafficExecutor) Identifier() string { return e.id }

func (e *issue9108TrafficExecutor) Execute(ctx context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	cliproxyexecutor.MarkUpstreamAttempt(ctx)
	return cliproxyexecutor.Response{Payload: []byte(`{"id":"msg_1","type":"message","stop_reason":"end_turn"}`)}, nil
}

func (e *issue9108TrafficExecutor) ExecuteStream(ctx context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	cliproxyexecutor.MarkUpstreamAttempt(ctx)
	ch := make(chan cliproxyexecutor.StreamChunk, 1)
	ch <- cliproxyexecutor.StreamChunk{Payload: []byte("data: {\"type\":\"message_stop\"}\n\n")}
	close(ch)
	return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
}

func (e *issue9108TrafficExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) {
	e.mu.Lock()
	err := e.refreshErr
	e.mu.Unlock()
	if err != nil {
		return nil, err
	}
	e.mu.Lock()
	e.refreshes++
	e.mu.Unlock()
	cloned := auth.Clone()
	cloned.Metadata["access_token"] = "refreshed-access"
	cloned.Metadata["expired"] = time.Now().Add(8 * time.Hour).Format(time.RFC3339)
	return cloned, nil
}

func (e *issue9108TrafficExecutor) CountTokens(ctx context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	e.mu.Lock()
	upstream := e.countTokensUpstream
	e.mu.Unlock()
	if upstream {
		cliproxyexecutor.MarkUpstreamAttempt(ctx)
	}
	return cliproxyexecutor.Response{Payload: []byte(`{"input_tokens":1}`)}, nil
}

func (e *issue9108TrafficExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

type issue9108StaticStore struct {
	items []*Auth
}

func (s *issue9108StaticStore) List(context.Context) ([]*Auth, error) {
	out := make([]*Auth, 0, len(s.items))
	for _, item := range s.items {
		out = append(out, item.Clone())
	}
	return out, nil
}

func (s *issue9108StaticStore) Save(context.Context, *Auth) (string, error) {
	return "", nil
}

func (s *issue9108StaticStore) Delete(context.Context, string) error {
	return nil
}

func TestClaudeRefreshDeferralVisibility_Issue9108(t *testing.T) {
	hook := setupInfoTestLoggerHook(t)
	ctx := context.Background()
	store := &issue9108StaticStore{}
	manager := NewManager(store, nil, nil)
	exec := &issue9108TrafficExecutor{
		id:         "claude",
		refreshErr: fmt.Errorf("Claude renewal deferred until interactive Windows wake: Modern Standby display off: %w", baseauth.ErrRefreshDeferred),
	}
	manager.RegisterExecutor(exec)

	now := time.Now()
	auth := &Auth{
		ID:       "claude-standby-log",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access",
			"refresh_token": "claude-refresh",
			"expired":       now.Add(4 * time.Hour).Format(time.RFC3339),
		},
	}
	registered, errRegister := manager.Register(ctx, auth)
	if errRegister != nil {
		t.Fatal(errRegister)
	}

	// First deferral with valid access token logs once at Info with the reason.
	if _, errFirst := manager.refreshAuthForRequestAtEpoch(ctx, registered.ID, "", registered.RegistrationEpoch); errFirst == nil {
		t.Fatal("expected deferred refresh error on first attempt")
	}
	// Second identical deferral must not repeat Info/Warn logs.
	if _, errSecond := manager.refreshAuthForRequestAtEpoch(ctx, registered.ID, "", registered.RegistrationEpoch); errSecond == nil {
		t.Fatal("expected deferred refresh error on second attempt")
	}

	countMatching := func(level log.Level, substr string) int {
		count := 0
		for _, entry := range hook.AllEntries() {
			if entry.Level == level && strings.Contains(entry.Message, registered.ID) && strings.Contains(entry.Message, substr) {
				count++
			}
		}
		return count
	}

	if got := countMatching(log.InfoLevel, "Modern Standby display off"); got != 1 {
		t.Fatalf("Info deferral log count = %d, want 1", got)
	}

	// Settle window countdown changes must normalize to a single Info log.
	exec.mu.Lock()
	exec.refreshErr = fmt.Errorf("Claude renewal deferred while Windows network settles after resume (14s remaining): %w", baseauth.ErrRefreshDeferred)
	exec.mu.Unlock()
	if _, errSettle1 := manager.refreshAuthForRequestAtEpoch(ctx, registered.ID, "", registered.RegistrationEpoch); errSettle1 == nil {
		t.Fatal("expected deferred settle error on first settle attempt")
	}
	exec.mu.Lock()
	exec.refreshErr = fmt.Errorf("Claude renewal deferred while Windows network settles after resume (9s remaining): %w", baseauth.ErrRefreshDeferred)
	exec.mu.Unlock()
	if _, errSettle2 := manager.refreshAuthForRequestAtEpoch(ctx, registered.ID, "", registered.RegistrationEpoch); errSettle2 == nil {
		t.Fatal("expected deferred settle error on second settle attempt")
	}
	if got := countMatching(log.InfoLevel, "Windows network settles after resume"); got != 1 {
		t.Fatalf("Info settle deferral log count = %d, want 1", got)
	}

	// Once the access token expires while still deferred, escalate once to Warn.
	manager.mu.Lock()
	manager.auths[registered.ID].Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
	manager.mu.Unlock()
	exec.mu.Lock()
	exec.refreshErr = fmt.Errorf("Claude renewal deferred until interactive Windows wake: Modern Standby display off: %w", baseauth.ErrRefreshDeferred)
	exec.mu.Unlock()
	if _, errExp1 := manager.refreshAuthForRequestAtEpoch(ctx, registered.ID, "", registered.RegistrationEpoch); errExp1 == nil {
		t.Fatal("expected deferred error for expired credential")
	}
	if _, errExp2 := manager.refreshAuthForRequestAtEpoch(ctx, registered.ID, "", registered.RegistrationEpoch); errExp2 == nil {
		t.Fatal("expected repeated deferred error for expired credential")
	}
	if got := countMatching(log.WarnLevel, "Modern Standby display off"); got != 1 {
		t.Fatalf("Warn expired deferral log count = %d, want 1", got)
	}

	// After a successful refresh clears deferral tracking, a later standby period logs again.
	exec.mu.Lock()
	exec.refreshErr = nil
	exec.mu.Unlock()
	if _, errOK := manager.refreshAuthForRequestAtEpoch(ctx, registered.ID, "", registered.RegistrationEpoch); errOK != nil {
		t.Fatalf("expected successful refresh, got %v", errOK)
	}

	exec.mu.Lock()
	exec.refreshErr = fmt.Errorf("Claude renewal deferred until interactive Windows wake: Modern Standby display off: %w", baseauth.ErrRefreshDeferred)
	exec.mu.Unlock()
	if _, errAgain := manager.refreshAuthForRequestAtEpoch(ctx, registered.ID, "", registered.RegistrationEpoch); errAgain == nil {
		t.Fatal("expected deferred error on next standby cycle")
	}
	if got := countMatching(log.InfoLevel, "Modern Standby display off"); got != 2 {
		t.Fatalf("Info deferral log count after reset = %d, want 2", got)
	}

	// Re-registering a replacement credential with the same ID must not inherit the old dedup entry.
	replaced, errReReg := manager.Register(ctx, &Auth{
		ID:       registered.ID,
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "replacement-access",
			"refresh_token": "replacement-refresh",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
		},
	})
	if errReReg != nil {
		t.Fatal(errReReg)
	}
	if _, errReplaced := manager.refreshAuthForRequestAtEpoch(ctx, replaced.ID, "", replaced.RegistrationEpoch); errReplaced == nil {
		t.Fatal("expected deferred error after credential replacement")
	}
	if got := countMatching(log.InfoLevel, "Modern Standby display off"); got != 3 {
		t.Fatalf("Info deferral log count after replacement = %d, want 3", got)
	}

	// Reloading credentials via Load must clear stale dedup entries so the reloaded credential logs again.
	store.items = []*Auth{
		{
			ID:       registered.ID,
			Provider: "claude",
			Status:   StatusActive,
			Metadata: map[string]any{
				"access_token":  "reloaded-access",
				"refresh_token": "reloaded-refresh",
				"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			},
		},
	}
	if errLoad := manager.Load(ctx); errLoad != nil {
		t.Fatal(errLoad)
	}
	reloaded, okReloaded := manager.GetByID(registered.ID)
	if !okReloaded || reloaded == nil {
		t.Fatal("reloaded credential missing")
	}
	if _, errReloaded := manager.refreshAuthForRequestAtEpoch(ctx, reloaded.ID, "", reloaded.RegistrationEpoch); errReloaded == nil {
		t.Fatal("expected deferred error after Load")
	}
	if got := countMatching(log.InfoLevel, "Modern Standby display off"); got != 4 {
		t.Fatalf("Info deferral log count after Load = %d, want 4", got)
	}
}

func TestManagerRecordsRemoteUpstreamSuccessForWindowsPowerReadiness_Issue9108(t *testing.T) {
	prev := recordWindowsUpstreamSuccess
	t.Cleanup(func() { recordWindowsUpstreamSuccess = prev })

	type recordedCall struct {
		provider    string
		startedAt   time.Time
		completedAt time.Time
	}
	var mu sync.Mutex
	var calls []recordedCall
	recordWindowsUpstreamSuccess = func(provider string, startedAt, completedAt time.Time) {
		mu.Lock()
		calls = append(calls, recordedCall{provider: provider, startedAt: startedAt, completedAt: completedAt})
		mu.Unlock()
	}

	ctx := context.Background()
	manager := NewManager(nil, nil, nil)
	exec := &issue9108TrafficExecutor{id: "claude"}
	manager.RegisterExecutor(exec)

	remoteAuth, errRegRemote := manager.Register(ctx, &Auth{
		ID:       "claude-remote",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access",
			"refresh_token": "claude-refresh",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
		},
	})
	if errRegRemote != nil {
		t.Fatal(errRegRemote)
	}

	failedAuth, errRegFailed := manager.Register(ctx, &Auth{
		ID:       "claude-failed-only",
		Provider: "claude-failed",
		Status:   StatusActive,
	})
	if errRegFailed != nil {
		t.Fatal(errRegFailed)
	}

	localAuth, errRegLocal := manager.Register(ctx, &Auth{
		ID:         "ollama-local",
		Provider:   "ollama",
		Status:     StatusActive,
		Attributes: map[string]string{"base_url": "http://127.0.0.1:11434/v1"},
	})
	if errRegLocal != nil {
		t.Fatal(errRegLocal)
	}

	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(remoteAuth.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() { reg.UnregisterClient(remoteAuth.ID) })

	attemptedCtx := cliproxyexecutor.WithUpstreamAttemptTracker(ctx)
	cliproxyexecutor.MarkUpstreamAttempt(attemptedCtx)

	// Failed, stateOnly, local, unattempted, and missing-start-time results must not count.
	manager.MarkResult(attemptedCtx, Result{AuthID: failedAuth.ID, Provider: "claude-failed", Success: false, startedAt: time.Now()})
	manager.MarkResult(attemptedCtx, Result{AuthID: remoteAuth.ID, Provider: "claude", Success: true, stateOnly: true, startedAt: time.Now()})
	manager.MarkResult(attemptedCtx, Result{AuthID: localAuth.ID, Provider: "ollama", Success: true, startedAt: time.Now()})
	manager.MarkResult(ctx, Result{AuthID: remoteAuth.ID, Provider: "claude", Success: true, startedAt: time.Now()})
	manager.MarkResult(attemptedCtx, Result{AuthID: remoteAuth.ID, Provider: "claude", Success: true})

	// Pure local CountTokens estimation (no MarkUpstreamAttempt) must not count as upstream traffic.
	if _, errLocalCount := manager.ExecuteCount(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errLocalCount != nil {
		t.Fatalf("local ExecuteCount() error = %v", errLocalCount)
	}

	mu.Lock()
	countBefore := len(calls)
	mu.Unlock()
	if countBefore != 0 {
		t.Fatalf("recorded %d calls for non-qualifying results, want 0", countBefore)
	}

	// Direct Execute on remote auth records upstream success with provider and start <= complete.
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec != nil {
		t.Fatalf("Execute() error = %v", errExec)
	}
	// Upstream CountTokens (which marks an upstream transport attempt) records upstream success.
	exec.mu.Lock()
	exec.countTokensUpstream = true
	exec.mu.Unlock()
	if _, errCount := manager.ExecuteCount(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errCount != nil {
		t.Fatalf("upstream ExecuteCount() error = %v", errCount)
	}
	// Streaming ExecuteStream on remote auth records upstream success when the stream finishes.
	streamRes, errStream := manager.ExecuteStream(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{Stream: true})
	if errStream != nil {
		t.Fatalf("ExecuteStream() error = %v", errStream)
	}
	for chunk := range streamRes.Chunks {
		if chunk.Err != nil {
			t.Fatalf("unexpected stream chunk error: %v", chunk.Err)
		}
	}

	mu.Lock()
	recorded := append([]recordedCall(nil), calls...)
	mu.Unlock()
	if len(recorded) != 3 {
		t.Fatalf("recorded %d remote upstream success calls (Execute + upstream ExecuteCount + ExecuteStream), want 3", len(recorded))
	}
	for i, call := range recorded {
		if call.provider != "claude" {
			t.Fatalf("call[%d] provider = %q, want %q", i, call.provider, "claude")
		}
		if call.startedAt.IsZero() || call.completedAt.IsZero() || call.startedAt.After(call.completedAt) {
			t.Fatalf("call[%d] invalid timestamps: start=%v complete=%v", i, call.startedAt, call.completedAt)
		}
	}
}

func TestIsRemoteUpstreamAuth_Issue9108(t *testing.T) {
	cases := []struct {
		name string
		auth *Auth
		want bool
	}{
		{name: "nil", auth: nil, want: false},
		{name: "default_cloud", auth: &Auth{Provider: "claude"}, want: true},
		{name: "remote_https", auth: &Auth{Attributes: map[string]string{"base_url": "https://api.anthropic.com"}}, want: true},
		{name: "localhost", auth: &Auth{Attributes: map[string]string{"base_url": "http://localhost:11434"}}, want: false},
		{name: "localhost_fqdn", auth: &Auth{Attributes: map[string]string{"base_url": "http://localhost.:11434"}}, want: false},
		{name: "sub_localhost", auth: &Auth{Attributes: map[string]string{"base_url": "http://ollama.localhost:11434"}}, want: false},
		{name: "sub_localhost_fqdn", auth: &Auth{Attributes: map[string]string{"base_url": "http://ollama.localhost.:11434"}}, want: false},
		{name: "ipv4_loopback", auth: &Auth{Metadata: map[string]any{"base_url": "http://127.0.0.1:8080/v1"}}, want: false},
		{name: "ipv6_loopback", auth: &Auth{Attributes: map[string]string{"base_url": "http://[::1]:11434"}}, want: false},
		{name: "unspecified", auth: &Auth{Attributes: map[string]string{"base_url": "http://0.0.0.0:11434"}}, want: false},
		{name: "link_local", auth: &Auth{Attributes: map[string]string{"base_url": "http://169.254.1.1:8080"}}, want: false},
		{name: "lan_private_rfc1918", auth: &Auth{Attributes: map[string]string{"base_url": "http://192.168.1.50:8080"}}, want: false},
	}
	for _, tc := range cases {
		if got := isRemoteUpstreamAuth(tc.auth); got != tc.want {
			t.Errorf("%s: isRemoteUpstreamAuth() = %v, want %v", tc.name, got, tc.want)
		}
	}
}
