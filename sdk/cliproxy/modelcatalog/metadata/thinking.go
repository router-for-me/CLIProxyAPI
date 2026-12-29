package metadata

import "strings"

// NormalizeThinkingSupport clones and normalizes configured reasoning levels and modes.
func NormalizeThinkingSupport(raw *ThinkingSupport) *ThinkingSupport {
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
