package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	proxyconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	coresession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type capturePluginScheduler struct {
	mu       sync.Mutex
	requests []pluginapi.SchedulerPickRequest
}

func (s *capturePluginScheduler) PickAuth(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
	s.mu.Lock()
	s.requests = append(s.requests, req)
	s.mu.Unlock()
	if len(req.Candidates) == 0 {
		return pluginapi.SchedulerPickResponse{}, false, nil
	}
	return pluginapi.SchedulerPickResponse{
		Handled: true,
		AuthID:  req.Candidates[0].ID,
	}, true, nil
}

func (s *capturePluginScheduler) snapshot() []pluginapi.SchedulerPickRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]pluginapi.SchedulerPickRequest, len(s.requests))
	copy(out, s.requests)
	return out
}

func TestCodexAlphaSearchForwardsCallerScopeToSchedulerAndModelRouter(t *testing.T) {
	cfg := &proxyconfig.Config{
		SDKConfig: sdkconfig.SDKConfig{
			APIKeys: []string{"caller-key-a"},
		},
	}
	server := newTestServerWithConfig(t, cfg)
	executor := &codexSearchCaptureExecutor{}
	server.handlers.AuthManager.RegisterExecutor(executor)
	scheduler := &capturePluginScheduler{}
	server.handlers.AuthManager.SetPluginScheduler(scheduler)
	router := &codexSearchModelRouter{
		response: pluginapi.ModelRouteResponse{
			Handled:     true,
			TargetKind:  pluginapi.ModelRouteTargetProvider,
			Target:      "codex",
			TargetModel: "gpt-5.6-luna",
		},
		handled: true,
	}
	server.handlers.SetModelRouterHost(router)

	cred := &auth.Auth{
		ID:       "codex-caller-scope-auth",
		Provider: "codex",
		Status:   auth.StatusActive,
		Metadata: map[string]any{"access_token": "token-a"},
	}
	if _, errRegister := server.handlers.AuthManager.Register(context.Background(), cred); errRegister != nil {
		t.Fatalf("register Codex auth: %v", errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(cred.ID, cred.Provider, []*registry.ModelInfo{{ID: "gpt-5.6-luna"}})
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(cred.ID)
	})

	payload := `{"id":"session-1","model":"gpt-5.6-luna","commands":{"search_query":[{"q":"golang"}]}}`
	wantScope := coresession.CallerScope("caller-key-a")
	for _, path := range []string{"/v1/alpha/search", "/backend-api/codex/alpha/search"} {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(payload))
		req.Header.Set("Authorization", "Bearer caller-key-a")
		rr := httptest.NewRecorder()
		server.engine.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("%s status = %d, want 200; body=%s", path, rr.Code, rr.Body.String())
		}
	}

	if got, want := len(router.requests), 2; got != want {
		t.Fatalf("model router requests = %d, want %d", got, want)
	}
	for i, routeReq := range router.requests {
		gotScope, _ := routeReq.Metadata[coreexecutor.CallerScopeMetadataKey].(string)
		if gotScope != wantScope {
			t.Errorf("model router request %d Metadata[%q] = %q, want %q", i, coreexecutor.CallerScopeMetadataKey, gotScope, wantScope)
		}
	}

	pickReqs := scheduler.snapshot()
	if got, want := len(pickReqs), 2; got != want {
		t.Fatalf("scheduler pick requests = %d, want %d", got, want)
	}
	for i, pickReq := range pickReqs {
		gotScope, _ := pickReq.Options.Metadata[coreexecutor.CallerScopeMetadataKey].(string)
		if gotScope != wantScope {
			t.Errorf("scheduler pick request %d Options.Metadata[%q] = %q, want %q", i, coreexecutor.CallerScopeMetadataKey, gotScope, wantScope)
		}
	}

	// Unauthenticated request (no userApiKey on gin.Context) must omit caller_scope.
	rrUnauth := httptest.NewRecorder()
	cUnauth, _ := gin.CreateTestContext(rrUnauth)
	cUnauth.Request = httptest.NewRequest(http.MethodPost, "/v1/alpha/search", strings.NewReader(payload))
	server.codexAlphaSearch(cUnauth)
	if rrUnauth.Code != http.StatusOK {
		t.Fatalf("unauthenticated status = %d, want 200; body=%s", rrUnauth.Code, rrUnauth.Body.String())
	}
	if len(router.requests) != 3 {
		t.Fatalf("model router requests after unauth = %d, want 3", len(router.requests))
	}
	if _, exists := router.requests[2].Metadata[coreexecutor.CallerScopeMetadataKey]; exists {
		t.Errorf("unauthenticated model router request unexpectedly included %q: %#v", coreexecutor.CallerScopeMetadataKey, router.requests[2].Metadata[coreexecutor.CallerScopeMetadataKey])
	}
	pickReqs = scheduler.snapshot()
	if len(pickReqs) != 3 {
		t.Fatalf("scheduler pick requests after unauth = %d, want 3", len(pickReqs))
	}
	if _, exists := pickReqs[2].Options.Metadata[coreexecutor.CallerScopeMetadataKey]; exists {
		t.Errorf("unauthenticated scheduler pick request unexpectedly included %q: %#v", coreexecutor.CallerScopeMetadataKey, pickReqs[2].Options.Metadata[coreexecutor.CallerScopeMetadataKey])
	}
}

