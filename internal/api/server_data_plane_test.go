package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	sdkaccess "github.com/router-for-me/CLIProxyAPI/v8/sdk/access"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

type dataPlaneTestHost struct {
	match      func(method, path string) bool
	serve      func(w http.ResponseWriter, r *http.Request) bool
	hasCalls   int
	serveCalls int
}

func (h *dataPlaneTestHost) HasDataPlaneRoute(method, path string) bool {
	h.hasCalls++
	if h.match == nil {
		return false
	}
	return h.match(method, path)
}

func (h *dataPlaneTestHost) ServeDataPlaneHTTP(w http.ResponseWriter, r *http.Request) bool {
	h.serveCalls++
	if h.serve == nil {
		return false
	}
	return h.serve(w, r)
}

type dataPlaneTestAccessProvider struct {
	principal string
	provider  string
}

func (p *dataPlaneTestAccessProvider) Identifier() string {
	return "data-plane-test-provider"
}

func (p *dataPlaneTestAccessProvider) Authenticate(_ context.Context, r *http.Request) (*sdkaccess.Result, *sdkaccess.AuthError) {
	if r == nil || r.Header.Get("Authorization") != "Bearer test-key" {
		return nil, sdkaccess.NewNoCredentialsError()
	}
	return &sdkaccess.Result{Principal: p.principal, Provider: p.provider}, nil
}

func newDataPlaneNoRouteTestContext(t *testing.T, method, target string) (*gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(method, target, nil)
	return ctx, recorder
}

func serveDataPlaneNoRouteForTest(t *testing.T, host dataPlaneRouteHost, auth gin.HandlerFunc, method, target string, header http.Header) (*httptest.ResponseRecorder, bool) {
	t.Helper()
	ctx, recorder := newDataPlaneNoRouteTestContext(t, method, target)
	if header != nil {
		ctx.Request.Header = header
	}
	return recorder, serveDataPlaneNoRoute(ctx, host, auth, false)
}

func newDataPlaneTestAuthManager() *sdkaccess.Manager {
	manager := sdkaccess.NewManager()
	manager.SetProviders([]sdkaccess.Provider{&dataPlaneTestAccessProvider{principal: "plugin-user", provider: "config-inline"}})
	return manager
}

func newDataPlaneTestMatchedHost(serve func(w http.ResponseWriter, r *http.Request) bool) *dataPlaneTestHost {
	return &dataPlaneTestHost{
		match: func(method, path string) bool {
			return method == http.MethodPost && path == "/v1/kimi/tools"
		},
		serve: serve,
	}
}

