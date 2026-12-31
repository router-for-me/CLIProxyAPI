package common

import (
	"strings"

	"github.com/MoeForge/moego/ojson"
)

// InteractionsToolChoice is the canonical representation of the official Google
// Interactions API ToolChoiceConfig:
//   - ToolChoiceType string: "auto" | "any" | "none" | "validated"
//   - AllowedTools object: {"allowed_tools": {"mode": ..., "tools": [...]}}
type InteractionsToolChoice struct {
	Mode         string
	AllowedTools []string
	HasWhitelist bool
}

// ToolChoiceTransformOutcome controls how a transformed tool reference is handled.
type ToolChoiceTransformOutcome int

const (
	// ToolChoiceKeep keeps the mapped tool name in the tool choice.
	ToolChoiceKeep ToolChoiceTransformOutcome = iota
	// ToolChoiceOmit drops the tool because it was stripped by provider-specific
	// tool filtering (e.g. Devin); omitting all targeted tools omits tool_choice.
	ToolChoiceOmit
	// ToolChoiceReject drops the tool because it does not match any winning
	// declared tool identity; rejecting all targeted tools fails closed to "none".
	ToolChoiceReject
)

// NormalizeInteractionsToolChoiceMode normalizes Interactions/OpenAI/Claude
// tool-choice mode strings into official Google Interactions ToolChoiceType
// values ("auto", "any", "none", "validated"). Empty input returns ("", true)
// so callers can distinguish omitted modes from unknown ones ("", false).
func NormalizeInteractionsToolChoiceMode(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return "", true
	case "auto":
		return "auto", true
	case "any", "required":
		return "any", true
	case "none":
		return "none", true
	case "validated":
		return "validated", true
	default:
		return "", false
	}
}

// IsInteractionsBuiltinToolName reports whether name matches an Interactions
// built-in tool type rather than a user-declared function tool.
func IsInteractionsBuiltinToolName(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "google_search", "web_search", "url_context", "code_execution", "google_maps", "file_search", "computer_use", "mcp_server":
		return true
	default:
		return false
	}
}

// IsOpenAIResponsesHostedToolType reports whether toolType identifies a native
// OpenAI Responses / Codex hosted tool rather than a Google-only Interactions
// built-in or user-declared function.
func IsOpenAIResponsesHostedToolType(toolType string) bool {
	normalized := strings.ToLower(strings.TrimSpace(toolType))
	if normalized == "" {
		return false
	}
	if strings.HasPrefix(normalized, "web_search_preview") {
		return true
	}
	switch normalized {
	case "web_search", "file_search", "code_interpreter", "computer_use", "computer_use_preview", "image_generation", "mcp", "tool_search", "local_shell", "shell", "apply_patch":
		return true
	default:
		return false
	}
}

// FindInteractionsToolChoice locates tool_choice on an Interactions request,
// preferring the official generation_config.tool_choice location with camelCase
// and top-level compatibility fallbacks.
func FindInteractionsToolChoice(root ojson.Result) ojson.Result {
	for _, path := range []string{
		"generation_config.tool_choice",
		"generation_config.toolChoice",
		"generationConfig.tool_choice",
		"generationConfig.toolChoice",
		"tool_choice",
		"toolChoice",
	} {
		if value := root.Get(path); value.Exists() && value.Type != ojson.Null {
			return value
		}
	}
	return ojson.Result{}
}

// MapAllowedTools returns a copy of tc with every AllowedTools entry mapped
// through fn, dropping empty entries and preserving first-seen deduplicated order.
func (tc InteractionsToolChoice) MapAllowedTools(fn func(string) string) InteractionsToolChoice {
	if fn == nil || len(tc.AllowedTools) == 0 {
		return tc
	}
	mapped := make([]string, 0, len(tc.AllowedTools))
	seen := make(map[string]struct{}, len(tc.AllowedTools))
	for _, name := range tc.AllowedTools {
		next := fn(name)
		if strings.TrimSpace(next) == "" {
			continue
		}
		if _, exists := seen[next]; exists {
			continue
		}
		seen[next] = struct{}{}
		mapped = append(mapped, next)
	}
	tc.AllowedTools = mapped
	return tc
}

// ParseInteractionsToolChoice parses both official Interactions ToolChoiceConfig
// and legacy OpenAI/Claude/hosted-tool tool_choice shapes into a canonical
// InteractionsToolChoice.
func ParseInteractionsToolChoice(toolChoice ojson.Result) (InteractionsToolChoice, bool) {
	return ParseOpenAIToolChoiceToInteractionsWithOutcome(toolChoice, nil)
}

