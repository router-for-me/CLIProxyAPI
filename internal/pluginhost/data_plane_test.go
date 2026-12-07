package pluginhost

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/MoeForge/moego/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type dataPlaneHandlerFunc func(context.Context, pluginapi.DataPlaneRequest) (pluginapi.DataPlaneResponse, error)

func (f dataPlaneHandlerFunc) HandleDataPlane(ctx context.Context, req pluginapi.DataPlaneRequest) (pluginapi.DataPlaneResponse, error) {
	return f(ctx, req)
}

func dataPlaneTestRoute(method, path string) pluginapi.DataPlaneRoute {
	return pluginapi.DataPlaneRoute{
		Method: method,
		Path:   path,
		Handler: dataPlaneHandlerFunc(func(context.Context, pluginapi.DataPlaneRequest) (pluginapi.DataPlaneResponse, error) {
			return pluginapi.DataPlaneResponse{StatusCode: http.StatusOK}, nil
		}),
	}
}

type dataPlaneRegistrarDouble struct {
	routes  []pluginapi.DataPlaneRoute
	err     error
	panic   any
	calls   int
	request pluginapi.DataPlaneRegistrationRequest
}

func (d *dataPlaneRegistrarDouble) RegisterDataPlane(_ context.Context, req pluginapi.DataPlaneRegistrationRequest) (pluginapi.DataPlaneRegistrationResponse, error) {
	d.calls++
	d.request = req
	if d.panic != nil {
		panic(d.panic)
	}
	if d.err != nil {
		return pluginapi.DataPlaneRegistrationResponse{}, d.err
	}
	return pluginapi.DataPlaneRegistrationResponse{Routes: d.routes}, nil
}

func dataPlaneRoutesForTest(host *Host) map[string]dataPlaneRouteRecord {
	host.mu.Lock()
	defer host.mu.Unlock()
	out := make(map[string]dataPlaneRouteRecord, len(host.dataPlaneRoutes))
	for key, record := range host.dataPlaneRoutes {
		out[key] = record
	}
	return out
}

func newDataPlaneHostForTest(id string, priority int, registrar pluginapi.DataPlaneAPI) *Host {
	return newHostWithRecords(capabilityRecord{
		id:       id,
		priority: priority,
		meta:     pluginapi.Metadata{Name: id},
		plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{
			DataPlaneAPI: registrar,
		}},
	})
}

func TestRoutePatternMatches(t *testing.T) {
	tests := []struct {
		name    string
		pattern string
		path    string
		want    bool
	}{
		{name: "exact path", pattern: "/v1/chat/completions", path: "/v1/chat/completions", want: true},
		{name: "exact path mismatch", pattern: "/v1/chat/completions", path: "/v1/completions", want: false},
		{name: "exact path rejects deeper path", pattern: "/v1/chat/completions", path: "/v1/chat/completions/extra", want: false},
		{name: "exact path rejects shorter path", pattern: "/v1/chat/completions", path: "/v1/chat", want: false},
		{name: "param matches one segment", pattern: "/v1/kimi/:id", path: "/v1/kimi/alpha", want: true},
		{name: "param rejects missing segment", pattern: "/v1/kimi/:id", path: "/v1/kimi", want: false},
		{name: "param rejects empty segment", pattern: "/v1/kimi/:id", path: "/v1/kimi/", want: false},
		{name: "param rejects multiple segments", pattern: "/v1/kimi/:id", path: "/v1/kimi/alpha/beta", want: false},
		{name: "wildcard matches one segment", pattern: "/v1/models/*model", path: "/v1/models/example", want: true},
		{name: "wildcard matches nested suffix", pattern: "/v1/models/*model", path: "/v1/models/example/children", want: true},
		{name: "wildcard matches trailing slash", pattern: "/v1/models/*model", path: "/v1/models/", want: true},
		{name: "wildcard rejects bare prefix", pattern: "/v1/models/*model", path: "/v1/models", want: false},
		{name: "wildcard rejects different prefix", pattern: "/v1/models/*model", path: "/v1/model/example", want: false},
		{name: "wildcard rejects different root", pattern: "/v1/models/*model", path: "/v2/models/example", want: false},
		{name: "empty pattern", pattern: "", path: "/v1/chat/completions", want: false},
		{name: "empty path", pattern: "/v1/chat/completions", path: "", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := routePatternMatches(tt.pattern, tt.path); got != tt.want {
				t.Fatalf("routePatternMatches(%q, %q) = %v, want %v", tt.pattern, tt.path, got, tt.want)
			}
		})
	}
}

