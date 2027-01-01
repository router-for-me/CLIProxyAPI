package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api/handlers/management"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type v8TestManagementPlugin struct {
	routes []pluginapi.ManagementRoute
}

func (p *v8TestManagementPlugin) RegisterManagement(context.Context, pluginapi.ManagementRegistrationRequest) (pluginapi.ManagementRegistrationResponse, error) {
	return pluginapi.ManagementRegistrationResponse{Routes: p.routes}, nil
}

type v8TestManagementHandlerFunc func(context.Context, pluginapi.ManagementRequest) (pluginapi.ManagementResponse, error)

func (f v8TestManagementHandlerFunc) HandleManagement(ctx context.Context, req pluginapi.ManagementRequest) (pluginapi.ManagementResponse, error) {
	return f(ctx, req)
}

type v8TestOAuthProvider struct {
	id    string
	calls *atomic.Int32
}

func (p v8TestOAuthProvider) Identifier() string { return p.id }

func (p v8TestOAuthProvider) StartLogin(context.Context, pluginapi.AuthLoginStartRequest) (pluginapi.AuthLoginStartResponse, error) {
	if p.calls != nil {
		p.calls.Add(1)
	}
	return pluginapi.AuthLoginStartResponse{URL: "https://example.invalid/login", State: "state-123"}, nil
}

func (p v8TestOAuthProvider) ParseAuth(context.Context, pluginapi.AuthParseRequest) (pluginapi.AuthParseResponse, error) {
	return pluginapi.AuthParseResponse{}, nil
}

func (p v8TestOAuthProvider) PollLogin(context.Context, pluginapi.AuthLoginPollRequest) (pluginapi.AuthLoginPollResponse, error) {
	return pluginapi.AuthLoginPollResponse{}, nil
}

func (p v8TestOAuthProvider) RefreshAuth(context.Context, pluginapi.AuthRefreshRequest) (pluginapi.AuthRefreshResponse, error) {
	return pluginapi.AuthRefreshResponse{}, nil
}

func TestV0OnlyServesPluginRoutes(t *testing.T) {
	t.Setenv("MANAGEMENT_PASSWORD", "test-password")
	host := pluginhost.New()
	reply := v8TestManagementHandlerFunc(func(_ context.Context, req pluginapi.ManagementRequest) (pluginapi.ManagementResponse, error) {
		return pluginapi.ManagementResponse{StatusCode: http.StatusOK, Body: []byte(req.Path)}, nil
	})
	host.RegisterPluginForTest("example", pluginapi.Plugin{
		SchemaVersion: pluginabi.SchemaVersionRawManagementResponse,
		Capabilities: pluginapi.Capabilities{
			ManagementAPI: &v8TestManagementPlugin{routes: []pluginapi.ManagementRoute{
				{Method: http.MethodGet, Path: "/example/status", Handler: reply},
				{Method: http.MethodGet, Path: "/page", Menu: "Page", Handler: reply},
				{Method: http.MethodGet, Path: "/config", Handler: reply},
				{Method: http.MethodGet, Path: "/model-definitions/example", Handler: reply},
			}},
			AuthProvider: v8TestOAuthProvider{id: "customoauth"},
		},
	})
	s := newTestServerWithOptions(t, WithPluginHost(host))
	s.cfg.Port = 8317
	s.mgmt.SetConfig(s.cfg)

	want := map[string]bool{
		"GET /v0/management/plugins":                   true,
		"DELETE /v0/management/plugins/:id":            true,
		"PATCH /v0/management/plugins/:id/enabled":     true,
		"GET /v0/management/plugins/:id/config":        true,
		"PUT /v0/management/plugins/:id/config":        true,
		"PATCH /v0/management/plugins/:id/config":      true,
		"GET /v0/management/plugins/:id/quota":         true,
		"POST /v0/management/plugins/:id/quota":        true,
		"DELETE /v0/management/plugins/:id/quota":      true,
		"POST /v0/management/plugins/:id/quota/reset":  true,
		"GET /v0/management/plugin-store":              true,
		"POST /v0/management/plugin-store/:id/install": true,
	}
	for _, route := range s.engine.Routes() {
		if strings.HasPrefix(route.Path, "/v0/") {
			key := route.Method + " " + route.Path
			if !want[key] {
				t.Errorf("unexpected v0 route: %s", key)
			}
			delete(want, key)
		}
	}
	for key := range want {
		t.Errorf("missing plugin route: %s", key)
	}

	request := func(method, path string, authorized bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		req.RemoteAddr = "127.0.0.1:1234"
		if authorized {
			req.Header.Set("Authorization", "Bearer test-password")
		}
		rec := httptest.NewRecorder()
		s.engine.ServeHTTP(rec, req)
		return rec
	}
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/v0/management/config"},
		{http.MethodPut, "/v0/management/config.yaml"},
		{http.MethodPatch, "/v0/management/debug"},
		{http.MethodDelete, "/v0/management/api-keys"},
		{http.MethodGet, "/v0/management/model-definitions/example"},
		{http.MethodPost, "/v0/management/auth-files"},
		{http.MethodGet, "/v0/management/codex-auth-url"},
		{http.MethodGet, "/v0/management/oauth-callback"},
		{http.MethodPost, "/v0/management/oauth-callback"},
		{http.MethodPost, "/v0/management/api-call"},
		{http.MethodGet, "/v0/management/quota/providers"},
		{http.MethodPost, "/v0/management/quota/fetch"},
		{http.MethodPost, "/v0/management/quota/reset"},
	} {
		for _, authorized := range []bool{false, true} {
			rec := request(tc.method, tc.path, authorized)
			if rec.Code != http.StatusNotFound {
				t.Errorf("%s %s authorized=%t: got %d, want 404", tc.method, tc.path, authorized, rec.Code)
			}
		}
	}
	for _, path := range []string{"/v0/management/example/status", "/v0/management/customoauth-auth-url"} {
		if rec := request(http.MethodGet, path, false); rec.Code != http.StatusUnauthorized {
			t.Errorf("unauthenticated GET %s: got %d, want 401", path, rec.Code)
		}
	}
	for _, tc := range []struct {
		path       string
		authorized bool
	}{
		{"/v0/management/example/status", true},
		{"/v0/resource/plugins/example/page", false},
	} {
		rec := request(http.MethodGet, tc.path, tc.authorized)
		if rec.Code != http.StatusOK || rec.Body.String() != tc.path {
			t.Errorf("GET %s: got %d %q", tc.path, rec.Code, rec.Body.String())
		}
	}

	login := request(http.MethodGet, "/v0/management/customoauth-auth-url", true)
	state := ojson.GetBytes(login.Body.Bytes(), "state").String()
	if login.Code != http.StatusOK || state == "" {
		t.Fatalf("plugin login: got %d %s", login.Code, login.Body)
	}
	defer management.CancelOAuthSession(state)
	callback := request(http.MethodGet, "/v8/management/oauth/callback?state="+state+"&code=test-code", false)
	if callback.Code != http.StatusOK {
		t.Fatalf("plugin callback: got %d %s", callback.Code, callback.Body)
	}
}

