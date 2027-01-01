package responses

import (
	"bytes"
	"context"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	log "github.com/sirupsen/logrus"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/ojson"
	applypatch "github.com/router-for-me/CLIProxyAPI/v8/internal/client/codex/apply-patch"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	sigcompat "github.com/router-for-me/CLIProxyAPI/v8/internal/signature"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const (
	defaultClaudeResponsesMaxTokens = 32000
	defaultFableResponsesMaxTokens  = 64000
)

// ConvertOpenAIResponsesRequestToClaude transforms an OpenAI Responses API request
// into a Claude Messages API request using only gjson/sjson for JSON handling.
// It supports:
//   - instructions, input[].role==system and input[].role==developer -> separate
//     top-level system blocks, in source order; text-only system and developer
//     items after the first conversation item stay in place as role=system
//     turns unless WithTopLevelSystemItems pins the top-level path
//   - input[].type==message with input_text/output_text -> user/assistant messages
//   - function_call/custom_tool_call -> assistant tool_use
//   - function_call_output/custom_tool_call_output -> user tool_result
//   - top-level tools and leading input[].additional_tools -> Claude tools[].input_schema;
//     mid-conversation input[].additional_tools -> in-place role=system tool_addition
//     blocks when WithInlineAdditionalTools opts in
//   - max_output_tokens -> max_tokens
//   - stream passthrough via parameter
func ConvertOpenAIResponsesRequestToClaude(modelName string, inputRawJSON []byte, stream bool) ([]byte, error) {
	return convertOpenAIResponsesRequestToClaude(context.Background(), modelName, inputRawJSON, stream, false, ClientToolSearchEnabled())

}

// ConvertOpenAIResponsesRequestToClaudeWithCompat preserves reasoning items
// whose encrypted content is empty for configured compatibility endpoints.
func ConvertOpenAIResponsesRequestToClaudeWithCompat(modelName string, inputRawJSON []byte, stream bool) ([]byte, error) {
	return convertOpenAIResponsesRequestToClaude(context.Background(), modelName, inputRawJSON, stream, true, ClientToolSearchEnabled())
}

// ConvertOpenAIResponsesRequestEnvelopeToClaude translates with the
// upstream.claude.tool-search value pinned in ctx, if any.
func ConvertOpenAIResponsesRequestEnvelopeToClaude(ctx context.Context, req sdktranslator.RequestEnvelope) sdktranslator.RequestEnvelope {
	req.Body, req.Err = convertOpenAIResponsesRequestToClaude(ctx, req.Model, req.Body, req.Stream, false, ClientToolSearchEnabledFor(ctx))
	return req
}

// ConvertOpenAIResponsesRequestToClaudeWithCompatContext is
// ConvertOpenAIResponsesRequestToClaudeWithCompat with the
// upstream.claude.tool-search value pinned in ctx, if any.
func ConvertOpenAIResponsesRequestToClaudeWithCompatContext(ctx context.Context, modelName string, inputRawJSON []byte, stream bool) ([]byte, error) {
	return convertOpenAIResponsesRequestToClaude(ctx, modelName, inputRawJSON, stream, true, ClientToolSearchEnabledFor(ctx))
}

// toolSearch carries upstream.claude.tool-search for the whole translation so
// a config reload cannot mix the two behaviors within one request.
func convertOpenAIResponsesRequestToClaude(ctx context.Context, modelName string, inputRawJSON []byte, stream, preserveEmptyThinkingBlocks, toolSearch bool) ([]byte, error) {
	rawJSON := normalizeCodexAgentMessages(inputRawJSON)
	var drops common.UserTurnDrops
	var toolOutputErr error

	userID := common.DeriveClaudeUserID(rawJSON)

	// Base Claude message payload
	outDoc := ojson.NewDoc([]byte(`{"model":"","max_tokens":32000,"messages":[],"metadata":{}}`))
	_ = outDoc.Set("metadata.user_id", userID)
	_ = outDoc.Set("max_tokens", defaultClaudeResponsesMaxTokensForModel(modelName))

	root := util.ParseGJSONBytesNoCopy(rawJSON)

	// Convert OpenAI Responses reasoning.effort to Claude thinking config.
	if v := root.Get("reasoning.effort"); v.Exists() {
		effort := strings.ToLower(strings.TrimSpace(v.String()))
		if effort != "" {
			mi := registry.LookupModelInfo(modelName, "claude")
			supportsAdaptive := mi != nil && mi.Thinking != nil && len(mi.Thinking.Levels) > 0
			supportsMax := supportsAdaptive && thinking.HasLevel(mi.Thinking.Levels, string(thinking.LevelMax))

			// Claude 4.6 supports adaptive thinking with output_config.effort.
			// MapToClaudeEffort normalizes levels (e.g. minimal→low, xhigh→high) to avoid
			// validation errors since validate treats same-provider unsupported levels as errors.
			if supportsAdaptive {
				switch effort {
				case "none":
					_ = outDoc.Set("thinking.type", "disabled")
					_ = outDoc.Delete("thinking.budget_tokens")
					_ = outDoc.Delete("output_config.effort")
				case "auto":
					_ = outDoc.Set("thinking.type", "adaptive")
					_ = outDoc.Delete("thinking.budget_tokens")
					_ = outDoc.Delete("output_config.effort")
				default:
					if !thinking.HasLevel(mi.Thinking.Levels, effort) {
						if mapped, ok := thinking.MapToClaudeEffort(effort, supportsMax); ok {
							effort = mapped
						}
					}
					_ = outDoc.Set("thinking.type", "adaptive")
					_ = outDoc.Delete("thinking.budget_tokens")
					_ = outDoc.Set("output_config.effort", effort)
				}
			} else {
				// Legacy/manual thinking (budget_tokens).
				budget, ok := thinking.ConvertLevelToBudget(effort)
				if ok {
					switch budget {
					case 0:
						_ = outDoc.Set("thinking.type", "disabled")
					case -1:
						_ = outDoc.Set("thinking.type", "enabled")
					default:
						if budget > 0 {
							_ = outDoc.Set("thinking.type", "enabled")
							_ = outDoc.Set("thinking.budget_tokens", budget)
						}
					}
				}
			}
		}
	}

	// Model
	_ = outDoc.Set("model", modelName)

	// Max tokens
	if mot := root.Get("max_output_tokens"); mot.Exists() && mot.Type != ojson.Null {
		val := mot.Int()
		if info := registry.LookupModelInfo(modelName, "claude"); info != nil && info.MaxCompletionTokens > 0 && val > int64(info.MaxCompletionTokens) {
			val = int64(info.MaxCompletionTokens)
		}
		_ = outDoc.Set("max_tokens", val)
	}

	// Stream
	_ = outDoc.Set("stream", stream)

	// Service Tier -> Speed
	if st := root.Get("service_tier"); st.Type == ojson.String && st.String() == "priority" {
		_ = outDoc.Set("speed", "fast")
	}

	// Instructions and leading system-level items become separate top-level
	// Claude blocks in source order. Eligible later items keep their position in
	// the conversation as role=system turns, because clients such as Codex append
	// them on later turns and moving them ahead of the history would invalidate
	// Claude's prompt-cache prefix. The executor pins every item to the top
	// level before translation when model compatibility or wire policy requires
	// it, and still owns the final placement of the leading blocks. Both paths
	// keep source text, block boundaries and cache_control, and never downgrade
	// system-level items to user text.
	messageCapacity := root.Get("input.#").Int()
	if messageCapacity == 0 && root.Get("input").Type == ojson.String {
		messageCapacity = 1
	}
	messageBlocks := common.NewRawArrayItems(messageCapacity)
	systemBlocks := make([][]byte, 0, 4)
	appendSystemText := func(text string) {
		if strings.TrimSpace(text) == "" {
			return
		}
		blockDoc := ojson.NewDoc([]byte(`{"type":"text","text":""}`))
		_ = blockDoc.Set("text", text)
		systemBlocks = append(systemBlocks, blockDoc.Bytes())
	}
	if instr := root.Get("instructions"); instr.Type == ojson.String {
		appendSystemText(instr.String())
	}
	names := buildClaudeToolNames(root, toolSearch)
	allDescriptors := responsesToolDescriptors(root, toolSearch)
	inlineAdditionalTools := inlineAdditionalToolsFor(ctx)
	firstConversationItemIndex := responsesFirstConversationItemIndex(root)
	var winners map[string]responsesToolDescriptor
	if inlineAdditionalTools {
		winners = responsesChronologicalToolWinners(allDescriptors, firstConversationItemIndex)
	} else {
		winners = responsesToolWinners(root, toolSearch)
	}
	declWinners := winners
	// Native tool search declares discovered tools as deferred and replays
	// search results as tool_reference blocks, which keeps the cached prefix.
	nativeToolSearch := responsesClientToolSearchWins(allDescriptors)
	// Resolve allowed_tools before input processing so historical
	// tool_search_output tool_reference blocks, inline tool_addition blocks,
	// and final tools[] use the exact same allowed tool set.
	allowedToolsActive, allowedToolsMode, allowedToolsModeValid, allowedWinners, allowedEntries, allowedToolNameMap := resolveResponsesAllowedToolsFilterWithWinners(root, allDescriptors, winners)
	if allowedToolsActive {
		winners = allowedWinners
	}

	inlineBlocksByInputIndex := map[int]responsesInlineToolAdditionItem{}
	if inlineAdditionalTools {
		inlineBlocksByInputIndex = buildResponsesInlineToolAdditions(
			allDescriptors,
			declWinners,
			winners,
			names,
			firstConversationItemIndex,
			allowedToolsActive,
			allowedEntries,
			allowedToolNameMap,
		)
	}

	type responsesSystemInputEntry struct {
		blocks         [][]byte
		eligible       bool
		emitted        bool
		isToolAddition bool
		toolOrders     []int
		toolNames      [][2]string
		descriptors    []responsesToolDescriptor
	}
	topLevelSystemItems := topLevelSystemItemsFor(ctx, modelName)
	var systemInputEntries []responsesSystemInputEntry
	systemInputEntryByIndex := map[int]int{}
	if input := root.Get("input"); input.IsArray() {
		conversationStarted := false
		itemIndex := -1
		input.ForEach(func(_, item ojson.Result) bool {
			itemIndex++
			if item.Get("type").String() == "additional_tools" {
				if inlineAdditionalTools && conversationStarted {
					if inlineItem, ok := inlineBlocksByInputIndex[itemIndex]; ok && len(inlineItem.blocks) > 0 {
						systemInputEntryByIndex[itemIndex] = len(systemInputEntries)
						systemInputEntries = append(systemInputEntries, responsesSystemInputEntry{
							blocks:         inlineItem.blocks,
							eligible:       true,
							isToolAddition: true,
							toolOrders:     inlineItem.toolOrders,
							toolNames:      inlineItem.toolNames,
							descriptors:    inlineItem.descriptors,
						})
					}
				}
				return true
			}
			if !isResponsesSystemLevelRole(item.Get("role").String()) {
				conversationStarted = true
				return true
			}
			blocks := responsesSystemItemToClaudeBlocks(item)
			eligible := !topLevelSystemItems && conversationStarted && isResponsesMessageItem(item) && claudeBlocksAreAllText(blocks)
			systemInputEntryByIndex[itemIndex] = len(systemInputEntries)
			systemInputEntries = append(systemInputEntries, responsesSystemInputEntry{
				blocks:   blocks,
				eligible: eligible,
			})
			return true
		})
	}

	type emittedInlineToolOccurrence struct {
		msgIdx     int
		order      int
		claudeName string
	}
	includedToolNames := map[string]struct{}{}
	emittedInlineToolOrders := map[int]struct{}{}
	emittedInlineOccurrencesByName := map[string][]emittedInlineToolOccurrence{}
	promotedInlineToolOverrides := map[string]responsesToolDescriptor{}

	// Track declarations visible up to the current input item in inline mode so
	// later tool declarations cannot rewrite bare historical tool calls.
	var visibleDeclWinners map[string]responsesToolDescriptor
	var midDeclDescriptorsByInputIndex map[int][]responsesToolDescriptor
	if inlineAdditionalTools {
		visibleDeclWinners = map[string]responsesToolDescriptor{}
		midDeclDescriptorsByInputIndex = map[int][]responsesToolDescriptor{}
		for _, d := range allDescriptors {
			if isResponsesTopLevelToolDescriptor(d, firstConversationItemIndex) {
				current, exists := visibleDeclWinners[d.name]
				if !exists || responsesToolDescriptorPrecedes(d, current) {
					visibleDeclWinners[d.name] = d
				}
			} else if d.inputIndex >= firstConversationItemIndex {
				midDeclDescriptorsByInputIndex[d.inputIndex] = append(midDeclDescriptorsByInputIndex[d.inputIndex], d)
			}
		}
	}

	// input array processing
	var pendingRole string
	var pendingParts [][]byte
	var pendingToolUseParts [][]byte
	// Claude response origin of the trailing thinking block in pendingParts.
	var pendingThinkingResponseID string
	pendingThinkingBlockIndex := -1
	var turnHasEmptyWebSearchResult bool
	var assistantOrdinal int
	// Anthropic accepts a role=system turn only after a user message and before
	// an assistant message or the end of messages. Mid-session system items and
	// inline additional_tools items are therefore queued until a user message is
	// emitted, which may be the user message still being accumulated or a later
	// one, and placed right after it.
	var pendingSystemEntryIndices []int
	appendMessage := func(msg []byte) {
		messageBlocks = append(messageBlocks, msg)
		if len(pendingSystemEntryIndices) == 0 || ojson.GetBytesNoCopy(msg, "role").String() != "user" {
			return
		}
		for _, entryIdx := range pendingSystemEntryIndices {
			entry := &systemInputEntries[entryIdx]
			systemDoc := ojson.NewDoc([]byte(`{"role":"system","content":[]}`))
			_ = systemDoc.SetRawBytes("content", common.JoinRawArray(entry.blocks))
			systemMsgIdx := len(messageBlocks)
			messageBlocks = append(messageBlocks, systemDoc.Bytes())
			entry.emitted = true
			if entry.isToolAddition {
				for i, order := range entry.toolOrders {
					emittedInlineToolOrders[order] = struct{}{}
					if i < len(entry.toolNames) && entry.toolNames[i][0] != "" {
						emittedInlineOccurrencesByName[entry.toolNames[i][0]] = append(emittedInlineOccurrencesByName[entry.toolNames[i][0]], emittedInlineToolOccurrence{
							msgIdx:     systemMsgIdx,
							order:      order,
							claudeName: entry.toolNames[i][1],
						})
					}
				}
				for _, pair := range entry.toolNames {
					if pair[1] != "" {
						includedToolNames[pair[0]] = struct{}{}
						includedToolNames[pair[1]] = struct{}{}
					}
				}
			}
		}
		pendingSystemEntryIndices = nil
	}
	flushPendingMessage := func() {
		if pendingRole == "" {
			return
		}

		parts := pendingParts
		if pendingRole == "assistant" && len(pendingToolUseParts) > 0 {
			combined := make([][]byte, 0, len(pendingParts)+len(pendingToolUseParts)+1)
			combined = append(combined, pendingParts...)
			if separator := claudeThinkingSeparatorForToolUse(pendingParts); separator != nil {
				combined = append(combined, separator)
			}
			combined = append(combined, pendingToolUseParts...)
			parts = combined
		}
		if pendingRole == "assistant" && (turnHasEmptyWebSearchResult || claudeBlocksHaveEmptyWebSearchResult(parts)) {
			preStripParts := append([][]byte(nil), parts...)
			var droppedCitations int
			parts, droppedCitations = stripClaudeWebSearchCitationsFromParts(parts)
			if droppedCitations > 0 {
				recordPreStripAssistantContentFor(ctx, assistantOrdinal, common.JoinRawArray(preStripParts))
				log.Debugf("responses->claude: dropped %d web_search_result_location citation(s) from assistant turn without search results", droppedCitations)
			}
		}
		if len(parts) > 0 {
			if pendingRole == "assistant" {
				assistantOrdinal++
			}
			msgDoc := ojson.NewDoc([]byte(`{"role":"","content":[]}`))
			_ = msgDoc.Set("role", pendingRole)
			if len(parts) == 1 {
				part := util.ParseGJSONBytesNoCopy(parts[0])
				if part.Get("type").String() == "text" && !part.Get("cache_control").Exists() && !part.Get("citations").Exists() {
					_ = msgDoc.Set("content", part.Get("text").String())
				} else {
					_ = msgDoc.SetRawBytes("content", common.JoinRawArray(parts))
				}
			} else {
				_ = msgDoc.SetRawBytes("content", common.JoinRawArray(parts))
			}
			appendMessage(msgDoc.Bytes())
		}

		pendingRole = ""
		pendingParts = nil
		pendingToolUseParts = nil
		pendingThinkingResponseID = ""
		pendingThinkingBlockIndex = -1
	}
	appendParts := func(role string, parts ...[]byte) {
		if role == "" || len(parts) == 0 {
			return
		}
		if pendingRole != "" && pendingRole != role {
			flushPendingMessage()
		}
		pendingRole = role
		pendingParts = append(pendingParts, parts...)
		pendingThinkingResponseID = ""
		pendingThinkingBlockIndex = -1
	}
	appendToolUse := func(toolUse []byte) {
		if len(toolUse) == 0 {
			return
		}
		if pendingRole != "" && pendingRole != "assistant" {
			flushPendingMessage()
		}
		pendingRole = "assistant"
		pendingToolUseParts = append(pendingToolUseParts, toolUse)
	}
	appendReasoning := func(reasoningPart []byte, responseID string, blockIndex int, hasOrigin bool) {
		if len(reasoningPart) == 0 {
			return
		}
		if pendingRole != "" && pendingRole != "assistant" {
			flushPendingMessage()
		}
		pendingRole = "assistant"

		// Client tool calls normally stay at the end of an assistant message, but
		// a later reasoning item makes them a real separator between thinking blocks.
		if len(pendingToolUseParts) > 0 {
			pendingParts = append(pendingParts, pendingToolUseParts...)
			pendingToolUseParts = nil
			pendingThinkingResponseID = ""
			pendingThinkingBlockIndex = -1
		}

		// Adjacent thinking blocks from different responses are rejected by
		// Anthropic, so only the latest is kept. Blocks from the same response
		// in ascending block index order, such as a reasoning block followed by
		// a progress-update block, are replayed unchanged as Anthropic requires.
		currentType := ojson.GetBytesNoCopy(reasoningPart, "type").String()
		sameResponse := hasOrigin && responseID == pendingThinkingResponseID
		if currentType == "thinking" {
			if sameResponse && blockIndex == pendingThinkingBlockIndex && len(pendingParts) > 0 && ojson.GetBytesNoCopy(pendingParts[len(pendingParts)-1], "type").String() == "thinking" {
				// Replaying the same trailing block index replaces only that block.
				pendingParts[len(pendingParts)-1] = reasoningPart
				return
			}
			if !(sameResponse && blockIndex > pendingThinkingBlockIndex) {
				for len(pendingParts) > 0 && ojson.GetBytesNoCopy(pendingParts[len(pendingParts)-1], "type").String() == "thinking" {
					pendingParts = pendingParts[:len(pendingParts)-1]
				}
			}
		}
		pendingParts = append(pendingParts, reasoningPart)
		if currentType == "thinking" && hasOrigin {
			pendingThinkingResponseID = responseID
			pendingThinkingBlockIndex = blockIndex
		} else {
			pendingThinkingResponseID = ""
			pendingThinkingBlockIndex = -1
		}
	}

	var inputItems []ojson.Result
	if input := root.Get("input"); input.Exists() {
		if input.IsArray() {
			inputItems = common.NormalizeResponsesToolCallOutputs(input.Array())
		} else if input.Type == ojson.String && strings.TrimSpace(input.String()) != "" {
			contentPart := []byte(`{"type":"text","text":""}`)
			contentPart, _ = ojson.SetBytes(contentPart, "text", input.String())
			appendParts("user", contentPart)
		}
	}

	lastToolResult := map[string]ojson.Result{}
	reservedClaudeToolIDs := map[string]struct{}{}
	for _, item := range inputItems {
		switch item.Get("type").String() {
		case "function_call", "custom_tool_call":
			rawID := common.ExtractResponsesCallID(item)
			if rawID != "" && util.SanitizeClaudeToolID(rawID) == rawID {
				reservedClaudeToolIDs[rawID] = struct{}{}
			}
		case "tool_search_call":
			rawID := strings.TrimSpace(item.Get("call_id").String())
			if rawID != "" && strings.TrimSpace(item.Get("execution").String()) == "client" && util.SanitizeClaudeToolID(rawID) == rawID {
				reservedClaudeToolIDs[rawID] = struct{}{}
			}
		case "function_call_output", "custom_tool_call_output":
			rawID := common.ExtractResponsesCallID(item)
			if rawID != "" {
				lastToolResult[rawID] = item
			}
		}
	}
	emittedToolResults := map[string]struct{}{}
	emittedRawToolUses := map[string]string{}
	usedClaudeToolIDs := map[string]struct{}{}
	allocateClaudeToolUseID := func(rawCallID string) string {
		if rawCallID == "" {
			for {
				gen := util.SanitizeClaudeToolID(common.GenerateClaudeToolCallID())
				if _, used := usedClaudeToolIDs[gen]; !used {
					if _, reserved := reservedClaudeToolIDs[gen]; !reserved {
						usedClaudeToolIDs[gen] = struct{}{}
						return gen
					}
				}
			}
		}
		base := util.SanitizeClaudeToolID(rawCallID)
		_, used := usedClaudeToolIDs[base]
		_, reservedByExact := reservedClaudeToolIDs[base]
		if !used && (base == rawCallID || !reservedByExact) {
			usedClaudeToolIDs[base] = struct{}{}
			emittedRawToolUses[rawCallID] = base
			return base
		}
		for suffix := 2; ; suffix++ {
			candidate := base + "_" + strconv.Itoa(suffix)
			if _, cUsed := usedClaudeToolIDs[candidate]; cUsed {
				continue
			}
			if _, cReserved := reservedClaudeToolIDs[candidate]; cReserved {
				continue
			}
			usedClaudeToolIDs[candidate] = struct{}{}
			emittedRawToolUses[rawCallID] = candidate
			return candidate
		}
	}
	unmappedItemTypes := map[string]int{}
	webSearchHistory := scanResponsesWebSearchHistory(inputItems)
	deferredMoveRecorder := deferredWebSearchMoveRecorderFor(ctx)
	var pendingDeferredMoves map[int][]DeferredWebSearchMove

	promotePendingInlineToolToTopLevel := func(toolName string) {
		if !inlineAdditionalTools || toolName == "" || len(pendingSystemEntryIndices) == 0 {
			return
		}
		keptPending := pendingSystemEntryIndices[:0]
		for _, entryIdx := range pendingSystemEntryIndices {
			entry := &systemInputEntries[entryIdx]
			if !entry.isToolAddition {
				keptPending = append(keptPending, entryIdx)
				continue
			}
			keptBlocks := make([][]byte, 0, len(entry.blocks))
			keptOrders := make([]int, 0, len(entry.toolOrders))
			keptNames := make([][2]string, 0, len(entry.toolNames))
			keptDescs := make([]responsesToolDescriptor, 0, len(entry.descriptors))
			for i := range entry.blocks {
				if i < len(entry.descriptors) && entry.descriptors[i].name == toolName {
					promotedInlineToolOverrides[toolName] = entry.descriptors[i]
					continue
				}
				keptBlocks = append(keptBlocks, entry.blocks[i])
				if i < len(entry.toolOrders) {
					keptOrders = append(keptOrders, entry.toolOrders[i])
				}
				if i < len(entry.toolNames) {
					keptNames = append(keptNames, entry.toolNames[i])
				}
				if i < len(entry.descriptors) {
					keptDescs = append(keptDescs, entry.descriptors[i])
				}
			}
			entry.blocks = keptBlocks
			entry.toolOrders = keptOrders
			entry.toolNames = keptNames
			entry.descriptors = keptDescs
			if len(entry.blocks) > 0 {
				keptPending = append(keptPending, entryIdx)
			}
		}
		pendingSystemEntryIndices = keptPending
	}

	for itemIndex, item := range inputItems {
		if inlineAdditionalTools {
			if midDescs := midDeclDescriptorsByInputIndex[itemIndex]; len(midDescs) > 0 {
				applyResponsesVisibleToolDescriptors(visibleDeclWinners, midDescs, firstConversationItemIndex)
			}
		}
		// Mid-conversation additional_tools items may carry role="developer", so
		// intercept them before system-level text handling.
		if item.Get("type").String() == "additional_tools" {
			if entryIdx, ok := systemInputEntryByIndex[itemIndex]; ok && systemInputEntries[entryIdx].eligible {
				pendingSystemEntryIndices = append(pendingSystemEntryIndices, entryIdx)
			}
			continue
		}
		// System-level items are top-level blocks unless queued as in-place turns.
		if isResponsesSystemLevelRole(item.Get("role").String()) {
			if entryIdx, ok := systemInputEntryByIndex[itemIndex]; ok && systemInputEntries[entryIdx].eligible {
				pendingSystemEntryIndices = append(pendingSystemEntryIndices, entryIdx)
			}
			continue
		}
		typ := item.Get("type").String()
		if typ == "" && item.Get("role").String() != "" {
			typ = "message"
		}
		switch typ {
		case "message":
			// Determine role and construct Claude-compatible content parts.
			var role string
			var partsJSON [][]byte
			var droppedPartType string
			attachCacheControlToPrecedingPart := func(src ojson.Result) {
				if !src.Get("cache_control").Exists() || len(partsJSON) == 0 {
					return
				}
				prevIdx := len(partsJSON) - 1
				if !ojson.GetBytesNoCopy(partsJSON[prevIdx], "cache_control").Exists() {
					partsJSON[prevIdx] = common.AttachCacheControl(partsJSON[prevIdx], src)
				}
			}
			if parts := item.Get("content"); parts.Exists() && parts.IsArray() {
				parts.ForEach(func(_, part ojson.Result) bool {
					ptype := part.Get("type").String()
					switch ptype {
					case "input_text", "output_text":
						if t := part.Get("text"); t.Exists() {
							txt := t.String()
							if strings.TrimSpace(txt) != "" {
								contentPart := []byte(`{"type":"text","text":""}`)
								contentPart, _ = ojson.SetBytes(contentPart, "text", txt)
								contentPart = attachClaudeCitations(contentPart, part.Get("annotations"))
								contentPart = common.AttachCacheControl(contentPart, part)
								partsJSON = append(partsJSON, contentPart)
							} else {
								attachCacheControlToPrecedingPart(part)
							}
						}
						if ptype == "input_text" {
							role = "user"
						} else {
							role = "assistant"
						}
					case "refusal":
						// Claude has no refusal block; the text keeps the turn intact.
						if t := part.Get("refusal"); t.Exists() {
							txt := t.String()
							if strings.TrimSpace(txt) != "" {
								contentPart := []byte(`{"type":"text","text":""}`)
								contentPart, _ = ojson.SetBytes(contentPart, "text", txt)
								contentPart = common.AttachCacheControl(contentPart, part)
								partsJSON = append(partsJSON, contentPart)
							} else {
								attachCacheControlToPrecedingPart(part)
							}
						}
						role = "assistant"
					case "input_image":
						url := part.Get("image_url").String()
						if url == "" {
							url = part.Get("url").String()
						}
						if url != "" {
							var contentPart []byte
							if strings.HasPrefix(url, "data:") {
								trimmed := strings.TrimPrefix(url, "data:")
								mediaAndData := strings.SplitN(trimmed, ";base64,", 2)
								mediaType := "application/octet-stream"
								data := ""
								if len(mediaAndData) == 2 {
									if mediaAndData[0] != "" {
										mediaType = mediaAndData[0]
									}
									data = mediaAndData[1]
								}
								if data != "" {
									cpDoc := ojson.NewDoc([]byte(`{"type":"image","source":{"type":"base64","media_type":"","data":""}}`))
									_ = cpDoc.Set("source.media_type", mediaType)
									_ = cpDoc.Set("source.data", data)
									contentPart = cpDoc.Bytes()
								}
							} else {
								contentPart = []byte(`{"type":"image","source":{"type":"url","url":""}}`)
								contentPart, _ = ojson.SetBytes(contentPart, "source.url", url)
							}
							if len(contentPart) > 0 {
								contentPart = common.AttachCacheControl(contentPart, part)
								partsJSON = append(partsJSON, contentPart)
								if role == "" {
									role = "user"
								}
							}
						}
					case "input_file":
						if contentPart, ok := convertResponsesInputFileToClaude(part); ok {
							contentPart = common.AttachCacheControl(contentPart, part)
							partsJSON = append(partsJSON, contentPart)
							if role == "" {
								role = "user"
							}
						} else if droppedPartType == "" {
							droppedPartType = ptype
						}
					case "input_audio":
						// Claude has no audio block, so the part cannot be sent.
						if droppedPartType == "" {
							droppedPartType = ptype
						}
					}
					return true
				})
			} else if parts.Type == ojson.String && strings.TrimSpace(parts.String()) != "" {
				contentPart := []byte(`{"type":"text","text":""}`)
				contentPart, _ = ojson.SetBytes(contentPart, "text", parts.String())
				partsJSON = append(partsJSON, contentPart)
			}

			// Fallback to given role if content types not decisive
			if role == "" {
				r := item.Get("role").String()
				switch r {
				case "user", "assistant":
					role = r
				default:
					role = "user"
				}
			}

			if role == "user" {
				if droppedPartType != "" {
					drops.Drop(droppedPartType)
				}
				drops.EndTurn(len(partsJSON))
			}

			if len(partsJSON) > 0 {
				lastIdx := len(partsJSON) - 1
				if !ojson.GetBytesNoCopy(partsJSON[lastIdx], "cache_control").Exists() {
					partsJSON[lastIdx] = common.AttachCacheControl(partsJSON[lastIdx], item)
				}
				appendParts(role, partsJSON...)
				if role == "user" {
					turnHasEmptyWebSearchResult = false
				}
			}

		case "web_search_call":
			// Rebuild the Claude server-side search pair so the replayed turn
			// still shows the search and its hits.
			if webSearchHistory.skip[itemIndex] {
				if deferredMoveRecorder != nil {
					if targetIdx, okReloc := webSearchHistory.relocatedTo[itemIndex]; okReloc {
						if useBlocks := convertResponsesWebSearchCallToClaudeBlocksWithOrdinal(ctx, item, webSearchHistory.pausedQuery[itemIndex], false, assistantOrdinal); len(useBlocks) > 0 {
							if pendingDeferredMoves == nil {
								pendingDeferredMoves = make(map[int][]DeferredWebSearchMove)
							}
							// Only record the earliest origin for a given (target, toolUseID).
							toolUseID := ojson.GetBytesNoCopy(useBlocks[0], "id").String()
							alreadyTracked := false
							for _, existing := range pendingDeferredMoves[targetIdx] {
								if existing.ToolUseID == toolUseID {
									alreadyTracked = true
									break
								}
							}
							if !alreadyTracked {
								blockOffset := 0
								if pendingRole == "assistant" {
									blockOffset = len(pendingParts)
								}
								pendingDeferredMoves[targetIdx] = append(pendingDeferredMoves[targetIdx], DeferredWebSearchMove{
									SourceAssistantOrdinal: assistantOrdinal,
									SourceBlockOffset:      blockOffset,
									SourceOrder:            itemIndex,
									ToolUseID:              toolUseID,
									ServerToolUseRaw:       useBlocks[0],
								})
							}
						}
					}
				}
				break
			}
			if blocks := webSearchHistory.claudeBlocksWithOrdinal(ctx, itemIndex, item, assistantOrdinal); len(blocks) > 0 {
				if webSearchHistory.queryConflict[itemIndex] {
					recordWebSearchQueryConflictFor(ctx, assistantOrdinal)
				}
				if deferredMoveRecorder != nil {
					if moves := pendingDeferredMoves[itemIndex]; len(moves) > 0 {
						targetBlockOffset := 0
						if pendingRole == "assistant" {
							targetBlockOffset = len(pendingParts)
						}
						for _, mv := range moves {
							mv.TargetAssistantOrdinal = assistantOrdinal
							mv.TargetBlockOffset = targetBlockOffset
							deferredMoveRecorder(mv)
						}
					}
				}
				if claudeBlocksHaveEmptyWebSearchResult(blocks) {
					turnHasEmptyWebSearchResult = true
				}
				appendParts("assistant", blocks...)
			}

		case "reasoning":
			responseID, blockIndex, hasOrigin := parseClaudeReasoningItemID(item.Get("id").String())
			appendReasoning(convertResponsesReasoningToClaudeThinking(item, preserveEmptyThinkingBlocks), responseID, blockIndex, hasOrigin)

		case "function_call", "custom_tool_call":
			// Map to assistant tool_use. Freeform custom input is wrapped in an
			// object because Claude tool_use input must be a JSON object.
			rawCallID := common.ExtractResponsesCallID(item)
			callID := allocateClaudeToolUseID(rawCallID)
			name := item.Get("name").String()
			callDeclWinners := declWinners
			if inlineAdditionalTools {
				callDeclWinners = visibleDeclWinners
			}
			if namespaceName := strings.TrimSpace(item.Get("namespace").String()); namespaceName != "" {
				// Rebuild the qualified name emitted by the previous Responses turn.
				name = qualifyResponsesNamespaceToolName(namespaceName, name)
			} else if d, ok := uniqueNamespaceChildWinner(callDeclWinners, name); ok {
				// Repair historical tool calls missing namespace (e.g. bare "exec"
				// when "functions__exec" is the sole declared namespace child) so
				// Claude sees the declared qualified name.
				name = d.name
			}
			isCustomToolCall := typ == "custom_tool_call"

			// Flush any preceding user turn before inspecting pending inline tools so
			// declarations queued after a user turn emit ahead of this tool_use, while
			// declarations trapped inside an assistant turn promote to top-level tools[].
			if pendingRole != "" && pendingRole != "assistant" {
				flushPendingMessage()
			}
			promotePendingInlineToolToTopLevel(name)

			toolUseDoc := ojson.NewDoc([]byte(`{"type":"tool_use","id":"","name":"","input":{}}`))
			_ = toolUseDoc.Set("id", callID)
			_ = toolUseDoc.Set("name", names.claudeName(name))
			if isCustomToolCall {
				_ = toolUseDoc.Set("input.input", item.Get("input").String())
			} else {
				argsStr := item.Get("arguments").String()
				if argsStr != "" && ojson.Valid(argsStr) {
					argsJSON := ojson.Parse(argsStr)
					if argsJSON.IsObject() {
						_ = toolUseDoc.SetRaw("input", argsJSON.Raw)
					}
				}
			}

			appendToolUse(toolUseDoc.Bytes())

		case "function_call_output", "custom_tool_call_output":
			// Map to user tool_result
			rawID := common.ExtractResponsesCallID(item)
			if rawID != "" {
				if _, exists := emittedToolResults[rawID]; exists {
					continue
				}
				emittedToolResults[rawID] = struct{}{}
			}
			outputItem := item
			if rawID != "" {
				if lastItem, exists := lastToolResult[rawID]; exists {
					outputItem = lastItem
				}
			}
			output := outputItem.Get("output")
			// Standalone outputs (no call_id, or one that never paired with a
			// function_call in this input, e.g. the create_thread delegation seed)
			// have no tool_use to attach to. Claude rejects orphan tool_result
			// blocks, so surface them as plain user text instead. Pairing is
			// decided on the raw id so two distinct ids that sanitize to the
			// same Claude id are not mistaken for the same call.
			callID, paired := emittedRawToolUses[rawID]
			if rawID == "" || !paired {
				standaloneParts, errStandalone := convertResponsesStandaloneToolOutputToClaudeText(outputItem, output)
				if errStandalone != nil && toolOutputErr == nil {
					toolOutputErr = errStandalone
				}
				appendParts("user", standaloneParts...)
				turnHasEmptyWebSearchResult = false
				continue
			}
			toolResultDoc := ojson.NewDoc([]byte(`{"type":"tool_result","tool_use_id":"","content":""}`))
			_ = toolResultDoc.Set("tool_use_id", callID)
			// Responses reports an unfinished tool output as status
			// "incomplete"; Claude's only in-band equivalent is is_error
			// on tool_result, so carry the signal over instead of dropping it.
			if strings.EqualFold(strings.TrimSpace(outputItem.Get("status").String()), "incomplete") {
				_ = toolResultDoc.Set("is_error", true)
			}
			partCacheSource, errToolResult := applyResponsesToolResultContentDoc(toolResultDoc, output)
			if errToolResult != nil && toolOutputErr == nil {
				toolOutputErr = errToolResult
			}
			// Anthropic rejects cache_control inside tool_result.content, so
			// hoist the last valid part-level marker (or fall back to
			// outputItem) onto the outer tool_result block.
			if !attachClaudeCacheControlDoc(toolResultDoc, partCacheSource) {
				attachClaudeCacheControlDoc(toolResultDoc, outputItem)
			}

			appendParts("user", toolResultDoc.Bytes())

		case "tool_search_call":
			if !toolSearch {
				unmappedItemTypes[typ]++
				continue
			}
			toolUse, _ := convertResponsesToolSearchCallToClaude(item, names.claudeName(responsesToolSearchType), allocateClaudeToolUseID)
			if toolUse == nil {
				unmappedItemTypes[typ]++
				continue
			}
			appendToolUse(toolUse)

		case "tool_search_output":
			if !toolSearch {
				unmappedItemTypes[typ]++
				continue
			}
			rawID := strings.TrimSpace(item.Get("call_id").String())
			if rawID != "" {
				if _, exists := emittedToolResults[rawID]; exists {
					continue
				}
				emittedToolResults[rawID] = struct{}{}
			}
			claudeSearchID, paired := emittedRawToolUses[rawID]
			if rawID == "" || !paired {
				text := []byte(`{"type":"text","text":""}`)
				text, _ = ojson.SetBytes(text, "text", responsesToolSearchOutputText(item, names))
				appendParts("user", text)
				turnHasEmptyWebSearchResult = false
				continue
			}
			toolResultDoc := ojson.NewDoc([]byte(`{"type":"tool_result","tool_use_id":"","content":""}`))
			_ = toolResultDoc.Set("tool_use_id", claudeSearchID)
			_ = toolResultDoc.SetRawBytes("content", responsesToolSearchOutputContent(item, names, winners, nativeToolSearch))
			appendParts("user", toolResultDoc.Bytes())

		default:
			// Reachability guard: Claude only ever receives the item types this
			// switch handles. A new one means the client gained a capability
			// whose Claude counterpart still has to be decided, so make the gap
			// visible instead of dropping the turn content in silence.
			if typ := item.Get("type").String(); typ != "" && typ != "additional_tools" {
				// additional_tools is consumed later when building tools[], so it
				// is not dropped turn content and must not warn.
				unmappedItemTypes[typ]++
			}
		}
	}
	flushPendingMessage()
	// Every system-level input item that was not emitted as an in-place turn
	// (leading items, ineligible items, and queued items with no following user
	// message) becomes a top-level system block in its original source order.
	// Un-emitted additional_tools entries fall back to top-level tools[] below.
	unemittedInlineOverrides := map[string]responsesToolDescriptor{}
	for name, desc := range promotedInlineToolOverrides {
		unemittedInlineOverrides[name] = desc
	}
	for _, entry := range systemInputEntries {
		if entry.emitted {
			continue
		}
		if !entry.isToolAddition {
			systemBlocks = append(systemBlocks, entry.blocks...)
			continue
		}
		for _, desc := range entry.descriptors {
			// Keep the latest un-emitted declaration for each tool name.
			if prev, exists := unemittedInlineOverrides[desc.name]; !exists || desc.order > prev.order {
				unemittedInlineOverrides[desc.name] = desc
			}
		}
	}
	pendingSystemEntryIndices = nil
	if len(unemittedInlineOverrides) > 0 {
		// Strip only inline tool_addition blocks declared earlier than a promoted
		// or trailing un-emitted definition (order < overrideDesc.order), keeping
		// any later valid inline redefinitions intact.
		stripTargets := map[int]map[string]struct{}{}
		for name, overrideDesc := range unemittedInlineOverrides {
			occurrences, wasInline := emittedInlineOccurrencesByName[name]
			if !wasInline {
				continue
			}
			for _, occ := range occurrences {
				if occ.order >= overrideDesc.order {
					continue
				}
				delete(emittedInlineToolOrders, occ.order)
				if stripTargets[occ.msgIdx] == nil {
					stripTargets[occ.msgIdx] = map[string]struct{}{}
				}
				stripName := occ.claudeName
				if stripName == "" {
					stripName = names.claudeName(name)
				}
				stripTargets[occ.msgIdx][stripName] = struct{}{}
			}
		}
		if len(stripTargets) > 0 {
			messageBlocks = stripClaudeInlineToolAdditionBlocks(messageBlocks, stripTargets)
		}
	}
	// The structured-output instruction stays the last system block.
	formatResult := root.Get("text.format")
	if !formatResult.Exists() {
		formatResult = root.Get("response_format")
	}
	formatInstruction := common.BuildClaudeStructuredOutputInstruction(formatResult)
	if schema, ok := common.ClaudeOutputFormatSchema(modelName, formatResult); ok {
		_ = outDoc.Set("output_config.format.type", "json_schema")
		_ = outDoc.SetRaw("output_config.format.schema", schema.Raw)
		formatInstruction = common.BuildClaudeOutputFormatDescription(formatResult)
	}
	if formatInstruction != "" {
		appendSystemText(formatInstruction)
	}
	if len(unmappedItemTypes) > 0 {
		log.Warnf("responses->claude: dropped input items of unmapped types %v (model=%s)", unmappedItemTypes, modelName)
	}
	hadMessages := len(messageBlocks) > 0
	if !preserveEmptyThinkingBlocks {
		messageBlocks = stripTrailingClaudeThinkingBlocks(messageBlocks)
	}
	// Answer dangling tool_use blocks before the prefill check below so an
	// interrupted turn ends with a synthesized user tool_result instead of a
	// rejected assistant prefill on models that disallow it.
	messageBlocks = repairClaudeToolPairing(messageBlocks)
	if !preserveEmptyThinkingBlocks {
		messageBlocks = dropUnsupportedClaudeAssistantPrefill(modelName, messageBlocks)
	}
	if problems := claudeMessageInvariantProblems(messageBlocks); len(problems) > 0 {
		log.Warnf("responses->claude: message invariants violated after repair (model=%s): %s", modelName, strings.Join(problems, "; "))
	}
	// Preserve a minimal conversational turn for system-only inputs or when messages became empty
	// so downstream validation still sees a Claude-shaped request.
	if len(messageBlocks) == 0 && (len(systemBlocks) > 0 || hadMessages) {
		messageBlocks = append(messageBlocks, []byte(`{"role":"user","content":[{"type":"text","text":""}]}`))
	}
	common.SetRawArrayItemsDoc(outDoc, "messages", messageBlocks)
	if len(systemBlocks) > 0 {
		_ = outDoc.SetRawBytes("system", common.JoinRawArray(systemBlocks))
	}

	toolNameMap := map[string]string{}

	// Responses Lite puts tool definitions in input[].additional_tools. Select
	// one winner for each final name, while keeping the original order for the
	// tools that survive conversion. Mid-conversation additions already emitted
	// as inline tool_addition blocks stay out of top-level tools[].
	var toolItems [][]byte
	emittedTopLevelNames := map[string]struct{}{}
	// The deferred anchor goes between declared and discovered tools, so each
	// discovery only appends to tools[].
	anchorIndex := -1
	for _, descriptor := range allDescriptors {
		if _, emittedInline := emittedInlineToolOrders[descriptor.order]; emittedInline {
			continue
		}
		winner, ok := winners[descriptor.name]
		if !ok || winner.order != descriptor.order {
			continue
		}
		emitDescriptor := descriptor
		if overrideDesc, hasOverride := unemittedInlineOverrides[descriptor.name]; hasOverride {
			emitDescriptor = overrideDesc
		}
		claudeName := names.claudeName(emitDescriptor.name)
		tJSON, ok := convertResponsesToolDescriptorToClaude(emitDescriptor, claudeName)
		if !ok {
			continue
		}
		if nativeToolSearch && descriptor.sourcePriority == responsesDiscoveredToolPriority {
			if anchorIndex < 0 {
				anchorIndex = len(toolItems)
			}
			// Anthropic rejects cache_control on deferred tools.
			tDoc := ojson.NewDoc(tJSON)
			_ = tDoc.Delete("cache_control")
			_ = tDoc.Set("defer_loading", true)
			tJSON = tDoc.Bytes()
		}
		toolName := ojson.GetBytesNoCopy(tJSON, "name").String()
		if toolName != "" {
			includedToolNames[emitDescriptor.name] = struct{}{}
			includedToolNames[toolName] = struct{}{}
		}
		emittedTopLevelNames[emitDescriptor.name] = struct{}{}
		toolItems = append(toolItems, tJSON)
	}
	if len(unemittedInlineOverrides) > 0 {
		var extraOverrides []responsesToolDescriptor
		for name, desc := range unemittedInlineOverrides {
			if _, already := emittedTopLevelNames[name]; already {
				continue
			}
			extraOverrides = append(extraOverrides, desc)
		}
		sort.Slice(extraOverrides, func(i, j int) bool {
			return extraOverrides[i].order < extraOverrides[j].order
		})
		for _, desc := range extraOverrides {
			claudeName := names.claudeName(desc.name)
			tJSON, ok := convertResponsesToolDescriptorToClaude(desc, claudeName)
			if !ok {
				continue
			}
			toolName := ojson.GetBytesNoCopy(tJSON, "name").String()
			if toolName != "" {
				includedToolNames[desc.name] = struct{}{}
				includedToolNames[toolName] = struct{}{}
			}
			toolItems = append(toolItems, tJSON)
		}
	}
	if nativeToolSearch && (!allowedToolsActive || anchorIndex >= 0) {
		if anchorIndex < 0 {
			anchorIndex = len(toolItems)
		}
		if anchor, ok := responsesDeferredAnchorTool(toolItems, includedToolNames); ok {
			toolItems = append(toolItems[:anchorIndex], append([][]byte{anchor}, toolItems[anchorIndex:]...)...)
		}
	}
	toolNameMapWinners := winners
	if inlineAdditionalTools {
		toolNameMapWinners = responsesActiveToolWinnersForRequest(root, allDescriptors, firstConversationItemIndex)
	}
	toolNameMap = responsesToolNameMapWithWinners(allDescriptors, toolNameMapWinners, includedToolNames)
	if len(toolItems) > 0 {
		_ = outDoc.SetRawBytes("tools", common.JoinRawArray(toolItems))
	}
	hasTools := len(toolItems) > 0 || len(emittedInlineToolOrders) > 0

	// Map tool_choice similar to Chat Completions translator (optional in docs, safe to handle)
	toolChoiceNone := false
	forcedToolFilteredOut := false
	if toolChoice := root.Get("tool_choice"); toolChoice.Exists() && toolChoice.Type != ojson.Null {
		switch toolChoice.Type {
		case ojson.String:
			switch toolChoice.String() {
			case "auto":
				if hasTools {
					_ = outDoc.SetRaw("tool_choice", `{"type":"auto"}`)
				}
			case "none":
				toolChoiceNone = true
				if hasTools {
					_ = outDoc.SetRaw("tool_choice", `{"type":"none"}`)
				}
			case "required":
				if len(includedToolNames) > 0 {
					_ = outDoc.SetRaw("tool_choice", `{"type":"any"}`)
				} else {
					forcedToolFilteredOut = true
				}
			}
		case ojson.JSON:
			choiceType := strings.TrimSpace(toolChoice.Get("type").String())
			switch choiceType {
			case "none":
				toolChoiceNone = true
				if hasTools {
					_ = outDoc.SetRaw("tool_choice", `{"type":"none"}`)
				}
			case "auto":
				if hasTools {
					_ = outDoc.SetRaw("tool_choice", `{"type":"auto"}`)
				}
			case "allowed_tools":
				if !allowedToolsModeValid || !hasTools {
					// Fail closed when allowed_tools has an unknown mode or no matching tools.
					toolChoiceNone = true
				} else {
					switch allowedToolsMode {
					case "none":
						toolChoiceNone = true
						_ = outDoc.SetRaw("tool_choice", `{"type":"none"}`)
					case "required", "any":
						_ = outDoc.SetRaw("tool_choice", `{"type":"any"}`)
					default:
						_ = outDoc.SetRaw("tool_choice", `{"type":"auto"}`)
					}
				}
			case "function", "custom":
				fn := toolChoice.Get("function.name").String()
				if fn == "" {
					fn = toolChoice.Get("custom.name").String()
				}
				if fn == "" {
					fn = toolChoice.Get("name").String()
				}
				namespaceName := toolChoice.Get("namespace").String()
				if namespaceName == "" {
					namespaceName = toolChoice.Get("function.namespace").String()
				}
				if namespaceName == "" {
					namespaceName = toolChoice.Get("custom.namespace").String()
				}
				if namespaceName != "" {
					fn = qualifyResponsesNamespaceToolName(namespaceName, fn)
				}
				if mappedName := toolNameMap[fn]; mappedName != "" {
					fn = mappedName
				}
				if _, ok := includedToolNames[fn]; ok {
					toolChoiceJSON := []byte(`{"name":"","type":"tool"}`)
					toolChoiceJSON, _ = ojson.SetBytes(toolChoiceJSON, "name", names.claudeName(fn))
					_ = outDoc.SetRawBytes("tool_choice", toolChoiceJSON)
				} else {
					forcedToolFilteredOut = true
				}
			default:
				if choiceType != "" {
					if _, ok := includedToolNames[choiceType]; !ok {
						forcedToolFilteredOut = true
					}
				}
			}
		default:

		}
	}

	// parallel_tool_calls=false maps to Anthropic's disable_parallel_tool_use,
	// mirroring the Chat Completions translator. It is not added when the
	// effective choice is none, when no tool survived conversion, or when a
	// forced tool was filtered out (no tool_choice was produced for it).
	if parallelToolCalls := root.Get("parallel_tool_calls"); parallelToolCalls.Type == ojson.False && !toolChoiceNone && !forcedToolFilteredOut && hasTools {
		if choice := outDoc.Get("tool_choice"); choice.Exists() {
			if choice.Get("type").String() != "none" {
				_ = outDoc.Set("tool_choice.disable_parallel_tool_use", true)
			}
		} else {
			_ = outDoc.SetRaw("tool_choice", `{"type":"auto","disable_parallel_tool_use":true}`)
		}
	}

	if errDrops := drops.Err(); errDrops != nil {
		return thinking.ApplyTranslatedSummaryToClaude(outDoc.Bytes(), rawJSON, "openai-response", modelName), errDrops
	}
	return thinking.ApplyTranslatedSummaryToClaude(outDoc.Bytes(), rawJSON, "openai-response", modelName), toolOutputErr
}

func defaultClaudeResponsesMaxTokensForModel(modelName string) int {
	normalized := strings.ToLower(strings.TrimSpace(modelName))
	maxTokens := defaultClaudeResponsesMaxTokens
	if strings.Contains(normalized, "fable") {
		maxTokens = defaultFableResponsesMaxTokens
	}
	info := registry.LookupModelInfo(modelName, "claude")
	if info == nil || info.MaxCompletionTokens <= 0 {
		return maxTokens
	}
	// Fable keeps its conservative omitted-field ceiling. Every other registered
	// model uses its output limit, including when that limit is above the
	// historical 32000 default.
	if strings.Contains(normalized, "fable") && info.MaxCompletionTokens >= maxTokens {
		return maxTokens
	}
	return info.MaxCompletionTokens
}

// isResponsesSystemLevelRole reports whether an input item carries system-level
// authority. The Responses API ranks developer and system instructions above
// user content, so both map to Claude's system slot rather than a user turn.
func isResponsesSystemLevelRole(role string) bool {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "system", "developer":
		return true
	default:
		return false
	}
}

