package pluginhost

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// dataPlaneReloadThenPanicRegistrar simulates a plugin that is hot-reloaded while its registrar
// call is still running: the host moves to the next runtime generation, then the old runtime panics.
type dataPlaneReloadThenPanicRegistrar struct {
	host *Host
	id   string
}

func (r *dataPlaneReloadThenPanicRegistrar) RegisterDataPlane(context.Context, pluginapi.DataPlaneRegistrationRequest) (pluginapi.DataPlaneRegistrationResponse, error) {
	r.host.mu.Lock()
	r.host.loaded[r.id].runtimeGeneration++
	r.host.mu.Unlock()
	panic("registrar boom")
}

func dataPlaneHostAtGeneration(t *testing.T, id string, generation uint64, registrar pluginapi.DataPlaneAPI) *Host {
	t.Helper()
	host := newDataPlaneHostForTest(id, 5, registrar)
	host.mu.Lock()
	loaded := host.loaded[id]
	if loaded == nil {
		loaded = &loadedPlugin{id: id}
		host.loaded[id] = loaded
	}
	loaded.runtimeGeneration = generation
	host.mu.Unlock()
	return host
}

func TestDataPlaneHandlerPanicFusesOnlyTheRuntimeThatPanicked(t *testing.T) {
	const id = "kimi-tools"
	var host *Host
	route := pluginapi.DataPlaneRoute{
		Method: http.MethodPost,
		Path:   "/v1/kimi/tools",
		Handler: dataPlaneHandlerFunc(func(context.Context, pluginapi.DataPlaneRequest) (pluginapi.DataPlaneResponse, error) {
			// The plugin is hot-reloaded while this request is in flight.
			host.mu.Lock()
			host.loaded[id].runtimeGeneration++
			host.mu.Unlock()
			panic("handler boom")
		}),
	}
	host = dataPlaneHostAtGeneration(t, id, 1, &dataPlaneRegistrarDouble{routes: []pluginapi.DataPlaneRoute{route}})
	host.RegisterDataPlaneRoutes(context.Background(), nil)

	record := dataPlaneRoutesForTest(host)[dataPlaneRouteKey(http.MethodPost, "/v1/kimi/tools")]
	if record.runtimeGeneration != 1 {
		t.Fatalf("route record carries runtime generation %d, want the 1 of the runtime that registered it", record.runtimeGeneration)
	}
	_, err := host.callDataPlaneHandler(context.Background(), record, pluginapi.DataPlaneRequest{Method: http.MethodPost, Path: "/v1/kimi/tools"})
	if err == nil {
		t.Fatal("callDataPlaneHandler() error = nil, want the recovered panic")
	}
	if host.isPluginFused(id) {
		t.Fatal("a panic in the retired runtime fused the replacement generation")
	}
}

func TestDataPlaneHandlerPanicFusesTheCurrentRuntime(t *testing.T) {
	const id = "kimi-tools"
	route := pluginapi.DataPlaneRoute{
		Method: http.MethodPost,
		Path:   "/v1/kimi/tools",
		Handler: dataPlaneHandlerFunc(func(context.Context, pluginapi.DataPlaneRequest) (pluginapi.DataPlaneResponse, error) {
			panic("handler boom")
		}),
	}
	host := dataPlaneHostAtGeneration(t, id, 3, &dataPlaneRegistrarDouble{routes: []pluginapi.DataPlaneRoute{route}})
	host.RegisterDataPlaneRoutes(context.Background(), nil)
	record := dataPlaneRoutesForTest(host)[dataPlaneRouteKey(http.MethodPost, "/v1/kimi/tools")]

	if _, err := host.callDataPlaneHandler(context.Background(), record, pluginapi.DataPlaneRequest{Method: http.MethodPost, Path: "/v1/kimi/tools"}); err == nil {
		t.Fatal("callDataPlaneHandler() error = nil, want the recovered panic")
	}
	if !host.isPluginFused(id) {
		t.Fatal("a panic in the current runtime must fuse the plugin")
	}
}

