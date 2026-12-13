package auth

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/json"
	kimiauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/kimi"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// OAuthFileProvider returns the canonical parser key and whether a file
// requires a plugin before it can be used as a credential.
func OAuthFileProvider(metadata map[string]any) (provider string, pluginRequired bool) {
	provider = strings.ToLower(grantString(metadata, "type"))
	if provider == "gemini" {
		provider = "gemini-cli"
	}
	return provider, provider == "gemini-cli"
}

// ApplyOAuthFileMetadata projects the file settings shared by standalone and
// database-backed hosts. A plugin may provide its own metadata and defaults.
func ApplyOAuthFileMetadata(a *coreauth.Auth, metadata map[string]any, plugin bool) error {
	if a == nil {
		return nil
	}
	coreauth.NormalizeCredentialMetadata(metadata)
	if plugin {
		coreauth.NormalizeCredentialMetadata(a.Metadata)
	}
	if a.Attributes == nil {
		a.Attributes = make(map[string]string)
	}
	if a.ProxyURL == "" {
		a.ProxyURL, _ = metadata["proxy_url"].(string)
		if plugin {
			a.ProxyURL = strings.TrimSpace(a.ProxyURL)
		}
	}
	if a.Prefix == "" {
		raw, _ := metadata["prefix"].(string)
		prefix := strings.Trim(strings.TrimSpace(raw), "/")
		if plugin || !strings.Contains(prefix, "/") {
			a.Prefix = prefix
		}
	}
	if disabled, _ := metadata["disabled"].(bool); disabled {
		a.Disabled = true
		a.Status = coreauth.StatusDisabled
		if plugin {
			if a.Metadata == nil {
				a.Metadata = make(map[string]any)
			}
			a.Metadata["disabled"] = true
		}
	}
	if err := coreauth.ApplyAuthWeightMetadata(a, metadata); err != nil {
		return err
	}
	coreauth.ApplyAuthPriorityMetadata(a, metadata)
	aliases := ExtractOAuthModelAliasesFromMetadata(metadata)
	if plugin {
		if defaults := coreauth.OAuthModelAliasesFromAttributes(a.Attributes); len(defaults) > 0 {
			coreauth.SetPluginOAuthModelAliasesAttribute(a, defaults)
		}
	} else {
		if note, _ := metadata["note"].(string); strings.TrimSpace(note) != "" {
			a.Attributes["note"] = strings.TrimSpace(note)
		}
		applyOpenAPIModelsAttribute(a, metadata)
	}
	if !plugin || len(aliases) != 0 {
		coreauth.SetOAuthModelAliasesAttribute(a, aliases)
	}
	applyVertexOpenAPISettingsAttribute(a, metadata)
	coreauth.ApplyCustomHeadersFromMetadata(a)
	for _, key := range []string{"fingerprint_profile", "fingerprint-profile"} {
		if profile := strings.ToLower(grantString(metadata, key)); profile != "" {
			a.Attributes["fingerprint_profile"] = profile
			break
		}
	}
	if plugin {
		return nil
	}
	provider := a.Provider
	// For Kimi auth files, preserve domain and base_url attributes.
	if provider == "kimi" || provider == "kimi-ai" || provider == "kimi.ai" || provider == "kimi.com" {
		if bu, ok := metadata["base_url"].(string); ok && strings.TrimSpace(bu) != "" {
			a.Attributes["base_url"] = strings.TrimSpace(bu)
		}
		if dom, ok := metadata["domain"].(string); ok && strings.TrimSpace(dom) != "" {
			a.Attributes["domain"] = strings.TrimSpace(dom)
		}
		resolvedDomain := kimiauth.ResolveKimiDomainFromAuth(a)
		if a.Attributes["domain"] == "" {
			a.Attributes["domain"] = resolvedDomain
		} else {
			a.Attributes["domain"] = kimiauth.NormalizeKimiDomain(a.Attributes["domain"])
		}
		if a.Attributes["base_url"] == "" {
			a.Attributes["base_url"] = kimiauth.ResolveKimiAPIBaseURL(resolvedDomain)
		}
	}
	// For codex auth files, extract plan_type from metadata or JWT id_token.
	if provider == "codex" {
		ApplyCodexPlan(metadata, a.Attributes)
	}
	return nil
}

