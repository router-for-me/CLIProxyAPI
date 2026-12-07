package util

import "strings"

// IsClaudeModel reports whether the model name identifies a Claude/Anthropic model
// (matching Antigravity Hub 2.36.0 InferAPIProviderFromModelName semantics).
func IsClaudeModel(model string) bool {
	trimmed := strings.TrimSpace(model)
	if lastOpen := strings.LastIndexByte(trimmed, '('); lastOpen >= 0 && strings.HasSuffix(trimmed, ")") {
		trimmed = trimmed[:lastOpen]
	}
	base := strings.ToLower(strings.TrimSpace(trimmed))
	if base == "" {
		return false
	}
	if strings.Contains(base, "claude") ||
		strings.HasPrefix(base, "anthropic/") ||
		strings.Contains(base, "/anthropic/") {
		return true
	}
	name := base
	if idx := strings.LastIndexByte(base, '/'); idx >= 0 {
		name = base[idx+1:]
	}
	return strings.HasPrefix(name, "fable-") ||
		strings.HasPrefix(name, "opus-") ||
		strings.HasPrefix(name, "sonnet-") ||
		strings.HasPrefix(name, "haiku-")
}

// IsClaudeThinkingModel checks if the model is a Claude/Anthropic thinking model
// that requires the interleaved-thinking beta header or hint.
func IsClaudeThinkingModel(model string) bool {
	return IsClaudeModel(model) && strings.Contains(strings.ToLower(model), "thinking")
}

// claudeLegacySystemReminderModels lists the official Anthropic model IDs and
// aliases that reject a mid-conversation role=system message. Entries mirror the
// "claude" provider in internal/registry/models/models.json plus Anthropic's own
// bare and "-latest" aliases. Other providers' synthetic IDs do not belong here.
var claudeLegacySystemReminderModels = map[string]struct{}{
	"claude-3-5-haiku-20241022":  {},
	"claude-3-5-haiku-latest":    {},
	"claude-3-7-sonnet-20250219": {},
	"claude-3-7-sonnet-latest":   {},
	"claude-haiku-4-5":           {},
	"claude-haiku-4-5-20251001":  {},
	"claude-opus-4":              {},
	"claude-opus-4-20250514":     {},
	"claude-opus-4-1":            {},
	"claude-opus-4-1-20250805":   {},
	"claude-opus-4-5":            {},
	"claude-opus-4-5-20251101":   {},
	"claude-opus-4-6":            {},
	"claude-opus-4-7":            {},
	"claude-sonnet-4":            {},
	"claude-sonnet-4-20250514":   {},
	"claude-sonnet-4-5":          {},
	"claude-sonnet-4-5-20250929": {},
	"claude-sonnet-4-6":          {},
}

// IsClaudeLegacySystemReminderModel reports whether model is a known Claude
// model that rejects a mid-conversation role=system message. Matching ignores
// case, surrounding whitespace and any provider prefix. Unknown and future IDs
// are not listed, so callers treat them as accepting the turn.
func IsClaudeLegacySystemReminderModel(model string) bool {
	normalized := strings.ToLower(strings.TrimSpace(model))
	if slash := strings.LastIndexByte(normalized, '/'); slash >= 0 {
		normalized = normalized[slash+1:]
	}
	_, legacy := claudeLegacySystemReminderModels[normalized]
	return legacy
}
