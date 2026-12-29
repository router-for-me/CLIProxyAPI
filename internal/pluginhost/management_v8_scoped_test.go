package pluginhost

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestNormalizeManagementRouteRejectsNonCanonicalPaths(t *testing.T) {
	handler := managementHandlerFunc(func(context.Context, pluginapi.ManagementRequest) (pluginapi.ManagementResponse, error) {
		return pluginapi.ManagementResponse{StatusCode: http.StatusOK}, nil
	})

	invalidPaths := []string{
		"/plugins/alpha/../config",
		"/plugins/alpha/..%2fconfig",
		"/plugins/alpha/%2e%2e/config",
		"/plugins/alpha/status%20ok",
		`/plugins/alpha\status`,
		"/plugins/alpha/status;v=1",
		"/plugins/alpha/status?debug=1",
		"/plugins/alpha/status#frag",
		"/plugins/alpha//status",
		"/plugins/alpha/./status",
		"/plugins/alpha/.",
		"/plugins/alpha/status\u00a0",
		"/customoauth\u00a0-auth-url",
	}
	for _, rawPath := range invalidPaths {
		if method, fullPath, ok := normalizeManagementRoute(pluginapi.ManagementRoute{
			Method:  http.MethodGet,
			Path:    rawPath,
			Handler: handler,
		}); ok {
			t.Errorf("normalizeManagementRoute(%q) = (%q, %q, true), want false", rawPath, method, fullPath)
		}
	}

	validCases := []struct {
		rawMethod  string
		rawPath    string
		wantMethod string
		wantPath   string
	}{
		{
			rawMethod:  "get",
			rawPath:    "/example/status",
			wantMethod: http.MethodGet,
			wantPath:   "/v0/management/example/status",
		},
		{
			rawMethod:  "POST",
			rawPath:    "/v0/management/plugins/example/checkin/",
			wantMethod: http.MethodPost,
			wantPath:   "/v0/management/plugins/example/checkin",
		},
	}
	for _, tc := range validCases {
		gotMethod, gotPath, ok := normalizeManagementRoute(pluginapi.ManagementRoute{
			Method:  tc.rawMethod,
			Path:    tc.rawPath,
			Handler: handler,
		})
		if !ok || gotMethod != tc.wantMethod || gotPath != tc.wantPath {
			t.Errorf("normalizeManagementRoute(%q, %q) = (%q, %q, %v), want (%q, %q, true)",
				tc.rawMethod, tc.rawPath, gotMethod, gotPath, ok, tc.wantMethod, tc.wantPath)
		}
	}
}

