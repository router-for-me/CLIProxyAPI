package cliproxy

import (
	"strings"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
	log "github.com/sirupsen/logrus"
)

// warnAntigravityProxyHygiene logs operator warnings about Antigravity credential
// egress hygiene. Outbound IP / geo is the highest-sensitivity Antigravity risk
// factor, so two conditions are worth surfacing at load and on every reload:
//
//   - a credential with no distinct proxy (bare egress) exposes the host's real
//     IP directly to Antigravity risk control; and
//   - several credentials sharing one egress IP (the global proxy, or the same
//     per-account proxy) are trivially correlatable as one origin.
//
// It only warns; it never blocks startup or mutates credentials.
const (
	antigravityEgressGlobal = "\x00global"
	antigravityEgressBare   = "\x00bare"
)

// collectAntigravityEgress classifies each enabled Antigravity credential by its
// outbound egress and returns the bare-egress credential IDs and a count of
// credentials per egress key. It is pure so the hygiene policy can be tested
// without capturing logs.
func collectAntigravityEgress(auths []*coreauth.Auth, globalProxyURL string) (bareIDs []string, egressCounts map[string]int) {
	globalSetting, _ := proxyutil.Parse(globalProxyURL)
	hasGlobalProxy := globalSetting.Mode == proxyutil.ModeProxy
	egressCounts = make(map[string]int)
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
		case rawAuthProxy != "":
			// Any non-empty per-account value takes precedence over the global
			// proxy at runtime (see antigravityProxyURL). Explicit "direct"/"none"
			// bypasses the global proxy, and a malformed value (ModeInvalid) makes
			// transport construction fall back to a bare context/default transport.
			// Either way the credential does NOT use the global egress, so classify
			// it as bare rather than letting a bad value suppress the real-IP warning.
			key = antigravityEgressBare
		case hasGlobalProxy:
			key = antigravityEgressGlobal
		default:
			key = antigravityEgressBare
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
		log.Warnf("antigravity proxy hygiene: %d antigravity credentials share the global proxy egress (one IP); a distinct proxy_url per account avoids cross-account IP correlation", n)
	}
	for key, n := range egressCounts {
		if n > 1 && strings.HasPrefix(key, "proxy:") {
			log.Warnf("antigravity proxy hygiene: %d antigravity credentials share proxy egress %s (one IP); a distinct proxy_url per account avoids cross-account IP correlation", n, proxyutil.Redact(strings.TrimPrefix(key, "proxy:")))
		}
	}
}
