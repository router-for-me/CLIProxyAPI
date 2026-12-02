package cliproxy

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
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
