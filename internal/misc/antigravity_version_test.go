package misc

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func overrideAntigravityVersionURLsForTest(t *testing.T, hubManifestURL string) func() {
	t.Helper()
	return OverrideAntigravityHubManifestURLForTest(hubManifestURL)
}

func overrideAntigravityVersionCacheForTest(t *testing.T, version string, expiry time.Time) func() {
	t.Helper()
	return SetAntigravityVersionCacheForTest(version, expiry)
}

func TestAntigravityLatestVersionUsesCurrentHubFallback(t *testing.T) {
	restore := overrideAntigravityVersionCacheForTest(t, "", time.Time{})
	defer restore()

	version := AntigravityLatestVersion()
	if version != antigravityFallbackVersion {
		t.Fatalf("AntigravityLatestVersion() = %q, want %q", version, antigravityFallbackVersion)
	}
}

// Cloud Code resolves newer models only for clients reporting at least 2.23.0;
// older versions get 404 Requested entity was not found.
func TestAntigravityFallbackVersionMeetsBackendFloor(t *testing.T) {
	const floorMajor, floorMinor = 2, 23

	var major, minor, patch int
	if _, err := fmt.Sscanf(antigravityFallbackVersion, "%d.%d.%d", &major, &minor, &patch); err != nil {
		t.Fatalf("antigravityFallbackVersion = %q is not a dotted version: %v", antigravityFallbackVersion, err)
	}
	if major < floorMajor || (major == floorMajor && minor < floorMinor) {
		t.Fatalf("antigravityFallbackVersion = %q, want at least %d.%d.0", antigravityFallbackVersion, floorMajor, floorMinor)
	}
}

