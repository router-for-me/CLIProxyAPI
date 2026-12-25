package helps

import (
	"context"
	"fmt"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
)

// ResolveDevinServiceTier applies the requested tier to an already resolved UID.
// Resolve effort first so suffix precedence, budgets and clamping stay unchanged.
func ResolveDevinServiceTier(uid, tier string) (string, error) {
	tier = strings.ToLower(strings.TrimSpace(tier))
	if tier == "" || tier == "auto" {
		return uid, nil
	}
	explicit := registry.DevinServiceTier(uid)
	if tier == "default" {
		if explicit != "" {
			return "", fmt.Errorf("service_tier %q conflicts with Devin model %q", tier, uid)
		}
		return uid, nil
	}
	if tier != "priority" && tier != "fast" {
		return "", fmt.Errorf("unsupported Devin service_tier %q", tier)
	}
	if strings.HasPrefix(uid, "swe-") && strings.HasSuffix(uid, "-priority") {
		return "", fmt.Errorf("service_tier %q conflicts with Devin model %q", tier, uid)
	}
	base, effort := registry.SplitDevinModelID(uid)
	if explicit != "" {
		// A legacy Fast suffix can produce an unlisted UID. An explicit tier
		// still requires an exact catalog match, including Lightning.
		base = strings.TrimSuffix(base, "-lightning")
	}
	for _, variant := range registry.DevinFastUIDs(base) {
		if variant == uid {
			return uid, nil
		}
		if _, level := registry.SplitDevinModelID(variant); explicit == "" && level == effort {
			return variant, nil
		}
	}
	return "", fmt.Errorf("service_tier %q is not supported for Devin model %q", tier, uid)
}

// SetDevinUpstreamModel records only the tier encoded by the final wire model.
func (r *UsageReporter) SetDevinUpstreamModel(uid string) {
	r.SetUpstreamModel(uid)
	r.effectiveServiceTier = registry.DevinServiceTier(uid)
}

// knownDevinSuffixes lists recognized model uid suffixes.
var knownDevinSuffixes = []string{
	"-none",
	"-low",
	"-medium",
	"-high",
	"-xhigh",
	"-max",
	"-fast",
	"-slow",
	"-priority",
	"-low-priority",
	"-medium-priority",
	"-high-priority",
	"-xhigh-priority",
	"-max-priority",
	"-low-fast",
	"-medium-fast",
	"-high-fast",
	"-xhigh-fast",
	"-max-fast",
	"-none-fast",
	"-thinking-1m",
	"-thinking",
	"-max-1m",
	"-none-1m",
	"-minimal-lightning",
	"-low-lightning",
	"-medium-lightning",
	"-high-lightning",
	"-xhigh-lightning",
	"-max-lightning",
	"-none-lightning",
	"_none",
	"_minimal",
	"_low",
	"_medium",
	"_high",
	"_xhigh",
	"_max",
	"_thinking",
}

// Special private Devin upstream aliases that cannot be dynamically inferred.
var specialDevinAliases = map[string]string{
	"claude-haiku-4-5": "MODEL_PRIVATE_11",
	"gpt-4-1":          "MODEL_CHAT_GPT_4_1_2025_04_14",
}

var (
	devinGPT52Model = &registry.ModelInfo{
		ID:       "MODEL_GPT_5_2",
		Thinking: &registry.ThinkingSupport{Levels: []string{"none", "low", "medium", "high", "xhigh"}},
	}
	devinGeminiFlashModel = &registry.ModelInfo{
		ID:       "MODEL_GOOGLE_GEMINI_3_0_FLASH",
		Thinking: &registry.ThinkingSupport{Levels: []string{"minimal", "low", "medium", "high"}},
	}
)

// HasDevinEffortSuffix reports whether the model name already ends with a known Devin effort suffix.
func HasDevinEffortSuffix(model string) bool {
	lower := strings.ToLower(strings.TrimSpace(model))
	for _, s := range knownDevinSuffixes {
		if strings.HasSuffix(lower, s) {
			return true
		}
	}
	return false
}

// normalizeDevinThinkingLevel resolves aliases in a lowercased, trimmed effort.
func normalizeDevinThinkingLevel(level string) string {
	switch level {
	case "fast":
		return level
	case "none", "off", "disabled":
		return "none"
	case "auto", "adaptive":
		return string(thinking.LevelAuto)
	default:
		effort, _ := thinking.ParseLevelSuffix(level)
		return string(effort)
	}
}

// ResolveDevinChatModelUID resolves a model identifier into a valid upstream Devin chat_model_uid.
// It prioritizes dynamic catalog metadata from devin_models.json, automatically clamps
// requested efforts to supported levels, applies sensible default efforts for thinking models,
// and ensures bare non-thinking models remain bare.
func ResolveDevinChatModelUID(rawModel string, thinkingLevel string, budgetTokens int) string {
	return ResolveDevinChatModelUIDContext(context.Background(), rawModel, thinkingLevel, budgetTokens)
}

