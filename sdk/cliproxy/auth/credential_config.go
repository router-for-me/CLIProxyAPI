package auth

import (
	"net/url"
	"strconv"
	"strings"
)

// APIKeyConfigEntry describes the credential identity shared by provider configurations.
type APIKeyConfigEntry interface {
	GetAPIKey() string
	GetBaseURL() string
	GetPrefix() string
	GetProxyURL() string
}

func configEntryForAuthIndex[T any](auth *Auth, entries []T) *T {
	if auth == nil || auth.AuthSourceKind() != AuthSourceConfig || auth.Attributes == nil {
		return nil
	}
	index, errIndex := strconv.Atoi(strings.TrimSpace(auth.Attributes[AttributeConfigIndex]))
	if errIndex != nil || index < 0 || index >= len(entries) {
		return nil
	}
	return &entries[index]
}

// ResolveAPIKeyConfig matches execution settings. Unlike catalog publication,
// it can disambiguate legacy credentials by their prefix and proxy.
func ResolveAPIKeyConfig[T APIKeyConfigEntry](entries []T, auth *Auth) *T {
	if auth == nil || len(entries) == 0 {
		return nil
	}
	attrKey := strings.TrimSpace(auth.Attributes[AttributeAPIKey])
	attrBase := strings.TrimSpace(auth.Attributes["base_url"])
	matchesCredentials := func(entry T) bool {
		cfgKey := strings.TrimSpace(entry.GetAPIKey())
		cfgBase := strings.TrimSpace(entry.GetBaseURL())
		if attrKey != "" && attrBase != "" {
			return strings.EqualFold(cfgKey, attrKey) && strings.EqualFold(cfgBase, attrBase)
		}
		if attrKey != "" {
			return strings.EqualFold(cfgKey, attrKey) && (cfgBase == "" || strings.EqualFold(cfgBase, attrBase))
		}
		return attrBase != "" && strings.EqualFold(cfgBase, attrBase)
	}
	if indexed := configEntryForAuthIndex(auth, entries); indexed != nil && matchesCredentials(*indexed) {
		return indexed
	}
	for i := range entries {
		entry := entries[i]
		if matchesCredentials(entry) && strings.EqualFold(strings.TrimSpace(entry.GetPrefix()), strings.TrimSpace(auth.Prefix)) && strings.EqualFold(strings.TrimSpace(entry.GetProxyURL()), strings.TrimSpace(auth.ProxyURL)) {
			return &entries[i]
		}
	}
	for i := range entries {
		if matchesCredentials(entries[i]) {
			return &entries[i]
		}
	}
	if attrKey != "" {
		for i := range entries {
			if strings.EqualFold(strings.TrimSpace(entries[i].GetAPIKey()), attrKey) {
				return &entries[i]
			}
		}
	}
	return nil
}

// ResolveCatalogAPIKeyConfig selects the model catalog for an API key. A
// configuration index can go stale after a reload, so revalidate the key and
// endpoint before using it. Indexed credentials must never fall back by key alone.
func ResolveCatalogAPIKeyConfig[T APIKeyConfigEntry](entries []T, auth *Auth) *T {
	if auth == nil || len(entries) == 0 {
		return nil
	}
	key := strings.TrimSpace(auth.Attributes[AttributeAPIKey])
	base := strings.TrimSpace(auth.Attributes["base_url"])
	if key == "" && base == "" {
		return nil
	}
	indexed := auth.AuthSourceKind() == AuthSourceConfig && strings.TrimSpace(auth.Attributes[AttributeConfigIndex]) != ""
	matches := func(entry T) bool {
		return (key == "" && !indexed || strings.TrimSpace(entry.GetAPIKey()) == key) && configBaseURLsEqual(entry.GetBaseURL(), base)
	}
	if indexed {
		if entry := configEntryForAuthIndex(auth, entries); entry != nil && matches(*entry) {
			return entry
		}
	}
	for i := range entries {
		if matches(entries[i]) {
			return &entries[i]
		}
	}
	if indexed || key == "" {
		return nil
	}
	provider := strings.ToLower(strings.TrimSpace(auth.Provider))
	for i := range entries {
		entry := entries[i]
		if strings.TrimSpace(entry.GetAPIKey()) == key && (provider == "claude" || provider == "vertex" || strings.TrimSpace(entry.GetBaseURL()) == "") {
			return &entries[i]
		}
	}
	return nil
}

func configBaseURLsEqual(a, b string) bool {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	if a == b {
		return true
	}
	if a == "" || b == "" {
		return false
	}
	parsedA, errA := url.Parse(a)
	parsedB, errB := url.Parse(b)
	if errA != nil || errB != nil || parsedA.Scheme == "" || parsedB.Scheme == "" || parsedA.Host == "" || parsedB.Host == "" {
		return false
	}
	return strings.EqualFold(parsedA.Scheme, parsedB.Scheme) &&
		strings.EqualFold(parsedA.Host, parsedB.Host) &&
		parsedA.User.String() == parsedB.User.String() &&
		parsedA.EscapedPath() == parsedB.EscapedPath() &&
		parsedA.ForceQuery == parsedB.ForceQuery &&
		parsedA.RawQuery == parsedB.RawQuery &&
		parsedA.Fragment == parsedB.Fragment
}

