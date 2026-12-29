package helps

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/signature"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const codexResponsesLiteHeaderName = "X-OpenAI-Internal-Codex-Responses-Lite"

// ResolveCodexCredentialDisableImageGenerationMode returns the explicit per-credential
// disable-image-generation override for a Codex credential when configured via auth attribute
// or matching codex-api-key entry.
func ResolveCodexCredentialDisableImageGenerationMode(cfg *config.Config, auth *cliproxyauth.Auth) (config.DisableImageGenerationMode, bool) {
	if auth == nil {
		return config.DisableImageGenerationOff, false
	}
	if provider := strings.TrimSpace(auth.Provider); provider != "" && !strings.EqualFold(provider, "codex") {
		return config.DisableImageGenerationOff, false
	}
	if len(auth.Attributes) > 0 {
		if val, ok := auth.Attributes[cliproxyauth.AttributeCodexDisableImageGeneration]; ok {
			if parsed, errParse := config.ParseDisableImageGenerationMode(val); errParse == nil {
				return parsed, true
			}
		}
	}
	if auth.AuthKind() == cliproxyauth.AuthKindAPIKey {
		if entry := resolveCodexKeyConfigForAuth(cfg, auth); entry != nil && entry.DisableImageGeneration != nil {
			return *entry.DisableImageGeneration, true
		}
	}
	return config.DisableImageGenerationOff, false
}

// ResolveCodexDisableImageGenerationMode returns the effective disable-image-generation
// mode for a Codex request, preferring the synthesized credential attribute, then the
// matching codex-api-key entry, and finally the global multimedia.disable-image-generation value.
func ResolveCodexDisableImageGenerationMode(cfg *config.Config, auth *cliproxyauth.Auth) config.DisableImageGenerationMode {
	if mode, ok := ResolveCodexCredentialDisableImageGenerationMode(cfg, auth); ok {
		return mode
	}
	if cfg != nil {
		return cfg.DisableImageGeneration
	}
	return config.DisableImageGenerationOff
}

func sameCodexBaseURL(a, b string) bool {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	if a == b {
		return true
	}
	ua, errA := url.Parse(a)
	ub, errB := url.Parse(b)
	if errA != nil || errB != nil {
		return false
	}
	return strings.EqualFold(ua.Scheme, ub.Scheme) &&
		strings.EqualFold(ua.Host, ub.Host) &&
		ua.User.String() == ub.User.String() &&
		ua.Opaque == ub.Opaque &&
		strings.TrimRight(ua.Path, "/") == strings.TrimRight(ub.Path, "/") &&
		ua.RawQuery == ub.RawQuery &&
		ua.Fragment == ub.Fragment
}

func resolveCodexKeyConfigForAuth(cfg *config.Config, auth *cliproxyauth.Auth) *config.CodexKey {
	if cfg == nil || auth == nil || len(cfg.CodexKey) == 0 || auth.Attributes == nil {
		return nil
	}
	if !cliproxyauth.IsConfigAPIKeyAuth(auth) && auth.AuthSourceKind() != "" {
		return nil
	}
	attrKey := strings.TrimSpace(auth.Attributes[cliproxyauth.AttributeAPIKey])
	attrBase := strings.TrimSpace(auth.Attributes["base_url"])
	if attrKey == "" && attrBase == "" {
		return nil
	}
	if index, errIndex := strconv.Atoi(strings.TrimSpace(auth.Attributes[cliproxyauth.AttributeConfigIndex])); errIndex == nil && index >= 0 && index < len(cfg.CodexKey) {
		entry := &cfg.CodexKey[index]
		cfgKey := strings.TrimSpace(entry.APIKey)
		cfgBase := strings.TrimSpace(entry.BaseURL)
		if (attrKey == "" || cfgKey == attrKey) && (attrBase == "" || sameCodexBaseURL(cfgBase, attrBase)) {
			return entry
		}
	}
	var matches []*config.CodexKey
	for i := range cfg.CodexKey {
		entry := &cfg.CodexKey[i]
		cfgKey := strings.TrimSpace(entry.APIKey)
		cfgBase := strings.TrimSpace(entry.BaseURL)
		if attrKey != "" && attrBase != "" {
			if cfgKey == attrKey && sameCodexBaseURL(cfgBase, attrBase) {
				matches = append(matches, entry)
			}
			continue
		}
		if attrKey != "" {
			if cfgKey == attrKey {
				matches = append(matches, entry)
			}
			continue
		}
		if sameCodexBaseURL(cfgBase, attrBase) {
			matches = append(matches, entry)
		}
	}
	if len(matches) == 1 {
		return matches[0]
	}
	return nil
}