func TestServeDataPlaneNoRoute(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("no matching route returns false without authenticating", func(t *testing.T) {
		authCalls := 0
		host := &dataPlaneTestHost{match: func(string, string) bool { return false }}
		recorder, served := serveDataPlaneNoRouteForTest(t, host, func(c *gin.Context) {
			authCalls++
			c.AbortWithStatus(http.StatusUnauthorized)
		}, http.MethodPost, "/v1/kimi/tools", nil)

		if served {
			t.Fatal("serveDataPlaneNoRoute() = true, want false for an unmatched route")
		}
		if authCalls != 0 {
			t.Fatalf("auth calls = %d, want 0 for an unmatched route", authCalls)
		}
		if host.serveCalls != 0 {
			t.Fatalf("plugin serve calls = %d, want 0 for an unmatched route", host.serveCalls)
		}
		if recorder.Code != http.StatusOK {
			t.Fatalf("response status = %d, want an unwritten response", recorder.Code)
		}
	})

	t.Run("management and resource paths fall through to existing handling", func(t *testing.T) {
		targets := []string{"/v0/management/config", "/v0/resource/plugins/example"}
		for _, target := range targets {
			authCalls := 0
			host := &dataPlaneTestHost{match: func(string, string) bool { return false }}
			recorder, served := serveDataPlaneNoRouteForTest(t, host, func(c *gin.Context) {
				authCalls++
				c.AbortWithStatus(http.StatusUnauthorized)
			}, http.MethodGet, target, nil)

			if served {
				t.Fatalf("serveDataPlaneNoRoute() = true for %s, want false to retain existing fallback", target)
			}
			if host.hasCalls != 1 {
				t.Fatalf("HasDataPlaneRoute calls = %d for %s, want 1", host.hasCalls, target)
			}
			if authCalls != 0 {
				t.Fatalf("auth calls = %d for %s, want 0", authCalls, target)
			}
			if host.serveCalls != 0 {
				t.Fatalf("plugin serve calls = %d for %s, want 0", host.serveCalls, target)
			}
			if recorder.Code != http.StatusOK {
				t.Fatalf("response status = %d for %s, want an unwritten response", recorder.Code, target)
			}
		}
	})

	t.Run("authentication rejection returns 401 without invoking the plugin", func(t *testing.T) {
		host := newDataPlaneTestMatchedHost(func(w http.ResponseWriter, _ *http.Request) bool {
			w.WriteHeader(http.StatusOK)
			return true
		})
		recorder, served := serveDataPlaneNoRouteForTest(t, host, AuthMiddleware(newDataPlaneTestAuthManager()), http.MethodPost, "/v1/kimi/tools", nil)

		if !served {
			t.Fatal("serveDataPlaneNoRoute() = false, want true for a matched route")
		}
		if recorder.Code != http.StatusUnauthorized {
			t.Fatalf("response status = %d, want %d", recorder.Code, http.StatusUnauthorized)
		}
		if host.serveCalls != 0 {
			t.Fatalf("plugin serve calls = %d, want 0 after authentication rejection", host.serveCalls)
		}
	})

	t.Run("authorized request returns the raw plugin response", func(t *testing.T) {
		host := newDataPlaneTestMatchedHost(func(w http.ResponseWriter, _ *http.Request) bool {
			w.Header().Set("Content-Type", "application/octet-stream")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte("plugin-raw-body"))
			return true
		})
		header := http.Header{"Authorization": []string{"Bearer test-key"}}
		recorder, served := serveDataPlaneNoRouteForTest(t, host, AuthMiddleware(newDataPlaneTestAuthManager()), http.MethodPost, "/v1/kimi/tools", header)

		if !served {
			t.Fatal("serveDataPlaneNoRoute() = false, want true for a matched route")
		}
		if recorder.Code != http.StatusCreated {
			t.Fatalf("response status = %d, want %d", recorder.Code, http.StatusCreated)
		}
		if body := recorder.Body.String(); body != "plugin-raw-body" {
			t.Fatalf("response body = %q, want %q", body, "plugin-raw-body")
		}
		if host.serveCalls != 1 {
			t.Fatalf("plugin serve calls = %d, want 1", host.serveCalls)
		}
	})

	t.Run("route disappearing after authentication returns 404", func(t *testing.T) {
		host := newDataPlaneTestMatchedHost(func(http.ResponseWriter, *http.Request) bool { return false })
		header := http.Header{"Authorization": []string{"Bearer test-key"}}
		recorder, served := serveDataPlaneNoRouteForTest(t, host, AuthMiddleware(newDataPlaneTestAuthManager()), http.MethodPost, "/v1/kimi/tools", header)

		if !served {
			t.Fatal("serveDataPlaneNoRoute() = false, want true for a matched route")
		}
		if recorder.Code != http.StatusNotFound {
			t.Fatalf("response status = %d, want %d when the route vanished after authentication", recorder.Code, http.StatusNotFound)
		}
		if host.serveCalls != 1 {
			t.Fatalf("plugin serve calls = %d, want 1", host.serveCalls)
		}
	})
}

