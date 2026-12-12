package auth

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const lazyRefreshTestProvider = "lazyplugin"
const lazyRefreshTestModel = "lazy-model"

func lazyRefreshPolicy(marginSeconds int64) *RefreshPolicy {
	return &RefreshPolicy{Mode: pluginapi.AuthRefreshPolicyLazy, ExpiryMarginSeconds: marginSeconds}
}

func lazyRefreshTestAuth(expiresAt time.Time) *Auth {
	return &Auth{
		ID:       "lazy-auth",
		Provider: lazyRefreshTestProvider,
		Metadata: map[string]any{
			"access_token":  "expired-token",
			"refresh_token": "refresh-token",
			"expires_at":    expiresAt.UTC().Format(time.RFC3339),
		},
		RefreshPolicy: lazyRefreshPolicy(0),
	}
}

func TestLazyRefreshKeepsExpiredCredentialSelectable(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name   string
		mutate func(*Auth)
		want   bool
	}{
		{name: "opted in", mutate: func(*Auth) {}, want: true},
		{name: "no policy", mutate: func(a *Auth) { a.RefreshPolicy = nil }, want: false},
		{name: "unknown policy mode", mutate: func(a *Auth) { a.RefreshPolicy.Mode = "scheduled" }, want: false},
		{name: "sign in required", mutate: func(a *Auth) { a.RequiresSignIn = true }, want: false},
		{name: "disabled", mutate: func(a *Auth) { a.Disabled = true }, want: false},
		{name: "plugin-owned refresh grant", mutate: func(a *Auth) { delete(a.Metadata, "refresh_token") }, want: true},
		{name: "terminal unauthorized", mutate: func(a *Auth) {
			a.Unavailable = true
			a.Status = StatusError
			a.LastError = &Error{Code: "unauthorized", HTTPStatus: http.StatusUnauthorized}
		}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			auth := lazyRefreshTestAuth(now.Add(-time.Hour))
			tc.mutate(auth)
			if got := IsAuthAvailableForModel(auth, lazyRefreshTestModel, now); got != tc.want {
				t.Fatalf("IsAuthAvailableForModel() = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestLazyRefreshKeepsUnexpiredCredentialSelectable(t *testing.T) {
	now := time.Now()
	auth := lazyRefreshTestAuth(now.Add(time.Hour))
	if !IsAuthAvailableForModel(auth, lazyRefreshTestModel, now) {
		t.Fatal("unexpired lazy credential must stay selectable")
	}
	if auth.LazyRefreshDue(now) {
		t.Fatal("unexpired lazy credential outside its margin must not refresh")
	}
}

func TestLazyRefreshDueHonorsExpiryMargin(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name      string
		expiresIn time.Duration
		margin    int64
		dropToken bool
		want      bool
	}{
		{name: "expired", expiresIn: -time.Minute, want: true},
		{name: "inside default margin", expiresIn: 30 * time.Second, want: true},
		{name: "outside default margin", expiresIn: 5 * time.Minute, want: false},
		{name: "inside custom margin", expiresIn: 4 * time.Minute, margin: 300, want: true},
		{name: "outside custom margin", expiresIn: 10 * time.Minute, margin: 300, want: false},
		{name: "missing access token", expiresIn: time.Hour, dropToken: true, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			auth := lazyRefreshTestAuth(now.Add(tc.expiresIn))
			if tc.margin != 0 {
				auth.RefreshPolicy = lazyRefreshPolicy(tc.margin)
			}
			if tc.dropToken {
				delete(auth.Metadata, "access_token")
			}
			if got := auth.LazyRefreshDue(now); got != tc.want {
				t.Fatalf("LazyRefreshDue() = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestLazyRefreshHonorsProviderEarliestRefresh(t *testing.T) {
	now := time.Now()
	auth := lazyRefreshTestAuth(now.Add(30 * time.Second))
	auth.NextRefreshAfter = now.Add(20 * time.Second)
	if auth.LazyRefreshDue(now) {
		t.Fatal("a valid token must not rotate before the provider's NextRefreshAfter")
	}
	if !auth.LazyRefreshDue(now.Add(25 * time.Second)) {
		t.Fatal("the credential must refresh once NextRefreshAfter passes and the margin applies")
	}

	expired := lazyRefreshTestAuth(now.Add(-time.Minute))
	expired.NextRefreshAfter = now.Add(time.Hour)
	if !expired.LazyRefreshDue(now) {
		t.Fatal("an expired token must refresh regardless of NextRefreshAfter")
	}
}

func TestLazyRefreshSkipsScheduledRotation(t *testing.T) {
	now := time.Now()
	auth := lazyRefreshTestAuth(now.Add(time.Hour))
	auth.RefreshPolicy = nil
	auth.Metadata["refresh_interval_seconds"] = 3600
	manager := NewManager(nil, nil, nil)

	if !manager.shouldRefresh(auth, now) {
		t.Fatal("credential without a lazy policy must keep scheduled refresh")
	}
	if _, ok := manager.nextRefreshCheckAt(now, auth, time.Minute); !ok {
		t.Fatal("credential without a lazy policy must keep its refresh schedule")
	}

	auth.RefreshPolicy = lazyRefreshPolicy(0)
	if manager.shouldRefresh(auth, now) {
		t.Fatal("lazy credential must skip scheduled refresh")
	}
	if _, ok := manager.nextRefreshCheckAt(now, auth, time.Minute); ok {
		t.Fatal("lazy credential must not schedule a background refresh")
	}
	if manager.markRefreshPending(nil, auth.ID, 0, now) != nil {
		t.Fatal("lazy credential must not enqueue a background refresh job")
	}
}

type lazyRefreshExecutor struct {
	mu           sync.Mutex
	prepareCalls int
	refreshCalls int
	refreshErr   error
	executed     []string
	freshExpiry  time.Time
}

func (e *lazyRefreshExecutor) Identifier() string { return lazyRefreshTestProvider }

func (e *lazyRefreshExecutor) ShouldPrepareRequestAuth(auth *Auth) bool {
	return auth.LazyRefreshDue(time.Now())
}

func (e *lazyRefreshExecutor) PrepareRequestAuth(ctx context.Context, auth *Auth) (*Auth, error) {
	e.mu.Lock()
	e.prepareCalls++
	e.mu.Unlock()
	if e.refreshErr != nil {
		return auth, e.refreshErr
	}
	return RefreshExecutionAuth(ctx, auth, func(_ context.Context, current *Auth) (*Auth, error) {
		if !current.LazyRefreshDue(time.Now()) {
			return nil, nil
		}
		e.mu.Lock()
		e.refreshCalls++
		e.mu.Unlock()
		updated := current.Clone()
		updated.Metadata["access_token"] = "fresh-token"
		updated.Metadata["expires_at"] = e.freshExpiry.UTC().Format(time.RFC3339)
		return updated, nil
	})
}

func (e *lazyRefreshExecutor) Execute(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	token, _ := auth.Metadata["access_token"].(string)
	e.mu.Lock()
	e.executed = append(e.executed, token)
	e.mu.Unlock()
	return cliproxyexecutor.Response{Payload: []byte(token)}, nil
}

func (e *lazyRefreshExecutor) ExecuteStream(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	token, _ := auth.Metadata["access_token"].(string)
	e.mu.Lock()
	e.executed = append(e.executed, token)
	e.mu.Unlock()
	chunks := make(chan cliproxyexecutor.StreamChunk, 1)
	chunks <- cliproxyexecutor.StreamChunk{Payload: []byte(token)}
	close(chunks)
	return &cliproxyexecutor.StreamResult{Chunks: chunks}, nil
}

func (e *lazyRefreshExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) {
	e.mu.Lock()
	e.refreshCalls++
	e.mu.Unlock()
	return auth, nil
}

func (e *lazyRefreshExecutor) CountTokens(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}

func (e *lazyRefreshExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

func (e *lazyRefreshExecutor) snapshot() (int, int, []string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.prepareCalls, e.refreshCalls, append([]string(nil), e.executed...)
}

func newLazyRefreshFixture(t *testing.T, executor *lazyRefreshExecutor) (*Manager, *Auth) {
	t.Helper()
	manager := NewManager(nil, nil, nil)
	manager.RegisterExecutor(executor)

	auth := lazyRefreshTestAuth(time.Now().Add(-time.Hour))
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: lazyRefreshTestModel}})
	t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("register lazy auth: %v", errRegister)
	}
	return manager, auth
}

func TestManagerExecuteRefreshesLazyCredentialBeforeInference(t *testing.T) {
	executor := &lazyRefreshExecutor{freshExpiry: time.Now().Add(time.Hour)}
	manager, auth := newLazyRefreshFixture(t, executor)

	resp, errExecute := manager.Execute(context.Background(), []string{auth.Provider}, cliproxyexecutor.Request{Model: lazyRefreshTestModel}, cliproxyexecutor.Options{})
	if errExecute != nil {
		t.Fatalf("Execute() error = %v, want the refreshed credential to serve", errExecute)
	}
	if got := string(resp.Payload); got != "fresh-token" {
		t.Fatalf("Execute() payload = %q, want the refreshed access token", got)
	}
	prepareCalls, refreshCalls, executed := executor.snapshot()
	if prepareCalls != 1 || refreshCalls != 1 {
		t.Fatalf("prepare/refresh calls = %d/%d, want 1/1", prepareCalls, refreshCalls)
	}
	if len(executed) != 1 || executed[0] != "fresh-token" {
		t.Fatalf("inference tokens = %v, want [fresh-token]; expired credentials must never reach inference", executed)
	}
	latest, ok := manager.GetByID(auth.ID)
	if !ok || latest == nil {
		t.Fatal("refreshed credential must stay registered")
	}
	if token, _ := latest.Metadata["access_token"].(string); token != "fresh-token" {
		t.Fatalf("registered access token = %q, want the rotated token", token)
	}
}

func TestManagerExecuteFailsWithoutDispatchWhenLazyRefreshFails(t *testing.T) {
	executor := &lazyRefreshExecutor{
		freshExpiry: time.Now().Add(time.Hour),
		refreshErr:  &Error{Code: "refresh_unavailable", Message: "refresh endpoint unavailable", HTTPStatus: http.StatusServiceUnavailable},
	}
	manager, auth := newLazyRefreshFixture(t, executor)

	_, errExecute := manager.Execute(context.Background(), []string{auth.Provider}, cliproxyexecutor.Request{Model: lazyRefreshTestModel}, cliproxyexecutor.Options{})
	if errExecute == nil {
		t.Fatal("Execute() error = nil, want the refresh failure")
	}
	_, _, executed := executor.snapshot()
	if len(executed) != 0 {
		t.Fatalf("inference tokens = %v, want none; a failed refresh must not dispatch", executed)
	}
}

func TestManagerExecuteCoalescesConcurrentLazyRefresh(t *testing.T) {
	executor := &lazyRefreshExecutor{freshExpiry: time.Now().Add(time.Hour)}
	manager, auth := newLazyRefreshFixture(t, executor)

	const requests = 8
	var wg sync.WaitGroup
	errs := make(chan error, requests)
	for i := 0; i < requests; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, errExecute := manager.Execute(context.Background(), []string{auth.Provider}, cliproxyexecutor.Request{Model: lazyRefreshTestModel}, cliproxyexecutor.Options{})
			if errExecute != nil {
				errs <- errExecute
				return
			}
			if got := string(resp.Payload); got != "fresh-token" {
				errs <- fmt.Errorf("payload = %q, want fresh-token", got)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for errExecute := range errs {
		t.Fatalf("concurrent Execute() error = %v", errExecute)
	}

	_, refreshCalls, executed := executor.snapshot()
	if refreshCalls != 1 {
		t.Fatalf("refresh calls = %d, want 1; concurrent requests must share one rotation", refreshCalls)
	}
	if len(executed) != requests {
		t.Fatalf("inference calls = %d, want %d", len(executed), requests)
	}
	for _, token := range executed {
		if token != "fresh-token" {
			t.Fatalf("inference saw token %q, want only rotated tokens", token)
		}
	}
}

func TestManagerExecuteStreamRefreshesLazyCredentialBeforeStreaming(t *testing.T) {
	executor := &lazyRefreshExecutor{freshExpiry: time.Now().Add(time.Hour)}
	manager, auth := newLazyRefreshFixture(t, executor)

	result, errStream := manager.ExecuteStream(context.Background(), []string{auth.Provider}, cliproxyexecutor.Request{Model: lazyRefreshTestModel}, cliproxyexecutor.Options{})
	if errStream != nil {
		t.Fatalf("ExecuteStream() error = %v, want the refreshed credential to stream", errStream)
	}
	if result == nil || result.Chunks == nil {
		t.Fatal("ExecuteStream() returned no chunks")
	}
	var payload []byte
	for chunk := range result.Chunks {
		payload = append(payload, chunk.Payload...)
	}
	if string(payload) != "fresh-token" {
		t.Fatalf("stream payload = %q, want the refreshed access token", payload)
	}
	_, refreshCalls, executed := executor.snapshot()
	if refreshCalls != 1 {
		t.Fatalf("refresh calls = %d, want 1", refreshCalls)
	}
	if len(executed) != 1 || executed[0] != "fresh-token" {
		t.Fatalf("stream opened with tokens %v, want [fresh-token]", executed)
	}
}