// WithTopLevelSystemItems pins, for one request, whether every system-level
// input item becomes a top-level system block. The executor sets it before
// translation for upstreams where an in-place role=system turn cannot be used:
// models that reject the turn, strict cloaking (which drops every caller system
// instruction) and requests whose mid-conversation system turns are rebuilt
// into the system field.
func WithTopLevelSystemItems(ctx context.Context, topLevel bool) context.Context {
	return common.WithClaudeTopLevelSystemItems(ctx, topLevel)
}

// topLevelSystemItemsFor returns the value pinned in ctx or, when ctx carries
// none, whether modelName rejects mid-conversation role=system turns.
func topLevelSystemItemsFor(ctx context.Context, modelName string) bool {
	return common.ClaudeTopLevelSystemItemsFor(ctx, modelName)
}

type inlineAdditionalToolsContextKey struct{}

// WithInlineAdditionalTools pins, for one request, whether mid-conversation
// input[].additional_tools items are emitted in place as role=system
// tool_addition blocks (inline-tools-2026-09-15) instead of being merged into
// top-level tools[]. It defaults to false so callers and executors without
// inline-tools support keep the top-level fallback.
func WithInlineAdditionalTools(ctx context.Context, enabled bool) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, inlineAdditionalToolsContextKey{}, enabled)
}