func TestAntigravityUserAgentUsesHubFamily(t *testing.T) {
	const hub2400UA = "antigravity/hub/2.40.0 (aidev_client; os_type=darwin; arch=arm64; cl=1042482837)"
	for _, tc := range []struct {
		version string
		want    string
	}{
		{"2.23.0", hub2400UA},
		{"2.24.0", hub2400UA},
		{"2.29.0", hub2400UA},
		{"2.32.1", hub2400UA},
		{"2.32.2", hub2400UA},
		{"2.33.0", hub2400UA},
		{"2.34.0", hub2400UA},
		{"2.35.0", hub2400UA},
		{"2.35.1", hub2400UA},
		{"2.35.2", hub2400UA},
		{"2.36.0", hub2400UA},
		{"2.37.0", hub2400UA},
		{"2.38.0", hub2400UA},
		{"2.39.0", hub2400UA},
		{"2.40.0", hub2400UA},
		{"2.30.0", hub2400UA},
		{"2.41.0", hub2400UA},
	} {
		t.Run(tc.version, func(t *testing.T) {
			restore := overrideAntigravityVersionCacheForTest(t, tc.version, time.Now().Add(time.Hour))
			defer restore()
			if got := AntigravityUserAgent(); got != tc.want {
				t.Fatalf("AntigravityUserAgent() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestAntigravityUserAgentPinsUnmappedVersionUsingNumericSemverOrder(t *testing.T) {
	antigravityHubChangelists["2.100.0"] = "1099999999"
	defer delete(antigravityHubChangelists, "2.100.0")

	restore := overrideAntigravityVersionCacheForTest(t, "2.101.0", time.Now().Add(time.Hour))
	defer restore()

	want := "antigravity/hub/2.100.0 (aidev_client; os_type=darwin; arch=arm64; cl=1099999999)"
	if got := AntigravityUserAgent(); got != want {
		t.Fatalf("AntigravityUserAgent() = %q, want %q", got, want)
	}
}

func TestAntigravityFallbackVersionHasMatchingChangelist(t *testing.T) {
	if antigravityFallbackVersion != "2.40.0" {
		t.Fatalf("antigravityFallbackVersion = %q, want %q", antigravityFallbackVersion, "2.40.0")
	}
	if gotCL := antigravityHubChangelists[antigravityFallbackVersion]; gotCL != "1042482837" {
		t.Fatalf("antigravityHubChangelists[%q] = %q, want %q", antigravityFallbackVersion, gotCL, "1042482837")
	}
	if gotCL := antigravityHubChangelists["2.39.0"]; gotCL != "1038497264" {
		t.Fatalf("antigravityHubChangelists[%q] = %q, want %q", "2.39.0", gotCL, "1038497264")
	}
	if gotCL := antigravityHubChangelists["2.38.0"]; gotCL != "1035709027" {
		t.Fatalf("antigravityHubChangelists[%q] = %q, want %q", "2.38.0", gotCL, "1035709027")
	}
	if gotCL := antigravityHubChangelists["2.37.0"]; gotCL != "1033035865" {
		t.Fatalf("antigravityHubChangelists[%q] = %q, want %q", "2.37.0", gotCL, "1033035865")
	}
}

func TestAntigravityVersionFromUserAgentParsesHubFamily(t *testing.T) {
	for _, userAgent := range []string{
		"antigravity/hub/2.24.0 darwin/arm64",
		"antigravity/hub/2.24.0 (aidev_client; os_type=darwin; arch=arm64; cl=1000335682)",
		"antigravity/hub/2.24.0 (aidev_client; os_type=darwin; arch=arm64; cl=1000335682) google-api-nodejs-client/10.3.0",
	} {
		if got := AntigravityVersionFromUserAgent(userAgent); got != "2.24.0" {
			t.Fatalf("AntigravityVersionFromUserAgent(%q) = %q, want %q", userAgent, got, "2.24.0")
		}
	}
}

func TestAntigravityVersionFromUserAgentParsesLegacyFamily(t *testing.T) {
	if got := AntigravityVersionFromUserAgent("antigravity/1.23.2 windows/amd64"); got != "1.23.2" {
		t.Fatalf("AntigravityVersionFromUserAgent() = %q, want %q", got, "1.23.2")
	}
}

func TestAntigravityVersionFromUserAgentFallbackMatchesPinnedHubVersion(t *testing.T) {
	restore := overrideAntigravityVersionCacheForTest(t, "2.41.0", time.Now().Add(time.Hour))
	defer restore()

	for _, ua := range []string{"", "custom-client/1.0", "antigravity/hub/ "} {
		if got := AntigravityVersionFromUserAgent(ua); got != "2.40.0" {
			t.Fatalf("AntigravityVersionFromUserAgent(%q) = %q, want %q", ua, got, "2.40.0")
		}
	}
}

func TestAntigravityLoadCodeAssistUserAgentUsesShortUA(t *testing.T) {
	restore := overrideAntigravityVersionCacheForTest(t, "2.35.2", time.Now().Add(time.Hour))
	defer restore()

	want := "antigravity/hub/2.40.0 (aidev_client; os_type=darwin; arch=arm64; cl=1042482837)"
	if got := AntigravityLoadCodeAssistUserAgent(""); got != want {
		t.Fatalf("AntigravityLoadCodeAssistUserAgent() = %q, want %q", got, want)
	}
	if got := AntigravityLoadCodeAssistUserAgent(want); got != want {
		t.Fatalf("AntigravityLoadCodeAssistUserAgent(configured) = %q, want %q", got, want)
	}
}

func TestAntigravityOnboardUserUserAgentUsesPureGoHubUA(t *testing.T) {
	restore := overrideAntigravityVersionCacheForTest(t, "2.40.0", time.Now().Add(time.Hour))
	defer restore()

	want := "antigravity/hub/2.40.0 (aidev_client; os_type=darwin; arch=arm64; cl=1042482837)"
	if got := AntigravityOnboardUserUserAgent(""); got != want {
		t.Fatalf("AntigravityOnboardUserUserAgent() = %q, want %q", got, want)
	}
	legacy := want + " google-api-nodejs-client/10.3.0"
	if got := AntigravityOnboardUserUserAgent(legacy); got != want {
		t.Fatalf("AntigravityOnboardUserUserAgent(legacy) = %q, want %q", got, want)
	}
}

func TestFetchAntigravityLatestVersionUsesHubManifest(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/hub/latest-arm64-mac.yml":
			if got := r.Header.Get("User-Agent"); got != "electron-builder" {
				t.Errorf("hub manifest User-Agent = %q, want %q", got, "electron-builder")
			}
			if got := r.Header.Get("Cache-Control"); got != "no-cache" {
				t.Errorf("hub manifest Cache-Control = %q, want %q", got, "no-cache")
			}
			w.Header().Set("Content-Type", "application/yaml")
			_, _ = w.Write([]byte("version: 2.2.1\npath: Antigravity-arm64-mac.zip\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	restore := overrideAntigravityVersionURLsForTest(t, server.URL+"/hub/latest-arm64-mac.yml")
	defer restore()

	version, errFetch := fetchAntigravityLatestVersion(context.Background())
	if errFetch != nil {
		t.Fatalf("fetchAntigravityLatestVersion() error = %v", errFetch)
	}
	if version != "2.2.1" {
		t.Fatalf("fetchAntigravityLatestVersion() = %q, want %q", version, "2.2.1")
	}
}

func TestFetchAntigravityLatestVersionReturnsHubManifestError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "temporary outage", http.StatusInternalServerError)
	}))
	defer server.Close()

	restore := overrideAntigravityVersionURLsForTest(t, server.URL+"/hub/latest-arm64-mac.yml")
	defer restore()

	_, errFetch := fetchAntigravityLatestVersion(context.Background())
	if errFetch == nil {
		t.Fatal("fetchAntigravityLatestVersion() error = nil, want error")
	}
}

func waitAntigravityVersionRefresh(t *testing.T, notified <-chan struct{}) {
	t.Helper()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case <-notified:
	case <-timer.C:
		t.Fatal("timed out waiting for antigravity version refresh")
	}
}

func TestStartAntigravityVersionUpdaterUsesConfiguredProxy(t *testing.T) {
	restoreCache := overrideAntigravityVersionCacheForTest(t, "", time.Time{})
	defer restoreCache()
	restoreProxy := setAntigravityVersionProxyURLForTest("")
	defer restoreProxy()

	manifest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/yaml")
		_, _ = w.Write([]byte("version: 2.41.0\npath: Antigravity-arm64-mac.zip\n"))
	}))
	defer manifest.Close()

	var proxied atomic.Bool
	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxied.Store(true)
		if r.URL.Scheme == "" || r.URL.Host == "" {
			http.Error(w, "expected absolute proxy URI", http.StatusBadRequest)
			return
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

	restoreURL := overrideAntigravityVersionURLsForTest(t, manifest.URL)
	defer restoreURL()
	notified := make(chan struct{}, 1)
	restoreHook := SetAntigravityVersionRefreshedHookForTest(notified)
	defer restoreHook()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	StartAntigravityVersionUpdaterWithProxy(ctx, proxyServer.URL)
	waitAntigravityVersionRefresh(t, notified)

	if !proxied.Load() {
		t.Fatal("expected antigravity manifest lookup to route through configured proxy")
	}
	if got := AntigravityLatestVersion(); got != "2.41.0" {
		t.Fatalf("AntigravityLatestVersion() = %q, want %q", got, "2.41.0")
	}
}

