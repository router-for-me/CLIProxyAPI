package config

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/regexp"
	sdkpluginstore "github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginstore"
	log "github.com/sirupsen/logrus"
)

// NormalizePluginsConfig applies default plugin configuration values.
func (cfg *Config) NormalizePluginsConfig() {
	if cfg == nil {
		return
	}
	cfg.Plugins.Dir = strings.TrimSpace(cfg.Plugins.Dir)
	if cfg.Plugins.Dir == "" {
		cfg.Plugins.Dir = defaultPluginsDir
	}
	if len(cfg.Plugins.StoreSources) > 0 {
		sources := make([]string, 0, len(cfg.Plugins.StoreSources))
		for _, source := range cfg.Plugins.StoreSources {
			source = strings.TrimSpace(source)
			if source == "" {
				continue
			}
			sources = append(sources, source)
		}
		cfg.Plugins.StoreSources = sources
	}
	cfg.Plugins.StoreAuth = sdkpluginstore.NormalizeAuthConfigs(cfg.Plugins.StoreAuth)
	if cfg.Plugins.Configs == nil {
		cfg.Plugins.Configs = map[string]PluginInstanceConfig{}
	}
}

// NormalizeClaudeConfig applies default Claude provider configuration values.
func (cfg *Config) NormalizeClaudeConfig() {
	if cfg == nil {
		return
	}
	if cfg.Claude.SessionDatePinDays == nil {
		days := DefaultClaudeSessionDatePinDays
		cfg.Claude.SessionDatePinDays = &days
	}
	normalizeClaudeCloakOptions(&cfg.Claude.Cloak.Entrypoint, &cfg.Claude.Cloak.SystemPromptPrefix, &cfg.Claude.Cloak.SystemPromptPrefixFile, &cfg.Claude.Cloak.CacheTTL)
}

func normalizeClaudeCloakOptions(entrypoint, systemPromptPrefix, systemPromptPrefixFile, cacheTTL *string) {
	if entrypoint != nil {
		if normalized, ok := NormalizeClaudeCloakEntrypoint(*entrypoint); ok {
			*entrypoint = normalized
		} else {
			*entrypoint = strings.TrimSpace(*entrypoint)
		}
	}
	if systemPromptPrefix != nil && strings.TrimSpace(*systemPromptPrefix) == "" {
		*systemPromptPrefix = ""
	}
	if systemPromptPrefixFile != nil {
		*systemPromptPrefixFile = strings.TrimSpace(*systemPromptPrefixFile)
	}
	if cacheTTL != nil {
		if normalized, ok := NormalizeClaudeCloakCacheTTL(*cacheTTL); ok {
			*cacheTTL = normalized
		} else {
			*cacheTTL = strings.TrimSpace(*cacheTTL)
		}
	}
}

// SanitizeCodexHeaderDefaults trims surrounding whitespace from the
// configured Codex header fallback values.
func (cfg *Config) SanitizeCodexHeaderDefaults() {
	if cfg == nil {
		return
	}
	cfg.CodexHeaderDefaults.UserAgent = strings.TrimSpace(cfg.CodexHeaderDefaults.UserAgent)
	cfg.CodexHeaderDefaults.BetaFeatures = strings.TrimSpace(cfg.CodexHeaderDefaults.BetaFeatures)
	cfg.Codex.SignInWithChatGPTIdentifier = strings.TrimSpace(cfg.Codex.SignInWithChatGPTIdentifier)
}

// SanitizeClientCodex trims and deduplicates configured client.codex string lists.
func (cfg *Config) SanitizeClientCodex() {
	if cfg == nil {
		return
	}
	cfg.Client.Codex.ExtraUserAgents = NormalizeCodexExtraUserAgents(cfg.Client.Codex.ExtraUserAgents)
}