// OpenAICompatConfigEntry identifies a configured OpenAI-compatible provider.
type OpenAICompatConfigEntry interface {
	CompatibilityIdentity() (name, baseURL string, disabled bool)
}

// ResolveOpenAICompatConfig matches execution settings by configuration index,
// then by the names advertised by the credential.
func ResolveOpenAICompatConfig[T OpenAICompatConfigEntry](entries []T, auth *Auth, providerKey, compatName string) *T {
	if indexed := configEntryForAuthIndex(auth, entries); indexed != nil {
		if _, _, disabled := (*indexed).CompatibilityIdentity(); !disabled {
			return indexed
		}
	}
	provider := ""
	if auth != nil {
		provider = auth.Provider
	}
	return resolveNamedCompatibility(entries, providerKey, compatName, provider)
}

func resolveNamedCompatibility[T OpenAICompatConfigEntry](entries []T, providerKey, compatName, provider string) *T {
	names := [...]string{strings.TrimSpace(compatName), strings.TrimSpace(providerKey), strings.TrimSpace(provider)}
	for i := range entries {
		name, _, disabled := entries[i].CompatibilityIdentity()
		if disabled {
			continue
		}
		for _, candidate := range names {
			if candidate != "" && strings.EqualFold(candidate, name) {
				return &entries[i]
			}
		}
	}
	return nil
}

// ResolveCatalogOpenAICompatConfig rejects stale endpoints before publishing
// models, including when multiple compatibility groups share a display name.
func ResolveCatalogOpenAICompatConfig[T OpenAICompatConfigEntry](entries []T, auth *Auth, compatName string) *T {
	if entry := configEntryForAuthIndex(auth, entries); entry != nil {
		name, base, disabled := (*entry).CompatibilityIdentity()
		if !disabled && MatchesCatalogCompatibility(name, base, compatName, auth) {
			return entry
		}
	}
	hasBase := auth != nil && strings.TrimSpace(auth.Attributes["base_url"]) != ""
	for i := range entries {
		name, base, disabled := entries[i].CompatibilityIdentity()
		if disabled {
			continue
		}
		if hasBase {
			if MatchesCatalogCompatibility(name, base, compatName, auth) {
				return &entries[i]
			}
		} else if strings.EqualFold(strings.TrimSpace(name), strings.TrimSpace(compatName)) {
			return &entries[i]
		}
	}
	return nil
}

// MatchesCatalogCompatibility applies the same name and endpoint checks to cached catalog entries.
func MatchesCatalogCompatibility(entryName, entryBaseURL, expectedName string, auth *Auth) bool {
	entryName = strings.TrimSpace(entryName)
	expectedName = strings.TrimSpace(expectedName)
	var attrBase string
	if auth != nil && auth.Attributes != nil {
		attrBase = strings.TrimSpace(auth.Attributes["base_url"])
	}
	nameMatches := false
	if entryName != "" && expectedName != "" {
		nameMatches = strings.EqualFold(entryName, expectedName)
	} else if entryName == "" && (expectedName == "" || strings.EqualFold(expectedName, "openai-compatibility")) {
		nameMatches = attrBase != ""
	}
	if !nameMatches {
		return false
	}
	if attrBase != "" {
		return configBaseURLsEqual(entryBaseURL, attrBase)
	}
	return true
}

// ModelAliasSources adapts typed key lists without duplicating the provider
// selection and compatibility fallback rules in each host.
type ModelAliasSources struct {
	Gemini, Interactions, Claude, Codex, XAI, Vertex, Meta func(*Auth) []ModelAliasEntry
	Compatibility                                          func(*Auth, string, string) []ModelAliasEntry
}

// KeyModelSource adapts a provider-specific list and its native model type.
func KeyModelSource[T APIKeyConfigEntry, M ModelAliasEntry](entries []T, models func(*T) []M) func(*Auth) []ModelAliasEntry {
	return func(a *Auth) []ModelAliasEntry {
		if key := ResolveAPIKeyConfig(entries, a); key != nil {
			return ModelAliasEntries(models(key))
		}
		return nil
	}
}

// ForAuth selects just the credential's provider. Unknown providers may use
// a named compatibility group, never another provider's credentials.
func (sources ModelAliasSources) ForAuth(auth *Auth) []ModelAliasEntry {
	if auth == nil {
		return nil
	}
	var lookup func(*Auth) []ModelAliasEntry
	provider := strings.ToLower(strings.TrimSpace(auth.Provider))
	switch provider {
	case "gemini":
		lookup = sources.Gemini
	case "gemini-interactions":
		lookup = sources.Interactions
	case "claude":
		lookup = sources.Claude
	case "codex":
		lookup = sources.Codex
	case "xai":
		lookup = sources.XAI
	case "vertex":
		lookup = sources.Vertex
	case "meta":
		lookup = sources.Meta
	default:
		name := strings.TrimSpace(auth.Attributes["compat_name"])
		if sources.Compatibility != nil && (name != "" || provider == "openai-compatibility") {
			return sources.Compatibility(auth, strings.TrimSpace(auth.Attributes["provider_key"]), name)
		}
	}
	if lookup == nil {
		return nil
	}
	return lookup(auth)
}
