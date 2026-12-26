package helps

import (
	"context"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/antigravitycatalog"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// AntigravityRequestModel holds the selected upstream model and the explicit
// thinking level used for the selection on this attempt.
type AntigravityRequestModel struct {
	cliproxyauth.AntigravityModelSelection
	Level thinking.ThinkingLevel
}

// SelectAntigravityRequestModel reads caller intent before translation or static
// thinking validation can insert defaults or clamp an explicit level.
func SelectAntigravityRequestModel(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth, model, baseModel, from string, source []byte, _ bool) AntigravityRequestModel {
	if from == "" {
		from = "antigravity"
	}
	level := thinking.RequestedAntigravityThinkingLevel(source, from, model)
	selection := cliproxyauth.SelectAntigravityModel(ctx, auth, baseModel, string(level), cfg)
	return AntigravityRequestModel{AntigravityModelSelection: selection, Level: level}
}

// TranslationModelInfo uses the selected snapshot's explicit search capability
// when changing models or when the credential snapshot carries an explicit
// web search override. A missing capability on a changed model is not a hint to
// consult the registry.
func (model AntigravityRequestModel) TranslationModelInfo(req cliproxyexecutor.Request, baseModel string, from sdktranslator.Format) *registry.ModelInfo {
	if model.ID == baseModel {
		if info, ok := cliproxyauth.ResolvedModelInfo(req); ok && info != nil {
			homeVeto := info.NativeCapabilities != nil && info.NativeCapabilities.WebSearch != nil && !*info.NativeCapabilities.WebSearch
			if model.WebSearchExplicit {
				ws := model.WebSearch && !homeVeto
				if from != sdktranslator.FormatClaude {
					cloned := *info
					if cloned.NativeCapabilities != nil {
						caps := *cloned.NativeCapabilities
						caps.WebSearch = &ws
						cloned.NativeCapabilities = &caps
					} else {
						cloned.NativeCapabilities = &registry.NativeCapabilities{WebSearch: &ws}
					}
					cloned.SupportsWebSearch = ws
					return &cloned
				}
				return &registry.ModelInfo{ID: model.ID, SupportsWebSearch: ws, NativeCapabilities: &registry.NativeCapabilities{WebSearch: &ws}}
			}
			if homeVeto {
				if from == sdktranslator.FormatClaude {
					ws := false
					return &registry.ModelInfo{ID: model.ID, SupportsWebSearch: false, NativeCapabilities: &registry.NativeCapabilities{WebSearch: &ws}}
				}
				return info
			}
			if from != sdktranslator.FormatClaude {
				return info
			}
			// Keep the legacy Claude capability lookup when neither snapshot nor request vetoes web search.
			return nil
		}
		if model.WebSearchExplicit {
			ws := model.WebSearch
			return &registry.ModelInfo{ID: model.ID, SupportsWebSearch: ws, NativeCapabilities: &registry.NativeCapabilities{WebSearch: &ws}}
		}
		return nil
	}
	ws := model.WebSearch
	return &registry.ModelInfo{ID: model.ID, SupportsWebSearch: ws, NativeCapabilities: &registry.NativeCapabilities{WebSearch: &ws}}
}

const minClaudeThinkingBudget int64 = 1024

// CapAntigravityMaxOutputTokensDoc preserves a smaller caller limit and keeps
// Claude thinking budgets below the effective output limit.
func CapAntigravityMaxOutputTokensDoc(doc *ojson.Doc, limit int, isClaudeModel bool) {
	if doc == nil || limit <= 0 {
		return
	}
	effectiveMaxOutputTokens := int64(limit)
	for _, path := range []string{
		"request.generationConfig.maxOutputTokens",
		"request.generationConfig.max_output_tokens",
		"request.generation_config.maxOutputTokens",
		"request.generation_config.max_output_tokens",
	} {
		value := doc.Get(path)
		if value.Exists() && value.Type == ojson.Number && value.Int() > 0 && value.Int() < effectiveMaxOutputTokens {
			effectiveMaxOutputTokens = value.Int()
		}
	}
	CanonicalizeAntigravityGenerationConfigDoc(doc)
	_ = doc.Delete("request.generationConfig.max_output_tokens")
	_ = doc.Set("request.generationConfig.maxOutputTokens", effectiveMaxOutputTokens)
	if !isClaudeModel {
		return
	}
	for _, budgetPath := range []string{
		"request.generationConfig.thinkingConfig.thinkingBudget",
		"request.generationConfig.thinkingConfig.thinking_budget",
		"request.generationConfig.thinking_config.thinkingBudget",
		"request.generationConfig.thinking_config.thinking_budget",
	} {
		budget := doc.Get(budgetPath)
		if !budget.Exists() || budget.Type != ojson.Number {
			continue
		}
		budgetVal := budget.Int()
		if budgetVal < 0 {
			continue
		}
		if budgetVal >= effectiveMaxOutputTokens {
			budgetVal = effectiveMaxOutputTokens - 1
		}
		if budgetVal < minClaudeThinkingBudget {
			_ = doc.Delete("request.generationConfig.thinkingConfig")
			_ = doc.Delete("request.generationConfig.thinking_config")
			return
		}
		if budgetVal != budget.Int() {
			_ = doc.Set(budgetPath, budgetVal)
		}
	}
}

// CanonicalizeAntigravityGenerationConfigDoc merges snake_case generation_config
// into camelCase generationConfig and removes generation_config so outbound
// payloads never emit duplicate proto-JSON containers.
func CanonicalizeAntigravityGenerationConfigDoc(doc *ojson.Doc) {
	if doc == nil {
		return
	}
	snakeGen := doc.Get("request.generation_config")
	if !snakeGen.Exists() {
		return
	}
	if snakeGen.IsObject() {
		MergeAntigravityProtoObjectDoc(doc, "request.generationConfig", snakeGen, "maxoutputtokens")
	}
	_ = doc.Delete("request.generation_config")
}

// MergeAntigravityProtoObjectDoc merges non-conflicting fields from src into the
// JSON object at dstPath, matching keys by proto-JSON canonical form (case- and
// underscore-insensitive) so existing destination fields take precedence without
// introducing duplicate proto-JSON aliases.
func MergeAntigravityProtoObjectDoc(doc *ojson.Doc, dstPath string, src ojson.Result, skipNormalizedKeys ...string) {
	if doc == nil || !src.IsObject() {
		return
	}
	dst := doc.Get(dstPath)
	if !dst.IsObject() {
		if len(skipNormalizedKeys) == 0 {
			_ = doc.SetRaw(dstPath, src.Raw)
			return
		}
		if dst.Exists() {
			_ = doc.Delete(dstPath)
		}
	}
	existing := make(map[string]struct{}, len(skipNormalizedKeys))
	for _, skip := range skipNormalizedKeys {
		existing[normalizeAntigravityProtoKey(skip)] = struct{}{}
	}
	if dst.IsObject() {
		dst.ForEach(func(key, _ ojson.Result) bool {
			existing[normalizeAntigravityProtoKey(key.String())] = struct{}{}
			return true
		})
	}
	src.ForEach(func(key, value ojson.Result) bool {
		k := key.String()
		norm := normalizeAntigravityProtoKey(k)
		if _, exists := existing[norm]; exists {
			return true
		}
		_ = doc.SetRaw(dstPath+"."+escapeAntigravityOJSONKey(k), value.Raw)
		existing[norm] = struct{}{}
		return true
	})
}

func normalizeAntigravityProtoKey(key string) string {
	var b strings.Builder
	b.Grow(len(key))
	for i := 0; i < len(key); i++ {
		c := key[i]
		if c == '_' {
			continue
		}
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		b.WriteByte(c)
	}
	return b.String()
}

func escapeAntigravityOJSONKey(key string) string {
	var b strings.Builder
	b.Grow(len(key))
	for i := 0; i < len(key); i++ {
		c := key[i]
		if (i == 0 && (c == ':' || c == '[' || c == '{' || c == '!')) ||
			c == '.' || c == '\\' || c == '|' || c == '#' || c == '*' || c == '?' || c == '@' {
			b.WriteByte('\\')
		}
		b.WriteByte(c)
	}
	return b.String()
}

// ApplyAntigravityRequestThinkingDoc formats a selected level with the canonical
// provider applier while leaving unmatched requests on the original path.
func ApplyAntigravityRequestThinkingDoc(doc *ojson.Doc, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, model AntigravityRequestModel) error {
	return ApplyAntigravityRequestThinkingDocContext(context.Background(), doc, req, opts, model)
}

// ApplyAntigravityRequestThinkingDocContext formats a selected level with the
// canonical provider applier while tagging thinking logs with the request ID from ctx.
func ApplyAntigravityRequestThinkingDocContext(ctx context.Context, doc *ojson.Doc, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, model AntigravityRequestModel) error {
	from := opts.SourceFormat.String()
	level := strings.TrimSpace(string(model.Level))
	effectiveLevel := ""
	switch {
	case model.MaxOutputTokens > 0 && level != "":
		effectiveLevel = level
	case model.BareGeminiResolved && level != "":
		if _, variant, ok := antigravitycatalog.BareGeminiFamilyID(model.ID); ok && variant != "" {
			if variant != "tiered" {
				// Validate against this credential's resolved variant level rather than
				// the shared global registry entry (covers ungrouped/persisted catalogs,
				// multi-account level skew, and fallback to a different variant).
				effectiveLevel = variant
			} else if modelLevel := antigravitycatalog.NormalizeThinkingLevelString(model.ModelThinkingLevel); modelLevel != "" {
				effectiveLevel = modelLevel
			} else if staticInfo := antigravityStaticModelInfoByID(model.ID); staticInfo != nil && staticInfo.Thinking != nil && len(staticInfo.Thinking.Levels) > 0 {
				// Validate tiered variants against their static declared thinking levels
				// (e.g. gemini-3.8-flash-tiered supports low/medium/high) so unsupported
				// levels are rejected rather than bypassing capability validation.
				if from == "" {
					from = "antigravity"
				}
				originalSource := opts.OriginalRequest
				if len(originalSource) == 0 {
					originalSource = req.Payload
				}
				targetModel := model.ID
				if parsed := thinking.ParseSuffix(req.Model); parsed.HasSuffix && parsed.RawSuffix != "" {
					targetModel = model.ID + "(" + parsed.RawSuffix + ")"
				}
				summary := translatedRequestSummaryConfigDoc(sdktranslator.Default(), doc, req.Payload, originalSource, req.Model, from, "antigravity")
				errApply := thinking.ApplyThinkingWithModelInfoAndSummaryDocContext(ctx, doc, req.Payload, targetModel, from, "antigravity", "antigravity", staticInfo, summary)
				if errApply == nil {
					_ = util.DeleteJSONDocIfExists(doc, "request.generationConfig.thinking_config")
				}
				return errApply
			} else if normLevel := antigravitycatalog.NormalizeThinkingLevelString(level); normLevel != "" {
				effectiveLevel = normLevel
			}
		}
	}
	if effectiveLevel == "" {
		if _, bound := cliproxyauth.ResolvedModelInfo(req); !bound {
			baseModel := strings.TrimSpace(thinking.ParseSuffix(req.Model).ModelName)
			var backfilled *registry.ModelInfo
			if lookupInfo := registry.LookupModelInfo(baseModel, "antigravity"); lookupInfo == nil {
				if staticInfo := antigravityStaticModelInfoByID(model.ID); staticInfo != nil {
					backfilled = staticInfo
				} else if staticInfo := antigravityStaticModelInfoByID(baseModel); staticInfo != nil {
					backfilled = staticInfo
				}
			} else if lookupInfo.Thinking == nil && !lookupInfo.ExplicitThinking {
				staticInfo := antigravityStaticModelInfoByID(model.ID)
				if staticInfo == nil && !strings.EqualFold(model.ID, baseModel) {
					staticInfo = antigravityStaticModelInfoByID(baseModel)
				}
				if staticInfo != nil && staticInfo.Thinking != nil {
					cloned := *lookupInfo
					thinkingCopy := *staticInfo.Thinking
					thinkingCopy.Levels = append([]string(nil), staticInfo.Thinking.Levels...)
					cloned.Thinking = &thinkingCopy
					backfilled = &cloned
				}
			}
			if backfilled != nil {
				if from == "" {
					from = "antigravity"
				}
				originalSource := opts.OriginalRequest
				if len(originalSource) == 0 {
					originalSource = req.Payload
				}
				source := req.Payload
				if len(source) == 0 {
					source = opts.OriginalRequest
				}
				summary := translatedRequestSummaryConfigDoc(sdktranslator.Default(), doc, req.Payload, originalSource, req.Model, from, "antigravity")
				errApply := thinking.ApplyThinkingWithModelInfoAndSummaryDocContext(ctx, doc, source, req.Model, from, "antigravity", "antigravity", backfilled, summary)
				if errApply == nil {
					_ = util.DeleteJSONDocIfExists(doc, "request.generationConfig.thinking_config")
				}
				return errApply
			}
		}
		return ApplyRequestThinkingDocContext(ctx, doc, req, opts, from, "antigravity", "antigravity")
	}
	if from == "" {
		from = "antigravity"
	}
	modelInfo := &registry.ModelInfo{ID: model.ID, Thinking: &registry.ThinkingSupport{Levels: []string{effectiveLevel}}}
	originalSource := opts.OriginalRequest
	if len(originalSource) == 0 {
		originalSource = req.Payload
	}
	summary := translatedRequestSummaryConfigDoc(sdktranslator.Default(), doc, req.Payload, originalSource, req.Model, from, "antigravity")
	errApply := thinking.ApplyThinkingWithModelInfoAndSummaryDocContext(ctx, doc, req.Payload, model.ID+"("+effectiveLevel+")", from, "antigravity", "antigravity", modelInfo, summary)
	if errApply == nil {
		_ = util.DeleteJSONDocIfExists(doc, "request.generationConfig.thinking_config")
	}
	return errApply
}

func antigravityStaticModelInfoByID(modelID string) *registry.ModelInfo {
	norm := strings.ToLower(strings.TrimSpace(modelID))
	if norm == "" {
		return nil
	}
	for _, info := range registry.GetAntigravityModels() {
		if info != nil && strings.EqualFold(strings.TrimSpace(info.ID), norm) {
			return info
		}
	}
	return nil
}