func inlineAdditionalToolsFor(ctx context.Context) bool {
	if ctx != nil {
		if enabled, ok := ctx.Value(inlineAdditionalToolsContextKey{}).(bool); ok {
			return enabled
		}
	}
	return false
}

// responsesSystemItemToClaudeBlocks converts one system-level input item into
// Claude system blocks: one text block per non-blank text part, a blank part's
// cache_control moved to the preceding block, the item's cache_control on its
// last block, and a typed marker for each unsupported part so the executor can
// report it instead of dropping it.
func responsesSystemItemToClaudeBlocks(item ojson.Result) [][]byte {
	var blockDocs []*ojson.Doc
	attachCacheControlToLast := func(source ojson.Result) {
		if !source.Get("cache_control").Exists() || len(blockDocs) == 0 {
			return
		}
		lastDoc := blockDocs[len(blockDocs)-1]
		if !lastDoc.Get("cache_control").Exists() {
			attachClaudeCacheControlDoc(lastDoc, source)
		}
	}
	appendText := func(text string, cacheSource ojson.Result) {
		if strings.TrimSpace(text) == "" {
			attachCacheControlToLast(cacheSource)
			return
		}
		blockDoc := ojson.NewDoc([]byte(`{"type":"text","text":""}`))
		_ = blockDoc.Set("text", text)
		if cacheSource.Exists() {
			attachClaudeCacheControlDoc(blockDoc, cacheSource)
		}
		blockDocs = append(blockDocs, blockDoc)
	}
	content := item.Get("content")
	if content.Type == ojson.String {
		appendText(content.String(), ojson.Result{})
	} else if content.IsArray() {
		content.ForEach(func(_, part ojson.Result) bool {
			switch part.Get("type").String() {
			case "input_text", "output_text", "text":
				appendText(part.Get("text").String(), part)
			default:
				if blockDoc := responsesSystemUnsupportedBlockDoc(part); blockDoc != nil {
					blockDocs = append(blockDocs, blockDoc)
				}
			}
			return true
		})
	}
	attachCacheControlToLast(item)
	if len(blockDocs) == 0 {
		return nil
	}
	blocks := make([][]byte, len(blockDocs))
	for i, blockDoc := range blockDocs {
		blocks[i] = blockDoc.Bytes()
	}
	return blocks
}

