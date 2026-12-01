package cliproxy

import (
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

func hygieneCfg(proxyURL string) *config.Config {
	cfg := &config.Config{}
	cfg.ProxyURL = proxyURL
	return cfg
}

func hygieneFixture() []*coreauth.Auth {
	return []*coreauth.Auth{
		{ID: "a", Provider: "antigravity"},                                    // nothing configured
		{ID: "b", Provider: "antigravity", ProxyURL: "socks5://1.2.3.4:1080"}, // distinct proxy
		{ID: "c", Provider: "antigravity", ProxyURL: "socks5://1.2.3.4:1080"}, // shares b's proxy
		{ID: "d", Provider: "antigravity", ProxyURL: "direct"},                // explicit direct
		{ID: "e", Provider: "antigravity", Disabled: true},                    // ignored (disabled)
		{ID: "f", Provider: "gemini"},                                         // ignored (not antigravity)
		{ID: "g", Provider: "antigravity", Status: coreauth.StatusDisabled},   // ignored (status-disabled)
	}
}

func TestCollectAntigravityEgressNoGlobalProxy(t *testing.T) {
	report := collectAntigravityEgress(hygieneFixture(), hygieneCfg(""))
	if strings.Join(report.inheritedIDs, ",") != "a" {
		t.Fatalf("inherited = %v, want [a]", report.inheritedIDs)
	}
	if strings.Join(report.directIDs, ",") != "d" {
		t.Fatalf("direct = %v, want [d]", report.directIDs)
	}
	if report.proxyCounts["socks5://1.2.3.4:1080"] != 2 {
		t.Fatalf("expected b and c to share one proxy, got %v", report.proxyCounts)
	}
}

func TestCollectAntigravityEgressGlobalProxyCoversUnconfigured(t *testing.T) {
	report := collectAntigravityEgress(hygieneFixture(), hygieneCfg("socks5://9.9.9.9:1080"))
	if len(report.inheritedIDs) != 0 {
		t.Fatalf("a credential covered by the global proxy is not inherited: %v", report.inheritedIDs)
	}
	if report.proxyCounts["socks5://9.9.9.9:1080"] != 1 {
		t.Fatalf("a should use the global proxy, got %v", report.proxyCounts)
	}
	if strings.Join(report.directIDs, ",") != "d" {
		t.Fatalf("explicit direct must win over the global proxy: %v", report.directIDs)
	}
}

func TestCollectAntigravityEgressGlobalDirect(t *testing.T) {
	report := collectAntigravityEgress([]*coreauth.Auth{{ID: "a", Provider: "antigravity"}}, hygieneCfg("direct"))
	if strings.Join(report.directIDs, ",") != "a" {
		t.Fatalf("a global direct setting makes unconfigured credentials direct: %+v", report)
	}
}

func TestCollectAntigravityEgressMalformedAuthProxy(t *testing.T) {
	auths := []*coreauth.Auth{{ID: "m", Provider: "antigravity", ProxyURL: "::not a proxy::"}}
	report := collectAntigravityEgress(auths, hygieneCfg("socks5://9.9.9.9:1080"))
	if strings.Join(report.invalidIDs, ",") != "m" || len(report.inheritedIDs) != 0 {
		t.Fatalf("a malformed per-account value wins over the global proxy and is reported as invalid only: %+v", report)
	}
	for _, w := range antigravityHygieneWarnings(auths, hygieneCfg("socks5://9.9.9.9:1080")) {
		if strings.Contains(w, "has no proxy configured") {
			t.Fatalf("a credential with a malformed proxy_url must not be called unconfigured: %q", w)
		}
	}
	if report.proxyCounts["socks5://9.9.9.9:1080"] != 0 {
		t.Fatalf("malformed per-account proxy must not count as global egress: %v", report.proxyCounts)
	}
}

func TestCollectAntigravityEgressMergesGlobalAndExplicitSameProxy(t *testing.T) {
	auths := []*coreauth.Auth{
		{ID: "inherits", Provider: "antigravity"},
		{ID: "explicit", Provider: "antigravity", ProxyURL: "http://alice:pw@Proxy.Example:8080/"},
	}
	report := collectAntigravityEgress(auths, hygieneCfg("http://bob:secret@proxy.example:8080"))
	if report.proxyCounts["http://proxy.example:8080"] != 2 {
		t.Fatalf("global and explicit forms of one proxy must share a bucket: %v", report.proxyCounts)
	}
	for endpoint := range report.proxyCounts {
		if strings.Contains(endpoint, "alice") || strings.Contains(endpoint, "secret") {
			t.Fatalf("egress keys must not carry proxy credentials: %q", endpoint)
		}
	}
}

func TestAntigravityHygieneWarningsWording(t *testing.T) {
	warnings := antigravityHygieneWarnings(hygieneFixture(), hygieneCfg(""))
	joined := strings.Join(warnings, "\n")
	for _, want := range []string{
		"credential a has no proxy configured",
		"actual egress is not verified",
		"credential d is configured to connect directly",
		"2 credentials share proxy endpoint socks5://1.2.3.4:1080",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in warnings:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "same IP") || strings.Contains(joined, "real IP") {
		t.Fatalf("warnings must not claim a verified IP:\n%s", joined)
	}
}

func TestAntigravityHygieneWarningsRedactCommaPasswords(t *testing.T) {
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

func TestWarnAntigravityProxyHygieneDedupesAndForgetsResolved(t *testing.T) {
	hook := logtest.NewGlobal()
	t.Cleanup(hook.Reset)
	s := &Service{}
	direct := []*coreauth.Auth{{ID: "a", Provider: "antigravity", ProxyURL: "direct"}}

	count := func() int {
		n := 0
		for _, e := range hook.AllEntries() {
			if strings.Contains(e.Message, "antigravity egress hygiene") {
				n++
			}
		}
		return n
	}

	s.warnAntigravityProxyHygiene(direct, hygieneCfg(""))
	s.warnAntigravityProxyHygiene(direct, hygieneCfg(""))
	if got := count(); got != 1 {
		t.Fatalf("repeated identical state must log once, got %d", got)
	}

	withOther := append([]*coreauth.Auth{{ID: "ok", Provider: "antigravity", ProxyURL: "socks5://1.2.3.4:1080"}}, direct...)
	s.warnAntigravityProxyHygiene(withOther, hygieneCfg(""))
	if got := count(); got != 1 {
		t.Fatalf("unrelated update must not re-log existing warning, got %d", got)
	}

	s.warnAntigravityProxyHygiene(nil, hygieneCfg(""))
	if s.hasAntigravityHygieneWarnings() {
		t.Fatal("resolved warnings must be forgotten")
	}
	s.warnAntigravityProxyHygiene(direct, hygieneCfg(""))
	if got := count(); got != 2 {
		t.Fatalf("resolved warning must re-fire when it returns, got %d", got)
	}
}

func TestCollectAntigravityEgressInvalidGlobalProxy(t *testing.T) {
	auths := []*coreauth.Auth{
		{ID: "unset", Provider: "antigravity"},
		{ID: "own", Provider: "antigravity", ProxyURL: "socks5://1.2.3.4:1080"},
	}
	report := collectAntigravityEgress(auths, hygieneCfg("ftp://x:1"))
	if strings.Join(report.invalidIDs, ",") != "unset" || len(report.inheritedIDs) != 0 {
		t.Fatalf("an invalid global proxy-url must be reported as invalid for credentials that use it: %+v", report)
	}
	if report.proxyCounts["socks5://1.2.3.4:1080"] != 1 {
		t.Fatalf("a credential with its own proxy is unaffected: %v", report.proxyCounts)
	}
}