// RestoreOAuthRoutingMetadata fills missing file-derived routing attributes on
// older records. Persisted operator overrides and plugin defaults take priority.
func RestoreOAuthRoutingMetadata(a *coreauth.Auth) {
	if a == nil || len(a.Metadata) == 0 || a.AuthKind() == coreauth.AuthKindAPIKey {
		return
	}
	_, legacyProxy := a.Metadata["proxy-url"]
	coreauth.NormalizeCredentialMetadata(a.Metadata)
	if legacyProxy && a.ProxyURL == "" {
		a.ProxyURL, _ = a.Metadata["proxy_url"].(string)
	}
	if a.Attributes["model_aliases"] == "" {
		if aliases := ExtractOAuthModelAliasesFromMetadata(a.Metadata); len(aliases) != 0 {
			coreauth.SetOAuthModelAliasesAttribute(a, aliases)
		}
	}
	if a.Attributes["openapi_models"] == "" {
		applyOpenAPIModelsAttribute(a, a.Metadata)
	}
	if a.Provider == "vertex" {
		view := &coreauth.Auth{Provider: a.Provider}
		applyVertexOpenAPISettingsAttribute(view, a.Metadata)
		for key, value := range view.Attributes {
			if _, exists := a.Attributes[key]; !exists {
				if a.Attributes == nil {
					a.Attributes = make(map[string]string)
				}
				a.Attributes[key] = value
			}
		}
	}
}

// ErrInvalidOAuthModelAliases identifies a malformed explicit alias list.
var ErrInvalidOAuthModelAliases = errors.New("invalid model_aliases")

// DecodeOAuthModelAliases decodes an explicit model_aliases value. Writers must
// reject errors. Readers of existing credentials can still use the valid entries.
func DecodeOAuthModelAliases(raw any) ([]config.OAuthModelAlias, error) {
	if raw == nil {
		return nil, nil
	}
	data, errMarshal := json.Marshal(raw)
	var items []json.RawMessage
	if errMarshal != nil || json.Unmarshal(data, &items) != nil {
		return nil, fmt.Errorf("%w: expected an array of objects or null", ErrInvalidOAuthModelAliases)
	}
	aliases := make([]config.OAuthModelAlias, 0, len(items))
	var firstErr error
	for index, item := range items {
		var alias *config.OAuthModelAlias
		errDecode := json.Unmarshal(item, &alias)
		if errDecode == nil && alias != nil {
			aliases = append(aliases, *alias)
			continue
		}
		if firstErr != nil {
			continue
		}
		if field, ok := errDecode.(*json.UnmarshalTypeError); ok && field.Field != "" {
			firstErr = fmt.Errorf("%w[%d].%s: expected %s", ErrInvalidOAuthModelAliases, index, field.Field, field.Type)
		} else {
			firstErr = fmt.Errorf("%w[%d]: expected a model alias object", ErrInvalidOAuthModelAliases, index)
		}
	}
	return aliases, firstErr
}

// SyncOAuthModelAttributes rebuilds the routing attributes affected by a
// metadata patch. Unlike restoration, a patch can replace or clear overrides.
func SyncOAuthModelAttributes(a *coreauth.Auth, touchedRoots map[string]struct{}) {
	_, aliasesChanged := touchedRoots["model_aliases"]
	_, modelsChanged := touchedRoots["models"]
	if a == nil || (!aliasesChanged && !modelsChanged) {
		return
	}
	aliases := ExtractOAuthModelAliasesFromMetadata(a.Metadata)
	if len(aliases) == 0 {
		aliases = coreauth.PluginOAuthModelAliasesFromAttributes(a.Attributes)
	}
	coreauth.SetOAuthModelAliasesAttribute(a, aliases)
	if modelsChanged {
		delete(a.Attributes, "openapi_models")
		applyOpenAPIModelsAttribute(a, a.Metadata)
	}
	if a.Provider == "vertex" {
		delete(a.Attributes, "vertex_model_openapi")
		applyVertexModelOpenAPIAttribute(a, a.Metadata)
	}
}

// ExtractOAuthModelAliasesFromMetadata reads per-account model aliases from OAuth JSON metadata.
// "model_aliases" is canonical; "model-aliases" remains a legacy alias.
// Entries under "models" that specify both "name" and "alias" are also accepted.
func ExtractOAuthModelAliasesFromMetadata(metadata map[string]any) []config.OAuthModelAlias {
	if metadata == nil {
		return nil
	}
	var combined []config.OAuthModelAlias
	for _, key := range []string{"model_aliases", "model-aliases", "models"} {
		// Legacy credentials and mixed "models" lists can contain non-alias entries.
		aliases, _ := DecodeOAuthModelAliases(metadata[key])
		combined = append(combined, aliases...)
	}
	if len(combined) == 0 {
		return nil
	}
	cfg := config.Config{
		OAuthModelAlias: map[string][]config.OAuthModelAlias{
			"auth": combined,
		},
	}
	cfg.SanitizeOAuthModelAlias()
	return cfg.OAuthModelAlias["auth"]
}

func applyVertexOpenAPISettingsAttribute(auth *coreauth.Auth, metadata map[string]any) {
	if auth == nil || auth.Provider != "vertex" {
		return
	}
	if auth.Attributes == nil {
		auth.Attributes = make(map[string]string)
	}
	switch value := metadata["openapi"].(type) {
	case bool:
		auth.Attributes["openapi"] = strconv.FormatBool(value)
	case string:
		if parsed, errParse := strconv.ParseBool(strings.TrimSpace(strings.ToLower(value))); errParse == nil {
			auth.Attributes["openapi"] = strconv.FormatBool(parsed)
		}
	}
	for _, key := range []string{"openapi_location", "openapi-location"} {
		if location, ok := metadata[key].(string); ok && strings.TrimSpace(location) != "" {
			auth.Attributes["openapi_location"] = strings.TrimSpace(location)
			break
		}
	}
	applyVertexModelOpenAPIAttribute(auth, metadata)
}

