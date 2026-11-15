package pluginhost

import (
	"context"
	"errors"
	"net/http"
	"testing"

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
		{name: "rejects path parameter", method: http.MethodGet, path: "/v1/kimi/:id"},
		{name: "rejects wildcard", method: http.MethodGet, path: "/v1/kimi/*path"},
		{name: "rejects empty path", method: http.MethodPost, path: ""},
		{name: "rejects v1 root", method: http.MethodPost, path: "/v1"},
		{name: "rejects v1 prefix only", method: http.MethodPost, path: "/v1/"},
		{name: "rejects trailing slash", method: http.MethodPost, path: "/v1/kimi/tools/"},
		{name: "rejects missing leading slash", method: http.MethodPost, path: "v1/kimi/tools"},
		{name: "rejects query string", method: http.MethodGet, path: "/v1/kimi/tools?x=1"},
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