func TestServeDataPlaneNoRoutePreservesAuthenticatedContext(t *testing.T) {
	gin.SetMode(gin.TestMode)

	requestLoggerCapture := logging.NewDeferredAPICapture()
	t.Cleanup(requestLoggerCapture.Close)

	var (
		pluginCtx   context.Context
		pluginBody  []byte
		pluginCalls atomic.Int32
	)
	host := newDataPlaneTestMatchedHost(func(w http.ResponseWriter, r *http.Request) bool {
		pluginCalls.Add(1)
		pluginCtx = r.Context()
		pluginBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("plugin-ok"))
		return true
	})

	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		// Mirrors the request logging middleware: its capture lives on the
		// request context before authentication runs and must survive it.
		c.Request = c.Request.WithContext(logging.WithDeferredAPICapture(c.Request.Context(), requestLoggerCapture))
		c.Next()
	})
	engine.NoRoute(func(c *gin.Context) {
		if serveDataPlaneNoRoute(c, host, AuthMiddleware(newDataPlaneTestAuthManager()), false) {
			c.Abort()
			return
		}
		c.AbortWithStatus(http.StatusNotFound)
	})

	request := httptest.NewRequest(http.MethodPost, "/v1/kimi/tools", strings.NewReader(`{"prompt":"hello"}`))
	request.Header.Set("Authorization", "Bearer test-key")
	recorder := httptest.NewRecorder()
	engine.ServeHTTP(recorder, request)

	if recorder.Code != http.StatusOK {
		t.Fatalf("response status = %d, want %d", recorder.Code, http.StatusOK)
	}
	if body := recorder.Body.String(); body != "plugin-ok" {
		t.Fatalf("response body = %q, want %q", body, "plugin-ok")
	}
	if pluginCalls.Load() != 1 {
		t.Fatalf("plugin calls = %d, want 1", pluginCalls.Load())
	}
	if pluginCtx == nil {
		t.Fatal("plugin did not receive a request context")
	}
	if !strings.Contains(string(pluginBody), `"hello"`) {
		t.Fatalf("plugin request body = %q, want the original payload", pluginBody)
	}
	if got := coreusage.APIKeyFromContext(pluginCtx); got != "plugin-user" {
		t.Fatalf("plugin API key context = %q, want %q", got, "plugin-user")
	}
	if got := coreusage.AccessProviderFromContext(pluginCtx); got != "config-inline" {
		t.Fatalf("plugin access provider context = %q, want %q", got, "config-inline")
	}
	if got := logging.DeferredAPICaptureFromContext(pluginCtx); got != requestLoggerCapture {
		t.Fatal("request logger capture was lost before plugin dispatch")
	}

	// host.http.do derives its operation context from the plugin callback
	// context, so the authenticated identity and request logger must still be
	// visible there.
	httpDoCtx, cancel := context.WithCancel(pluginCtx)
	defer cancel()
	if got := coreusage.APIKeyFromContext(httpDoCtx); got != "plugin-user" {
		t.Fatalf("host.http.do API key context = %q, want %q", got, "plugin-user")
	}
	if got := coreusage.AccessProviderFromContext(httpDoCtx); got != "config-inline" {
		t.Fatalf("host.http.do access provider context = %q, want %q", got, "config-inline")
	}
	if got := logging.DeferredAPICaptureFromContext(httpDoCtx); got != requestLoggerCapture {
		t.Fatal("host.http.do lost the request logger capture")
	}
}

func TestNativeRoutePatterns(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("converts native routes without invoking handlers", func(t *testing.T) {
		engine := gin.New()
		var calls atomic.Int32
		handler := func(c *gin.Context) {
			calls.Add(1)
			c.Status(http.StatusOK)
		}
		engine.GET("/v1/models", handler)
		engine.GET("/v1/models/*model", handler)
		engine.POST("/v1/chat/completions", handler)
		engine.POST("/v0/management/kimi/tools", handler)

		server := &Server{engine: engine}
		patterns := server.nativeRoutePatterns()

		if calls.Load() != 0 {
			t.Fatalf("handlers invoked %d times while collecting native patterns, want 0", calls.Load())
		}
		want := []pluginhost.RoutePattern{
			{Method: http.MethodGet, Path: "/v1/models"},
			{Method: http.MethodGet, Path: "/v1/models/*model"},
			{Method: http.MethodPost, Path: "/v1/chat/completions"},
			{Method: http.MethodPost, Path: "/v0/management/kimi/tools"},
		}
		got := make(map[pluginhost.RoutePattern]struct{}, len(patterns))
		for _, pattern := range patterns {
			got[pattern] = struct{}{}
		}
		for _, pattern := range want {
			if _, ok := got[pattern]; !ok {
				t.Fatalf("nativeRoutePatterns() missing %+v; got %+v", pattern, patterns)
			}
		}
		if len(patterns) != len(want) {
			t.Fatalf("nativeRoutePatterns() returned %d patterns, want %d: %+v", len(patterns), len(want), patterns)
		}
	})

	t.Run("nil server and engine return nil", func(t *testing.T) {
		var nilServer *Server
		if patterns := nilServer.nativeRoutePatterns(); patterns != nil {
			t.Fatalf("nil server nativeRoutePatterns() = %+v, want nil", patterns)
		}
		if patterns := (&Server{}).nativeRoutePatterns(); patterns != nil {
			t.Fatalf("engine-less nativeRoutePatterns() = %+v, want nil", patterns)
		}
	})
}

func TestPluginManagementNoRouteRetainsNonDataPlaneFallback(t *testing.T) {
	gin.SetMode(gin.TestMode)

	engine := gin.New()
	server := &Server{engine: engine}
	engine.NoRoute(server.pluginManagementNoRoute)

	tests := []struct {
		name   string
		method string
		target string
	}{
		{name: "management", method: http.MethodGet, target: "/v0/management/config"},
		{name: "plugin resource", method: http.MethodGet, target: "/v0/resource/plugins/example"},
		{name: "data plane without host", method: http.MethodPost, target: "/v1/kimi/tools"},
		{name: "unknown path", method: http.MethodGet, target: "/unknown"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			engine.ServeHTTP(recorder, httptest.NewRequest(test.method, test.target, nil))
			if recorder.Code != http.StatusNotFound {
				t.Fatalf("response status = %d, want %d", recorder.Code, http.StatusNotFound)
			}
		})
	}
}