func TestRegisterDataPlaneRoutes(t *testing.T) {
	nativeRoutes := []RoutePattern{
		{Method: http.MethodPost, Path: "/v1/chat/completions"},
		{Method: http.MethodGet, Path: "/v1/models/*model"},
	}

	tests := []struct {
		name           string
		method         string
		path           string
		reserved       []RoutePattern
		wantRegistered bool
		wantMethod     string
	}{
		{name: "accepts exact data plane route", method: http.MethodPost, path: "/v1/kimi/tools", wantRegistered: true, wantMethod: http.MethodPost},
		{name: "normalizes method to uppercase", method: "post", path: "/v1/kimi/tools", wantRegistered: true, wantMethod: http.MethodPost},
		{name: "defaults empty method to get", method: "", path: "/v1/kimi/tools", wantRegistered: true, wantMethod: http.MethodGet},
		{name: "rejects management path", method: http.MethodPost, path: "/v0/management/kimi/tools"},
		{name: "rejects v8 management path", method: http.MethodPost, path: "/v8/management/custom"},
		{name: "rejects v8 management root", method: http.MethodPost, path: "/v8/management"},
		{name: "rejects path parameter", method: http.MethodGet, path: "/v1/kimi/:id"},
		{name: "rejects wildcard", method: http.MethodGet, path: "/v1/kimi/*path"},
		{name: "rejects empty path", method: http.MethodPost, path: ""},
		{name: "accepts bare v1 path", method: http.MethodPost, path: "/v1", wantRegistered: true, wantMethod: http.MethodPost},
		{name: "accepts path outside v1", method: http.MethodPost, path: "/anything/custom", wantRegistered: true, wantMethod: http.MethodPost},
		{name: "rejects v1 prefix only", method: http.MethodPost, path: "/v1/"},
		{name: "rejects trailing slash", method: http.MethodPost, path: "/v1/kimi/tools/"},
		{name: "rejects missing leading slash", method: http.MethodPost, path: "v1/kimi/tools"},
		{name: "rejects query string", method: http.MethodGet, path: "/v1/kimi/tools?x=1"},
		{name: "rejects percent encoded segment", method: http.MethodPost, path: "/v1/a%2Fb"},
		{name: "rejects double percent encoding", method: http.MethodPost, path: "/v1/a%252Fb"},
		{name: "rejects control character", method: http.MethodPost, path: "/v1/a\x01b"},
		{name: "rejects method with whitespace", method: "PO ST", path: "/v1/kimi/tools"},
		{name: "accepts unrelated native path", method: http.MethodPost, path: "/v1/kimi/tools", reserved: nativeRoutes, wantRegistered: true, wantMethod: http.MethodPost},
		{name: "rejects reserved native exact route", method: http.MethodPost, path: "/v1/chat/completions", reserved: nativeRoutes},
		{name: "rejects reserved native route with lowercase method", method: "post", path: "/v1/chat/completions", reserved: nativeRoutes},
		{name: "allows different method than reserved route", method: http.MethodGet, path: "/v1/chat/completions", reserved: nativeRoutes, wantRegistered: true, wantMethod: http.MethodGet},
		{name: "rejects native wildcard suffix", method: http.MethodGet, path: "/v1/models/example", reserved: nativeRoutes},
		{name: "rejects native wildcard nested suffix", method: http.MethodGet, path: "/v1/models/example/children", reserved: nativeRoutes},
		{name: "allows other method than native wildcard", method: http.MethodPost, path: "/v1/models/example", reserved: nativeRoutes, wantRegistered: true, wantMethod: http.MethodPost},
		{name: "allows path outside native wildcard", method: http.MethodGet, path: "/v1/modelsx/example", reserved: nativeRoutes, wantRegistered: true, wantMethod: http.MethodGet},
		{name: "rejects reserved native param route", method: http.MethodGet, path: "/v1/models/example", reserved: []RoutePattern{{Method: http.MethodGet, Path: "/v1/models/:model"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			registrar := &dataPlaneRegistrarDouble{routes: []pluginapi.DataPlaneRoute{dataPlaneTestRoute(tt.method, tt.path)}}
			host := newDataPlaneHostForTest("kimi-tools", 5, registrar)

			host.RegisterDataPlaneRoutes(context.Background(), tt.reserved)

			routes := dataPlaneRoutesForTest(host)
			lookupMethod := tt.method
			if tt.wantMethod != "" {
				lookupMethod = tt.wantMethod
			}
			if tt.wantRegistered {
				if len(routes) != 1 {
					t.Fatalf("registered routes = %d, want 1", len(routes))
				}
				wantKey := tt.wantMethod + " " + tt.path
				record, okRoute := routes[wantKey]
				if !okRoute {
					t.Fatalf("route %q not registered; routes = %#v", wantKey, routes)
				}
				if record.route.Method != tt.wantMethod {
					t.Fatalf("stored method = %q, want %q", record.route.Method, tt.wantMethod)
				}
				if record.pluginID != "kimi-tools" {
					t.Fatalf("stored pluginID = %q, want kimi-tools", record.pluginID)
				}
				if !host.HasDataPlaneRoute(lookupMethod, tt.path) {
					t.Fatalf("HasDataPlaneRoute(%q, %q) = false, want true", lookupMethod, tt.path)
				}
				return
			}
			if len(routes) != 0 {
				t.Fatalf("registered routes = %#v, want none", routes)
			}
			if host.HasDataPlaneRoute(tt.method, tt.path) {
				t.Fatalf("HasDataPlaneRoute(%q, %q) = true, want false", tt.method, tt.path)
			}
		})
	}

	t.Run("upstream path declarations", func(t *testing.T) {
		upstreamTests := []struct {
			name             string
			path             string
			upstreamPath     string
			wantRegistered   bool
			wantUpstreamPath string
		}{
			{name: "declared upstream path", path: "/v1/embeddings", upstreamPath: "/embeddings", wantRegistered: true, wantUpstreamPath: "/embeddings"},
			{name: "arbitrary inbound path", path: "/anything/custom", wantRegistered: true, wantUpstreamPath: "/anything/custom"},
			{name: "arbitrary inbound path with upstream path", path: "/custom/path", upstreamPath: "/v2/infer", wantRegistered: true, wantUpstreamPath: "/v2/infer"},
			{name: "empty upstream path strips v1", path: "/v1/rerank", wantRegistered: true, wantUpstreamPath: "/rerank"},
			{name: "empty upstream path strips v1 nested", path: "/v1/acme/thing", wantRegistered: true, wantUpstreamPath: "/acme/thing"},
			{name: "bare v1 has no upstream path", path: "/v1", wantRegistered: true, wantUpstreamPath: ""},
			{name: "v1x prefix is not stripped", path: "/v1x/thing", wantRegistered: true, wantUpstreamPath: "/v1x/thing"},
			{name: "upstream path is trimmed", path: "/v1/embeddings", upstreamPath: "  /embeddings ", wantRegistered: true, wantUpstreamPath: "/embeddings"},
			{name: "rejects v0 management path", path: "/v0/management/x"},
			{name: "rejects v0 path", path: "/v0/other"},
			{name: "rejects v0 root", path: "/v0"},
			{name: "rejects trailing slash", path: "/v1/foo/"},
			{name: "rejects root", path: "/"},
			{name: "rejects double slash", path: "/custom//path"},
			{name: "rejects dot dot", path: "/custom/../path"},
			{name: "rejects colon", path: "/custom/a:b"},
			{name: "rejects star", path: "/custom/*"},
			{name: "rejects whitespace", path: "/custom/a b"},
			{name: "rejects backslash", path: "/custom/a\\b"},
			{name: "rejects fragment", path: "/custom/a#b"},
			{name: "rejects upstream dot dot", path: "/v1/embeddings", upstreamPath: "/a/../b"},
			{name: "rejects upstream at", path: "/v1/embeddings", upstreamPath: "/@evil.com/x"},
			{name: "rejects upstream percent", path: "/v1/embeddings", upstreamPath: "/a%2fb"},
			{name: "rejects upstream double slash", path: "/v1/embeddings", upstreamPath: "//evil.com/x"},
			{name: "rejects upstream trailing slash", path: "/v1/embeddings", upstreamPath: "/embeddings/"},
			{name: "rejects upstream root", path: "/v1/embeddings", upstreamPath: "/"},
			{name: "rejects upstream without leading slash", path: "/v1/embeddings", upstreamPath: "embeddings"},
			{name: "rejects upstream backslash", path: "/v1/embeddings", upstreamPath: "/a\\b"},
			{name: "rejects upstream query", path: "/v1/embeddings", upstreamPath: "/a?b=1"},
			{name: "rejects upstream fragment", path: "/v1/embeddings", upstreamPath: "/a#b"},
			{name: "rejects upstream control char", path: "/v1/embeddings", upstreamPath: "/a\x00b"},
			{name: "rejects upstream inner whitespace", path: "/v1/embeddings", upstreamPath: "/a b"},
			{name: "rejects absolute url upstream", path: "/v1/embeddings", upstreamPath: "https://evil.com/x"},
		}
		for _, tt := range upstreamTests {
			t.Run(tt.name, func(t *testing.T) {
				route := dataPlaneTestRoute(http.MethodPost, tt.path)
				route.UpstreamPath = tt.upstreamPath
				host := newDataPlaneHostForTest("embed-rerank", 5, &dataPlaneRegistrarDouble{routes: []pluginapi.DataPlaneRoute{route}})

				host.RegisterDataPlaneRoutes(context.Background(), nil)

				routes := dataPlaneRoutesForTest(host)
				if !tt.wantRegistered {
					if len(routes) != 0 {
						t.Fatalf("registered routes = %#v, want none", routes)
					}
					return
				}
				record, okRoute := routes[http.MethodPost+" "+tt.path]
				if !okRoute {
					t.Fatalf("route %s not registered; routes = %#v", tt.path, routes)
				}
				if record.upstreamPath != tt.wantUpstreamPath {
					t.Fatalf("upstreamPath = %q, want %q", record.upstreamPath, tt.wantUpstreamPath)
				}
				if !host.HasDataPlaneRoute(http.MethodPost, tt.path) {
					t.Fatalf("HasDataPlaneRoute(POST, %q) = false, want true", tt.path)
				}
			})
		}
	})

	t.Run("native route conflict still rejects arbitrary paths", func(t *testing.T) {
		reserved := []RoutePattern{
			{Method: http.MethodPost, Path: "/backend-api/codex/responses"},
			{Method: http.MethodPost, Path: "/muse-code/*rest"},
		}
		registrar := &dataPlaneRegistrarDouble{routes: []pluginapi.DataPlaneRoute{
			dataPlaneTestRoute(http.MethodPost, "/backend-api/codex/responses"),
			dataPlaneTestRoute(http.MethodPost, "/muse-code/search"),
		}}
		host := newDataPlaneHostForTest("embed-rerank", 5, registrar)
		host.RegisterDataPlaneRoutes(context.Background(), reserved)
		if routes := dataPlaneRoutesForTest(host); len(routes) != 0 {
			t.Fatalf("registered routes = %#v, want none", routes)
		}
	})

	t.Run("sends host registration context", func(t *testing.T) {
		registrar := &dataPlaneRegistrarDouble{}
		host := newDataPlaneHostForTest("kimi-tools", 5, registrar)
		host.RegisterDataPlaneRoutes(context.Background(), nil)
		if registrar.calls != 1 {
			t.Fatalf("RegisterDataPlane calls = %d, want 1", registrar.calls)
		}
		if registrar.request.BasePath != "/v1" {
			t.Fatalf("BasePath = %q, want /v1", registrar.request.BasePath)
		}
		if registrar.request.Plugin.Name != "kimi-tools" {
			t.Fatalf("Plugin.Name = %q, want kimi-tools", registrar.request.Plugin.Name)
		}
	})

	t.Run("duplicate route keeps higher priority plugin", func(t *testing.T) {
		low := &dataPlaneRegistrarDouble{routes: []pluginapi.DataPlaneRoute{dataPlaneTestRoute(http.MethodPost, "/v1/kimi/tools")}}
		high := &dataPlaneRegistrarDouble{routes: []pluginapi.DataPlaneRoute{dataPlaneTestRoute(http.MethodPost, "/v1/kimi/tools")}}
		host := newHostWithRecords(
			capabilityRecord{id: "low", priority: 1, plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{DataPlaneAPI: low}}},
			capabilityRecord{id: "high", priority: 10, plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{DataPlaneAPI: high}}},
		)

		host.RegisterDataPlaneRoutes(context.Background(), nil)

		routes := dataPlaneRoutesForTest(host)
		if len(routes) != 1 {
			t.Fatalf("registered routes = %d, want 1", len(routes))
		}
		record := routes["POST /v1/kimi/tools"]
		if record.pluginID != "high" {
			t.Fatalf("duplicate route owner = %q, want high", record.pluginID)
		}
	})

	t.Run("duplicate route tie breaks by plugin id", func(t *testing.T) {
		alpha := &dataPlaneRegistrarDouble{routes: []pluginapi.DataPlaneRoute{dataPlaneTestRoute(http.MethodPost, "/v1/kimi/tools")}}
		beta := &dataPlaneRegistrarDouble{routes: []pluginapi.DataPlaneRoute{dataPlaneTestRoute(http.MethodPost, "/v1/kimi/tools")}}
		host := newHostWithRecords(
			capabilityRecord{id: "beta", priority: 5, plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{DataPlaneAPI: beta}}},
			capabilityRecord{id: "alpha", priority: 5, plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{DataPlaneAPI: alpha}}},
		)

		host.RegisterDataPlaneRoutes(context.Background(), nil)

		record := dataPlaneRoutesForTest(host)["POST /v1/kimi/tools"]
		if record.pluginID != "alpha" {
			t.Fatalf("duplicate route owner = %q, want alpha", record.pluginID)
		}
	})
}