func TestRegisteredPluginsArtifactDigestAndGenerationAcrossReloadAndReinstall(t *testing.T) {
	root := t.TempDir()
	archDir := filepath.Join(root, runtime.GOOS, runtime.GOARCH)
	if errMkdir := os.MkdirAll(archDir, 0o755); errMkdir != nil {
		t.Fatal(errMkdir)
	}
	ext := pluginExtension(runtime.GOOS)
	v1Path := filepath.Join(archDir, "alpha-v1.0.0"+ext)
	v2Path := filepath.Join(archDir, "alpha-v1.1.0"+ext)
	v1Bytes := []byte("alpha-binary-v1")
	v2Bytes := []byte("alpha-binary-v2-different")
	if errWrite := os.WriteFile(v1Path, v1Bytes, 0o644); errWrite != nil {
		t.Fatal(errWrite)
	}
	sumV1 := sha256.Sum256(v1Bytes)
	wantSHA1 := hex.EncodeToString(sumV1[:])
	sumV2 := sha256.Sum256(v2Bytes)
	wantSHA2 := hex.EncodeToString(sumV2[:])

	routesV1 := &managementPluginDouble{
		routes: []pluginapi.ManagementRoute{
			{Method: http.MethodPost, Path: "/example/status", Handler: managementHandlerFunc(func(context.Context, pluginapi.ManagementRequest) (pluginapi.ManagementResponse, error) {
				return pluginapi.ManagementResponse{Body: []byte("v1-post")}, nil
			})},
			{Method: http.MethodGet, Path: "/example/status", Handler: managementHandlerFunc(func(context.Context, pluginapi.ManagementRequest) (pluginapi.ManagementResponse, error) {
				return pluginapi.ManagementResponse{Body: []byte("v1-get")}, nil
			})},
			{Method: http.MethodGet, Path: "/example/alpha", Handler: managementHandlerFunc(func(context.Context, pluginapi.ManagementRequest) (pluginapi.ManagementResponse, error) {
				return pluginapi.ManagementResponse{Body: []byte("v1-alpha")}, nil
			})},
		},
	}

	makePlugin := func(mgmt pluginapi.ManagementAPI) pluginapi.Plugin {
		p := validTestPlugin("alpha")
		// Keep declared metadata version identical across reloads to prove generation still advances.
		p.Metadata.Version = "1.0.0"
		p.Capabilities.ManagementAPI = mgmt
		return p
	}

	loader := newTestSymbolLoader()
	tp := &testPlugin{registerResult: makePlugin(routesV1), reconfigureResult: makePlugin(routesV1)}
	loader.lookups["alpha"] = newTestSymbolLookup(tp)
	host := NewForTest(loader)

	enabled := true
	disabled := false
	cfg := &config.Config{
		Plugins: config.PluginsConfig{
			Enabled: true,
			Dir:     root,
			Configs: map[string]config.PluginInstanceConfig{
				"alpha": {Enabled: &enabled},
			},
		},
	}

	host.ApplyConfig(context.Background(), cfg)
	host.RegisterManagementRoutes(context.Background(), nil)

	infos1 := host.RegisteredPlugins()
	if len(infos1) != 1 {
		t.Fatalf("RegisteredPlugins() len = %d, want 1", len(infos1))
	}
	gen1 := infos1[0].RuntimeGeneration
	if gen1 == 0 {
		t.Fatal("initial RuntimeGeneration = 0, want > 0")
	}
	if infos1[0].Fused {
		t.Fatal("initial Fused = true, want false")
	}
	if infos1[0].ArtifactSHA256 != wantSHA1 || len(infos1[0].ArtifactSHA256) != 64 {
		t.Fatalf("initial ArtifactSHA256 = %q, want %q", infos1[0].ArtifactSHA256, wantSHA1)
	}
	// Deterministic ordering by (path, method).
	wantRoutes := []RegisteredPluginManagementRoute{
		{Method: http.MethodGet, Path: "/v0/management/example/alpha"},
		{Method: http.MethodGet, Path: "/v0/management/example/status"},
		{Method: http.MethodPost, Path: "/v0/management/example/status"},
	}
	if len(infos1[0].ManagementRoutes) != len(wantRoutes) {
		t.Fatalf("ManagementRoutes = %#v, want %#v", infos1[0].ManagementRoutes, wantRoutes)
	}
	for i, want := range wantRoutes {
		if infos1[0].ManagementRoutes[i] != want {
			t.Fatalf("ManagementRoutes[%d] = %#v, want %#v", i, infos1[0].ManagementRoutes[i], want)
		}
	}

	// Overwriting the file on disk must NOT mutate ArtifactSHA256 of the already-loaded instance.
	if errWrite := os.WriteFile(v1Path, []byte("mutated-on-disk-after-load"), 0o644); errWrite != nil {
		t.Fatal(errWrite)
	}
	infosAfterDiskEdit := host.RegisteredPlugins()
	if infosAfterDiskEdit[0].ArtifactSHA256 != wantSHA1 {
		t.Fatalf("ArtifactSHA256 changed after on-disk edit: got %q, want loaded digest %q", infosAfterDiskEdit[0].ArtifactSHA256, wantSHA1)
	}

	// Upgrade to v2 file -> generation must strictly increase and digest must reflect v2.
	if errWrite := os.WriteFile(v2Path, v2Bytes, 0o644); errWrite != nil {
		t.Fatal(errWrite)
	}
	host.ApplyConfig(context.Background(), cfg)
	host.RegisterManagementRoutes(context.Background(), nil)

	infos2 := host.RegisteredPlugins()
	if len(infos2) != 1 {
		t.Fatalf("RegisteredPlugins() after upgrade len = %d, want 1", len(infos2))
	}
	gen2 := infos2[0].RuntimeGeneration
	if gen2 <= gen1 {
		t.Fatalf("RuntimeGeneration after upgrade = %d, want > %d", gen2, gen1)
	}
	if infos2[0].ArtifactSHA256 != wantSHA2 {
		t.Fatalf("ArtifactSHA256 after upgrade = %q, want %q", infos2[0].ArtifactSHA256, wantSHA2)
	}

	// Scoped invocation with old generation or old digest must fail with 409 and zero execution.
	recStaleGen := httptest.NewRecorder()
	reqStaleGen := httptest.NewRequest(http.MethodGet, "/v8/management/plugin-routes/alpha/example/status", nil)
	errStaleGen := host.ServeScopedManagementHTTP(recStaleGen, reqStaleGen, ScopedManagementRequest{
		PluginID:           "alpha",
		Subpath:            "/example/status",
		ExpectedGeneration: gen1,
	})
	if errStaleGen == nil || errStaleGen.StatusCode != http.StatusConflict || errStaleGen.Code != ScopedManagementErrGenerationMismatch {
		t.Fatalf("stale generation error = %#v, want 409 %s", errStaleGen, ScopedManagementErrGenerationMismatch)
	}

	recStaleSHA := httptest.NewRecorder()
	reqStaleSHA := httptest.NewRequest(http.MethodGet, "/v8/management/plugin-routes/alpha/example/status", nil)
	errStaleSHA := host.ServeScopedManagementHTTP(recStaleSHA, reqStaleSHA, ScopedManagementRequest{
		PluginID:           "alpha",
		Subpath:            "/example/status",
		ExpectedGeneration: gen2,
		ExpectedSHA256:     wantSHA1,
	})
	if errStaleSHA == nil || errStaleSHA.StatusCode != http.StatusConflict || errStaleSHA.Code != ScopedManagementErrArtifactMismatch {
		t.Fatalf("stale sha256 error = %#v, want 409 %s", errStaleSHA, ScopedManagementErrArtifactMismatch)
	}

	// Disable plugin -> unregistered, zero routes advertised.
	cfgDisabled := &config.Config{
		Plugins: config.PluginsConfig{
			Enabled: true,
			Dir:     root,
			Configs: map[string]config.PluginInstanceConfig{
				"alpha": {Enabled: &disabled},
			},
		},
	}
	host.ApplyConfig(context.Background(), cfgDisabled)
	host.RegisterManagementRoutes(context.Background(), nil)
	if len(host.RegisteredPlugins()) != 0 {
		t.Fatalf("RegisteredPlugins() after disable = %#v, want empty", host.RegisteredPlugins())
	}

	// Re-enable (reinstall) -> generation strictly increases again even with identical binary & version.
	host.ApplyConfig(context.Background(), cfg)
	host.RegisterManagementRoutes(context.Background(), nil)
	infos3 := host.RegisteredPlugins()
	if len(infos3) != 1 || infos3[0].RuntimeGeneration <= gen2 {
		t.Fatalf("RegisteredPlugins() after reinstall = %#v, want generation > %d", infos3, gen2)
	}
}