func TestManagementV8PluginRoutesMetadataAndScopedInvocation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	rawCfg := fmt.Sprintf("remote-management: {secret-key: test-password}\nplugins:\n  enabled: true\n  dir: %q\n  configs:\n    alpha: {enabled: true, priority: 10}\n    beta: {enabled: true, priority: 5}\n    store: {enabled: true, priority: 4}\n    alpha..beta: {enabled: true, priority: 3}\n    unregistered-only: {enabled: true}\n", filepath.ToSlash(dir))
	if errWrite := os.WriteFile(cfgPath, []byte(rawCfg), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	cfg, errLoad := config.LoadConfig(cfgPath)
	if errLoad != nil {
		t.Fatal(errLoad)
	}

	var alphaCalls atomic.Int32
	var betaCalls atomic.Int32
	var storePluginCalls atomic.Int32
	var dotdotPluginCalls atomic.Int32
	var authURLPluginCalls atomic.Int32
	var oauthCalls atomic.Int32

	host := pluginhost.New()
	host.RegisterPluginWithPriorityForTest("alpha", 10, pluginapi.Plugin{
		SchemaVersion: pluginabi.SchemaVersionRawManagementResponse,
		Capabilities: pluginapi.Capabilities{
			AuthProvider: v8TestOAuthProvider{id: "customoauth", calls: &oauthCalls},
			ManagementAPI: &v8TestManagementPlugin{
				routes: []pluginapi.ManagementRoute{
					{
						Method: http.MethodPost,
						Path:   "/example/checkin",
						Handler: v8TestManagementHandlerFunc(func(_ context.Context, req pluginapi.ManagementRequest) (pluginapi.ManagementResponse, error) {
							alphaCalls.Add(1)
							return pluginapi.ManagementResponse{
								StatusCode: http.StatusCreated,
								Headers: http.Header{
									"Content-Type":  []string{"application/json"},
									"X-Echo-Path":   []string{req.Path},
									"X-Echo-Query":  []string{req.Query.Get("mode")},
									"X-Echo-Custom": []string{req.Headers.Get("X-Custom-Client")},
									"X-Has-Gen-Hdr": []string{strconv.FormatBool(req.Headers.Get("X-CPA-Plugin-Generation") != "")},
									"X-Has-SHA-Hdr": []string{strconv.FormatBool(req.Headers.Get("X-CPA-Plugin-SHA256") != "")},
								},
								Body: req.Body,
							}, nil
						}),
					},
					{
						Method: http.MethodGet,
						Path:   "/example/status",
						Handler: v8TestManagementHandlerFunc(func(_ context.Context, _ pluginapi.ManagementRequest) (pluginapi.ManagementResponse, error) {
							alphaCalls.Add(1)
							return pluginapi.ManagementResponse{
								StatusCode: http.StatusOK,
								Headers:    http.Header{"Content-Type": []string{"application/json"}},
								Body:       []byte(`{"owner":"alpha"}`),
							}, nil
						}),
					},
					{
						// Retired core routes must stay out of the v8 plugin list and scoped dispatcher.
						Method: http.MethodGet,
						Path:   "/config",
						Handler: v8TestManagementHandlerFunc(func(_ context.Context, _ pluginapi.ManagementRequest) (pluginapi.ManagementResponse, error) {
							t.Error("plugin received a retired configuration request")
							return pluginapi.ManagementResponse{}, nil
						}),
					},
					{
						// Conflicts with parameterized core route PUT /v0/management/plugins/:id/config and must be excluded.
						Method: http.MethodPut,
						Path:   "/plugins/beta/config",
						Handler: v8TestManagementHandlerFunc(func(_ context.Context, _ pluginapi.ManagementRequest) (pluginapi.ManagementResponse, error) {
							alphaCalls.Add(1)
							return pluginapi.ManagementResponse{StatusCode: http.StatusOK, Body: []byte("shadowed")}, nil
						}),
					},
					{
						// Dynamic <provider>-auth-url path must be excluded from v8 metadata and rejected by scoped invocation.
						Method: http.MethodGet,
						Path:   "/customoauth-auth-url",
						Handler: v8TestManagementHandlerFunc(func(_ context.Context, _ pluginapi.ManagementRequest) (pluginapi.ManagementResponse, error) {
							authURLPluginCalls.Add(1)
							return pluginapi.ManagementResponse{StatusCode: http.StatusOK, Body: []byte("shadow-oauth")}, nil
						}),
					},
					{
						Method: http.MethodGet,
						Path:   "/example/panic",
						Handler: v8TestManagementHandlerFunc(func(_ context.Context, _ pluginapi.ManagementRequest) (pluginapi.ManagementResponse, error) {
							panic("boom")
						}),
					},
				},
			},
		},
	})
	host.RegisterPluginWithPriorityForTest("beta", 5, pluginapi.Plugin{
		SchemaVersion: pluginabi.SchemaVersionRawManagementResponse,
		Capabilities: pluginapi.Capabilities{
			ManagementAPI: &v8TestManagementPlugin{
				routes: []pluginapi.ManagementRoute{
					{
						// Lower-priority duplicate of alpha's route: skipped in favor of alpha.
						Method: http.MethodGet,
						Path:   "/example/status",
						Handler: v8TestManagementHandlerFunc(func(_ context.Context, _ pluginapi.ManagementRequest) (pluginapi.ManagementResponse, error) {
							betaCalls.Add(1)
							return pluginapi.ManagementResponse{StatusCode: http.StatusOK, Body: []byte("beta-dup")}, nil
						}),
					},
					{
						Method: http.MethodGet,
						Path:   "/beta/only",
						Handler: v8TestManagementHandlerFunc(func(_ context.Context, _ pluginapi.ManagementRequest) (pluginapi.ManagementResponse, error) {
							betaCalls.Add(1)
							return pluginapi.ManagementResponse{StatusCode: http.StatusOK, Body: []byte("beta-ok")}, nil
						}),
					},
				},
			},
		},
	})

	host.RegisterPluginWithPriorityForTest("store", 4, pluginapi.Plugin{
		SchemaVersion: pluginabi.SchemaVersionRawManagementResponse,
		Capabilities: pluginapi.Capabilities{
			ManagementAPI: &v8TestManagementPlugin{
				routes: []pluginapi.ManagementRoute{
					{
						Method: http.MethodPost,
						Path:   "/install",
						Handler: v8TestManagementHandlerFunc(func(_ context.Context, _ pluginapi.ManagementRequest) (pluginapi.ManagementResponse, error) {
							storePluginCalls.Add(1)
							return pluginapi.ManagementResponse{StatusCode: http.StatusOK, Body: []byte("store-plugin-install")}, nil
						}),
					},
				},
			},
		},
	})
	host.RegisterPluginWithPriorityForTest("alpha..beta", 3, pluginapi.Plugin{
		SchemaVersion: pluginabi.SchemaVersionRawManagementResponse,
		Capabilities: pluginapi.Capabilities{
			ManagementAPI: &v8TestManagementPlugin{
				routes: []pluginapi.ManagementRoute{
					{
						Method: http.MethodGet,
						Path:   "/dotdot/status",
						Handler: v8TestManagementHandlerFunc(func(_ context.Context, _ pluginapi.ManagementRequest) (pluginapi.ManagementResponse, error) {
							dotdotPluginCalls.Add(1)
							return pluginapi.ManagementResponse{StatusCode: http.StatusOK, Body: []byte("dotdot-ok")}, nil
						}),
					},
				},
			},
		},
	})

	alphaSHA := strings.Repeat("a", 64)
	host.SetPluginArtifactSHA256ForTest("alpha", alphaSHA)

	h := management.NewHandler(cfg, cfgPath, nil)
	h.SetLocalPassword("test-password")
	h.SetPluginHost(host)

	s := &Server{cfg: cfg, engine: gin.New(), mgmt: h, pluginHost: host}
	s.managementRoutesEnabled.Store(true)
	s.registerManagementRoutes()
	s.refreshPluginManagementRoutes()
	s.engine.NoRoute(s.pluginManagementNoRoute)

	doReq := func(method, target string, body string, headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:1234"
		req.Header.Set("Authorization", "Bearer test-password")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		s.engine.ServeHTTP(rec, req)
		return rec
	}

	// 1. GET /v8/management/plugins returns fused, runtime_generation, and deterministic management_routes.
	v8Rec := doReq(http.MethodGet, "/v8/management/plugins", "", nil)
	if v8Rec.Code != http.StatusOK {
		t.Fatalf("GET /v8/management/plugins status = %d body = %s", v8Rec.Code, v8Rec.Body.String())
	}
	v8ByID := map[string]ojson.Result{}
	for _, item := range ojson.Parse(v8Rec.Body.String()).Get("plugins").Array() {
		v8ByID[item.Get("id").String()] = item
	}
	alphaEntry := v8ByID["alpha"]
	if !alphaEntry.Get("fused").Exists() || alphaEntry.Get("fused").Bool() {
		t.Fatalf("alpha fused = %s, want false; entry=%s", alphaEntry.Get("fused").Raw, alphaEntry.Raw)
	}
	alphaGen := alphaEntry.Get("runtime_generation").Uint()
	if !alphaEntry.Get("runtime_generation").Exists() || alphaGen == 0 {
		t.Fatalf("alpha runtime_generation = %s, want positive uint; entry=%s", alphaEntry.Get("runtime_generation").Raw, alphaEntry.Raw)
	}
	if gotSHA := alphaEntry.Get("artifact_sha256").String(); gotSHA != alphaSHA || len(gotSHA) != 64 {
		t.Fatalf("alpha artifact_sha256 = %q, want %q; entry=%s", gotSHA, alphaSHA, alphaEntry.Raw)
	}
	alphaRoutes := alphaEntry.Get("management_routes")
	if !alphaRoutes.Exists() || !alphaRoutes.IsArray() || len(alphaRoutes.Array()) != 3 {
		t.Fatalf("alpha management_routes = %s, want 3 sorted non-reserved routes", alphaRoutes.Raw)
	}
	wantAlphaRoutes := [][2]string{
		{http.MethodPost, "/v0/management/example/checkin"},
		{http.MethodGet, "/v0/management/example/panic"},
		{http.MethodGet, "/v0/management/example/status"},
	}
	for i, want := range wantAlphaRoutes {
		gotMethod := alphaRoutes.Array()[i].Get("method").String()
		gotPath := alphaRoutes.Array()[i].Get("path").String()
		if gotMethod != want[0] || gotPath != want[1] {
			t.Fatalf("alpha management_routes[%d] = (%s, %s), want (%s, %s)", i, gotMethod, gotPath, want[0], want[1])
		}
	}

	// Unregistered plugin must not advertise executable routes or runtime metadata.
	unregEntry := v8ByID["unregistered-only"]
	for _, field := range []string{"fused", "artifact_sha256", "runtime_generation", "management_routes"} {
		if unregEntry.Get(field).Exists() {
			t.Fatalf("unregistered plugin exposed %s = %s", field, unregEntry.Get(field).Raw)
		}
	}

	// 2. GET /v0/management/plugins remains strictly frozen.
	v0Rec := doReq(http.MethodGet, "/v0/management/plugins", "", nil)
	if v0Rec.Code != http.StatusOK {
		t.Fatalf("GET /v0/management/plugins status = %d body = %s", v0Rec.Code, v0Rec.Body.String())
	}
	for _, item := range ojson.Parse(v0Rec.Body.String()).Get("plugins").Array() {
		for _, field := range []string{"fused", "artifact_sha256", "runtime_generation", "management_routes"} {
			if item.Get(field).Exists() {
				t.Fatalf("deprecated v0 plugin %s exposed %s = %s", item.Get("id").String(), field, item.Get(field).Raw)
			}
		}
	}

	// 3. Valid plugin-scoped invocation succeeds with identical semantics to direct dispatch.
	genHdr := strconv.FormatUint(alphaGen, 10)
	invokeRec := doReq(http.MethodPost, "/v8/management/plugin-routes/alpha/example/checkin?mode=strict", `{"ok":true}`, map[string]string{
		"X-CPA-Plugin-Generation": genHdr,
		"X-CPA-Plugin-SHA256":     alphaSHA,
		"X-Custom-Client":         "cpamp",
	})
	if invokeRec.Code != http.StatusCreated {
		t.Fatalf("scoped POST status = %d, want 201; body=%s", invokeRec.Code, invokeRec.Body.String())
	}
	if invokeRec.Body.String() != `{"ok":true}` {
		t.Fatalf("scoped POST body = %q, want %q", invokeRec.Body.String(), `{"ok":true}`)
	}
	if got := invokeRec.Header().Get("X-Echo-Path"); got != "/v0/management/example/checkin" {
		t.Fatalf("X-Echo-Path = %q, want /v0/management/example/checkin", got)
	}
	if got := invokeRec.Header().Get("X-Echo-Query"); got != "strict" {
		t.Fatalf("X-Echo-Query = %q, want strict", got)
	}
	if got := invokeRec.Header().Get("X-Echo-Custom"); got != "cpamp" {
		t.Fatalf("X-Echo-Custom = %q, want cpamp", got)
	}
	if got := invokeRec.Header().Get("X-Has-Gen-Hdr"); got != "false" {
		t.Fatalf("X-Has-Gen-Hdr = %q, want false (assertion header stripped)", got)
	}
	if got := invokeRec.Header().Get("X-Has-SHA-Hdr"); got != "false" {
		t.Fatalf("X-Has-SHA-Hdr = %q, want false (sha256 assertion header stripped)", got)
	}

	// 3b. Plugin ID "store" + subpath "/install" must hit the plugin handler and never collide with core POST /plugins/store/:id/install.
	storeGenHdr := strconv.FormatUint(v8ByID["store"].Get("runtime_generation").Uint(), 10)
	storeInvokeRec := doReq(http.MethodPost, "/v8/management/plugin-routes/store/install", `{}`, map[string]string{
		"X-CPA-Plugin-Generation": storeGenHdr,
	})
	if storeInvokeRec.Code != http.StatusOK || storeInvokeRec.Body.String() != "store-plugin-install" || storePluginCalls.Load() != 1 {
		t.Fatalf("store plugin scoped POST = %d %q calls=%d, want 200 store-plugin-install calls=1", storeInvokeRec.Code, storeInvokeRec.Body.String(), storePluginCalls.Load())
	}

	// 3c. Valid plugin ID containing ".." (alpha..beta) works for canonical subpaths, while ".." inside subpath is rejected.
	dotdotGenHdr := strconv.FormatUint(v8ByID["alpha..beta"].Get("runtime_generation").Uint(), 10)
	dotdotRec := doReq(http.MethodGet, "/v8/management/plugin-routes/alpha..beta/dotdot/status", "", map[string]string{
		"X-CPA-Plugin-Generation": dotdotGenHdr,
	})
	if dotdotRec.Code != http.StatusOK || dotdotRec.Body.String() != "dotdot-ok" || dotdotPluginCalls.Load() != 1 {
		t.Fatalf("alpha..beta scoped GET = %d %q calls=%d, want 200 dotdot-ok calls=1", dotdotRec.Code, dotdotRec.Body.String(), dotdotPluginCalls.Load())
	}
	dotdotTraversalRec := doReq(http.MethodGet, "/v8/management/plugin-routes/alpha..beta/dotdot/../secret", "", map[string]string{
		"X-CPA-Plugin-Generation": dotdotGenHdr,
	})
	if dotdotTraversalRec.Code != http.StatusBadRequest || ojson.Parse(dotdotTraversalRec.Body.String()).Get("error").String() != "invalid_plugin_route_path" {
		t.Fatalf("alpha..beta subpath traversal = %d %s, want 400 invalid_plugin_route_path", dotdotTraversalRec.Code, dotdotTraversalRec.Body.String())
	}

	// 4. Owner mismatch returns 409 plugin_route_owner_mismatch with zero handler execution.
	beforeBeta := betaCalls.Load()
	ownerMismatchRec := doReq(http.MethodGet, "/v8/management/plugin-routes/alpha/beta/only", "", map[string]string{
		"X-CPA-Plugin-Generation": genHdr,
	})
	if ownerMismatchRec.Code != http.StatusConflict || ojson.Parse(ownerMismatchRec.Body.String()).Get("error").String() != "plugin_route_owner_mismatch" {
		t.Fatalf("owner mismatch = %d %s, want 409 plugin_route_owner_mismatch", ownerMismatchRec.Code, ownerMismatchRec.Body.String())
	}
	if betaCalls.Load() != beforeBeta {
		t.Fatal("beta handler executed on owner mismatch")
	}

	// 5. Stale generation returns 409 plugin_generation_mismatch with zero handler execution.
	beforeAlpha := alphaCalls.Load()
	staleGenRec := doReq(http.MethodGet, "/v8/management/plugin-routes/alpha/example/status", "", map[string]string{
		"X-CPA-Plugin-Generation": strconv.FormatUint(alphaGen+99, 10),
	})
	if staleGenRec.Code != http.StatusConflict || ojson.Parse(staleGenRec.Body.String()).Get("error").String() != "plugin_generation_mismatch" {
		t.Fatalf("stale generation = %d %s, want 409 plugin_generation_mismatch", staleGenRec.Code, staleGenRec.Body.String())
	}
	if alphaCalls.Load() != beforeAlpha {
		t.Fatal("alpha handler executed on stale generation")
	}

	// 5b. Artifact SHA-256 mismatch returns 409 plugin_artifact_mismatch with zero handler execution.
	badSHARec := doReq(http.MethodGet, "/v8/management/plugin-routes/alpha/example/status", "", map[string]string{
		"X-CPA-Plugin-Generation": genHdr,
		"X-CPA-Plugin-SHA256":     strings.Repeat("b", 64),
	})
	if badSHARec.Code != http.StatusConflict || ojson.Parse(badSHARec.Body.String()).Get("error").String() != "plugin_artifact_mismatch" {
		t.Fatalf("sha256 mismatch = %d %s, want 409 plugin_artifact_mismatch", badSHARec.Code, badSHARec.Body.String())
	}
	if alphaCalls.Load() != beforeAlpha {
		t.Fatal("alpha handler executed on sha256 mismatch")
	}

	// 5c. Missing/invalid/duplicate headers, trailing slash, percent-encoded smuggling, and unknown method/route fail closed.
	missingGenRec := doReq(http.MethodGet, "/v8/management/plugin-routes/alpha/example/status", "", nil)
	if missingGenRec.Code != http.StatusBadRequest {
		t.Fatalf("missing generation header = %d %s, want 400", missingGenRec.Code, missingGenRec.Body.String())
	}
	for _, badGen := range []string{"0", "abc", "18446744073709551616"} {
		recBadGen := doReq(http.MethodGet, "/v8/management/plugin-routes/alpha/example/status", "", map[string]string{
			"X-CPA-Plugin-Generation": badGen,
		})
		if recBadGen.Code != http.StatusBadRequest || ojson.Parse(recBadGen.Body.String()).Get("error").String() != "invalid_plugin_generation" {
			t.Fatalf("bad generation %q = %d %s, want 400 invalid_plugin_generation", badGen, recBadGen.Code, recBadGen.Body.String())
		}
	}
	dupGenReq := httptest.NewRequest(http.MethodGet, "/v8/management/plugin-routes/alpha/example/status", nil)
	dupGenReq.RemoteAddr = "127.0.0.1:1234"
	dupGenReq.Header.Set("Authorization", "Bearer test-password")
	dupGenReq.Header.Add("X-CPA-Plugin-Generation", genHdr)
	dupGenReq.Header.Add("X-CPA-Plugin-Generation", genHdr)
	dupGenRec := httptest.NewRecorder()
	s.engine.ServeHTTP(dupGenRec, dupGenReq)
	if dupGenRec.Code != http.StatusBadRequest || ojson.Parse(dupGenRec.Body.String()).Get("error").String() != "invalid_plugin_generation" {
		t.Fatalf("duplicate generation header = %d %s, want 400 invalid_plugin_generation", dupGenRec.Code, dupGenRec.Body.String())
	}

	for _, badSHA := range []string{"", "not-a-sha", strings.Repeat("z", 64)} {
		recMalformedSHA := doReq(http.MethodGet, "/v8/management/plugin-routes/alpha/example/status", "", map[string]string{
			"X-CPA-Plugin-Generation": genHdr,
			"X-CPA-Plugin-SHA256":     badSHA,
		})
		if recMalformedSHA.Code != http.StatusBadRequest || ojson.Parse(recMalformedSHA.Body.String()).Get("error").String() != "invalid_plugin_sha256" {
			t.Fatalf("malformed sha256 %q = %d %s, want 400 invalid_plugin_sha256", badSHA, recMalformedSHA.Code, recMalformedSHA.Body.String())
		}
	}
	dupSHAReq := httptest.NewRequest(http.MethodGet, "/v8/management/plugin-routes/alpha/example/status", nil)
	dupSHAReq.RemoteAddr = "127.0.0.1:1234"
	dupSHAReq.Header.Set("Authorization", "Bearer test-password")
	dupSHAReq.Header.Set("X-CPA-Plugin-Generation", genHdr)
	dupSHAReq.Header.Add("X-CPA-Plugin-SHA256", alphaSHA)
	dupSHAReq.Header.Add("X-CPA-Plugin-SHA256", alphaSHA)
	dupSHARec := httptest.NewRecorder()
	s.engine.ServeHTTP(dupSHARec, dupSHAReq)
	if dupSHARec.Code != http.StatusBadRequest || ojson.Parse(dupSHARec.Body.String()).Get("error").String() != "invalid_plugin_sha256" {
		t.Fatalf("duplicate sha256 header = %d %s, want 400 invalid_plugin_sha256", dupSHARec.Code, dupSHARec.Body.String())
	}

	trailingSlashRec := doReq(http.MethodGet, "/v8/management/plugin-routes/alpha/example/status/", "", map[string]string{
		"X-CPA-Plugin-Generation": genHdr,
	})
	if trailingSlashRec.Code != http.StatusBadRequest || ojson.Parse(trailingSlashRec.Body.String()).Get("error").String() != "invalid_plugin_route_path" {
		t.Fatalf("trailing slash = %d %s, want 400 invalid_plugin_route_path", trailingSlashRec.Code, trailingSlashRec.Body.String())
	}
	encodedRec := doReq(http.MethodGet, "/v8/management/plugin-routes/alpha/ex%61mple/status", "", map[string]string{
		"X-CPA-Plugin-Generation": genHdr,
	})
	if encodedRec.Code != http.StatusBadRequest || ojson.Parse(encodedRec.Body.String()).Get("error").String() != "invalid_plugin_route_path" {
		t.Fatalf("percent-encoded path = %d %s, want 400 invalid_plugin_route_path", encodedRec.Code, encodedRec.Body.String())
	}
	wrongMethodRec := doReq(http.MethodDelete, "/v8/management/plugin-routes/alpha/example/status", "", map[string]string{
		"X-CPA-Plugin-Generation": genHdr,
	})
	if wrongMethodRec.Code != http.StatusNotFound || ojson.Parse(wrongMethodRec.Body.String()).Get("error").String() != "plugin_route_not_found" {
		t.Fatalf("wrong method = %d %s, want 404 plugin_route_not_found", wrongMethodRec.Code, wrongMethodRec.Body.String())
	}
	if alphaCalls.Load() != beforeAlpha {
		t.Fatal("alpha handler executed on rejected request")
	}

	// 6. Core /v0/management/* routes and <provider>-auth-url (even when explicitly declared by a plugin) must never be reached.
	for _, forbidden := range []struct {
		method string
		target string
	}{
		{http.MethodGet, "/v8/management/plugin-routes/alpha/config"},
		{http.MethodPut, "/v8/management/plugin-routes/alpha/plugins/beta/config"},
		{http.MethodDelete, "/v8/management/plugin-routes/alpha/plugins/beta"},
		{http.MethodGet, "/v8/management/plugin-routes/alpha/anthropic-auth-url"},
		{http.MethodGet, "/v8/management/plugin-routes/alpha/customoauth-auth-url"},
	} {
		rec := doReq(forbidden.method, forbidden.target, `{}`, map[string]string{
			"X-CPA-Plugin-Generation": genHdr,
		})
		if rec.Code != http.StatusNotFound && rec.Code != http.StatusConflict {
			t.Fatalf("%s %s status = %d body = %s, want 404 or 409", forbidden.method, forbidden.target, rec.Code, rec.Body.String())
		}
	}
	if oauthCalls.Load() != 0 {
		t.Fatalf("ServePluginAuthURL / StartLogin called %d times, want 0", oauthCalls.Load())
	}
	// 6a. Raw Unicode whitespace (e.g. U+00A0) must never bypass canonicalization or <provider>-auth-url reservation.
	for _, nbspTarget := range []string{
		"/v8/management/plugin-routes/alpha/customoauth-auth-url\u00a0",
		"/v8/management/plugin-routes/alpha/customoauth\u00a0-auth-url",
		"/v8/management/plugin-routes/alpha/example/status\u00a0",
	} {
		recNBSP := doReq(http.MethodGet, nbspTarget, "", map[string]string{
			"X-CPA-Plugin-Generation": genHdr,
		})
		if recNBSP.Code != http.StatusBadRequest || ojson.Parse(recNBSP.Body.String()).Get("error").String() != "invalid_plugin_route_path" {
			t.Fatalf("unicode whitespace target %q = %d %s, want 400 invalid_plugin_route_path", nbspTarget, recNBSP.Code, recNBSP.Body.String())
		}
	}
	if authURLPluginCalls.Load() != 0 {
		t.Fatalf("plugin handler for /customoauth-auth-url called %d times, want 0", authURLPluginCalls.Load())
	}

	// 6b. Config-disable transition window: plugin disabled in config before host unloads must advertise empty routes and reject scoped calls.
	disabledFlag := false
	disabledCfg := *cfg
	disabledCfg.Plugins.Configs = make(map[string]config.PluginInstanceConfig, len(cfg.Plugins.Configs))
	for k, v := range cfg.Plugins.Configs {
		disabledCfg.Plugins.Configs[k] = v
	}
	disabledCfg.Plugins.Configs["alpha"] = config.PluginInstanceConfig{Enabled: &disabledFlag}
	h.SetConfig(&disabledCfg)

	v8Transition := doReq(http.MethodGet, "/v8/management/plugins", "", nil)
	for _, item := range ojson.Parse(v8Transition.Body.String()).Get("plugins").Array() {
		if item.Get("id").String() == "alpha" {
			if item.Get("effective_enabled").Bool() {
				t.Fatalf("alpha effective_enabled during disable transition = true, want false")
			}
			if !item.Get("management_routes").IsArray() || len(item.Get("management_routes").Array()) != 0 {
				t.Fatalf("alpha management_routes during disable transition = %s, want []", item.Get("management_routes").Raw)
			}
		}
	}
	transitionInvokeRec := doReq(http.MethodGet, "/v8/management/plugin-routes/alpha/example/status", "", map[string]string{
		"X-CPA-Plugin-Generation": genHdr,
	})
	if transitionInvokeRec.Code != http.StatusNotFound || ojson.Parse(transitionInvokeRec.Body.String()).Get("error").String() != "plugin_route_not_found" {
		t.Fatalf("scoped invoke during disable transition = %d %s, want 404 plugin_route_not_found", transitionInvokeRec.Code, transitionInvokeRec.Body.String())
	}
	if alphaCalls.Load() != beforeAlpha {
		t.Fatal("alpha handler executed during config-disable transition window")
	}
	// Restore enabled config for panic/fuse verification.
	h.SetConfig(cfg)

	// 7. Panic fuses plugin; subsequent scoped calls return 409 plugin_fused and v8 listing advertises fused=true, management_routes=[].
	panicRec := doReq(http.MethodGet, "/v8/management/plugin-routes/alpha/example/panic", "", map[string]string{
		"X-CPA-Plugin-Generation": genHdr,
	})
	if panicRec.Code != http.StatusBadGateway {
		t.Fatalf("panic route status = %d, want 502; body=%s", panicRec.Code, panicRec.Body.String())
	}
	fusedRec := doReq(http.MethodGet, "/v8/management/plugin-routes/alpha/example/status", "", map[string]string{
		"X-CPA-Plugin-Generation": genHdr,
	})
	if fusedRec.Code != http.StatusConflict || ojson.Parse(fusedRec.Body.String()).Get("error").String() != "plugin_fused" {
		t.Fatalf("fused invoke = %d %s, want 409 plugin_fused", fusedRec.Code, fusedRec.Body.String())
	}
	v8AfterFuse := doReq(http.MethodGet, "/v8/management/plugins", "", nil)
	for _, item := range ojson.Parse(v8AfterFuse.Body.String()).Get("plugins").Array() {
		if item.Get("id").String() == "alpha" {
			if !item.Get("fused").Bool() {
				t.Fatalf("alpha fused after panic = %s, want true", item.Get("fused").Raw)
			}
			if !item.Get("management_routes").IsArray() || len(item.Get("management_routes").Array()) != 0 {
				t.Fatalf("alpha management_routes after panic = %s, want []", item.Get("management_routes").Raw)
			}
		}
	}
}