func TestDataPlaneRouteLifecycle(t *testing.T) {
	registerRoute := func(t *testing.T, host *Host) {
		t.Helper()
		host.RegisterDataPlaneRoutes(context.Background(), nil)
		if !host.HasDataPlaneRoute(http.MethodPost, "/v1/kimi/tools") {
			t.Fatal("route missing immediately after registration")
		}
	}

	t.Run("new host initializes registry", func(t *testing.T) {
		host := New()
		if host.dataPlaneRoutes == nil {
			t.Fatal("New() dataPlaneRoutes = nil, want initialized map")
		}
	})

	t.Run("fused plugin route is not visible", func(t *testing.T) {
		registrar := &dataPlaneRegistrarDouble{routes: []pluginapi.DataPlaneRoute{dataPlaneTestRoute(http.MethodPost, "/v1/kimi/tools")}}
		host := newDataPlaneHostForTest("kimi-tools", 5, registrar)
		registerRoute(t, host)

		host.fusePlugin("kimi-tools", "DataPlaneAPI.RegisterDataPlane", errors.New("boom"))

		if host.HasDataPlaneRoute(http.MethodPost, "/v1/kimi/tools") {
			t.Fatal("HasDataPlaneRoute() = true for fused plugin, want false")
		}
	})

	t.Run("removed plugin state prunes route", func(t *testing.T) {
		registrar := &dataPlaneRegistrarDouble{routes: []pluginapi.DataPlaneRoute{dataPlaneTestRoute(http.MethodPost, "/v1/kimi/tools")}}
		host := newDataPlaneHostForTest("kimi-tools", 5, registrar)
		registerRoute(t, host)

		host.mu.Lock()
		host.removePluginRuntimeStateLocked("kimi-tools")
		host.mu.Unlock()

		if routes := dataPlaneRoutesForTest(host); len(routes) != 0 {
			t.Fatalf("routes after plugin removal = %#v, want none", routes)
		}
		if host.HasDataPlaneRoute(http.MethodPost, "/v1/kimi/tools") {
			t.Fatal("HasDataPlaneRoute() = true after plugin removal, want false")
		}
	})

	t.Run("registration rebuild drops inactive plugin route", func(t *testing.T) {
		registrar := &dataPlaneRegistrarDouble{routes: []pluginapi.DataPlaneRoute{dataPlaneTestRoute(http.MethodPost, "/v1/kimi/tools")}}
		host := newDataPlaneHostForTest("kimi-tools", 5, registrar)
		registerRoute(t, host)

		setHostSnapshotForTest(host, true)
		host.RegisterDataPlaneRoutes(context.Background(), nil)

		if routes := dataPlaneRoutesForTest(host); len(routes) != 0 {
			t.Fatalf("routes after rebuild without plugin = %#v, want none", routes)
		}
		if host.HasDataPlaneRoute(http.MethodPost, "/v1/kimi/tools") {
			t.Fatal("HasDataPlaneRoute() = true after rebuild without plugin, want false")
		}
	})

	t.Run("shutdown clears data plane routes", func(t *testing.T) {
		registrar := &dataPlaneRegistrarDouble{routes: []pluginapi.DataPlaneRoute{dataPlaneTestRoute(http.MethodPost, "/v1/kimi/tools")}}
		host := newDataPlaneHostForTest("kimi-tools", 5, registrar)
		registerRoute(t, host)

		host.ShutdownAll()

		if routes := dataPlaneRoutesForTest(host); len(routes) != 0 {
			t.Fatalf("routes after shutdown = %#v, want none", routes)
		}
		if host.HasDataPlaneRoute(http.MethodPost, "/v1/kimi/tools") {
			t.Fatal("HasDataPlaneRoute() = true after shutdown, want false")
		}
	})

	t.Run("registrar failure registers nothing", func(t *testing.T) {
		registrar := &dataPlaneRegistrarDouble{routes: []pluginapi.DataPlaneRoute{dataPlaneTestRoute(http.MethodPost, "/v1/kimi/tools")}, err: errors.New("registrar failed")}
		host := newDataPlaneHostForTest("kimi-tools", 5, registrar)

		host.RegisterDataPlaneRoutes(context.Background(), nil)

		if routes := dataPlaneRoutesForTest(host); len(routes) != 0 {
			t.Fatalf("routes after registrar failure = %#v, want none", routes)
		}
	})

	t.Run("registrar panic fuses plugin and registers nothing", func(t *testing.T) {
		registrar := &dataPlaneRegistrarDouble{routes: []pluginapi.DataPlaneRoute{dataPlaneTestRoute(http.MethodPost, "/v1/kimi/tools")}, panic: "registrar exploded"}
		host := newDataPlaneHostForTest("kimi-tools", 5, registrar)

		host.RegisterDataPlaneRoutes(context.Background(), nil)

		if routes := dataPlaneRoutesForTest(host); len(routes) != 0 {
			t.Fatalf("routes after registrar panic = %#v, want none", routes)
		}
		if !host.isPluginFused("kimi-tools") {
			t.Fatal("plugin was not fused after registrar panic")
		}
	})
}