func TestServeScopedManagementHTTPPreservesLegacyEscapingAndRejectsInvalidPaths(t *testing.T) {
	var calls atomic.Int32
	host := New()
	host.RegisterPluginWithPriorityForTest("legacy", 1, pluginapi.Plugin{
		SchemaVersion: pluginabi.SchemaVersionStreamChunkOmitHistory,
		Capabilities: pluginapi.Capabilities{
			ManagementAPI: &managementPluginDouble{
				routes: []pluginapi.ManagementRoute{
					{
						Method: http.MethodGet,
						Path:   "/legacy/info",
						Handler: managementHandlerFunc(func(_ context.Context, _ pluginapi.ManagementRequest) (pluginapi.ManagementResponse, error) {
							calls.Add(1)
							return pluginapi.ManagementResponse{
								Headers: http.Header{"Content-Type": []string{"application/json"}},
								Body:    []byte(`{"text":"<b>hi</b>"}`),
							}, nil
						}),
					},
				},
			},
		},
	})
	digest := strings.Repeat("a", 64)
	host.SetPluginArtifactSHA256ForTest("legacy", digest)
	host.RegisterManagementRoutes(context.Background(), nil)
	gen := host.RegisteredPlugins()[0].RuntimeGeneration

	// Valid scoped invocation preserves legacy HTML escaping semantics.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v8/management/plugin-routes/legacy/legacy/info", nil)
	if errScope := host.ServeScopedManagementHTTP(rec, req, ScopedManagementRequest{
		PluginID:           "legacy",
		Subpath:            "/legacy/info",
		ExpectedGeneration: gen,
		ExpectedSHA256:     digest,
	}); errScope != nil {
		t.Fatalf("ServeScopedManagementHTTP() unexpected error = %#v", errScope)
	}
	wantBody := `{"text":"` + html.EscapeString("<b>hi</b>") + `"}`
	if rec.Code != http.StatusOK || rec.Body.String() != wantBody {
		t.Fatalf("response = %d %q, want 200 %q", rec.Code, rec.Body.String(), wantBody)
	}

	// Trailing slash and RawSubpath percent-encoding smuggling must be rejected with zero execution.
	beforeCalls := calls.Load()
	for _, tc := range []struct {
		name       string
		subpath    string
		rawSubpath string
	}{
		{name: "trailing-slash", subpath: "/legacy/info/", rawSubpath: ""},
		{name: "empty-root", subpath: "/", rawSubpath: ""},
		{name: "dotdot", subpath: "/legacy/../config", rawSubpath: ""},
		{name: "rawsubpath-percent", subpath: "/legacy/info", rawSubpath: "/leg%61cy/info"},
		{name: "semicolon", subpath: "/legacy/info;a=1", rawSubpath: ""},
		{name: "backslash", subpath: `/legacy\info`, rawSubpath: ""},
		{name: "unicode-nbsp-trailing", subpath: "/legacy/info\u00a0", rawSubpath: ""},
		{name: "unicode-nbsp-raw", subpath: "/legacy/info", rawSubpath: "/legacy/info\u00a0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recBad := httptest.NewRecorder()
			reqBad := httptest.NewRequest(http.MethodGet, "/v8/management/plugin-routes/legacy/legacy/info", nil)
			errBad := host.ServeScopedManagementHTTP(recBad, reqBad, ScopedManagementRequest{
				PluginID:           "legacy",
				Subpath:            tc.subpath,
				RawSubpath:         tc.rawSubpath,
				ExpectedGeneration: gen,
			})
			if errBad == nil || errBad.StatusCode != http.StatusBadRequest || errBad.Code != ScopedManagementErrInvalidPath {
				t.Fatalf("case %s error = %#v, want 400 %s", tc.name, errBad, ScopedManagementErrInvalidPath)
			}
		})
	}
	if calls.Load() != beforeCalls {
		t.Fatalf("handler executed %d times on rejected paths, want 0", calls.Load()-beforeCalls)
	}
}