func hasValidClaudeCacheControl(src ojson.Result) bool {
	cc := src.Get("cache_control")
	if !cc.Exists() || cc.Type == ojson.Null || !cc.IsObject() {
		return false
	}
	typ := cc.Get("type")
	return typ.Type == ojson.String && typ.String() == "ephemeral"
}

func attachClaudeCacheControlDoc(doc *ojson.Doc, src ojson.Result) bool {
	if doc == nil || !hasValidClaudeCacheControl(src) {
		return false
	}
	switch doc.Get("type").String() {
	case "thinking", "redacted_thinking":
		return false
	case "text":
		if strings.TrimSpace(doc.Get("text").String()) == "" {
			return false
		}
	}
	return doc.SetRaw("cache_control", src.Get("cache_control").Raw) == nil
}

// isResponsesMessageItem reports whether an input item is a message, which is
// the only item shape that can become a role=system turn.
func isResponsesMessageItem(item ojson.Result) bool {
	typ := item.Get("type").String()
	return typ == "" || typ == "message"
}

// claudeBlocksAreAllText reports whether blocks is non-empty and holds only
// text blocks, the content a role=system turn can carry besides tool changes.
func claudeBlocksAreAllText(blocks [][]byte) bool {
	if len(blocks) == 0 {
		return false
	}
	for _, block := range blocks {
		if ojson.GetBytesNoCopy(block, "type").String() != "text" {
			return false
		}
	}
	return true
}

// dropUnsupportedClaudeAssistantPrefill removes a trailing assistant message for
// Claude model families that reject assistant message prefill (e.g., Fable,
// Opus 5, Sonnet 4.6, Haiku 5.5), except when the message ends on a server-tool
// block (server_tool_use or web_search_tool_result) from a pause_turn response
// that the continuation must send back.
func dropUnsupportedClaudeAssistantPrefill(modelName string, messages [][]byte) [][]byte {
	if !claudeModelRejectsAssistantPrefill(modelName) || len(messages) == 0 {
		return messages
	}
	last := util.ParseGJSONBytesNoCopy(messages[len(messages)-1])
	if !strings.EqualFold(strings.TrimSpace(last.Get("role").String()), "assistant") {
		return messages
	}
	if claudeAssistantMessageEndsWithPausedServerTool(last) {
		return messages
	}
	return messages[:len(messages)-1]
}

func claudeAssistantMessageEndsWithPausedServerTool(message ojson.Result) bool {
	content := message.Get("content")
	if !content.IsArray() {
		return false
	}
	parts := content.Array()
	if len(parts) == 0 {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(parts[len(parts)-1].Get("type").String())) {
	case "server_tool_use", "web_search_tool_result":
		return true
	}
	// Also preserve a trailing assistant message when an earlier server_tool_use
	// remains unresolved (no matching web_search_tool_result in the same turn).
	var resolved map[string]struct{}
	for _, part := range parts {
		if strings.EqualFold(strings.TrimSpace(part.Get("type").String()), "web_search_tool_result") {
			if id := strings.TrimSpace(part.Get("tool_use_id").String()); id != "" {
				if resolved == nil {
					resolved = make(map[string]struct{})
				}
				resolved[id] = struct{}{}
			}
		}
	}
	for _, part := range parts {
		if strings.EqualFold(strings.TrimSpace(part.Get("type").String()), "server_tool_use") {
			if id := strings.TrimSpace(part.Get("id").String()); id != "" {
				if _, ok := resolved[id]; !ok {
					return true
				}
			}
		}
	}
	return false
}

// stripTrailingClaudeThinkingBlocks removes trailing thinking and
// redacted_thinking blocks from the final assistant message. Anthropic rejects
// requests whose final assistant content block is thinking. If no content
// blocks remain after stripping, the assistant message itself is dropped.
func stripTrailingClaudeThinkingBlocks(messages [][]byte) [][]byte {
	if len(messages) == 0 {
		return messages
	}
	lastIdx := len(messages) - 1
	last := util.ParseGJSONBytesNoCopy(messages[lastIdx])
	if !strings.EqualFold(strings.TrimSpace(last.Get("role").String()), "assistant") {
		return messages
	}
	content := last.Get("content")
	if !content.IsArray() {
		return messages
	}
	parts := content.Array()
	end := len(parts)
	for end > 0 {
		partType := strings.TrimSpace(parts[end-1].Get("type").String())
		if partType == "thinking" || partType == "redacted_thinking" {
			end--
		} else {
			break
		}
	}
	if end == len(parts) {
		return messages
	}
	if end == 0 {
		return messages[:lastIdx]
	}
	remainingParts := make([][]byte, end)
	for i := 0; i < end; i++ {
		remainingParts[i] = []byte(parts[i].Raw)
	}
	var updatedMsg []byte
	if end == 1 {
		part := parts[0]
		if part.Get("type").String() == "text" && !part.Get("cache_control").Exists() && !part.Get("citations").Exists() {
			updatedMsg, _ = ojson.SetBytes(messages[lastIdx], "content", part.Get("text").String())
		} else {
			updatedMsg, _ = ojson.SetRawBytes(messages[lastIdx], "content", common.JoinRawArray(remainingParts))
		}
	} else {
		updatedMsg, _ = ojson.SetRawBytes(messages[lastIdx], "content", common.JoinRawArray(remainingParts))
	}
	messages[lastIdx] = updatedMsg
	return messages
}

// claudeModelRejectsAssistantPrefill reports whether a Claude model family
// disallows trailing assistant prefill in its conversation history.
func claudeModelRejectsAssistantPrefill(modelName string) bool {
	normalized := strings.ToLower(strings.TrimSpace(modelName))
	// Provider namespaces are not part of the model family.
	if index := strings.LastIndexByte(normalized, '/'); index >= 0 {
		normalized = normalized[index+1:]
	}
	normalized = strings.TrimPrefix(normalized, "claude-")
	tokens := strings.Split(strings.ReplaceAll(normalized, ".", "-"), "-")
	if tokens[0] == "fable" {
		return true
	}
	if len(tokens) < 2 || (tokens[0] != "opus" && tokens[0] != "sonnet" && tokens[0] != "haiku") {
		return false
	}
	parseVersion := func(token string) int {
		// Eight-digit snapshot dates must never be treated as versions.
		if token == "" || len(token) >= 8 {
			return -1
		}
		for _, digit := range token {
			if digit < '0' || digit > '9' {
				return -1
			}
		}
		version, errAtoi := strconv.Atoi(token)
		if errAtoi != nil {
			return -1
		}
		return version
	}
	major := parseVersion(tokens[1])
	if major >= 5 {
		return true
	}
	return tokens[0] == "sonnet" && major == 4 && len(tokens) > 2 && parseVersion(tokens[2]) >= 6
}

// responsesSystemUnsupportedBlock represents a system-level content part that
// Claude cannot carry. Anthropic accepts text only in the top-level system field
// ("system.<i>.type: Input should be 'text'") and text, tool_addition and
// tool_removal in a role=system message, so images, files and unknown part types
// have no lossless mapping. The part is preserved as a typed marker instead of
// being dropped: silently discarding operator instructions is worse than a
// rejected request, and the marker lets the Claude executor fail the request with
// the offending type named. The original payload is not copied because the
// request can never succeed.
func responsesSystemUnsupportedBlockDoc(part ojson.Result) *ojson.Doc {
	partType := strings.TrimSpace(part.Get("type").String())
	if partType == "" {
		return nil
	}
	blockDoc := ojson.NewDoc([]byte(`{"type":""}`))
	_ = blockDoc.Set("type", partType)
	return blockDoc
}

