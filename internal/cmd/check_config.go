package cmd

import (
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/safemode"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/watcher/synthesizer"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
	log "github.com/sirupsen/logrus"
	"go.yaml.in/yaml/v4"
)

// CheckConfigDiagnostic describes a single validation error or advisory warning.
type CheckConfigDiagnostic struct {
	Stage   string `json:"stage"`
	Code    string `json:"code"`
	Field   string `json:"field,omitempty"`
	Message string `json:"message"`
}

// CheckConfigRoutingSummary summarizes normalized routing and synthesized config routes.
type CheckConfigRoutingSummary struct {
	Strategy                string         `json:"strategy"`
	SessionAffinity         bool           `json:"session_affinity"`
	CooldownStatusCode      int            `json:"cooldown_status_code"`
	ForceModelPrefix        bool           `json:"force_model_prefix"`
	SynthesizedCredentials  int            `json:"synthesized_credentials"`
	CredentialsByProvider   map[string]int `json:"credentials_by_provider"`
	OAuthModelAliasChannels int            `json:"oauth_model_alias_channels"`
	OAuthExcludedChannels   int            `json:"oauth_excluded_channels"`
}

// CheckConfigSummary summarizes normalized non-secret configuration metadata.
type CheckConfigSummary struct {
	Host                  string                    `json:"host"`
	Port                  int                       `json:"port"`
	TLSEnabled            bool                      `json:"tls_enabled"`
	AuthDir               string                    `json:"auth_dir"`
	APIKeyCount           int                       `json:"api_key_count"`
	ManagementEnabled     bool                      `json:"management_enabled"`
	PluginsEnabled        bool                      `json:"plugins_enabled"`
	TrustedProxyCount     int                       `json:"trusted_proxy_count"`
	ExampleAPIKeySafeMode bool                      `json:"example_api_key_safe_mode"`
	Routing               CheckConfigRoutingSummary `json:"routing"`
}

// CheckConfigReport is the structured JSON report emitted by -check-config.
type CheckConfigReport struct {
	Valid      bool                    `json:"valid"`
	ConfigPath string                  `json:"config_path"`
	SourceHash string                  `json:"source_hash,omitempty"`
	Summary    *CheckConfigSummary     `json:"summary,omitempty"`
	Errors     []CheckConfigDiagnostic `json:"errors"`
	Warnings   []CheckConfigDiagnostic `json:"warnings"`
}

var checkConfigLogMu sync.Mutex

// DoCheckConfig validates configPath in strict read-only mode, writes the JSON
// validation report to stdout, and returns 0 on valid or 1 on error.
func DoCheckConfig(configPath string) int {
	return runCheckConfig(configPath, os.Stdout, os.Stderr)
}

func runCheckConfig(configPath string, stdout, stderr io.Writer) int {
	report := checkConfigWithIsolatedLogs(configPath, stderr)
	encoded, errMarshal := json.MarshalIndent(report, "", "  ")
	if errMarshal != nil {
		if stderr != nil {
			_, _ = fmt.Fprintf(stderr, "failed to marshal check-config report: %v\n", errMarshal)
		}
		return 1
	}
	if _, errWrite := fmt.Fprintln(stdout, string(encoded)); errWrite != nil {
		if stderr != nil {
			_, _ = fmt.Fprintf(stderr, "failed to write check-config report: %v\n", errWrite)
		}
		return 1
	}
	if !report.Valid {
		return 1
	}
	return 0
}

func checkConfigWithIsolatedLogs(configPath string, stderr io.Writer) CheckConfigReport {
	target := stderr
	if target == nil {
		target = io.Discard
	}
	checkConfigLogMu.Lock()
	defer checkConfigLogMu.Unlock()

	logger := log.StandardLogger()
	prevOut := logger.Out
	logger.SetOutput(target)
	defer logger.SetOutput(prevOut)

	return CheckConfig(configPath)
}

