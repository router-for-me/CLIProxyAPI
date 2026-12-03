package cliproxy

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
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
