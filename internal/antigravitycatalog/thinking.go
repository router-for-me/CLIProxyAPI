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

var (
	defaultBareGeminiVariantSuffixes = [...]string{"high", "medium", "xhigh", "low", "max", "minimal", "tiered"}
	canonicalThinkingLevelOrder      = [...]string{"minimal", "low", "medium", "high", "xhigh", "max"}
)

// DefaultBareGeminiVariantSuffixes returns the deterministic fallback order used
// to resolve a bare Gemini family ID to a concrete Antigravity model variant
// when no explicit thinking level is requested or matched.
func DefaultBareGeminiVariantSuffixes() []string {
	out := make([]string, len(defaultBareGeminiVariantSuffixes))
	copy(out, defaultBareGeminiVariantSuffixes[:])
	return out
}

// CanonicalThinkingLevelOrder returns the canonical Antigravity thinking levels
// ordered from lowest to highest effort.
func CanonicalThinkingLevelOrder() []string {
	out := make([]string, len(canonicalThinkingLevelOrder))
	copy(out, canonicalThinkingLevelOrder[:])
	return out
}

// BareGeminiVariantPriority returns the preference rank of a bare Gemini variant
// suffix (lower is higher priority), or -1 if suffix is not a supported variant.
func BareGeminiVariantPriority(suffix string) int {
	norm := strings.ToLower(strings.TrimSpace(suffix))
	for i, candidate := range defaultBareGeminiVariantSuffixes {
		if norm == candidate {
			return i
		}
	}
	return -1
}

// BareGeminiFamilyID extracts the bare Gemini family ID and variant suffix from
// a suffixed Antigravity Gemini model ID (for example "gemini-4-neon-high" ->
// ("gemini-4-neon", "high", true), "gemini-3.8-flash-tiered" ->
// ("gemini-3.8-flash", "tiered", true)).
func BareGeminiFamilyID(modelID string) (family, variant string, ok bool) {
	norm := strings.ToLower(strings.TrimSpace(modelID))
	if !strings.HasPrefix(norm, "gemini-") {
		return "", "", false
	}
	sep := strings.LastIndexByte(norm, '-')
	if sep <= len("gemini-") || sep >= len(norm)-1 {
		return "", "", false
	}
	stem := norm[:sep]
	suffix := norm[sep+1:]
	if strings.HasSuffix(stem, "-tiered") {
		return "", "", false
	}
	if suffix == "tiered" || NormalizeThinkingLevelString(suffix) == suffix {
		return stem, suffix, true
	}
	return "", "", false
}

// IsBareGeminiFamilyID reports whether modelID is a candidate bare Gemini family
// ID (such as "gemini-4-neon" or "gemini-3.8-flash") rather than a suffixed
// thinking or tiered variant.
func IsBareGeminiFamilyID(modelID string) bool {
	norm := strings.ToLower(strings.TrimSpace(modelID))
	if !strings.HasPrefix(norm, "gemini-") || len(norm) <= len("gemini-") {
		return false
	}
	if sep := strings.LastIndexByte(norm, '-'); sep > len("gemini-") && sep < len(norm)-1 {
		suffix := norm[sep+1:]
		if suffix == "tiered" || NormalizeThinkingLevelString(suffix) == suffix {
			return false
		}
	}
	return true
}