// CheckConfig validates a configuration file without writing files, binding ports,
// or starting background workers.
func CheckConfig(configPath string) CheckConfigReport {
	report := CheckConfigReport{
		Errors:   []CheckConfigDiagnostic{},
		Warnings: []CheckConfigDiagnostic{},
	}

	resolvedPath := strings.TrimSpace(configPath)
	if resolvedPath == "" {
		wd, errGetwd := os.Getwd()
		if errGetwd != nil {
			report.Errors = append(report.Errors, CheckConfigDiagnostic{
				Stage:   "load",
				Code:    "working_dir_error",
				Message: fmt.Sprintf("failed to get working directory: %v", errGetwd),
			})
			return report
		}
		resolvedPath = filepath.Join(wd, "config.yaml")
	}
	report.ConfigPath = resolvedPath

	snapshot, errRead := config.ReadConfigFileSnapshot(resolvedPath)
	if errRead != nil {
		report.Errors = append(report.Errors, CheckConfigDiagnostic{
			Stage:   "load",
			Code:    "config_read_failed",
			Message: errRead.Error(),
		})
		return report
	}
	report.SourceHash = snapshot.SourceHash()

	cfg, errParse := config.ParseConfigBytes(snapshot.Bytes())
	if errParse != nil {
		report.Errors = append(report.Errors, CheckConfigDiagnostic{
			Stage:   "parse",
			Code:    "config_parse_failed",
			Message: sanitizeDiagnosticError(errParse),
		})
		return report
	}
	if cfg == nil {
		cfg = &config.Config{}
	}

	if resolvedAuthDir, errResolveAuthDir := util.ResolveAuthDir(cfg.AuthDir); errResolveAuthDir != nil {
		report.Errors = append(report.Errors, CheckConfigDiagnostic{
			Stage:   "startup",
			Code:    "invalid_auth_dir",
			Field:   "oauth.auth-dir",
			Message: errResolveAuthDir.Error(),
		})
	} else {
		cfg.AuthDir = resolvedAuthDir
	}

	if errConc := config.ValidateCredentialConcurrency(cfg.CredentialConcurrency); errConc != nil {
		report.Errors = append(report.Errors, CheckConfigDiagnostic{
			Stage:   "parse",
			Code:    "invalid_credential_concurrency",
			Field:   "credential-concurrency",
			Message: errConc.Error(),
		})
	}

	validateListenerAndTLS(cfg, &report)
	routingSummary := validateRoutingAndRoutes(cfg, &report)

	exampleKeys := safemode.ExampleAPIKeys(cfg.APIKeys)
	if len(exampleKeys) > 0 {
		report.Warnings = append(report.Warnings, CheckConfigDiagnostic{
			Stage:   "security",
			Code:    "example_api_keys",
			Field:   "access.api-keys",
			Message: fmt.Sprintf("template API keys configured (%s); proxy API endpoints would be disabled in safe mode until replaced", strings.Join(exampleKeys, ", ")),
		})
	}

	report.Summary = &CheckConfigSummary{
		Host:                  cfg.Host,
		Port:                  cfg.Port,
		TLSEnabled:            cfg.TLS.Enable,
		AuthDir:               cfg.AuthDir,
		APIKeyCount:           countNormalizedAPIKeys(cfg.APIKeys),
		ManagementEnabled:     strings.TrimSpace(cfg.RemoteManagement.SecretKey) != "",
		PluginsEnabled:        cfg.Plugins.Enabled,
		TrustedProxyCount:     len(cfg.TrustedProxies),
		ExampleAPIKeySafeMode: len(exampleKeys) > 0,
		Routing:               routingSummary,
	}
	report.Valid = len(report.Errors) == 0
	return report
}