func TestStartAntigravityVersionUpdaterLegacyCallPreservesActiveProxiedUpdater(t *testing.T) {
	restoreCache := overrideAntigravityVersionCacheForTest(t, "", time.Time{})
	defer restoreCache()
	restoreProxy := setAntigravityVersionProxyURLForTest("")
	defer restoreProxy()

	var published atomic.Value
	published.Store("2.35.0")
	manifest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/yaml")
		version, _ := published.Load().(string)
		_, _ = w.Write([]byte("version: " + version + "\n"))
	}))
	defer manifest.Close()

	var proxied atomic.Bool
	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxied.Store(true)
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

	restoreURL := overrideAntigravityVersionURLsForTest(t, manifest.URL)
	defer restoreURL()
	notified := make(chan struct{}, 2)
	restoreHook := SetAntigravityVersionRefreshedHookForTest(notified)
	defer restoreHook()
	trigger := make(chan struct{}, 1)
	restoreTrigger := SetAntigravityVersionTriggerForTest(trigger)
	defer restoreTrigger()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	StartAntigravityVersionUpdaterWithProxy(ctx, proxyServer.URL)
	waitAntigravityVersionRefresh(t, notified)
	if !proxied.Load() {
		t.Fatal("expected initial fetch to route through configured proxy")
	}

	// A subsequent legacy 1-arg StartAntigravityVersionUpdater call while active must be a no-op
	// and preserve both the running updater goroutine and its configured proxy.
	legacyCtx, legacyCancel := context.WithCancel(context.Background())
	StartAntigravityVersionUpdater(legacyCtx)
	legacyCancel()

	proxied.Store(false)
	published.Store("2.41.0")
	trigger <- struct{}{}
	waitAntigravityVersionRefresh(t, notified)

	if !proxied.Load() {
		t.Fatal("legacy StartAntigravityVersionUpdater cleared the active updater proxy")
	}
	if got := AntigravityLatestVersion(); got != "2.41.0" {
		t.Fatalf("AntigravityLatestVersion() = %q, want %q", got, "2.41.0")
	}
}

