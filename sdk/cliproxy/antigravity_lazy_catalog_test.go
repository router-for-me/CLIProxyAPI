package cliproxy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestAntigravityLazyCatalogOnFirstRequest(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)
	const model = "demand-only-dynamic-model-8662"
	var probes, refreshes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		probes.Add(1)
		if r.Header.Get("Authorization") != "Bearer new-access-token" {
			t.Errorf("probe used stale bearer")
			w.WriteHeader(401)
			return
		}
		_, _ = fmt.Fprintf(w, `{"models":{%q:{"maxTokens":1}}}`, model)
	}))
	defer server.Close()
	cfg := &config.Config{}
	cfg.Antigravity.RefreshMode = "lazy"
	mgr := coreauth.NewManager(nil, nil, nil)
	mgr.SetConfig(cfg)
	mgr.RegisterExecutor(&mockAntigravityRefreshExecutor{onRefresh: func(*coreauth.Auth) { refreshes.Add(1) }})
	s := &Service{cfg: cfg, coreManager: mgr}
	mgr.SetLazyAntigravityCatalogResolver(s.ensureLazyAntigravityCatalog)
	a := antigravityTestAuth(t.Name(), server.URL)
	a.Metadata["expired"] = time.Now().Add(-time.Hour).Format(time.RFC3339)
	a.Metadata["refresh_token"] = "fixture"
	a, err := mgr.Register(t.Context(), a)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(a.ID) })
	s.registerModelsForAuth(t.Context(), a)
	s.refreshAntigravityModels(t.Context())
	s.WaitAntigravityProbes()
	if probes.Load() != 0 || refreshes.Load() != 0 || GlobalModelRegistry().ClientSupportsModel(a.ID, model) {
		t.Fatal("idle discovery refreshed or published an unverified route")
	}

	mgr.EnsureLazyAntigravityCatalog(t.Context(), model)
	s.WaitAntigravityProbes()
	if refreshes.Load() != 1 || probes.Load() != 1 || !GlobalModelRegistry().ClientSupportsModel(a.ID, model) {
		t.Fatalf("first demand: refreshes=%d probes=%d models=%v", refreshes.Load(), probes.Load(), GlobalModelRegistry().GetModelsForClient(a.ID))
	}
	if GlobalModelRegistry().ClientSupportsModel(a.ID, "claude-sonnet-4-5") {
		t.Fatal("published model not in upstream catalog")
	}
}

func TestAntigravityLazyCatalogIdleV1Alpha(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); w.WriteHeader(403) }))
	defer srv.Close()
	old := antigravityAICodeTokenEndpoint
	antigravityAICodeTokenEndpoint = srv.URL
	t.Cleanup(func() { antigravityAICodeTokenEndpoint = old })
	cfg := &config.Config{}
	cfg.Antigravity.RefreshMode = "lazy"
	cfg.Antigravity.AICodeEndpointMode = "v1alpha"
	mgr := coreauth.NewManager(nil, nil, nil)
	mgr.SetConfig(cfg)
	s := &Service{cfg: cfg, coreManager: mgr}
	a := antigravityTestAuth(t.Name(), srv.URL)
	a.Metadata["expired"] = time.Now().Add(time.Hour).Format(time.RFC3339)
	a.Metadata["aicode_scope_granted"] = true
	a.Metadata["refresh_token"] = "idle-test"
	a, err := mgr.Register(t.Context(), a)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(a.ID) })
	s.registerModelsForAuth(t.Context(), a)
	s.refreshAntigravityModels(t.Context())
	s.WaitAntigravityProbes()
	if calls.Load() != 0 {
		t.Fatalf("idle v1alpha discovery made %d calls", calls.Load())
	}
}

type mockAntigravityLazyFailoverExecutor struct {
	mu           sync.Mutex
	refreshedIDs []string
	onExecute    func(*coreauth.Auth) (cliproxyexecutor.Response, error)
}

func (e *mockAntigravityLazyFailoverExecutor) Identifier() string { return "antigravity" }

func (e *mockAntigravityLazyFailoverExecutor) Refresh(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	e.mu.Lock()
	e.refreshedIDs = append(e.refreshedIDs, auth.ID)
	e.mu.Unlock()
	if auth.Metadata == nil {
		auth.Metadata = make(map[string]any)
	}
	auth.Metadata["access_token"] = "refreshed-token-" + auth.ID
	auth.Metadata["expired"] = time.Now().Add(time.Hour).Format(time.RFC3339)
	return auth, nil
}

func (e *mockAntigravityLazyFailoverExecutor) Execute(_ context.Context, auth *coreauth.Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	if e.onExecute != nil {
		return e.onExecute(auth)
	}
	return cliproxyexecutor.Response{Payload: []byte("ok:" + auth.ID)}, nil
}

func (e *mockAntigravityLazyFailoverExecutor) ExecuteStream(context.Context, *coreauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	return nil, nil
}

func (e *mockAntigravityLazyFailoverExecutor) CountTokens(context.Context, *coreauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}

func (e *mockAntigravityLazyFailoverExecutor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

func TestAntigravityLazyCatalogSkipsModelCooledAccount(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)
	const model = "lazy-cooldown-model-8697"

	var probeTokens sync.Map
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		probeTokens.Store(r.Header.Get("Authorization"), true)
		_, _ = fmt.Fprintf(w, `{"models":{%q:{"maxTokens":1}}}`, model)
	}))
	defer server.Close()

	cfg := &config.Config{}
	cfg.Antigravity.RefreshMode = "lazy"
	mgr := coreauth.NewManager(nil, nil, nil)
	mgr.SetConfig(cfg)
	execMock := &mockAntigravityLazyFailoverExecutor{}
	mgr.RegisterExecutor(execMock)
	s := &Service{cfg: cfg, coreManager: mgr}
	mgr.SetLazyAntigravityCatalogResolver(s.ensureLazyAntigravityCatalog)

	future := time.Now().Add(10 * time.Minute)
	// Register multiple already-published accounts that are on 429 model cooldown
	// so map iteration order reliably visits cooled accounts before the healthy one.
	for i := 0; i < 16; i++ {
		cooled := antigravityTestAuth(fmt.Sprintf("%s-cooled-%02d", t.Name(), i), server.URL)
		cooled.Metadata["expired"] = time.Now().Add(time.Hour).Format(time.RFC3339)
		cooled.Metadata["refresh_token"] = fmt.Sprintf("rt-cooled-%02d", i)
		cooled.ModelStates = map[string]*coreauth.ModelState{
			model: {
				Status:         coreauth.StatusActive,
				Unavailable:    true,
				NextRetryAfter: future,
				Quota: coreauth.QuotaState{
					Exceeded:      true,
					Reason:        "quota",
					NextRecoverAt: future,
				},
			},
		}
		regCooled, errReg := mgr.Register(t.Context(), cooled)
		if errReg != nil {
			t.Fatal(errReg)
		}
		t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(regCooled.ID) })
		GlobalModelRegistry().RegisterClient(regCooled.ID, "antigravity", []*registry.ModelInfo{{ID: model}})
	}

	// Healthy account starts unprobed with an expired token (normal under lazy mode).
	healthy := antigravityTestAuth(t.Name()+"-healthy", server.URL)
	healthy.Metadata["expired"] = time.Now().Add(-time.Hour).Format(time.RFC3339)
	healthy.Metadata["refresh_token"] = "rt-healthy"
	regHealthy, errRegHealthy := mgr.Register(t.Context(), healthy)
	if errRegHealthy != nil {
		t.Fatal(errRegHealthy)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(regHealthy.ID) })

	mgr.EnsureLazyAntigravityCatalog(t.Context(), model)
	s.WaitAntigravityProbes()

	if !GlobalModelRegistry().ClientSupportsModel(regHealthy.ID, model) {
		t.Fatalf("healthy unprobed account %s was not discovered while cooled accounts were registered for %s", regHealthy.ID, model)
	}
	execMock.mu.Lock()
	refreshed := append([]string(nil), execMock.refreshedIDs...)
	execMock.mu.Unlock()
	if len(refreshed) != 1 || refreshed[0] != regHealthy.ID {
		t.Fatalf("expected only healthy account %s to be refreshed, got %v", regHealthy.ID, refreshed)
	}
	probeTokens.Range(func(k, _ any) bool {
		if k.(string) != "Bearer refreshed-token-"+regHealthy.ID {
			t.Fatalf("unexpected probe for cooled account token %q", k.(string))
		}
		return true
	})

	resp, errExec := mgr.Execute(t.Context(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
	if errExec != nil {
		t.Fatalf("Execute failed despite healthy account available: %v", errExec)
	}
	if string(resp.Payload) != "ok:"+regHealthy.ID {
		t.Fatalf("Execute routed to %q, want %q", string(resp.Payload), "ok:"+regHealthy.ID)
	}
}

func TestAntigravityLazyCatalogSkipsCredentialUnavailableAccount(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)
	const model = "lazy-cred-unavail-model-8697"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, `{"models":{%q:{"maxTokens":1}}}`, model)
	}))
	defer server.Close()

	cfg := &config.Config{}
	cfg.Antigravity.RefreshMode = "lazy"
	mgr := coreauth.NewManager(nil, nil, nil)
	mgr.SetConfig(cfg)
	mgr.RegisterExecutor(&mockAntigravityLazyFailoverExecutor{})
	s := &Service{cfg: cfg, coreManager: mgr}
	mgr.SetLazyAntigravityCatalogResolver(s.ensureLazyAntigravityCatalog)

	future := time.Now().Add(10 * time.Minute)
	for i := 0; i < 16; i++ {
		unavail := antigravityTestAuth(fmt.Sprintf("%s-unavail-%02d", t.Name(), i), server.URL)
		unavail.Metadata["expired"] = time.Now().Add(time.Hour).Format(time.RFC3339)
		unavail.Metadata["refresh_token"] = fmt.Sprintf("rt-unavail-%02d", i)
		unavail.Unavailable = true
		unavail.NextRetryAfter = future
		unavail.Quota = coreauth.QuotaState{
			Exceeded:      true,
			Reason:        "credential_quota",
			NextRecoverAt: future,
		}
		regUnavail, errReg := mgr.Register(t.Context(), unavail)
		if errReg != nil {
			t.Fatal(errReg)
		}
		t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(regUnavail.ID) })
		GlobalModelRegistry().RegisterClient(regUnavail.ID, "antigravity", []*registry.ModelInfo{{ID: model}})
	}

	healthy := antigravityTestAuth(t.Name()+"-healthy", server.URL)
	healthy.Metadata["expired"] = time.Now().Add(-time.Hour).Format(time.RFC3339)
	healthy.Metadata["refresh_token"] = "rt-healthy"
	regHealthy, errRegHealthy := mgr.Register(t.Context(), healthy)
	if errRegHealthy != nil {
		t.Fatal(errRegHealthy)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(regHealthy.ID) })

	mgr.EnsureLazyAntigravityCatalog(t.Context(), model)
	s.WaitAntigravityProbes()

	if !GlobalModelRegistry().ClientSupportsModel(regHealthy.ID, model) {
		t.Fatalf("healthy unprobed account %s was not discovered while credential-unavailable accounts were registered for %s", regHealthy.ID, model)
	}
}