func TestServeDataPlaneHTTP(t *testing.T) {
	t.Run("raw json response and cloned request fields", func(t *testing.T) {
		const (
			pluginID = "kimi-tools"
			method   = http.MethodPost
			path     = "/v1/kimi/tools"
		)
		responseBody := []byte(`{"error":"<raw>&unescaped"}`)
		requestBody := []byte(`{"prompt":"<hello>& goodbye"}`)

		var (
			calls            int
			gotMethod        string
			gotPath          string
			gotMode          string
			gotTags          []string
			gotRequestBody   []byte
			gotContentType   string
			gotRequestHeader string
		)
		route := pluginapi.DataPlaneRoute{
			Method: method,
			Path:   path,
			Handler: dataPlaneHandlerFunc(func(_ context.Context, req pluginapi.DataPlaneRequest) (pluginapi.DataPlaneResponse, error) {
				calls++
				gotMethod = req.Method
				gotPath = req.Path
				gotMode = req.Query.Get("mode")
				gotTags = append([]string(nil), req.Query["tag"]...)
				gotRequestBody = bytes.Clone(req.Body)
				gotContentType = req.Headers.Get("Content-Type")
				gotRequestHeader = req.Headers.Get("X-Request-Kept")
				// Mutating the delivered request must not leak into the caller's
				// request or into the restored body.
				req.Headers.Set("X-Handler-Mutation", "1")
				req.Query.Set("handler", "1")
				if len(req.Body) > 0 {
					req.Body[0] = 'X'
				}
				return pluginapi.DataPlaneResponse{
					StatusCode: http.StatusTooManyRequests,
					Headers: http.Header{
						"Content-Type":        []string{"application/json"},
						"X-Upstream-Safe":     []string{"kept"},
						"X-Hop-By-Connection": []string{"dropped"},
						"Connection":          []string{"keep-alive, X-Hop-By-Connection"},
						"Transfer-Encoding":   []string{"chunked"},
						"Content-Length":      []string{"999"},
					},
					Body: bytes.Clone(responseBody),
				}, nil
			}),
		}
		host := newDataPlaneHostForTest(pluginID, 5, &dataPlaneRegistrarDouble{routes: []pluginapi.DataPlaneRoute{route}})
		host.RegisterDataPlaneRoutes(context.Background(), nil)

		req := httptest.NewRequest(method, path+"?mode=raw&tag=a&tag=b", bytes.NewReader(requestBody))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Request-Kept", "yes")
		rec := httptest.NewRecorder()

		if served := host.ServeDataPlaneHTTP(rec, req); !served {
			t.Fatal("ServeDataPlaneHTTP() = false, want true")
		}
		if calls != 1 {
			t.Fatalf("plugin calls = %d, want 1", calls)
		}
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("response status = %d, want %d", rec.Code, http.StatusTooManyRequests)
		}
		if !bytes.Equal(rec.Body.Bytes(), responseBody) {
			t.Fatalf("response body = %q, want raw %q", rec.Body.Bytes(), responseBody)
		}
		if got := rec.Header().Get("Content-Type"); got != "application/json" {
			t.Fatalf("response Content-Type = %q, want application/json", got)
		}
		if got := rec.Header().Get("X-Upstream-Safe"); got != "kept" {
			t.Fatalf("response X-Upstream-Safe = %q, want kept", got)
		}
		if got := rec.Header().Get("Connection"); got != "" {
			t.Fatalf("response Connection = %q, want it filtered", got)
		}
		if got := rec.Header().Get("Transfer-Encoding"); got != "" {
			t.Fatalf("response Transfer-Encoding = %q, want it filtered", got)
		}
		if got := rec.Header().Get("X-Hop-By-Connection"); got != "" {
			t.Fatalf("response X-Hop-By-Connection = %q, want it filtered", got)
		}
		if got := rec.Header().Get("Content-Length"); got != strconv.Itoa(len(responseBody)) {
			t.Fatalf("response Content-Length = %q, want %d", got, len(responseBody))
		}

		if gotMethod != method || gotPath != path {
			t.Fatalf("plugin request = %s %s, want %s %s", gotMethod, gotPath, method, path)
		}
		if gotMode != "raw" {
			t.Fatalf("plugin request mode = %q, want raw", gotMode)
		}
		if len(gotTags) != 2 || gotTags[0] != "a" || gotTags[1] != "b" {
			t.Fatalf("plugin request tag = %#v, want [a b]", gotTags)
		}
		if !bytes.Equal(gotRequestBody, requestBody) {
			t.Fatalf("plugin request body = %q, want raw %q", gotRequestBody, requestBody)
		}
		if gotContentType != "application/json" || gotRequestHeader != "yes" {
			t.Fatalf("plugin request headers were not cloned: Content-Type=%q X-Request-Kept=%q", gotContentType, gotRequestHeader)
		}

		if req.Method != method || req.URL.Path != path {
			t.Fatalf("caller request mutated to %s %s", req.Method, req.URL.Path)
		}
		if got := req.Header.Get("X-Handler-Mutation"); got != "" {
			t.Fatalf("caller request header leaked handler mutation %q", got)
		}
		if got := req.URL.Query().Get("handler"); got != "" {
			t.Fatalf("caller request query leaked handler mutation %q", got)
		}
		restored, errReadRestored := io.ReadAll(req.Body)
		if errReadRestored != nil {
			t.Fatalf("read restored request body: %v", errReadRestored)
		}
		if !bytes.Equal(restored, requestBody) {
			t.Fatalf("restored request body = %q, want raw %q", restored, requestBody)
		}
	})

	t.Run("binary response is byte identical", func(t *testing.T) {
		const path = "/v1/kimi/binary"
		binaryBody := []byte{0x00, 0xff, 0xfe, 0x3c, 0x26}
		route := pluginapi.DataPlaneRoute{
			Method: http.MethodPost,
			Path:   path,
			Handler: dataPlaneHandlerFunc(func(context.Context, pluginapi.DataPlaneRequest) (pluginapi.DataPlaneResponse, error) {
				return pluginapi.DataPlaneResponse{
					StatusCode: http.StatusOK,
					Headers: http.Header{
						"Content-Type": []string{"application/octet-stream"},
					},
					Body: bytes.Clone(binaryBody),
				}, nil
			}),
		}
		host := newDataPlaneHostForTest("kimi-tools", 5, &dataPlaneRegistrarDouble{routes: []pluginapi.DataPlaneRoute{route}})
		host.RegisterDataPlaneRoutes(context.Background(), nil)

		rec := httptest.NewRecorder()
		if served := host.ServeDataPlaneHTTP(rec, httptest.NewRequest(http.MethodPost, path, nil)); !served {
			t.Fatal("ServeDataPlaneHTTP() = false, want true")
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("response status = %d, want 200", rec.Code)
		}
		if !bytes.Equal(rec.Body.Bytes(), binaryBody) {
			t.Fatalf("binary response = %v, want byte-identical %v", rec.Body.Bytes(), binaryBody)
		}
		if got := rec.Header().Get("Content-Type"); got != "application/octet-stream" {
			t.Fatalf("response Content-Type = %q, want application/octet-stream", got)
		}
		if got := rec.Header().Get("Content-Length"); got != strconv.Itoa(len(binaryBody)) {
			t.Fatalf("response Content-Length = %q, want %d", got, len(binaryBody))
		}
	})

	t.Run("unmatched route is not served", func(t *testing.T) {
		calls := 0
		route := pluginapi.DataPlaneRoute{
			Method: http.MethodPost,
			Path:   "/v1/kimi/tools",
			Handler: dataPlaneHandlerFunc(func(context.Context, pluginapi.DataPlaneRequest) (pluginapi.DataPlaneResponse, error) {
				calls++
				return pluginapi.DataPlaneResponse{}, nil
			}),
		}
		host := newDataPlaneHostForTest("kimi-tools", 5, &dataPlaneRegistrarDouble{routes: []pluginapi.DataPlaneRoute{route}})
		host.RegisterDataPlaneRoutes(context.Background(), nil)

		if served := host.ServeDataPlaneHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/kimi/other", nil)); served {
			t.Fatal("ServeDataPlaneHTTP() = true for an unmatched route, want false")
		}
		if calls != 0 {
			t.Fatalf("plugin calls = %d, want 0", calls)
		}
	})

	t.Run("fused plugin is not served", func(t *testing.T) {
		calls := 0
		route := pluginapi.DataPlaneRoute{
			Method: http.MethodPost,
			Path:   "/v1/kimi/tools",
			Handler: dataPlaneHandlerFunc(func(context.Context, pluginapi.DataPlaneRequest) (pluginapi.DataPlaneResponse, error) {
				calls++
				return pluginapi.DataPlaneResponse{}, nil
			}),
		}
		host := newDataPlaneHostForTest("kimi-tools", 5, &dataPlaneRegistrarDouble{routes: []pluginapi.DataPlaneRoute{route}})
		host.RegisterDataPlaneRoutes(context.Background(), nil)
		host.fusePlugin("kimi-tools", "DataPlaneHandler.HandleDataPlane", errors.New("boom"))

		if served := host.ServeDataPlaneHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/kimi/tools", nil)); served {
			t.Fatal("ServeDataPlaneHTTP() = true for a fused plugin, want false")
		}
		if calls != 0 {
			t.Fatalf("plugin calls = %d, want 0", calls)
		}
	})

	t.Run("zero status defaults to ok", func(t *testing.T) {
		route := pluginapi.DataPlaneRoute{
			Method: http.MethodGet,
			Path:   "/v1/kimi/status",
			Handler: dataPlaneHandlerFunc(func(context.Context, pluginapi.DataPlaneRequest) (pluginapi.DataPlaneResponse, error) {
				return pluginapi.DataPlaneResponse{Body: []byte("ok")}, nil
			}),
		}
		host := newDataPlaneHostForTest("kimi-tools", 5, &dataPlaneRegistrarDouble{routes: []pluginapi.DataPlaneRoute{route}})
		host.RegisterDataPlaneRoutes(context.Background(), nil)

		rec := httptest.NewRecorder()
		if served := host.ServeDataPlaneHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/kimi/status", nil)); !served {
			t.Fatal("ServeDataPlaneHTTP() = false, want true")
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("response status = %d, want 200", rec.Code)
		}
		if got := rec.Body.String(); got != "ok" {
			t.Fatalf("response body = %q, want ok", got)
		}
		if got := rec.Header().Get("Content-Length"); got != "2" {
			t.Fatalf("response Content-Length = %q, want 2", got)
		}
	})

	t.Run("oversized body returns 413 without invoking plugin", func(t *testing.T) {
		calls := 0
		route := pluginapi.DataPlaneRoute{
			Method: http.MethodPost,
			Path:   "/v1/kimi/tools",
			Handler: dataPlaneHandlerFunc(func(context.Context, pluginapi.DataPlaneRequest) (pluginapi.DataPlaneResponse, error) {
				calls++
				return pluginapi.DataPlaneResponse{StatusCode: http.StatusOK}, nil
			}),
		}
		host := newDataPlaneHostForTest("kimi-tools", 5, &dataPlaneRegistrarDouble{routes: []pluginapi.DataPlaneRoute{route}})
		host.RegisterDataPlaneRoutes(context.Background(), nil)

		oversized := bytes.Repeat([]byte("a"), int(maxDataPlaneBodyBytes)+1)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/kimi/tools", bytes.NewReader(oversized))
		if served := host.ServeDataPlaneHTTP(rec, req); !served {
			t.Fatal("ServeDataPlaneHTTP() = false, want true")
		}
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("response status = %d, want %d", rec.Code, http.StatusRequestEntityTooLarge)
		}
		if calls != 0 {
			t.Fatalf("plugin calls = %d for an oversized body, want 0", calls)
		}
	})
}