type blockingBodyReader struct {
	started chan struct{}
	release chan struct{}
	data    string
	done    bool
}

func (b *blockingBodyReader) Read(p []byte) (int, error) {
	if !b.done {
		close(b.started)
		<-b.release
		b.done = true
		n := copy(p, b.data)
		return n, io.EOF
	}
	return 0, io.EOF
}

func TestScopedManagementStaleGenerationPanicDoesNotFuseReplacement(t *testing.T) {
	started := make(chan struct{})
	releasePanic := make(chan struct{})

	host := New()
	host.RegisterPluginWithPriorityForTest("alpha", 1, pluginapi.Plugin{
		SchemaVersion: pluginabi.SchemaVersionRawManagementResponse,
		Capabilities: pluginapi.Capabilities{
			ManagementAPI: &managementPluginDouble{
				routes: []pluginapi.ManagementRoute{
					{
						Method: http.MethodGet,
						Path:   "/alpha/work",
						Handler: managementHandlerFunc(func(context.Context, pluginapi.ManagementRequest) (pluginapi.ManagementResponse, error) {
							close(started)
							<-releasePanic
							panic("stale-generation-boom")
						}),
					},
				},
			},
		},
	})
	host.RegisterManagementRoutes(context.Background(), nil)
	gen1 := host.RegisteredPlugins()[0].RuntimeGeneration

	doneOld := make(chan *ScopedManagementError, 1)
	recOld := httptest.NewRecorder()
	go func() {
		reqOld := httptest.NewRequest(http.MethodGet, "/v8/management/plugin-routes/alpha/alpha/work", nil)
		doneOld <- host.ServeScopedManagementHTTP(recOld, reqOld, ScopedManagementRequest{
			PluginID:           "alpha",
			Subpath:            "/alpha/work",
			ExpectedGeneration: gen1,
		})
	}()

	<-started

	// Replace alpha with generation 2 while generation 1 is mid-flight.
	var gen2Calls atomic.Int32
	host.RegisterPluginWithPriorityForTest("alpha", 1, pluginapi.Plugin{
		SchemaVersion: pluginabi.SchemaVersionRawManagementResponse,
		Capabilities: pluginapi.Capabilities{
			ManagementAPI: &managementPluginDouble{
				routes: []pluginapi.ManagementRoute{
					{
						Method: http.MethodGet,
						Path:   "/alpha/work",
						Handler: managementHandlerFunc(func(context.Context, pluginapi.ManagementRequest) (pluginapi.ManagementResponse, error) {
							gen2Calls.Add(1)
							return pluginapi.ManagementResponse{StatusCode: http.StatusOK, Body: []byte("gen2-ok")}, nil
						}),
					},
				},
			},
		},
	})
	host.RegisterManagementRoutes(context.Background(), nil)
	gen2 := host.RegisteredPlugins()[0].RuntimeGeneration
	if gen2 <= gen1 {
		t.Fatalf("gen2 = %d, want > %d", gen2, gen1)
	}

	// Unblock generation 1 so it panics after replacement.
	close(releasePanic)
	if errOld := <-doneOld; errOld != nil {
		t.Fatalf("old generation returned scope error = %#v, want nil (502 written)", errOld)
	}
	if recOld.Code != http.StatusBadGateway {
		t.Fatalf("old generation status = %d, want 502", recOld.Code)
	}

	// Generation 2 must NOT be fused and must handle requests normally.
	if host.isPluginFused("alpha") {
		t.Fatal("replacement generation was fused by stale generation panic")
	}
	recNew := httptest.NewRecorder()
	reqNew := httptest.NewRequest(http.MethodGet, "/v8/management/plugin-routes/alpha/alpha/work", nil)
	if errNew := host.ServeScopedManagementHTTP(recNew, reqNew, ScopedManagementRequest{
		PluginID:           "alpha",
		Subpath:            "/alpha/work",
		ExpectedGeneration: gen2,
	}); errNew != nil {
		t.Fatalf("replacement generation error = %#v, want nil", errNew)
	}
	if recNew.Code != http.StatusOK || recNew.Body.String() != "gen2-ok" || gen2Calls.Load() != 1 {
		t.Fatalf("replacement generation response = %d %q calls=%d, want 200 gen2-ok calls=1", recNew.Code, recNew.Body.String(), gen2Calls.Load())
	}
}