func TestAntigravityLazyCatalogFailoverOnMidRequest429(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)
	const model = "lazy-mid-request-429-8697"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, `{"models":{%q:{"maxTokens":1}}}`, model)
	}))
	defer server.Close()

	cfg := &config.Config{}
	cfg.Antigravity.RefreshMode = "lazy"
	mgr := coreauth.NewManager(nil, nil, nil)
	mgr.SetConfig(cfg)

	var firstAuthID string
	var mu sync.Mutex
	mgr.RegisterExecutor(&mockAntigravityLazyFailoverExecutor{
		onExecute: func(a *coreauth.Auth) (cliproxyexecutor.Response, error) {
			mu.Lock()
			if firstAuthID == "" {
				firstAuthID = a.ID
			}
			isFirst := firstAuthID == a.ID
			mu.Unlock()
			if isFirst {
				return cliproxyexecutor.Response{}, &coreauth.Error{
					Code:       "rate_limit_exceeded",
					Message:    "quota exhausted",
					HTTPStatus: http.StatusTooManyRequests,
					Retryable:  true,
				}
			}
			return cliproxyexecutor.Response{Payload: []byte("ok:" + a.ID)}, nil
		},
	})
	s := &Service{cfg: cfg, coreManager: mgr}
	mgr.SetLazyAntigravityCatalogResolver(s.ensureLazyAntigravityCatalog)

	for i := 0; i < 2; i++ {
		acc := antigravityTestAuth(fmt.Sprintf("%s-acc-%d", t.Name(), i), server.URL)
		acc.Metadata["expired"] = time.Now().Add(time.Hour).Format(time.RFC3339)
		acc.Metadata["refresh_token"] = fmt.Sprintf("rt-acc-%d", i)
		regAcc, errReg := mgr.Register(t.Context(), acc)
		if errReg != nil {
			t.Fatal(errReg)
		}
		t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(regAcc.ID) })
	}

	resp, errExec := mgr.Execute(t.Context(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
	if errExec != nil {
		t.Fatalf("Execute failed to fail over to second unprobed account after mid-request 429: %v", errExec)
	}
	mu.Lock()
	failedID := firstAuthID
	mu.Unlock()
	if string(resp.Payload) == "ok:"+failedID {
		t.Fatalf("expected failover away from %s, got %q", failedID, string(resp.Payload))
	}
}

func TestAntigravityLazyCatalogDoesNotSkipSiblingOrExpiredCooldown(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)
	const model = "lazy-target-model-8697"
	const siblingModel = "lazy-sibling-model-8697"

	now := time.Now()
	cfg := &config.Config{}
	cfg.Antigravity.RefreshMode = "lazy"
	mgr := coreauth.NewManager(nil, nil, nil)
	mgr.SetConfig(cfg)

	siblingCooled := &coreauth.Auth{
		ID:       "sibling-cooled",
		Provider: "antigravity",
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{"expired": now.Add(-time.Hour).Format(time.RFC3339)},
		ModelStates: map[string]*coreauth.ModelState{
			siblingModel: {
				Status:         coreauth.StatusActive,
				Unavailable:    true,
				NextRetryAfter: now.Add(10 * time.Minute),
				Quota:          coreauth.QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: now.Add(10 * time.Minute)},
			},
		},
	}
	if !mgr.IsAuthAvailableForLazyCatalogDiscovery(siblingCooled, model, now) {
		t.Fatal("account cooled only on a sibling model must remain eligible for lazy discovery of target model")
	}

	expiredCooldown := &coreauth.Auth{
		ID:       "expired-cooldown",
		Provider: "antigravity",
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{"expired": now.Add(-time.Hour).Format(time.RFC3339)},
		ModelStates: map[string]*coreauth.ModelState{
			model: {
				Status:         coreauth.StatusActive,
				Unavailable:    true,
				NextRetryAfter: now.Add(-time.Second),
				Quota:          coreauth.QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: now.Add(-time.Second)},
			},
		},
	}
	if !mgr.IsAuthAvailableForLazyCatalogDiscovery(expiredCooldown, model, now) {
		t.Fatal("account with expired model cooldown must remain eligible for lazy discovery")
	}
}