func validateListenerAndTLS(cfg *config.Config, report *CheckConfigReport) {
	if cfg.Port < 0 || cfg.Port > 65535 {
		report.Errors = append(report.Errors, CheckConfigDiagnostic{
			Stage:   "listener",
			Code:    "invalid_port",
			Field:   "server.port",
			Message: fmt.Sprintf("server.port %d must be between 0 and 65535", cfg.Port),
		})
	} else if cfg.Port == 0 {
		report.Warnings = append(report.Warnings, CheckConfigDiagnostic{
			Stage:   "listener",
			Code:    "ephemeral_port",
			Field:   "server.port",
			Message: "server.port is 0; the server would bind an ephemeral port",
		})
	}

	if cfg.Host != "" {
		if strings.TrimSpace(cfg.Host) != cfg.Host {
			report.Errors = append(report.Errors, CheckConfigDiagnostic{
				Stage:   "listener",
				Code:    "invalid_host",
				Field:   "server.host",
				Message: fmt.Sprintf("server.host %q must not contain leading or trailing whitespace", cfg.Host),
			})
		} else if cfg.Port >= 0 && cfg.Port <= 65535 {
			addr := fmt.Sprintf("%s:%d", cfg.Host, cfg.Port)
			if _, _, errSplit := net.SplitHostPort(addr); errSplit != nil {
				report.Errors = append(report.Errors, CheckConfigDiagnostic{
					Stage:   "listener",
					Code:    "invalid_listen_address",
					Field:   "server.host",
					Message: fmt.Sprintf("invalid server listen address %q: %v", addr, errSplit),
				})
			}
		}
	}

	if cfg.TLS.Enable {
		certPath := strings.TrimSpace(cfg.TLS.Cert)
		keyPath := strings.TrimSpace(cfg.TLS.Key)
		if certPath == "" || keyPath == "" {
			report.Errors = append(report.Errors, CheckConfigDiagnostic{
				Stage:   "listener",
				Code:    "invalid_tls_config",
				Field:   "server.tls",
				Message: "tls.cert and tls.key are required when tls.enable is true",
			})
		} else if _, errLoadTLS := tls.LoadX509KeyPair(certPath, keyPath); errLoadTLS != nil {
			report.Errors = append(report.Errors, CheckConfigDiagnostic{
				Stage:   "listener",
				Code:    "invalid_tls_keypair",
				Field:   "server.tls",
				Message: fmt.Sprintf("failed to load tls certificate/key pair: %v", errLoadTLS),
			})
		}
	}

	if cfg.Pprof.Enable {
		pprofAddr := strings.TrimSpace(cfg.Pprof.Addr)
		if pprofAddr == "" {
			pprofAddr = config.DefaultPprofAddr
		}
		_, portStr, errSplit := net.SplitHostPort(pprofAddr)
		if errSplit != nil {
			report.Errors = append(report.Errors, CheckConfigDiagnostic{
				Stage:   "listener",
				Code:    "invalid_pprof_addr",
				Field:   "pprof.addr",
				Message: fmt.Sprintf("invalid pprof.addr %q: %v", pprofAddr, errSplit),
			})
		} else if portNum, errPort := strconv.Atoi(portStr); errPort != nil || portNum < 0 || portNum > 65535 {
			report.Errors = append(report.Errors, CheckConfigDiagnostic{
				Stage:   "listener",
				Code:    "invalid_pprof_addr",
				Field:   "pprof.addr",
				Message: fmt.Sprintf("invalid pprof.addr port %q in %q", portStr, pprofAddr),
			})
		}
	}
}