// ParseOpenAIToolChoiceToInteractions parses OpenAI Chat, OpenAI Responses,
// Claude, or official Interactions tool_choice values into canonical
// InteractionsToolChoice. Returning keep=false drops the tool with
// ToolChoiceOmit semantics.
func ParseOpenAIToolChoiceToInteractions(toolChoice ojson.Result, transform func(ns, name string) (string, bool)) (InteractionsToolChoice, bool) {
	if transform == nil {
		return ParseOpenAIToolChoiceToInteractionsWithOutcome(toolChoice, nil)
	}
	return ParseOpenAIToolChoiceToInteractionsWithOutcome(toolChoice, func(_, ns, name string) (string, ToolChoiceTransformOutcome) {
		mapped, keep := transform(ns, name)
		if !keep {
			return "", ToolChoiceOmit
		}
		return mapped, ToolChoiceKeep
	})
}

// ParseOpenAIToolChoiceToInteractionsWithOutcome parses OpenAI/Claude/Interactions
// tool_choice values while distinguishing provider-stripped tools (ToolChoiceOmit)
// from identity-mismatched declarations (ToolChoiceReject -> fail closed to "none").
func ParseOpenAIToolChoiceToInteractionsWithOutcome(toolChoice ojson.Result, transform func(toolType, ns, name string) (string, ToolChoiceTransformOutcome)) (InteractionsToolChoice, bool) {
	if !toolChoice.Exists() || toolChoice.Type == ojson.Null {
		return InteractionsToolChoice{}, false
	}
	if toolChoice.Type == ojson.String {
		mode, ok := NormalizeInteractionsToolChoiceMode(toolChoice.String())
		if !ok || mode == "" {
			return InteractionsToolChoice{}, false
		}
		return InteractionsToolChoice{Mode: mode}, true
	}
	if !toolChoice.IsObject() {
		return InteractionsToolChoice{}, false
	}

	applyTransform := func(toolType, ns, name string) (string, ToolChoiceTransformOutcome) {
		toolType = strings.ToLower(strings.TrimSpace(toolType))
		ns = strings.TrimSpace(ns)
		if strings.TrimSpace(name) == "" {
			return "", ToolChoiceReject
		}
		if transform != nil {
			mapped, outcome := transform(toolType, ns, name)
			if outcome != ToolChoiceKeep || strings.TrimSpace(mapped) == "" {
				if outcome == ToolChoiceKeep {
					return "", ToolChoiceReject
				}
				return "", outcome
			}
			return mapped, ToolChoiceKeep
		}
		return name, ToolChoiceKeep
	}

	toolType := strings.ToLower(strings.TrimSpace(toolChoice.Get("type").String()))
	nestedAllowed := firstExistingResult(toolChoice.Get("allowed_tools"), toolChoice.Get("allowedTools"))
	if (nestedAllowed.Exists() && nestedAllowed.IsObject()) || toolType == "allowed_tools" {
		container := toolChoice
		if nestedAllowed.Exists() && nestedAllowed.IsObject() {
			container = nestedAllowed
		}
		mode := ""
		if modeRes := container.Get("mode"); modeRes.Exists() && modeRes.Type != ojson.Null {
			if modeRes.Type != ojson.String {
				return InteractionsToolChoice{}, false
			}
			var ok bool
			mode, ok = NormalizeInteractionsToolChoiceMode(modeRes.String())
			if !ok {
				return InteractionsToolChoice{}, false
			}
		}

		toolsRes := container.Get("tools")
		hasToolsArray := toolsRes.Exists() && toolsRes.IsArray()
		var allowed []string
		seen := make(map[string]struct{})
		omittedAny := false
		rejectedAny := false
		if hasToolsArray {
			toolsRes.ForEach(func(_, entry ojson.Result) bool {
				entryType, ns, name := extractToolChoiceRef(entry)
				if name == "" {
					rejectedAny = true
					return true
				}
				mapped, outcome := applyTransform(entryType, ns, name)
				switch outcome {
				case ToolChoiceOmit:
					omittedAny = true
					return true
				case ToolChoiceReject:
					rejectedAny = true
					return true
				}
				if _, exists := seen[mapped]; exists {
					return true
				}
				seen[mapped] = struct{}{}
				allowed = append(allowed, mapped)
				return true
			})
		}

		if mode == "none" {
			return InteractionsToolChoice{Mode: "none"}, true
		}
		if len(allowed) > 0 {
			if mode == "" {
				mode = "auto"
			}
			return InteractionsToolChoice{
				Mode:         mode,
				AllowedTools: allowed,
				HasWhitelist: true,
			}, true
		}
		if rejectedAny {
			return InteractionsToolChoice{Mode: "none", HasWhitelist: true}, true
		}
		if omittedAny {
			return InteractionsToolChoice{}, false
		}
		if hasToolsArray {
			return InteractionsToolChoice{Mode: "none", HasWhitelist: true}, true
		}
		if mode != "" {
			return InteractionsToolChoice{Mode: mode}, true
		}
		return InteractionsToolChoice{}, false
	}

	switch toolType {
	case "none":
		return InteractionsToolChoice{Mode: "none"}, true
	case "auto":
		return InteractionsToolChoice{Mode: "auto"}, true
	case "any", "required":
		return InteractionsToolChoice{Mode: "any"}, true
	case "validated":
		return InteractionsToolChoice{Mode: "validated"}, true
	case "function", "tool", "custom":
		entryType, ns, name := extractToolChoiceRef(toolChoice)
		if name == "" {
			return InteractionsToolChoice{}, false
		}
		mapped, outcome := applyTransform(entryType, ns, name)
		switch outcome {
		case ToolChoiceOmit:
			return InteractionsToolChoice{}, false
		case ToolChoiceReject:
			return InteractionsToolChoice{Mode: "none", HasWhitelist: true}, true
		}
		return InteractionsToolChoice{
			Mode:         "any",
			AllowedTools: []string{mapped},
			HasWhitelist: true,
		}, true
	default:
		if IsOpenAIResponsesHostedToolType(toolType) || IsInteractionsBuiltinToolName(toolType) {
			mapped, outcome := applyTransform(toolType, "", toolType)
			switch outcome {
			case ToolChoiceOmit:
				return InteractionsToolChoice{}, false
			case ToolChoiceReject:
				return InteractionsToolChoice{Mode: "none", HasWhitelist: true}, true
			}
			return InteractionsToolChoice{
				Mode:         "any",
				AllowedTools: []string{mapped},
				HasWhitelist: true,
			}, true
		}
		return InteractionsToolChoice{}, false
	}
}