// convertResponsesReasoningToClaudeThinking rebuilds one Claude thinking block
// from a Responses reasoning item so a replayed conversation keeps its chain of
// thought. Anthropic requires a signature on every thinking block and rejects an
// absent or empty one, so an item whose encrypted_content is missing or belongs
// to another provider is dropped rather than replayed as an unsigned block.
// Compatibility mode explicitly keeps the original opaque value as the
// signature for upstreams that use a provider-specific signature format.
// Anthropic does not verify the text against the signature, which is what makes
// the summarized text safe to restore alongside it.
func convertResponsesReasoningToClaudeThinking(item ojson.Result, preserveEmptyThinkingBlocks ...bool) []byte {
	encrypted := item.Get("encrypted_content").String()
	preserveEmpty := len(preserveEmptyThinkingBlocks) > 0 && preserveEmptyThinkingBlocks[0]
	if data, isRedacted := responsesRedactedThinkingData(encrypted); isRedacted {
		if data == "" {
			return nil
		}
		redactedPart := []byte(`{"type":"redacted_thinking","data":""}`)
		redactedPart, _ = ojson.SetBytes(redactedPart, "data", data)
		return redactedPart
	}

	signature, ok := sigcompat.CompatibleSignatureForProvider(sigcompat.SignatureProviderClaude, encrypted)
	if !ok {
		if !preserveEmpty {
			return nil
		}
		signature = encrypted
	}

	thinkingText := responsesReasoningText(item)
	thinkingPartDoc := ojson.NewDoc([]byte(`{"type":"thinking","thinking":"","signature":""}`))
	_ = thinkingPartDoc.Set("thinking", thinkingText)
	_ = thinkingPartDoc.Set("signature", signature)
	return thinkingPartDoc.Bytes()
}

// parseClaudeReasoningItemID extracts the Claude response ID and content block
// index from a reasoning item id formatted as rs_<response id>_<block index>
// by the Claude -> Responses translator. Other ids return ok=false.
func parseClaudeReasoningItemID(itemID string) (string, int, bool) {
	rest, ok := strings.CutPrefix(itemID, "rs_")
	if !ok {
		return "", -1, false
	}
	sep := strings.LastIndexByte(rest, '_')
	if sep <= 0 {
		return "", -1, false
	}
	responseID := rest[:sep]
	if strings.TrimSpace(responseID) == "" {
		return "", -1, false
	}
	indexStr := rest[sep+1:]
	if indexStr == "" {
		return "", -1, false
	}
	for i := 0; i < len(indexStr); i++ {
		if indexStr[i] < '0' || indexStr[i] > '9' {
			return "", -1, false
		}
	}
	blockIndex, errAtoi := strconv.Atoi(indexStr)
	if errAtoi != nil {
		return "", -1, false
	}
	return responseID, blockIndex, true
}

// responsesRedactedThinkingData reports whether encrypted_content carries an
// Anthropic redacted_thinking payload and returns that payload.
func responsesRedactedThinkingData(encryptedContent string) (string, bool) {
	trimmed := strings.TrimSpace(encryptedContent)
	if !strings.HasPrefix(trimmed, ClaudeResponsesRedactedThinkingPrefix) {
		return "", false
	}
	return strings.TrimSpace(strings.TrimPrefix(trimmed, ClaudeResponsesRedactedThinkingPrefix)), true
}

// responsesReasoningText collects the reasoning text of a Responses item. OpenAI
// splits it across summary[] parts of type summary_text and content[] parts of
// type reasoning_text. Claude only ever produces summaries, but callers echo the
// item back through whichever array their SDK models, so both are read. content[]
// is only consulted when summary[] carried nothing, otherwise a client that
// mirrors the text into both arrays would replay it twice.
func responsesReasoningText(item ojson.Result) string {
	if text := responsesReasoningPartsText(item.Get("summary")); text != "" {
		return text
	}
	return responsesReasoningPartsText(item.Get("content"))
}

func responsesReasoningPartsText(parts ojson.Result) string {
	if !parts.Exists() || !parts.IsArray() {
		return ""
	}
	var builder strings.Builder
	parts.ForEach(func(_, part ojson.Result) bool {
		if text := part.Get("text"); text.Exists() {
			builder.WriteString(text.String())
		} else if part.Type == ojson.String {
			builder.WriteString(part.String())
		}
		return true
	})
	return builder.String()
}

// claudeThinkingSeparatorForToolUse returns the most recent thinking block when
// the buffered assistant content ends with a server tool result, so the
// tool-use run that follows keeps a thinking block of its own. Upstreams that
// enforce Anthropic's thinking replay rules reject a tool_use glued directly
// onto a web_search_tool_result, while native Claude output always carries a
// fresh thinking block before the continued segment.
func claudeThinkingSeparatorForToolUse(parts [][]byte) []byte {
	if len(parts) == 0 {
		return nil
	}
	if ojson.GetBytesNoCopy(parts[len(parts)-1], "type").String() != "web_search_tool_result" {
		return nil
	}
	for index := len(parts) - 1; index >= 0; index-- {
		if ojson.GetBytesNoCopy(parts[index], "type").String() == "thinking" {
			return parts[index]
		}
	}
	return nil
}

func isResponsesStructuredToolOutputPart(part ojson.Result) bool {
	if !part.IsObject() {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(part.Get("type").String())) {
	case "input_text", "output_text", "input_image", "input_file", "file", "input_audio", "audio", "input_video", "video":
		return true
	case "text":
		return part.Get("text").Type == ojson.String
	default:
		return false
	}
}

func unsupportedResponsesToolPartType(part ojson.Result) string {
	ptype := strings.TrimSpace(part.Get("type").String())
	switch strings.ToLower(ptype) {
	case "input_file", "file", "input_audio", "audio", "input_video", "video", "input_image":
		return ptype
	default:
		return ""
	}
}

func responsesToolOutputItems(output ojson.Result) ([]ojson.Result, bool) {
	if !output.Exists() {
		return nil, false
	}
	if output.IsArray() {
		return output.Array(), true
	}
	if isResponsesStructuredToolOutputPart(output) {
		return []ojson.Result{output}, true
	}
	return nil, false
}

func applyResponsesToolResultContentDoc(toolResultDoc *ojson.Doc, output ojson.Result) (ojson.Result, error) {
	if items, ok := responsesToolOutputItems(output); ok {
		var partsJSON [][]byte
		hasImage := false
		hasFile := false
		droppedEmptyPart := false
		var unsupportedType string
		var lastPartCacheSource ojson.Result
		for _, part := range items {
			partJSON := convertResponsesContentPartToClaude(part)
			if len(partJSON) == 0 {
				if unsupportedType == "" {
					unsupportedType = unsupportedResponsesToolPartType(part)
				}
				continue
			}
			if hasValidClaudeCacheControl(part) {
				lastPartCacheSource = part
			}
			if !contentPartHasVisibleContent(partJSON) {
				droppedEmptyPart = true
				continue
			}
			partsJSON = append(partsJSON, partJSON)
			partType := util.ParseGJSONBytesNoCopy(partJSON).Get("type").String()
			if partType == "image" {
				hasImage = true
			}
			if partType == "document" {
				hasFile = true
			}
		}
		if unsupportedType != "" {
			return ojson.Result{}, &common.UnsupportedPartError{Type: unsupportedType}
		}
		if len(partsJSON) == 0 {
			if droppedEmptyPart {
				_ = toolResultDoc.Set("content", "")
				return lastPartCacheSource, nil
			}
			if output.IsArray() {
				_ = toolResultDoc.Set("content", output.Raw)
			} else {
				_ = toolResultDoc.Set("content", output.String())
			}
			return lastPartCacheSource, nil
		}
		if len(partsJSON) == 1 && !hasImage && !hasFile {
			textPart := util.ParseGJSONBytesNoCopy(partsJSON[0])
			if textPart.Get("type").String() == "text" {
				_ = toolResultDoc.Set("content", textPart.Get("text").String())
				return lastPartCacheSource, nil
			}
		}
		_ = toolResultDoc.SetRawBytes("content", common.JoinRawArray(partsJSON))
		return lastPartCacheSource, nil
	}
	_ = toolResultDoc.Set("content", output.String())
	return ojson.Result{}, nil
}

// claudeMessageInvariantProblems reports shapes Anthropic rejects. It only
// describes; repairClaudeToolPairing already fixes the cases it knows about,
// so anything reported here is a new history shape worth investigating from
// the proxy log instead of from an upstream 400.
func claudeMessageInvariantProblems(messages [][]byte) []string {
	var problems []string
	if len(messages) > 0 && ojson.GetBytesNoCopy(messages[0], "role").String() != "user" {
		problems = append(problems, "first message is not user")
	}
	for i, msg := range messages {
		role := ojson.GetBytesNoCopy(msg, "role").String()
		content := ojson.GetBytesNoCopy(msg, "content")
		switch role {
		case "assistant":
			var toolUseIDs []string
			content.ForEach(func(_, block ojson.Result) bool {
				if block.Get("type").String() == "tool_use" {
					toolUseIDs = append(toolUseIDs, block.Get("id").String())
				}
				return true
			})
			if len(toolUseIDs) == 0 {
				continue
			}
			if i+1 >= len(messages) || ojson.GetBytesNoCopy(messages[i+1], "role").String() != "user" {
				problems = append(problems, "messages["+strconv.Itoa(i)+"] tool_use has no following user message")
				continue
			}
			next := ojson.GetBytesNoCopy(messages[i+1], "content")
			answered := map[string]struct{}{}
			next.ForEach(func(_, block ojson.Result) bool {
				if block.Get("type").String() == "tool_result" {
					answered[block.Get("tool_use_id").String()] = struct{}{}
				}
				return true
			})
			for _, id := range toolUseIDs {
				if _, ok := answered[id]; !ok {
					problems = append(problems, "messages["+strconv.Itoa(i)+"] tool_use "+id+" has no tool_result in messages["+strconv.Itoa(i+1)+"]")
				}
			}
		case "user":
			var previous ojson.Result
			if i > 0 {
				previous = ojson.GetBytesNoCopy(messages[i-1], "content")
			}
			toolUses := map[string]struct{}{}
			previous.ForEach(func(_, block ojson.Result) bool {
				if block.Get("type").String() == "tool_use" {
					toolUses[block.Get("id").String()] = struct{}{}
				}
				return true
			})
			leading := true
			content.ForEach(func(_, block ojson.Result) bool {
				if block.Get("type").String() == "tool_result" {
					if !leading {
						problems = append(problems, "messages["+strconv.Itoa(i)+"] tool_result after non-tool_result block")
					}
					if _, ok := toolUses[block.Get("tool_use_id").String()]; !ok {
						problems = append(problems, "messages["+strconv.Itoa(i)+"] tool_result "+block.Get("tool_use_id").String()+" has no tool_use in the previous message")
					}
				} else {
					leading = false
				}
				return true
			})
		}
	}
	return problems
}

// repairClaudeToolPairing enforces the Anthropic invariant that every
// assistant tool_use is answered by a tool_result at the start of the very
// next user message, and that every tool_result references a tool_use in the
// immediately preceding assistant message. Histories break it in practice
// when a session dies while a tool runs (tool_use with no output), when
// standalone context is injected ahead of a real tool output (text before
// tool_result), or when a delayed output lands after an intervening
// assistant message. Missing results are synthesized as errors and orphan
// results fold into plain text so the model can carry on.
func repairClaudeToolPairing(messages [][]byte) [][]byte {
	if len(messages) == 0 {
		return messages
	}
	prevToolUseIDs := map[string]struct{}{}
	out := make([][]byte, 0, len(messages)+1)
	for i := 0; i < len(messages); i++ {
		msg := messages[i]
		role := ojson.GetBytesNoCopy(msg, "role").String()
		content := ojson.GetBytesNoCopy(msg, "content")

		if role == "user" {
			// Fold tool_result blocks that do not answer a tool_use in the
			// immediately preceding assistant message into plain text, and move
			// the real ones ahead of any other content.
			rebuilt, changed := normalizeClaudeToolResultMessage(msg, prevToolUseIDs)
			if changed {
				msg = rebuilt
				content = ojson.GetBytesNoCopy(msg, "content")
				if i < len(messages) {
					messages[i] = msg
				}
			}
		}

		out = append(out, msg)

		prevToolUseIDs = map[string]struct{}{}
		if role == "assistant" {
			var toolUseIDs []string
			content.ForEach(func(_, block ojson.Result) bool {
				if block.Get("type").String() == "tool_use" {
					if id := block.Get("id").String(); id != "" {
						toolUseIDs = append(toolUseIDs, id)
						prevToolUseIDs[id] = struct{}{}
					}
				}
				return true
			})
			if len(toolUseIDs) == 0 {
				continue
			}

			hasNextUser := i+1 < len(messages) && ojson.GetBytesNoCopy(messages[i+1], "role").String() == "user"
			answered := map[string]struct{}{}
			if hasNextUser {
				ojson.GetBytesNoCopy(messages[i+1], "content").ForEach(func(_, block ojson.Result) bool {
					if block.Get("type").String() == "tool_result" {
						answered[block.Get("tool_use_id").String()] = struct{}{}
					}
					return true
				})
			}

			var synthesized [][]byte
			for _, id := range toolUseIDs {
				if _, ok := answered[id]; ok {
					continue
				}
				part := []byte(`{"type":"tool_result","tool_use_id":"","is_error":true,"content":"Tool call was interrupted before any output was recorded."}`)
				part, _ = ojson.SetBytes(part, "tool_use_id", id)
				synthesized = append(synthesized, part)
			}
			if len(synthesized) == 0 {
				continue
			}

			if hasNextUser {
				// Prepend the missing results so tool_result blocks still lead
				// the existing user message.
				next := messages[i+1]
				nextContent := ojson.GetBytesNoCopy(next, "content")
				parts := synthesized
				if nextContent.IsArray() {
					nextContent.ForEach(func(_, block ojson.Result) bool {
						parts = append(parts, []byte(block.Raw))
						return true
					})
				} else if nextContent.Type == ojson.String {
					textPart := []byte(`{"type":"text","text":""}`)
					textPart, _ = ojson.SetBytes(textPart, "text", nextContent.String())
					parts = append(parts, textPart)
				}
				userMsg := []byte(`{"role":"user","content":[]}`)
				userMsg, _ = ojson.SetRawBytes(userMsg, "content", common.JoinRawArray(parts))
				messages[i+1] = userMsg
			} else {
				userMsg := []byte(`{"role":"user","content":[]}`)
				userMsg, _ = ojson.SetRawBytes(userMsg, "content", common.JoinRawArray(synthesized))
				out = append(out, userMsg)
			}
		}
	}
	return out
}

// normalizeClaudeToolResultMessage rebuilds a user message so tool_result
// blocks lead the content and any tool_result that does not answer a tool_use
// in the immediately preceding assistant message folds into plain text.
// answeredIDs lists the ids allowed to stay tool_result blocks.
func normalizeClaudeToolResultMessage(msg []byte, answeredIDs map[string]struct{}) ([]byte, bool) {
	content := ojson.GetBytesNoCopy(msg, "content")
	if !content.IsArray() {
		return msg, false
	}
	var resultParts, otherParts [][]byte
	seenOther := false
	changed := false
	content.ForEach(func(_, block ojson.Result) bool {
		raw := []byte(block.Raw)
		if block.Get("type").String() == "tool_result" {
			if _, ok := answeredIDs[block.Get("tool_use_id").String()]; !ok {
				changed = true
				seenOther = true
				foldedParts := toolResultTextParts(block)
				if len(foldedParts) == 0 {
					// An empty orphan result folds to nothing, so keep an
					// explicit marker instead of producing an empty user
					// message that Anthropic also rejects.
					foldedParts = [][]byte{[]byte(`{"type":"text","text":"Tool result was empty."}`)}
				}
				if block.Get("cache_control").Exists() {
					lastIdx := len(foldedParts) - 1
					lastDoc := ojson.NewDoc(foldedParts[lastIdx])
					if !lastDoc.Get("cache_control").Exists() && attachClaudeCacheControlDoc(lastDoc, block) {
						foldedParts[lastIdx] = lastDoc.Bytes()
					}
				}
				otherParts = append(otherParts, foldedParts...)
				return true
			}
			resultParts = append(resultParts, raw)
			if seenOther {
				changed = true
			}
			return true
		}
		seenOther = true
		otherParts = append(otherParts, raw)
		return true
	})
	if !changed {
		return msg, false
	}
	parts := make([][]byte, 0, len(resultParts)+len(otherParts))
	parts = append(parts, resultParts...)
	parts = append(parts, otherParts...)
	userMsg := []byte(`{"role":"user","content":[]}`)
	userMsg, _ = ojson.SetRawBytes(userMsg, "content", common.JoinRawArray(parts))
	return userMsg, true
}

