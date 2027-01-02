package helps

import (
	"strconv"
	"strings"
	"unicode"

	"github.com/MoeForge/moego/ojson"
)

// claudeContinueTurn answers a trailing assistant turn on models that reject
// prefill, so the partial answer stays in context and the model resumes it.
const claudeContinueTurn = `{"role":"user","content":[{"type":"text","text":"Continue."}]}`

// FinalizeClaudeTrailingAssistantDoc makes a conversation that ends on an
// assistant turn acceptable to Anthropic on every request path (Chat
// Completions, native Messages, Responses, count_tokens):
//
//   - Blank text blocks at the end of the turn are removed. Models that reject
//     assistant prefill (Fable, Opus/Sonnet 4.6+, every 5.x family) also lose
//     dangling thinking blocks there, because no assistant turn may end on one.
//   - Those models then get a "Continue." user turn when visible text is left.
//     Other models keep the prefill without trailing whitespace.
//
// A turn that ends on a tool or server-tool block (for example a pause_turn
// continuation) is left untouched.
func FinalizeClaudeTrailingAssistantDoc(doc *ojson.Doc) {
	if doc == nil {
		return
	}
	model := doc.Get("model").String()
	count := int(doc.Get("messages.#").Int())
	if count == 0 || !isClaudeModelName(model) {
		return
	}
	lastPath := "messages." + strconv.Itoa(count-1)
	last := doc.Get(lastPath)
	if !strings.EqualFold(strings.TrimSpace(last.Get("role").String()), "assistant") {
		return
	}
	rejectsPrefill := ClaudeModelRejectsAssistantPrefill(model)
	content := last.Get("content")

	textPath := lastPath + ".content"
	text := content.String()
	if content.IsArray() {
		parts := content.Array()
		end := len(parts)
		for end > 0 && isDanglingClaudeBlock(parts[end-1], rejectsPrefill) {
			end--
		}
		if end > 0 {
			for i := len(parts) - 1; i >= end; i-- {
				_ = doc.Delete(lastPath + ".content." + strconv.Itoa(i))
			}
			if parts[end-1].Get("type").String() != "text" {
				return
			}
			textPath += "." + strconv.Itoa(end-1) + ".text"
			text = parts[end-1].Get("text").String()
		} else {
			text = ""
		}
	} else if content.Type != ojson.String {
		return
	}

	trimmed := strings.TrimRightFunc(text, unicode.IsSpace)
	switch {
	case trimmed == "" && count == 1:
		_ = doc.SetRaw(lastPath, claudeContinueTurn)
	case trimmed == "":
		_ = doc.Delete(lastPath)
	case rejectsPrefill:
		_ = doc.SetRaw("messages.-1", claudeContinueTurn)
	case trimmed != text:
		_ = doc.Set(textPath, trimmed)
	}
}

func isDanglingClaudeBlock(part ojson.Result, rejectsPrefill bool) bool {
	switch part.Get("type").String() {
	case "text":
		return strings.TrimSpace(part.Get("text").String()) == ""
	case "thinking", "redacted_thinking":
		return rejectsPrefill
	}
	return false
}

func isClaudeModelName(model string) bool {
	name := claudeModelFamilyName(model)
	for _, family := range []string{"fable", "opus", "sonnet", "haiku"} {
		if name == family || strings.HasPrefix(name, family+"-") {
			return true
		}
	}
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(model)), "claude")
}

func claudeModelFamilyName(model string) string {
	normalized := strings.ToLower(strings.TrimSpace(model))
	// Provider namespaces are not part of the model family.
	if index := strings.LastIndexByte(normalized, '/'); index >= 0 {
		normalized = normalized[index+1:]
	}
	return strings.TrimPrefix(normalized, "claude-")
}

// ClaudeModelRejectsAssistantPrefill reports whether a Claude model family
// disallows a trailing assistant message. It mirrors the Responses translator
// check and extends it to Opus 4.6+, which rejects prefill as well.
func ClaudeModelRejectsAssistantPrefill(model string) bool {
	tokens := strings.Split(strings.ReplaceAll(claudeModelFamilyName(model), ".", "-"), "-")
	if tokens[0] == "fable" {
		return true
	}
	if len(tokens) < 2 || (tokens[0] != "opus" && tokens[0] != "sonnet" && tokens[0] != "haiku") {
		return false
	}
	major := claudeModelVersion(tokens[1])
	if major >= 5 {
		return true
	}
	return (tokens[0] == "sonnet" || tokens[0] == "opus") && major == 4 && len(tokens) > 2 && claudeModelVersion(tokens[2]) >= 6
}

func claudeModelVersion(token string) int {
	// Eight-digit snapshot dates must never be treated as versions.
	if token == "" || len(token) >= 8 {
		return -1
	}
	version, errAtoi := strconv.Atoi(token)
	if errAtoi != nil || version < 0 {
		return -1
	}
	return version
}