func TestAntigravityLazyCatalogRediscoversOnFirstPickConcurrentCooldown(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)
	const model = "lazy-first-pick-concurrent-cooldown-8697"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, `{"models":{%q:{"maxTokens":1}}}`, model)
	}))
	defer server.Close()

	cfg := &config.Config{}
	cfg.Antigravity.RefreshMode = "lazy"
	cfg.RequestRetry = 0
	mgr := coreauth.NewManager(nil, nil, nil)
	mgr.SetConfig(cfg)
	mgr.RegisterExecutor(&mockAntigravityLazyFailoverExecutor{})
	s := &Service{cfg: cfg, coreManager: mgr}

	var accIDs []string
	for i := 0; i < 2; i++ {
		acc := antigravityTestAuth(fmt.Sprintf("%s-acc-%d", t.Name(), i), server.URL)
		acc.Metadata["expired"] = time.Now().Add(time.Hour).Format(time.RFC3339)
		acc.Metadata["refresh_token"] = fmt.Sprintf("rt-acc-%d", i)
		regAcc, errReg := mgr.Register(t.Context(), acc)
		if errReg != nil {
			t.Fatal(errReg)
		}
		accIDs = append(accIDs, regAcc.ID)
		t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(regAcc.ID) })
	}

	var discoveryCalls atomic.Int32
	var cooledID string
	var mu sync.Mutex
	mgr.SetLazyAntigravityCatalogResolver(func(ctx context.Context, targetModel string) {
		s.ensureLazyAntigravityCatalog(ctx, targetModel)
		if discoveryCalls.Add(1) == 1 {
			// Deterministically cool whichever account was published on the initial pass
			// before the first pickNextMixed executes.
			for _, id := range accIDs {
				if GlobalModelRegistry().ClientSupportsModel(id, model) {
					mu.Lock()
					cooledID = id
					mu.Unlock()
					mgr.MarkResult(ctx, coreauth.Result{
						AuthID:   id,
						Provider: "antigravity",
						Model:    model,
						Success:  false,
						Error: &coreauth.Error{
							Code:       "rate_limit_exceeded",
							Message:    "concurrent 429",
							HTTPStatus: http.StatusTooManyRequests,
							Retryable:  true,
						},
					})
					break
				}
			}
		}
	})

	resp, errExec := mgr.Execute(t.Context(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
	if errExec != nil {
		t.Fatalf("Execute failed after concurrent cooldown before first pick: %v", errExec)
	}
	mu.Lock()
	firstCooled := cooledID
	mu.Unlock()
	if firstCooled == "" {
		t.Fatal("initial lazy discovery did not publish any account")
	}
	if discoveryCalls.Load() != 2 {
		t.Fatalf("discoveryCalls = %d, want 2 (initial + bounded rediscovery on first pick failure)", discoveryCalls.Load())
	}
	if string(resp.Payload) == "ok:"+firstCooled {
		t.Fatalf("expected execution on rediscovered healthy account, got cooled account %q", firstCooled)
	}
}

func TestAntigravityLazyCatalogExcludesTriedAuthsWhenCoolingDisabled(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)

	// Repeat across multiple iterations so randomized map iteration reliably visits
	// the tried account before the unprobed healthy account during rediscovery.
	for iter := 0; iter < 16; iter++ {
		model := fmt.Sprintf("lazy-disable-cooling-failover-8697-%02d", iter)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprintf(w, `{"models":{%q:{"maxTokens":1}}}`, model)
		}))

		cfg := &config.Config{}
		cfg.Antigravity.RefreshMode = "lazy"
		cfg.DisableCooling = true
		cfg.RequestRetry = 0
		mgr := coreauth.NewManager(nil, nil, nil)
		mgr.SetConfig(cfg)

		var firstAuthID string
		var mu sync.Mutex
		mgr.RegisterExecutor(&mockAntigravityLazyFailoverExecutor{
			onExecute: func(a *coreauth.Auth) (cliproxyexecutor.Response, error) {
				mu.Lock()
				if firstAuthID == "" {
					firstAuthID = a.ID
				}
				isFirst := firstAuthID == a.ID
				mu.Unlock()
				if isFirst {
					return cliproxyexecutor.Response{}, &coreauth.Error{
						Code:       "rate_limit_exceeded",
						Message:    "quota exhausted without cooling",
						HTTPStatus: http.StatusTooManyRequests,
						Retryable:  true,
					}
				}
				return cliproxyexecutor.Response{Payload: []byte("ok:" + a.ID)}, nil
			},
		})
		s := &Service{cfg: cfg, coreManager: mgr}
		mgr.SetLazyAntigravityCatalogResolver(s.ensureLazyAntigravityCatalog)

		var registeredIDs []string
		for i := 0; i < 2; i++ {
			acc := antigravityTestAuth(fmt.Sprintf("%s-%02d-acc-%d", t.Name(), iter, i), server.URL)
			acc.Metadata["expired"] = time.Now().Add(time.Hour).Format(time.RFC3339)
			acc.Metadata["refresh_token"] = fmt.Sprintf("rt-%02d-acc-%d", iter, i)
			regAcc, errReg := mgr.Register(t.Context(), acc)
			if errReg != nil {
				server.Close()
				t.Fatal(errReg)
			}
			registeredIDs = append(registeredIDs, regAcc.ID)
		}

		resp, errExec := mgr.Execute(t.Context(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
		for _, id := range registeredIDs {
			GlobalModelRegistry().UnregisterClient(id)
		}
		server.Close()
		if errExec != nil {
			t.Fatalf("iter %d: Execute failed to discover second account when disable-cooling is enabled: %v", iter, errExec)
		}
		mu.Lock()
		failedID := firstAuthID
		mu.Unlock()
		if failedID == "" || string(resp.Payload) == "ok:"+failedID {
			t.Fatalf("iter %d: expected failover away from tried account %q, got %q", iter, failedID, string(resp.Payload))
		}
		failedAuth, exists := mgr.GetByID(failedID)
		if !exists || failedAuth == nil {
			t.Fatalf("iter %d: failed auth %s missing", iter, failedID)
		}
		if !mgr.IsAuthAvailableForLazyCatalogDiscovery(failedAuth, model, time.Now()) {
			t.Fatalf("iter %d: precondition: disable-cooling should leave failed auth without cooldown state", iter)
		}
	}
}

func TestAntigravityLazyCatalogWarmHitSkipsModelReplacement(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)
	const model = "lazy-warm-hit-model-8877"

	var probes, refreshes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		probes.Add(1)
		_, _ = fmt.Fprintf(w, `{"models":{%q:{"maxTokens":1}}}`, model)
	}))
	defer server.Close()

	cfg := &config.Config{}
	cfg.Antigravity.RefreshMode = "lazy"
	mgr := coreauth.NewManager(nil, nil, nil)
	mgr.SetConfig(cfg)
	mgr.RegisterExecutor(&mockAntigravityLazyWarmExecutor{
		onRefresh: func(*coreauth.Auth) { refreshes.Add(1) },
	})
	s := &Service{cfg: cfg, coreManager: mgr}
	mgr.SetLazyAntigravityCatalogResolver(s.ensureLazyAntigravityCatalog)

	acc := antigravityTestAuth(t.Name(), server.URL)
	acc.Metadata["expired"] = time.Now().Add(time.Hour).Format(time.RFC3339)
	acc.Metadata["refresh_token"] = "rt-warm"
	regAcc, errReg := mgr.Register(t.Context(), acc)
	if errReg != nil {
		t.Fatal(errReg)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(regAcc.ID) })

	// Cold start: first discovery probes upstream and publishes the catalog once.
	mgr.EnsureLazyAntigravityCatalog(t.Context(), model)
	s.WaitAntigravityProbes()
	if probes.Load() != 1 || !GlobalModelRegistry().ClientSupportsModel(regAcc.ID, model) {
		t.Fatalf("cold discovery: probes=%d supports=%v", probes.Load(), GlobalModelRegistry().ClientSupportsModel(regAcc.ID, model))
	}
	epochAfterCold := GlobalModelRegistry().ClientRegistrationEpoch(regAcc.ID)
	if epochAfterCold == 0 {
		t.Fatal("expected non-zero registration epoch after cold publication")
	}

	// Warm requests across direct discovery, Execute, ExecuteCount, and ExecuteStream
	// must NOT re-run ReplaceClientModelsWithCandidates (which advances the epoch).
	mgr.EnsureLazyAntigravityCatalog(t.Context(), model)
	if _, errExec := mgr.Execute(t.Context(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{}); errExec != nil {
		t.Fatalf("Execute warm request failed: %v", errExec)
	}
	if _, errCount := mgr.ExecuteCount(t.Context(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{}); errCount != nil {
		t.Fatalf("ExecuteCount warm request failed: %v", errCount)
	}
	streamRes, errStream := mgr.ExecuteStream(t.Context(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
	if errStream != nil {
		t.Fatalf("ExecuteStream warm request failed: %v", errStream)
	}
	if streamRes != nil && streamRes.Chunks != nil {
		for range streamRes.Chunks {
		}
	}
	s.WaitAntigravityProbes()

	if gotEpoch := GlobalModelRegistry().ClientRegistrationEpoch(regAcc.ID); gotEpoch != epochAfterCold {
		t.Fatalf("warm requests replaced registry models: registration epoch advanced from %d to %d", epochAfterCold, gotEpoch)
	}
	if probes.Load() != 1 || refreshes.Load() != 0 {
		t.Fatalf("warm requests triggered unexpected refresh/probe: probes=%d refreshes=%d", probes.Load(), refreshes.Load())
	}
}

func TestAntigravityLazyCatalogWarmHitDoesNotProbeColdAccounts(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)
	const model = "lazy-warm-pool-model-8877"

	var probes, refreshes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		probes.Add(1)
		_, _ = fmt.Fprintf(w, `{"models":{%q:{"maxTokens":1}}}`, model)
	}))
	defer server.Close()

	cfg := &config.Config{}
	cfg.Antigravity.RefreshMode = "lazy"
	mgr := coreauth.NewManager(nil, nil, nil)
	mgr.SetConfig(cfg)
	mgr.RegisterExecutor(&mockAntigravityLazyWarmExecutor{
		onRefresh: func(*coreauth.Auth) { refreshes.Add(1) },
	})
	s := &Service{cfg: cfg, coreManager: mgr}
	mgr.SetLazyAntigravityCatalogResolver(s.ensureLazyAntigravityCatalog)

	var accIDs []string
	for i := 0; i < 16; i++ {
		acc := antigravityTestAuth(fmt.Sprintf("%s-acc-%02d", t.Name(), i), server.URL)
		acc.Metadata["expired"] = time.Now().Add(-time.Hour).Format(time.RFC3339)
		acc.Metadata["refresh_token"] = fmt.Sprintf("rt-pool-%02d", i)
		regAcc, errReg := mgr.Register(t.Context(), acc)
		if errReg != nil {
			t.Fatal(errReg)
		}
		accIDs = append(accIDs, regAcc.ID)
		t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(regAcc.ID) })
	}

	mgr.EnsureLazyAntigravityCatalog(t.Context(), model)
	s.WaitAntigravityProbes()
	if probes.Load() != 1 || refreshes.Load() != 1 {
		t.Fatalf("cold discovery: probes=%d refreshes=%d, want 1/1", probes.Load(), refreshes.Load())
	}
	var warmID string
	for _, id := range accIDs {
		if GlobalModelRegistry().ClientSupportsModel(id, model) {
			warmID = id
			break
		}
	}
	if warmID == "" {
		t.Fatal("expected one account to be warmed after cold discovery")
	}
	epochAfterCold := GlobalModelRegistry().ClientRegistrationEpoch(warmID)

	// Repeated warm calls across randomized map iteration must neither wake cold
	// accounts nor advance the warm account's registration epoch.
	for i := 0; i < 24; i++ {
		mgr.EnsureLazyAntigravityCatalog(t.Context(), model)
	}
	s.WaitAntigravityProbes()
	if probes.Load() != 1 || refreshes.Load() != 1 {
		t.Fatalf("warm requests woke cold accounts: probes=%d refreshes=%d, want 1/1", probes.Load(), refreshes.Load())
	}
	if gotEpoch := GlobalModelRegistry().ClientRegistrationEpoch(warmID); gotEpoch != epochAfterCold {
		t.Fatalf("warm account epoch advanced from %d to %d", epochAfterCold, gotEpoch)
	}
}