// toolResultTextParts folds an orphan tool_result block into plain text parts
// so it can ride along as ordinary user content. Empty text parts are
// filtered out; when nothing visible remains it returns nil so the caller
// can substitute a marker instead of emitting empty text blocks that
// Anthropic rejects.
func toolResultTextParts(block ojson.Result) [][]byte {
	content := block.Get("content")
	if content.IsArray() {
		var parts [][]byte
		content.ForEach(func(_, part ojson.Result) bool {
			raw := []byte(part.Raw)
			if part.Get("type").String() == "" {
				raw, _ = ojson.SetBytes(raw, "type", "text")
			}
			if !contentPartHasVisibleContent(raw) {
				return true
			}
			parts = append(parts, raw)
			return true
		})
		if len(parts) > 0 {
			return parts
		}
		return nil
	}
	text := content.String()
	if strings.TrimSpace(text) == "" {
		return nil
	}
	part := []byte(`{"type":"text","text":""}`)
	part, _ = ojson.SetBytes(part, "text", text)
	return [][]byte{part}
}

// convertResponsesStandaloneToolOutputToClaudeText renders a tool output that
// has no matching tool_use as ordinary user content blocks.
func convertResponsesStandaloneToolOutputToClaudeText(outputItem, output ojson.Result) ([][]byte, error) {
	var droppedPartCacheSource ojson.Result
	if items, ok := responsesToolOutputItems(output); ok {
		var partDocs []*ojson.Doc
		var unsupportedType string
		for _, part := range items {
			partJSON := convertResponsesContentPartToClaude(part)
			if len(partJSON) == 0 {
				if unsupportedType == "" {
					unsupportedType = unsupportedResponsesToolPartType(part)
				}
				continue
			}
			// Drop empty text parts so a mixed array never emits blocks
			// Anthropic rejects; images and documents always count.
			if !contentPartHasVisibleContent(partJSON) {
				if len(partDocs) > 0 {
					prevDoc := partDocs[len(partDocs)-1]
					if !prevDoc.Get("cache_control").Exists() {
						attachClaudeCacheControlDoc(prevDoc, part)
					}
				} else if hasValidClaudeCacheControl(part) {
					droppedPartCacheSource = part
				}
				continue
			}
			partDoc := ojson.NewDoc(partJSON)
			attachClaudeCacheControlDoc(partDoc, part)
			partDocs = append(partDocs, partDoc)
		}
		if unsupportedType != "" {
			return nil, &common.UnsupportedPartError{Type: unsupportedType}
		}
		if len(partDocs) > 0 {
			lastDoc := partDocs[len(partDocs)-1]
			if !lastDoc.Get("cache_control").Exists() {
				attachClaudeCacheControlDoc(lastDoc, outputItem)
			}
			partsJSON := make([][]byte, len(partDocs))
			for i, doc := range partDocs {
				partsJSON[i] = doc.Bytes()
			}
			return partsJSON, nil
		}
	}
	text := output.String()
	if output.IsArray() || isResponsesStructuredToolOutputPart(output) || strings.TrimSpace(text) == "" {
		// An empty standalone output still needs a block so the user message
		// it joins never degenerates to an empty content array. The IsArray
		// guard keeps the raw array dump from leaking in as literal text when
		// every converted part was empty.
		fallbackDoc := ojson.NewDoc([]byte(`{"type":"text","text":"Tool result was empty."}`))
		if !attachClaudeCacheControlDoc(fallbackDoc, droppedPartCacheSource) {
			attachClaudeCacheControlDoc(fallbackDoc, outputItem)
		}
		return [][]byte{fallbackDoc.Bytes()}, nil
	}
	contentDoc := ojson.NewDoc([]byte(`{"type":"text","text":""}`))
	_ = contentDoc.Set("text", text)
	attachClaudeCacheControlDoc(contentDoc, outputItem)
	return [][]byte{contentDoc.Bytes()}, nil
}

// contentPartHasVisibleContent reports whether a converted Claude content
// block carries user-visible payload (non-empty text, image, or document).
func contentPartHasVisibleContent(part []byte) bool {
	switch ojson.GetBytesNoCopy(part, "type").String() {
	case "text":
		return strings.TrimSpace(ojson.GetBytesNoCopy(part, "text").String()) != ""
	default:
		// Non-text blocks (image, document, ...) always carry content.
		return true
	}
}

func convertResponsesContentPartToClaude(part ojson.Result) []byte {
	ptype := part.Get("type").String()
	switch ptype {
	case "input_text", "output_text", "text":
		if t := part.Get("text"); t.Exists() {
			contentPart := []byte(`{"type":"text","text":""}`)
			contentPart, _ = ojson.SetBytes(contentPart, "text", t.String())
			return contentPart
		}
	case "input_image":
		url := part.Get("image_url").String()
		if url == "" {
			url = part.Get("url").String()
		}
		if url == "" {
			return nil
		}
		if strings.HasPrefix(url, "data:") {
			trimmed := strings.TrimPrefix(url, "data:")
			mediaAndData := strings.SplitN(trimmed, ";base64,", 2)
			mediaType := "application/octet-stream"
			data := ""
			if len(mediaAndData) == 2 {
				if mediaAndData[0] != "" {
					mediaType = mediaAndData[0]
				}
				data = mediaAndData[1]
			}
			if data == "" {
				return nil
			}
			cpDoc := ojson.NewDoc([]byte(`{"type":"image","source":{"type":"base64","media_type":"","data":""}}`))
			_ = cpDoc.Set("source.media_type", mediaType)
			_ = cpDoc.Set("source.data", data)
			return cpDoc.Bytes()
		}
		contentPart := []byte(`{"type":"image","source":{"type":"url","url":""}}`)
		contentPart, _ = ojson.SetBytes(contentPart, "source.url", url)
		return contentPart
	case "input_file", "file":
		if contentPart, ok := convertResponsesInputFileToClaude(part); ok {
			return contentPart
		}
		return nil
	}
	return nil
}

func isGenericClaudeInputFileMIME(mimeType string) bool {
	m := strings.ToLower(strings.TrimSpace(mimeType))
	return m == "" || m == "application/octet-stream" || m == "binary/octet-stream"
}

func isSupportedClaudeDocumentMIME(mimeType string) bool {
	m := strings.ToLower(strings.TrimSpace(mimeType))
	if isGenericClaudeInputFileMIME(m) {
		return false
	}
	return m == "application/pdf" || m == "text/plain"
}

func resolveClaudeInputFileFallbackMIME(part ojson.Result, filename string) string {
	for _, candidate := range []string{
		part.Get("mime_type").String(),
		part.Get("file.mime_type").String(),
		part.Get("format").String(),
		part.Get("file.format").String(),
	} {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" || isGenericClaudeInputFileMIME(candidate) {
			continue
		}
		if strings.Contains(candidate, "/") {
			return candidate
		}
		if mapped := misc.MimeTypes[strings.ToLower(strings.TrimPrefix(candidate, "."))]; mapped != "" && !isGenericClaudeInputFileMIME(mapped) {
			return mapped
		}
	}
	if filename != "" {
		ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(filename), "."))
		if mapped := misc.MimeTypes[ext]; mapped != "" && !isGenericClaudeInputFileMIME(mapped) {
			return mapped
		}
	}
	return ""
}

func convertResponsesInputFileToClaude(part ojson.Result) ([]byte, bool) {
	filename := strings.TrimSpace(part.Get("filename").String())
	if filename == "" {
		filename = strings.TrimSpace(part.Get("file.filename").String())
	}
	fileData := strings.TrimSpace(part.Get("file_data").String())
	if fileData == "" {
		fileData = strings.TrimSpace(part.Get("file.file_data").String())
	}
	fileURL := strings.TrimSpace(part.Get("file_url").String())
	if fileURL == "" {
		fileURL = strings.TrimSpace(part.Get("file.file_url").String())
	}
	if fileData == "" && len(fileURL) >= 5 && strings.EqualFold(fileURL[:5], "data:") {
		fileData = fileURL
		fileURL = ""
	}

	fallbackMIME := resolveClaudeInputFileFallbackMIME(part, filename)
	if fileData != "" {
		var mediaType, data string
		if len(fileData) >= 5 && strings.EqualFold(fileData[:5], "data:") {
			metadata, payload, found := strings.Cut(fileData[5:], ",")
			payload = strings.TrimSpace(payload)
			if !found || payload == "" {
				return nil, false
			}
			fields := strings.Split(metadata, ";")
			isBase64 := false
			for _, field := range fields[1:] {
				if strings.EqualFold(strings.TrimSpace(field), "base64") {
					isBase64 = true
					break
				}
			}
			if !isBase64 {
				return nil, false
			}
			mediaType = strings.TrimSpace(fields[0])
			data = payload
		} else {
			var ok bool
			mediaType, data, ok = common.NormalizeOpenAIFileData(filename, fallbackMIME, fileData)
			if !ok {
				data = fileData
				mediaType = fallbackMIME
			}
		}
		if isGenericClaudeInputFileMIME(mediaType) {
			if fallbackMIME != "" {
				mediaType = fallbackMIME
			} else if strings.HasPrefix(data, "JVBERi0") {
				mediaType = "application/pdf"
			}
		}
		if !isSupportedClaudeDocumentMIME(mediaType) || data == "" {
			return nil, false
		}
		normalizedMIME := strings.ToLower(strings.TrimSpace(mediaType))
		if normalizedMIME == "text/plain" {
			decoded, errDecode := base64.StdEncoding.DecodeString(data)
			if errDecode != nil {
				decoded, errDecode = base64.RawStdEncoding.DecodeString(data)
			}
			if errDecode != nil || len(decoded) == 0 || !utf8.Valid(decoded) {
				return nil, false
			}
			cpDoc := ojson.NewDoc([]byte(`{"type":"document","source":{"type":"text","media_type":"text/plain","data":""}}`))
			_ = cpDoc.Set("source.data", string(decoded))
			return cpDoc.Bytes(), true
		}
		cpDoc := ojson.NewDoc([]byte(`{"type":"document","source":{"type":"base64","media_type":"","data":""}}`))
		_ = cpDoc.Set("source.media_type", normalizedMIME)
		_ = cpDoc.Set("source.data", data)
		return cpDoc.Bytes(), true
	}

	if common.IsHTTPURL(fileURL) {
		cpDoc := ojson.NewDoc([]byte(`{"type":"document","source":{"type":"url","url":""}}`))
		_ = cpDoc.Set("source.url", fileURL)
		return cpDoc.Bytes(), true
	}
	return nil, false
}

func convertResponsesToolDescriptorToClaude(descriptor responsesToolDescriptor, claudeName string) ([]byte, bool) {
	overrideName := claudeName
	if overrideName == "" && !descriptor.direct {
		overrideName = descriptor.name
	}
	if descriptor.clientSearch {
		return convertResponsesToolSearchToolToClaude(descriptor.tool, claudeName)
	}
	switch descriptor.toolType {
	case "function":
		return convertResponsesFunctionToolToClaude(descriptor.tool, overrideName)
	case "custom":
		return convertResponsesCustomToolToClaude(descriptor.tool, overrideName)
	case "web_search":
		return convertResponsesWebSearchToolToClaude(descriptor.tool)
	default:
		if isUnsupportedOpenAIBuiltinToolType(descriptor.toolType) {
			return nil, false
		}
		if descriptor.tool.Get("name").String() == "" {
			return nil, false
		}
		return []byte(descriptor.tool.Raw), true
	}
}

// responsesDiscoveredToolPriority ranks tools loaded by a tool_search_output
// after every declared tool, so they append to tools[] in discovery order.
const responsesDiscoveredToolPriority = 2

type responsesToolSource struct {
	tools      ojson.Result
	priority   int // Top-level tools use 0, additional_tools 1, tool_search_output results 2.
	inputIndex int // Index into input[] for additional_tools items; -1 otherwise.
}

func responsesToolSources(root ojson.Result, toolSearch bool) []responsesToolSource {
	var sources []responsesToolSource
	appendSource := func(tools ojson.Result, priority, inputIndex int) {
		if tools.Exists() && tools.IsArray() {
			sources = append(sources, responsesToolSource{tools: tools, priority: priority, inputIndex: inputIndex})
		}
	}

	appendSource(root.Get("tools"), 0, -1)
	if input := root.Get("input"); input.Exists() && input.IsArray() {
		itemIndex := -1
		input.ForEach(func(_, item ojson.Result) bool {
			itemIndex++
			if item.Get("type").String() == "additional_tools" {
				appendSource(item.Get("tools"), 1, itemIndex)
			}
			return true
		})
		if toolSearch {
			searchIdx := -1
			input.ForEach(func(_, item ojson.Result) bool {
				searchIdx++
				if item.Get("type").String() == "tool_search_output" {
					appendSource(item.Get("tools"), responsesDiscoveredToolPriority, searchIdx)
				}
				return true
			})
		}
	}
	return sources
}

type responsesToolDescriptor struct {
	name           string
	childName      string
	namespace      string
	toolType       string
	tool           ojson.Result
	sourcePriority int
	inputIndex     int
	direct         bool
	order          int
	// clientSearch marks the Codex client tool_search declaration, which only
	// exists while upstream.claude.tool-search is on.
	clientSearch bool
}

func isResponsesInlineToolAdditionEligible(descriptor responsesToolDescriptor) bool {
	return descriptor.sourcePriority == 1 &&
		!descriptor.clientSearch &&
		(descriptor.toolType == "function" || descriptor.toolType == "custom")
}

func responsesFirstConversationItemIndex(root ojson.Result) int {
	input := root.Get("input")
	if !input.IsArray() {
		return int(^uint(0) >> 1)
	}
	firstIdx := int(^uint(0) >> 1)
	itemIndex := -1
	input.ForEach(func(_, item ojson.Result) bool {
		itemIndex++
		if item.Get("type").String() == "additional_tools" || isResponsesSystemLevelRole(item.Get("role").String()) {
			return true
		}
		firstIdx = itemIndex
		return false
	})
	return firstIdx
}

func isResponsesTopLevelToolDescriptor(descriptor responsesToolDescriptor, firstConversationItemIndex int) bool {
	if descriptor.sourcePriority == 0 {
		return true
	}
	if descriptor.sourcePriority == 1 {
		return descriptor.inputIndex < 0 ||
			descriptor.inputIndex < firstConversationItemIndex ||
			!isResponsesInlineToolAdditionEligible(descriptor)
	}
	return false
}

func responsesInlineDescriptorPrecedes(left, right responsesToolDescriptor, firstConversationItemIndex int) bool {
	leftTop := isResponsesTopLevelToolDescriptor(left, firstConversationItemIndex)
	rightTop := isResponsesTopLevelToolDescriptor(right, firstConversationItemIndex)
	if leftTop != rightTop {
		return leftTop
	}
	if leftTop {
		return responsesToolDescriptorPrecedes(left, right)
	}
	if left.inputIndex != right.inputIndex {
		return left.inputIndex < right.inputIndex
	}
	return responsesToolDescriptorPrecedes(left, right)
}

func responsesChronologicalToolWinners(descriptors []responsesToolDescriptor, firstConversationItemIndex int) map[string]responsesToolDescriptor {
	winners := map[string]responsesToolDescriptor{}
	for _, descriptor := range descriptors {
		current, exists := winners[descriptor.name]
		if !exists || responsesInlineDescriptorPrecedes(descriptor, current, firstConversationItemIndex) {
			winners[descriptor.name] = descriptor
		}
	}
	return winners
}

