package cliproxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestServiceCatalogStartupAndConfigReload(t *testing.T) {
	fixture := func(name string) string {
		t.Helper()
		path, errAbs := filepath.Abs(filepath.Join("..", "..", "internal", "registry", "models", name))
		if errAbs != nil {
			t.Fatal(errAbs)
		}
		return path
	}
	writeCatalog := func(name string, data []byte) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), name)
		if errWrite := os.WriteFile(path, data, 0600); errWrite != nil {
			t.Fatal(errWrite)
		}
		return path
	}
	original := registry.GetDevinModelsJSON()
	originalPath := writeCatalog("original.json", original)
	first := []byte(`{"devin":[{"id":"devin/sdk-startup-regression","display_name":"SDK startup"}]}`)
	second := []byte(`{"devin":[{"id":"devin/sdk-reload-regression","display_name":"SDK reload"}]}`)
	cfg := &config.Config{Models: config.ModelCatalogs{
		Catalog:      fixture("models.json"),
		CodexCatalog: fixture("codex_client_models.json"),
		DevinCatalog: writeCatalog("first.json", first),
	}}
	s := &Service{cfg: cfg}
	ctx, cancel := context.WithCancel(context.Background())
	notifications := make(chan struct{}, 8)
	registry.SetModelRefreshCallback(func(providers []string) {
		for _, provider := range providers {
			if provider == "devin" {
				notifications <- struct{}{}
			}
		}
	})
	awaitCatalog := func(want []byte) {
		t.Helper()
		deadline := time.NewTimer(5 * time.Second)
		defer deadline.Stop()
		for {
			select {
			case <-notifications:
				if string(registry.GetDevinModelsJSON()) == string(want) {
					return
				}
			case <-deadline.C:
				t.Fatal("service did not publish configured Devin catalog")
			}
		}
	}
	defer func() {
		cancel()
		defer registry.SetModelRefreshCallback(nil)
		restoreCtx, restoreCancel := context.WithCancel(context.Background())
		defer restoreCancel()
		restoreCfg := *cfg
		restoreCfg.Home.Enabled = false
		restoreCfg.Models = config.ModelCatalogs{
			Catalog:      fixture("models.json"),
			CodexCatalog: fixture("codex_client_models.json"),
			DevinCatalog: originalPath,
		}
		restore := &Service{cfg: &restoreCfg}
		if string(registry.GetDevinModelsJSON()) != string(original) {
			restore.startModelCatalogUpdaters(restoreCtx)
			awaitCatalog(original)
		}
	}()

	// Exercise the startup hook used by Run without starting a listening server.
	s.startModelCatalogUpdaters(ctx)
	awaitCatalog(first)
	updated := *cfg
	updated.Models.DevinCatalog = writeCatalog("second.json", second)
	if commit := s.commitConfigUpdate(&updated); commit.cfg == nil {
		t.Fatal("config update rejected")
	}
	awaitCatalog(second)

	// The same source must restart under a new service lifetime after cancellation.
	cancel()
	if errWrite := os.WriteFile(updated.Models.DevinCatalog, first, 0600); errWrite != nil {
		t.Fatal(errWrite)
	}
	restartCtx, restartCancel := context.WithCancel(context.Background())
	defer restartCancel()
	s.startModelCatalogUpdaters(restartCtx)
	awaitCatalog(first)
}