func TestAntigravityLazyCatalogColdStartAutoStopsAfterFirstEligibleAccount(t *testing.T) {
	for _, tc := range []struct {
		name  string
		model string
	}{
		{name: "bare_auto", model: "auto"},
		{name: "suffixed_auto", model: "auto(high)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetAntigravityCapabilityCache()
			t.Cleanup(resetAntigravityCapabilityCache)
			concreteModel := fmt.Sprintf("lazy-auto-concrete-8877-%s", tc.name)

			var probes, refreshes atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				probes.Add(1)
				_, _ = fmt.Fprintf(w, `{"models":{%q:{"maxTokens":1}}}`, concreteModel)
			}))
			defer server.Close()

			cfg := &config.Config{}
			cfg.Antigravity.RefreshMode = "lazy"
			mgr := coreauth.NewManager(nil, nil, nil)
			mgr.SetConfig(cfg)
			mgr.RegisterExecutor(&mockAntigravityLazyWarmExecutor{
				onRefresh: func(*coreauth.Auth) { refreshes.Add(1) },
			})
			s := &Service{cfg: cfg, coreManager: mgr}
			mgr.SetLazyAntigravityCatalogResolver(s.ensureLazyAntigravityCatalog)

			var accIDs []string
			for i := 0; i < 4; i++ {
				acc := antigravityTestAuth(fmt.Sprintf("%s-%s-acc-%d", t.Name(), tc.name, i), server.URL)
				acc.Metadata["expired"] = time.Now().Add(-time.Hour).Format(time.RFC3339)
				acc.Metadata["refresh_token"] = fmt.Sprintf("rt-%s-%d", tc.name, i)
				regAcc, errReg := mgr.Register(t.Context(), acc)
				if errReg != nil {
					t.Fatal(errReg)
				}
				accIDs = append(accIDs, regAcc.ID)
				t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(regAcc.ID) })
			}

			mgr.EnsureLazyAntigravityCatalog(t.Context(), tc.model)
			s.WaitAntigravityProbes()

			if refreshes.Load() != 1 || probes.Load() != 1 {
				t.Fatalf("cold-start %q refreshed=%d probed=%d, want 1/1 (must stop after first eligible account)", tc.model, refreshes.Load(), probes.Load())
			}
			var discoveredID string
			discoveredCount := 0
			for _, id := range accIDs {
				if len(GlobalModelRegistry().GetModelsForClient(id)) > 0 {
					discoveredCount++
					discoveredID = id
				}
			}
			if discoveredCount != 1 || !GlobalModelRegistry().ClientSupportsModel(discoveredID, concreteModel) {
				t.Fatalf("expected exactly 1 account publishing %q, got count=%d id=%q", concreteModel, discoveredCount, discoveredID)
			}

			// Subsequent warm "auto" calls must not re-probe, refresh, or replace models.
			epochAfterCold := GlobalModelRegistry().ClientRegistrationEpoch(discoveredID)
			for i := 0; i < 12; i++ {
				mgr.EnsureLazyAntigravityCatalog(t.Context(), tc.model)
			}
			s.WaitAntigravityProbes()
			if refreshes.Load() != 1 || probes.Load() != 1 {
				t.Fatalf("warm %q triggered extra refresh/probe: refreshed=%d probed=%d, want 1/1", tc.model, refreshes.Load(), probes.Load())
			}
			if gotEpoch := GlobalModelRegistry().ClientRegistrationEpoch(discoveredID); gotEpoch != epochAfterCold {
				t.Fatalf("warm %q advanced epoch from %d to %d", tc.model, epochAfterCold, gotEpoch)
			}
		})
	}
}