func TestStartAntigravityVersionUpdaterRestartsWithNewContext(t *testing.T) {
	restoreCache := overrideAntigravityVersionCacheForTest(t, "", time.Time{})
	defer restoreCache()
	restoreProxy := setAntigravityVersionProxyURLForTest("")
	defer restoreProxy()

	var published atomic.Value
	published.Store("2.41.0")
	manifest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/yaml")
		version, _ := published.Load().(string)
		_, _ = w.Write([]byte("version: " + version + "\n"))
	}))
	defer manifest.Close()

	restoreURL := overrideAntigravityVersionURLsForTest(t, manifest.URL)
	defer restoreURL()
	notified := make(chan struct{}, 2)
	restoreHook := SetAntigravityVersionRefreshedHookForTest(notified)
	defer restoreHook()

	ctx, cancel := context.WithCancel(context.Background())
	StartAntigravityVersionUpdaterWithProxy(ctx, "")
	waitAntigravityVersionRefresh(t, notified)
	if got := AntigravityLatestVersion(); got != "2.41.0" {
		cancel()
		t.Fatalf("AntigravityLatestVersion() = %q, want %q", got, "2.41.0")
	}
	cancel()

	published.Store("2.42.0")
	restartCtx, restartCancel := context.WithCancel(context.Background())
	defer restartCancel()
	StartAntigravityVersionUpdaterWithProxy(restartCtx, "")
	waitAntigravityVersionRefresh(t, notified)
	if got := AntigravityLatestVersion(); got != "2.42.0" {
		t.Fatalf("AntigravityLatestVersion() = %q, want %q after restart", got, "2.42.0")
	}
}

func TestFetchAntigravityLatestVersionDirectModeDisablesEnvProxy(t *testing.T) {
	for _, mode := range []string{"direct", "none"} {
		t.Run(mode, func(t *testing.T) {
			restoreProxy := setAntigravityVersionProxyURLForTest(mode)
			defer restoreProxy()

			client, closeTransport, errClient := antigravityVersionHTTPClient()
			if errClient != nil {
				t.Fatalf("antigravityVersionHTTPClient() error = %v", errClient)
			}
			if closeTransport != nil {
				defer closeTransport()
			}
			transport, ok := client.Transport.(*http.Transport)
			if !ok || transport == nil {
				t.Fatalf("client.Transport = %T, want non-nil *http.Transport", client.Transport)
			}
			if transport.Proxy != nil {
				t.Fatalf("expected transport.Proxy == nil for %q mode", mode)
			}
		})
	}
}