func TestDataPlaneCancellationCancelsActiveHTTPOperation(t *testing.T) {
	const (
		pluginID = "kimi-tools"
		path     = "/v1/kimi/tools"
	)
	upstreamStarted := make(chan struct{})
	upstreamCanceled := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(upstreamStarted)
		<-r.Context().Done()
		close(upstreamCanceled)
	}))
	defer upstream.Close()

	host := New()
	handleErr := make(chan error, 1)
	client := &lifecycleTestClient{call: func(ctx context.Context, method string, request []byte) ([]byte, error) {
		switch method {
		case pluginabi.MethodDataPlaneRegister:
			return marshalRPCResult(rpcDataPlaneRegistrationResponse{Routes: []pluginapi.DataPlaneRoute{
				{Method: http.MethodPost, Path: path},
			}})
		case pluginabi.MethodDataPlaneHandle:
			var decoded rpcDataPlaneRequest
			if errUnmarshal := json.Unmarshal(request, &decoded); errUnmarshal != nil {
				return nil, errUnmarshal
			}
			callbackCtx, _, _, okCallback := host.lookupCallbackContext(decoded.HostCallbackID)
			if !okCallback {
				return nil, fmt.Errorf("data_plane.handle callback context %q is not live", decoded.HostCallbackID)
			}
			rawRequest, errMarshal := json.Marshal(map[string]string{
				"method": http.MethodGet,
				"url":    upstream.URL,
			})
			if errMarshal != nil {
				return nil, errMarshal
			}
			_, errDo := host.callFromPlugin(callbackCtx, pluginabi.MethodHostHTTPDo, rawRequest)
			handleErr <- errDo
			return nil, errDo
		default:
			return marshalRPCResult(rpcEmptyResponse{})
		}
	}}
	adapter := &rpcPluginAdapter{id: pluginID, host: host, client: client}
	setHostSnapshotForTest(host, true, capabilityRecord{
		id:       pluginID,
		priority: 5,
		meta:     pluginapi.Metadata{Name: pluginID},
		plugin:   pluginapi.Plugin{Capabilities: pluginapi.Capabilities{DataPlaneAPI: adapter}},
	})
	host.RegisterDataPlaneRoutes(context.Background(), nil)
	if !host.HasDataPlaneRoute(http.MethodPost, path) {
		t.Fatal("data-plane route was not registered")
	}

	requestCtx, cancelRequest := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"prompt":"hi"}`)).WithContext(requestCtx)
	rec := httptest.NewRecorder()
	served := make(chan struct{})
	go func() {
		defer close(served)
		if !host.ServeDataPlaneHTTP(rec, req) {
			t.Error("ServeDataPlaneHTTP() = false, want true")
		}
	}()

	select {
	case <-upstreamStarted:
	case <-served:
		t.Fatalf("ServeDataPlaneHTTP returned before the upstream operation started; status=%d", rec.Code)
	case <-time.After(5 * time.Second):
		t.Fatal("blocking upstream operation did not start")
	}
	cancelRequest()

	select {
	case <-upstreamCanceled:
	case <-time.After(5 * time.Second):
		t.Fatal("downstream cancellation did not cancel the active upstream operation")
	}
	select {
	case errDo := <-handleErr:
		if !errors.Is(errDo, context.Canceled) {
			t.Fatalf("host.http.do error = %v, want context.Canceled", errDo)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("blocking plugin operation did not return after downstream cancellation")
	}
	select {
	case <-served:
	case <-time.After(5 * time.Second):
		t.Fatal("ServeDataPlaneHTTP did not return after downstream cancellation")
	}
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("response status = %d, want %d", rec.Code, http.StatusBadGateway)
	}

	host.callbackContexts.mu.RLock()
	callbackCount := len(host.callbackContexts.contexts)
	host.callbackContexts.mu.RUnlock()
	if callbackCount != 0 {
		t.Fatalf("open callback contexts after serving = %d, want 0", callbackCount)
	}
	host.httpOperations.mu.Lock()
	operationCount := len(host.httpOperations.operations)
	host.httpOperations.mu.Unlock()
	if operationCount != 0 {
		t.Fatalf("stale upstream operations after serving = %d, want 0", operationCount)
	}
}

// singleClientLoader hands the same pluginClient to every Open call, letting a
// test drive the full ApplyConfig lifecycle with a bespoke RPC client.
type singleClientLoader struct {
	client pluginClient
}

func (l singleClientLoader) Open(pluginFile, *Host) (pluginClient, error) {
	return l.client, nil
}

// TestValidPluginAcceptsDataPlaneOnlyPlugin guards the regression where a
// plugin declaring only data_plane_api (e.g. embed-rerank) was rejected with
// "returned invalid metadata or no capabilities" because validPlugin omitted
// the DataPlaneAPI capability.
func TestValidPluginAcceptsDataPlaneOnlyPlugin(t *testing.T) {
	meta := pluginapi.Metadata{
		Name:             "embed-rerank",
		Version:          "1.0.0",
		Author:           "test",
		GitHubRepository: "https://github.com/router-for-me/CLIProxyAPI",
	}

	t.Run("validPlugin accepts DataPlaneAPI-only capabilities", func(t *testing.T) {
		plugin := pluginapi.Plugin{
			Metadata:     meta,
			Capabilities: pluginapi.Capabilities{DataPlaneAPI: &dataPlaneRegistrarDouble{}},
		}
		if !validPlugin(plugin) {
			t.Fatal("validPlugin() = false for a plugin with only DataPlaneAPI, want true")
		}
	})

	t.Run("validPlugin rejects empty capabilities", func(t *testing.T) {
		if validPlugin(pluginapi.Plugin{Metadata: meta, Capabilities: pluginapi.Capabilities{}}) {
			t.Fatal("validPlugin() = true for a plugin without capabilities, want false")
		}
	})

	t.Run("ApplyConfig registers DataPlaneAPI-only plugin and exposes its route", func(t *testing.T) {
		const (
			pluginID = "embed-rerank"
			path     = "/v1/embeddings"
		)
		client := &lifecycleTestClient{call: func(_ context.Context, method string, _ []byte) ([]byte, error) {
			switch method {
			case pluginabi.MethodPluginRegister, pluginabi.MethodPluginReconfigure:
				return marshalRPCResult(rpcRegistration{
					SchemaVersion: pluginabi.SchemaVersion,
					Metadata:      meta,
					Capabilities:  rpcCapabilities{DataPlaneAPI: true},
				})
			case pluginabi.MethodDataPlaneRegister:
				return marshalRPCResult(rpcDataPlaneRegistrationResponse{Routes: []pluginapi.DataPlaneRoute{
					{Method: http.MethodPost, Path: path},
				}})
			case pluginabi.MethodDataPlaneHandle:
				return marshalRPCResult(pluginapi.DataPlaneResponse{
					StatusCode: http.StatusOK,
					Body:       []byte(`{"data":[]}`),
				})
			case pluginabi.MethodPluginQuiesce:
				return marshalRPCError("unknown_method", "unknown method "+method), nil
			default:
				return marshalRPCResult(rpcEmptyResponse{})
			}
		}}
		host := NewForTest(singleClientLoader{client: client})
		t.Cleanup(host.ShutdownAll)

		host.ApplyConfig(context.Background(), &config.Config{
			Plugins: config.PluginsConfig{
				Enabled: true,
				Dir:     makePluginDir(t, pluginID),
				Configs: enabledPluginConfigs(pluginID),
			},
		})

		if !host.PluginRegistered(pluginID) {
			t.Fatal("PluginRegistered(embed-rerank) = false, want true for DataPlaneAPI-only plugin")
		}
		if got := len(host.activeRecords()); got != 1 {
			t.Fatalf("active records = %d, want 1", got)
		}

		host.RegisterDataPlaneRoutes(context.Background(), nil)
		if !host.HasDataPlaneRoute(http.MethodPost, path) {
			t.Fatalf("HasDataPlaneRoute(POST, %s) = false, want true", path)
		}
		rec := httptest.NewRecorder()
		if served := host.ServeDataPlaneHTTP(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`))); !served {
			t.Fatal("ServeDataPlaneHTTP() = false, want true")
		}
		if rec.Code != http.StatusOK || rec.Body.String() != `{"data":[]}` {
			t.Fatalf("response = %d %q, want 200 {\"data\":[]}", rec.Code, rec.Body.String())
		}
	})
}