func TestAntigravityLazyCatalogAutoFailoverAndCacheLifecycle(t *testing.T) {
	t.Run("skips_empty_catalog_and_all_cooled_account_for_auto", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		t.Cleanup(resetAntigravityCapabilityCache)
		const concreteModel = "lazy-auto-failover-model-8877"

		var emptyProbes, cooledProbes, healthyProbes atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			authHeader := r.Header.Get("Authorization")
			switch {
			case strings.Contains(authHeader, "empty"):
				emptyProbes.Add(1)
				_, _ = fmt.Fprint(w, `{"models":{}}`)
			case strings.Contains(authHeader, "cooled"):
				cooledProbes.Add(1)
				_, _ = fmt.Fprintf(w, `{"models":{%q:{"maxTokens":1}}}`, concreteModel)
			default:
				healthyProbes.Add(1)
				_, _ = fmt.Fprintf(w, `{"models":{%q:{"maxTokens":1}}}`, concreteModel)
			}
		}))
		defer server.Close()

		cfg := &config.Config{}
		cfg.Antigravity.RefreshMode = "lazy"
		mgr := coreauth.NewManager(nil, nil, nil)
		mgr.SetConfig(cfg)
		mgr.RegisterExecutor(&mockAntigravityLazyWarmExecutor{})
		s := &Service{cfg: cfg, coreManager: mgr}
		mgr.SetLazyAntigravityCatalogResolver(s.ensureLazyAntigravityCatalog)

		future := time.Now().Add(10 * time.Minute)
		emptyAcc := antigravityTestAuth(t.Name()+"-empty", server.URL)
		emptyAcc.Metadata["access_token"] = "tok-empty"
		emptyAcc.Metadata["expired"] = future.Format(time.RFC3339)
		emptyAcc.Metadata["refresh_token"] = "rt-empty"
		regEmpty, errRegEmpty := mgr.Register(t.Context(), emptyAcc)
		if errRegEmpty != nil {
			t.Fatal(errRegEmpty)
		}
		t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(regEmpty.ID) })

		cooledAcc := antigravityTestAuth(t.Name()+"-cooled", server.URL)
		cooledAcc.Metadata["access_token"] = "tok-cooled"
		cooledAcc.Metadata["expired"] = future.Format(time.RFC3339)
		cooledAcc.Metadata["refresh_token"] = "rt-cooled"
		cooledAcc.ModelStates = map[string]*coreauth.ModelState{
			concreteModel: {
				Status:         coreauth.StatusActive,
				Unavailable:    true,
				NextRetryAfter: future,
				Quota:          coreauth.QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: future},
			},
		}
		regCooled, errRegCooled := mgr.Register(t.Context(), cooledAcc)
		if errRegCooled != nil {
			t.Fatal(errRegCooled)
		}
		t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(regCooled.ID) })

		healthyAcc := antigravityTestAuth(t.Name()+"-healthy", server.URL)
		healthyAcc.Metadata["access_token"] = "tok-healthy"
		healthyAcc.Metadata["expired"] = future.Format(time.RFC3339)
		healthyAcc.Metadata["refresh_token"] = "rt-healthy"
		regHealthy, errRegHealthy := mgr.Register(t.Context(), healthyAcc)
		if errRegHealthy != nil {
			t.Fatal(errRegHealthy)
		}
		t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(regHealthy.ID) })

		mgr.EnsureLazyAntigravityCatalog(t.Context(), "auto")
		s.WaitAntigravityProbes()

		if !GlobalModelRegistry().ClientSupportsModel(regHealthy.ID, concreteModel) {
			t.Fatalf("healthy account %s was not discovered when peer accounts had empty catalog or cooled model", regHealthy.ID)
		}
		if healthyProbes.Load() != 1 {
			t.Fatalf("healthyProbes = %d, want 1", healthyProbes.Load())
		}
	})

	t.Run("expired_cache_reprobes_on_warm_request", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		t.Cleanup(resetAntigravityCapabilityCache)
		const model = "lazy-expiring-cache-model-8877"

		now := time.Now().Truncate(time.Second)
		var nowMu sync.RWMutex
		antigravityNowFunc = func() time.Time {
			nowMu.RLock()
			defer nowMu.RUnlock()
			return now
		}
		t.Cleanup(func() { antigravityNowFunc = time.Now })

		var probes atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			probes.Add(1)
			_, _ = fmt.Fprintf(w, `{"models":{%q:{"maxTokens":1}}}`, model)
		}))
		defer server.Close()

		cfg := &config.Config{}
		cfg.Antigravity.RefreshMode = "lazy"
		mgr := coreauth.NewManager(nil, nil, nil)
		mgr.SetConfig(cfg)
		mgr.RegisterExecutor(&mockAntigravityLazyWarmExecutor{})
		s := &Service{cfg: cfg, coreManager: mgr}
		mgr.SetLazyAntigravityCatalogResolver(s.ensureLazyAntigravityCatalog)

		acc := antigravityTestAuth(t.Name()+"-ttl", server.URL)
		acc.Metadata["expired"] = now.Add(24 * time.Hour).Format(time.RFC3339)
		acc.Metadata["refresh_token"] = "rt-ttl"
		regAcc, errReg := mgr.Register(t.Context(), acc)
		if errReg != nil {
			t.Fatal(errReg)
		}
		t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(regAcc.ID) })

		mgr.EnsureLazyAntigravityCatalog(t.Context(), model)
		s.WaitAntigravityProbes()
		if probes.Load() != 1 {
			t.Fatalf("initial probes = %d, want 1", probes.Load())
		}

		// Advance clock past capability cache TTL; warm request must re-probe upstream.
		nowMu.Lock()
		now = now.Add(antigravityCapabilityCacheTTL + time.Minute)
		nowMu.Unlock()

		mgr.EnsureLazyAntigravityCatalog(t.Context(), model)
		s.WaitAntigravityProbes()
		if probes.Load() != 2 {
			t.Fatalf("probes after cache TTL expiry = %d, want 2", probes.Load())
		}
	})

	t.Run("warm_published_account_refreshes_expired_token_without_reprobing", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		t.Cleanup(resetAntigravityCapabilityCache)
		const model = "lazy-expired-token-warm-cache-8877"

		var probes, refreshes atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			probes.Add(1)
			_, _ = fmt.Fprintf(w, `{"models":{%q:{"maxTokens":1}}}`, model)
		}))
		defer server.Close()

		cfg := &config.Config{}
		cfg.Antigravity.RefreshMode = "lazy"
		mgr := coreauth.NewManager(nil, nil, nil)
		mgr.SetConfig(cfg)
		mgr.RegisterExecutor(&mockAntigravityLazyWarmExecutor{
			onRefresh: func(*coreauth.Auth) { refreshes.Add(1) },
		})
		s := &Service{cfg: cfg, coreManager: mgr}
		mgr.SetLazyAntigravityCatalogResolver(s.ensureLazyAntigravityCatalog)

		acc := antigravityTestAuth(t.Name()+"-token-exp", server.URL)
		acc.Metadata["expired"] = time.Now().Add(time.Hour).Format(time.RFC3339)
		acc.Metadata["refresh_token"] = "rt-token-exp"
		regAcc, errReg := mgr.Register(t.Context(), acc)
		if errReg != nil {
			t.Fatal(errReg)
		}
		t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(regAcc.ID) })

		mgr.EnsureLazyAntigravityCatalog(t.Context(), model)
		s.WaitAntigravityProbes()
		if probes.Load() != 1 || refreshes.Load() != 0 {
			t.Fatalf("cold discovery: probes=%d refreshes=%d, want 1/0", probes.Load(), refreshes.Load())
		}
		epochAfterCold := GlobalModelRegistry().ClientRegistrationEpoch(regAcc.ID)

		// Expire the access token while the capability cache remains fresh.
		expiredSnapshot, exists := mgr.GetByID(regAcc.ID)
		if !exists || expiredSnapshot == nil {
			t.Fatal("registered auth missing")
		}
		expiredSnapshot.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
		if _, errUpdate := mgr.Update(t.Context(), expiredSnapshot); errUpdate != nil {
			t.Fatal(errUpdate)
		}

		mgr.EnsureLazyAntigravityCatalog(t.Context(), model)
		s.WaitAntigravityProbes()
		if refreshes.Load() != 1 {
			t.Fatalf("refreshes = %d, want 1 for expired access token", refreshes.Load())
		}
		if probes.Load() != 1 {
			t.Fatalf("probes = %d, want 1 (fresh catalog should not re-probe)", probes.Load())
		}
		if gotEpoch := GlobalModelRegistry().ClientRegistrationEpoch(regAcc.ID); gotEpoch != epochAfterCold {
			t.Fatalf("registration epoch advanced from %d to %d despite fresh published catalog", epochAfterCold, gotEpoch)
		}
	})

	t.Run("explicit_auto_alias_requires_literal_auto_support", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		t.Cleanup(resetAntigravityCapabilityCache)
		const concreteModel = "lazy-explicit-auto-concrete-8877"

		var probes atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			probes.Add(1)
			_, _ = fmt.Fprintf(w, `{"models":{%q:{"maxTokens":1}}}`, concreteModel)
		}))
		defer server.Close()

		// Register an explicit "auto" route on an external client first.
		externalID := t.Name() + "-external-auto"
		GlobalModelRegistry().RegisterClient(externalID, "openai-compatibility", []*registry.ModelInfo{{ID: "auto"}})
		t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(externalID) })

		cfg := &config.Config{}
		cfg.Antigravity.RefreshMode = "lazy"
		cfg.OAuthModelAlias = map[string][]config.OAuthModelAlias{
			"antigravity": {{Name: concreteModel, Alias: "auto"}},
		}
		mgr := coreauth.NewManager(nil, nil, nil)
		mgr.SetConfig(cfg)
		mgr.RegisterExecutor(&mockAntigravityLazyWarmExecutor{})
		s := &Service{cfg: cfg, coreManager: mgr}
		mgr.SetLazyAntigravityCatalogResolver(s.ensureLazyAntigravityCatalog)

		acc := antigravityTestAuth(t.Name()+"-ag-auto", server.URL)
		acc.Metadata["expired"] = time.Now().Add(time.Hour).Format(time.RFC3339)
		acc.Metadata["refresh_token"] = "rt-ag-auto"
		regAcc, errReg := mgr.Register(t.Context(), acc)
		if errReg != nil {
			t.Fatal(errReg)
		}
		t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(regAcc.ID) })

		mgr.EnsureLazyAntigravityCatalog(t.Context(), "auto")
		s.WaitAntigravityProbes()
		if probes.Load() != 1 || !GlobalModelRegistry().ClientSupportsModel(regAcc.ID, "auto") {
			t.Fatalf("explicit auto alias discovery: probes=%d supportsAuto=%v", probes.Load(), GlobalModelRegistry().ClientSupportsModel(regAcc.ID, "auto"))
		}
		epochAfterCold := GlobalModelRegistry().ClientRegistrationEpoch(regAcc.ID)

		mgr.EnsureLazyAntigravityCatalog(t.Context(), "auto")
		s.WaitAntigravityProbes()
		if probes.Load() != 1 || GlobalModelRegistry().ClientRegistrationEpoch(regAcc.ID) != epochAfterCold {
			t.Fatalf("warm explicit auto call re-probed or replaced models: probes=%d epoch=%d want=%d", probes.Load(), GlobalModelRegistry().ClientRegistrationEpoch(regAcc.ID), epochAfterCold)
		}
	})
}

type mockAntigravityLazyWarmExecutor struct {
	onRefresh func(*coreauth.Auth)
}

func (e *mockAntigravityLazyWarmExecutor) Identifier() string { return "antigravity" }

func (e *mockAntigravityLazyWarmExecutor) Refresh(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	if e.onRefresh != nil {
		e.onRefresh(auth)
	}
	if auth.Metadata == nil {
		auth.Metadata = make(map[string]any)
	}
	auth.Metadata["access_token"] = "refreshed-token-" + auth.ID
	auth.Metadata["expired"] = time.Now().Add(time.Hour).Format(time.RFC3339)
	return auth, nil
}

func (e *mockAntigravityLazyWarmExecutor) Execute(_ context.Context, auth *coreauth.Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{Payload: []byte("ok:" + auth.ID)}, nil
}

func (e *mockAntigravityLazyWarmExecutor) ExecuteStream(_ context.Context, _ *coreauth.Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	ch := make(chan cliproxyexecutor.StreamChunk, 1)
	ch <- cliproxyexecutor.StreamChunk{Payload: []byte("ok")}
	close(ch)
	return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
}

func (e *mockAntigravityLazyWarmExecutor) CountTokens(context.Context, *coreauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{Payload: []byte(`{"totalTokens":1}`)}, nil
}

