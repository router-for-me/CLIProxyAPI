package modelconfig

import (
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
)

// ResolveModelInfo returns a private capability snapshot for a configured model.
// Static capabilities come from the suffix-free upstream name, while explicit
// configuration takes precedence.
func ResolveModelInfo(name, modelType string, support *registry.ThinkingSupport) *registry.ModelInfo {
	trimmedName := strings.TrimSpace(name)
	baseName := strings.TrimSpace(thinking.ParseSuffix(trimmedName).ModelName)
	modelType = strings.TrimSpace(modelType)
	info := registry.LookupStaticModelInfo(baseName)
	// Claude API keys may qualify a native model with the Anthropic namespace.
	// Prefer an exact catalog entry and keep the configured upstream ID below.
	if info == nil && strings.EqualFold(modelType, "claude") {
		if nativeID, ok := strings.CutPrefix(strings.ToLower(baseName), "anthropic/"); ok && strings.HasPrefix(nativeID, "claude-") {
			info = registry.LookupStaticModelInfoByChannel(nativeID, "claude")
		}
	}
	if info == nil {
		info = &registry.ModelInfo{}
	}
	info.ID = trimmedName
	info.Type = modelType
	// An endpoint belongs to its provider even when several providers use the same model ID.
	route := registry.LookupStaticModelInfoByChannel(baseName, info.Type)
	info.SupportsDecisions = route != nil && route.SupportsDecisions
	info.SupportConfigurationUpdate = route != nil && route.SupportConfigurationUpdate
	if support != nil {
		normalized := NormalizeThinkingSupport(support)
		// Configured levels replace the catalog entry, but the way a known model
		// turns thinking off is an upstream API fact, not a level choice.
		if normalized.DisableType == "" && info.Thinking != nil {
			normalized.DisableType = info.Thinking.DisableType
		}
		info.Thinking = normalized
	}
	info.UserDefined = false
	return info
}

// NormalizeThinkingSupport clones and normalizes configured reasoning levels and modes.
func NormalizeThinkingSupport(raw *registry.ThinkingSupport) *registry.ThinkingSupport {
	if raw == nil {
		return nil
	}
	normalized := *raw
	normalized.Levels = nil
	seen := make(map[string]struct{}, len(raw.Levels))
	for _, value := range raw.Levels {
		level := strings.ToLower(strings.TrimSpace(value))
		if level == "" {
			continue
		}
		switch level {
		case "none":
			normalized.ZeroAllowed = true
		case "auto":
			normalized.DynamicAllowed = true
		}
		if _, exists := seen[level]; exists {
			continue
		}
		seen[level] = struct{}{}
		normalized.Levels = append(normalized.Levels, level)
	}
	normalized.Modes = nil
	clear(seen)
	for _, value := range raw.Modes {
		mode := strings.ToLower(strings.TrimSpace(value))
		if _, exists := seen[mode]; mode != "" && !exists {
			seen[mode] = struct{}{}
			normalized.Modes = append(normalized.Modes, mode)
		}
	}
	return &normalized
}