func extractToolChoiceRef(entry ojson.Result) (entryType string, ns string, name string) {
	if entry.Type == ojson.String {
		if strings.TrimSpace(entry.String()) == "" {
			return "", "", ""
		}
		return "", "", entry.String()
	}
	if !entry.IsObject() {
		return "", "", ""
	}
	entryType = strings.ToLower(strings.TrimSpace(entry.Get("type").String()))
	name = firstNonEmptyString(
		entry.Get("function.name"),
		entry.Get("name"),
		entry.Get("custom.name"),
	)
	ns = strings.TrimSpace(firstNonEmptyString(
		entry.Get("namespace"),
		entry.Get("function.namespace"),
		entry.Get("custom.namespace"),
	))
	if name == "" && entryType != "" && entryType != "function" && entryType != "custom" && entryType != "tool" {
		if IsOpenAIResponsesHostedToolType(entryType) || IsInteractionsBuiltinToolName(entryType) {
			name = entryType
		}
	}
	return entryType, ns, name
}

func firstExistingResult(values ...ojson.Result) ojson.Result {
	for _, value := range values {
		if value.Exists() && value.Type != ojson.Null {
			return value
		}
	}
	return ojson.Result{}
}

func firstNonEmptyString(values ...ojson.Result) string {
	for _, value := range values {
		if value.Type == ojson.String && strings.TrimSpace(value.String()) != "" {
			return value.String()
		}
	}
	return ""
}

// SetInteractionsToolChoiceDoc writes an official Google Interactions
// ToolChoiceConfig value at path on outDoc.
func SetInteractionsToolChoiceDoc(outDoc *ojson.Doc, path string, tc InteractionsToolChoice) bool {
	if outDoc == nil || path == "" {
		return false
	}
	if tc.Mode == "none" {
		_ = outDoc.Set(path, "none")
		return true
	}
	if len(tc.AllowedTools) > 0 {
		mode := tc.Mode
		if mode == "" {
			mode = "auto"
		}
		choiceDoc := ojson.NewDocString(`{"allowed_tools":{"mode":"","tools":[]}}`)
		_ = choiceDoc.Set("allowed_tools.mode", mode)
		_ = choiceDoc.Set("allowed_tools.tools", tc.AllowedTools)
		_ = outDoc.SetRawBytes(path, choiceDoc.Bytes())
		return true
	}
	if tc.HasWhitelist {
		_ = outDoc.Set(path, "none")
		return true
	}
	switch tc.Mode {
	case "auto", "any", "validated":
		_ = outDoc.Set(path, tc.Mode)
		return true
	default:
		return false
	}
}

