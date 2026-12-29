package thinking

import (
	"context"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

func isResponsesFormat(format string) bool {
	return format == "codex" || format == "openai-response"
}

// extractConfigurationUpdateConfig returns the last nonempty Responses effort update.
func extractConfigurationUpdateConfig(body []byte) ThinkingConfig {
	if len(body) == 0 || !ojson.ValidBytes(body) {
		return ThinkingConfig{}
	}
	return extractConfigurationUpdateConfigFromInput(ojson.GetBytesNoCopy(body, "input"))
}

func extractConfigurationUpdateConfigDoc(doc *ojson.Doc, docValid bool) ThinkingConfig {
	return extractConfigurationUpdateConfigDocWithItems(doc, docValid, nil)
}

func extractConfigurationUpdateConfigDocWithItems(doc *ojson.Doc, docValid bool, inputItems []ojson.Result) ThinkingConfig {
	if doc == nil || !docValid {
		return ThinkingConfig{}
	}
	if inputItems != nil {
		return extractConfigurationUpdateConfigFromItems(inputItems)
	}
	return extractConfigurationUpdateConfigFromInput(doc.Get("input"))
}

func extractConfigurationUpdateConfigFromInput(input ojson.Result) ThinkingConfig {
	if !input.IsArray() {
		return ThinkingConfig{}
	}

	var effort string
	input.ForEach(func(_, item ojson.Result) bool {
		if item.Get("type").String() == "configuration_update" {
			value := item.Get("reasoning.effort")
			if value.Type == ojson.String {
				if normalized := strings.ToLower(strings.TrimSpace(value.String())); normalized != "" {
					effort = normalized
				}
			}
		}
		return true
	})
	return thinkingConfigFromUpdateEffort(effort)
}

func extractConfigurationUpdateConfigFromItems(items []ojson.Result) ThinkingConfig {
	var effort string
	for _, item := range items {
		if item.Get("type").String() == "configuration_update" {
			value := item.Get("reasoning.effort")
			if value.Type == ojson.String {
				if normalized := strings.ToLower(strings.TrimSpace(value.String())); normalized != "" {
					effort = normalized
				}
			}
		}
	}
	return thinkingConfigFromUpdateEffort(effort)
}

func extractResponsesUsageItemEffort(item ojson.Result) string {
	if value := item.Get("reasoning.effort"); value.Type == ojson.String {
		if normalized := strings.ToLower(strings.TrimSpace(value.String())); normalized != "" {
			return normalized
		}
	}
	if dl := item.Get("reasoning.experimental.persistent.deadline"); dl.Type == ojson.String {
		if strings.TrimSpace(dl.String()) != "" {
			return "persistent"
		}
	}
	return ""
}

func extractResponsesUsageUpdateConfig(body []byte) ThinkingConfig {
	if len(body) == 0 || !ojson.ValidBytes(body) {
		return ThinkingConfig{}
	}
	return extractResponsesUsageUpdateConfigFromInput(ojson.GetBytesNoCopy(body, "input"))
}

func extractResponsesUsageUpdateConfigFromInput(input ojson.Result) ThinkingConfig {
	if !input.IsArray() {
		return ThinkingConfig{}
	}
	var effort string
	input.ForEach(func(_, item ojson.Result) bool {
		if item.Get("type").String() == "configuration_update" {
			if next := extractResponsesUsageItemEffort(item); next != "" {
				effort = next
			}
		}
		return true
	})
	return thinkingConfigFromUpdateEffort(effort)
}

func extractResponsesUsageUpdateConfigFromItems(items []ojson.Result) ThinkingConfig {
	var effort string
	for _, item := range items {
		if item.Get("type").String() == "configuration_update" {
			if next := extractResponsesUsageItemEffort(item); next != "" {
				effort = next
			}
		}
	}
	return thinkingConfigFromUpdateEffort(effort)
}

func thinkingConfigFromUpdateEffort(effort string) ThinkingConfig {
	switch effort {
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

// normalizeNativeResponsesEffortDoc validates each effort without collapsing the
// baseline or update timeline. A valid model suffix replaces the baseline later.
func normalizeNativeResponsesEffortDoc(doc *ojson.Doc, docValid bool, modelInfo *registry.ModelInfo, applier ProviderApplier, fromFormat, toFormat string, skipBaseline bool) (bool, error) {
	_, modified, err := normalizeNativeResponsesEffortDocWithItems(context.Background(), doc, docValid, nil, modelInfo, applier, fromFormat, toFormat, skipBaseline)
	return modified, err
}

func normalizeNativeResponsesEffortDocWithItems(ctx context.Context, doc *ojson.Doc, docValid bool, inputItems []ojson.Result, modelInfo *registry.ModelInfo, applier ProviderApplier, fromFormat, toFormat string, skipBaseline bool) ([]ojson.Result, bool, error) {
	if doc == nil || !docValid || IsUserDefinedModel(modelInfo) || modelInfo.Thinking == nil || len(modelInfo.Thinking.Levels) == 0 {
		return inputItems, false, nil
	}

	type effortTarget struct {
		path     string
		inputIdx int
	}
	var targets []effortTarget
	var fallbackInput ojson.Result
	if !skipBaseline {
		targets = append(targets, effortTarget{path: "reasoning.effort", inputIdx: -1})
	}
	if inputItems != nil {
		for idx, item := range inputItems {
			if item.Get("type").String() == "configuration_update" {
				targets = append(targets, effortTarget{
					path:     "input." + strconv.Itoa(idx) + ".reasoning.effort",
					inputIdx: idx,
				})
			}
		}
	} else if input := doc.Get("input"); input.IsArray() {
		fallbackInput = input
		input.ForEach(func(index, item ojson.Result) bool {
			if item.Get("type").String() == "configuration_update" {
				idx := int(index.Int())
				targets = append(targets, effortTarget{
					path:     "input." + strconv.FormatInt(index.Int(), 10) + ".reasoning.effort",
					inputIdx: idx,
				})
			}
			return true
		})
	}

	modified := false
	for _, target := range targets {
		effort := doc.Get(target.path)
		if effort.Type != ojson.String || strings.TrimSpace(effort.String()) == "" || HasLevel(modelInfo.Thinking.Levels, effort.String()) {
			continue
		}
		config := ThinkingConfig{Mode: ModeLevel, Level: ThinkingLevel(strings.ToLower(strings.TrimSpace(effort.String())))}
		validated, errValidate := validateConfig(ctx, config, modelInfo, fromFormat, toFormat, false)
		if errValidate != nil {
			return inputItems, modified, errValidate
		}

		// Use the provider's output rules, including ModeNone with a minimum Level.
		normalized := ojson.NewDocString("{}")
		normalizedValid := true
		if _, errApply := invokeProviderApplierOnDoc(applier, normalized, &normalizedValid, *validated, modelInfo); errApply != nil {
			return inputItems, modified, errApply
		}
		value := normalized.Get("reasoning.effort")
		if value.Type == ojson.String && value.String() != effort.String() {
			if inputItems == nil && target.inputIdx >= 0 && fallbackInput.IsArray() {
				inputItems = fallbackInput.Array()
			}
			if errSet := doc.Set(target.path, value.String()); errSet != nil {
				return inputItems, modified, errSet
			}
			if inputItems != nil && target.inputIdx >= 0 && target.inputIdx < len(inputItems) {
				inputItems[target.inputIdx] = doc.Get("input." + strconv.Itoa(target.inputIdx))
			}
			modified = true
		}
	}
	return inputItems, modified, nil
}

// CollapseConfigurationUpdates removes every configuration_update input item.
// Unless keepTopLevelEffort is true, the last nonempty update effort is also
// promoted into the top-level reasoning.effort. Targets that reject
// configuration_update items entirely (for example Sign in with ChatGPT
// subscriptions) use it to degrade to the classic request-level effort,
// accepting the resulting prompt-cache loss. Keep the top-level effort when
// an explicit model thinking suffix already resolved the operator's override
// into it. A body without array input or without any configuration_update
// item is returned unchanged, and the top-level effort is only touched when
// an update carries a usable effort.
func CollapseConfigurationUpdates(body []byte, keepTopLevelEffort ...bool) []byte {
	if len(body) == 0 || !ojson.ValidBytes(body) {
		return body
	}
	doc := ojson.NewDoc(body)
	if !collapseConfigurationUpdatesDoc(doc, true, keepTopLevelEffort...) {
		return body
	}
	return doc.Bytes()
}

// CollapseConfigurationUpdatesDoc removes every configuration_update input item
// on doc and optionally promotes the last nonempty update effort to reasoning.effort.
func CollapseConfigurationUpdatesDoc(doc *ojson.Doc, keepTopLevelEffort ...bool) {
	_, _ = collapseConfigurationUpdatesDocWithItems(doc, true, nil, keepTopLevelEffort...)
}

// CollapseConfigurationUpdatesDocWithItems behaves like CollapseConfigurationUpdatesDoc
// while reusing a caller-supplied input items slice to avoid re-materializing doc's input array.
func CollapseConfigurationUpdatesDocWithItems(doc *ojson.Doc, inputItems []ojson.Result, keepTopLevelEffort ...bool) []ojson.Result {
	updatedItems, _ := collapseConfigurationUpdatesDocWithItems(doc, true, inputItems, keepTopLevelEffort...)
	return updatedItems
}

func collapseConfigurationUpdatesDoc(doc *ojson.Doc, docValid bool, keepTopLevelEffort ...bool) bool {
	_, modified := collapseConfigurationUpdatesDocWithItems(doc, docValid, nil, keepTopLevelEffort...)
	return modified
}

func collapseConfigurationUpdatesDocWithItems(doc *ojson.Doc, docValid bool, inputItems []ojson.Result, keepTopLevelEffort ...bool) ([]ojson.Result, bool) {
	if doc == nil || !docValid {
		return inputItems, false
	}
	effort := ""
	if !(len(keepTopLevelEffort) > 0 && keepTopLevelEffort[0]) {
		effort = reasoningEffortFromConfig(extractConfigurationUpdateConfigDocWithItems(doc, docValid, inputItems))
	}
	updatedItems, modified := stripConfigurationUpdatesDocWithItems(doc, docValid, inputItems)
	if effort != "" {
		if doc.Set("reasoning.effort", effort) == nil {
			modified = true
		}
	}
	return updatedItems, modified
}

// StripConfigurationUpdates removes configuration_update input items without changing reasoning.
func StripConfigurationUpdates(body []byte) []byte {
	return stripConfigurationUpdates(body)
}

// StripConfigurationUpdatesDoc removes configuration_update input items on doc.
func StripConfigurationUpdatesDoc(doc *ojson.Doc) {
	_ = stripConfigurationUpdatesDoc(doc, true)
}

// stripConfigurationUpdates removes unsupported Responses input items without
// modifying other input items or introducing an input field.
func stripConfigurationUpdates(body []byte) []byte {
	if len(body) == 0 || !ojson.ValidBytes(body) {
		return body
	}
	doc := ojson.NewDoc(body)
	if !stripConfigurationUpdatesDoc(doc, true) {
		return body
	}
	return doc.Bytes()
}

func stripConfigurationUpdatesDoc(doc *ojson.Doc, docValid bool) bool {
	_, modified := stripConfigurationUpdatesDocWithItems(doc, docValid, nil)
	return modified
}

func stripConfigurationUpdatesDocWithItems(doc *ojson.Doc, docValid bool, inputItems []ojson.Result) ([]ojson.Result, bool) {
	if doc == nil || !docValid {
		return inputItems, false
	}

	var removeIndices []int
	var fallbackInput ojson.Result
	if inputItems != nil {
		for idx, item := range inputItems {
			if item.Get("type").String() == "configuration_update" {
				removeIndices = append(removeIndices, idx)
			}
		}
	} else {
		fallbackInput = doc.Get("input")
		if !fallbackInput.IsArray() {
			return nil, false
		}
		idx := 0
		fallbackInput.ForEach(func(_, item ojson.Result) bool {
			if item.Get("type").String() == "configuration_update" {
				removeIndices = append(removeIndices, idx)
			}
			idx++
			return true
		})
	}
	if len(removeIndices) == 0 {
		return inputItems, false
	}
	if inputItems == nil {
		// Capture the parsed item slice before deleting elements opens the input container.
		inputItems = fallbackInput.Array()
	}
	for i := len(removeIndices) - 1; i >= 0; i-- {
		idx := removeIndices[i]
		if errDel := doc.Delete("input." + strconv.Itoa(idx)); errDel != nil {
			return nil, false
		}
		if idx >= 0 && idx < len(inputItems) {
			inputItems = append(inputItems[:idx], inputItems[idx+1:]...)
		}
	}
	return inputItems, true
}

// stripResponsesEffort leaves summary and unrelated reasoning fields intact.
func stripResponsesEffort(body []byte) []byte {
	if len(body) == 0 || !ojson.ValidBytes(body) {
		return body
	}
	doc := ojson.NewDoc(body)
	if !stripResponsesEffortDoc(doc, true) {
		return body
	}
	return doc.Bytes()
}

func stripResponsesEffortDoc(doc *ojson.Doc, docValid bool) bool {
	if doc == nil || !docValid || !doc.Get("reasoning.effort").Exists() {
		return false
	}
	if errDelete := doc.Delete("reasoning.effort"); errDelete != nil {
		return false
	}
	if reasoning := doc.Get("reasoning"); reasoning.IsObject() && len(reasoning.Map()) == 0 {
		_ = doc.Delete("reasoning")
	}
	return true
}
