package antigravitycatalog

import (
	"slices"
	"strings"
)

// PreferredThinkingLevels defines the deterministic fallback order when resolving
// a base thinking-group model name without an explicit or matched thinking level.
var PreferredThinkingLevels = []string{"medium", "high", "low", "xhigh", "max", "minimal"}

// SelectDefaultThinkingLevel chooses the preferred eligible level from a thinking
// group's level-to-max-output-token map. Only levels with limit > 0 are eligible.
func SelectDefaultThinkingLevel(levels map[string]int, eligible func(level string) bool) string {
	if len(levels) == 0 {
		return ""
	}
	for _, level := range PreferredThinkingLevels {
		if limit, ok := levels[level]; ok && limit > 0 && (eligible == nil || eligible(level)) {
			return level
		}
	}
	remaining := make([]string, 0, len(levels))
	for level, limit := range levels {
		if limit > 0 && (eligible == nil || eligible(level)) {
			remaining = append(remaining, level)
		}
	}
	if len(remaining) == 0 {
		return ""
	}
	slices.Sort(remaining)
	return remaining[0]
}

// OrderThinkingLevels returns levels ordered by PreferredThinkingLevels followed
// by any remaining levels sorted lexicographically.
func OrderThinkingLevels(levels []string) []string {
	if len(levels) <= 1 {
		return slices.Clone(levels)
	}
	present := make(map[string]struct{}, len(levels))
	for _, level := range levels {
		if level != "" {
			present[level] = struct{}{}
		}
	}
	out := make([]string, 0, len(present))
	for _, pref := range PreferredThinkingLevels {
		if _, ok := present[pref]; ok {
			out = append(out, pref)
			delete(present, pref)
		}
	}
	if len(present) > 0 {
		rest := make([]string, 0, len(present))
		for level := range present {
			rest = append(rest, level)
		}
		slices.Sort(rest)
		out = append(out, rest...)
	}
	return out
}

// ValidThinkingSuffix reports whether a catalog suffix consists of ASCII
// alphanumeric segments joined by single hyphens.
func ValidThinkingSuffix(suffix string) bool {
	lastAlnum := false
	for i := range len(suffix) {
		switch ch := suffix[i]; {
		case ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9':
			lastAlnum = true
		case ch == '-' && lastAlnum:
			lastAlnum = false
		default:
			return false
		}
	}
	return lastAlnum
}

// NormalizeThinkingLevelString converts a string Antigravity thinking level
// (e.g. "THINKING_LEVEL_MAX", "MAX", "EXTRA_HIGH", "xhigh", "high") into its
// canonical lowercase form ("minimal", "low", "medium", "high", "xhigh", "max").
func NormalizeThinkingLevelString(raw string) string {
	upper := strings.ToUpper(strings.TrimSpace(raw))
	upper = strings.TrimPrefix(upper, "THINKING_LEVEL_")
	switch upper {
	case "MINIMAL":
		return "minimal"
	case "LOW":
		return "low"
	case "MEDIUM":
		return "medium"
	case "HIGH":
		return "high"
	case "EXTRA_HIGH", "XHIGH":
		return "xhigh"
	case "MAX":
		return "max"
	default:
		return ""
	}
}

// NormalizeThinkingLevelInt converts an Antigravity numeric ThinkingLevel enum
// into its canonical lowercase form.
func NormalizeThinkingLevelInt(v int64) string {
	switch v {
	case 1:
		return "low"
	case 2:
		return "medium"
	case 3:
		return "high"
	case 4:
		return "minimal"
	case 5:
		return "xhigh"
	case 6:
		return "max"
	case 7:
		return "xhigh"
	case 100:
		return "xhigh"
	default:
		return ""
	}
}
