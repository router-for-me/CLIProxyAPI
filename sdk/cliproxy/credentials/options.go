// Package credentials projects provider key configuration into the options used by CPA executors.
package credentials

import (
	"fmt"
	"maps"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/json"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// ApplyGeminiOptions adds the executor options for a configured Gemini key.
func ApplyGeminiOptions(entry config.GeminiKey, attrs map[string]string) {
	if entry.AllowVertexSignatures {
		attrs["allow_vertex_signatures"] = "true"
	}
}

// ApplyClaudeAttributes adds the attributes used by standalone config synthesis.
func ApplyClaudeAttributes(ck config.ClaudeKey, attrs map[string]string) {
	if ck.RebuildMidSystemMessage {
		attrs["rebuild_mid_system_message"] = "true"
	}
	if ck.NativeToolSearch {
		attrs["native_tool_search"] = "true"
	}
	if profile := strings.ToLower(strings.TrimSpace(ck.FingerprintProfile)); profile != "" {
		attrs["fingerprint_profile"] = profile
	}
}

// ApplyClaudeOptions also carries settings a dispatched executor cannot read from local config.
func ApplyClaudeOptions(ck config.ClaudeKey, attrs map[string]string, metadata map[string]any) {
	ApplyClaudeAttributes(ck, attrs)
	if ck.ExperimentalCCHSigning {
		attrs["experimental_cch_signing"] = "true"
	}
	projectCloak(ck.Cloak, attrs, metadata)
}

// ApplyCodexOptions adds the executor options for a configured Codex key.
func ApplyCodexOptions(provider string, entry config.CodexKey, attrs map[string]string) {
	if entry.Websockets {
		attrs["websockets"] = "true"
	}
	if provider == "codex" && entry.HTTPToWebsockets {
		attrs[auth.AttributeHTTPToWebsockets] = "true"
	}
	if provider == "codex" && entry.AlphaSearch {
		attrs[auth.AttributeCodexAlphaSearch] = "true"
	}
	if provider == "codex" && entry.DisableCodexCloaking != nil {
		attrs[auth.AttributeCodexDisableCloaking] = strconv.FormatBool(*entry.DisableCodexCloaking)
	}
	if provider == "codex" && entry.DisableImageGeneration != nil {
		attrs[auth.AttributeCodexDisableImageGeneration] = entry.DisableImageGeneration.String()
	}
}

// ApplyCompatibilityOptions projects the effective OpenAI-compatible provider settings.
func ApplyCompatibilityOptions(supportPromptCacheKey bool, attrs map[string]string) {
	attrs["support_prompt_cache_key"] = strconv.FormatBool(supportPromptCacheKey)
}

// ApplyInsecureTLS projects the optional upstream TLS certificate verification
// override. Explicit false clears a stale attribute from a previous configuration.
func ApplyInsecureTLS(insecure bool, attrs map[string]string) {
	if insecure {
		attrs[auth.AttributeInsecureTLS] = "true"
		return
	}
	delete(attrs, auth.AttributeInsecureTLS)
}

// ApplyAccountID projects the optional configured logical account identifier
// without affecting credential identity or routing.
func ApplyAccountID(accountID string, attrs map[string]string) {
	if trimmed := strings.TrimSpace(accountID); trimmed != "" {
		attrs[auth.AttributeConfiguredAccountID] = trimmed
	}
}

// ApplyWeight projects the optional weight; an explicit zero disables selection.
func ApplyWeight(weight *int, attrs map[string]string) {
	if weight != nil {
		attrs[auth.AttributeWeight] = strconv.Itoa(max(0, *weight))
	}
}

// ApplyVertexAttributes sets credential-wide routing options. Standalone model
// routing reads the full config, including aliases that inherit these defaults.
func ApplyVertexAttributes(compat config.VertexCompatKey, attrs map[string]string) {
	if compat.OpenAPI != nil {
		attrs["openapi"] = strconv.FormatBool(*compat.OpenAPI)
	}
	if loc := strings.TrimSpace(compat.OpenAPILocation); loc != "" {
		attrs["openapi_location"] = loc
	}
	if compat.StreamFunctionCallArguments {
		attrs["stream_function_call_arguments"] = "true"
	}
	if compat.Interactions != nil && *compat.Interactions {
		attrs["interactions"] = "true"
	}
}

// ApplyVertexOptions also projects model overrides for hosts without the local config.
func ApplyVertexOptions(compat config.VertexCompatKey, attrs map[string]string) {
	ApplyVertexAttributes(compat, attrs)
	if compat.Models != nil {
		var rules []VertexExecutionRule
		for _, m := range compat.Models {
			if m.OpenAPI != nil {
				rules = append(rules, VertexExecutionRule{Name: m.Name, Alias: m.Alias, OpenAPI: m.OpenAPI})
			}
		}
		// VertexExecutionRule consists solely of JSON scalar fields.
		_ = writeVertexRules(attrs, rules)
	}
}

// A host-local prefix file may only be resolved from that host's trusted config.
func projectCloak(cloak *config.CloakConfig, attrs map[string]string, metadata map[string]any) {
	if cloak == nil {
		return
	}
	copied := *cloak
	cloakCfg := internalconfig.NormalizeCloakConfig(&copied)
	if cloakCfg == nil {
		return
	}
	if cloakCfg.Entrypoint != "" {
		attrs["cloak_entrypoint"] = cloakCfg.Entrypoint
	}
	if cloakCfg.SystemPromptPrefix != "" {
		attrs["cloak_system_prompt_prefix"] = cloakCfg.SystemPromptPrefix
	}
	if cloakCfg.CacheTTL != "" {
		attrs["cloak_cache_ttl"] = cloakCfg.CacheTTL
	}
	if cloakCfg.Mode != "" {
		attrs["cloak_mode"] = cloakCfg.Mode
	}
	if cloakCfg.StrictMode {
		attrs["cloak_strict_mode"] = "true"
	}
	if len(cloakCfg.SensitiveWords) > 0 {
		wordsCopy := append([]string(nil), cloakCfg.SensitiveWords...)
		metadata["cloak_sensitive_words"] = wordsCopy
		hasComma := false
		for _, w := range wordsCopy {
			if strings.Contains(w, ",") {
				hasComma = true
				break
			}
		}
		if !hasComma {
			attrs["cloak_sensitive_words"] = strings.Join(wordsCopy, ",")
		}
	}
	if len(cloakCfg.SensitiveWordsReplace) > 0 {
		if encoded, err := json.Marshal(cloakCfg.SensitiveWordsReplace); err == nil {
			attrs["cloak_sensitive_words_replace"] = string(encoded)
		}
		copied := maps.Clone(cloakCfg.SensitiveWordsReplace)
		metadata["cloak_sensitive_words_replace"] = copied
	}
	if len(cloakCfg.SensitivePatternsReplace) > 0 {
		if encoded, err := json.Marshal(cloakCfg.SensitivePatternsReplace); err == nil {
			attrs["cloak_sensitive_patterns_replace"] = string(encoded)
		}
		copied := make([]map[string]string, 0, len(cloakCfg.SensitivePatternsReplace))
		for _, rule := range cloakCfg.SensitivePatternsReplace {
			copied = append(copied, map[string]string{
				"pattern":     rule.Pattern,
				"replacement": rule.Replacement,
			})
		}
		metadata["cloak_sensitive_patterns_replace"] = copied
	}
	if cloakCfg.CacheUserID != nil {
		attrs["cloak_cache_user_id"] = strconv.FormatBool(*cloakCfg.CacheUserID)
	}
}

// ApplyStoredOptions projects options retained in a database or received from
// a previous SDK version. Identity, secrets and access policy stay with the caller.
func ApplyStoredOptions(provider string, options map[string]any, attrs map[string]string, metadata map[string]any) error {
	if len(options) == 0 {
		return nil
	}
	if attrs == nil || metadata == nil {
		return fmt.Errorf("credential option projection requires initialized attribute and metadata maps")
	}
	data, err := json.Marshal(options)
	if err != nil {
		return fmt.Errorf("encode credential options: %w", err)
	}
	var common struct {
		AccountID             string `json:"account-id"`
		Weight                *int   `json:"weight"`
		SupportPromptCacheKey *bool  `json:"support-prompt-cache-key"`
		Insecure              *bool  `json:"insecure"`
	}
	if err = json.Unmarshal(data, &common); err != nil {
		return err
	}
	if errWeight := internalconfig.ValidateCredentialWeight(common.Weight); errWeight != nil {
		return errWeight
	}
	// The previous SDK may have stored enabled-only attributes. Explicit
	// false in the current source must clear those before reprojection.
	for field, value := range options {
		if enabled, ok := value.(bool); ok && !enabled {
			switch field {
			case "websockets", "http-to-websockets", "allow-vertex-signatures", "rebuild-mid-system-message", "native-tool-search",
				"experimental-cch-signing", "stream-function-call-arguments", "interactions":
				delete(attrs, strings.ReplaceAll(field, "-", "_"))
			case "alpha-search":
				delete(attrs, auth.AttributeCodexAlphaSearch)
			}
		}
	}
	if _, hasAccountID := options["account-id"]; hasAccountID {
		if trimmed := strings.TrimSpace(common.AccountID); trimmed == "" {
			delete(attrs, auth.AttributeConfiguredAccountID)
		} else {
			ApplyAccountID(trimmed, attrs)
		}
	}
	if common.SupportPromptCacheKey != nil {
		ApplyCompatibilityOptions(*common.SupportPromptCacheKey, attrs)
	}
	if common.Insecure != nil {
		ApplyInsecureTLS(*common.Insecure, attrs)
	}
	ApplyWeight(common.Weight, attrs)
	if rules, ok := options["request-scoped-errors"]; ok && rules != nil {
		metadata["request_scoped_errors"] = rules
	}
	provider = strings.ToLower(strings.TrimSpace(provider))
	switch provider {
	case "codex", "xai", "meta":
		var key config.CodexKey
		if err = json.Unmarshal(data, &key); err == nil {
			ApplyCodexOptions(provider, key, attrs)
		}
	case "claude":
		var key config.ClaudeKey
		if err = json.Unmarshal(data, &key); err == nil {
			ApplyClaudeOptions(key, attrs, metadata)
		}
	case "gemini", "gemini-interactions", "interactions":
		var key config.GeminiKey
		if err = json.Unmarshal(data, &key); err == nil {
			ApplyGeminiOptions(key, attrs)
		}
	case "vertex":
		var key config.VertexCompatKey
		if err = json.Unmarshal(data, &key); err == nil {
			ApplyVertexOptions(key, attrs)
			if models, present := options["models"]; present && models == nil {
				delete(attrs, "vertex_model_openapi")
			}
		}
	}
	return err
}
