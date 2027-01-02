package helps

import (
	"github.com/MoeForge/moego/ojson"
	"github.com/MoeForge/moego/regexp"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

const claudeToolChoiceModelSuffix = `(?:-(high|reasoning))?(?:-[0-9]{8})?(?:\[[^\[\]]+\])?$`

var (
	claude55ForcedToolUseModel = regexp.MustCompile(`^claude-(opus|sonnet)-5-5` + claudeToolChoiceModelSuffix)
	claude56ToolChoiceModel    = regexp.MustCompile(`^claude-(opus|sonnet)-5-6` + claudeToolChoiceModelSuffix)
)

// PreserveClaude56ToolChoice leaves unsupported forced choices and the caller's
// thinking controls intact so the provider can return its validation error.
func PreserveClaude56ToolChoice(provider, model string) bool {
	return provider == "claude" && claude56ToolChoiceModel.MatchString(stripModelProviderPrefix(normalizeModelName(model)))
}

// NormalizeClaudeToolChoice downgrades forced tool use on Claude 5.5 to auto.
// Use the routed upstream model, not the payload model, and run before thinking
// preparation so forced-mode cleanup cannot discard thinking or signed history.
// Delegated providers keep their own tool-choice contract. User payload rules
// must run afterwards and remain authoritative.
func NormalizeClaudeToolChoice(provider, model string, payload []byte) []byte {
	if len(payload) == 0 || provider != "claude" {
		return payload
	}
	doc := ojson.NewDoc(payload)
	if !NormalizeClaudeToolChoiceDoc(provider, model, doc) {
		return payload
	}
	return doc.Bytes()
}

// NormalizeClaudeToolChoiceDoc downgrades forced tool use on Claude 5.5 to auto in place on doc.
func NormalizeClaudeToolChoiceDoc(provider, model string, doc *ojson.Doc) bool {
	if doc == nil || doc.Len() == 0 || provider != "claude" {
		return false
	}
	// Ignore the provider namespace for matching only; the upstream ID stays intact.
	model = stripModelProviderPrefix(normalizeModelName(model))
	if !claude55ForcedToolUseModel.MatchString(model) {
		return false
	}
	switch doc.Get("tool_choice.type").String() {
	case "any", "tool":
		_ = doc.Set("tool_choice.type", "auto")
		_ = util.DeleteJSONDocIfExists(doc, "tool_choice.name")
		return true
	}
	return false
}