func (e *mockAntigravityLazyWarmExecutor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

func TestAntigravityLazyCatalogExplicitSuffixedAutoFailover(t *testing.T) {
	// Repeat across multiple iterations so randomized map iteration reliably visits
	// the warm unrelated-model account before the cold account that can publish "auto(high)".
	for iter := 0; iter < 16; iter++ {
		resetAntigravityCapabilityCache()
		const targetConcrete = "lazy-suffixed-auto-target-8877"
		const unrelatedModel = "lazy-suffixed-auto-other-8877"

		var unrelatedProbes, coldTargetProbes atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			authHeader := r.Header.Get("Authorization")
			switch {
			case strings.Contains(authHeader, "other"):
				unrelatedProbes.Add(1)
				_, _ = fmt.Fprintf(w, `{"models":{%q:{"maxTokens":1}}}`, unrelatedModel)
			default:
				coldTargetProbes.Add(1)
				_, _ = fmt.Fprintf(w, `{"models":{%q:{"maxTokens":1}}}`, targetConcrete)
			}
		}))

		cfg := &config.Config{}
		cfg.Antigravity.RefreshMode = "lazy"
		cfg.OAuthModelAlias = map[string][]config.OAuthModelAlias{
			"antigravity": {{Name: targetConcrete, Alias: "auto(high)"}},
		}
		mgr := coreauth.NewManager(nil, nil, nil)
		mgr.SetConfig(cfg)
		mgr.RegisterExecutor(&mockAntigravityLazyWarmExecutor{})
		s := &Service{cfg: cfg, coreManager: mgr}
		mgr.SetLazyAntigravityCatalogResolver(s.ensureLazyAntigravityCatalog)

		future := time.Now().Add(10 * time.Minute)
		// Account 1: published exact "auto(high)" alias, currently cooled on "auto(high)".
		cooledAcc := antigravityTestAuth(fmt.Sprintf("%s-%02d-cooled", t.Name(), iter), server.URL)
		cooledAcc.Metadata["access_token"] = "tok-cooled"
		cooledAcc.Metadata["expired"] = future.Format(time.RFC3339)
		cooledAcc.Metadata["refresh_token"] = fmt.Sprintf("rt-cooled-%02d", iter)
		cooledAcc.ModelStates = map[string]*coreauth.ModelState{
			"auto(high)": {
				Status:         coreauth.StatusActive,
				Unavailable:    true,
				NextRetryAfter: future,
				Quota:          coreauth.QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: future},
			},
		}
		regCooled, errRegCooled := mgr.Register(t.Context(), cooledAcc)
		if errRegCooled != nil {
			server.Close()
			t.Fatal(errRegCooled)
		}
		GlobalModelRegistry().RegisterClient(regCooled.ID, "antigravity", []*registry.ModelInfo{{ID: "auto(high)"}})

		// Account 2: already warm and healthy, but only supports an unrelated concrete model.
		otherAcc := antigravityTestAuth(fmt.Sprintf("%s-%02d-other", t.Name(), iter), server.URL)
		otherAcc.Metadata["access_token"] = "tok-other"
		otherAcc.Metadata["expired"] = future.Format(time.RFC3339)
		otherAcc.Metadata["refresh_token"] = fmt.Sprintf("rt-other-%02d", iter)
		regOther, errRegOther := mgr.Register(t.Context(), otherAcc)
		if errRegOther != nil {
			GlobalModelRegistry().UnregisterClient(regCooled.ID)
			server.Close()
			t.Fatal(errRegOther)
		}
		s.probeAndRegisterAntigravityModels(t.Context(), regOther, "antigravity", regOther.RegistrationEpoch, GlobalModelRegistry().ClientRegistrationEpoch(regOther.ID))
		if !GlobalModelRegistry().ClientSupportsModel(regOther.ID, unrelatedModel) || GlobalModelRegistry().ClientSupportsModel(regOther.ID, "auto(high)") {
			GlobalModelRegistry().UnregisterClient(regCooled.ID)
			GlobalModelRegistry().UnregisterClient(regOther.ID)
			server.Close()
			t.Fatalf("iter %d: precondition failed for warm unrelated account", iter)
		}

		// Account 3: cold/unprobed healthy account that will publish "auto(high)" when probed.
		coldAcc := antigravityTestAuth(fmt.Sprintf("%s-%02d-cold", t.Name(), iter), server.URL)
		coldAcc.Metadata["access_token"] = "tok-cold"
		coldAcc.Metadata["expired"] = future.Format(time.RFC3339)
		coldAcc.Metadata["refresh_token"] = fmt.Sprintf("rt-cold-%02d", iter)
		regCold, errRegCold := mgr.Register(t.Context(), coldAcc)
		if errRegCold != nil {
			GlobalModelRegistry().UnregisterClient(regCooled.ID)
			GlobalModelRegistry().UnregisterClient(regOther.ID)
			server.Close()
			t.Fatal(errRegCold)
		}

		mgr.EnsureLazyAntigravityCatalog(t.Context(), "auto(high)")
		s.WaitAntigravityProbes()

		coldSupports := GlobalModelRegistry().ClientSupportsModel(regCold.ID, "auto(high)")
		GlobalModelRegistry().UnregisterClient(regCooled.ID)
		GlobalModelRegistry().UnregisterClient(regOther.ID)
		GlobalModelRegistry().UnregisterClient(regCold.ID)
		server.Close()
		resetAntigravityCapabilityCache()

		if !coldSupports || coldTargetProbes.Load() != 1 {
			t.Fatalf("iter %d: explicit suffixed auto(high) failed to discover cold account: coldSupports=%v coldTargetProbes=%d unrelatedProbes=%d", iter, coldSupports, coldTargetProbes.Load(), unrelatedProbes.Load())
		}
	}
}

func TestAntigravityLazyCatalogExpiredTokenWarmPoolPrefersWarmAccount(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)
	const model = "lazy-warm-expired-pool-model-8877"

	var probes atomic.Int32
	var refreshMu sync.Mutex
	var refreshedIDs []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		probes.Add(1)
		_, _ = fmt.Fprintf(w, `{"models":{%q:{"maxTokens":1}}}`, model)
	}))
	defer server.Close()

	cfg := &config.Config{}
	cfg.Antigravity.RefreshMode = "lazy"
	mgr := coreauth.NewManager(nil, nil, nil)
	mgr.SetConfig(cfg)
	mgr.RegisterExecutor(&mockAntigravityLazyWarmExecutor{
		onRefresh: func(a *coreauth.Auth) {
			refreshMu.Lock()
			refreshedIDs = append(refreshedIDs, a.ID)
			refreshMu.Unlock()
		},
	})
	s := &Service{cfg: cfg, coreManager: mgr}
	mgr.SetLazyAntigravityCatalogResolver(s.ensureLazyAntigravityCatalog)

	var accIDs []string
	for i := 0; i < 16; i++ {
		acc := antigravityTestAuth(fmt.Sprintf("%s-acc-%02d", t.Name(), i), server.URL)
		acc.Metadata["expired"] = time.Now().Add(-time.Hour).Format(time.RFC3339)
		acc.Metadata["refresh_token"] = fmt.Sprintf("rt-warm-exp-%02d", i)
		regAcc, errReg := mgr.Register(t.Context(), acc)
		if errReg != nil {
			t.Fatal(errReg)
		}
		accIDs = append(accIDs, regAcc.ID)
		t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(regAcc.ID) })
	}

	// Warm exactly one account on initial demand.
	mgr.EnsureLazyAntigravityCatalog(t.Context(), model)
	s.WaitAntigravityProbes()
	if probes.Load() != 1 {
		t.Fatalf("cold probes = %d, want 1", probes.Load())
	}
	var warmID string
	for _, id := range accIDs {
		if GlobalModelRegistry().ClientSupportsModel(id, model) {
			warmID = id
			break
		}
	}
	if warmID == "" {
		t.Fatal("expected one account to be warmed")
	}
	epochAfterCold := GlobalModelRegistry().ClientRegistrationEpoch(warmID)

	// Give half of the remaining cold accounts valid tokens and leave the other half expired,
	// then expire only the warm account's access token across repeated cycles to exercise
	// randomized map iteration order.
	for i, id := range accIDs {
		if id == warmID || i%2 != 0 {
			continue
		}
		snap, ok := mgr.GetByID(id)
		if !ok || snap == nil {
			t.Fatalf("missing auth %s", id)
		}
		snap.Metadata["expired"] = time.Now().Add(time.Hour).Format(time.RFC3339)
		if _, errUpd := mgr.Update(t.Context(), snap); errUpd != nil {
			t.Fatal(errUpd)
		}
	}

	for cycle := 0; cycle < 8; cycle++ {
		warmSnap, ok := mgr.GetByID(warmID)
		if !ok || warmSnap == nil {
			t.Fatalf("cycle %d: missing warm auth %s", cycle, warmID)
		}
		warmSnap.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
		if _, errUpd := mgr.Update(t.Context(), warmSnap); errUpd != nil {
			t.Fatal(errUpd)
		}

		mgr.EnsureLazyAntigravityCatalog(t.Context(), model)
		s.WaitAntigravityProbes()

		if probes.Load() != 1 {
			t.Fatalf("cycle %d: probes = %d, want 1 (cold account was probed instead of refreshing warm account)", cycle, probes.Load())
		}
		if gotEpoch := GlobalModelRegistry().ClientRegistrationEpoch(warmID); gotEpoch != epochAfterCold {
			t.Fatalf("cycle %d: warm account epoch advanced from %d to %d", cycle, epochAfterCold, gotEpoch)
		}
	}

	refreshMu.Lock()
	gotRefreshed := append([]string(nil), refreshedIDs...)
	refreshMu.Unlock()
	if len(gotRefreshed) != 9 {
		t.Fatalf("refreshed count = %d (%v), want 9 (1 cold + 8 warm refreshes)", len(gotRefreshed), gotRefreshed)
	}
	for _, id := range gotRefreshed {
		if id != warmID {
			t.Fatalf("unexpected refresh of cold account %q; expected only warm account %q", id, warmID)
		}
	}
}