func TestServeDataPlaneNoRouteEnforcesExampleKeySafeMode(t *testing.T) {
	gin.SetMode(gin.TestMode)

	authCalls := 0
	serveCalls := 0
	host := newDataPlaneTestMatchedHost(func(w http.ResponseWriter, r *http.Request) bool {
		serveCalls++
		return true
	})
	ctx, recorder := newDataPlaneNoRouteTestContext(t, http.MethodPost, "/v1/kimi/tools")

	if served := serveDataPlaneNoRoute(ctx, host, func(c *gin.Context) {
		authCalls++
		c.Next()
	}, true); !served {
		t.Fatal("serveDataPlaneNoRoute() = false, want true for a blocked route")
	}
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", recorder.Code)
	}
	if authCalls != 0 || serveCalls != 0 {
		t.Fatalf("auth calls = %d, serve calls = %d, want 0/0", authCalls, serveCalls)
	}
}

func TestServeDataPlaneNoRoutePassesGinContextToHandlers(t *testing.T) {
	gin.SetMode(gin.TestMode)

	sawGin := false
	host := newDataPlaneTestMatchedHost(func(w http.ResponseWriter, r *http.Request) bool {
		_, sawGin = r.Context().Value("gin").(*gin.Context)
		w.WriteHeader(http.StatusOK)
		return true
	})
	ctx, recorder := newDataPlaneNoRouteTestContext(t, http.MethodPost, "/v1/kimi/tools")
	if served := serveDataPlaneNoRoute(ctx, host, func(c *gin.Context) { c.Next() }, false); !served {
		t.Fatal("serveDataPlaneNoRoute() = false, want true")
	}
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}
	if !sawGin {
		t.Fatal("plugin handler did not receive the gin context; caller scope would be empty")
	}
}

// dataPlaneEndlessBody yields zero bytes for as long as it is read.
type dataPlaneEndlessBody struct{}

func (dataPlaneEndlessBody) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 0
	}
	return len(p), nil
}

func (dataPlaneEndlessBody) Close() error { return nil }

func TestServeDataPlaneNoRouteBoundsBodyBeforeAuthentication(t *testing.T) {
	gin.SetMode(gin.TestMode)

	var authRead int64
	var authErr error
	authCalls := 0
	host := newDataPlaneTestMatchedHost(func(w http.ResponseWriter, _ *http.Request) bool {
		w.WriteHeader(http.StatusOK)
		return true
	})
	ctx, recorder := newDataPlaneNoRouteTestContext(t, http.MethodPost, "/v1/kimi/tools")
	// Twice the data-plane cap. The global max-request-body-bytes limit is not
	// consulted on this path.
	ctx.Request.Body = io.NopCloser(io.LimitReader(dataPlaneEndlessBody{}, 2*pluginhost.DataPlaneMaxBodyBytes))
	ctx.Request.ContentLength = -1

	served := serveDataPlaneNoRoute(ctx, host, func(c *gin.Context) {
		authCalls++
		// A frontend-auth provider reads the request body while it authenticates.
		var read []byte
		read, authErr = io.ReadAll(c.Request.Body)
		authRead = int64(len(read))
		c.AbortWithStatus(http.StatusUnauthorized)
	}, false)
	if !served {
		t.Fatal("serveDataPlaneNoRoute() = false, want true for a matched route")
	}
	if authCalls != 1 {
		t.Fatalf("auth calls = %d, want 1", authCalls)
	}
	var tooLarge *http.MaxBytesError
	if !errors.As(authErr, &tooLarge) {
		t.Fatalf("authentication read %d bytes with error %v; want the data-plane cap to stop the read", authRead, authErr)
	}
	if authRead != pluginhost.DataPlaneMaxBodyBytes {
		t.Fatalf("authentication read %d bytes, want exactly the data-plane cap %d", authRead, pluginhost.DataPlaneMaxBodyBytes)
	}
	if host.serveCalls != 0 {
		t.Fatalf("plugin handler calls = %d, want 0: nothing may reach the plugin before authentication succeeds", host.serveCalls)
	}
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 from the rejecting auth handler", recorder.Code)
	}
}