func TestServeDataPlaneHTTPRejectsInvalidPluginStatus(t *testing.T) {
	for _, status := range []int{-1, 42, 103, 1000} {
		route := pluginapi.DataPlaneRoute{
			Method: http.MethodPost,
			Path:   "/v1/tools",
			Handler: dataPlaneHandlerFunc(func(context.Context, pluginapi.DataPlaneRequest) (pluginapi.DataPlaneResponse, error) {
				return pluginapi.DataPlaneResponse{StatusCode: status, Body: []byte(`{}`)}, nil
			}),
		}
		host := newDataPlaneHostForTest("tools", 5, &dataPlaneRegistrarDouble{routes: []pluginapi.DataPlaneRoute{route}})
		host.RegisterDataPlaneRoutes(context.Background(), nil)

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/tools", strings.NewReader(`{}`))
		if served := host.ServeDataPlaneHTTP(rec, req); !served {
			t.Fatalf("status %d: ServeDataPlaneHTTP() = false, want true", status)
		}
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("status %d: response = %d, want %d", status, rec.Code, http.StatusBadGateway)
		}
	}
}

func TestHasDataPlaneRouteKeepsExactPath(t *testing.T) {
	route := pluginapi.DataPlaneRoute{
		Method: http.MethodPost,
		Path:   "/custom",
		Handler: dataPlaneHandlerFunc(func(context.Context, pluginapi.DataPlaneRequest) (pluginapi.DataPlaneResponse, error) {
			return pluginapi.DataPlaneResponse{}, nil
		}),
	}
	host := newDataPlaneHostForTest("tools", 5, &dataPlaneRegistrarDouble{routes: []pluginapi.DataPlaneRoute{route}})
	host.RegisterDataPlaneRoutes(context.Background(), nil)

	if !host.HasDataPlaneRoute(http.MethodPost, "/custom") {
		t.Fatal("declared route is not registered")
	}
	if host.HasDataPlaneRoute(http.MethodPost, "/custom ") {
		t.Fatal("a trailing space matched the declared route")
	}
}