func TestServiceCatalogUpdatersUseConfiguredProxyAndHotReload(t *testing.T) {
	fixture := func(name string) string {
		t.Helper()
		path, errAbs := filepath.Abs(filepath.Join("..", "..", "internal", "registry", "models", name))
		if errAbs != nil {
			t.Fatal(errAbs)
		}
		return path
	}
	writeCatalog := func(name string, data []byte) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), name)
		if errWrite := os.WriteFile(path, data, 0600); errWrite != nil {
			t.Fatal(errWrite)
		}
		return path
	}

	original := registry.GetDevinModelsJSON()
	originalPath := writeCatalog("original.json", original)

	manifestSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/yaml")
		_, _ = w.Write([]byte("version: 2.37.0\n"))
	}))
	defer manifestSrv.Close()
	xaiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"version":"1.0.46"}`))
	}))
	defer xaiSrv.Close()
	restoreManifestURL := misc.OverrideAntigravityHubManifestURLForTest(manifestSrv.URL)
	defer restoreManifestURL()
	restoreXAIURL := helps.OverrideXAINPMRegistryURLForTest(xaiSrv.URL)
	defer restoreXAIURL()

	var payload atomic.Value
	first := []byte(`{"devin":[{"id":"devin/proxy-startup-8776","display_name":"Proxy Startup 8776"}]}`)
	second := []byte(`{"devin":[{"id":"devin/proxy-direct-8776","display_name":"Proxy Direct 8776"}]}`)
	third := []byte(`{"devin":[{"id":"devin/proxy-reload-8776","display_name":"Proxy Reload 8776"}]}`)
	payload.Store(first)

	catalogSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(payload.Load().([]byte))
	}))
	defer catalogSrv.Close()

	var catalogProxied atomic.Bool
	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Host == catalogSrv.Listener.Addr().String() {
			catalogProxied.Store(true)
		}
		outbound, errReq := http.NewRequestWithContext(r.Context(), r.Method, r.URL.String(), nil)
		if errReq != nil {
			http.Error(w, errReq.Error(), http.StatusBadGateway)
			return
		}
		outbound.Header = r.Header.Clone()
		direct := &http.Client{Transport: &http.Transport{Proxy: nil}}
		resp, errDo := direct.Do(outbound)
		if errDo != nil {
			http.Error(w, errDo.Error(), http.StatusBadGateway)
			return
		}
		defer func() {
			if errClose := resp.Body.Close(); errClose != nil {
				t.Errorf("proxy upstream response body close error: %v", errClose)
			}
		}()
		for key, values := range resp.Header {
			for _, value := range values {
				w.Header().Add(key, value)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	defer proxyServer.Close()

	cfg := &config.Config{
		SDKConfig: config.SDKConfig{
			ProxyURL: proxyServer.URL,
		},
		Models: config.ModelCatalogs{
			Catalog:      fixture("models.json"),
			CodexCatalog: fixture("codex_client_models.json"),
			DevinCatalog: catalogSrv.URL,
		},
	}
	s := &Service{cfg: cfg}
	ctx, cancel := context.WithCancel(context.Background())

	notifications := make(chan struct{}, 8)
	registry.SetModelRefreshCallback(func(providers []string) {
		for _, provider := range providers {
			if provider == "devin" {
				notifications <- struct{}{}
			}
		}
	})
	awaitCatalog := func(want []byte) {
		t.Helper()
		deadline := time.NewTimer(5 * time.Second)
		defer deadline.Stop()
		for {
			select {
			case <-notifications:
				if string(registry.GetDevinModelsJSON()) == string(want) {
					return
				}
			case <-deadline.C:
				t.Fatalf("service did not publish expected Devin catalog %s (got %s)", string(want), string(registry.GetDevinModelsJSON()))
			}
		}
	}

	defer func() {
		cancel()
		defer registry.SetModelRefreshCallback(nil)
		restoreCtx, restoreCancel := context.WithCancel(context.Background())
		defer restoreCancel()
		restoreCfg := *cfg
		restoreCfg.ProxyURL = ""
		restoreCfg.Home.Enabled = false
		restoreCfg.Models = config.ModelCatalogs{
			Catalog:      fixture("models.json"),
			CodexCatalog: fixture("codex_client_models.json"),
			DevinCatalog: originalPath,
		}
		restore := &Service{cfg: &restoreCfg}
		if string(registry.GetDevinModelsJSON()) != string(original) {
			restore.startModelCatalogUpdaters(restoreCtx)
			awaitCatalog(original)
		}
	}()

	s.startModelCatalogUpdaters(ctx)
	awaitCatalog(first)
	if !catalogProxied.Load() {
		t.Fatal("expected startup catalog refresh to route through configured proxy-url")
	}

	// Hot-reload ProxyURL to "direct" without changing catalog source URLs.
	catalogProxied.Store(false)
	payload.Store(second)
	directCfg := *cfg
	directCfg.ProxyURL = "direct"
	if commit := s.commitConfigUpdate(&directCfg); commit.cfg == nil {
		t.Fatal("direct config update rejected")
	}
	awaitCatalog(second)
	if catalogProxied.Load() {
		t.Fatal("expected hot-reloaded direct proxy-url to bypass proxy server")
	}

	// Hot-reload ProxyURL back to proxyServer without changing catalog source URLs.
	catalogProxied.Store(false)
	payload.Store(third)
	proxyCfg := *cfg
	proxyCfg.ProxyURL = proxyServer.URL
	if commit := s.commitConfigUpdate(&proxyCfg); commit.cfg == nil {
		t.Fatal("proxy config update rejected")
	}
	awaitCatalog(third)
	if !catalogProxied.Load() {
		t.Fatal("expected hot-reloaded proxy-url to route catalog refresh through proxy server")
	}
}
