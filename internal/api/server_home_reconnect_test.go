package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/home"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executionregistry"
)

type plannedHomeDispatcher struct{ *home.Client }

func (plannedHomeDispatcher) RebalancePending() bool { return true }

func TestHomeHeartbeatGateSharesReconnectWaitWithSDK(t *testing.T) {
	previous := home.Current()
	t.Cleanup(func() { home.SetCurrent(previous) })
	client, _, _ := newReadyHomeCatalogClient(t, "{}")
	synctest.Test(t, func(t *testing.T) {
		cfg := &config.Config{Home: config.HomeConfig{Enabled: true}}
		manager := auth.NewManager(nil, nil, nil)
		manager.SetConfig(cfg)
		defer manager.StopAutoRefresh()
		registry := executionregistry.New()
		server := &Server{cfg: cfg, handlers: handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager)}
		router := gin.New()
		router.Use(server.homeHeartbeatMiddleware())
		const path = "/v1/chat/completions"
		router.POST(path, func(c *gin.Context) {
			ctx, cancel := server.handlers.GetContextWithCancel(nil, c, context.Background())
			defer cancel()
			if c.GetHeader("Test-Drop-Again") != "" {
				home.ClearCurrent()
				manager.ClearHomeDispatchBundle(manager.HomeDispatchBundle())
			}
			if !manager.WaitForHomeDispatch(ctx) {
				c.Status(http.StatusServiceUnavailable)
				return
			}
			c.Status(http.StatusOK)
		})
		router.GET("/v0/management", func(c *gin.Context) { c.Status(http.StatusOK) })
		router.GET("/healthz", func(c *gin.Context) { c.Status(http.StatusOK) })
		check := func(req *http.Request, wantStatus int, wantWait time.Duration) {
			t.Helper()
			rec := httptest.NewRecorder()
			start := time.Now()
			router.ServeHTTP(rec, req)
			if elapsed := time.Since(start); rec.Code != wantStatus || elapsed != wantWait {
				t.Fatalf("%s returned %d after %v, want %d after %v", req.URL.Path, rec.Code, elapsed, wantStatus, wantWait)
			}
		}
		publish := func() {
			home.SetCurrent(client)
			manager.PublishManagedHomeDispatch(t.Context(), client, registry, 1)
		}
		detach := func() {
			home.ClearCurrent()
			manager.ClearHomeDispatchBundle(manager.HomeDispatchBundle())
		}
		router.GET("/v1/responses", func(c *gin.Context) {
			// A later turn on an upgraded connection gets its own admission wait.
			<-time.After(time.Second)
			detach()
			time.AfterFunc(100*time.Millisecond, publish)
			if !manager.WaitForHomeDispatch(c.Request.Context()) {
				c.Status(http.StatusServiceUnavailable)
				return
			}
			c.Status(http.StatusOK)
		})
		detach()
		check(httptest.NewRequest(http.MethodPost, path, nil), http.StatusServiceUnavailable, 0)
		publish()
		check(httptest.NewRequest(http.MethodPost, path, nil), http.StatusOK, 0)
		detach()
		check(httptest.NewRequest(http.MethodGet, "/v0/management", nil), http.StatusOK, 0)
		check(httptest.NewRequest(http.MethodPost, path, nil), http.StatusServiceUnavailable, 300*time.Millisecond)
		time.AfterFunc(120*time.Millisecond, publish)
		check(httptest.NewRequest(http.MethodPost, path, nil), http.StatusOK, 120*time.Millisecond)
		for _, req := range []*http.Request{
			httptest.NewRequest(http.MethodPost, path, nil),
			httptest.NewRequest(http.MethodGet, "/healthz", nil),
		} {
			manager.PublishManagedHomeDispatch(t.Context(), plannedHomeDispatcher{client}, registry, 1)
			detach()
			check(httptest.NewRequest(req.Method, req.URL.Path, nil), http.StatusServiceUnavailable, 2*time.Second)
			time.AfterFunc(609*time.Millisecond, publish)
			check(req, http.StatusOK, 609*time.Millisecond)
		}
		detach()
		time.AfterFunc(200*time.Millisecond, publish)
		req := httptest.NewRequest(http.MethodPost, path, nil)
		req.Header.Set("Test-Drop-Again", "1")
		check(req, http.StatusServiceUnavailable, 300*time.Millisecond)
		time.AfterFunc(200*time.Millisecond, publish)
		upgrade := httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
		upgrade.Header.Set("Connection", "Upgrade")
		upgrade.Header.Set("Upgrade", "websocket")
		check(upgrade, http.StatusOK, 1300*time.Millisecond)
	})
}
