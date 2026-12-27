package auth

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/json"
	kimiauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/kimi"
	opencodeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/opencode"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/watcher/diff"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// ErrInvalidOAuthExclusions identifies a partially usable exclusion list.
// Imports of legacy records may keep the valid entries. New writes must reject it.
var ErrInvalidOAuthExclusions = errors.New("invalid excluded_models")

// DecodeOAuthFileMetadata decodes an OAuth file for both hosts. A nil map
// signals a malformed document. Strict writes also validate the original weight
// token before a float64 conversion could hide a fraction or an exponent.
func DecodeOAuthFileMetadata(data []byte, strict bool) (map[string]any, []string, error) {
	var metadata map[string]any
	if err := json.Unmarshal(data, &metadata); err != nil {
		return nil, nil, fmt.Errorf("invalid JSON payload: %w", err)
	}
	if metadata == nil {
		return nil, nil, errors.New("auth file payload must be a JSON object")
	}
	if _, present := metadata[coreauth.AttributeWeight]; strict && present {
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(data, &raw); err != nil {
			return nil, nil, err
		}
		weight, err := parseCredentialWeight(raw[coreauth.AttributeWeight])
		if err != nil {
			return metadata, nil, err
		}
		metadata[coreauth.AttributeWeight] = weight
	}
	excluded, err := prepareOAuthFileMetadata(metadata, strict)
	return metadata, excluded, err
}

// prepareOAuthFileMetadata normalizes and validates an OAuth file before provider
// or plugin handling. Existing files can be read with strict=false to keep valid
// aliases in a mixed list. A malformed weight is never safe for scheduling.
func prepareOAuthFileMetadata(metadata map[string]any, strict bool) ([]string, error) {
	coreauth.NormalizeCredentialMetadata(metadata)
	if err := coreauth.ValidateAuthWeight(&coreauth.Auth{Metadata: metadata}); err != nil {
		return nil, err
	}
	if strict {
		if _, errAliases := DecodeOAuthModelAliases(metadata["model_aliases"]); errAliases != nil {
			return nil, errAliases
		}
		if strings.EqualFold(grantString(metadata, "type"), opencodeauth.ProviderID) {
			if rawServer, exists := metadata["server"]; exists {
				if errServer := validateOpenCodeServerValue(rawServer); errServer != nil {
					return nil, errServer
				}
			}
		}
	}
	excluded, err := ExtractExcludedModelsFromMetadata(metadata)
	if err != nil {
		return excluded, fmt.Errorf("%w: %w", ErrInvalidOAuthExclusions, err)
	}
	return excluded, nil
}

// OAuthFileProvider returns the canonical parser key and whether a file
// requires a plugin before it can be used as a credential.
func OAuthFileProvider(metadata map[string]any) (provider string, pluginRequired bool) {
	provider = strings.ToLower(grantString(metadata, "type"))
	if provider == "gemini" {
		provider = "gemini-cli"
	}
	return provider, provider == "gemini-cli"
}

// OAuthFileIdentity resolves the native provider and display label after the
// plugin parser has had a chance to claim the original file type.
func OAuthFileIdentity(provider string, metadata map[string]any) (string, string) {
	switch provider {
	case "kimi", "kimi-ai", "kimi.ai", "kimi.com":
		if KimiCredentialDomain(provider, nil, metadata) == KimiAIDomain {
			provider = "kimi-ai"
		} else {
			provider = "kimi"
		}
	}
	label := provider
	if provider == "copilot" {
		if username, _ := metadata["username"].(string); username != "" {
			label = username
		}
	}
	if email, _ := metadata["email"].(string); email != "" {
		label = email
	}
	return provider, label
}

func credentialPrefix(metadata map[string]any, plugin bool) string {
	prefix := strings.Trim(grantString(metadata, "prefix"), "/")
	if !plugin && strings.Contains(prefix, "/") {
		return ""
	}
	return prefix
}