func TestDataPlaneRegistrarPanicFusesOnlyTheRuntimeThatPanicked(t *testing.T) {
	const id = "kimi-tools"
	registrar := &dataPlaneReloadThenPanicRegistrar{id: id}
	host := dataPlaneHostAtGeneration(t, id, 1, registrar)
	registrar.host = host

	host.RegisterDataPlaneRoutes(context.Background(), nil)
	if len(dataPlaneRoutesForTest(host)) != 0 {
		t.Fatal("routes registered from a registrar that panicked")
	}
	if host.isPluginFused(id) {
		t.Fatal("a registrar panic in the retired runtime fused the replacement generation")
	}
}

func TestDataPlaneRouteOfARetiredRuntimeIsNotServed(t *testing.T) {
	const id = "kimi-tools"
	calls := 0
	route := pluginapi.DataPlaneRoute{
		Method: http.MethodPost,
		Path:   "/v1/kimi/tools",
		Handler: dataPlaneHandlerFunc(func(context.Context, pluginapi.DataPlaneRequest) (pluginapi.DataPlaneResponse, error) {
			calls++
			return pluginapi.DataPlaneResponse{StatusCode: http.StatusOK}, nil
		}),
	}
	host := dataPlaneHostAtGeneration(t, id, 1, &dataPlaneRegistrarDouble{routes: []pluginapi.DataPlaneRoute{route}})
	host.RegisterDataPlaneRoutes(context.Background(), nil)

	// The runtime is replaced but the route table has not been rebuilt yet.
	host.mu.Lock()
	host.loaded[id].runtimeGeneration++
	host.mu.Unlock()
	if served := host.ServeDataPlaneHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/kimi/tools", nil)); served {
		t.Fatal("ServeDataPlaneHTTP() = true for a route of a retired runtime, want false until it is re-registered")
	}
	if calls != 0 {
		t.Fatalf("plugin calls = %d, want 0", calls)
	}
}

// dataPlaneReloadingRegistrar is hot-reloaded while registering and still returns its routes.
type dataPlaneReloadingRegistrar struct {
	host   *Host
	id     string
	routes []pluginapi.DataPlaneRoute
}

func (r *dataPlaneReloadingRegistrar) RegisterDataPlane(context.Context, pluginapi.DataPlaneRegistrationRequest) (pluginapi.DataPlaneRegistrationResponse, error) {
	r.host.mu.Lock()
	r.host.loaded[r.id].runtimeGeneration++
	r.host.mu.Unlock()
	return pluginapi.DataPlaneRegistrationResponse{Routes: r.routes}, nil
}

func TestDataPlaneRoutesOfAReplacedRuntimeAreNotPublished(t *testing.T) {
	const id = "kimi-tools"
	registrar := &dataPlaneReloadingRegistrar{id: id, routes: []pluginapi.DataPlaneRoute{dataPlaneTestRoute(http.MethodPost, "/v1/kimi/tools")}}
	host := dataPlaneHostAtGeneration(t, id, 1, registrar)
	registrar.host = host
	host.RegisterDataPlaneRoutes(context.Background(), nil)

	// The runtime was replaced during registration, so the routes it returned are not
	// published: a generation captured after the registrar ran would have matched the
	// replacement and let them through.
	if len(dataPlaneRoutesForTest(host)) != 0 {
		t.Fatal("a route from a retired runtime was published")
	}
}

// dataPlaneBlockingRegistrar blocks its first call until released and then returns its first
// route set; later calls return at once with the second one.
type dataPlaneBlockingRegistrar struct {
	calls   atomic.Int32
	started chan struct{}
	release chan struct{}
	first   []pluginapi.DataPlaneRoute
	second  []pluginapi.DataPlaneRoute
}

func (r *dataPlaneBlockingRegistrar) RegisterDataPlane(context.Context, pluginapi.DataPlaneRegistrationRequest) (pluginapi.DataPlaneRegistrationResponse, error) {
	if r.calls.Add(1) == 1 {
		close(r.started)
		<-r.release
		return pluginapi.DataPlaneRegistrationResponse{Routes: r.first}, nil
	}
	return pluginapi.DataPlaneRegistrationResponse{Routes: r.second}, nil
}