// SetOpenAIChatToolChoiceDoc writes an official OpenAI Chat Completions
// tool_choice value onto outDoc from a canonical InteractionsToolChoice.
func SetOpenAIChatToolChoiceDoc(outDoc *ojson.Doc, tc InteractionsToolChoice) bool {
	if outDoc == nil {
		return false
	}
	if tc.Mode == "none" || (tc.HasWhitelist && len(tc.AllowedTools) == 0) {
		_ = outDoc.Set("tool_choice", "none")
		return true
	}
	if len(tc.AllowedTools) == 0 {
		switch tc.Mode {
		case "any":
			_ = outDoc.Set("tool_choice", "required")
			return true
		case "auto", "validated":
			_ = outDoc.Set("tool_choice", "auto")
			return true
		default:
			return false
		}
	}
	if tc.Mode == "any" && len(tc.AllowedTools) == 1 {
		choiceDoc := ojson.NewDocString(`{"type":"function","function":{"name":""}}`)
		_ = choiceDoc.Set("function.name", tc.AllowedTools[0])
		_ = outDoc.SetRawBytes("tool_choice", choiceDoc.Bytes())
		return true
	}
	openAIMode := "auto"
	if tc.Mode == "any" {
		openAIMode = "required"
	}
	items := make([][]byte, 0, len(tc.AllowedTools))
	for _, name := range tc.AllowedTools {
		itemDoc := ojson.NewDocString(`{"type":"function","function":{"name":""}}`)
		_ = itemDoc.Set("function.name", name)
		items = append(items, itemDoc.Bytes())
	}
	choiceDoc := ojson.NewDocString(`{"type":"allowed_tools","allowed_tools":{"mode":"","tools":[]}}`)
	_ = choiceDoc.Set("allowed_tools.mode", openAIMode)
	SetRawArrayItemsDoc(choiceDoc, "allowed_tools.tools", items)
	_ = outDoc.SetRawBytes("tool_choice", choiceDoc.Bytes())
	return true
}

// SetOpenAIResponsesToolChoiceDoc writes an official OpenAI Responses / Codex
// tool_choice value onto outDoc from a canonical InteractionsToolChoice.
func SetOpenAIResponsesToolChoiceDoc(outDoc *ojson.Doc, tc InteractionsToolChoice) bool {
	return SetOpenAIResponsesToolChoiceWithHostedDoc(outDoc, tc, nil)
}

// SetOpenAIResponsesToolChoiceWithHostedDoc writes an official OpenAI Responses
// / Codex tool_choice value onto outDoc. Entries where isHosted(name) returns
// true are emitted as native hosted-tool selectors ({"type": name}) instead of
// {"type":"function","name": name}.
func SetOpenAIResponsesToolChoiceWithHostedDoc(outDoc *ojson.Doc, tc InteractionsToolChoice, isHosted func(string) bool) bool {
	if outDoc == nil {
		return false
	}
	if tc.Mode == "none" || (tc.HasWhitelist && len(tc.AllowedTools) == 0) {
		_ = outDoc.Set("tool_choice", "none")
		return true
	}
	if len(tc.AllowedTools) == 0 {
		switch tc.Mode {
		case "any":
			_ = outDoc.Set("tool_choice", "required")
			return true
		case "auto", "validated":
			_ = outDoc.Set("tool_choice", "auto")
			return true
		default:
			return false
		}
	}
	buildToolRef := func(name string) []byte {
		if isHosted != nil && isHosted(name) {
			refDoc := ojson.NewDocString(`{"type":""}`)
			_ = refDoc.Set("type", name)
			return refDoc.Bytes()
		}
		refDoc := ojson.NewDocString(`{"type":"function","name":""}`)
		_ = refDoc.Set("name", name)
		return refDoc.Bytes()
	}
	if tc.Mode == "any" && len(tc.AllowedTools) == 1 {
		_ = outDoc.SetRawBytes("tool_choice", buildToolRef(tc.AllowedTools[0]))
		return true
	}
	openAIMode := "auto"
	if tc.Mode == "any" {
		openAIMode = "required"
	}
	items := make([][]byte, 0, len(tc.AllowedTools))
	for _, name := range tc.AllowedTools {
		items = append(items, buildToolRef(name))
	}
	choiceDoc := ojson.NewDocString(`{"type":"allowed_tools","mode":"","tools":[]}`)
	_ = choiceDoc.Set("mode", openAIMode)
	SetRawArrayItemsDoc(choiceDoc, "tools", items)
	_ = outDoc.SetRawBytes("tool_choice", choiceDoc.Bytes())
	return true
}
