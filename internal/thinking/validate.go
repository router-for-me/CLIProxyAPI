// Package thinking provides unified thinking configuration processing logic.
package thinking

import (
	"context"
	"fmt"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	log "github.com/sirupsen/logrus"
)

// ValidateConfig validates a thinking configuration against model capabilities.
//
// This function performs comprehensive validation:
//   - Checks if the model supports thinking
//   - Auto-converts between Budget and Level formats based on model capability
//   - Validates that requested level is in the model's supported levels list
//   - Clamps budget values to model's allowed range
//   - When converting Budget -> Level for level-only models, clamps the derived standard level to the nearest supported level
//     (special values none/auto are preserved)
//   - When config comes from a model suffix, strict budget validation is disabled (we clamp instead of error)
//
// Parameters:
//   - config: The thinking configuration to validate
//   - support: Model's ThinkingSupport properties (nil means no thinking support)
//   - fromFormat: Source provider format (used to determine strict validation rules)
//   - toFormat: Target provider format
//   - fromSuffix: Whether config was sourced from model suffix
//
// Returns:
//   - Normalized ThinkingConfig with clamped values
//   - ThinkingError if validation fails (ErrThinkingNotSupported, ErrLevelNotSupported, etc.)
//
// Auto-conversion behavior:
//   - Budget-only model + Level config → Level converted to Budget
//   - Level-only model + Budget config → Budget converted to Level
//   - Hybrid model → preserve original format when the target protocol accepts it
func ValidateConfig(config ThinkingConfig, modelInfo *registry.ModelInfo, fromFormat, toFormat string, fromSuffix bool) (*ThinkingConfig, error) {
	return validateConfig(context.Background(), config, modelInfo, fromFormat, toFormat, fromSuffix)
}

