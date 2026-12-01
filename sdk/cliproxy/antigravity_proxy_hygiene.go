package cliproxy

import (
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
	log "github.com/sirupsen/logrus"
)

// Antigravity egress hygiene: warn-only checks on credential outbound
// configuration. Two conditions are surfaced at startup, on config reload and
// on Antigravity credential updates:
//
//   - a credential with no proxy at all (bare egress) sends requests straight
//     from this host; and
//   - several credentials sharing one configured egress (the same global,
//     per-account or inherited environment proxy endpoint) may be correlatable
//     as one origin.
//
// The check inspects configuration only and cannot observe the actual outbound
// IP (a proxy may rotate or fan out). It never blocks startup or mutates
// credentials.
const antigravityEgressBare = "\x00bare"

// antigravityInheritedProxyFunc returns the proxy function that credentials
// without an explicit proxy actually use: the executor's base transport, which
// honors HTTPS_PROXY / HTTP_PROXY / NO_PROXY by default and any customization an
// SDK embedder made to http.DefaultTransport. It is a variable so tests can stub
// it.
var antigravityInheritedProxyFunc = executor.AntigravityBaseTransportProxy

// antigravityEnvProxyEndpoints evaluates the inherited transport's proxy function
// for each given target URL and returns the canonical proxy endpoint per target,
// aligned with targets; "" means that target is reached directly. It is a
// variable so tests can stub it.
var antigravityEnvProxyEndpoints = func(targets []string) []string {
	endpoints := make([]string, len(targets))
	proxyFn := antigravityInheritedProxyFunc()
	if proxyFn == nil {
		return endpoints
	}
	for i, target := range targets {
		req, errReq := http.NewRequest(http.MethodGet, target, nil)
		if errReq != nil {
			continue
		}
		proxyURL, errProxy := proxyFn(req)
		if errProxy != nil || proxyURL == nil {
			continue
		}
		endpoints[i] = canonicalAntigravityProxyEndpoint(proxyURL.String())
	}
	return endpoints
}

// canonicalAntigravityProxyEndpoint reduces a proxy URL to "scheme://host:port"
// (lower-cased, without userinfo or path) so the same proxy configured through a
// per-account proxy_url, the global proxy-url or the environment lands in one
// egress bucket. Unparseable values are returned trimmed.
func canonicalAntigravityProxyEndpoint(raw string) string {
	trimmed := strings.TrimSpace(raw)
	parsed, errParse := url.Parse(trimmed)
	if errParse != nil || parsed.Host == "" {
		return trimmed
	}
	return strings.ToLower(parsed.Scheme) + "://" + strings.ToLower(parsed.Host)
}

// antigravityEgressTargets returns the upstream URLs a credential's requests
// can effectively reach, using the executor's own routing resolution (custom
// base_url, AICODE_ENDPOINT_URL, effective endpoint mode). It is a variable so
// tests can stub it.
var antigravityEgressTargets = func(cfg *config.Config, auth *coreauth.Auth) []string {
	return helps.AntigravityEgressTargets(cfg, auth)
}