func TestCodexAlphaSearchIsolatesSessionAffinityByCallerScope(t *testing.T) {
	cfg := &proxyconfig.Config{
		SDKConfig: sdkconfig.SDKConfig{
			APIKeys: []string{"caller-key-a", "caller-key-b"},
		},
	}
	server := newTestServerWithConfig(t, cfg)
	affinitySelector := auth.NewSessionAffinitySelector(&auth.RoundRobinSelector{})
	t.Cleanup(affinitySelector.Stop)
	server.handlers.AuthManager.SetSelector(affinitySelector)
	executor := &codexSearchCaptureExecutor{}
	server.handlers.AuthManager.RegisterExecutor(executor)
	for _, id := range []string{"codex-auth-a", "codex-auth-b"} {
		registry.GetGlobalRegistry().RegisterClient(id, "codex", []*registry.ModelInfo{{ID: "gpt-5.6-luna"}})
		t.Cleanup(func() {
			registry.GetGlobalRegistry().UnregisterClient(id)
		})
		credential := &auth.Auth{
			ID:       id,
			Provider: "codex",
			Status:   auth.StatusActive,
			Metadata: map[string]any{"access_token": id},
		}
		if _, errRegister := server.handlers.AuthManager.Register(context.Background(), credential); errRegister != nil {
			t.Fatalf("register Codex auth %s: %v", id, errRegister)
		}
	}

	const sharedPayload = `{"id":"shared-session-id","model":"gpt-5.6-luna"}`
	// Use A, B, B, A ordering so plain round-robin without affinity cannot pass by coincidence.
	for _, apiKey := range []string{"caller-key-a", "caller-key-b", "caller-key-b", "caller-key-a"} {
		req := httptest.NewRequest(http.MethodPost, "/v1/alpha/search", strings.NewReader(sharedPayload))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		rr := httptest.NewRecorder()
		server.engine.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("key %s status = %d, want 200; body=%s", apiKey, rr.Code, rr.Body.String())
		}
	}

	if got, want := len(executor.authIDs), 4; got != want {
		t.Fatalf("selected auth count = %d, want %d", got, want)
	}
	if executor.authIDs[0] == executor.authIDs[1] {
		t.Fatalf("distinct callers with same session id collided on auth %q: %v", executor.authIDs[0], executor.authIDs)
	}
	if executor.authIDs[2] != executor.authIDs[1] {
		t.Fatalf("caller B second request got %q, want affinity %q", executor.authIDs[2], executor.authIDs[1])
	}
	if executor.authIDs[3] != executor.authIDs[0] {
		t.Fatalf("caller A second request got %q, want affinity %q", executor.authIDs[3], executor.authIDs[0])
	}
}

func TestCodexAlphaSearchEmitsNonRetryableHeaderOnTerminalQuota(t *testing.T) {
	cfg := &proxyconfig.Config{
		SDKConfig: sdkconfig.SDKConfig{
			APIKeys: []string{"caller-key-quota"},
		},
	}
	server := newTestServerWithConfig(t, cfg)
	server.handlers.AuthManager.RegisterExecutor(&codexSearchCaptureExecutor{})
	const id = "codex-search-quota"
	const model = "gpt-5.6-luna"
	registry.GetGlobalRegistry().RegisterClient(id, "codex", []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(id)
	})
	credential := &auth.Auth{
		ID:       id,
		Provider: "codex",
		Status:   auth.StatusActive,
		Metadata: map[string]any{"access_token": id},
	}
	if _, errRegister := server.handlers.AuthManager.Register(context.Background(), credential); errRegister != nil {
		t.Fatalf("register Codex auth: %v", errRegister)
	}
	window := 2 * time.Hour
	server.handlers.AuthManager.MarkResult(context.Background(), auth.Result{
		AuthID:          id,
		Provider:        "codex",
		Model:           model,
		CredentialScope: true,
		RetryAfter:      &window,
		Error:           &auth.Error{HTTPStatus: http.StatusTooManyRequests, Message: `{"error":{"type":"usage_limit_reached","message":"plan exhausted"}}`},
	})

	req := httptest.NewRequest(http.MethodPost, "/v1/alpha/search", strings.NewReader(`{"model":"gpt-5.6-luna"}`))
	req.Header.Set("Authorization", "Bearer caller-key-quota")
	rr := httptest.NewRecorder()
	server.engine.ServeHTTP(rr, req)

	if rr.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429; body=%s", rr.Code, rr.Body.String())
	}
	if got := rr.Header().Get("X-Should-Retry"); got != "false" {
		t.Fatalf("X-Should-Retry = %q, want false (headers=%v)", got, rr.Header())
	}
	if got := rr.Header().Get("Retry-After"); got != "" {
		t.Fatalf("Retry-After = %q, want empty (headers=%v)", got, rr.Header())
	}
	errObj := ojson.Parse(rr.Body.String()).Get("error")
	if !errObj.IsObject() || errObj.Get("type").String() != "usage_limit_reached" || errObj.Get("retryable").Raw != "false" || errObj.Get("resets_at").Int() <= 0 {
		t.Fatalf("body = %s, want structured terminal quota JSON object", rr.Body.String())
	}
}
