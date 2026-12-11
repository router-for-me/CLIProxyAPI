package credentials

import (
	"maps"
	"strings"

	"github.com/MoeForge/moego/json"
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
		case "models", "weight", "connection-pool", "request-scoped-errors", "support-prompt-cache-key",
			"allow-vertex-signatures", "rebuild-mid-system-message", "native-tool-search", "cloak", "fingerprint-profile", "experimental-cch-signing",
			"websockets", "alpha-search", "disable-codex-cloaking", "disable-image-generation", "openapi", "openapi-location", "interactions":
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

func configuredVertexRules(all []VertexExecutionRule) []VertexExecutionRule {
	var rules []VertexExecutionRule
	for _, r := range all {
		if r.OpenAPI != nil {
			rules = append(rules, r)
		}
	}
	return rules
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
	global := configuredVertexRules(aliases)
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
		data, err := json.Marshal(v)
		if err != nil {
			return err
		}
		var override *config.ProxyConnectionPoolConfig
		if err = json.Unmarshal(data, &override); err != nil {
			return err
		}
		*pool = ConnectionPoolOverride(override)
		safe["connection-pool"] = v
	}
	if err := ApplyStoredOptions(provider, safe, attrs, meta); err != nil {
		return err
	}
	meta["credential_options"] = safe
	return nil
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
	case "refreshtoken", "dcatoken", "serviceaccount", "codexrefreshoutcome", "codexrefreshoutcomes":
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