func validateRoutingAndRoutes(cfg *config.Config, report *CheckConfigReport) CheckConfigRoutingSummary {
	strategy, errStrategy := normalizeCheckRoutingStrategy(cfg.Routing.Strategy)
	if errStrategy != nil {
		report.Errors = append(report.Errors, CheckConfigDiagnostic{
			Stage:   "routing",
			Code:    "invalid_routing_strategy",
			Field:   "routing.strategy",
			Message: errStrategy.Error(),
		})
	}

	if ttl := strings.TrimSpace(cfg.Routing.SessionAffinityTTL); ttl != "" {
		if parsed, errParse := time.ParseDuration(ttl); errParse != nil || parsed <= 0 {
			report.Errors = append(report.Errors, CheckConfigDiagnostic{
				Stage:   "routing",
				Code:    "invalid_session_affinity_ttl",
				Field:   "routing.session-affinity-ttl",
				Message: "invalid routing.session-affinity-ttl: expected a positive Go duration",
			})
		}
	}

	if rebind := strings.ToLower(strings.TrimSpace(cfg.Routing.SessionAffinityRebindOn)); rebind != "" {
		switch rebind {
		case coreauth.SessionAffinityRebindOnAny, coreauth.SessionAffinityRebindOnQuota, coreauth.SessionAffinityRebindOnNever:
		default:
			report.Errors = append(report.Errors, CheckConfigDiagnostic{
				Stage:   "routing",
				Code:    "invalid_session_affinity_rebind_on",
				Field:   "routing.session-affinity-rebind-on",
				Message: "invalid routing.session-affinity-rebind-on (supported: any, quota, never)",
			})
		}
	}

	if cfg.CooldownStatusCode != 0 && (cfg.CooldownStatusCode < http.StatusBadRequest || cfg.CooldownStatusCode > 599) {
		report.Errors = append(report.Errors, CheckConfigDiagnostic{
			Stage:   "routing",
			Code:    "invalid_cooldown_status_code",
			Field:   "routing.cooldown.status-code",
			Message: fmt.Sprintf("invalid routing.cooldown.status-code %d (expected 0 or 400-599)", cfg.CooldownStatusCode),
		})
	}

	if errEntrypoint := config.ValidateClaudeCloakEntrypoint(cfg.Claude.Cloak.Entrypoint); errEntrypoint != nil {
		report.Errors = append(report.Errors, CheckConfigDiagnostic{
			Stage:   "routing",
			Code:    "invalid_claude_cloak",
			Field:   "upstream.claude.cloak.entrypoint",
			Message: sanitizeDiagnosticError(errEntrypoint),
		})
	}
	if errCacheTTL := config.ValidateClaudeCloakCacheTTL(cfg.Claude.Cloak.CacheTTL); errCacheTTL != nil {
		report.Errors = append(report.Errors, CheckConfigDiagnostic{
			Stage:   "routing",
			Code:    "invalid_claude_cloak",
			Field:   "upstream.claude.cloak.cache-ttl",
			Message: sanitizeDiagnosticError(errCacheTTL),
		})
	}

	if errProxy := validateProxySetting(cfg.ProxyURL); errProxy != nil {
		report.Errors = append(report.Errors, CheckConfigDiagnostic{
			Stage:   "routing",
			Code:    "invalid_proxy_url",
			Field:   "requests.proxy-url",
			Message: errProxy.Error(),
		})
	}

	validateProviderRoutes(cfg, report)

	credsByProvider := map[string]int{}
	synth := synthesizer.NewConfigSynthesizer()
	creds, errSynth := synth.ConfigCredentials(&synthesizer.SynthesisContext{
		Config:      cfg,
		Now:         time.Unix(0, 0).UTC(),
		IDGenerator: synthesizer.NewStableIDGenerator(),
	})
	if errSynth != nil {
		report.Errors = append(report.Errors, CheckConfigDiagnostic{
			Stage:   "routing",
			Code:    "credential_synthesis_failed",
			Message: sanitizeDiagnosticError(errSynth),
		})
	} else {
		for _, cred := range creds {
			if cred.Auth == nil {
				continue
			}
			if errWeight := coreauth.ValidateAuthWeight(cred.Auth); errWeight != nil {
				report.Errors = append(report.Errors, CheckConfigDiagnostic{
					Stage:   "routing",
					Code:    "invalid_credential_weight",
					Field:   fmt.Sprintf("api-keys.%s[%d].weight", cred.Family, cred.Index),
					Message: errWeight.Error(),
				})
			}
			credsByProvider[cred.Family]++
		}
	}

	return CheckConfigRoutingSummary{
		Strategy:                strategy,
		SessionAffinity:         cfg.Routing.SessionAffinity,
		CooldownStatusCode:      cfg.EffectiveCooldownStatusCode(),
		ForceModelPrefix:        cfg.ForceModelPrefix,
		SynthesizedCredentials:  len(creds),
		CredentialsByProvider:   credsByProvider,
		OAuthModelAliasChannels: len(cfg.OAuthModelAlias),
		OAuthExcludedChannels:   len(cfg.OAuthExcludedModels),
	}
}