// collectAntigravityEgress classifies each enabled Antigravity credential by its
// outbound egress and returns the bare-egress credential IDs and a count of
// credentials per egress key. A credential counts once per distinct egress key,
// so a credential whose targets resolve to several inherited proxies contributes
// to each of them. It is pure apart from the injectable environment probe, so
// the hygiene policy can be tested without capturing logs.
func collectAntigravityEgress(auths []*coreauth.Auth, cfg *config.Config) (bareIDs []string, egressCounts map[string]int) {
	globalProxyURL := ""
	if cfg != nil {
		globalProxyURL = cfg.ProxyURL
	}
	globalSetting, _ := proxyutil.Parse(globalProxyURL)
	globalMode := globalSetting.Mode
	egressCounts = make(map[string]int)

	inheritedKeysByTarget := make(map[string][]string)
	inheritedEgress := func(auth *coreauth.Auth) []string {
		targets := antigravityEgressTargets(cfg, auth)
		cacheKey := strings.Join(targets, ",")
		if keys, ok := inheritedKeysByTarget[cacheKey]; ok {
			return keys
		}
		var keys []string
		seen := make(map[string]struct{})
		for _, endpoint := range antigravityEnvProxyEndpoints(targets) {
			key := antigravityEgressBare
			if endpoint != "" {
				// Key the inherited environment proxy by its endpoint, like an
				// explicit proxy, so credentials on different environment proxies
				// are not counted as sharing one.
				key = "proxy:" + endpoint
			}
			if _, dup := seen[key]; !dup {
				seen[key] = struct{}{}
				keys = append(keys, key)
			}
		}
		if len(keys) == 0 {
			keys = []string{antigravityEgressBare}
		}
		inheritedKeysByTarget[cacheKey] = keys
		return keys
	}

	for _, auth := range auths {
		if auth == nil || auth.Disabled || auth.Status == coreauth.StatusDisabled || !strings.EqualFold(auth.Provider, "antigravity") {
			continue
		}
		setting, _ := proxyutil.Parse(auth.ProxyURL)
		rawAuthProxy := strings.TrimSpace(auth.ProxyURL)
		var keys []string
		switch {
		case setting.Mode == proxyutil.ModeProxy:
			keys = []string{"proxy:" + canonicalAntigravityProxyEndpoint(rawAuthProxy)}
		case setting.Mode == proxyutil.ModeDirect:
			// Explicit "direct"/"none" bypasses every proxy, including the
			// global and environment ones.
			keys = []string{antigravityEgressBare}
		case rawAuthProxy != "":
			// A non-empty but malformed per-account value still takes precedence
			// over the global proxy at runtime (see antigravityProxyURL); transport
			// construction fails and falls back to the inherited default
			// transport, so it egresses via the environment proxy if any, else bare.
			keys = inheritedEgress(auth)
		case globalMode == proxyutil.ModeProxy:
			// Key a concrete global proxy by its endpoint, exactly like a
			// per-account proxy, so an account that explicitly sets the same URL
			// is recognized as sharing it.
			keys = []string{"proxy:" + canonicalAntigravityProxyEndpoint(globalProxyURL)}
		case globalMode == proxyutil.ModeDirect:
			keys = []string{antigravityEgressBare}
		default:
			// Nothing configured: the runtime inherits the process environment.
			keys = inheritedEgress(auth)
		}
		for _, key := range keys {
			egressCounts[key]++
			if key == antigravityEgressBare {
				bareIDs = append(bareIDs, auth.ID)
			}
		}
	}
	return bareIDs, egressCounts
}

// antigravityHygieneWarnings renders the current warning set as messages.
func antigravityHygieneWarnings(auths []*coreauth.Auth, cfg *config.Config) []string {
	bareIDs, egressCounts := collectAntigravityEgress(auths, cfg)

	var warnings []string
	for _, id := range bareIDs {
		warnings = append(warnings, fmt.Sprintf("antigravity egress hygiene: credential %s has no proxy configured and will connect directly from this host; set proxy_url on the account or a global proxy-url", id))
	}
	for key, n := range egressCounts {
		if n > 1 && strings.HasPrefix(key, "proxy:") {
			warnings = append(warnings, fmt.Sprintf("antigravity egress hygiene: %d credentials share proxy endpoint %s (configuration only; the actual outbound IP is not observed); a distinct proxy_url per account avoids cross-account correlation", n, proxyutil.Redact(strings.TrimPrefix(key, "proxy:"))))
		}
	}
	sort.Strings(warnings)
	return warnings
}

// warnAntigravityProxyHygiene logs egress hygiene warnings that were not already
// emitted. Warnings that still apply are not repeated on unrelated updates or
// reloads; warnings whose condition resolved are forgotten so they fire again
// if the condition returns.
func (s *Service) warnAntigravityProxyHygiene(auths []*coreauth.Auth, cfg *config.Config) {
	if s == nil {
		return
	}
	warnings := antigravityHygieneWarnings(auths, cfg)

	s.antigravityHygieneMu.Lock()
	defer s.antigravityHygieneMu.Unlock()
	current := make(map[string]struct{}, len(warnings))
	for _, warning := range warnings {
		current[warning] = struct{}{}
		if _, seen := s.antigravityHygieneWarned[warning]; !seen {
			log.Warn(warning)
		}
	}
	s.antigravityHygieneWarned = current
}

// hasAntigravityHygieneWarnings reports whether any hygiene warning is currently
// remembered, so a provider change away from Antigravity can still be re-checked.
func (s *Service) hasAntigravityHygieneWarnings() bool {
	if s == nil {
		return false
	}
	s.antigravityHygieneMu.Lock()
	defer s.antigravityHygieneMu.Unlock()
	return len(s.antigravityHygieneWarned) > 0
}
