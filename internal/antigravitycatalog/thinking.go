package antigravitycatalog

import "strings"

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