// responsesActiveDescriptorPrecedes selects the declaration that is active at
// the end of the request when mid-conversation inline tool_addition blocks are
// enabled. Static top-level declarations keep priority over mid-conversation
// items; among mid-conversation declarations, later additional_tools redefinitions
// supersede earlier ones while tool_search_output never overrides an earlier
// additional_tools declaration.
func responsesActiveDescriptorPrecedes(left, right responsesToolDescriptor, firstConversationItemIndex int) bool {
	leftTop := isResponsesTopLevelToolDescriptor(left, firstConversationItemIndex)
	rightTop := isResponsesTopLevelToolDescriptor(right, firstConversationItemIndex)
	if leftTop != rightTop {
		return leftTop
	}
	if leftTop {
		return responsesToolDescriptorPrecedes(left, right)
	}
	if left.sourcePriority != right.sourcePriority {
		return left.sourcePriority < right.sourcePriority
	}
	if left.inputIndex != right.inputIndex {
		if left.sourcePriority == responsesDiscoveredToolPriority {
			return left.inputIndex < right.inputIndex
		}
		return left.inputIndex > right.inputIndex
	}
	return responsesToolDescriptorPrecedes(left, right)
}

func responsesActiveToolWinners(descriptors []responsesToolDescriptor, firstConversationItemIndex int) map[string]responsesToolDescriptor {
	winners := map[string]responsesToolDescriptor{}
	for _, descriptor := range descriptors {
		current, exists := winners[descriptor.name]
		if !exists || responsesActiveDescriptorPrecedes(descriptor, current, firstConversationItemIndex) {
			winners[descriptor.name] = descriptor
		}
	}
	return winners
}

// responsesActiveToolWinnersForRequest returns the active tool winners at the
// end of a request with inline additional_tools enabled, applying the same
// allowed_tools filter and static top-level precedence used by request
// translation.
func responsesActiveToolWinnersForRequest(root ojson.Result, descriptors []responsesToolDescriptor, firstConversationItemIndex int) map[string]responsesToolDescriptor {
	chronWinners := responsesChronologicalToolWinners(descriptors, firstConversationItemIndex)
	allowedActive, _, modeValid, _, allowedEntries, allowedToolNameMap := resolveResponsesAllowedToolsFilterWithWinners(root, descriptors, chronWinners)
	if !allowedActive {
		return responsesActiveToolWinners(descriptors, firstConversationItemIndex)
	}
	if !modeValid {
		return map[string]responsesToolDescriptor{}
	}
	// Match request translation order: resolve static top-level collisions and
	// intra-item mid-conversation collisions first, then apply allowed_tools so
	// a filtered intra-item winner cannot resurrect a losing sibling declaration.
	topLevelWinners := map[string]responsesToolDescriptor{}
	midItemWinners := map[int]map[string]responsesToolDescriptor{}
	for _, d := range descriptors {
		if isResponsesTopLevelToolDescriptor(d, firstConversationItemIndex) {
			current, exists := topLevelWinners[d.name]
			if !exists || responsesToolDescriptorPrecedes(d, current) {
				topLevelWinners[d.name] = d
			}
			continue
		}
		if midItemWinners[d.inputIndex] == nil {
			midItemWinners[d.inputIndex] = map[string]responsesToolDescriptor{}
		}
		current, exists := midItemWinners[d.inputIndex][d.name]
		if !exists || responsesToolDescriptorPrecedes(d, current) {
			midItemWinners[d.inputIndex][d.name] = d
		}
	}
	filtered := make([]responsesToolDescriptor, 0, len(descriptors))
	for _, d := range topLevelWinners {
		if matchesResponsesAllowedTools(d, allowedEntries, allowedToolNameMap) {
			filtered = append(filtered, d)
		}
	}
	for _, itemWinners := range midItemWinners {
		for name, d := range itemWinners {
			if _, ownedTop := topLevelWinners[name]; ownedTop {
				continue
			}
			if matchesResponsesAllowedTools(d, allowedEntries, allowedToolNameMap) {
				filtered = append(filtered, d)
			}
		}
	}
	return responsesActiveToolWinners(filtered, firstConversationItemIndex)
}

func applyResponsesVisibleToolDescriptors(visible map[string]responsesToolDescriptor, descriptors []responsesToolDescriptor, firstConversationItemIndex int) {
	itemWinners := map[string]responsesToolDescriptor{}
	for _, d := range descriptors {
		current, exists := itemWinners[d.name]
		if !exists || responsesToolDescriptorPrecedes(d, current) {
			itemWinners[d.name] = d
		}
	}
	for name, d := range itemWinners {
		current, exists := visible[name]
		if !exists || responsesActiveDescriptorPrecedes(d, current, firstConversationItemIndex) {
			visible[name] = d
		}
	}
}

func stripClaudeInlineToolAdditionBlocks(messageBlocks [][]byte, stripTargets map[int]map[string]struct{}) [][]byte {
	if len(stripTargets) == 0 || len(messageBlocks) == 0 {
		return messageBlocks
	}
	keptMessages := make([][]byte, 0, len(messageBlocks))
	for msgIdx, msg := range messageBlocks {
		strippedClaudeNames := stripTargets[msgIdx]
		if len(strippedClaudeNames) == 0 || ojson.GetBytesNoCopy(msg, "role").String() != "system" {
			keptMessages = append(keptMessages, msg)
			continue
		}
		content := ojson.GetBytesNoCopy(msg, "content")
		if !content.IsArray() {
			keptMessages = append(keptMessages, msg)
			continue
		}
		parts := content.Array()
		keptParts := make([][]byte, 0, len(parts))
		modified := false
		for _, part := range parts {
			if part.Get("type").String() == "tool_addition" && part.Get("tool.type").String() == "tool_definition" {
				if _, strip := strippedClaudeNames[part.Get("tool.definition.name").String()]; strip {
					modified = true
					continue
				}
			}
			keptParts = append(keptParts, []byte(part.Raw))
		}
		if !modified {
			keptMessages = append(keptMessages, msg)
			continue
		}
		if len(keptParts) == 0 {
			continue
		}
		msgDoc := ojson.NewDoc(msg)
		_ = msgDoc.SetRawBytes("content", common.JoinRawArray(keptParts))
		keptMessages = append(keptMessages, msgDoc.Bytes())
	}
	return keptMessages
}

type responsesInlineToolAdditionItem struct {
	blocks      [][]byte
	toolOrders  []int
	toolNames   [][2]string
	descriptors []responsesToolDescriptor
}

func normalizedClaudeInlineToolDefinition(descriptor responsesToolDescriptor, claudeName string) ([]byte, string, bool) {
	tJSON, ok := convertResponsesToolDescriptorToClaude(descriptor, claudeName)
	if !ok {
		return nil, "", false
	}
	if ojson.GetBytesNoCopy(tJSON, "cache_control").Exists() {
		tDoc := ojson.NewDoc(tJSON)
		_ = tDoc.Delete("cache_control")
		tJSON = tDoc.Bytes()
	}
	return tJSON, ojson.GetBytesNoCopy(tJSON, "name").String(), true
}

func buildClaudeInlineToolAdditionBlock(descriptor responsesToolDescriptor, claudeName string) ([]byte, []byte, string, bool) {
	tJSON, toolName, ok := normalizedClaudeInlineToolDefinition(descriptor, claudeName)
	if !ok {
		return nil, nil, "", false
	}
	blockDoc := ojson.NewDocString(`{"type":"tool_addition","tool":{"type":"tool_definition","definition":{}}}`)
	_ = blockDoc.SetRawBytes("tool.definition", tJSON)
	return blockDoc.Bytes(), tJSON, toolName, true
}

// buildResponsesInlineToolAdditions resolves mid-conversation additional_tools
// chronologically so later declarations never delete or alter earlier inline
// tool_addition or tool_search_output history. Identical re-declarations are
// deduplicated, while changed definitions emit an inline redefinition under
// the same upstream Claude tool name.
func buildResponsesInlineToolAdditions(
	allDescriptors []responsesToolDescriptor,
	declWinners map[string]responsesToolDescriptor,
	winners map[string]responsesToolDescriptor,
	names claudeToolNames,
	firstConversationItemIndex int,
	allowedToolsActive bool,
	allowedEntries []ojson.Result,
	allowedToolNameMap map[string]string,
) map[int]responsesInlineToolAdditionItem {
	// Index eligible mid-conversation descriptors by inputIndex while tracking
	// static top-level ownership and chronological first-declared definitions.
	topLevelOwned := map[string]bool{}
	for name, winner := range declWinners {
		if isResponsesTopLevelToolDescriptor(winner, firstConversationItemIndex) {
			topLevelOwned[name] = true
		}
	}

	midByInputIndex := map[int][]responsesToolDescriptor{}
	maxInputIndex := -1
	for _, d := range allDescriptors {
		if d.inputIndex < firstConversationItemIndex {
			continue
		}
		if d.sourcePriority == 1 && !isResponsesInlineToolAdditionEligible(d) {
			continue
		}
		midByInputIndex[d.inputIndex] = append(midByInputIndex[d.inputIndex], d)
		if d.inputIndex > maxInputIndex {
			maxInputIndex = d.inputIndex
		}
	}

	result := map[int]responsesInlineToolAdditionItem{}
	declaredDefByName := map[string][]byte{}
	for idx := firstConversationItemIndex; idx <= maxInputIndex; idx++ {
		descs := midByInputIndex[idx]
		if len(descs) == 0 {
			continue
		}
		if descs[0].sourcePriority == responsesDiscoveredToolPriority {
			for _, d := range descs {
				if winner, ok := winners[d.name]; !ok || winner.order != d.order {
					continue
				}
				if defJSON, _, ok := normalizedClaudeInlineToolDefinition(d, names.claudeName(d.name)); ok {
					declaredDefByName[d.name] = defJSON
				}
			}
			continue
		}

		// Resolve collisions within this single additional_tools item so direct
		// declarations still win over namespace children in the same entry.
		itemWinners := map[string]responsesToolDescriptor{}
		for _, d := range descs {
			current, exists := itemWinners[d.name]
			if !exists || responsesToolDescriptorPrecedes(d, current) {
				itemWinners[d.name] = d
			}
		}

		var entry responsesInlineToolAdditionItem
		for _, d := range descs {
			itemWinner, ok := itemWinners[d.name]
			if !ok || itemWinner.order != d.order {
				continue
			}
			if topLevelOwned[d.name] {
				continue
			}
			if allowedToolsActive && !matchesResponsesAllowedTools(d, allowedEntries, allowedToolNameMap) {
				continue
			}
			block, defJSON, toolName, ok := buildClaudeInlineToolAdditionBlock(d, names.claudeName(d.name))
			if !ok {
				continue
			}
			if prevDef, exists := declaredDefByName[d.name]; exists && bytes.Equal(prevDef, defJSON) {
				continue
			}
			declaredDefByName[d.name] = defJSON
			entry.blocks = append(entry.blocks, block)
			entry.toolOrders = append(entry.toolOrders, d.order)
			entry.toolNames = append(entry.toolNames, [2]string{d.name, toolName})
			entry.descriptors = append(entry.descriptors, d)
		}
		if len(entry.blocks) > 0 {
			result[idx] = entry
		}
	}
	return result
}

func responsesToolDescriptors(root ojson.Result, toolSearch bool) []responsesToolDescriptor {
	var descriptors []responsesToolDescriptor
	for _, source := range responsesToolSources(root, toolSearch) {
		start := len(descriptors)
		descriptors = appendResponsesToolDescriptors(descriptors, source.tools, source.priority, toolSearch)
		for i := start; i < len(descriptors); i++ {
			descriptors[i].inputIndex = source.inputIndex
		}
	}
	if !responsesClientToolSearchWins(descriptors) {
		return descriptors
	}
	// With client tool search, declared defer_loading tools stay hidden until
	// a tool_search_output in history loads them.
	kept := descriptors[:0]
	for _, descriptor := range descriptors {
		if descriptor.sourcePriority != responsesDiscoveredToolPriority && descriptor.tool.Get("defer_loading").Bool() {
			continue
		}
		descriptor.order = len(kept)
		kept = append(kept, descriptor)
	}
	return kept
}

// responsesClientToolSearchWins reports whether the client tool_search
// declaration owns the tool_search name. A same-named function that wins
// instead leaves no search tool, so deferred tools must stay declared.
func responsesClientToolSearchWins(descriptors []responsesToolDescriptor) bool {
	var winner *responsesToolDescriptor
	for i := range descriptors {
		if descriptors[i].name == responsesToolSearchType && (winner == nil || responsesToolDescriptorPrecedes(descriptors[i], *winner)) {
			winner = &descriptors[i]
		}
	}
	return winner != nil && winner.clientSearch
}

func appendResponsesToolDescriptors(descriptors []responsesToolDescriptor, tools ojson.Result, sourcePriority int, toolSearch bool) []responsesToolDescriptor {
	appendDescriptor := func(tool ojson.Result, name, childName, namespaceName, toolType string, direct bool) {
		if name == "" {
			return
		}
		descriptors = append(descriptors, responsesToolDescriptor{
			name:           name,
			childName:      childName,
			namespace:      namespaceName,
			toolType:       toolType,
			tool:           tool,
			sourcePriority: sourcePriority,
			inputIndex:     -1,
			direct:         direct,
			order:          len(descriptors),
		})
	}
	appendNamespaceChildren := func(namespaceTool ojson.Result) {
		namespaceName := strings.TrimSpace(namespaceTool.Get("name").String())
		children := namespaceTool.Get("tools")
		if !children.Exists() || !children.IsArray() {
			return
		}
		children.ForEach(func(_, child ojson.Result) bool {
			childName := responsesToolName(child)
			if childName == "" {
				return true
			}
			qualifiedName := qualifyResponsesNamespaceToolName(namespaceName, childName)
			switch strings.TrimSpace(child.Get("type").String()) {
			case "", "function":
				appendDescriptor(child, qualifiedName, childName, namespaceName, "function", false)
			case "custom":
				appendDescriptor(child, qualifiedName, childName, namespaceName, "custom", false)
			}
			return true
		})
	}
	tools.ForEach(func(_, tool ojson.Result) bool {
		toolType := strings.TrimSpace(tool.Get("type").String())
		switch toolType {
		case "", "function":
			appendDescriptor(tool, responsesToolName(tool), "", "", "function", true)
		case "custom":
			appendDescriptor(tool, responsesToolName(tool), "", "", "custom", true)
		case "namespace":
			appendNamespaceChildren(tool)
		case responsesToolSearchType:
			if !toolSearch {
				// Without tool search support a declaration is a generic tool,
				// as it was before tool_search was translated.
				appendDescriptor(tool, strings.TrimSpace(tool.Get("name").String()), "", "", toolType, true)
				return true
			}
			// Hosted search cannot run on Claude, and the raw declaration must
			// never reach Claude, so only client search is kept.
			if isResponsesClientToolSearch(tool) {
				appendDescriptor(tool, responsesToolSearchType, "", "", responsesToolSearchType, true)
				descriptors[len(descriptors)-1].clientSearch = true
			}
		case "web_search":
			if externalWebAccess := tool.Get("external_web_access"); externalWebAccess.Exists() && !externalWebAccess.Bool() {
				return true
			}
			name := strings.TrimSpace(tool.Get("name").String())
			if name == "" {
				name = "web_search"
			}
			appendDescriptor(tool, name, "", "", "web_search", true)
		default:
			if isUnsupportedOpenAIBuiltinToolType(toolType) {
				return true
			}
			appendDescriptor(tool, strings.TrimSpace(tool.Get("name").String()), "", "", toolType, true)
		}
		return true
	})
	return descriptors
}

func responsesToolDescriptorPrecedes(left, right responsesToolDescriptor) bool {
	// Keep top-level tools ahead of additional_tools, then let direct
	// declarations win over namespace children within the same source class.
	if left.sourcePriority != right.sourcePriority {
		return left.sourcePriority < right.sourcePriority
	}
	if left.direct != right.direct {
		return left.direct
	}
	return left.order < right.order
}

