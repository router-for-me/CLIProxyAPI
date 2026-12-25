package helps

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// CodexPersistentTurn holds the mode chosen for one execution attempt. The
// original model, SDK payload and auth metadata stay intact for retries.
type CodexPersistentTurn struct {
	template  registry.CodexPersistentTemplate
	deadline  time.Time
	callScope string
	started   time.Time
}

// ApplyCodexRequestThinkingDoc resolves SDK settings before unsupported
// configuration updates can be collapsed. Developer messages are added later,
// after history replay and before the final payload rules.
func ApplyCodexRequestThinkingDoc(doc *ojson.Doc, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, to sdktranslator.Format, codexBackend, updatesChanged bool) (*CodexPersistentTurn, error) {
	turn, _, err := ApplyCodexRequestThinkingDocWithItems(doc, nil, req, opts, to, codexBackend, updatesChanged)
	return turn, err
}

// ApplyCodexRequestThinkingDocWithItems behaves like ApplyCodexRequestThinkingDoc
// while reusing a caller-supplied input items slice to avoid re-materializing
// doc's input array.
func ApplyCodexRequestThinkingDocWithItems(doc *ojson.Doc, inputItems []ojson.Result, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, to sdktranslator.Format, codexBackend, updatesChanged bool) (*CodexPersistentTurn, []ojson.Result, error) {
	return ApplyCodexRequestThinkingDocWithItemsContext(context.Background(), doc, inputItems, req, opts, to, codexBackend, updatesChanged)
}

// ApplyCodexRequestThinkingDocWithItemsContext behaves like
// ApplyCodexRequestThinkingDocWithItems while tagging thinking logs with ctx.
func ApplyCodexRequestThinkingDocWithItemsContext(ctx context.Context, doc *ojson.Doc, inputItems []ojson.Result, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, to sdktranslator.Format, codexBackend, updatesChanged bool) (*CodexPersistentTurn, []ojson.Result, error) {
	var turn *CodexPersistentTurn
	if codexBackend && opts.SourceFormat == sdktranslator.FormatOpenAIResponse {
		sdk, updatedItems, errSDK := translateSDKPersistentDocWithItems(doc, inputItems)
		inputItems = updatedItems
		if errSDK != nil {
			return nil, inputItems, errSDK
		}
		updatesChanged = updatesChanged || sdk.seen
		if sdk.active && !thinking.ParseSuffix(req.Model).HasSuffix {
			slug := req.Model
			info, bound := cliproxyauth.ResolvedModelInfo(req)
			if !bound {
				info = registry.LookupModelInfo(slug, "codex")
			}
			if info == nil || info.Thinking == nil || !thinking.HasLevel(info.Thinking.Modes, "persistent") {
				return nil, inputItems, thinking.NewThinkingErrorWithModel(thinking.ErrThinkingNotSupported, "persistent mode requires a Codex model with persistent support", slug)
			}
			if strings.TrimSpace(info.MetadataModelID) != "" {
				slug = thinking.ParseSuffix(info.MetadataModelID).ModelName
			}
			template, ok := registry.CodexClientPersistentTemplate(slug)
			if !ok {
				return nil, inputItems, thinking.NewThinkingErrorWithModel(thinking.ErrThinkingNotSupported, "persistent mode requires a complete Codex client template for this model", slug)
			}
			turn = &CodexPersistentTurn{template: template, deadline: sdk.deadline}
		}
	}
	var errThink error
	inputItems, errThink = ApplyRequestThinkingDocWithInputItemsContext(ctx, doc, inputItems, req, opts, opts.SourceFormat.String(), to.String(), "codex", updatesChanged)
	if errThink != nil {
		return nil, inputItems, errThink
	}
	return turn, inputItems, nil
}

type sdkPersistentSettings struct {
	seen, active bool
	deadline     time.Time
}

const sdkPersistentPath = "reasoning.experimental.persistent"

func hasSDKPersistentSettingsWithItems(doc *ojson.Doc, items []ojson.Result) (hasSetting, hasDeadline bool) {
	if doc.Get(sdkPersistentPath).Exists() {
		hasSetting = true
	}
	if items != nil {
		for _, item := range items {
			if !hasDeadline && strings.Contains(item.Raw, "reasoning_deadline") {
				hasDeadline = true
			}
			if !hasSetting && (strings.Contains(item.Raw, "configuration_update") || strings.Contains(item.Raw, `\u`)) {
				if item.Get("type").String() == "configuration_update" && item.Get(sdkPersistentPath).Exists() {
					hasSetting = true
				}
			}
			if hasSetting && hasDeadline {
				break
			}
		}
		return hasSetting, hasDeadline
	}
	input := doc.Get("input")
	if strings.Contains(input.Raw, "reasoning_deadline") {
		hasDeadline = true
	}
	// Escaped type names require the decoded comparison below.
	if hasSetting || !input.IsArray() || (!strings.Contains(input.Raw, "configuration_update") && !strings.Contains(input.Raw, `\u`)) {
		return hasSetting, hasDeadline
	}
	input.ForEach(func(_, item ojson.Result) bool {
		if item.Get("type").String() == "configuration_update" && item.Get(sdkPersistentPath).Exists() {
			hasSetting = true
			return false
		}
		return true
	})
	return hasSetting, hasDeadline
}

