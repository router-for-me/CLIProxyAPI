package cliproxy

import (
	"fmt"
	"net/url"
	"sort"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
	log "github.com/sirupsen/logrus"
)

// Antigravity egress hygiene: warn-only checks on the proxy settings written in
// configuration, surfaced at startup, on config reload and on Antigravity
// credential updates:
//
//   - a credential configured to connect directly ("direct"/"none");
//   - a credential with no proxy configured at all, which uses whatever network
//     settings the process inherits (environment proxy variables or the
//     embedding application's transport) — its actual egress is not verified;
//   - several credentials sharing one configured proxy endpoint (per-account
//     proxy_url or the global proxy-url), which may be correlatable as one origin.
//
// The check reads configuration only. It deliberately does not emulate the
// runtime's routing or transports, and it cannot observe the actual outbound IP
// (a proxy may rotate or fan out). It never blocks startup or mutates credentials.

// antigravityEgressClass is how a credential's egress is configured.
type antigravityEgressClass int

const (
	antigravityEgressProxy     antigravityEgressClass = iota // a concrete proxy endpoint
	antigravityEgressDirect                                  // explicitly direct
	antigravityEgressInherited                               // nothing (valid) configured
)

// antigravityEgressReport is the configuration-level egress picture.
type antigravityEgressReport struct {
	directIDs    []string
	inheritedIDs []string
	invalidIDs   []string // effective proxy setting (per-account or global) does not parse
	proxyCounts  map[string]int
}

// canonicalAntigravityProxyEndpoint reduces a proxy URL to "scheme://host:port"
// (lower-cased, without userinfo or path) so the same proxy written in a
// per-account proxy_url and in the global proxy-url lands in one bucket.
// Unparseable values are returned trimmed.
func canonicalAntigravityProxyEndpoint(raw string) string {
	trimmed := strings.TrimSpace(raw)
	parsed, errParse := url.Parse(trimmed)
	if errParse != nil || parsed.Host == "" {
		return trimmed
	}
	return strings.ToLower(parsed.Scheme) + "://" + strings.ToLower(parsed.Host)
}

// classifyAntigravityEgress mirrors the precedence of the runtime proxy setting
// (a non-empty per-account proxy_url wins over the global proxy-url) without
// resolving inherited settings.
func classifyAntigravityEgress(auth *coreauth.Auth, globalProxyURL string) (class antigravityEgressClass, endpoint string, invalid bool) {
	rawAuth := strings.TrimSpace(auth.ProxyURL)
	if rawAuth != "" {
		setting, _ := proxyutil.Parse(rawAuth)
		switch setting.Mode {
		case proxyutil.ModeProxy:
			return antigravityEgressProxy, canonicalAntigravityProxyEndpoint(rawAuth), false
		case proxyutil.ModeDirect:
			return antigravityEgressDirect, "", false
		default:
			// A malformed per-account value still takes precedence over the global
			// proxy at runtime and falls back to the inherited transport.
			return antigravityEgressInherited, "", true
		}
	}
	rawGlobal := strings.TrimSpace(globalProxyURL)
	if rawGlobal != "" {
		setting, _ := proxyutil.Parse(rawGlobal)
		switch setting.Mode {
		case proxyutil.ModeProxy:
			return antigravityEgressProxy, canonicalAntigravityProxyEndpoint(rawGlobal), false
		case proxyutil.ModeDirect:
			return antigravityEgressDirect, "", false
		default:
			// An unparseable global proxy-url also falls back to the inherited
			// transport at runtime; flag it rather than call it unconfigured.
			return antigravityEgressInherited, "", true
		}
	}
	return antigravityEgressInherited, "", false
}

// collectAntigravityEgress classifies every enabled Antigravity credential. It is
// pure, so the hygiene policy can be tested without capturing logs.
func collectAntigravityEgress(auths []*coreauth.Auth, cfg *config.Config) antigravityEgressReport {
	globalProxyURL := ""
	if cfg != nil {
		globalProxyURL = cfg.ProxyURL
	}
	report := antigravityEgressReport{proxyCounts: make(map[string]int)}
	for _, auth := range auths {
		if auth == nil || auth.Disabled || auth.Status == coreauth.StatusDisabled || !strings.EqualFold(auth.Provider, "antigravity") {
			continue
		}
		class, endpoint, invalid := classifyAntigravityEgress(auth, globalProxyURL)
		if invalid {
			report.invalidIDs = append(report.invalidIDs, auth.ID)
			continue
		}
		switch class {
		case antigravityEgressProxy:
			report.proxyCounts[endpoint]++
		case antigravityEgressDirect:
			report.directIDs = append(report.directIDs, auth.ID)
		default:
			report.inheritedIDs = append(report.inheritedIDs, auth.ID)
		}
	}
	return report
}

// antigravityHygieneWarnings renders the current warning set as messages.
func antigravityHygieneWarnings(auths []*coreauth.Auth, cfg *config.Config) []string {
	report := collectAntigravityEgress(auths, cfg)
	var warnings []string
	for _, id := range report.directIDs {
		warnings = append(warnings, fmt.Sprintf("antigravity egress hygiene: credential %s is configured to connect directly from this host; set proxy_url on the account or a global proxy-url to route it through a proxy", id))
	}
	for _, id := range report.invalidIDs {
		warnings = append(warnings, fmt.Sprintf("antigravity egress hygiene: credential %s resolves to an invalid proxy setting (per-account proxy_url or global proxy-url), so it falls back to the process's inherited network settings and its actual egress is not verified", id))
	}
	for _, id := range report.inheritedIDs {
		warnings = append(warnings, fmt.Sprintf("antigravity egress hygiene: credential %s has no proxy configured; it uses the process's inherited network settings (environment proxy variables or the embedding application's transport), so its actual egress is not verified", id))
	}
	for endpoint, n := range report.proxyCounts {
		if n > 1 {
			warnings = append(warnings, fmt.Sprintf("antigravity egress hygiene: %d credentials share proxy endpoint %s (configuration only; the actual outbound IP is not observed); a distinct proxy_url per account avoids cross-account correlation", n, proxyutil.Redact(endpoint)))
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