// CodexModelSkipsAutoImageGeneration reports whether automatic hosted
// image_generation tool injection must be skipped for model. Meta Muse models
// (e.g. muse-ember-1.1-free, muse-spark-1.2, meta/muse-*) do not support
// OpenAI Codex's hosted image_generation tool.
func CodexModelSkipsAutoImageGeneration(model string) bool {
	modelName := strings.TrimSpace(thinking.ParseSuffix(model).ModelName)
	if modelName == "" {
		return false
	}
	return signature.SignatureProviderFromModelName(modelName) == signature.SignatureProviderMeta
}

// CodexModelUsesResponsesLite identifies models whose native Codex route uses Responses Lite.
func CodexModelUsesResponsesLite(model string) bool {
	slug := strings.ToLower(strings.TrimSpace(thinking.ParseSuffix(model).ModelName))
	if idx := strings.LastIndex(slug, "/"); idx >= 0 {
		slug = strings.TrimSpace(slug[idx+1:])
	}
	return slug != "" && (strings.HasPrefix(slug, "gpt-6") || registry.CodexClientModelUsesResponsesLite(slug))
}

// CodexResponsesLiteRequestDoc reads the route hints without changing the payload.
func CodexResponsesLiteRequestDoc(doc *ojson.Doc, headers http.Header) bool {
	if strings.EqualFold(strings.TrimSpace(headers.Get(codexResponsesLiteHeaderName)), "true") {
		return true
	}
	if doc == nil {
		return false
	}
	value := doc.Get("client_metadata.ws_request_header_x_openai_internal_codex_responses_lite")
	return value.Type == ojson.True || (value.Type == ojson.String && strings.EqualFold(strings.TrimSpace(value.String()), "true"))
}

// CodexResponsesLiteRequestForAuthDoc reports whether the request uses the
// Codex Responses-Lite protocol after resolving client_metadata, client
// headers, credential header: attributes, and models.json override_header.
func CodexResponsesLiteRequestForAuthDoc(doc *ojson.Doc, modelName string, auth *cliproxyauth.Auth, headers http.Header) bool {
	if CodexResponsesLiteRequestDoc(doc, nil) {
		return true
	}
	var effective string
	if headers != nil {
		effective = strings.TrimSpace(headers.Get(codexResponsesLiteHeaderName))
	}
	if auth != nil && len(auth.Attributes) > 0 {
		resolved := (&http.Request{Header: http.Header{}}).WithContext(context.Background())
		util.ApplyCustomHeadersFromAttrs(resolved, auth.Attributes, headers)
		if opLite := strings.TrimSpace(resolved.Header.Get(codexResponsesLiteHeaderName)); opLite != "" {
			effective = opLite
		}
	}
	if overrides := registry.ModelOverrideHeaders(modelName); len(overrides) > 0 {
		for key, value := range overrides {
			if strings.EqualFold(strings.TrimSpace(key), codexResponsesLiteHeaderName) {
				effective = strings.TrimSpace(value)
			}
		}
	}
	return strings.EqualFold(effective, "true")
}

// CodexRequestHasReasoningForHostedImageDoc reports whether the request carries
// a reasoning configuration (top-level reasoning.effort, configuration_update
// input item, or model thinking suffix). Upstream Codex /responses binds hosted
// image_generation to gpt-image-2-codex, which rejects complexity whenever
// reasoning effort is present on Responses-Lite models (#7270), whereas
// standard Responses requests without reasoning effort succeed (#7384).
func CodexRequestHasReasoningForHostedImageDoc(doc *ojson.Doc, model string) bool {
	return CodexRequestHasReasoningForHostedImageDocWithItems(doc, nil, model)
}