func TestFetchAntigravityLatestVersionInvalidProxyDoesNotFallBackDirect(t *testing.T) {
	var manifestHits atomic.Int32
	manifest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		manifestHits.Add(1)
		_, _ = w.Write([]byte("version: 2.35.0\n"))
	}))
	defer manifest.Close()

	restoreURL := overrideAntigravityVersionURLsForTest(t, manifest.URL)
	defer restoreURL()
	restoreProxy := setAntigravityVersionProxyURLForTest("ftp://secret-user:secret-pass@127.0.0.1:21")
	defer restoreProxy()

	_, errFetch := fetchAntigravityLatestVersion(context.Background())
	if errFetch == nil {
		t.Fatal("fetchAntigravityLatestVersion() error = nil, want error for invalid proxy")
	}
	if strings.Contains(errFetch.Error(), "secret-user") || strings.Contains(errFetch.Error(), "secret-pass") {
		t.Fatalf("error leaked proxy credentials: %v", errFetch)
	}
	if hits := manifestHits.Load(); hits != 0 {
		t.Fatalf("manifest server received %d direct requests on invalid proxy, want 0", hits)
	}
}

func TestRefreshAntigravityVersionCancelledContextPreservesCache(t *testing.T) {
	restoreCache := overrideAntigravityVersionCacheForTest(t, "2.41.0", time.Now().Add(time.Hour))
	defer restoreCache()
	restoreProxy := setAntigravityVersionProxyURLForTest("")
	defer restoreProxy()

	manifest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unexpected call", http.StatusInternalServerError)
	}))
	defer manifest.Close()

	restoreURL := overrideAntigravityVersionURLsForTest(t, manifest.URL)
	defer restoreURL()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	refreshAntigravityVersion(ctx)

	if got := AntigravityLatestVersion(); got != "2.41.0" {
		t.Fatalf("AntigravityLatestVersion() = %q, want preserved cached %q", got, "2.41.0")
	}
}

func TestAntigravityVersionMinimumFloor2400(t *testing.T) {
	t.Run("stale manifest below 2.40.0 floors to 2.40.0 and CL 1042482837", func(t *testing.T) {
		restoreCache := overrideAntigravityVersionCacheForTest(t, "", time.Time{})
		defer restoreCache()
		restoreProxy := setAntigravityVersionProxyURLForTest("")
		defer restoreProxy()

		manifest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/yaml")
			_, _ = w.Write([]byte("version: 2.39.0\npath: Antigravity-arm64-mac.zip\n"))
		}))
		defer manifest.Close()

		restoreURL := overrideAntigravityVersionURLsForTest(t, manifest.URL)
		defer restoreURL()

		refreshAntigravityVersion(context.Background())

		if got := AntigravityLatestVersion(); got != "2.40.0" {
			t.Fatalf("AntigravityLatestVersion() = %q, want %q", got, "2.40.0")
		}
		wantUA := "antigravity/hub/2.40.0 (aidev_client; os_type=darwin; arch=arm64; cl=1042482837)"
		if gotUA := AntigravityUserAgent(); gotUA != wantUA {
			t.Fatalf("AntigravityUserAgent() = %q, want %q", gotUA, wantUA)
		}
	})

	t.Run("newer manifest above 2.40.0 still upgrades", func(t *testing.T) {
		restoreCache := overrideAntigravityVersionCacheForTest(t, "", time.Time{})
		defer restoreCache()
		restoreProxy := setAntigravityVersionProxyURLForTest("")
		defer restoreProxy()

		manifest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/yaml")
			_, _ = w.Write([]byte("version: 2.41.0\npath: Antigravity-arm64-mac.zip\n"))
		}))
		defer manifest.Close()

		restoreURL := overrideAntigravityVersionURLsForTest(t, manifest.URL)
		defer restoreURL()

		refreshAntigravityVersion(context.Background())

		if got := AntigravityLatestVersion(); got != "2.41.0" {
			t.Fatalf("AntigravityLatestVersion() = %q, want %q", got, "2.41.0")
		}
	})
}