func validateConfig(ctx context.Context, config ThinkingConfig, modelInfo *registry.ModelInfo, fromFormat, toFormat string, fromSuffix bool) (*ThinkingConfig, error) {
	fromFormat, toFormat = strings.ToLower(strings.TrimSpace(fromFormat)), strings.ToLower(strings.TrimSpace(toFormat))
	model := "unknown"
	support := (*registry.ThinkingSupport)(nil)
	if modelInfo != nil {
		if modelInfo.ID != "" {
			model = modelInfo.ID
		}
		support = modelInfo.Thinking
	}

	if support == nil {
		if config.Mode != ModeNone {
			return nil, NewThinkingErrorWithModel(ErrThinkingNotSupported, "thinking not supported for this model", model)
		}
		return &config, nil
	}

	// allowClampUnsupported determines whether to clamp unsupported levels instead of returning an error.
	// This applies when crossing provider families (e.g., openai→gemini, claude→gemini) and the target
	// model supports discrete levels. Same-family explicit levels require strict validation.
	//
	// modelFamilyMismatch covers providers that reuse another protocol on the wire
	// (e.g. Kimi serving Claude-compatible /v1/messages). In that path fromFormat and
	// toFormat both look like "claude", but the model itself is not Claude-family, so
	// unsupported levels such as "max" should clamp to the nearest supported level
	// (typically "high") instead of failing validation.
	capability := detectModelCapability(modelInfo)
	toHasLevelSupport := capability == CapabilityLevelOnly || capability == CapabilityHybrid
	modelFamilyMismatch := false
	if modelInfo != nil {
		modelType := strings.ToLower(strings.TrimSpace(modelInfo.Type))
		if isKnownProviderFamily(modelType) {
			if (fromFormat != "" && !isSameProviderFamily(fromFormat, modelType)) ||
				(toFormat != "" && !isSameProviderFamily(toFormat, modelType)) {
				modelFamilyMismatch = true
			}
		}
	}
	userDefined := modelInfo.UserDefined
	sameFamily := isSameProviderFamily(fromFormat, toFormat)
	allowClampUnsupported := !sameFamily || (modelFamilyMismatch && !userDefined)

	// strictBudget determines whether to enforce strict budget range validation.
	// This applies when: (1) config comes from request body (not suffix), (2) source format is known,
	// and (3) source and target are in the same provider family. Cross-family or suffix-based configs
	// are clamped instead of rejected to improve interoperability.
	strictBudget := !userDefined && !fromSuffix && fromFormat != "" && sameFamily && !modelFamilyMismatch
	originalMode := config.Mode
	if config.Mode == ModeLevel {
		normalizedLevel := ThinkingLevel(strings.ToLower(strings.TrimSpace(string(config.Level))))
		// Codex sends Persistent as "disabled" on the wire, not as a ranked level or ModeNone.
		if normalizedLevel == "disabled" && !fromSuffix && isResponsesFormat(fromFormat) && toFormat == "codex" && HasLevel(support.Modes, "persistent") {
			config.Level = normalizedLevel
			return &config, nil
		}
		if !userDefined || normalizedLevel == LevelNone || normalizedLevel == LevelAuto {
			config.Level = normalizedLevel
		}
	}

	switch capability {
	case CapabilityBudgetOnly:
		if config.Mode == ModeLevel {
			if config.Level == LevelAuto {
				break
			}
			budget, ok := ConvertLevelToBudget(string(config.Level))
			if !ok {
				return nil, NewThinkingError(ErrUnknownLevel, fmt.Sprintf("unknown level: %s", config.Level))
			}
			config.Mode = ModeBudget
			config.Budget = budget
			config.Level = ""
		}
	case CapabilityLevelOnly, CapabilityHybrid:
		// Interactions sends levels on the wire. Claude hybrid models still
		// accept native budgets, but translated budgets use adaptive effort.
		if config.Mode == ModeBudget && (capability == CapabilityLevelOnly || toFormat == "interactions" || (toFormat == "claude" && fromFormat != "claude")) {
			level, ok := ConvertBudgetToLevel(config.Budget)
			if !ok {
				return nil, NewThinkingError(ErrUnknownLevel, fmt.Sprintf("budget %d cannot be converted to a valid level", config.Budget))
			}
			config.Mode = ModeLevel
			config.Level = ThinkingLevel(level)
			config.Budget = 0
		}
	}

	if config.Mode == ModeLevel && toHasLevelSupport && (originalMode == ModeBudget || allowClampUnsupported) {
		config.Level = clampLevel(ctx, config.Level, modelInfo, toFormat)
	}

	budgetDerivedFromLevel := config.Mode == ModeBudget && originalMode == ModeLevel
	if userDefined {
		// Preserve custom settings outside of capability-based conversion. An
		// OpenAI-family body can carry an effort that was translated to a budget.
		translatedBudget := config.Mode == ModeBudget && capability == CapabilityBudgetOnly && !fromSuffix && isOpenAIFamily(fromFormat)
		if !budgetDerivedFromLevel && !translatedBudget {
			return &config, nil
		}
	}

	if config.Mode == ModeLevel && config.Level == LevelNone {
		config.Mode = ModeNone
		config.Budget = 0
		config.Level = ""
	}
	if config.Mode == ModeLevel && config.Level == LevelAuto {
		config.Mode = ModeAuto
		config.Budget = -1
		config.Level = ""
	}
	if config.Mode == ModeBudget && config.Budget == 0 {
		config.Mode = ModeNone
		config.Level = ""
	}

	if len(support.Levels) > 0 && config.Mode == ModeLevel && !isLevelSupported(string(config.Level), support.Levels) {
		validLevels := normalizeLevels(support.Levels)
		message := fmt.Sprintf("level %q not supported, valid levels: %s", strings.ToLower(string(config.Level)), strings.Join(validLevels, ", "))
		return nil, NewThinkingError(ErrLevelNotSupported, message)
	}

	if strictBudget && config.Mode == ModeBudget && !budgetDerivedFromLevel {
		min, max := support.Min, support.Max
		if min != 0 || max != 0 {
			if config.Budget < min || config.Budget > max || (config.Budget == 0 && !support.ZeroAllowed) {
				message := fmt.Sprintf("budget %d out of range [%d,%d]", config.Budget, min, max)
				return nil, NewThinkingError(ErrBudgetOutOfRange, message)
			}
		}
	}

	// Convert ModeAuto to mid-range if dynamic not allowed
	if config.Mode == ModeAuto && !support.DynamicAllowed {
		config = convertAutoToMidRange(ctx, config, support, toFormat, model)
		// The canonical mid-range level may not be present in a model's discrete
		// level subset (for example, Levels=[low, high]). Clamp the generated
		// fallback just like a budget-derived level so providers never receive an
		// unsupported value.
		if config.Mode == ModeLevel && len(support.Levels) > 0 && !isLevelSupported(string(config.Level), support.Levels) {
			config.Level = clampLevel(ctx, config.Level, modelInfo, toFormat)
		}
	}

	if config.Mode == ModeNone && toFormat == "claude" {
		if !support.ZeroAllowed {
			if lowest, ok := lowestSupportedLevel(support.Levels); ok {
				// Adaptive-only Claude models (for example claude-opus-5-5, claude-fable-5,
				// and claude-fable-5-1) reject thinking.type="disabled". Like other models
				// that cannot be disabled, fall back to the lowest supported level.
				config.Mode = ModeLevel
				config.Budget = 0
				config.Level = lowest
			} else {
				config.Budget = 0
				config.Level = ""
			}
		} else {
			// Claude supports explicit disable via thinking.type="disabled" (or the
			// model's DisableType). Keep Budget=0 so applier can omit budget_tokens.
			config.Budget = 0
			config.Level = ""
		}
	} else {
		switch config.Mode {
		case ModeBudget, ModeAuto, ModeNone:
			config.Budget = clampBudget(ctx, config.Budget, modelInfo, toFormat)
		}

		// ModeNone for a model that cannot be disabled falls back to the lowest
		// supported level. Budget-capable models reach this path with Budget > 0;
		// level-only models need the capability flags checked explicitly because
		// their Min/Max range is zero.
		cannotDisableLevelModel := !support.ZeroAllowed && !isLevelSupported(string(LevelNone), support.Levels)
		if config.Mode == ModeNone && len(support.Levels) > 0 && (config.Budget > 0 || cannotDisableLevelModel) {
			if lowest, ok := lowestSupportedLevel(support.Levels); ok {
				config.Level = lowest
			}
		}
	}

	return &config, nil
}