func validateProviderRoutes(cfg *config.Config, report *CheckConfigReport) {
	checkRoute := func(prefix, baseURL, proxyURL string) {
		if errBase := validateUpstreamBaseURL(baseURL); errBase != nil {
			report.Errors = append(report.Errors, CheckConfigDiagnostic{
				Stage:   "routing",
				Code:    "invalid_base_url",
				Field:   prefix + ".base-url",
				Message: errBase.Error(),
			})
		}
		if errProxy := validateProxySetting(proxyURL); errProxy != nil {
			report.Errors = append(report.Errors, CheckConfigDiagnostic{
				Stage:   "routing",
				Code:    "invalid_proxy_url",
				Field:   prefix + ".proxy-url",
				Message: errProxy.Error(),
			})
		}
	}

	for i := range cfg.GeminiKey {
		checkRoute(fmt.Sprintf("api-keys.gemini[%d]", i), cfg.GeminiKey[i].BaseURL, cfg.GeminiKey[i].ProxyURL)
	}
	for i := range cfg.InteractionsKey {
		checkRoute(fmt.Sprintf("api-keys.interactions[%d]", i), cfg.InteractionsKey[i].BaseURL, cfg.InteractionsKey[i].ProxyURL)
	}
	for i := range cfg.ClaudeKey {
		prefix := fmt.Sprintf("api-keys.claude[%d]", i)
		checkRoute(prefix, cfg.ClaudeKey[i].BaseURL, cfg.ClaudeKey[i].ProxyURL)
		if errFP := config.ValidateClaudeFingerprintProfile(cfg.ClaudeKey[i].FingerprintProfile); errFP != nil {
			report.Errors = append(report.Errors, CheckConfigDiagnostic{
				Stage:   "routing",
				Code:    "invalid_fingerprint_profile",
				Field:   prefix + ".fingerprint-profile",
				Message: sanitizeDiagnosticError(errFP),
			})
		}
		if cfg.ClaudeKey[i].Cloak != nil {
			if errEP := config.ValidateClaudeCloakEntrypoint(cfg.ClaudeKey[i].Cloak.Entrypoint); errEP != nil {
				report.Errors = append(report.Errors, CheckConfigDiagnostic{
					Stage:   "routing",
					Code:    "invalid_claude_cloak",
					Field:   prefix + ".cloak.entrypoint",
					Message: sanitizeDiagnosticError(errEP),
				})
			}
			if errTTL := config.ValidateClaudeCloakCacheTTL(cfg.ClaudeKey[i].Cloak.CacheTTL); errTTL != nil {
				report.Errors = append(report.Errors, CheckConfigDiagnostic{
					Stage:   "routing",
					Code:    "invalid_claude_cloak",
					Field:   prefix + ".cloak.cache-ttl",
					Message: sanitizeDiagnosticError(errTTL),
				})
			}
		}
	}
	for i := range cfg.CodexKey {
		checkRoute(fmt.Sprintf("api-keys.codex[%d]", i), cfg.CodexKey[i].BaseURL, cfg.CodexKey[i].ProxyURL)
	}
	for i := range cfg.XAIKey {
		checkRoute(fmt.Sprintf("api-keys.xai[%d]", i), cfg.XAIKey[i].BaseURL, cfg.XAIKey[i].ProxyURL)
	}
	for i := range cfg.MetaKey {
		checkRoute(fmt.Sprintf("api-keys.meta[%d]", i), cfg.MetaKey[i].BaseURL, cfg.MetaKey[i].ProxyURL)
	}
	for i := range cfg.VertexCompatAPIKey {
		checkRoute(fmt.Sprintf("api-keys.vertex[%d]", i), cfg.VertexCompatAPIKey[i].BaseURL, cfg.VertexCompatAPIKey[i].ProxyURL)
	}
	for i := range cfg.OpenAICompatibility {
		compat := &cfg.OpenAICompatibility[i]
		prefix := fmt.Sprintf("api-keys.openai-compatibility[%d]", i)
		if errBase := validateUpstreamBaseURL(compat.BaseURL); errBase != nil {
			report.Errors = append(report.Errors, CheckConfigDiagnostic{
				Stage:   "routing",
				Code:    "invalid_base_url",
				Field:   prefix + ".base-url",
				Message: errBase.Error(),
			})
		}
		for j := range compat.APIKeyEntries {
			if errProxy := validateProxySetting(compat.APIKeyEntries[j].ProxyURL); errProxy != nil {
				report.Errors = append(report.Errors, CheckConfigDiagnostic{
					Stage:   "routing",
					Code:    "invalid_proxy_url",
					Field:   fmt.Sprintf("%s.keys[%d].proxy-url", prefix, j),
					Message: errProxy.Error(),
				})
			}
		}
	}
}

func normalizeCheckRoutingStrategy(raw string) (string, error) {
	if strategy, ok := config.NormalizeRoutingStrategy(raw); ok {
		return strategy, nil
	}
	return "", fmt.Errorf("invalid routing.strategy (supported: round-robin, weighted-round-robin, fill-first)")
}