func TestScopedManagementRechecksIdentityAfterBodyReadAndHonorsMaxBytes(t *testing.T) {
	var handlerCalls atomic.Int32
	host := New()
	host.RegisterPluginWithPriorityForTest("alpha", 1, pluginapi.Plugin{
		SchemaVersion: pluginabi.SchemaVersionRawManagementResponse,
		Capabilities: pluginapi.Capabilities{
			ManagementAPI: &managementPluginDouble{
				routes: []pluginapi.ManagementRoute{
					{
						Method: http.MethodPost,
						Path:   "/alpha/submit",
						Handler: managementHandlerFunc(func(context.Context, pluginapi.ManagementRequest) (pluginapi.ManagementResponse, error) {
							handlerCalls.Add(1)
							return pluginapi.ManagementResponse{StatusCode: http.StatusOK, Body: []byte("ok")}, nil
						}),
					},
				},
			},
		},
	})
	host.RegisterManagementRoutes(context.Background(), nil)
	gen1 := host.RegisteredPlugins()[0].RuntimeGeneration

	// 1. Oversized body wrapped in MaxBytesReader returns 413 with zero handler execution.
	recLarge := httptest.NewRecorder()
	reqLarge := httptest.NewRequest(http.MethodPost, "/v8/management/plugin-routes/alpha/alpha/submit", nil)
	reqLarge.Body = http.MaxBytesReader(recLarge, io.NopCloser(strings.NewReader("0123456789")), 4)
	if errLarge := host.ServeScopedManagementHTTP(recLarge, reqLarge, ScopedManagementRequest{
		PluginID:           "alpha",
		Subpath:            "/alpha/submit",
		ExpectedGeneration: gen1,
	}); errLarge != nil {
		t.Fatalf("oversized body returned scope error = %#v, want nil (413 written)", errLarge)
	}
	if recLarge.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body status = %d, want 413", recLarge.Code)
	}
	if handlerCalls.Load() != 0 {
		t.Fatalf("handler executed %d times on oversized body, want 0", handlerCalls.Load())
	}

	// 2. Plugin replaced while request body is being read must fail closed with 409 and zero execution.
	reader := &blockingBodyReader{
		started: make(chan struct{}),
		release: make(chan struct{}),
		data:    `{"payload":"delayed"}`,
	}
	doneRace := make(chan *ScopedManagementError, 1)
	recRace := httptest.NewRecorder()
	go func() {
		reqRace := httptest.NewRequest(http.MethodPost, "/v8/management/plugin-routes/alpha/alpha/submit", reader)
		doneRace <- host.ServeScopedManagementHTTP(recRace, reqRace, ScopedManagementRequest{
			PluginID:           "alpha",
			Subpath:            "/alpha/submit",
			ExpectedGeneration: gen1,
		})
	}()

	<-reader.started
	host.RegisterPluginWithPriorityForTest("alpha", 1, pluginapi.Plugin{
		SchemaVersion: pluginabi.SchemaVersionRawManagementResponse,
		Capabilities: pluginapi.Capabilities{
			ManagementAPI: &managementPluginDouble{
				routes: []pluginapi.ManagementRoute{
					{
						Method: http.MethodPost,
						Path:   "/alpha/submit",
						Handler: managementHandlerFunc(func(context.Context, pluginapi.ManagementRequest) (pluginapi.ManagementResponse, error) {
							handlerCalls.Add(1)
							return pluginapi.ManagementResponse{StatusCode: http.StatusOK, Body: []byte("gen2")}, nil
						}),
					},
				},
			},
		},
	})
	host.RegisterManagementRoutes(context.Background(), nil)
	close(reader.release)

	errRace := <-doneRace
	if errRace == nil || errRace.StatusCode != http.StatusConflict || errRace.Code != ScopedManagementErrGenerationMismatch {
		t.Fatalf("body-read replacement race error = %#v, want 409 %s", errRace, ScopedManagementErrGenerationMismatch)
	}
	if handlerCalls.Load() != 0 {
		t.Fatalf("handler executed %d times on body-read replacement race, want 0", handlerCalls.Load())
	}

	// 3. Separate Host instances assign distinct, strictly monotonic generations.
	hostA := New()
	hostB := New()
	hostA.RegisterPluginWithPriorityForTest("alpha", 1, pluginapi.Plugin{})
	hostB.RegisterPluginWithPriorityForTest("alpha", 1, pluginapi.Plugin{})
	genA := hostA.RegisteredPlugins()[0].RuntimeGeneration
	genB := hostB.RegisteredPlugins()[0].RuntimeGeneration
	if genB <= genA {
		t.Fatalf("cross-host generations = (%d, %d), want genB > genA", genA, genB)
	}
}