// convertAutoToMidRange converts ModeAuto to a mid-range value when dynamic is not allowed.
//
// This function handles the case where a model does not support dynamic/auto thinking.
// The auto mode is silently converted to a fixed value based on model capability:
//   - Level-only models: convert to ModeLevel with LevelMedium
//   - Budget models: convert to ModeBudget with mid = (Min + Max) / 2
//
// Logging:
//   - Debug level when conversion occurs
//   - Fields: original_mode, clamped_to, reason
func convertAutoToMidRange(ctx context.Context, config ThinkingConfig, support *registry.ThinkingSupport, provider, model string) ThinkingConfig {
	// For level-only models (has Levels but no Min/Max range), use ModeLevel with medium
	if len(support.Levels) > 0 && support.Min == 0 && support.Max == 0 {
		config.Mode = ModeLevel
		config.Level = LevelMedium
		config.Budget = 0
		thinkingLogWithFields(ctx, log.Fields{
			"provider":      provider,
			"model":         model,
			"original_mode": "auto",
			"clamped_to":    string(LevelMedium),
		}).Debug("thinking: mode converted, dynamic not allowed, using medium level |")
		return config
	}

	// For budget models, use mid-range budget
	mid := (support.Min + support.Max) / 2
	if mid <= 0 && support.ZeroAllowed {
		config.Mode = ModeNone
		config.Budget = 0
	} else if mid <= 0 {
		config.Mode = ModeBudget
		config.Budget = support.Min
	} else {
		config.Mode = ModeBudget
		config.Budget = mid
	}
	thinkingLogWithFields(ctx, log.Fields{
		"provider":      provider,
		"model":         model,
		"original_mode": "auto",
		"clamped_to":    config.Budget,
	}).Debug("thinking: mode converted, dynamic not allowed |")
	return config
}

// standardLevelOrder defines the canonical ordering of thinking levels from lowest to highest.
var standardLevelOrder = []ThinkingLevel{LevelMinimal, LevelLow, LevelMedium, LevelHigh, LevelXHigh, LevelMax}

// lowestSupportedLevel returns the lowest canonical effort level in supported,
// ignoring mode markers such as "none" and "auto".
func lowestSupportedLevel(supported []string) (ThinkingLevel, bool) {
	bestIdx := -1
	for _, s := range supported {
		if idx := levelIndex(strings.TrimSpace(s)); idx != -1 {
			if bestIdx == -1 || idx < bestIdx {
				bestIdx = idx
			}
		}
	}
	if bestIdx >= 0 {
		return standardLevelOrder[bestIdx], true
	}
	return "", false
}

// ClampLevel clamps the given level to the nearest supported level.
// On tie, prefers the lower level.
func ClampLevel(level ThinkingLevel, modelInfo *registry.ModelInfo, provider string) ThinkingLevel {
	return clampLevel(context.Background(), level, modelInfo, provider)
}

// ClampLevelContext clamps the given level to the nearest supported level while
// tagging debug logs with the request ID from ctx.
func ClampLevelContext(ctx context.Context, level ThinkingLevel, modelInfo *registry.ModelInfo, provider string) ThinkingLevel {
	return clampLevel(ctx, level, modelInfo, provider)
}