// SanitizeClaudeHeaderDefaults trims surrounding whitespace from the
// configured Claude fingerprint baseline values, normalizes the native
// entrypoint and beta override lists, and resets an unknown client-request-id
// mode to the default.
func (cfg *Config) SanitizeClaudeHeaderDefaults() {
	if cfg == nil {
		return
	}
	cfg.ClaudeHeaderDefaults.NativeEntrypoints = normalizeClaudeEntrypointNames(cfg.ClaudeHeaderDefaults.NativeEntrypoints)
	cfg.ClaudeHeaderDefaults.AnthropicBetaStrip = normalizeClaudeBetaNames(cfg.ClaudeHeaderDefaults.AnthropicBetaStrip)
	cfg.ClaudeHeaderDefaults.AnthropicBetaAppend = normalizeClaudeBetaNames(cfg.ClaudeHeaderDefaults.AnthropicBetaAppend)
	mode := strings.ToLower(strings.TrimSpace(cfg.ClaudeHeaderDefaults.ClientRequestID))
	switch mode {
	case "", ClaudeClientRequestIDOn, ClaudeClientRequestIDOff, ClaudeClientRequestIDPassthrough:
	default:
		log.Warnf("unrecognized claude header-defaults client-request-id %q (supported: on, off, passthrough); falling back to on", cfg.ClaudeHeaderDefaults.ClientRequestID)
		mode = ""
	}
	cfg.ClaudeHeaderDefaults.ClientRequestID = mode
	cfg.ClaudeHeaderDefaults.UserAgent = strings.TrimSpace(cfg.ClaudeHeaderDefaults.UserAgent)
	cfg.ClaudeHeaderDefaults.MinNativeVersion = strings.TrimSpace(cfg.ClaudeHeaderDefaults.MinNativeVersion)
	cfg.ClaudeHeaderDefaults.PackageVersion = strings.TrimSpace(cfg.ClaudeHeaderDefaults.PackageVersion)
	cfg.ClaudeHeaderDefaults.RuntimeVersion = strings.TrimSpace(cfg.ClaudeHeaderDefaults.RuntimeVersion)
	cfg.ClaudeHeaderDefaults.OS = strings.TrimSpace(cfg.ClaudeHeaderDefaults.OS)
	cfg.ClaudeHeaderDefaults.Arch = strings.TrimSpace(cfg.ClaudeHeaderDefaults.Arch)
	cfg.ClaudeHeaderDefaults.Timeout = strings.TrimSpace(cfg.ClaudeHeaderDefaults.Timeout)
	cfg.ClaudeHeaderDefaults.Timezone = strings.TrimSpace(cfg.ClaudeHeaderDefaults.Timezone)
}