type flakyLazyCatalogStore struct {
	mu           sync.Mutex
	failHintSave atomic.Bool
	saved        map[string]*coreauth.Auth
}

func (s *flakyLazyCatalogStore) List(context.Context) ([]*coreauth.Auth, error) {
	return nil, nil
}

func (s *flakyLazyCatalogStore) Save(_ context.Context, auth *coreauth.Auth) (string, error) {
	if auth == nil {
		return "", nil
	}
	if s.failHintSave.Load() && auth.Metadata != nil && auth.Metadata[antigravityPersistedHintsMetaKey] != nil {
		return "", errors.New("transient hint persistence failure")
	}
	s.mu.Lock()
	if s.saved == nil {
		s.saved = make(map[string]*coreauth.Auth)
	}
	s.saved[auth.ID] = auth.Clone()
	s.mu.Unlock()
	return auth.ID, nil
}

func (s *flakyLazyCatalogStore) Delete(_ context.Context, id string) error {
	s.mu.Lock()
	delete(s.saved, id)
	s.mu.Unlock()
	return nil
}

func TestAntigravityLazyCatalogWarmHitRetriesFailedPersistenceWithoutModelReplacement(t *testing.T) {
	t.Run("retries_failed_hint_persistence_after_store_recovers", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		t.Cleanup(resetAntigravityCapabilityCache)
		const model = "lazy-retry-hint-persist-8877"

		var probes atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			probes.Add(1)
			_, _ = fmt.Fprintf(w, `{"models":{%q:{"maxTokens":1,"model":"MODEL_PLACEHOLDER_M8877"}}}`, model)
		}))
		defer server.Close()

		store := &flakyLazyCatalogStore{}
		store.failHintSave.Store(true)

		cfg := &config.Config{}
		cfg.Antigravity.RefreshMode = "lazy"
		mgr := coreauth.NewManager(store, nil, nil)
		mgr.SetConfig(cfg)
		mgr.RegisterExecutor(&mockAntigravityLazyWarmExecutor{})
		s := &Service{cfg: cfg, coreManager: mgr}
		mgr.SetLazyAntigravityCatalogResolver(s.ensureLazyAntigravityCatalog)

		acc := antigravityTestAuth(t.Name()+"-hint", server.URL)
		acc.Metadata["expired"] = time.Now().Add(time.Hour).Format(time.RFC3339)
		acc.Metadata["refresh_token"] = "rt-hint"
		regAcc, errReg := mgr.Register(t.Context(), acc)
		if errReg != nil {
			t.Fatal(errReg)
		}
		t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(regAcc.ID) })

		// Cold discovery publishes to ModelRegistry while hint persistence fails.
		mgr.EnsureLazyAntigravityCatalog(t.Context(), model)
		s.WaitAntigravityProbes()
		if probes.Load() != 1 || !GlobalModelRegistry().ClientSupportsModel(regAcc.ID, model) {
			t.Fatalf("cold discovery failed: probes=%d supports=%v", probes.Load(), GlobalModelRegistry().ClientSupportsModel(regAcc.ID, model))
		}
		epochAfterCold := GlobalModelRegistry().ClientRegistrationEpoch(regAcc.ID)
		key := s.antigravityCapabilityKey(regAcc)
		antigravityCapabilityMu.RLock()
		beforeEntry := antigravityCapabilityCache[key]
		antigravityCapabilityMu.RUnlock()
		if beforeEntry.persistedRevision != 0 {
			t.Fatalf("precondition: expected persistedRevision=0 after failed save, got %d", beforeEntry.persistedRevision)
		}

		// Store recovers; next warm request must retry hint persistence without advancing registration epoch.
		store.failHintSave.Store(false)
		mgr.EnsureLazyAntigravityCatalog(t.Context(), model)
		s.WaitAntigravityProbes()

		antigravityCapabilityMu.RLock()
		afterEntry := antigravityCapabilityCache[key]
		antigravityCapabilityMu.RUnlock()
		if afterEntry.persistedRevision != afterEntry.hints.revision || afterEntry.hints.revision == 0 {
			t.Fatalf("hint persistence was not retried on warm hit: persistedRevision=%d hintsRevision=%d", afterEntry.persistedRevision, afterEntry.hints.revision)
		}
		store.mu.Lock()
		savedAuth := store.saved[regAcc.ID]
		store.mu.Unlock()
		if savedAuth == nil || savedAuth.Metadata[antigravityPersistedHintsMetaKey] == nil {
			t.Fatal("expected persisted capability hints in store after warm retry")
		}
		if gotEpoch := GlobalModelRegistry().ClientRegistrationEpoch(regAcc.ID); gotEpoch != epochAfterCold {
			t.Fatalf("warm persistence retry replaced registry models: epoch advanced from %d to %d", epochAfterCold, gotEpoch)
		}
		if probes.Load() != 1 {
			t.Fatalf("probes = %d, want 1", probes.Load())
		}
	})

	t.Run("retries_failed_kv_enum_snapshot_publish_without_model_replacement", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		t.Cleanup(resetAntigravityCapabilityCache)
		if errConfigure := kvstore.ConfigureLocal(true, filepath.Join(t.TempDir(), "state.db")); errConfigure != nil {
			t.Fatal(errConfigure)
		}
		t.Cleanup(func() {
			if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
				t.Error(errShutdown)
			}
		})

		const model = "lazy-retry-enum-kv-8877"
		const upstreamEnum = "MODEL_PLACEHOLDER_M8877_ENUM"

		var probes atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			probes.Add(1)
			_, _ = fmt.Fprintf(w, `{"models":{%q:{"maxTokens":1,"model":%q}}}`, model, upstreamEnum)
		}))
		defer server.Close()

		cfg := &config.Config{}
		cfg.Antigravity.RefreshMode = "lazy"
		mgr := coreauth.NewManager(nil, nil, nil)
		mgr.SetConfig(cfg)
		mgr.RegisterExecutor(&mockAntigravityLazyWarmExecutor{})
		s := &Service{cfg: cfg, coreManager: mgr}
		mgr.SetLazyAntigravityCatalogResolver(s.ensureLazyAntigravityCatalog)

		acc := antigravityTestAuth(t.Name()+"-enum", server.URL)
		acc.Metadata["expired"] = time.Now().Add(time.Hour).Format(time.RFC3339)
		acc.Metadata["refresh_token"] = "rt-enum"
		regAcc, errReg := mgr.Register(t.Context(), acc)
		if errReg != nil {
			t.Fatal(errReg)
		}
		t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(regAcc.ID) })

		// Simulate registry publication succeeding while subsequent KV enum publish failed.
		s.probeAndRegisterAntigravityModels(t.Context(), regAcc, "antigravity", regAcc.RegistrationEpoch, GlobalModelRegistry().ClientRegistrationEpoch(regAcc.ID))
		if probes.Load() != 1 || !GlobalModelRegistry().ClientSupportsModel(regAcc.ID, model) {
			t.Fatalf("precondition failed: probes=%d supports=%v", probes.Load(), GlobalModelRegistry().ClientSupportsModel(regAcc.ID, model))
		}
		if gotEnum, found := coreauth.LookupAntigravityModelEnum(t.Context(), regAcc, model); found || gotEnum != "" {
			t.Fatalf("precondition: expected KV enum snapshot to be missing before retry, got (%q, %v)", gotEnum, found)
		}
		epochAfterCold := GlobalModelRegistry().ClientRegistrationEpoch(regAcc.ID)

		// Next warm request must publish the missing KV enum snapshot without advancing registration epoch.
		mgr.EnsureLazyAntigravityCatalog(t.Context(), model)
		s.WaitAntigravityProbes()

		if gotEnum, found := coreauth.LookupAntigravityModelEnum(t.Context(), regAcc, model); !found || gotEnum != upstreamEnum {
			t.Fatalf("KV enum snapshot was not retried on warm hit: got (%q, %v), want (%q, true)", gotEnum, found, upstreamEnum)
		}
		if gotEpoch := GlobalModelRegistry().ClientRegistrationEpoch(regAcc.ID); gotEpoch != epochAfterCold {
			t.Fatalf("warm enum retry replaced registry models: epoch advanced from %d to %d", epochAfterCold, gotEpoch)
		}
		if probes.Load() != 1 {
			t.Fatalf("probes = %d, want 1", probes.Load())
		}
	})
}