// ResolveDevinChatModelUIDContext resolves a model identifier into a valid
// upstream Devin chat_model_uid while tagging thinking clamp logs with ctx.
func ResolveDevinChatModelUIDContext(ctx context.Context, rawModel string, thinkingLevel string, budgetTokens int) string {
	model := strings.TrimSpace(rawModel)
	if model == "" {
		return "swe-2-high"
	}

	// 1. Strip devin/ prefix if present (case-insensitive)
	cleanModel := model
	if strings.HasPrefix(strings.ToLower(cleanModel), "devin/") {
		cleanModel = cleanModel[6:]
	}

	// 2. If already ends with an exact Devin effort suffix, use directly
	if !strings.Contains(cleanModel, ":") && HasDevinEffortSuffix(cleanModel) {
		return cleanModel
	}

	// 3. Strip CPA colon or parenthesis suffix (suffix overrides body per CPA convention)
	parsedSuffix := thinking.ParseSuffix(cleanModel)
	baseModel := strings.TrimSpace(parsedSuffix.ModelName)
	if parsedSuffix.HasSuffix {
		thinkingLevel = strings.TrimSpace(parsedSuffix.RawSuffix)
		if mode, ok := thinking.ParseSpecialSuffix(thinkingLevel); ok {
			thinkingLevel = mode.String()
		} else if budget, ok := thinking.ParseNumericSuffix(thinkingLevel); ok {
			budgetTokens = budget
			if budget == 0 {
				thinkingLevel = "none"
			}
		}
	} else if colonIdx := strings.LastIndex(cleanModel, ":"); colonIdx != -1 {
		baseModel = strings.TrimSpace(cleanModel[:colonIdx])
		thinkingLevel = strings.TrimSpace(cleanModel[colonIdx+1:])
	}

	// 4. Keep the raw level for compound Fast requests after special aliases.
	rawLevel := strings.ToLower(strings.TrimSpace(thinkingLevel))
	effort := normalizeDevinThinkingLevel(rawLevel)
	if effort == "" && budgetTokens > 0 {
		effort, _ = thinking.ConvertBudgetToLevel(budgetTokens)
	}
	lowerBase := strings.ToLower(baseModel)
	canonicalBase := strings.ReplaceAll(lowerBase, ".", "-")

	// 5. Check special private upstream aliases
	if alias, exists := specialDevinAliases[canonicalBase]; exists {
		return alias
	}
	if canonicalBase == "claude-sonnet-4-5" || strings.Contains(canonicalBase, "sonnet-4-5") {
		if effort != "" && effort != "none" {
			return "MODEL_PRIVATE_3"
		}
		return "MODEL_PRIVATE_2"
	}
	if canonicalBase == "gemini-3-flash" {
		canonicalBase = "gemini-3-8-flash"
	}

	// 6. Resolve automatic effort against the catalog before choosing a wire UID.
	modelInfo := registry.LookupDevinModel(canonicalBase)
	if modelInfo == nil && canonicalBase != lowerBase {
		modelInfo = registry.LookupDevinModel(lowerBase)
	}
	if effort == string(thinking.LevelAuto) {
		effort = string(thinking.ClampLevelContext(ctx, thinking.LevelMedium, modelInfo, "devin"))
	}

	normalizedUnder := strings.ReplaceAll(canonicalBase, "-", "_")
	switch normalizedUnder {
	case "model_gpt_5_2":
		eff := clampEffort(ctx, effort, devinGPT52Model, "low")
		return "MODEL_GPT_5_2_" + strings.ToUpper(eff)
	case "model_google_gemini_3_0_flash":
		eff := clampEffort(ctx, effort, devinGeminiFlashModel, "high")
		return "MODEL_GOOGLE_GEMINI_3_0_FLASH_" + strings.ToUpper(eff)
	case "model_claude_4_5_opus":
		if effort != "" && effort != "none" {
			return "MODEL_CLAUDE_4_5_OPUS_THINKING"
		}
		return "MODEL_CLAUDE_4_5_OPUS"
	}

	var allowedLevels []string
	if modelInfo != nil && modelInfo.Thinking != nil && len(modelInfo.Thinking.Levels) > 0 {
		allowedLevels = modelInfo.Thinking.Levels
	}

	// 7. Special base models that default to bare name unless specific variant requested
	switch canonicalBase {
	case "swe-1-7":
		if thinking.ClampLevelContext(ctx, thinking.ThinkingLevel(effort), modelInfo, "devin") == thinking.LevelMedium {
			return "swe-1-7-medium"
		}
		return "swe-1-7"
	case "swe-1-6":
		if effort == "fast" {
			return "swe-1-6-fast"
		}
		return "swe-1-6"
	case "glm-5-2":
		if effort == "none" {
			return "glm-5-2-none"
		}
		if effort == "max" {
			return "glm-5-2-max"
		}
		return "glm-5-2"
	case "glm-5-2-1m":
		if effort == "none" {
			return "glm-5-2-none-1m"
		}
		if effort == "max" {
			return "glm-5-2-max-1m"
		}
		return "glm-5-2-1m"
	case "claude-opus-4-6", "claude-sonnet-4-6":
		if effort != "" && effort != "none" {
			return canonicalBase + "-thinking"
		}
		return canonicalBase
	case "claude-opus-4-6-1m":
		if effort != "" && effort != "none" {
			return "claude-opus-4-6-thinking-1m"
		}
		return canonicalBase
	case "claude-sonnet-4-6-1m":
		if effort != "" && effort != "none" {
			return "claude-sonnet-4-6-thinking-1m"
		}
		return canonicalBase
	}

	// 8. The legacy "(fast)" and "<level>-fast" forms request Fast mode
	// independently of effort. Parse them before handling Lightning aliases.
	fast := effort == "fast"
	if level, compound := strings.CutSuffix(rawLevel, "-fast"); compound {
		level = strings.TrimSpace(level)
		if _, ok := thinking.ParseLevelSuffix(level); ok || level == "none" {
			effort, fast = level, true
		}
	}

	// 9. Lightning tier: upstream UIDs keep the effort before the suffix
	// (swe-2-high-lightning), unlike every other model which appends effort.
	if strings.HasSuffix(canonicalBase, "-lightning") {
		stem := strings.TrimSuffix(canonicalBase, "-lightning")
		if HasDevinEffortSuffix(stem) {
			// Already a full upstream UID such as swe-2-high-lightning
			return canonicalBase
		}
		if len(allowedLevels) == 0 {
			return canonicalBase
		}
		defaultEffort := selectDefaultDevinEffort(stem, allowedLevels)
		clamped := clampEffort(ctx, effort, modelInfo, defaultEffort)
		return stem + "-" + clamped + "-lightning"
	}

	// 10. If model has no thinking levels defined in catalog, treat as bare model
	if len(allowedLevels) == 0 {
		return canonicalBase
	}

	// 11. Model has thinking levels: determine default effort and clamp
	defaultEffort := selectDefaultDevinEffort(canonicalBase, allowedLevels)
	clamped := clampEffort(ctx, effort, modelInfo, defaultEffort)
	uid := canonicalBase + "-" + clamped
	if fast {
		if variant, err := ResolveDevinServiceTier(uid, "fast"); err == nil {
			return variant
		}
		// Preserve the original thinking-level hotfix for unlisted Fast variants.
		return uid + "-fast"
	}
	return uid
}

