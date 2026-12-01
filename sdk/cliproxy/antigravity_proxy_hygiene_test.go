package cliproxy

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

const testEnvProxyEndpoint = "http://env-proxy:8080"

func hygieneCfg(proxyURL string) *config.Config {
	cfg := &config.Config{}
	cfg.ProxyURL = proxyURL
	return cfg
}

func stubAntigravityEnvProxy(t *testing.T, active bool) {
	t.Helper()
	orig := antigravityEnvProxyEndpoints
	antigravityEnvProxyEndpoints = func(targets []string) []string {
		endpoints := make([]string, len(targets))
		for i := range endpoints {
			if active {
				endpoints[i] = testEnvProxyEndpoint
			}
		}
		return endpoints
	}
	t.Cleanup(func() { antigravityEnvProxyEndpoints = orig })
}

func bareSet(ids []string) map[string]bool {
	m := map[string]bool{}
	for _, id := range ids {
		m[id] = true
	}
	return m
}

func hygieneFixture() []*coreauth.Auth {
	return []*coreauth.Auth{
		{ID: "a", Provider: "antigravity"},                                    // nothing configured
		{ID: "b", Provider: "antigravity", ProxyURL: "socks5://1.2.3.4:1080"}, // distinct proxy
		{ID: "c", Provider: "antigravity", ProxyURL: "socks5://1.2.3.4:1080"}, // shares b's proxy
		{ID: "d", Provider: "antigravity", ProxyURL: "direct"},                // explicit direct
		{ID: "e", Provider: "antigravity", Disabled: true},                    // ignored (disabled)
		{ID: "f", Provider: "gemini"},                                         // ignored (not antigravity)
	}
}

func TestCollectAntigravityEgressNoProxyAnywhere(t *testing.T) {
	stubAntigravityEnvProxy(t, false)
	bareIDs, counts := collectAntigravityEgress(hygieneFixture(), hygieneCfg(""))
	bare := bareSet(bareIDs)
	if !bare["a"] || !bare["d"] {
		t.Fatalf("expected a and d bare, got %v", bareIDs)
	}
	if bare["b"] || bare["c"] || bare["e"] || bare["f"] {
		t.Fatalf("unexpected bare set %v", bareIDs)
	}
	if counts["proxy:socks5://1.2.3.4:1080"] != 2 {
		t.Fatalf("expected shared proxy count 2, got %d", counts["proxy:socks5://1.2.3.4:1080"])
	}
}

func TestCollectAntigravityEgressGlobalProxy(t *testing.T) {
	stubAntigravityEnvProxy(t, false)
	bareIDs, counts := collectAntigravityEgress(hygieneFixture(), hygieneCfg("socks5://9.9.9.9:1080"))
	bare := bareSet(bareIDs)
	if bare["a"] {
		t.Fatalf("with global proxy, a should route via global, not bare: %v", bareIDs)
	}
	if !bare["d"] {
		t.Fatalf("explicit direct d must stay bare even with a global proxy")
	}
	if counts["proxy:socks5://9.9.9.9:1080"] != 1 {
		t.Fatalf("expected 1 account on global egress, got %d", counts["proxy:socks5://9.9.9.9:1080"])
	}
}

func TestCollectAntigravityEgressInheritedEnvProxy(t *testing.T) {
	// HTTPS_PROXY-style inherited egress: unconfigured credentials are proxied,
	// so they must not be reported as bare (no false real-IP warning).
	stubAntigravityEnvProxy(t, true)
	bareIDs, counts := collectAntigravityEgress(hygieneFixture(), hygieneCfg(""))
	bare := bareSet(bareIDs)
	if bare["a"] {
		t.Fatalf("a inherits the environment proxy and must not be bare: %v", bareIDs)
	}
	if !bare["d"] {
		t.Fatalf("explicit direct d bypasses the environment proxy and must stay bare")
	}
	if counts["proxy:"+testEnvProxyEndpoint] != 1 {
		t.Fatalf("expected 1 account on env egress, got %d", counts["proxy:"+testEnvProxyEndpoint])
	}
}

func TestCollectAntigravityEgressMalformedAuthProxy(t *testing.T) {
	auths := []*coreauth.Auth{{ID: "m", Provider: "antigravity", ProxyURL: "::not a proxy::"}}

	// Malformed value wins over a valid global proxy at runtime and falls back to
	// the inherited transport: without an env proxy that is bare egress.
	stubAntigravityEnvProxy(t, false)
	bareIDs, counts := collectAntigravityEgress(auths, hygieneCfg("socks5://9.9.9.9:1080"))
	if len(bareIDs) != 1 || bareIDs[0] != "m" || counts["proxy:socks5://9.9.9.9:1080"] != 0 {
		t.Fatalf("malformed per-account proxy must not count as global egress: bare=%v counts=%v", bareIDs, counts)
	}

	// With an inherited env proxy it egresses through that proxy instead.
	stubAntigravityEnvProxy(t, true)
	bareIDs, counts = collectAntigravityEgress(auths, hygieneCfg("socks5://9.9.9.9:1080"))
	if len(bareIDs) != 0 || counts["proxy:"+testEnvProxyEndpoint] != 1 {
		t.Fatalf("malformed proxy with env proxy should be env egress: bare=%v counts=%v", bareIDs, counts)
	}
}