func validateProxySetting(raw string) error {
	setting, errParse := proxyutil.Parse(raw)
	if errParse != nil {
		return fmt.Errorf("invalid proxy-url %q: %v", proxyutil.Redact(raw), errParse)
	}
	if setting.Mode != proxyutil.ModeProxy || setting.URL == nil {
		return nil
	}
	if strings.TrimSpace(setting.URL.Hostname()) == "" {
		return fmt.Errorf("invalid proxy-url %q: missing host", proxyutil.Redact(raw))
	}
	if portStr := setting.URL.Port(); portStr != "" {
		portNum, errPort := strconv.Atoi(portStr)
		if errPort != nil || portNum < 1 || portNum > 65535 {
			return fmt.Errorf("invalid proxy-url %q: port must be between 1 and 65535", proxyutil.Redact(raw))
		}
	}
	return nil
}

func validateUpstreamBaseURL(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	parsed, errParse := url.Parse(trimmed)
	if errParse != nil {
		return fmt.Errorf("invalid base-url: failed to parse URL")
	}
	safeTarget := redactURLForDiagnostic(parsed)
	scheme := strings.ToLower(parsed.Scheme)
	if (scheme != "http" && scheme != "https") || strings.TrimSpace(parsed.Hostname()) == "" {
		return fmt.Errorf("invalid base-url %q: must be an http(s) URL with a host", safeTarget)
	}
	if portStr := parsed.Port(); portStr != "" {
		portNum, errPort := strconv.Atoi(portStr)
		if errPort != nil || portNum < 1 || portNum > 65535 {
			return fmt.Errorf("invalid base-url %q: port must be between 1 and 65535", safeTarget)
		}
	}
	return nil
}

// redactURLForDiagnostic preserves only scheme and host so credentials, path
// tokens, query parameters, and fragments are never echoed into reports.
func redactURLForDiagnostic(u *url.URL) string {
	if u == nil {
		return "<redacted>"
	}
	scheme := strings.TrimSpace(u.Scheme)
	host := strings.TrimSpace(u.Host)
	switch {
	case scheme != "" && host != "":
		return scheme + "://" + host
	case scheme != "":
		return scheme + "://"
	case host != "":
		return host
	default:
		return "<redacted>"
	}
}

// yamlErrorsHeaders are the headings the YAML library puts before its conversion errors
// (the current release says "construct", the previous one said "unmarshal").
var yamlErrorsHeaders = []string{"yaml: construct errors:", "yaml: unmarshal errors:"}

// yamlConversionMarkers precede the offending scalar in a conversion error.
var yamlConversionMarkers = []string{"cannot construct ", "cannot unmarshal "}

var trustedDiagnosticSuffixes = []string{
	": must be \"sync\", \"batch\", or \"periodic\"",
	" (supported: \"claude-code-cli\" or empty)",
	" (supported: \"cli\", \"sdk-cli\", or empty)",
	" (supported: \"5m\", \"1h\", or empty)",
}