// CodexRequestHasReasoningForHostedImageDocWithItems behaves like
// CodexRequestHasReasoningForHostedImageDoc while reusing inputItems.
func CodexRequestHasReasoningForHostedImageDocWithItems(doc *ojson.Doc, inputItems []ojson.Result, model string) bool {
	if thinking.HasThinkingSuffix(model) {
		return true
	}
	if doc == nil {
		return false
	}
	if thinking.HasThinkingSuffix(doc.Get("model").String()) {
		return true
	}
	if reasoning := doc.Get("reasoning"); reasoning.Exists() && reasoning.Type != ojson.Null {
		if reasoning.IsObject() {
			if effort := reasoning.Get("effort"); effort.Exists() && effort.Type != ojson.Null && strings.TrimSpace(effort.String()) != "" {
				return true
			}
		} else if strings.TrimSpace(reasoning.String()) != "" {
			return true
		}
	}
	items := inputItems
	if items == nil {
		if input := doc.Get("input"); input.IsArray() {
			items = input.Array()
		}
	}
	for _, item := range items {
		if strings.TrimSpace(item.Get("type").String()) != "configuration_update" {
			continue
		}
		if effort := item.Get("reasoning.effort"); effort.Exists() && effort.Type != ojson.Null && strings.TrimSpace(effort.String()) != "" {
			return true
		}
	}
	return false
}

// ValidateCodexHostedImageGenerationDoc checks the final, configured Responses payload
// after all outbound headers, including credential and model overrides, are resolved.
// Native Codex Responses Lite cannot serve forced hosted images, while API-key, SIWC,
// explicit passthrough, and standalone Images API requests retain their own contracts.
func ValidateCodexHostedImageGenerationDoc(doc *ojson.Doc, upstreamHeaders http.Header, cfg *config.Config, nativeCodex bool) error {
	return ValidateCodexHostedImageGenerationDocWithItems(doc, nil, upstreamHeaders, cfg, nativeCodex)
}

// ValidateCodexHostedImageGenerationDocWithItems validates forced hosted image_generation
// using pre-parsed inputItems when available, or streaming scan fallback when nil, so
// mutated large input arrays are never materialized.
func ValidateCodexHostedImageGenerationDocWithItems(doc *ojson.Doc, inputItems []ojson.Result, upstreamHeaders http.Header, cfg *config.Config, nativeCodex bool) error {
	if !nativeCodex || doc == nil || (cfg != nil && cfg.DisableImageGeneration == config.DisableImageGenerationPassthrough) {
		return nil
	}
	model := doc.Get("model").String()
	if !CodexModelUsesResponsesLite(model) && !CodexResponsesLiteRequestDoc(doc, upstreamHeaders) {
		return nil
	}
	if !codexRequestForcesImageGenerationDocWithItems(doc, inputItems) {
		return nil
	}
	return cliproxyauth.NewRequestScopedError("Hosted image_generation cannot be forced on this Codex Responses-Lite route. Use /v1/images/generations or /v1/images/edits instead.", http.StatusBadRequest)
}

func codexDeclaredToolKindsDocWithItems(doc *ojson.Doc, inputItems []ojson.Result) (hasImageGen, hasOther bool) {
	classify := func(tools []ojson.Result) {
		for _, tool := range tools {
			if strings.TrimSpace(tool.Get("type").String()) == "image_generation" {
				hasImageGen = true
			} else {
				hasOther = true
			}
		}
	}
	if declared := doc.Get("tools"); declared.IsArray() {
		classify(declared.Array())
	}
	if inputItems != nil {
		for _, item := range inputItems {
			if strings.TrimSpace(item.Get("type").String()) == "additional_tools" {
				if declared := item.Get("tools"); declared.IsArray() {
					classify(declared.Array())
				}
			}
		}
		return hasImageGen, hasOther
	}
	addImageGen, addOther := docScanAdditionalToolKinds(doc)
	return hasImageGen || addImageGen, hasOther || addOther
}

func codexRequestForcesImageGenerationDocWithItems(doc *ojson.Doc, inputItems []ojson.Result) bool {
	hasImageGen, hasOther := codexDeclaredToolKindsDocWithItems(doc, inputItems)
	allImageGen := hasImageGen && !hasOther
	if !hasImageGen {
		return false
	}
	choice := doc.Get("tool_choice")
	if choice.Type == ojson.String {
		return strings.EqualFold(strings.TrimSpace(choice.String()), "required") && allImageGen
	}
	if !choice.IsObject() {
		return false
	}
	switch strings.TrimSpace(choice.Get("type").String()) {
	case "image_generation":
		return true
	case "allowed_tools":
		if !strings.EqualFold(strings.TrimSpace(choice.Get("mode").String()), "required") {
			return false
		}
		allowed := choice.Get("tools")
		if !allowed.IsArray() || len(allowed.Array()) == 0 {
			return false
		}
		for _, tool := range allowed.Array() {
			if strings.TrimSpace(tool.Get("type").String()) != "image_generation" {
				return false
			}
		}
		return true
	default:
		return false
	}
}
