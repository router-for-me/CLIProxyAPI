package cliproxy

import (
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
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
const (
	antigravityEgressEnv  = "\x00env"
	antigravityEgressBare = "\x00bare"
)

// antigravityEnvProxyActive reports whether the inherited process environment
// would proxy every one of the given target URLs (HTTPS_PROXY / NO_PROXY
// evaluated exactly as net/http would). It is a variable so tests can stub it.
var antigravityEnvProxyActive = func(targets []string) bool {
	if len(targets) == 0 {
		return false
	}
	for _, target := range targets {
		req, errReq := http.NewRequest(http.MethodGet, target, nil)
		if errReq != nil {
			return false
		}
		proxyURL, errProxy := http.ProxyFromEnvironment(req)
		if errProxy != nil || proxyURL == nil {
			return false
		}
	}
	return true
}

// antigravityEgressTargets returns the upstream URLs a credential's requests
// effectively target, using the executor's own routing resolution (custom
// base_url, AICODE_ENDPOINT_URL, default hosts). It is a variable so tests can
// stub it.
var antigravityEgressTargets = func(auth *coreauth.Auth) []string {
	return executor.AntigravityEgressTargets(auth)
}

// collectAntigravityEgress classifies each enabled Antigravity credential by its
// outbound egress and returns the bare-egress credential IDs and a count of
// credentials per egress key. It is pure apart from the injectable environment
// probe, so the hygiene policy can be tested without capturing logs.
func collectAntigravityEgress(auths []*coreauth.Auth, globalProxyURL string) (bareIDs []string, egressCounts map[string]int) {
	globalSetting, _ := proxyutil.Parse(globalProxyURL)
	globalMode := globalSetting.Mode
	egressCounts = make(map[string]int)

	envActiveByTarget := make(map[string]bool)
	inheritedEgress := func(auth *coreauth.Auth) string {
		targets := antigravityEgressTargets(auth)
		cacheKey := strings.Join(targets, ",")
		active, ok := envActiveByTarget[cacheKey]
		if !ok {
			active = antigravityEnvProxyActive(targets)
			envActiveByTarget[cacheKey] = active
		}
		if active {
			return antigravityEgressEnv
		}
		return antigravityEgressBare
	}

	for _, auth := range auths {
		if auth == nil || auth.Disabled || auth.Status == coreauth.StatusDisabled || !strings.EqualFold(auth.Provider, "antigravity") {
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
			key = inheritedEgress(auth)
		case globalMode == proxyutil.ModeProxy:
			// Key a concrete global proxy by its endpoint, exactly like a
			// per-account proxy, so an account that explicitly sets the same URL
			// is recognized as sharing it.
			key = "proxy:" + strings.TrimSpace(globalProxyURL)
		case globalMode == proxyutil.ModeDirect:
			key = antigravityEgressBare
		default:
			// Nothing configured: the runtime inherits the process environment.
			key = inheritedEgress(auth)
		}
		egressCounts[key]++
		if key == antigravityEgressBare {
			bareIDs = append(bareIDs, auth.ID)
		}
	}
	return bareIDs, egressCounts
}

// antigravityHygieneWarnings renders the current warning set as messages.
func antigravityHygieneWarnings(auths []*coreauth.Auth, globalProxyURL string) []string {
	bareIDs, egressCounts := collectAntigravityEgress(auths, globalProxyURL)

	var warnings []string
	for _, id := range bareIDs {
		warnings = append(warnings, fmt.Sprintf("antigravity egress hygiene: credential %s has no proxy configured and will connect directly from this host; set proxy_url on the account or a global proxy-url", id))
	}
	if n := egressCounts[antigravityEgressEnv]; n > 1 {
		warnings = append(warnings, fmt.Sprintf("antigravity egress hygiene: %d credentials share the inherited environment proxy (configuration only; the actual outbound IP is not observed); a distinct proxy_url per account avoids cross-account correlation", n))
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
func (s *Service) warnAntigravityProxyHygiene(auths []*coreauth.Auth, globalProxyURL string) {
	if s == nil {
		return
	}
	warnings := antigravityHygieneWarnings(auths, globalProxyURL)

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
