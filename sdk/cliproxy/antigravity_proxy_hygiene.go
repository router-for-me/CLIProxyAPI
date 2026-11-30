package cliproxy

import (
	"net/http"
	"strings"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
	log "github.com/sirupsen/logrus"
)

// warnAntigravityProxyHygiene logs operator warnings about Antigravity credential
// egress hygiene. Outbound IP / geo is the highest-sensitivity Antigravity risk
// factor, so two conditions are worth surfacing at load and on every reload:
//
//   - a credential with no proxy at all (bare egress) exposes the host's real
//     IP directly to Antigravity risk control; and
//   - several credentials sharing one configured egress (the global proxy, the
//     inherited environment proxy, or the same per-account proxy) are likely
//     correlatable as one origin.
//
// It inspects configuration only and cannot observe the actual outbound IP
// (a proxy may rotate or fan out). It only warns; it never blocks startup or mutates credentials.
const (
	antigravityEgressGlobal = "\x00global"
	antigravityEgressEnv    = "\x00env"
	antigravityEgressBare   = "\x00bare"
)

// antigravityHygieneProbeURL is a representative Antigravity upstream used to
// evaluate the inherited environment proxy (HTTPS_PROXY / NO_PROXY) exactly as
// net/http would for real requests.
const antigravityHygieneProbeURL = "https://daily-cloudcode-pa.googleapis.com/"

// antigravityEnvProxyActive reports whether the inherited process environment
// would proxy Antigravity traffic. It is a variable so tests can stub it.
var antigravityEnvProxyActive = func() bool {
	req, errReq := http.NewRequest(http.MethodGet, antigravityHygieneProbeURL, nil)
	if errReq != nil {
		return false
	}
	proxyURL, errProxy := http.ProxyFromEnvironment(req)
	return errProxy == nil && proxyURL != nil
}

// collectAntigravityEgress classifies each enabled Antigravity credential by its
// outbound egress and returns the bare-egress credential IDs and a count of
// credentials per egress key. It is pure apart from the injectable environment
// probe, so the hygiene policy can be tested without capturing logs.
func collectAntigravityEgress(auths []*coreauth.Auth, globalProxyURL string) (bareIDs []string, egressCounts map[string]int) {
	globalSetting, _ := proxyutil.Parse(globalProxyURL)
	globalMode := globalSetting.Mode
	egressCounts = make(map[string]int)

	envChecked, envActive := false, false
	inheritedEgress := func() string {
		if !envChecked {
			envActive = antigravityEnvProxyActive()
			envChecked = true
		}
		if envActive {
			return antigravityEgressEnv
		}
		return antigravityEgressBare
	}

	for _, auth := range auths {
		if auth == nil || auth.Disabled || !strings.EqualFold(auth.Provider, "antigravity") {
			continue
		}
		setting, _ := proxyutil.Parse(auth.ProxyURL)
		rawAuthProxy := strings.TrimSpace(auth.ProxyURL)
		var key string
		switch {
		case setting.Mode == proxyutil.ModeProxy:
			key = "proxy:" + rawAuthProxy
		case setting.Mode == proxyutil.ModeDirect:
			// Explicit "direct"/"none" bypasses every proxy, including the
			// global and environment ones.
			key = antigravityEgressBare
		case rawAuthProxy != "":
			// A non-empty but malformed per-account value still takes precedence
			// over the global proxy at runtime (see antigravityProxyURL); transport
			// construction fails and falls back to the inherited default
			// transport, so it egresses via the environment proxy if any, else bare.
			key = inheritedEgress()
		case globalMode == proxyutil.ModeProxy:
			key = antigravityEgressGlobal
		case globalMode == proxyutil.ModeDirect:
			key = antigravityEgressBare
		default:
			// Nothing configured: the runtime inherits the process environment.
			key = inheritedEgress()
		}
		egressCounts[key]++
		if key == antigravityEgressBare {
			bareIDs = append(bareIDs, auth.ID)
		}
	}
	return bareIDs, egressCounts
}

func warnAntigravityProxyHygiene(auths []*coreauth.Auth, globalProxyURL string) {
	bareIDs, egressCounts := collectAntigravityEgress(auths, globalProxyURL)

	for _, id := range bareIDs {
		log.Warnf("antigravity proxy hygiene: credential %s has no proxy (bare egress); its real IP is exposed to Antigravity risk control — set proxy_url on the account or a global proxy-url", id)
	}
	if n := egressCounts[antigravityEgressGlobal]; n > 1 {
		log.Warnf("antigravity proxy hygiene: %d antigravity credentials share the global proxy egress (same configured egress; the actual outbound IP is not verified); a distinct proxy_url per account avoids cross-account IP correlation", n)
	}
	if n := egressCounts[antigravityEgressEnv]; n > 1 {
		log.Warnf("antigravity proxy hygiene: %d antigravity credentials share the inherited environment proxy egress (same configured egress; the actual outbound IP is not verified); a distinct proxy_url per account avoids cross-account IP correlation", n)
	}
	for key, n := range egressCounts {
		if n > 1 && strings.HasPrefix(key, "proxy:") {
			log.Warnf("antigravity proxy hygiene: %d antigravity credentials share proxy egress %s (same configured egress; the actual outbound IP is not verified); a distinct proxy_url per account avoids cross-account IP correlation", n, proxyutil.Redact(strings.TrimPrefix(key, "proxy:")))
		}
	}
}