func resolveResponsesAllowedToolsFilterWithWinners(root ojson.Result, descriptors []responsesToolDescriptor, winners map[string]responsesToolDescriptor) (active bool, mode string, modeValid bool, allowedWinners map[string]responsesToolDescriptor, entries []ojson.Result, toolNameMap map[string]string) {
	toolChoice := root.Get("tool_choice")
	if !toolChoice.Exists() || toolChoice.Type != ojson.JSON {
		return false, "", false, nil, nil, nil
	}
	if strings.TrimSpace(toolChoice.Get("type").String()) != "allowed_tools" {
		return false, "", false, nil, nil, nil
	}
	mode, toolsArr := extractResponsesAllowedToolsChoice(toolChoice)
	switch mode {
	case "", "auto", "required", "any", "none":
		modeValid = true
	default:
		return true, mode, false, map[string]responsesToolDescriptor{}, nil, nil
	}
	acceptedNames := make(map[string]struct{}, len(winners))
	for name := range winners {
		acceptedNames[name] = struct{}{}
	}
	toolNameMap = responsesToolNameMapWithWinners(descriptors, winners, acceptedNames)
	entries = toolsArr.Array()
	allowedWinners = make(map[string]responsesToolDescriptor, len(winners))
	for name, descriptor := range winners {
		if matchesResponsesAllowedTools(descriptor, entries, toolNameMap) {
			allowedWinners[name] = descriptor
		}
	}
	return true, mode, true, allowedWinners, entries, toolNameMap
}

func extractResponsesAllowedToolsChoice(toolChoice ojson.Result) (string, ojson.Result) {
	mode := strings.ToLower(strings.TrimSpace(toolChoice.Get("mode").String()))
	if mode == "" {
		mode = strings.ToLower(strings.TrimSpace(toolChoice.Get("allowed_tools.mode").String()))
	}
	toolsArr := toolChoice.Get("tools")
	if !toolsArr.IsArray() {
		toolsArr = toolChoice.Get("allowed_tools.tools")
	}
	return mode, toolsArr
}

func matchesResponsesAllowedTools(descriptor responsesToolDescriptor, entries []ojson.Result, toolNameMap map[string]string) bool {
	for _, entry := range entries {
		if matchesResponsesAllowedToolEntry(descriptor, entry, toolNameMap) {
			return true
		}
	}
	return false
}

func matchesResponsesAllowedToolEntry(descriptor responsesToolDescriptor, entry ojson.Result, toolNameMap map[string]string) bool {
	entryType := strings.ToLower(strings.TrimSpace(entry.Get("type").String()))
	switch entryType {
	case "web_search", "web_search_2025_08_26", "web_search_preview", "web_search_preview_2025_03_11":
		return descriptor.toolType == "web_search"
	case responsesToolSearchType:
		return descriptor.clientSearch || descriptor.toolType == responsesToolSearchType
	case "namespace":
		ns := strings.TrimSpace(entry.Get("name").String())
		if ns == "" {
			ns = strings.TrimSpace(entry.Get("namespace").String())
		}
		return ns != "" && descriptor.namespace == ns
	case "function", "custom", "tool", "":
		switch entryType {
		case "function":
			if descriptor.toolType != "function" {
				return false
			}
		case "custom":
			if descriptor.toolType != "custom" {
				return false
			}
		default:
			if descriptor.toolType != "function" && descriptor.toolType != "custom" {
				return false
			}
		}
		fn := strings.TrimSpace(entry.Get("function.name").String())
		if fn == "" {
			fn = strings.TrimSpace(entry.Get("custom.name").String())
		}
		if fn == "" {
			fn = strings.TrimSpace(entry.Get("name").String())
		}
		if fn == "" {
			return false
		}
		ns := strings.TrimSpace(entry.Get("namespace").String())
		if ns == "" {
			ns = strings.TrimSpace(entry.Get("function.namespace").String())
		}
		if ns == "" {
			ns = strings.TrimSpace(entry.Get("custom.namespace").String())
		}
		if ns != "" {
			return descriptor.namespace == ns && (descriptor.childName == fn || descriptor.name == qualifyResponsesNamespaceToolName(ns, fn))
		}
		if mapped := toolNameMap[fn]; mapped != "" {
			fn = mapped
		}
		return descriptor.name == fn
	default:
		if entryType == "" || descriptor.toolType != entryType {
			return false
		}
		entryName := strings.TrimSpace(entry.Get("name").String())
		return entryName == "" || descriptor.name == entryName
	}
}

func responsesToolWinners(root ojson.Result, toolSearch bool) map[string]responsesToolDescriptor {
	winners := map[string]responsesToolDescriptor{}
	for _, descriptor := range responsesToolDescriptors(root, toolSearch) {
		current, exists := winners[descriptor.name]
		if !exists || responsesToolDescriptorPrecedes(descriptor, current) {
			winners[descriptor.name] = descriptor
		}
	}
	return winners
}

// uniqueNamespaceChildWinner resolves an unqualified tool name (e.g. "exec")
// to its sole winning namespace descriptor (e.g. "functions__exec") when no
// winning tool already owns name directly and exactly one winning namespace
// child has childName == name.
func uniqueNamespaceChildWinner(winners map[string]responsesToolDescriptor, name string) (responsesToolDescriptor, bool) {
	name = strings.TrimSpace(name)
	if name == "" {
		return responsesToolDescriptor{}, false
	}
	if _, exists := winners[name]; exists {
		return responsesToolDescriptor{}, false
	}
	var match responsesToolDescriptor
	found := false
	for _, d := range winners {
		if d.direct || d.childName != name {
			continue
		}
		if found {
			return responsesToolDescriptor{}, false
		}
		match = d
		found = true
	}
	return match, found
}

func responsesToolNameMapWithWinners(descriptors []responsesToolDescriptor, winners map[string]responsesToolDescriptor, acceptedToolNames map[string]struct{}) map[string]string {
	toolNameMap := map[string]string{}

	// Direct tool names are canonical aliases and must win over namespace
	// child aliases, regardless of declaration order.
	for _, descriptor := range descriptors {
		winner, ok := winners[descriptor.name]
		if !ok || winner.order != descriptor.order || !descriptor.direct {
			continue
		}
		if _, accepted := acceptedToolNames[descriptor.name]; !accepted {
			continue
		}
		toolNameMap[descriptor.name] = descriptor.name
	}

	// Namespace aliases fill only names that are not already owned by a
	// winning direct function/custom tool.
	for _, descriptor := range descriptors {
		winner, ok := winners[descriptor.name]
		if !ok || winner.order != descriptor.order || descriptor.direct || descriptor.childName == "" {
			continue
		}
		if _, accepted := acceptedToolNames[descriptor.name]; !accepted {
			continue
		}
		if _, exists := toolNameMap[descriptor.childName]; exists {
			continue
		}
		toolNameMap[descriptor.childName] = descriptor.name
	}
	return toolNameMap
}

func responsesCustomToolNames(requestRawJSON []byte) map[string]struct{} {
	names := make(map[string]struct{})
	root := util.ParseGJSONBytesNoCopy(requestRawJSON)
	toolSearch := ClientToolSearchEnabled()
	winners := responsesToolWinners(root, toolSearch)
	toolNames := buildClaudeToolNamesWithWinners(root, winners, toolSearch)
	for name, descriptor := range winners {
		if descriptor.toolType == "custom" {
			names[name] = struct{}{}
			if cName := toolNames.claudeName(name); cName != "" {
				names[cName] = struct{}{}
			}
		}
	}
	return names
}

func unwrapCustomToolInput(arguments string) string {
	trimmed := strings.TrimSpace(arguments)
	if v := ojson.Get(trimmed, "input"); v.Exists() {
		if v.Type == ojson.String {
			return v.String()
		}
		return v.Raw
	}
	idx := strings.Index(trimmed, `"input"`)
	if idx >= 0 {
		rest := strings.TrimSpace(trimmed[idx+7:])
		if strings.HasPrefix(rest, ":") {
			rest = strings.TrimSpace(rest[1:])
			if strings.HasPrefix(rest, `"`) {
				content := rest[1:]
				var unescaped strings.Builder
				inEscape := false
				for i := 0; i < len(content); i++ {
					c := content[i]
					if inEscape {
						switch c {
						case '"', '\\', '/':
							unescaped.WriteByte(c)
						case 'b':
							unescaped.WriteByte('\b')
						case 'f':
							unescaped.WriteByte('\f')
						case 'n':
							unescaped.WriteByte('\n')
						case 'r':
							unescaped.WriteByte('\r')
						case 't':
							unescaped.WriteByte('\t')
						case 'u':
							if i+4 < len(content) {
								if r, err := strconv.ParseUint(content[i+1:i+5], 16, 16); err == nil {
									if utf16.IsSurrogate(rune(r)) && i+10 < len(content) && content[i+5:i+7] == `\u` {
										if r2, err2 := strconv.ParseUint(content[i+7:i+11], 16, 16); err2 == nil {
											unescaped.WriteRune(utf16.DecodeRune(rune(r), rune(r2)))
											i += 10
											inEscape = false
											continue
										}
									}
									unescaped.WriteRune(rune(r))
									i += 4
									inEscape = false
									continue
								}
							}
							unescaped.WriteByte('\\')
							unescaped.WriteByte('u')
						default:
							unescaped.WriteByte('\\')
							unescaped.WriteByte(c)
						}
						inEscape = false
					} else if c == '\\' {
						inEscape = true
					} else if c == '"' {
						break
					} else {
						unescaped.WriteByte(c)
					}
				}
				if inEscape {
					unescaped.WriteByte('\\')
				}
				return unescaped.String()
			}
		}
	}
	return arguments
}

func convertResponsesFunctionToolToClaude(tool ojson.Result, overrideName string) ([]byte, bool) {
	name := strings.TrimSpace(overrideName)
	if name == "" {
		name = util.SanitizeClaudeFunctionName(responsesToolName(tool))
	}
	if name == "" {
		return nil, false
	}

	tDoc := ojson.NewDoc([]byte(`{"name":"","description":"","input_schema":{"type":"object","properties":{}}}`))
	_ = tDoc.Set("name", name)
	if d := responsesToolDescription(tool); d != "" {
		_ = tDoc.Set("description", d)
	}
	_ = tDoc.SetRawBytes("input_schema", util.NormalizeClaudeToolInputSchema([]byte(responsesToolParameters(tool).Raw)))
	tJSON := common.AttachCacheControl(tDoc.Bytes(), tool)
	if !ojson.GetBytesNoCopy(tJSON, "cache_control").Exists() {
		tJSON = common.AttachCacheControl(tJSON, tool.Get("function"))
	}
	return tJSON, true
}

func convertResponsesCustomToolToClaude(tool ojson.Result, overrideName string) ([]byte, bool) {
	name := strings.TrimSpace(overrideName)
	if name == "" {
		name = util.SanitizeClaudeFunctionName(responsesToolName(tool))
	}
	if name == "" {
		return nil, false
	}

	tDoc := ojson.NewDoc([]byte(`{"name":"","description":"","input_schema":{"type":"object","properties":{"input":{"type":"string"}},"required":["input"]}}`))
	_ = tDoc.Set("name", name)
	if applypatch.IsCustomTool(tool) {
		_ = tDoc.Set("description", applypatch.Description(tool))
		_ = tDoc.SetRawBytes("input_schema", applypatch.Parameters())
	} else if description := util.ResponsesCustomToolDescription(tool); description != "" {
		_ = tDoc.Set("description", description)
	}
	tJSON := common.AttachCacheControl(tDoc.Bytes(), tool)
	return tJSON, true
}

func convertResponsesWebSearchToolToClaude(tool ojson.Result) ([]byte, bool) {
	if externalWebAccess := tool.Get("external_web_access"); externalWebAccess.Exists() && !externalWebAccess.Bool() {
		return nil, false
	}

	name := strings.TrimSpace(tool.Get("name").String())
	if name == "" {
		name = "web_search"
	}
	tDoc := ojson.NewDoc([]byte(`{"type":"web_search_20250305","name":""}`))
	_ = tDoc.Set("name", name)
	if maxUses := tool.Get("max_uses"); maxUses.Exists() {
		_ = tDoc.Set("max_uses", maxUses.Int())
	}
	if allowedDomains := tool.Get("filters.allowed_domains"); allowedDomains.Exists() && allowedDomains.IsArray() {
		_ = tDoc.SetRaw("allowed_domains", allowedDomains.Raw)
	}
	if userLocation := tool.Get("user_location"); userLocation.Exists() && userLocation.IsObject() {
		_ = tDoc.SetRaw("user_location", userLocation.Raw)
	}
	return tDoc.Bytes(), true
}

func responsesToolName(tool ojson.Result) string {
	if name := strings.TrimSpace(tool.Get("name").String()); name != "" {
		return name
	}
	return strings.TrimSpace(tool.Get("function.name").String())
}

func responsesToolDescription(tool ojson.Result) string {
	if description := tool.Get("description").String(); description != "" {
		return description
	}
	return tool.Get("function.description").String()
}

func responsesToolParameters(tool ojson.Result) ojson.Result {
	for _, path := range []string{
		"parameters",
		"parametersJsonSchema",
		"input_schema",
		"function.parameters",
		"function.parametersJsonSchema",
	} {
		if parameters := tool.Get(path); parameters.Exists() {
			return parameters
		}
	}
	return ojson.Result{}
}

func qualifyResponsesNamespaceToolName(namespaceName, childName string) string {
	childName = strings.TrimSpace(childName)
	if childName == "" || namespaceName == "" || strings.HasPrefix(childName, "mcp__") {
		return childName
	}
	if childName == namespaceName || strings.HasPrefix(childName, namespaceName+"__") {
		return childName
	}
	if strings.HasSuffix(namespaceName, "__") {
		return namespaceName + childName
	}
	return namespaceName + "__" + childName
}

func splitResponsesQualifiedFunctionCallFromRequest(requestRawJSON []byte, qualifiedName string, toolSearch bool) (name, namespace string) {
	qualifiedName = strings.TrimSpace(qualifiedName)
	if qualifiedName == "" {
		return "", ""
	}

	root := util.ParseGJSONBytesNoCopy(requestRawJSON)
	winners := responsesToolWinners(root, toolSearch)
	toolNames := buildClaudeToolNamesWithWinners(root, winners, toolSearch)
	identity := toolNames.identity(qualifiedName)

	descriptor, ok := winners[identity]
	if !ok {
		descriptor, ok = uniqueNamespaceChildWinner(winners, identity)
	}
	if !ok {
		return identity, ""
	}
	if !descriptor.direct {
		return descriptor.childName, descriptor.namespace
	}
	return identity, ""
}

func isUnsupportedOpenAIBuiltinToolType(toolType string) bool {
	switch toolType {
	case "image_generation", "file_search", "code_interpreter", "computer_use_preview":
		return true
	default:
		return false
	}
}

// normalizeCodexAgentMessages rewrites Codex multi-agent v2 "agent_message"
// input items into plain user "message" items so the Claude translator does
// not drop the delegated task text. Encrypted content parts are surfaced as
// input_text, mirroring the multi-agent v2 optimizer used for other upstreams.
func normalizeCodexAgentMessages(payload []byte) []byte {
	input := ojson.GetBytesNoCopy(payload, "input")
	if !input.IsArray() {
		return payload
	}
	var updatedDoc *ojson.Doc
	for itemIndex, item := range input.Array() {
		if strings.TrimSpace(item.Get("type").String()) != "agent_message" {
			continue
		}
		if updatedDoc == nil {
			updatedDoc = ojson.NewDoc(payload)
		}
		itemPath := "input." + strconv.Itoa(itemIndex)
		if content := item.Get("content"); content.IsArray() {
			for partIndex, part := range content.Array() {
				if strings.TrimSpace(part.Get("type").String()) != "encrypted_content" {
					continue
				}
				enc := part.Get("encrypted_content")
				if enc.Type != ojson.String {
					continue
				}
				partPath := itemPath + ".content." + strconv.Itoa(partIndex)
				if errSet := updatedDoc.Set(partPath+".type", "input_text"); errSet != nil {
					return payload
				}
				if errSet := updatedDoc.Set(partPath+".text", enc.String()); errSet != nil {
					return payload
				}
				if errDelete := updatedDoc.Delete(partPath + ".encrypted_content"); errDelete != nil {
					return payload
				}
			}
		}
		if errSet := updatedDoc.Set(itemPath+".role", "user"); errSet != nil {
			return payload
		}
		if errSet := updatedDoc.Set(itemPath+".type", "message"); errSet != nil {
			return payload
		}
	}
	if updatedDoc == nil {
		return payload
	}
	return updatedDoc.Bytes()
}