// sanitizeDiagnosticError scrubs raw YAML scalar values, wrapped parse inputs,
// echoed quoted values, and URL credentials/paths/queries so error messages
// cannot leak secrets.
func sanitizeDiagnosticError(err error) string {
	if err == nil {
		return ""
	}
	var typeErr *yaml.TypeError
	if errors.As(err, &typeErr) {
		raw := err.Error()
		prefix, header := "", yamlErrorsHeaders[0]
		for _, candidate := range yamlErrorsHeaders {
			if idx := strings.Index(raw, candidate); idx >= 0 {
				header = candidate
				if idx > 0 {
					prefix = sanitizeDiagnosticMessage(raw[:idx])
				}
				break
			}
		}
		sanitized := make([]string, 0, len(typeErr.Errors))
		for _, item := range typeErr.Errors {
			sanitized = append(sanitized, sanitizeDiagnosticMessage(item))
		}
		return prefix + header + "\n  " + strings.Join(sanitized, "\n  ")
	}

	msg := err.Error()
	var netParseErr *net.ParseError
	if errors.As(err, &netParseErr) && netParseErr.Text != "" {
		rawDetail := fmt.Sprintf("invalid %s: %s", netParseErr.Type, netParseErr.Text)
		safeDetail := fmt.Sprintf("invalid %s: <redacted>", netParseErr.Type)
		msg = strings.ReplaceAll(msg, rawDetail, safeDetail)
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.URL != "" {
		safeURL := "<redacted>"
		if parsed, errParse := url.Parse(urlErr.URL); errParse == nil {
			safeURL = redactURLForDiagnostic(parsed)
		}
		msg = strings.ReplaceAll(msg, urlErr.URL, safeURL)
	}
	return sanitizeDiagnosticMessage(msg)
}

func sanitizeDiagnosticMessage(msg string) string {
	if msg == "" {
		return ""
	}
	// Preserve only exact compile-time constant allowlist suffixes so user input
	// containing marker text such as "(allowed:" can never bypass redaction.
	allowSuffix := ""
	for _, suffix := range trustedDiagnosticSuffixes {
		if strings.HasSuffix(msg, suffix) {
			allowSuffix = suffix
			msg = strings.TrimSuffix(msg, suffix)
			break
		}
	}
	msg = redactYAMLUnmarshalBackticks(msg)
	msg = redactBacktickSpans(msg)
	msg = redactDoubleQuotedSpans(msg)
	msg = redactEmbeddedURLs(msg)
	return msg + allowSuffix
}

func redactYAMLUnmarshalBackticks(msg string) string {
	for _, marker := range yamlConversionMarkers {
		msg = redactBackticksAfter(msg, marker)
	}
	return msg
}

func redactBackticksAfter(msg, prefixMarker string) string {
	const intoMarker = "` into "
	searchFrom := 0
	for {
		idx := strings.Index(msg[searchFrom:], prefixMarker)
		if idx < 0 {
			return msg
		}
		start := searchFrom + idx + len(prefixMarker)
		openTick := strings.IndexByte(msg[start:], '`')
		if openTick < 0 {
			return msg
		}
		tickPos := start + openTick
		closeIdx := strings.LastIndex(msg[tickPos+1:], intoMarker)
		if closeIdx < 0 {
			return msg
		}
		endTick := tickPos + 1 + closeIdx
		replacement := "`<redacted>`"
		msg = msg[:tickPos] + replacement + msg[endTick+1:]
		searchFrom = tickPos + len(replacement)
	}
}

func redactBacktickSpans(msg string) string {
	var b strings.Builder
	b.Grow(len(msg))
	for i := 0; i < len(msg); {
		if msg[i] != '`' {
			b.WriteByte(msg[i])
			i++
			continue
		}
		end := strings.IndexByte(msg[i+1:], '`')
		if end < 0 {
			b.WriteString("`<redacted>`")
			break
		}
		b.WriteString("`<redacted>`")
		i = i + 1 + end + 1
	}
	return b.String()
}

func redactDoubleQuotedSpans(msg string) string {
	var b strings.Builder
	b.Grow(len(msg))
	for i := 0; i < len(msg); {
		if msg[i] != '"' {
			b.WriteByte(msg[i])
			i++
			continue
		}
		j := i + 1
		for j < len(msg) {
			if msg[j] == '\\' && j+1 < len(msg) {
				j += 2
				continue
			}
			if msg[j] == '"' {
				break
			}
			j++
		}
		b.WriteString("\"<redacted>\"")
		if j < len(msg) {
			i = j + 1
		} else {
			break
		}
	}
	return b.String()
}

func redactEmbeddedURLs(msg string) string {
	schemes := []string{"https://", "http://", "socks5h://", "socks5://", "ftp://", "wss://", "ws://"}
	for _, scheme := range schemes {
		searchFrom := 0
		for {
			idx := strings.Index(msg[searchFrom:], scheme)
			if idx < 0 {
				break
			}
			start := searchFrom + idx
			end := start + len(scheme)
			for end < len(msg) && !isURLDelimiter(msg[end]) {
				end++
			}
			rawURL := msg[start:end]
			replacement := "<redacted>"
			if parsed, errParse := url.Parse(rawURL); errParse == nil {
				replacement = redactURLForDiagnostic(parsed)
			}
			msg = msg[:start] + replacement + msg[end:]
			searchFrom = start + len(replacement)
		}
	}
	return msg
}

func isURLDelimiter(ch byte) bool {
	switch ch {
	case ' ', '\t', '\r', '\n', '"', '\'', '`', ',', ';', ')', ']', '}':
		return true
	default:
		return false
	}
}

func countNormalizedAPIKeys(keys []string) int {
	if len(keys) == 0 {
		return 0
	}
	seen := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		trimmed := strings.TrimSpace(key)
		if trimmed == "" {
			continue
		}
		seen[trimmed] = struct{}{}
	}
	return len(seen)
}