// A nil set means file load. A patch also clears invalidated attributes.
func syncCredentialBoolAttributes(a *coreauth.Auth, metadata map[string]any, changed map[string]struct{}) {
	for _, key := range []string{"websockets", "using_api", coreauth.AttributeHTTPToWebsockets} {
		if _, ok := changed[key]; changed != nil && !ok {
			continue
		}
		if enabled, valid := coreauth.ParseCredentialBool(metadata[key]); valid {
			a.Attributes[key] = strconv.FormatBool(enabled)
		} else if changed != nil {
			delete(a.Attributes, key)
		}
	}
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
	provider := strings.TrimSpace(a.Provider)
	if provider == "" {
		provider = grantString(metadata, "type")
	}
	if strings.EqualFold(provider, opencodeauth.ProviderID) {
		if rawServer, exists := metadata["server"]; exists {
			if errServer := validateOpenCodeServerValue(rawServer); errServer != nil {
				return errServer
			}
		}
	}
	if a.Attributes == nil {
		a.Attributes = make(map[string]string)
	}
	if plugin {
		a.Attributes[coreauth.AttributePluginOwned] = "true"
	}
	if a.ProxyURL == "" {
		a.ProxyURL, _ = metadata["proxy_url"].(string)
		if plugin {
			a.ProxyURL = strings.TrimSpace(a.ProxyURL)
		}
	}
	if a.Prefix == "" {
		a.Prefix = credentialPrefix(metadata, plugin)
	}
	if disabled, _ := coreauth.ParseCredentialBool(metadata["disabled"]); disabled {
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
	syncCredentialBoolAttributes(a, metadata, nil)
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
	syncProviderRouting(a, metadata, nil)
	return nil
}

// Rebuild dependent fields together. A domain edit can invalidate a derived
// endpoint, and a token edit can invalidate a derived plan.
func syncProviderRouting(a *coreauth.Auth, metadata map[string]any, changed map[string]struct{}) {
	touched := func(key string) bool { _, ok := changed[key]; return changed == nil || ok }
	switch strings.ToLower(strings.TrimSpace(a.Provider)) {
	case "kimi", "kimi-ai", "kimi.ai", "kimi.com":
		if !touched("base_url") && !touched("domain") {
			return
		}
		if changed != nil {
			delete(a.Attributes, "base_url")
			delete(a.Attributes, "domain")
		}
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
	case "codex":
		if touched("plan_type") || touched("id_token") {
			if changed != nil {
				delete(a.Attributes, "plan_type")
			}
			ApplyCodexPlan(metadata, a.Attributes)
		}
	case opencodeauth.ProviderID:
		if !touched("server") && !touched("org_id") && !touched("org_name") && !touched("user_id") {
			return
		}
		if changed != nil {
			delete(a.Attributes, "server")
			delete(a.Attributes, "org_id")
			delete(a.Attributes, "org_name")
			delete(a.Attributes, "user_id")
		}
		server := ""
		if rawServer, exists := metadata["server"]; !exists || rawServer == nil {
			server = opencodeauth.DefaultConsoleServer
		} else if value, okString := rawServer.(string); okString {
			if strings.TrimSpace(value) == "" {
				server = opencodeauth.DefaultConsoleServer
			} else if normalized, errServer := opencodeauth.NormalizeServer(value); errServer == nil {
				server = normalized
			}
		}
		if server != "" {
			a.Attributes["server"] = server
		}
		if orgID := grantString(metadata, "org_id"); orgID != "" {
			a.Attributes["org_id"] = orgID
		}
		if orgName := grantString(metadata, "org_name"); orgName != "" {
			a.Attributes["org_name"] = orgName
		}
		if userID := grantString(metadata, "user_id"); userID != "" {
			a.Attributes["user_id"] = userID
		}
	}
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
	// Older hosts could persist a plan or token edit with stale routing attributes.
	if a.Provider == "codex" {
		_, hasPlan := a.Metadata["plan_type"]
		_, hasToken := a.Metadata["id_token"]
		if hasPlan || hasToken {
			if a.Attributes == nil {
				a.Attributes = make(map[string]string)
			}
			delete(a.Attributes, "plan_type")
			ApplyCodexPlan(a.Metadata, a.Attributes)
		}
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
	if a == nil {
		return
	}
	_, aliasesChanged := touchedRoots["model_aliases"]
	_, modelsChanged := touchedRoots["models"]
	_, openAPIModelsChanged := touchedRoots["openapi_models"]
	if aliasesChanged || modelsChanged {
		aliases := ExtractOAuthModelAliasesFromMetadata(a.Metadata)
		if len(aliases) == 0 {
			aliases = coreauth.PluginOAuthModelAliasesFromAttributes(a.Attributes)
		}
		coreauth.SetOAuthModelAliasesAttribute(a, aliases)
		if a.Provider == "vertex" {
			delete(a.Attributes, "vertex_model_openapi")
			applyVertexModelOpenAPIAttribute(a, a.Metadata)
		}
	}
	if modelsChanged || openAPIModelsChanged {
		delete(a.Attributes, "openapi_models")
		applyOpenAPIModelsAttribute(a, a.Metadata)
	}
	if a.Provider == "vertex" {
		syncVertexSettings(a, a.Metadata, touchedRoots)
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
	syncVertexSettings(auth, metadata, nil)
	applyVertexModelOpenAPIAttribute(auth, metadata)
}

func syncVertexSettings(a *coreauth.Auth, metadata map[string]any, changed map[string]struct{}) {
	if a.Attributes == nil {
		a.Attributes = make(map[string]string)
	}
	if _, ok := changed["openapi"]; changed == nil || ok {
		if enabled, valid := coreauth.ParseCredentialBool(metadata["openapi"]); valid {
			a.Attributes["openapi"] = strconv.FormatBool(enabled)
		} else if changed != nil {
			delete(a.Attributes, "openapi")
		}
	}
	if _, ok := changed["openapi_location"]; changed == nil || ok {
		location := grantString(metadata, "openapi_location")
		if location == "" {
			location = grantString(metadata, "openapi-location")
		}
		if location != "" {
			a.Attributes["openapi_location"] = location
		} else if changed != nil {
			delete(a.Attributes, "openapi_location")
		}
	}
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

func validateOpenCodeServerValue(raw any) error {
	if raw == nil {
		return nil
	}
	server, ok := raw.(string)
	if !ok {
		return fmt.Errorf("server must be a string")
	}
	if strings.TrimSpace(server) == "" {
		return nil
	}
	if _, errServer := opencodeauth.NormalizeServer(server); errServer != nil {
		return fmt.Errorf("invalid server: %w", errServer)
	}
	return nil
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

// ApplyAuthExcludedModelsMeta stores the credential's own excluded models on an auth entry.
// It computes a hash of excluded models and sets the auth_kind attribute when authKind is set.
// Existing excluded_models attributes are never cleared, so callers rebuilding them on an
// existing auth must drop stale values first.
// Global oauth-excluded-models are intentionally not merged here: they are resolved at
// model registration time, and a nonempty credential list overrides them.
func ApplyAuthExcludedModelsMeta(auth *coreauth.Auth, perKey []string, authKind string) {
	if auth == nil {
		return
	}
	seen := make(map[string]struct{})
	for _, entry := range perKey {
		if trimmed := strings.TrimSpace(entry); trimmed != "" {
			seen[strings.ToLower(trimmed)] = struct{}{}
		}
	}
	combined := slices.Sorted(maps.Keys(seen))
	hash := diff.ComputeExcludedModelsHash(combined)
	if auth.Attributes == nil {
		auth.Attributes = make(map[string]string)
	}
	if hash != "" {
		auth.Attributes["excluded_models_hash"] = hash
	}
	// Store only the credential's own rules so global config changes apply without rewriting credentials.
	if len(combined) > 0 {
		auth.Attributes["excluded_models"] = strings.Join(combined, ",")
	}
	if authKind != "" {
		auth.Attributes["auth_kind"] = authKind
	}
}

// CredentialFields contains non-secret management values shared by credential lists.
// A nil pointer distinguishes an absent setting from an explicit zero or false.
type CredentialFields struct {
	Priority         *int
	Weight           *int64
	Note             string
	Websockets       *bool
	HTTPToWebsockets *bool
	UsingAPI         *bool
}

// ReadCredentialFields uses the same attribute precedence as the scheduler.
func ReadCredentialFields(a *coreauth.Auth) CredentialFields {
	var fields CredentialFields
	if a == nil {
		return fields
	}
	if priority, ok := authFileIntValue(a.Attributes["priority"]); ok {
		fields.Priority = &priority
	} else if priority, ok := authFileIntValue(a.Metadata["priority"]); ok {
		fields.Priority = &priority
	}
	if weight, ok := a.RoutingWeight(); ok {
		fields.Weight = &weight
	}
	fields.Note = strings.TrimSpace(a.Attributes["note"])
	if fields.Note == "" {
		fields.Note = grantString(a.Metadata, "note")
	}
	if enabled, ok := a.BoolOption("websockets"); ok {
		fields.Websockets = &enabled
	}
	if enabled, ok := a.BoolOption(coreauth.AttributeHTTPToWebsockets, "http-to-websockets"); ok {
		fields.HTTPToWebsockets = &enabled
	}
	if enabled, ok := a.BoolOption("using_api", "using-api"); ok {
		fields.UsingAPI = &enabled
	}
	return fields
}