func newDataPlaneBlockingRegistrar() *dataPlaneBlockingRegistrar {
	return &dataPlaneBlockingRegistrar{
		started: make(chan struct{}),
		release: make(chan struct{}),
		first:   []pluginapi.DataPlaneRoute{dataPlaneTestRoute(http.MethodPost, "/v1/kimi/first")},
		second:  []pluginapi.DataPlaneRoute{dataPlaneTestRoute(http.MethodPost, "/v1/kimi/second")},
	}
}

func TestDataPlaneRouteRebuildsPublishInOrder(t *testing.T) {
	registrar := newDataPlaneBlockingRegistrar()
	host := newDataPlaneHostForTest("kimi-tools", 5, registrar)
	done := make(chan struct{})
	go func() {
		defer close(done)
		host.RegisterDataPlaneRoutes(context.Background(), nil)
	}()
	<-registrar.started
	// A newer rebuild runs and finishes while the older registrar call is still blocked.
	host.RegisterDataPlaneRoutes(context.Background(), nil)
	close(registrar.release)
	<-done

	routes := dataPlaneRoutesForTest(host)
	if _, ok := routes[dataPlaneRouteKey(http.MethodPost, "/v1/kimi/second")]; !ok {
		t.Fatal("the newer rebuild's route is missing: the older rebuild published over it")
	}
	if _, ok := routes[dataPlaneRouteKey(http.MethodPost, "/v1/kimi/first")]; ok {
		t.Fatal("a route from the older rebuild was published after the newer one")
	}
}

func TestDataPlaneRouteRebuildIsDroppedWhenPluginsChangeMeanwhile(t *testing.T) {
	registrar := newDataPlaneBlockingRegistrar()
	host := newDataPlaneHostForTest("kimi-tools", 5, registrar)
	done := make(chan struct{})
	go func() {
		defer close(done)
		host.RegisterDataPlaneRoutes(context.Background(), nil)
	}()
	<-registrar.started
	// A plugin load, reload or unload advances the lifecycle while the registrar is blocked.
	host.mu.Lock()
	host.advancePluginLifecycleLocked()
	host.mu.Unlock()
	close(registrar.release)
	<-done

	if len(dataPlaneRoutesForTest(host)) != 0 {
		t.Fatal("a rebuild that overlapped a plugin change published its routes")
	}
}

func TestDataPlaneRouteOfARetiredRuntimeIsNotAdvertised(t *testing.T) {
	const id = "kimi-tools"
	host := dataPlaneHostAtGeneration(t, id, 1, &dataPlaneRegistrarDouble{routes: []pluginapi.DataPlaneRoute{dataPlaneTestRoute(http.MethodPost, "/v1/kimi/tools")}})
	host.RegisterDataPlaneRoutes(context.Background(), nil)
	if !host.HasDataPlaneRoute(http.MethodPost, "/v1/kimi/tools") {
		t.Fatal("route not advertised before the runtime was replaced")
	}

	host.mu.Lock()
	host.loaded[id].runtimeGeneration++
	host.mu.Unlock()
	// Advertising a route that will then be refused makes callers authenticate first and get 404 after.
	if host.HasDataPlaneRoute(http.MethodPost, "/v1/kimi/tools") {
		t.Fatal("a route of a retired runtime is still advertised")
	}
}

func TestDataPlaneRouteRebuildSurvivesConcurrentManagementRefresh(t *testing.T) {
	registrar := newDataPlaneBlockingRegistrar()
	host := newDataPlaneHostForTest("kimi-tools", 5, registrar)
	done := make(chan struct{})
	go func() {
		defer close(done)
		host.RegisterDataPlaneRoutes(context.Background(), nil)
	}()
	<-registrar.started
	// Management routes are refreshed while the data-plane registrar is still blocked. That is
	// not a change to the plugin set and must not discard the data-plane rebuild.
	host.UpdateReservedManagementRoutes(nil)
	host.RegisterManagementRoutes(context.Background(), nil)
	close(registrar.release)
	<-done

	if _, ok := dataPlaneRoutesForTest(host)[dataPlaneRouteKey(http.MethodPost, "/v1/kimi/first")]; !ok {
		t.Fatal("a concurrent management-route refresh discarded the data-plane rebuild")
	}
}