func TestAntigravityLazyCatalogHydratesPersistedCatalogOnStartup(t *testing.T) {
	newPersistedAuth := func(t *testing.T, s *Service, id, endpoint string, tokenExpiry, hintsExpiry time.Time, refreshToken string) *coreauth.Auth {
		t.Helper()
		acc := antigravityTestAuth(id, endpoint)
		acc.Metadata["expired"] = tokenExpiry.UTC().Format(time.RFC3339)
		if refreshToken != "" {
			acc.Metadata["refresh_token"] = refreshToken
		} else {
			delete(acc.Metadata, "refresh_token")
		}
		proxyURL := antigravityModelFetchProxyURLWithConfig(acc, s.cfg)
		userAgent := resolveAntigravityModelUserAgent(acc, s.cfg)
		aicodeMode := resolveAntigravityAICodeModeWithConfig(s.cfg)
		routeFP := antigravityCapabilityRouteFingerprintWithAICode(acc, proxyURL, userAgent, aicodeMode)
		grantFP := coreauth.AntigravityAuthGrantFingerprint(acc)
		projectID, _ := acc.Metadata["project_id"].(string)
		effectiveEP := effectiveAntigravityV1InternalEndpoint(acc)
		persisted := buildPersistedAntigravityCapabilityHintsValue(projectID, effectiveEP, antigravityModelCapabilityHints{
			ModelIDs: map[string]struct{}{
				"gemini-4-neon-medium":   {},
				"claude-opus-5-5-medium": {},
			},
			unavailableModelIDs: map[string]struct{}{
				"gemini-4-neon-deprecated-disabled": {},
			},
			deprecatedModelReroutes: map[string]string{
				"gemini-4-neon-deprecated-disabled": "gemini-4-neon-medium",
				"gemini-4-neon-deprecated-active":   "gemini-4-neon-medium",
			},
			catalogModels: map[string]sdkauth.AntigravityCatalogModel{
				"gemini-4-neon-medium": {
					DisplayName:      "Gemini 4 Neon (Medium)",
					InputTokenLimit:  1048576,
					OutputTokenLimit: 65536,
				},
				"claude-opus-5-5-medium": {
					DisplayName:      "Claude Opus 5.5 (Medium)",
					InputTokenLimit:  200000,
					OutputTokenLimit: 64000,
				},
			},
			updatedAt:        hintsExpiry.Add(-time.Hour),
			expiresAt:        hintsExpiry,
			routeFingerprint: routeFP,
			grantFingerprint: grantFP,
		})
		acc.Metadata[antigravityPersistedHintsMetaKey] = persisted
		return acc
	}

	t.Run("valid_token_hydrates_dynamic_models_and_aliases_with_zero_probes", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		t.Cleanup(resetAntigravityCapabilityCache)

		var probes atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			probes.Add(1)
			http.Error(w, "unexpected network probe", http.StatusInternalServerError)
		}))
		defer server.Close()

		cfg := &config.Config{}
		cfg.Antigravity.RefreshMode = "lazy"
		cfg.OAuthModelAlias = map[string][]config.OAuthModelAlias{
			"antigravity": {
				{Name: "gemini-4-neon-medium", Alias: "gemini-4-neon", Fork: true},
			},
		}
		mgr := coreauth.NewManager(nil, nil, nil)
		mgr.SetConfig(cfg)
		s := &Service{cfg: cfg, coreManager: mgr}

		now := time.Now()
		acc := newPersistedAuth(t, s, t.Name(), server.URL, now.Add(time.Hour), now.Add(2*time.Hour), "rt-valid")
		regAcc, errReg := mgr.Register(t.Context(), acc)
		if errReg != nil {
			t.Fatal(errReg)
		}
		t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(regAcc.ID) })

		s.registerModelsForAuth(t.Context(), regAcc)
		s.WaitAntigravityProbes()

		for _, modelID := range []string{"gemini-4-neon-medium", "gemini-4-neon", "claude-opus-5-5-medium", "gemini-4-neon-deprecated-active"} {
			if !GlobalModelRegistry().ClientSupportsModel(regAcc.ID, modelID) {
				t.Fatalf("expected startup hydration to register %q without probes", modelID)
			}
		}
		if GlobalModelRegistry().ClientSupportsModel(regAcc.ID, "gemini-4-neon-deprecated-disabled") {
			t.Fatal("unavailable deprecated model leaked into registry after persisted catalog hydration")
		}
		if probes.Load() != 0 {
			t.Fatalf("probes = %d, want 0", probes.Load())
		}
	})

	t.Run("expired_token_refreshable_hydrates_on_startup_with_zero_probes", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		t.Cleanup(resetAntigravityCapabilityCache)

		var probes atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			probes.Add(1)
			http.Error(w, "unexpected network probe", http.StatusInternalServerError)
		}))
		defer server.Close()

		cfg := &config.Config{}
		cfg.Antigravity.RefreshMode = "lazy"
		mgr := coreauth.NewManager(nil, nil, nil)
		mgr.SetConfig(cfg)
		s := &Service{cfg: cfg, coreManager: mgr}

		now := time.Now()
		acc := newPersistedAuth(t, s, t.Name(), server.URL, now.Add(-30*time.Minute), now.Add(2*time.Hour), "rt-expired-access")
		regAcc, errReg := mgr.Register(t.Context(), acc)
		if errReg != nil {
			t.Fatal(errReg)
		}
		t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(regAcc.ID) })

		s.registerModelsForAuth(t.Context(), regAcc)
		s.WaitAntigravityProbes()

		for _, modelID := range []string{"gemini-4-neon-medium", "claude-opus-5-5-medium"} {
			if !GlobalModelRegistry().ClientSupportsModel(regAcc.ID, modelID) {
				t.Fatalf("expected expired-token lazy startup hydration to register %q", modelID)
			}
		}
		if probes.Load() != 0 {
			t.Fatalf("probes = %d, want 0", probes.Load())
		}
	})

	t.Run("errored_or_expired_hints_register_nothing", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			mutate func(*coreauth.Auth, time.Time)
		}{
			{
				name: "missing_refresh_token_with_expired_access",
				mutate: func(a *coreauth.Auth, now time.Time) {
					a.Metadata["expired"] = now.Add(-30 * time.Minute).UTC().Format(time.RFC3339)
					delete(a.Metadata, "refresh_token")
				},
			},
			{
				name: "requires_sign_in",
				mutate: func(a *coreauth.Auth, now time.Time) {
					a.RequiresSignIn = true
				},
			},
			{
				name: "status_error_with_expired_access",
				mutate: func(a *coreauth.Auth, now time.Time) {
					a.Metadata["expired"] = now.Add(-30 * time.Minute).UTC().Format(time.RFC3339)
					a.Status = coreauth.StatusError
				},
			},
			{
				name: "expired_hints",
				mutate: func(a *coreauth.Auth, now time.Time) {
					if m, ok := a.Metadata[antigravityPersistedHintsMetaKey].(map[string]any); ok {
						m["expires_at"] = now.Add(-time.Minute).UTC().Format(time.RFC3339)
					}
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				resetAntigravityCapabilityCache()
				t.Cleanup(resetAntigravityCapabilityCache)

				cfg := &config.Config{}
				cfg.Antigravity.RefreshMode = "lazy"
				mgr := coreauth.NewManager(nil, nil, nil)
				mgr.SetConfig(cfg)
				s := &Service{cfg: cfg, coreManager: mgr}

				now := time.Now()
				acc := newPersistedAuth(t, s, t.Name(), "https://daily-cloudcode-pa.googleapis.com", now.Add(time.Hour), now.Add(2*time.Hour), "rt-neg")
				tc.mutate(acc, now)
				regAcc, errReg := mgr.Register(t.Context(), acc)
				if errReg != nil {
					t.Fatal(errReg)
				}
				t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(regAcc.ID) })

				s.registerModelsForAuth(t.Context(), regAcc)
				s.WaitAntigravityProbes()

				if GlobalModelRegistry().ClientSupportsModel(regAcc.ID, "gemini-4-neon-medium") {
					t.Fatalf("case %s unexpectedly registered gemini-4-neon-medium", tc.name)
				}
			})
		}
	})
}