func TestCollectAntigravityEgressMergesGlobalAndExplicitSameProxy(t *testing.T) {
	stubAntigravityEnvProxy(t, false)
	const proxy = "socks5://9.9.9.9:1080"
	auths := []*coreauth.Auth{
		{ID: "inherits", Provider: "antigravity"},
		{ID: "explicit", Provider: "antigravity", ProxyURL: proxy},
	}
	_, counts := collectAntigravityEgress(auths, hygieneCfg(proxy))
	if counts["proxy:"+proxy] != 2 {
		t.Fatalf("global and explicit same proxy must share one bucket, got %v", counts)
	}
}

func TestCollectAntigravityEgressProbesEachCredentialTarget(t *testing.T) {
	orig := antigravityEnvProxyEndpoints
	t.Cleanup(func() { antigravityEnvProxyEndpoints = orig })
	var probed [][]string
	antigravityEnvProxyEndpoints = func(targets []string) []string {
		probed = append(probed, targets)
		return make([]string, len(targets))
	}
	auths := []*coreauth.Auth{
		{ID: "default", Provider: "antigravity"},
		{ID: "custom", Provider: "antigravity", Attributes: map[string]string{"base_url": "https://custom-ccpa.example.com"}},
	}
	collectAntigravityEgress(auths, hygieneCfg(""))
	if len(probed) != 2 {
		t.Fatalf("expected a separate probe per distinct target set, got %v", probed)
	}
	found := false
	for _, p := range probed {
		for _, target := range p {
			if strings.Contains(target, "custom-ccpa.example.com") {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("a non-AICode custom base_url must be probed as the effective target, got %v", probed)
	}
}

func TestCollectAntigravityEgressSkipsStatusDisabled(t *testing.T) {
	stubAntigravityEnvProxy(t, false)
	auths := []*coreauth.Auth{
		{ID: "off", Provider: "antigravity", Status: coreauth.StatusDisabled},
		{ID: "on", Provider: "antigravity"},
	}
	bareIDs, _ := collectAntigravityEgress(auths, hygieneCfg(""))
	if len(bareIDs) != 1 || bareIDs[0] != "on" {
		t.Fatalf("status-disabled credential must be ignored, got %v", bareIDs)
	}
}

func TestWarnAntigravityProxyHygieneForgetsResolvedWarnings(t *testing.T) {
	stubAntigravityEnvProxy(t, false)
	s := &Service{}
	s.warnAntigravityProxyHygiene([]*coreauth.Auth{{ID: "x", Provider: "antigravity"}}, hygieneCfg(""))
	if !s.hasAntigravityHygieneWarnings() {
		t.Fatal("bare credential must be remembered as warned")
	}
	// The credential is removed: the resolved warning must be forgotten so a
	// recreated bare credential warns again.
	s.warnAntigravityProxyHygiene(nil, hygieneCfg(""))
	if s.hasAntigravityHygieneWarnings() {
		t.Fatal("resolved warning must be forgotten")
	}
}

func TestAntigravityHygieneWarningsAvoidVerifiedIPClaims(t *testing.T) {
	stubAntigravityEnvProxy(t, false)
	auths := []*coreauth.Auth{
		{ID: "a", Provider: "antigravity", ProxyURL: "socks5://1.2.3.4:1080"},
		{ID: "b", Provider: "antigravity", ProxyURL: "socks5://1.2.3.4:1080"},
		{ID: "c", Provider: "antigravity"},
	}
	warnings := antigravityHygieneWarnings(auths, hygieneCfg(""))
	if len(warnings) != 2 {
		t.Fatalf("expected bare and shared warnings, got %v", warnings)
	}
	for _, w := range warnings {
		if strings.Contains(w, "same IP") || strings.Contains(w, "real IP") {
			t.Fatalf("warning must not claim a verified IP: %q", w)
		}
	}
}

func TestWarnAntigravityProxyHygieneDedupesAndForgetsResolved(t *testing.T) {
	stubAntigravityEnvProxy(t, false)
	hook := logtest.NewGlobal()
	t.Cleanup(hook.Reset)
	s := &Service{}
	bare := []*coreauth.Auth{{ID: "a", Provider: "antigravity"}}

	count := func() int {
		n := 0
		for _, e := range hook.AllEntries() {
			if strings.Contains(e.Message, "antigravity egress hygiene") {
				n++
			}
		}
		return n
	}

	s.warnAntigravityProxyHygiene(bare, hygieneCfg(""))
	s.warnAntigravityProxyHygiene(bare, hygieneCfg(""))
	if got := count(); got != 1 {
		t.Fatalf("repeated identical state must log once, got %d", got)
	}

	withOther := append([]*coreauth.Auth{{ID: "ok", Provider: "antigravity", ProxyURL: "socks5://1.2.3.4:1080"}}, bare...)
	s.warnAntigravityProxyHygiene(withOther, hygieneCfg(""))
	if got := count(); got != 1 {
		t.Fatalf("unrelated update must not re-log existing warning, got %d", got)
	}

	s.warnAntigravityProxyHygiene(nil, hygieneCfg(""))
	s.warnAntigravityProxyHygiene(bare, hygieneCfg(""))
	if got := count(); got != 2 {
		t.Fatalf("resolved warning must re-fire when it returns, got %d", got)
	}
}

func TestCollectAntigravityEgressKeysEnvProxyByEndpoint(t *testing.T) {
	orig := antigravityEnvProxyEndpoints
	t.Cleanup(func() { antigravityEnvProxyEndpoints = orig })
	// http and https base URLs resolve to different environment proxies.
	antigravityEnvProxyEndpoints = func(targets []string) []string {
		endpoints := make([]string, len(targets))
		for i, target := range targets {
			if strings.HasPrefix(target, "http://") {
				endpoints[i] = "http://http-proxy:3128"
			} else {
				endpoints[i] = "http://https-proxy:3128"
			}
		}
		return endpoints
	}
	stubAntigravityEgressTargets(t, map[string][]string{
		"plain": {"http://custom-a.example.com"},
		"tls":   {"https://custom-b.example.com"},
	})
	auths := []*coreauth.Auth{
		{ID: "plain", Provider: "antigravity"},
		{ID: "tls", Provider: "antigravity"},
	}
	_, counts := collectAntigravityEgress(auths, hygieneCfg(""))
	if counts["proxy:http://http-proxy:3128"] != 1 || counts["proxy:http://https-proxy:3128"] != 1 {
		t.Fatalf("credentials on different environment proxies must not share a bucket: %v", counts)
	}
}

func TestCollectAntigravityEgressCountsEachInheritedEndpointSeparately(t *testing.T) {
	orig := antigravityEnvProxyEndpoints
	t.Cleanup(func() { antigravityEnvProxyEndpoints = orig })
	antigravityEnvProxyEndpoints = func(targets []string) []string {
		endpoints := make([]string, len(targets))
		for i, target := range targets {
			if strings.HasPrefix(target, "http://") {
				endpoints[i] = "http://http-proxy:3128"
			} else {
				endpoints[i] = "http://https-proxy:3128"
			}
		}
		return endpoints
	}
	// In auto mode both credentials also reach the HTTPS AICode hosts.
	stubAntigravityEgressTargets(t, map[string][]string{
		"http-ccpa":  {"http://custom-a.example.com", "https://aicode.googleapis.com"},
		"https-ccpa": {"https://custom-b.example.com", "https://aicode.googleapis.com"},
	})
	auths := []*coreauth.Auth{
		{ID: "http-ccpa", Provider: "antigravity"},
		{ID: "https-ccpa", Provider: "antigravity"},
	}
	_, counts := collectAntigravityEgress(auths, hygieneCfg(""))
	// Both credentials reach the AICode hosts over HTTPS, so both use the https
	// proxy; only the first also uses the http proxy for its CCPA base.
	if counts["proxy:http://https-proxy:3128"] != 2 {
		t.Fatalf("both credentials share the https proxy for AICode traffic: %v", counts)
	}
	if counts["proxy:http://http-proxy:3128"] != 1 {
		t.Fatalf("only the http CCPA credential uses the http proxy: %v", counts)
	}
}

func TestCollectAntigravityEgressSkipsAICodeHostsWhenV1InternalForced(t *testing.T) {
	t.Setenv("USE_AICODE", "")
	orig := antigravityEnvProxyEndpoints
	t.Cleanup(func() { antigravityEnvProxyEndpoints = orig })
	// The CCPA host is proxied; AICode hosts are exempted by NO_PROXY.
	antigravityEnvProxyEndpoints = func(targets []string) []string {
		endpoints := make([]string, len(targets))
		for i, target := range targets {
			if strings.Contains(target, "cloudcode-pa") {
				endpoints[i] = testEnvProxyEndpoint
			}
		}
		return endpoints
	}
	auths := []*coreauth.Auth{{ID: "a", Provider: "antigravity"}}
	if bareIDs, _ := collectAntigravityEgress(auths, hygieneCfg("")); len(bareIDs) != 0 {
		t.Fatalf("v1internal traffic never reaches AICode hosts, so no bare warning is due: %v", bareIDs)
	}
	cfg := hygieneCfg("")
	cfg.Antigravity.AICodeEndpointMode = "auto"
	if bareIDs, _ := collectAntigravityEgress(auths, cfg); len(bareIDs) != 1 {
		t.Fatalf("auto mode can reach direct AICode hosts, so a bare warning is due: %v", bareIDs)
	}
}

func TestCollectAntigravityEgressEnvProxyMergesWithSameExplicitProxy(t *testing.T) {
	stubAntigravityEnvProxy(t, true)
	auths := []*coreauth.Auth{
		{ID: "inherits", Provider: "antigravity"},
		{ID: "explicit", Provider: "antigravity", ProxyURL: testEnvProxyEndpoint},
	}
	_, counts := collectAntigravityEgress(auths, hygieneCfg(""))
	if counts["proxy:"+testEnvProxyEndpoint] != 2 {
		t.Fatalf("inherited and explicit identical proxy must share one bucket: %v", counts)
	}
}

func TestAntigravityHygieneWarningsRedactCommaPasswords(t *testing.T) {
	stubAntigravityEnvProxy(t, false)
	const proxy = "http://alice:1234,rest@proxy.example.com:8080"
	auths := []*coreauth.Auth{
		{ID: "a", Provider: "antigravity", ProxyURL: proxy},
		{ID: "b", Provider: "antigravity", ProxyURL: proxy},
	}
	for _, w := range antigravityHygieneWarnings(auths, hygieneCfg("")) {
		if strings.Contains(w, "1234") || strings.Contains(w, "alice") || strings.Contains(w, "rest@") {
			t.Fatalf("warning leaks proxy credentials: %q", w)
		}
	}
}

// stubAntigravityEgressTargets pins each credential's effective targets by ID.
func stubAntigravityEgressTargets(t *testing.T, byID map[string][]string) {
	t.Helper()
	orig := antigravityEgressTargets
	antigravityEgressTargets = func(_ *config.Config, auth *coreauth.Auth) []string {
		return byID[auth.ID]
	}
	t.Cleanup(func() { antigravityEgressTargets = orig })
}

func TestCollectAntigravityEgressCanonicalizesExplicitProxyWithEnvProxy(t *testing.T) {
	orig := antigravityEnvProxyEndpoints
	t.Cleanup(func() { antigravityEnvProxyEndpoints = orig })
	antigravityEnvProxyEndpoints = func(targets []string) []string {
		endpoints := make([]string, len(targets))
		for i := range endpoints {
			endpoints[i] = canonicalAntigravityProxyEndpoint("http://alice:pw@proxy.example:8080")
		}
		return endpoints
	}
	auths := []*coreauth.Auth{
		{ID: "inherits", Provider: "antigravity"},
		{ID: "explicit", Provider: "antigravity", ProxyURL: "http://alice:pw@Proxy.Example:8080/"},
	}
	_, counts := collectAntigravityEgress(auths, hygieneCfg(""))
	if counts["proxy:http://proxy.example:8080"] != 2 {
		t.Fatalf("inherited and explicit forms of one proxy must share a bucket: %v", counts)
	}
	for key := range counts {
		if strings.Contains(key, "alice") || strings.Contains(key, "pw") {
			t.Fatalf("egress keys must not carry proxy credentials: %q", key)
		}
	}
}

func TestAntigravityEnvProxyEndpointsUseRuntimeTransportProxy(t *testing.T) {
	orig := antigravityInheritedProxyFunc
	t.Cleanup(func() { antigravityInheritedProxyFunc = orig })
	// An embedder disabled proxying on the default transport: the runtime connects
	// directly regardless of HTTPS_PROXY, so every target is direct.
	antigravityInheritedProxyFunc = func() func(*http.Request) (*url.URL, error) { return nil }
	if got := antigravityEnvProxyEndpoints([]string{"https://daily-cloudcode-pa.googleapis.com"}); got[0] != "" {
		t.Fatalf("a nil runtime proxy function means direct egress, got %q", got[0])
	}
	// A custom proxy function on the runtime transport is honored as-is.
	antigravityInheritedProxyFunc = func() func(*http.Request) (*url.URL, error) {
		return func(*http.Request) (*url.URL, error) { return url.Parse("http://custom-proxy:3128") }
	}
	if got := antigravityEnvProxyEndpoints([]string{"https://daily-cloudcode-pa.googleapis.com"}); got[0] != "http://custom-proxy:3128" {
		t.Fatalf("the runtime transport proxy must be used, got %q", got[0])
	}
}
