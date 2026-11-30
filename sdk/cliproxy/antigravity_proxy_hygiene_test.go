package cliproxy

import (
	"strings"
	"testing"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

func stubAntigravityEnvProxy(t *testing.T, active bool) {
	t.Helper()
	orig := antigravityEnvProxyActive
	antigravityEnvProxyActive = func([]string) bool { return active }
	t.Cleanup(func() { antigravityEnvProxyActive = orig })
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
	bareIDs, counts := collectAntigravityEgress(hygieneFixture(), "")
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
	bareIDs, counts := collectAntigravityEgress(hygieneFixture(), "socks5://9.9.9.9:1080")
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
	bareIDs, counts := collectAntigravityEgress(hygieneFixture(), "")
	bare := bareSet(bareIDs)
	if bare["a"] {
		t.Fatalf("a inherits the environment proxy and must not be bare: %v", bareIDs)
	}
	if !bare["d"] {
		t.Fatalf("explicit direct d bypasses the environment proxy and must stay bare")
	}
	if counts[antigravityEgressEnv] != 1 {
		t.Fatalf("expected 1 account on env egress, got %d", counts[antigravityEgressEnv])
	}
}

func TestCollectAntigravityEgressMalformedAuthProxy(t *testing.T) {
	auths := []*coreauth.Auth{{ID: "m", Provider: "antigravity", ProxyURL: "::not a proxy::"}}

	// Malformed value wins over a valid global proxy at runtime and falls back to
	// the inherited transport: without an env proxy that is bare egress.
	stubAntigravityEnvProxy(t, false)
	bareIDs, counts := collectAntigravityEgress(auths, "socks5://9.9.9.9:1080")
	if len(bareIDs) != 1 || bareIDs[0] != "m" || counts["proxy:socks5://9.9.9.9:1080"] != 0 {
		t.Fatalf("malformed per-account proxy must not count as global egress: bare=%v counts=%v", bareIDs, counts)
	}

	// With an inherited env proxy it egresses through that proxy instead.
	stubAntigravityEnvProxy(t, true)
	bareIDs, counts = collectAntigravityEgress(auths, "socks5://9.9.9.9:1080")
	if len(bareIDs) != 0 || counts[antigravityEgressEnv] != 1 {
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
	_, counts := collectAntigravityEgress(auths, proxy)
	if counts["proxy:"+proxy] != 2 {
		t.Fatalf("global and explicit same proxy must share one bucket, got %v", counts)
	}
}

func TestCollectAntigravityEgressProbesEachCredentialTarget(t *testing.T) {
	orig := antigravityEnvProxyActive
	t.Cleanup(func() { antigravityEnvProxyActive = orig })
	var probed [][]string
	antigravityEnvProxyActive = func(targets []string) bool {
		probed = append(probed, targets)
		return false
	}
	auths := []*coreauth.Auth{
		{ID: "default", Provider: "antigravity"},
		{ID: "custom", Provider: "antigravity", Attributes: map[string]string{"base_url": "https://custom-ccpa.example.com"}},
	}
	collectAntigravityEgress(auths, "")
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
	bareIDs, _ := collectAntigravityEgress(auths, "")
	if len(bareIDs) != 1 || bareIDs[0] != "on" {
		t.Fatalf("status-disabled credential must be ignored, got %v", bareIDs)
	}
}

func TestWarnAntigravityProxyHygieneForgetsResolvedWarnings(t *testing.T) {
	stubAntigravityEnvProxy(t, false)
	s := &Service{}
	s.warnAntigravityProxyHygiene([]*coreauth.Auth{{ID: "x", Provider: "antigravity"}}, "")
	if !s.hasAntigravityHygieneWarnings() {
		t.Fatal("bare credential must be remembered as warned")
	}
	// The credential is removed: the resolved warning must be forgotten so a
	// recreated bare credential warns again.
	s.warnAntigravityProxyHygiene(nil, "")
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
	warnings := antigravityHygieneWarnings(auths, "")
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

	s.warnAntigravityProxyHygiene(bare, "")
	s.warnAntigravityProxyHygiene(bare, "")
	if got := count(); got != 1 {
		t.Fatalf("repeated identical state must log once, got %d", got)
	}

	withOther := append([]*coreauth.Auth{{ID: "ok", Provider: "antigravity", ProxyURL: "socks5://1.2.3.4:1080"}}, bare...)
	s.warnAntigravityProxyHygiene(withOther, "")
	if got := count(); got != 1 {
		t.Fatalf("unrelated update must not re-log existing warning, got %d", got)
	}

	s.warnAntigravityProxyHygiene(nil, "")
	s.warnAntigravityProxyHygiene(bare, "")
	if got := count(); got != 2 {
		t.Fatalf("resolved warning must re-fire when it returns, got %d", got)
	}
}