type blockingRegisterManagementPlugin struct {
	routes        []pluginapi.ManagementRoute
	blockOnSecond bool
	calls         atomic.Int32
	secondStarted chan struct{}
	releaseSecond chan struct{}
}

func (p *blockingRegisterManagementPlugin) RegisterManagement(context.Context, pluginapi.ManagementRegistrationRequest) (pluginapi.ManagementRegistrationResponse, error) {
	n := p.calls.Add(1)
	if p.blockOnSecond && n == 2 {
		close(p.secondStarted)
		<-p.releaseSecond
	}
	return pluginapi.ManagementRegistrationResponse{Routes: p.routes}, nil
}

func TestManagementV8LateEnablePrunesReservedCoreRoutesBeforeRebuildCompletes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	rawNoSecret := fmt.Sprintf("plugins:\n  enabled: true\n  dir: %q\n  configs:\n    alpha: {enabled: true, priority: 10}\n", filepath.ToSlash(dir))
	if errWrite := os.WriteFile(cfgPath, []byte(rawNoSecret), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	cfgNoSecret, errLoad := config.LoadConfig(cfgPath)
	if errLoad != nil {
		t.Fatal(errLoad)
	}

	var pluginListCalls atomic.Int32
	registrar := &blockingRegisterManagementPlugin{
		blockOnSecond: true,
		secondStarted: make(chan struct{}),
		releaseSecond: make(chan struct{}),
		routes: []pluginapi.ManagementRoute{
			{
				Method: http.MethodGet,
				Path:   "/plugins",
				Handler: v8TestManagementHandlerFunc(func(_ context.Context, _ pluginapi.ManagementRequest) (pluginapi.ManagementResponse, error) {
					pluginListCalls.Add(1)
					return pluginapi.ManagementResponse{StatusCode: http.StatusOK, Body: []byte("plugin-list-shadow")}, nil
				}),
			},
			{
				Method: http.MethodGet,
				Path:   "/example/ok",
				Handler: v8TestManagementHandlerFunc(func(_ context.Context, _ pluginapi.ManagementRequest) (pluginapi.ManagementResponse, error) {
					return pluginapi.ManagementResponse{StatusCode: http.StatusOK, Body: []byte("ok")}, nil
				}),
			},
		},
	}

	host := pluginhost.New()
	host.RegisterPluginWithPriorityForTest("alpha", 10, pluginapi.Plugin{
		SchemaVersion: pluginabi.SchemaVersionRawManagementResponse,
		Capabilities:  pluginapi.Capabilities{ManagementAPI: registrar},
	})

	h := management.NewHandler(cfgNoSecret, cfgPath, nil)
	h.SetPluginHost(host)

	// Start with no management secret: registerManagementRoutes is not yet called,
	// so the initial refresh only reserves retired routes.
	s := &Server{cfg: cfgNoSecret, engine: gin.New(), mgmt: h, pluginHost: host}
	s.managementRoutesEnabled.Store(false)
	s.refreshPluginManagementRoutes()
	s.engine.NoRoute(s.pluginManagementNoRoute)

	// Now enable management secret for the first time. registerManagementRoutes must
	// immediately prune core-reserved routes BEFORE refreshPluginManagementRoutes finishes.
	cfgWithSecret := *cfgNoSecret
	cfgWithSecret.RemoteManagement.SecretKey = "late-secret"
	s.cfg = &cfgWithSecret
	h.SetConfig(&cfgWithSecret)
	h.SetLocalPassword("late-secret")
	s.registerManagementRoutes()
	s.managementRoutesEnabled.Store(true)

	// Kick off refreshPluginManagementRoutes and pause it mid-flight inside plugin RPC.
	rebuildDone := make(chan struct{})
	go func() {
		s.refreshPluginManagementRoutes()
		close(rebuildDone)
	}()
	<-registrar.secondStarted

	doReq := func(method, target string, headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, nil)
		req.RemoteAddr = "127.0.0.1:1234"
		req.Header.Set("Authorization", "Bearer late-secret")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		s.engine.ServeHTTP(rec, req)
		return rec
	}

	// Even while the rebuild is blocked, /v8/management/plugins must NOT advertise /v0/management/plugins.
	v8Rec := doReq(http.MethodGet, "/v8/management/plugins", nil)
	if v8Rec.Code != http.StatusOK {
		t.Fatalf("GET /v8/management/plugins status = %d body = %s", v8Rec.Code, v8Rec.Body.String())
	}
	var alphaGen uint64
	for _, item := range ojson.Parse(v8Rec.Body.String()).Get("plugins").Array() {
		if item.Get("id").String() != "alpha" {
			continue
		}
		alphaGen = item.Get("runtime_generation").Uint()
		for _, route := range item.Get("management_routes").Array() {
			if route.Get("path").String() == "/v0/management/plugins" {
				t.Fatalf("v8 listing leaked core-reserved route /v0/management/plugins while rebuild was blocked: %s", item.Raw)
			}
		}
	}
	if alphaGen == 0 {
		t.Fatalf("missing alpha runtime_generation in %s", v8Rec.Body.String())
	}

	// Even while the rebuild is blocked, scoped invocation of /plugins must return 404 with zero plugin execution.
	recPlugins := doReq(http.MethodGet, "/v8/management/plugin-routes/alpha/plugins", map[string]string{
		"X-CPA-Plugin-Generation": strconv.FormatUint(alphaGen, 10),
	})
	if recPlugins.Code != http.StatusNotFound || ojson.Parse(recPlugins.Body.String()).Get("error").String() != "plugin_route_not_found" {
		t.Fatalf("scoped /plugins during blocked rebuild = %d %s, want 404 plugin_route_not_found", recPlugins.Code, recPlugins.Body.String())
	}
	if pluginListCalls.Load() != 0 {
		t.Fatalf("plugin /plugins handler executed %d times, want 0", pluginListCalls.Load())
	}

	close(registrar.releaseSecond)
	<-rebuildDone
}