// Only consume SDK-owned fields. A function named "clock" is a client tool.
func translateSDKPersistentDoc(doc *ojson.Doc) (sdkPersistentSettings, error) {
	settings, _, err := translateSDKPersistentDocWithItems(doc, nil)
	return settings, err
}

func translateSDKPersistentDocWithItems(doc *ojson.Doc, inputItems []ojson.Result) (sdkPersistentSettings, []ojson.Result, error) {
	var settings sdkPersistentSettings
	// Replayed SDK history can outlive the SDK setting after a mode switch.
	hasSetting, hasDeadline := hasSDKPersistentSettingsWithItems(doc, inputItems)
	if !hasSetting && !hasDeadline {
		return settings, inputItems, nil
	}
	if errApply := settings.applySetting(doc, ""); errApply != nil {
		return settings, inputItems, errApply
	}
	items := inputItems
	if items == nil {
		items = doc.Get("input").Array()
	}
	var remove []int
	var deadline ojson.Result
	for i, item := range items {
		switch item.Get("type").String() {
		case "configuration_update":
			seenBefore := settings.seen
			if errApply := settings.applySetting(doc, "input."+strconv.Itoa(i)+"."); errApply != nil {
				return settings, inputItems, errApply
			}
			if settings.seen || seenBefore {
				if inputItems == nil {
					inputItems = items
				}
				inputItems[i] = doc.Get("input." + strconv.Itoa(i))
			}
		case "clock_call", "clock_call_output":
			remove = append(remove, i)
		case "reasoning_deadline":
			deadline = item
			remove = append(remove, i)
		default:
			if isPersistentFinalAnswer(item) {
				deadline = ojson.Result{}
			}
		}
	}
	if settings.active && deadline.Exists() {
		cutoff, errParse := time.Parse(time.RFC3339, deadline.Get("deadline").String())
		if _, offset := cutoff.Zone(); errParse != nil || offset != 0 {
			return settings, inputItems, thinking.NewThinkingError(thinking.ErrBudgetOutOfRange, "reasoning_deadline.deadline must be a UTC RFC 3339 timestamp")
		}
		settings.deadline = cutoff
	}
	if len(remove) > 0 && inputItems == nil {
		inputItems = items
	}
	for i := len(remove) - 1; i >= 0; i-- {
		idx := remove[i]
		if errDel := doc.Delete("input." + strconv.Itoa(idx)); errDel != nil {
			return settings, nil, errDel
		}
		if inputItems != nil && idx >= 0 && idx < len(inputItems) {
			inputItems = append(inputItems[:idx], inputItems[idx+1:]...)
		}
	}

	if !settings.seen && len(remove) == 0 {
		return settings, inputItems, nil
	}
	foundClock, errClock := stripHostedClock(doc, "tools")
	if errClock != nil {
		return settings, inputItems, errClock
	}
	if settings.active && !foundClock {
		return settings, inputItems, thinking.NewThinkingError(thinking.ErrThinkingNotSupported, "persistent reasoning requires a clock tool")
	}
	choice := doc.Get("tool_choice")
	removeChoice := choice.Get("type").String() == "clock" || (choice.String() == "required" && doc.Get("tools.#").Int() == 0)
	if choice.Get("type").String() == "allowed_tools" {
		changed, errChoice := stripHostedClock(doc, "tool_choice.tools")
		if errChoice != nil {
			return settings, inputItems, errChoice
		}
		removeChoice = changed && doc.Get("tool_choice.tools.#").Int() == 0
	}
	if removeChoice {
		return settings, inputItems, doc.Delete("tool_choice")
	}
	return settings, inputItems, nil
}

func stripHostedClock(doc *ojson.Doc, path string) (bool, error) {
	tools := doc.Get(path)
	if !tools.IsArray() {
		return false, nil
	}
	found := false
	items := tools.Array()
	for i := len(items) - 1; i >= 0; i-- {
		if items[i].Get("type").String() == "clock" {
			found = true
			if err := doc.Delete(path + "." + strconv.Itoa(i)); err != nil {
				return false, err
			}
		}
	}
	return found, nil
}

func (s *sdkPersistentSettings) applySetting(doc *ojson.Doc, prefix string) error {
	persistent := doc.Get(prefix + sdkPersistentPath)
	effort := doc.Get(prefix + "reasoning.effort")
	if !persistent.Exists() {
		if effort.Type == ojson.String && strings.TrimSpace(effort.String()) != "" {
			s.active = false
		}
		return nil
	}
	if persistent.Get("deadline").String() != "24h" {
		return thinking.NewThinkingError(thinking.ErrBudgetOutOfRange, "reasoning.experimental.persistent.deadline must be 24h")
	}
	if effort.Exists() && effort.Type != ojson.Null {
		return thinking.NewThinkingError(thinking.ErrLevelNotSupported, "omit reasoning.effort or set it to null when enabling persistent reasoning")
	}
	s.seen, s.active = true, true
	if err := removeSDKPersistentSetting(doc, prefix); err != nil {
		return err
	}
	// Keep the update at its original position, including any sibling text
	// settings. A later explicit effort supersedes this activation.
	return doc.Set(prefix+"reasoning.effort", "disabled")
}

func removeSDKPersistentSetting(doc *ojson.Doc, prefix string) error {
	if err := doc.Delete(prefix + sdkPersistentPath); err != nil {
		return err
	}
	if len(doc.Get(prefix+"reasoning.experimental").Map()) == 0 {
		return doc.Delete(prefix + "reasoning.experimental")
	}
	return nil
}