func setAntigravityVersionProxyURLForTest(proxyURL string) func() {
	antigravityVersionMu.Lock()
	old := antigravityVersionProxyURL
	oldProvider := antigravityVersionProxyProvider
	antigravityVersionProxyURL = proxyURL
	antigravityVersionProxyProvider = nil
	antigravityVersionMu.Unlock()
	return func() {
		antigravityVersionMu.Lock()
		antigravityVersionProxyURL = old
		antigravityVersionProxyProvider = oldProvider
		antigravityVersionMu.Unlock()
	}
}

func setAntigravityDefaultPlatformForTest(t *testing.T, platform string) {
	t.Helper()
	previous, _ := antigravityDefaultPlatform.Load().(string)
	SetAntigravityDefaultPlatform(platform)
	t.Cleanup(func() { SetAntigravityDefaultPlatform(previous) })
}

func TestAntigravityUserAgentUsesConfiguredPlatformWhenCallerPassesNone(t *testing.T) {
	setAntigravityDefaultPlatformForTest(t, "linux/amd64")

	for _, ua := range []string{AntigravityUserAgent(), AntigravityUserAgentForPlatform("")} {
		if !strings.Contains(ua, "os_type=linux; arch=amd64") {
			t.Fatalf("user agent = %q, want the configured linux/amd64 platform", ua)
		}
	}
	if ua := AntigravityUserAgentForPlatform("windows/amd64"); !strings.Contains(ua, "os_type=windows; arch=amd64") {
		t.Fatalf("explicit platform user agent = %q, want windows/amd64", ua)
	}
}

func TestAntigravityUserAgentDefaultsToHubPlatformWithoutConfiguration(t *testing.T) {
	setAntigravityDefaultPlatformForTest(t, "")

	if ua := AntigravityUserAgent(); !strings.Contains(ua, antigravityHubPlatform) {
		t.Fatalf("user agent = %q, want %q", ua, antigravityHubPlatform)
	}
}

