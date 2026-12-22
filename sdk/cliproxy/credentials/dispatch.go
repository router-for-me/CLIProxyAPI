package credentials

import (
	"maps"
	"slices"
	"strings"

	"github.com/MoeForge/moego/json"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func ConnectionPoolOverride(pool *config.ProxyConnectionPoolConfig) *auth.ProxyConnectionPoolOverride {
	if pool == nil {
		return nil
	}
	out := &auth.ProxyConnectionPoolOverride{IdleConnTimeout: pool.IdleConnTimeout}
	if pool.Enabled != nil {
		enabled := *pool.Enabled
		out.Enabled = &enabled
	}
	if pool.MaxIdleConnsPerHost != nil {
		maxIdle := *pool.MaxIdleConnsPerHost
		out.MaxIdleConnsPerHost = &maxIdle
	}
	// A block without fields is still the opt-in: it asks for the pool defaults. It
	// must therefore stay non-nil, or an operator writing `connection-pool: {}` (or
	// inheriting an empty group block) would silently get no pooling at all.
	return out
}

// MergeExecutionOptions projects only the configured execution fields. An explicit
// key-level pool inherits individual unset fields from the provider-level pool.
func MergeExecutionOptions(base, fields map[string]any) map[string]any {
	options := maps.Clone(base)
	if options == nil {
		options = make(map[string]any)
	}
	for key, value := range fields {
		switch key {
		case "account-id", "stream-function-call-arguments", "models", "weight", "connection-pool", "request-scoped-errors", "support-prompt-cache-key",
			"insecure", "allow-vertex-signatures", "rebuild-mid-system-message", "native-tool-search", "cloak", "fingerprint-profile", "experimental-cch-signing",
			"websockets", "http-to-websockets", "alpha-search", "disable-codex-cloaking", "disable-image-generation", "openapi", "openapi-location", "interactions":
		default:
			continue
		}
		if value == nil && key != "models" {
			continue
		}
		if key == "connection-pool" {
			inherited, ok := options[key].(map[string]any)
			override, isMap := value.(map[string]any)
			if ok && isMap && inherited != nil {
				merged := maps.Clone(inherited)
				maps.Copy(merged, override)
				value = merged
			}
		}
		options[key] = value
	}
	return options
}

type VertexExecutionRule struct {
	Name    string `json:"name"`
	Alias   string `json:"alias"`
	OpenAPI *bool  `json:"openapi"`
}

func writeVertexRules(attrs map[string]string, rules []VertexExecutionRule) error {
	if len(rules) == 0 {
		delete(attrs, "vertex_model_openapi")
		return nil
	}
	data, err := json.Marshal(rules)
	if err == nil {
		attrs["vertex_model_openapi"] = string(data)
	}
	return err
}

// AppendVertexOAuthRules publishes only execution settings, with credential rules first.
func AppendVertexOAuthRules(attrs map[string]string, aliases []VertexExecutionRule) error {
	// A local alias without an endpoint override still shadows a global alias
	// of the same name. The managed executor no longer has the alias table.
	local := auth.OAuthModelAliasesFromAttributes(attrs)
	var global []VertexExecutionRule
	for _, rule := range aliases {
		if rule.OpenAPI == nil {
			continue
		}
		if rule.Alias != "" && slices.ContainsFunc(local, func(a config.OAuthModelAlias) bool {
			return strings.EqualFold(strings.TrimSpace(a.Alias), strings.TrimSpace(rule.Alias))
		}) {
			continue
		}
		global = append(global, rule)
	}
	if len(global) == 0 {
		return nil
	}
	var rules []VertexExecutionRule
	if raw := strings.TrimSpace(attrs["vertex_model_openapi"]); raw != "" {
		if err := json.Unmarshal([]byte(raw), &rules); err != nil {
			return err
		}
	}
	return writeVertexRules(attrs, append(rules, global...))
}

// Restrict legacy schemaless fields to the execution configuration understood
// by CPA. Nested credential objects must never become downstream options.
func executionOptionFields(provider string, safe map[string]any, pool **auth.ProxyConnectionPoolOverride) error {
	data, err := json.Marshal(safe)
	if err != nil {
		return err
	}
	var fields struct {
		Models json.RawMessage                   `json:"models"`
		Cloak  *config.CloakConfig               `json:"cloak"`
		Rules  []config.RequestScopedErrorRule   `json:"request-scoped-errors"`
		Pool   *config.ProxyConnectionPoolConfig `json:"connection-pool"`
	}
	if err = json.Unmarshal(data, &fields); err != nil {
		return err
	}
	if len(fields.Models) > 0 {
		var models any
		switch strings.ToLower(strings.TrimSpace(provider)) {
		case "codex", "xai", "meta":
			models = new([]internalconfig.CodexModel)
		case "claude":
			models = new([]internalconfig.ClaudeModel)
		case "gemini", "gemini-interactions", "interactions":
			models = new([]internalconfig.GeminiModel)
		case "vertex":
			models = new([]config.VertexCompatModel)
		default:
			models = new([]config.OpenAICompatibilityModel)
		}
		if err = json.Unmarshal(fields.Models, models); err != nil {
			return err
		}
		safe["models"] = models
	}
	if fields.Cloak != nil {
		fields.Cloak.SystemPromptPrefixFile = ""
		safe["cloak"] = fields.Cloak
	}
	if fields.Rules != nil {
		safe["request-scoped-errors"] = fields.Rules
	}
	if _, set := safe["connection-pool"]; set {
		*pool = ConnectionPoolOverride(fields.Pool)
		safe["connection-pool"] = fields.Pool
	}
	// Consumers of credential_options also support in-process, pre-serialization reads.
	normalized, err := json.Marshal(safe)
	if err != nil {
		return err
	}
	clear(safe)
	return json.Unmarshal(normalized, &safe)
}

// DispatchOptions validates stored execution fields, including an explicit empty or null pool.
func DispatchOptions(provider string, raw any, attrs map[string]string, meta map[string]any, pool **auth.ProxyConnectionPoolOverride) error {
	if raw == nil {
		return nil
	}
	stored, ok := raw.(map[string]any)
	if !ok {
		data, err := json.Marshal(raw)
		if err != nil {
			return err
		}
		if err = json.Unmarshal(data, &stored); err != nil {
			return err
		}
	}
	// Legacy databases may contain fields that were not projected by the synthesizer.
	safe := MergeExecutionOptions(nil, stored)
	if v, exists := stored["connection-pool"]; exists {
		safe["connection-pool"] = v
	}
	if err := executionOptionFields(provider, safe, pool); err != nil {
		return err
	}
	if err := ApplyStoredOptions(provider, safe, attrs, meta); err != nil {
		return err
	}
	delete(safe, "account-id")
	meta["credential_options"] = safe
	return nil
}

// StripOAuthModelAliases removes routing tables after the host has selected
// the upstream model. Keep non-alias entries in mixed plugin model lists.
func StripOAuthModelAliases(meta map[string]any, attrs map[string]string) {
	delete(attrs, "model_aliases")
	delete(attrs, "plugin_model_aliases")
	delete(meta, "model_aliases")
	delete(meta, "model-aliases")
	if models, ok := meta["models"].([]any); ok {
		var keep []any
		for i, raw := range models {
			entry, _ := raw.(map[string]any)
			name, _ := entry["name"].(string)
			alias, _ := entry["alias"].(string)
			if strings.TrimSpace(name) != "" && strings.TrimSpace(alias) != "" {
				if keep == nil {
					keep = make([]any, i, len(models))
					copy(keep, models[:i])
				}
			} else if keep != nil {
				keep = append(keep, raw)
			}
		}
		if keep != nil {
			if len(keep) == 0 {
				delete(meta, "models")
			} else {
				meta["models"] = keep
			}
		}
	}
}

// StripCredentialConfig removes centrally managed keys and login settings
// from a normalized config snapshot before dispatch. The snapshot may contain
// both flat and scoped copies of the same provider.
func StripCredentialConfig(root map[string]any) {
	for _, family := range config.CredentialKeyFamilies() {
		delete(root, family.Legacy)
	}
	delete(root, "api-keys")
	oauth, _ := root["oauth"].(map[string]any)
	providers, _ := oauth["providers"].(map[string]any)
	for _, section := range []map[string]any{root, providers} {
		if settings, ok := section["google-ultra"].(map[string]any); ok {
			if version, exists := settings["client-version"]; exists {
				section["google-ultra"] = map[string]any{"client-version": version}
			} else {
				delete(section, "google-ultra")
			}
		}
	}
}

// StripRenewalSecrets removes acquisition credentials from a dispatch projection,
// including legacy OAuth bundles. Nested input maps belong to the source snapshot.
func StripRenewalSecrets(meta map[string]any, attrs map[string]string) {
	for key, value := range meta {
		if privateGrantField(key) {
			delete(meta, key)
			continue
		}
		if raw, ok := value.(string); ok && (strings.EqualFold(key, "token") || strings.EqualFold(key, "siwc")) && strings.HasPrefix(strings.TrimSpace(raw), "{") {
			var bundle map[string]any
			if json.Unmarshal([]byte(raw), &bundle) != nil {
				delete(meta, key)
				continue
			}
			value = bundle
		}
		meta[key] = executionValue(value)
	}
	for key := range attrs {
		if privateGrantField(key) {
			delete(attrs, key)
		}
	}
}

var grantKeyNormalizer = strings.NewReplacer("_", "", "-", "")

func privateGrantField(key string) bool {
	switch strings.ToLower(grantKeyNormalizer.Replace(key)) {
	case "refreshtoken", "clientsecret", "dcatoken", "serviceaccount", "dpop", "codexrefreshoutcome", "codexrefreshoutcomes":
		return true
	}
	return false
}
func executionValue(value any) any {
	switch v := value.(type) {
	case json.RawMessage:
		var decoded any
		if json.Unmarshal(v, &decoded) != nil {
			return nil
		}
		return executionValue(decoded)
	case map[string]any:
		out := maps.Clone(v)
		StripRenewalSecrets(out, nil)
		return out
	case map[string]string:
		out := maps.Clone(v)
		StripRenewalSecrets(nil, out)
		return out
	case []any:
		out := make([]any, len(v))
		for i, x := range v {
			out[i] = executionValue(x)
		}
		return out
	case []map[string]any:
		out := make([]map[string]any, len(v))
		for i, x := range v {
			out[i] = maps.Clone(x)
			StripRenewalSecrets(out[i], nil)
		}
		return out
	default:
		return value
	}
}