func selectDefaultDevinEffort(baseModel string, levels []string) string {
	if strings.Contains(baseModel, "swe-2") {
		return "high"
	}
	hasNone := false
	hasLow := false
	hasMedium := false
	hasHigh := false
	for _, l := range levels {
		switch l {
		case "none":
			hasNone = true
		case "low":
			hasLow = true
		case "medium":
			hasMedium = true
		case "high":
			hasHigh = true
		}
	}
	// For OpenAI GPT-5.x families in Devin CLI (which support "none" and "low"), default to low
	if hasNone && hasLow && strings.HasPrefix(baseModel, "gpt-5") {
		return "low"
	}
	// For models with high thinking (e.g. deepseek, gemini, grok, glm, kimi, nemotron), prefer high
	if hasHigh && (strings.Contains(baseModel, "gemini") ||
		strings.Contains(baseModel, "grok") ||
		strings.Contains(baseModel, "glm") ||
		strings.Contains(baseModel, "deepseek") ||
		strings.Contains(baseModel, "kimi") ||
		strings.Contains(baseModel, "nemotron")) {
		return "high"
	}
	if hasMedium {
		return "medium"
	}
	if hasHigh {
		return "high"
	}
	if hasLow {
		return "low"
	}
	return levels[0]
}

func clampEffort(ctx context.Context, requested string, modelInfo *registry.ModelInfo, defaultEffort string) string {
	if requested == "" {
		return defaultEffort
	}
	clamped := thinking.ClampLevelContext(ctx, thinking.ThinkingLevel(strings.TrimSpace(requested)), modelInfo, "devin")
	for _, allowed := range modelInfo.Thinking.Levels {
		if strings.EqualFold(string(clamped), strings.TrimSpace(allowed)) {
			return allowed
		}
	}
	return defaultEffort
}