func TestFetchAntigravityLatestVersionReadsLinuxFeedForLinuxPlatform(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/manifest/latest-x64-linux.yml":
			_, _ = w.Write([]byte("version: 2.39.0\npath: Antigravity-x64-linux.tar.gz\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	restore := overrideAntigravityVersionURLsForTest(t, server.URL+"/manifest/latest-arm64-mac.yml")
	defer restore()
	setAntigravityDefaultPlatformForTest(t, "linux/amd64")

	version, errFetch := fetchAntigravityLatestVersion(context.Background())
	if errFetch != nil {
		t.Fatalf("fetchAntigravityLatestVersion() error = %v", errFetch)
	}
	if version != "2.39.0" {
		t.Fatalf("fetchAntigravityLatestVersion() = %q, want %q", version, "2.39.0")
	}
}

func TestAntigravityManifestURLForPlatform(t *testing.T) {
	const mac = "https://example.test/manifest/latest-arm64-mac.yml"
	cases := map[string]string{
		"":              mac,
		"darwin/arm64":  mac,
		"windows/amd64": mac,
		"linux/amd64":   "https://example.test/manifest/latest-x64-linux.yml",
	}
	for platform, want := range cases {
		if got := antigravityManifestURLForPlatform(mac, platform); got != want {
			t.Errorf("antigravityManifestURLForPlatform(%q) = %q, want %q", platform, got, want)
		}
	}
}

func TestAntigravityALPNProtocolsFollowConfiguredPlatform(t *testing.T) {
	setAntigravityDefaultPlatformForTest(t, "linux/amd64")
	if got := AntigravityALPNProtocols(); len(got) != 1 || got[0] != "http/1.1" {
		t.Fatalf("AntigravityALPNProtocols() on linux/amd64 = %v, want [http/1.1]", got)
	}
	setAntigravityDefaultPlatformForTest(t, "darwin/arm64")
	if got := AntigravityALPNProtocols(); got != nil {
		t.Fatalf("AntigravityALPNProtocols() on darwin/arm64 = %v, want none", got)
	}
}

func TestAntigravityALPNProtocolsForPlatformAndUserAgent(t *testing.T) {
	setAntigravityDefaultPlatformForTest(t, "")

	if got := AntigravityALPNProtocolsForPlatform("linux/amd64"); len(got) != 1 || got[0] != "http/1.1" {
		t.Fatalf("ForPlatform(linux/amd64) = %v, want [http/1.1]", got)
	}
	if got := AntigravityALPNProtocolsForPlatform(""); got != nil {
		t.Fatalf("ForPlatform(\"\") with no default = %v, want none", got)
	}
	linuxUA := "antigravity/hub/2.39.0 (aidev_client; os_type=linux; arch=amd64; cl=1038497264)"
	if got := AntigravityALPNProtocolsForUserAgent(linuxUA); len(got) != 1 || got[0] != "http/1.1" {
		t.Fatalf("ForUserAgent(linux) = %v, want [http/1.1]", got)
	}
	if got := AntigravityALPNProtocolsForUserAgent("antigravity/hub/2.39.0 (aidev_client; os_type=darwin; arch=arm64)"); got != nil {
		t.Fatalf("ForUserAgent(darwin) = %v, want none", got)
	}
	setAntigravityDefaultPlatformForTest(t, "linux/amd64")
	if got := AntigravityALPNProtocolsForUserAgent("custom-client/1.0"); len(got) != 1 {
		t.Fatalf("ForUserAgent(no platform) = %v, want the configured default", got)
	}
}

func TestAntigravityPlatformFromUserAgentForms(t *testing.T) {
	SetAntigravityDefaultPlatform("")
	for ua, want := range map[string]string{
		"antigravity/hub/2.39.0 (aidev_client; os_type=linux; arch=amd64; cl=1038497264)": "linux/amd64",
		"Antigravity/Hub/2.39.0 (aidev_client; OS_TYPE=Linux;arch=amd64)":                 "linux/amd64",
		"antigravity/2.36.0 linux/amd64":                                                  "linux/amd64",
		"antigravity/1.23.2 windows/amd64":                                                "windows/amd64",
		"antigravity/9.9.9 fresh/custom":                                                  "",
		"Go-http-client/1.1":                                                              "",
	} {
		got, ok := AntigravityPlatformFromUserAgent(ua)
		if got != want || ok != (want != "") {
			t.Errorf("AntigravityPlatformFromUserAgent(%q) = %q, %v; want %q", ua, got, ok, want)
		}
	}
	if got := AntigravityALPNProtocolsForUserAgent("antigravity/2.36.0 linux/amd64"); len(got) != 1 || got[0] != "http/1.1" {
		t.Fatalf("ALPN for a Linux UA in the short form = %v, want [http/1.1]", got)
	}
}

func TestAntigravityEffectivePlatform(t *testing.T) {
	SetAntigravityDefaultPlatform("")
	t.Cleanup(func() { SetAntigravityDefaultPlatform("") })
	if got := AntigravityEffectivePlatform(""); got != "darwin/arm64" {
		t.Fatalf("AntigravityEffectivePlatform(\"\") with nothing configured = %q, want darwin/arm64", got)
	}
	SetAntigravityDefaultPlatform("linux/amd64")
	if got := AntigravityEffectivePlatform(""); got != "linux/amd64" {
		t.Fatalf("AntigravityEffectivePlatform(\"\") = %q, want the configured linux/amd64", got)
	}
	if got := AntigravityEffectivePlatform("windows/amd64"); got != "windows/amd64" {
		t.Fatalf("AntigravityEffectivePlatform(windows/amd64) = %q, want it unchanged", got)
	}
}
