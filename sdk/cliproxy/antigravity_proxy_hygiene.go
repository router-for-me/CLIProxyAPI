package cliproxy

import (
	"net"
	"net/url"
	"sort"
	"strconv"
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
// (lower-cased, without userinfo or path, with the scheme's default port filled
// in) so the same proxy written in a per-account proxy_url and in the global
// proxy-url lands in one bucket. Unparseable values are returned trimmed.
func canonicalAntigravityProxyEndpoint(raw string) string {
	trimmed := strings.TrimSpace(raw)
	parsed, errParse := url.Parse(trimmed)
	if errParse != nil || parsed.Host == "" {
		return trimmed
	}
	scheme := strings.ToLower(parsed.Scheme)
	host := strings.ToLower(parsed.Hostname())
	port := parsed.Port()
	if port == "" {
		port = antigravityProxyDefaultPorts[scheme]
	}
	if port == "" {
		return scheme + "://" + strings.ToLower(parsed.Host)
	}
	return scheme + "://" + net.JoinHostPort(host, port)
}

// antigravityProxyDefaultPorts are the ports net/http and the SOCKS dialer use
// when a proxy URL omits one.
var antigravityProxyDefaultPorts = map[string]string{
	"http":    "80",
	"https":   "443",
	"socks5":  "1080",
	"socks5h": "1080",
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

// antigravityHygieneWarning is one egress hygiene finding. Its fields are logged
// as structured logrus fields; key identifies it for deduplication.
type antigravityHygieneWarning struct {
	kind     string // direct | invalid | unconfigured | shared
	authID   string
	endpoint string
	count    int
	message  string
}

func (w antigravityHygieneWarning) key() string {
	return w.kind + "\x00" + w.authID + "\x00" + w.endpoint + "\x00" + strconv.Itoa(w.count)
}

func (w antigravityHygieneWarning) fields() log.Fields {
	fields := log.Fields{"component": "antigravity_egress_hygiene", "kind": w.kind}
	if w.authID != "" {
		fields["auth_id"] = w.authID
	}
	if w.endpoint != "" {
		fields["proxy_endpoint"] = proxyutil.Redact(w.endpoint)
	}
	if w.count > 0 {
		fields["credentials"] = w.count
	}
	return fields
}

// antigravityHygieneWarnings returns the current findings in a stable order.
func antigravityHygieneWarnings(auths []*coreauth.Auth, cfg *config.Config) []antigravityHygieneWarning {
	report := collectAntigravityEgress(auths, cfg)
	var warnings []antigravityHygieneWarning
	for _, id := range report.directIDs {
		warnings = append(warnings, antigravityHygieneWarning{kind: "direct", authID: id,
			message: "antigravity egress hygiene: credential is configured to connect directly from this host; set proxy_url on the account or a global proxy-url to route it through a proxy"})
	}
	for _, id := range report.invalidIDs {
		warnings = append(warnings, antigravityHygieneWarning{kind: "invalid", authID: id,
			message: "antigravity egress hygiene: credential resolves to an invalid proxy setting (per-account proxy_url or global proxy-url), so it falls back to the process's inherited network settings and its actual egress is not verified"})
	}
	for _, id := range report.inheritedIDs {
		warnings = append(warnings, antigravityHygieneWarning{kind: "unconfigured", authID: id,
			message: "antigravity egress hygiene: credential has no proxy configured; it uses the process's inherited network settings (environment proxy variables or the embedding application's transport), so its actual egress is not verified"})
	}
	for endpoint, n := range report.proxyCounts {
		if n > 1 {
			warnings = append(warnings, antigravityHygieneWarning{kind: "shared", endpoint: endpoint, count: n,
				message: "antigravity egress hygiene: several credentials share one configured proxy endpoint (configuration only; the actual outbound IP is not observed); a distinct proxy_url per account avoids cross-account correlation"})
		}
	}
	sort.Slice(warnings, func(i, j int) bool { return warnings[i].key() < warnings[j].key() })
	return warnings
}

// recheckAntigravityProxyHygiene evaluates the service's current configuration
// and credentials and logs new findings. The snapshot is read while holding the
// hygiene lock, so overlapping config reloads and credential updates are
// evaluated one after another and the last evaluation always reflects the newest
// state: an older snapshot can never overwrite the result of a newer one.
func (s *Service) recheckAntigravityProxyHygiene() {
	if s == nil {
		return
	}
	s.antigravityHygieneMu.Lock()
	defer s.antigravityHygieneMu.Unlock()
	s.cfgMu.RLock()
	cfg := s.cfg
	s.cfgMu.RUnlock()
	var auths []*coreauth.Auth
	if s.coreManager != nil {
		auths = s.coreManager.List()
	}
	s.applyAntigravityHygieneLocked(antigravityHygieneWarnings(auths, cfg))
}

// warnAntigravityProxyHygiene evaluates the given snapshot (used by tests).
func (s *Service) warnAntigravityProxyHygiene(auths []*coreauth.Auth, cfg *config.Config) {
	if s == nil {
		return
	}
	s.antigravityHygieneMu.Lock()
	defer s.antigravityHygieneMu.Unlock()
	s.applyAntigravityHygieneLocked(antigravityHygieneWarnings(auths, cfg))
}

// applyAntigravityHygieneLocked logs findings that were not already emitted.
// Findings that still apply are not repeated on unrelated updates or reloads;
// findings whose condition resolved are forgotten so they fire again if the
// condition returns. The caller holds antigravityHygieneMu.
func (s *Service) applyAntigravityHygieneLocked(warnings []antigravityHygieneWarning) {
	current := make(map[string]struct{}, len(warnings))
	for _, warning := range warnings {
		key := warning.key()
		current[key] = struct{}{}
		if _, seen := s.antigravityHygieneWarned[key]; !seen {
			log.WithFields(warning.fields()).Warn(warning.message)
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