func clampLevel(ctx context.Context, level ThinkingLevel, modelInfo *registry.ModelInfo, provider string) ThinkingLevel {
	model := "unknown"
	var supported []string
	if modelInfo != nil {
		if modelInfo.ID != "" {
			model = modelInfo.ID
		}
		if modelInfo.Thinking != nil {
			supported = modelInfo.Thinking.Levels
		}
	}

	if len(supported) == 0 || isLevelSupported(string(level), supported) {
		return level
	}

	pos := levelIndex(string(level))
	if pos == -1 {
		return level
	}
	bestIdx, bestDist := -1, len(standardLevelOrder)+1

	for _, s := range supported {
		if idx := levelIndex(strings.TrimSpace(s)); idx != -1 {
			if dist := abs(pos - idx); dist < bestDist || (dist == bestDist && idx < bestIdx) {
				bestIdx, bestDist = idx, dist
			}
		}
	}

	if bestIdx >= 0 {
		clamped := standardLevelOrder[bestIdx]
		thinkingLogWithFields(ctx, log.Fields{
			"provider":       provider,
			"model":          model,
			"original_value": string(level),
			"clamped_to":     string(clamped),
		}).Debug("thinking: level clamped |")
		return clamped
	}
	return level
}

// clampBudget clamps a budget value to the model's supported range.
func clampBudget(ctx context.Context, value int, modelInfo *registry.ModelInfo, provider string) int {
	model := "unknown"
	support := (*registry.ThinkingSupport)(nil)
	if modelInfo != nil {
		if modelInfo.ID != "" {
			model = modelInfo.ID
		}
		support = modelInfo.Thinking
	}
	if support == nil {
		return value
	}

	// Auto value (-1) passes through without clamping.
	if value == -1 {
		return value
	}

	min, max := support.Min, support.Max
	if value == 0 && !support.ZeroAllowed {
		thinkingLogWithFields(ctx, log.Fields{
			"provider":       provider,
			"model":          model,
			"original_value": value,
			"clamped_to":     min,
			"min":            min,
			"max":            max,
		}).Warn("thinking: budget zero not allowed |")
		return min
	}

	// Some models are level-only and do not define numeric budget ranges.
	if min == 0 && max == 0 {
		return value
	}

	if value < min {
		if value == 0 && support.ZeroAllowed {
			return 0
		}
		logClamp(ctx, provider, model, value, min, min, max)
		return min
	}
	if value > max {
		logClamp(ctx, provider, model, value, max, min, max)
		return max
	}
	return value
}

func isLevelSupported(level string, supported []string) bool {
	for _, s := range supported {
		if strings.EqualFold(level, strings.TrimSpace(s)) {
			return true
		}
	}
	return false
}

func levelIndex(level string) int {
	for i, l := range standardLevelOrder {
		if strings.EqualFold(level, string(l)) {
			return i
		}
	}
	return -1
}

func normalizeLevels(levels []string) []string {
	out := make([]string, len(levels))
	for i, l := range levels {
		out[i] = strings.ToLower(strings.TrimSpace(l))
	}
	return out
}

// isBudgetCapableProvider returns true if the provider supports budget-based thinking.
// These providers may also support level-based thinking (hybrid models).
func isBudgetCapableProvider(provider string) bool {
	switch provider {
	case "gemini", "antigravity", "claude":
		return true
	default:
		return false
	}
}

func isGeminiFamily(provider string) bool {
	switch provider {
	case "gemini", "antigravity":
		return true
	default:
		return false
	}
}

func isOpenAIFamily(provider string) bool {
	switch provider {
	case "openai", "openai-response", "codex":
		return true
	default:
		return false
	}
}

func isKnownProviderFamily(provider string) bool {
	switch provider {
	case "gemini", "antigravity", "claude", "openai", "openai-response", "codex", "kimi", "kimi-ai", "kimi.ai", "kimi.com", "xai", "interactions", "devin":
		return true
	default:
		return false
	}
}

func isSameProviderFamily(from, to string) bool {
	if from == to {
		return true
	}
	return (isGeminiFamily(from) && isGeminiFamily(to)) ||
		(isOpenAIFamily(from) && isOpenAIFamily(to))
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

func logClamp(ctx context.Context, provider, model string, original, clampedTo, min, max int) {
	thinkingLogWithFields(ctx, log.Fields{
		"provider":       provider,
		"model":          model,
		"original_value": original,
		"min":            min,
		"max":            max,
		"clamped_to":     clampedTo,
	}).Debug("thinking: budget clamped |")
}