func applyVertexModelOpenAPIAttribute(auth *coreauth.Auth, metadata map[string]any) {
	var rules []config.OAuthModelAlias
	seenAlias := make(map[string]struct{})
	seenNameOnly := make(map[string]struct{})
	for _, key := range []string{"model_aliases", "model-aliases", "models"} {
		items, _ := DecodeOAuthModelAliases(metadata[key])
		for _, rule := range items {
			rule.Name = strings.TrimSpace(rule.Name)
			rule.Alias = strings.TrimSpace(rule.Alias)
			if rule.Name == "" {
				continue
			}
			if rule.Alias != "" && !strings.EqualFold(rule.Name, rule.Alias) {
				aliasKey := strings.ToLower(rule.Alias)
				if _, exists := seenAlias[aliasKey]; exists {
					continue
				}
				seenAlias[aliasKey] = struct{}{}
			} else if rule.OpenAPI != nil {
				nameKey := strings.ToLower(rule.Name)
				if _, exists := seenNameOnly[nameKey]; exists {
					continue
				}
				seenNameOnly[nameKey] = struct{}{}
			} else {
				continue
			}
			if rule.OpenAPI != nil {
				rules = append(rules, config.OAuthModelAlias{Name: rule.Name, Alias: rule.Alias, OpenAPI: rule.OpenAPI})
			}
		}
	}
	if len(rules) > 0 {
		if data, errMarshal := json.Marshal(rules); errMarshal == nil {
			if auth.Attributes == nil {
				auth.Attributes = make(map[string]string)
			}
			auth.Attributes["vertex_model_openapi"] = string(data)
		}
	}
}

func applyOpenAPIModelsAttribute(auth *coreauth.Auth, metadata map[string]any) {
	if auth == nil || metadata == nil {
		return
	}
	var names []string
	seen := make(map[string]struct{})
	add := func(raw string) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return
		}
		key := strings.ToLower(trimmed)
		if _, exists := seen[key]; exists {
			return
		}
		seen[key] = struct{}{}
		names = append(names, trimmed)
	}
	for _, key := range []string{"openapi_models", "openapi-models", "models"} {
		raw, ok := metadata[key]
		if !ok || raw == nil {
			continue
		}
		switch v := raw.(type) {
		case string:
			for _, part := range strings.Split(v, ",") {
				add(part)
			}
		case []string:
			for _, item := range v {
				add(item)
			}
		case []any:
			for _, item := range v {
				switch elem := item.(type) {
				case string:
					add(elem)
				case map[string]any:
					if name, okName := elem["name"].(string); okName {
						add(name)
					}
				}
			}
		}
	}
	if len(names) == 0 {
		return
	}
	if auth.Attributes == nil {
		auth.Attributes = make(map[string]string)
	}
	auth.Attributes["openapi_models"] = strings.Join(names, ",")
}

// ExtractExcludedModelsFromMetadata reads per-account excluded models from the OAuth JSON metadata.
// "excluded_models" is canonical; "excluded-models" remains a legacy alias. The value must be a
// string array; a single string is also accepted for older hand-written files and is split on
// commas, because model IDs never contain commas. Any other type, or a non-string array element,
// is an error. For non-string elements the valid string entries are still returned with the
// error, so lenient readers can keep the usable rules while strict writers reject the value.
func ExtractExcludedModelsFromMetadata(metadata map[string]any) ([]string, error) {
	if metadata == nil {
		return nil, nil
	}
	key := "excluded_models"
	raw, ok := metadata[key]
	if !ok {
		key = "excluded-models"
		raw, ok = metadata[key]
	}
	if !ok || raw == nil {
		return nil, nil
	}
	var stringSlice []string
	var errInvalid error
	switch v := raw.(type) {
	case string:
		stringSlice = strings.Split(v, ",")
	case []string:
		stringSlice = v
	case []interface{}:
		stringSlice = make([]string, 0, len(v))
		for index, item := range v {
			s, okString := item.(string)
			if !okString {
				if errInvalid == nil {
					errInvalid = fmt.Errorf("metadata %s[%d] must be a string, got %T", key, index, item)
				}
				continue
			}
			stringSlice = append(stringSlice, s)
		}
	default:
		return nil, fmt.Errorf("metadata %s must be a string array, got %T", key, raw)
	}
	result := make([]string, 0, len(stringSlice))
	for _, s := range stringSlice {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			result = append(result, trimmed)
		}
	}
	return result, errInvalid
}
