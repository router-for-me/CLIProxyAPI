package common

import (
	"strings"

	"github.com/MoeForge/moego/ojson"
)

// NormalizeResponsesServiceTier returns the canonical service tier shared by
// the Codex and standard Responses request converters, or "" when the value
// is missing, not a string, or unsupported. Matching is case- and
// whitespace-insensitive: "fast" and "priority" both normalize to "priority".
// The Codex-only "ultrafast" tier is intentionally excluded; use
// NormalizeCodexServiceTier when the target accepts it.
func NormalizeResponsesServiceTier(result ojson.Result) string {
	if !result.Exists() || result.Type != ojson.String {
		return ""
	}
	switch strings.ToLower(strings.TrimSpace(result.String())) {
	case "fast", "priority":
		return "priority"
	default:
		return ""
	}
}

// NormalizeCodexServiceTier is NormalizeResponsesServiceTier plus the Codex-only
// "ultrafast" tier, which is preserved verbatim after trimming and lowercasing.
func NormalizeCodexServiceTier(result ojson.Result) string {
	if tier := NormalizeResponsesServiceTier(result); tier != "" {
		return tier
	}
	if result.Exists() && result.Type == ojson.String && strings.ToLower(strings.TrimSpace(result.String())) == "ultrafast" {
		return "ultrafast"
	}
	return ""
}
