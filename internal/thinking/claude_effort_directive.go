package thinking

import (
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
)

// ClaudeEffortDirective returns the effort of the last Claude mid-conversation
// effort directive in body, lowercased, or "" when there is none or the
// request turns thinking off (thinking.type "disabled" or "between_tools").
//
// A directive is a role=system message carrying output_config.effort
// (mid-conversation-output-config beta). It sets the effort for every later
// reply, so the last one is the effort of the current turn. Clients that send
// directives keep the top-level output_config.effort fixed for prompt caching,
// which makes that value a placeholder rather than the requested effort.
func ClaudeEffortDirective(body []byte) string {
	if len(body) == 0 || !ojson.ValidBytes(body) {
		return ""
	}
	switch strings.ToLower(strings.TrimSpace(ojson.GetBytesNoCopy(body, "thinking.type").String())) {
	case "disabled", "between_tools":
		return ""
	}
	messages := ojson.GetBytesNoCopy(body, "messages")
	if !messages.IsArray() {
		return ""
	}
	var effort string
	messages.ForEach(func(_, message ojson.Result) bool {
		if !strings.EqualFold(strings.TrimSpace(message.Get("role").String()), "system") {
			return true
		}
		value := message.Get("output_config.effort")
		if value.Type == ojson.String {
			if normalized := strings.ToLower(strings.TrimSpace(value.String())); normalized != "" {
				effort = normalized
			}
		}
		return true
	})
	return effort
}

func extractClaudeEffortDirectiveConfig(body []byte) ThinkingConfig {
	switch effort := ClaudeEffortDirective(body); effort {
	case "":
		return ThinkingConfig{}
	case "none":
		return ThinkingConfig{Mode: ModeNone, Budget: 0}
	case "auto":
		return ThinkingConfig{Mode: ModeAuto, Budget: -1}
	default:
		return ThinkingConfig{Mode: ModeLevel, Level: ThinkingLevel(effort)}
	}
}

// clearClaudeEffortDirectivesDoc removes mid-conversation output_config.effort
// directives from role=system messages so an explicit top-level override becomes
// the single source of truth.
//
// Clients switch effort mid-conversation with a bare role=system message whose
// content is empty and whose output_config holds only effort. Deleting just
// output_config.effort leaves an empty system message that Anthropic rejects
// with "system content must contain at least one block", so bare directives are
// deleted whole. Messages with content or additional output_config keys are
// preserved with only output_config.effort removed (and output_config deleted
// if empty).
func clearClaudeEffortDirectivesDoc(doc *ojson.Doc) bool {
	if doc == nil {
		return false
	}
	messages := doc.Get("messages")
	if !messages.IsArray() {
		return false
	}
	// Capture items before deleting elements opens the messages container.
	items := messages.Array()
	modified := false
	for idx := len(items) - 1; idx >= 0; idx-- {
		message := items[idx]
		if !strings.EqualFold(strings.TrimSpace(message.Get("role").String()), "system") {
			continue
		}
		if !message.Get("output_config.effort").Exists() {
			continue
		}
		prefix := "messages." + strconv.Itoa(idx)
		oc := message.Get("output_config")
		if isEmptyClaudeMessageContent(message.Get("content")) && oc.IsObject() && len(oc.Map()) == 1 {
			if errDelete := doc.Delete(prefix); errDelete == nil {
				modified = true
			}
			continue
		}
		if errDelete := doc.Delete(prefix + ".output_config.effort"); errDelete == nil {
			modified = true
		}
		if remaining := doc.Get(prefix + ".output_config"); remaining.Exists() && remaining.IsObject() && len(remaining.Map()) == 0 {
			_ = doc.Delete(prefix + ".output_config")
		}
	}
	return modified
}

func isEmptyClaudeMessageContent(content ojson.Result) bool {
	if !content.Exists() || content.Type == ojson.Null {
		return true
	}
	if content.IsArray() {
		return len(content.Array()) == 0
	}
	return content.Type == ojson.String && content.String() == ""
}