// normalizeClaudeEntrypointNames trims and lowercases entrypoint names,
// dropping empty and duplicate entries while keeping the configured order.
func normalizeClaudeEntrypointNames(names []string) []string {
	if len(names) == 0 {
		return nil
	}
	out := make([]string, 0, len(names))
	seen := make(map[string]struct{}, len(names))
	for _, name := range names {
		name = strings.ToLower(strings.TrimSpace(name))
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// normalizeClaudeBetaNames trims beta names and drops empty and duplicate
// entries while keeping the configured order.
func normalizeClaudeBetaNames(names []string) []string {
	if len(names) == 0 {
		return nil
	}
	out := make([]string, 0, len(names))
	seen := make(map[string]struct{}, len(names))
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// SanitizeOAuthModelAlias normalizes and deduplicates global OAuth model name aliases.
// It trims whitespace, normalizes channel keys to lower-case, drops empty entries,
// allows multiple aliases per upstream name, and ensures aliases are unique within each channel.
func (cfg *Config) SanitizeOAuthModelAlias() {
	if cfg == nil || len(cfg.OAuthModelAlias) == 0 {
		return
	}
	rawChannels := make([]string, 0, len(cfg.OAuthModelAlias))
	for rawChannel := range cfg.OAuthModelAlias {
		rawChannels = append(rawChannels, rawChannel)
	}
	sort.Strings(rawChannels)

	out := make(map[string][]OAuthModelAlias, len(cfg.OAuthModelAlias))
	seenByChannel := make(map[string]map[string]struct{}, len(cfg.OAuthModelAlias))
	for _, rawChannel := range rawChannels {
		aliases := cfg.OAuthModelAlias[rawChannel]
		channel := strings.ToLower(strings.TrimSpace(rawChannel))
		if channel == "" || len(aliases) == 0 {
			continue
		}
		seenAlias := seenByChannel[channel]
		if seenAlias == nil {
			seenAlias = make(map[string]struct{}, len(aliases))
			seenByChannel[channel] = seenAlias
		}
		clean := out[channel]
		for _, entry := range aliases {
			name := strings.TrimSpace(entry.Name)
			alias := strings.TrimSpace(entry.Alias)
			if name == "" || alias == "" {
				continue
			}
			if name == alias {
				continue
			}
			aliasKey := strings.ToLower(alias)
			if _, ok := seenAlias[aliasKey]; ok {
				continue
			}
			seenAlias[aliasKey] = struct{}{}
			var openAPI *bool
			if entry.OpenAPI != nil {
				value := *entry.OpenAPI
				openAPI = &value
			}
			clean = append(clean, OAuthModelAlias{
				OpenAPI:      openAPI,
				Name:         name,
				Alias:        alias,
				Fork:         entry.Fork,
				DisplayName:  strings.TrimSpace(entry.DisplayName),
				ForceMapping: entry.ForceMapping,
			})
		}
		if len(clean) > 0 {
			out[channel] = clean
		}
	}
	cfg.OAuthModelAlias = out
}

// SanitizeOAuthSettings normalizes and deduplicates global OAuth model settings.
// It trims whitespace, normalizes channel keys to lower-case, drops empty entries,
// and ensures entries are unique within each channel.
func (cfg *Config) SanitizeOAuthSettings() {
	if cfg == nil || len(cfg.OAuthSettings) == 0 {
		return
	}
	rawChannels := make([]string, 0, len(cfg.OAuthSettings))
	for rawChannel := range cfg.OAuthSettings {
		rawChannels = append(rawChannels, rawChannel)
	}
	sort.Strings(rawChannels)

	grouped := make(map[string][]OAuthModelSetting, len(cfg.OAuthSettings))
	for _, rawChannel := range rawChannels {
		settings := cfg.OAuthSettings[rawChannel]
		channel := strings.ToLower(strings.TrimSpace(rawChannel))
		if channel == "" || len(settings) == 0 {
			continue
		}
		grouped[channel] = append(grouped[channel], settings...)
	}

	out := make(map[string][]OAuthModelSetting, len(grouped))
	for channel, settings := range grouped {
		seen := make(map[string]struct{}, len(settings))
		reversed := make([]OAuthModelSetting, 0, len(settings))
		for i := len(settings) - 1; i >= 0; i-- {
			entry := settings[i]
			name := strings.TrimSpace(entry.Name)
			if name == "" {
				continue
			}
			alias := strings.TrimSpace(entry.Alias)
			key := strings.ToLower(name) + "->" + strings.ToLower(alias)
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			var openAPI *bool
			if entry.OpenAPI != nil {
				value := *entry.OpenAPI
				openAPI = &value
			}
			reversed = append(reversed, OAuthModelSetting{
				OpenAPI:          openAPI,
				Name:             name,
				Alias:            alias,
				MaxContextLength: entry.MaxContextLength,
			})
		}
		if len(reversed) > 0 {
			clean := make([]OAuthModelSetting, len(reversed))
			for i := range reversed {
				clean[len(reversed)-1-i] = reversed[i]
			}
			out[channel] = clean
		}
	}
	cfg.OAuthSettings = out
}

// sanitizeRequestScopedErrorRules trims whitespace, lowercases actions, and drops invalid rules.
func sanitizeRequestScopedErrorRules(rules []RequestScopedErrorRule) []RequestScopedErrorRule {
	if len(rules) == 0 {
		return nil
	}
	clean := make([]RequestScopedErrorRule, 0, len(rules))
	for _, r := range rules {
		action := strings.ToLower(strings.TrimSpace(r.Action))
		match := make([]string, 0, len(r.Match))
		for _, m := range r.Match {
			if tm := strings.TrimSpace(m); tm != "" {
				match = append(match, tm)
			}
		}
		matchRegexr := make([]string, 0, len(r.MatchRegexr))
		for _, re := range r.MatchRegexr {
			if tre := strings.TrimSpace(re); tre != "" {
				matchRegexr = append(matchRegexr, tre)
			}
		}
		if r.Status <= 0 || (len(match) == 0 && len(matchRegexr) == 0) || action == "" {
			continue
		}
		clean = append(clean, RequestScopedErrorRule{
			Status:      r.Status,
			Match:       match,
			MatchRegexr: matchRegexr,
			Action:      action,
		})
	}
	if len(clean) == 0 {
		return nil
	}
	return clean
}

// SanitizeOAuthRequestScopedErrors normalizes and validates global OAuth request-scoped error rules.
// It trims whitespace, normalizes channel keys to lower-case, validates status/action, and drops invalid rules.
func (cfg *Config) SanitizeOAuthRequestScopedErrors() {
	if cfg == nil || len(cfg.OAuthRequestScopedErrors) == 0 {
		return
	}
	rawChannels := make([]string, 0, len(cfg.OAuthRequestScopedErrors))
	for rawChannel := range cfg.OAuthRequestScopedErrors {
		rawChannels = append(rawChannels, rawChannel)
	}
	sort.Strings(rawChannels)

	out := make(map[string][]RequestScopedErrorRule, len(cfg.OAuthRequestScopedErrors))
	for _, rawChannel := range rawChannels {
		rules := cfg.OAuthRequestScopedErrors[rawChannel]
		channel := strings.ToLower(strings.TrimSpace(rawChannel))
		if channel == "" {
			continue
		}
		if clean := sanitizeRequestScopedErrorRules(rules); len(clean) > 0 {
			out[channel] = append(out[channel], clean...)
		}
	}
	if len(out) == 0 {
		cfg.OAuthRequestScopedErrors = nil
		return
	}
	cfg.OAuthRequestScopedErrors = out
}

// SanitizeOpenAICompatibility removes OpenAI-compatibility provider entries that are
// not actionable, specifically those missing a BaseURL. It trims whitespace before
// evaluation and preserves the relative order of remaining entries.
func (cfg *Config) SanitizeOpenAICompatibility() {
	if cfg == nil || len(cfg.OpenAICompatibility) == 0 {
		return
	}
	out := make([]OpenAICompatibility, 0, len(cfg.OpenAICompatibility))
	for i := range cfg.OpenAICompatibility {
		e := cfg.OpenAICompatibility[i]
		e.Name = strings.TrimSpace(e.Name)
		e.AccountID = strings.TrimSpace(e.AccountID)
		e.Prefix = normalizeModelPrefix(e.Prefix)
		e.BaseURL = strings.TrimSpace(e.BaseURL)
		e.Headers = NormalizeHeaders(e.Headers)
		for j := range e.APIKeyEntries {
			e.APIKeyEntries[j].AccountID = strings.TrimSpace(e.APIKeyEntries[j].AccountID)
		}
		if e.BaseURL == "" {
			// Skip providers with no base-url; treated as removed
			continue
		}
		out = append(out, e)
	}
	cfg.OpenAICompatibility = out
}

// SanitizeCodexKeys removes Codex API key entries missing a BaseURL.
// It trims whitespace and preserves order for remaining entries.
func (cfg *Config) SanitizeCodexKeys() {
	if cfg == nil {
		return
	}
	cfg.CodexKey = sanitizeCodexKeyEntries(cfg.CodexKey, "codex")
}

// SanitizeXAIKeys removes xAI API key entries missing a BaseURL.
// It applies the same normalization rules as codex-api-key.
func (cfg *Config) SanitizeXAIKeys() {
	if cfg == nil {
		return
	}
	cfg.XAIKey = sanitizeCodexKeyEntries(cfg.XAIKey, "xai")
}

// SanitizeMetaKeys normalizes Meta API key entries, defaulting BaseURL to https://api.meta.ai/v1 if empty.
func (cfg *Config) SanitizeMetaKeys() {
	if cfg == nil {
		return
	}
	cfg.MetaKey = sanitizeCodexKeyEntries(cfg.MetaKey, "meta")
}

// DefaultCredentialBaseURL returns the implicit config endpoint. Providers
// which defer endpoint selection to their executor have no config default.
func DefaultCredentialBaseURL(provider string) string {
	if strings.EqualFold(strings.TrimSpace(provider), "meta") {
		return "https://api.meta.ai/v1"
	}
	return ""
}

// NormalizeProviderFields applies provider defaults independently of file-only
// filtering. Stored option trees may omit their credential and endpoint fields.
func (e *CodexKey) NormalizeProviderFields(provider string) {
	e.AccountID = strings.TrimSpace(e.AccountID)
	e.Prefix = normalizeModelPrefix(e.Prefix)
	e.BaseURL = strings.TrimSpace(e.BaseURL)
	e.Headers = NormalizeHeaders(e.Headers)
	e.ExcludedModels = NormalizeExcludedModels(e.ExcludedModels)
	if provider == "meta" {
		e.APIKey = strings.TrimSpace(e.APIKey)
		if e.BaseURL == "" {
			e.BaseURL = DefaultCredentialBaseURL(provider)
		}
	}
	if provider == "xai" || provider == "meta" {
		e.AlphaSearch = false
		e.HTTPToWebsockets = false
	}
}

func sanitizeCodexKeyEntries(entries []CodexKey, provider string) []CodexKey {
	if len(entries) == 0 {
		return entries
	}
	out := make([]CodexKey, 0, len(entries))
	for _, entry := range entries {
		entry.NormalizeProviderFields(provider)
		if provider == "meta" {
			// DCA tokens require OAuth storage.
			if entry.APIKey == "" || strings.HasPrefix(entry.APIKey, "dca:") {
				continue
			}
		} else if entry.BaseURL == "" {
			continue
		}
		out = append(out, entry)
	}
	return out
}

// NormalizeSensitiveWordsReplace trims replacement target keys, drops blank keys,
// and preserves replacement values (including empty strings for phrase deletion).
func NormalizeSensitiveWordsReplace(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	keys := make([]string, 0, len(in))
	for k := range in {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make(map[string]string, len(in))
	for _, rawKey := range keys {
		trimmedKey := strings.TrimSpace(rawKey)
		if trimmedKey == "" {
			continue
		}
		if _, exists := out[trimmedKey]; exists && rawKey != trimmedKey {
			continue
		}
		out[trimmedKey] = in[rawKey]
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// NormalizeSensitivePatternsReplace validates Go RE2 regex rules, logs and drops
// invalid or blank patterns, and preserves replacement values (including empty strings).
func NormalizeSensitivePatternsReplace(in []SensitivePatternRule) []SensitivePatternRule {
	if len(in) == 0 {
		return nil
	}
	out := make([]SensitivePatternRule, 0, len(in))
	for i, rule := range in {
		if strings.TrimSpace(rule.Pattern) == "" {
			continue
		}
		if _, errCompile := regexp.Compile(rule.Pattern); errCompile != nil {
			log.WithFields(log.Fields{
				"rule_index": i + 1,
				"pattern":    rule.Pattern,
				"error":      errCompile,
			}).Warn("sensitive-patterns-replace rule dropped: invalid regex")
			continue
		}
		out = append(out, SensitivePatternRule{
			Pattern:     rule.Pattern,
			Replacement: rule.Replacement,
		})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// NormalizeAntigravityAICodeEndpointMode validates and normalizes
// antigravity.aicode-endpoint-mode. Supported values are "", "v1internal",
// "auto", and "v1alpha".
func NormalizeAntigravityAICodeEndpointMode(raw string) (string, bool) {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	switch trimmed {
	case "", AntigravityAICodeEndpointModeV1Internal, AntigravityAICodeEndpointModeAuto, AntigravityAICodeEndpointModeV1Alpha:
		return trimmed, true
	default:
		return "", false
	}
}

// ValidateAntigravityAICodeEndpointMode validates antigravity.aicode-endpoint-mode
// consistently across startup config loading and management writes.
func ValidateAntigravityAICodeEndpointMode(raw string) error {
	if _, ok := NormalizeAntigravityAICodeEndpointMode(raw); !ok {
		return fmt.Errorf("invalid oauth.providers.antigravity.aicode-endpoint-mode %q (allowed: v1internal, auto, v1alpha)", raw)
	}
	return nil
}

// Validate checks Antigravity provider settings before they are applied.
func (cfg AntigravityConfig) Validate() error {
	const prefix = "oauth.providers.antigravity."
	switch cfg.RefreshMode {
	case "", "proactive", "lazy":
	default:
		return fmt.Errorf("invalid %srefresh-mode %q", prefix, cfg.RefreshMode)
	}
	if cfg.RefreshLead != "" {
		if d, errParse := time.ParseDuration(cfg.RefreshLead); errParse != nil || d <= 0 {
			return fmt.Errorf("invalid %srefresh-lead %q", prefix, cfg.RefreshLead)
		}
	}
	if cfg.GzipRequestMinBytes != nil && *cfg.GzipRequestMinBytes < -1 {
		return fmt.Errorf("invalid %sgzip-request-min-bytes: minimum is -1", prefix)
	}
	switch cfg.UserAgentPlatform {
	case "", "host", "aix/ppc64", "android/386", "android/amd64", "android/arm", "android/arm64", "darwin/amd64", "darwin/arm64", "dragonfly/amd64", "freebsd/386", "freebsd/amd64", "freebsd/arm", "freebsd/arm64", "illumos/amd64", "ios/amd64", "ios/arm64", "js/wasm", "linux/386", "linux/amd64", "linux/arm", "linux/arm64", "linux/loong64", "linux/mips", "linux/mips64", "linux/mips64le", "linux/mipsle", "linux/ppc64", "linux/ppc64le", "linux/riscv64", "linux/s390x", "netbsd/386", "netbsd/amd64", "netbsd/arm", "netbsd/arm64", "openbsd/386", "openbsd/amd64", "openbsd/arm", "openbsd/arm64", "openbsd/ppc64", "openbsd/riscv64", "plan9/386", "plan9/amd64", "plan9/arm", "solaris/amd64", "wasip1/wasm", "windows/386", "windows/amd64", "windows/arm64":
	default:
		return fmt.Errorf("invalid %suser-agent-platform %q: expected host or a Go OS/architecture pair", prefix, cfg.UserAgentPlatform)
	}

	switch raw := strings.TrimSpace(cfg.TOSPauseWindow); strings.ToLower(raw) {
	case "", "0", "off", "false", "none", "disabled":
	default:
		if window, errParse := time.ParseDuration(raw); errParse != nil || window <= 0 {
			return fmt.Errorf("invalid %stos-pause-window %q: expected a positive Go duration or an explicit disable value", prefix, raw)
		}
	}
	if raw := strings.TrimSpace(cfg.ConnectionPool.IdleConnTimeout); raw != "" {
		if idle, errParse := time.ParseDuration(raw); errParse != nil || idle <= 0 {
			return fmt.Errorf("invalid %sconnection-pool.idle-conn-timeout %q: expected a positive Go duration", prefix, raw)
		}
	}
	return ValidateAntigravityAICodeEndpointMode(cfg.AICodeEndpointMode)
}

// Validate checks Meta provider settings before they are applied.
func (cfg MetaConfig) Validate() error {
	const prefix = "upstream.meta."
	if raw := strings.TrimSpace(cfg.ConnectionPool.IdleConnTimeout); raw != "" {
		if idle, errParse := time.ParseDuration(raw); errParse != nil || idle <= 0 {
			return fmt.Errorf("invalid %sconnection-pool.idle-conn-timeout %q: expected a positive Go duration", prefix, raw)
		}
	}
	return nil
}

// SanitizeMeta normalizes Meta provider settings.
func (cfg *Config) SanitizeMeta() {
	if cfg == nil {
		return
	}
	cfg.Meta.ConnectionPool.IdleConnTimeout = strings.TrimSpace(cfg.Meta.ConnectionPool.IdleConnTimeout)
}

// SanitizeAntigravity normalizes Antigravity provider settings.
func (cfg *Config) SanitizeAntigravity() {
	if cfg == nil {
		return
	}
	cfg.Antigravity.TOSPauseWindow = strings.TrimSpace(cfg.Antigravity.TOSPauseWindow)
	cfg.Antigravity.ConnectionPool.IdleConnTimeout = strings.TrimSpace(cfg.Antigravity.ConnectionPool.IdleConnTimeout)
	cfg.Antigravity.SensitiveWordsReplace = NormalizeSensitiveWordsReplace(cfg.Antigravity.SensitiveWordsReplace)
	cfg.Antigravity.SensitivePatternsReplace = NormalizeSensitivePatternsReplace(cfg.Antigravity.SensitivePatternsReplace)
	if normalized, ok := NormalizeAntigravityAICodeEndpointMode(cfg.Antigravity.AICodeEndpointMode); ok {
		cfg.Antigravity.AICodeEndpointMode = normalized
	} else {
		cfg.Antigravity.AICodeEndpointMode = strings.TrimSpace(cfg.Antigravity.AICodeEndpointMode)
	}
}

// SanitizeGoogleUltra trims Google AI Ultra OAuth configuration fields.
func (cfg *Config) SanitizeGoogleUltra() {
	if cfg == nil {
		return
	}
	cfg.GoogleUltra.ClientID = strings.TrimSpace(cfg.GoogleUltra.ClientID)
	cfg.GoogleUltra.ClientSecret = strings.TrimSpace(cfg.GoogleUltra.ClientSecret)
	cfg.GoogleUltra.ClientVersion = strings.TrimSpace(cfg.GoogleUltra.ClientVersion)
}

// SanitizeDevin normalizes Devin sensitive-word settings.
func (cfg *Config) SanitizeDevin() {
	if cfg == nil {
		return
	}
	cfg.Devin.SensitiveWordsReplace = NormalizeSensitiveWordsReplace(cfg.Devin.SensitiveWordsReplace)
	cfg.Devin.SensitivePatternsReplace = NormalizeSensitivePatternsReplace(cfg.Devin.SensitivePatternsReplace)
}

// NormalizeCloakConfig trims strings and removes blank sensitive words.
func NormalizeCloakConfig(cloak *CloakConfig) *CloakConfig {
	if cloak == nil {
		return nil
	}
	cloak.Mode = strings.TrimSpace(cloak.Mode)
	if len(cloak.SensitiveWords) > 0 {
		normalizedWords := make([]string, 0, len(cloak.SensitiveWords))
		for _, w := range cloak.SensitiveWords {
			if trimmed := strings.TrimSpace(w); trimmed != "" {
				normalizedWords = append(normalizedWords, trimmed)
			}
		}
		if len(normalizedWords) > 0 {
			cloak.SensitiveWords = normalizedWords
		} else {
			cloak.SensitiveWords = nil
		}
	} else {
		cloak.SensitiveWords = nil
	}
	cloak.SensitiveWordsReplace = NormalizeSensitiveWordsReplace(cloak.SensitiveWordsReplace)
	cloak.SensitivePatternsReplace = NormalizeSensitivePatternsReplace(cloak.SensitivePatternsReplace)
	normalizeClaudeCloakOptions(&cloak.Entrypoint, &cloak.SystemPromptPrefix, &cloak.SystemPromptPrefixFile, &cloak.CacheTTL)
	return cloak
}

// SanitizeClaudeKeys normalizes headers for Claude credentials.
func (cfg *Config) SanitizeClaudeKeys() {
	if cfg == nil || len(cfg.ClaudeKey) == 0 {
		return
	}
	for i := range cfg.ClaudeKey {
		cfg.ClaudeKey[i].NormalizeProviderFields()
	}
}

// NormalizeProviderFields also applies to persisted Claude execution options.
func (entry *ClaudeKey) NormalizeProviderFields() {
	entry.AccountID = strings.TrimSpace(entry.AccountID)
	entry.Prefix = normalizeModelPrefix(entry.Prefix)
	entry.Headers = NormalizeHeaders(entry.Headers)
	entry.ExcludedModels = NormalizeExcludedModels(entry.ExcludedModels)
	entry.Cloak = NormalizeCloakConfig(entry.Cloak)
	// Only a recognized value is rewritten. An unrecognized one is preserved as
	// written so sanitizing a config file never destroys operator input; the
	// request path falls back to the default profile and reports it once.
	if normalized, ok := NormalizeClaudeFingerprintProfile(entry.FingerprintProfile); ok {
		entry.FingerprintProfile = normalized
	} else {
		entry.FingerprintProfile = strings.TrimSpace(entry.FingerprintProfile)
	}
}

func sanitizeGeminiKeyEntries(entries []GeminiKey) []GeminiKey {
	seen := make(map[string]struct{}, len(entries))
	out := entries[:0]
	for i := range entries {
		entry := entries[i]
		entry.APIKey = strings.TrimSpace(entry.APIKey)
		entry.BaseURL = strings.TrimSpace(entry.BaseURL)
		if entry.APIKey == "" && entry.BaseURL == "" {
			continue
		}
		entry.AccountID = strings.TrimSpace(entry.AccountID)
		entry.Prefix = normalizeModelPrefix(entry.Prefix)
		entry.ProxyURL = strings.TrimSpace(entry.ProxyURL)
		entry.Headers = NormalizeHeaders(entry.Headers)
		entry.ExcludedModels = NormalizeExcludedModels(entry.ExcludedModels)
		uniqueKey := formatGeminiKeyDedupID(entry)
		if _, exists := seen[uniqueKey]; exists {
			continue
		}
		seen[uniqueKey] = struct{}{}
		out = append(out, entry)
	}
	return out
}

func formatGeminiKeyDedupID(entry GeminiKey) string {
	var b strings.Builder
	b.WriteString(entry.APIKey)
	b.WriteByte(0)
	b.WriteString(entry.BaseURL)
	b.WriteByte(0)
	b.WriteString(entry.ProxyURL)
	b.WriteByte(0)
	b.WriteString(entry.Prefix)
	b.WriteByte(0)
	b.WriteString(FormatSortedHeaders(entry.Headers))
	b.WriteByte(0)
	b.WriteString(FormatConnectionPoolDedupID(entry.ConnectionPool))
	return b.String()
}

// FormatConnectionPoolDedupID serializes a per-credential connection-pool override
// deterministically for credential deduplication and auth-index mapping.
func FormatConnectionPoolDedupID(pool *ProxyConnectionPoolConfig) string {
	if pool == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("pool:")
	if pool.Enabled != nil {
		b.WriteString(strconv.FormatBool(*pool.Enabled))
	}
	b.WriteByte(0)
	b.WriteString(strings.TrimSpace(pool.IdleConnTimeout))
	b.WriteByte(0)
	if pool.MaxIdleConnsPerHost != nil {
		b.WriteString(strconv.Itoa(*pool.MaxIdleConnsPerHost))
	}
	return b.String()
}

// FormatSortedHeaders serializes headers deterministically with null byte separators.
func FormatSortedHeaders(headers map[string]string) string {
	if len(headers) == 0 {
		return ""
	}
	keys := make([]string, 0, len(headers))
	for k := range headers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k)
		b.WriteByte(0)
		b.WriteString(headers[k])
		b.WriteByte(0)
	}
	return b.String()
}

// SanitizeGeminiKeys deduplicates and normalizes Gemini credentials.
// It uses API key, base URL, proxy URL, prefix, and custom headers as the uniqueness key.
func (cfg *Config) SanitizeGeminiKeys() {
	if cfg == nil {
		return
	}
	cfg.GeminiKey = sanitizeGeminiKeyEntries(cfg.GeminiKey)
}

// SanitizeInteractionsKeys deduplicates and normalizes native Interactions credentials.
// It uses API key, base URL, proxy URL, prefix, and custom headers as the uniqueness key.
func (cfg *Config) SanitizeInteractionsKeys() {
	if cfg == nil {
		return
	}
	cfg.InteractionsKey = sanitizeGeminiKeyEntries(cfg.InteractionsKey)
}

func normalizeModelPrefix(prefix string) string {
	trimmed := strings.TrimSpace(prefix)
	trimmed = strings.Trim(trimmed, "/")
	if trimmed == "" {
		return ""
	}
	if strings.Contains(trimmed, "/") {
		return ""
	}
	return trimmed
}

// NormalizeHeaders trims header keys and values and removes empty pairs.
func NormalizeHeaders(headers map[string]string) map[string]string {
	if len(headers) == 0 {
		return nil
	}
	keys := make([]string, 0, len(headers))
	for k := range headers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	clean := make(map[string]string, len(headers))
	for _, rawKey := range keys {
		key := strings.TrimSpace(rawKey)
		val := strings.TrimSpace(headers[rawKey])
		if key == "" || val == "" {
			continue
		}
		// A name that is already exact wins over one that only had spaces around it.
		if _, exists := clean[key]; exists && rawKey != key {
			continue
		}
		clean[key] = val
	}
	if len(clean) == 0 {
		return nil
	}
	return clean
}

// NormalizeExcludedModels trims, lowercases, and deduplicates model exclusion patterns.
// It preserves the order of first occurrences and drops empty entries.
func NormalizeExcludedModels(models []string) []string {
	if len(models) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(models))
	out := make([]string, 0, len(models))
	for _, raw := range models {
		trimmed := strings.ToLower(strings.TrimSpace(raw))
		if trimmed == "" {
			continue
		}
		if _, exists := seen[trimmed]; exists {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// NormalizeOAuthExcludedModels cleans provider -> excluded models mappings by normalizing provider keys
// and applying model exclusion normalization to each entry.
func NormalizeOAuthExcludedModels(entries map[string][]string) map[string][]string {
	if len(entries) == 0 {
		return nil
	}
	providers := make([]string, 0, len(entries))
	for provider := range entries {
		providers = append(providers, provider)
	}
	sort.Strings(providers)

	grouped := make(map[string][]string, len(entries))
	for _, provider := range providers {
		models := entries[provider]
		key := strings.ToLower(strings.TrimSpace(provider))
		if key == "" || len(models) == 0 {
			continue
		}
		grouped[key] = append(grouped[key], models...)
	}

	out := make(map[string][]string, len(grouped))
	for key, models := range grouped {
		normalized := NormalizeExcludedModels(models)
		if len(normalized) == 0 {
			continue
		}
		out[key] = normalized
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