func TestServeDataPlaneHTTPSkipsBodyForNoContentAndHead(t *testing.T) {
	for _, status := range []int{http.StatusNoContent, http.StatusResetContent} {
		testServeDataPlaneSkipsBody(t, status)
	}
}

func testServeDataPlaneSkipsBody(t *testing.T, status int) {
	t.Helper()
	route := pluginapi.DataPlaneRoute{
		Method: http.MethodPost,
		Path:   "/v1/tools",
		Handler: dataPlaneHandlerFunc(func(context.Context, pluginapi.DataPlaneRequest) (pluginapi.DataPlaneResponse, error) {
			return pluginapi.DataPlaneResponse{
				StatusCode: status,
				Headers:    http.Header{"X-Kept": []string{"yes"}},
				Body:       []byte(`should-not-be-sent`),
			}, nil
		}),
	}
	host := newDataPlaneHostForTest("tools", 5, &dataPlaneRegistrarDouble{routes: []pluginapi.DataPlaneRoute{route}})
	host.RegisterDataPlaneRoutes(context.Background(), nil)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/tools", strings.NewReader(`{}`))
	if served := host.ServeDataPlaneHTTP(rec, req); !served {
		t.Fatal("ServeDataPlaneHTTP() = false, want true")
	}
	if rec.Code != status {
		t.Fatalf("status = %d, want %d", rec.Code, status)
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("body = %q, want empty", rec.Body.String())
	}
	if rec.Header().Get("Content-Length") != "" {
		t.Fatalf("Content-Length = %q, want unset", rec.Header().Get("Content-Length"))
	}
	if rec.Header().Get("X-Kept") != "yes" {
		t.Fatalf("X-Kept = %q, want kept", rec.Header().Get("X-Kept"))
	}
}
