package responses

import (
	"bytes"
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	applypatch "github.com/router-for-me/CLIProxyAPI/v8/internal/client/codex/apply-patch"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/signature"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

type interactionsSyntheticReasoningState struct {
	ItemID      string
	Signature   string
	Summary     string
	OutputIndex int
	Added       bool
	Done        bool
}

type interactionsToResponsesStreamState struct {
	translatorcommon.ApplyPatchErrorState
	ID                    string
	ItemIDPrefix          string
	EnvironmentID         string
	FunctionCalls         map[int]*interactionsFunctionCallState
	ItemIDs               map[int]string
	ItemTypes             map[int]string
	StepOutputIndexes     map[int]int
	OutputIndexOffset     int
	ReasoningEncrypted    map[int]string
	ReasoningSummaries    map[int][]string
	ReasoningStarted      map[int]bool
	ReasoningStopPending  map[int]bool
	ReasoningStopped      map[int]bool
	PreStepReasoning      map[int][]*interactionsSyntheticReasoningState
	TextOutputs           map[int]*strings.Builder
	Seq                   int
	Done                  bool
	Terminal              bool
	SourceFailed          bool
	ToolIdentityMap       map[string]util.ResponsesToolIdentity
	PendingEnvelopeError  error
	PendingIdentityErrors map[int]error
	ItemIdentityIndexes   map[string]int
	CallIdentityIndexes   map[string]int
	ForAntigravity        bool
}

type interactionsFunctionCallState struct {
	ID                   string
	CallID               string
	ItemIDSeen           bool
	CallIDSeen           bool
	InitialArguments     string
	Signature            string
	RawName              string
	Added                bool
	PatchCall            *translatorcommon.ApplyPatchCallState
	PendingError         error
	SnapshotArguments    string
	SnapshotInput        string
	HasSnapshot          bool
	Name                 string
	Namespace            string
	IsCustom             bool
	Arguments            strings.Builder
	ArgumentFragments    []string
	SourceStopped        bool
	StopPending          bool
	IdentityFinalized    bool
	ArgumentsDoneEmitted bool
	ItemDoneEmitted      bool
}

type responsesToInteractionsStreamState struct {
	ID                  string
	Created             bool
	StatusUpdated       bool
	Completed           bool
	Done                bool
	StepIndex           int
	ActiveStepIndex     int
	ActiveStepType      string
	ActiveStepOpen      bool
	SentText            map[string]bool
	UnkeyedTextDelta    bool
	FunctionCallIndexes map[string]int
	FunctionArgsSent    map[string]bool
}

func ConvertInteractionsResponseToOpenAIResponses(ctx context.Context, modelName string, originalRequestRawJSON, requestRawJSON, rawJSON []byte, param *any) [][]byte {
	_ = ctx
	if param == nil {
		var local any
		param = &local
	}
	if *param == nil {
		*param = &interactionsToResponsesStreamState{ItemIDPrefix: uuid.NewString()}
	}
	st := (*param).(*interactionsToResponsesStreamState)
	if st.ItemIDPrefix == "" {
		st.ItemIDPrefix = uuid.NewString()
	}
	st.ForAntigravity = isAntigravityModel(modelName)
	if st.FunctionCalls == nil {
		st.FunctionCalls = make(map[int]*interactionsFunctionCallState)
	}
	if st.ItemIDs == nil {
		st.ItemIDs = make(map[int]string)
	}
	if st.ItemTypes == nil {
		st.ItemTypes = make(map[int]string)
	}
	if st.StepOutputIndexes == nil {
		st.StepOutputIndexes = make(map[int]int)
	}
	if st.ReasoningEncrypted == nil {
		st.ReasoningEncrypted = make(map[int]string)
	}
	if st.ReasoningSummaries == nil {
		st.ReasoningSummaries = make(map[int][]string)
	}
	if st.ReasoningStarted == nil {
		st.ReasoningStarted = make(map[int]bool)
	}
	if st.ReasoningStopPending == nil {
		st.ReasoningStopPending = make(map[int]bool)
	}
	if st.ReasoningStopped == nil {
		st.ReasoningStopped = make(map[int]bool)
	}
	if st.PreStepReasoning == nil {
		st.PreStepReasoning = make(map[int][]*interactionsSyntheticReasoningState)
	}
	if st.TextOutputs == nil {
		st.TextOutputs = make(map[int]*strings.Builder)
	}
	if st.ToolIdentityMap == nil {
		reqJSON := originalRequestRawJSON
		if len(reqJSON) == 0 {
			reqJSON = requestRawJSON
		}
		if len(reqJSON) > 0 {
			st.ToolIdentityMap = interactionsToolIdentityMap(reqJSON, st.ForAntigravity)
		}
	}
	return convertInteractionsEventToResponses(modelName, originalRequestRawJSON, requestRawJSON, rawJSON, st)
}

func ConvertInteractionsResponseToOpenAIResponsesNonStream(ctx context.Context, modelName string, originalRequestRawJSON, requestRawJSON, rawJSON []byte, param *any) []byte {
	_ = ctx
	_ = originalRequestRawJSON
	_ = requestRawJSON
	root := util.ParseGJSONBytesNoCopy(rawJSON)
	outDoc := ojson.NewDocString(`{"id":"","object":"response","status":"completed","model":"","output":[]}`)
	_ = outDoc.Set("id", interactionsResponsesID(root, nil))
	_ = outDoc.Set("model", responseModel(modelName, root))
	steps := root.Get("steps")
	if !steps.Exists() {
		steps = root.Get("interaction.steps")
	}
	forAntigravity := isAntigravityModel(responseModel(modelName, root))
	reqJSON := originalRequestRawJSON
	if len(reqJSON) == 0 {
		reqJSON = requestRawJSON
	}
	var toolIdentityMap map[string]util.ResponsesToolIdentity
	if len(reqJSON) > 0 {
		toolIdentityMap = interactionsToolIdentityMap(reqJSON, forAntigravity)
	}
	patchEnabled := false
	for _, identity := range toolIdentityMap {
		if identity.ApplyPatch {
			patchEnabled = true
			break
		}
	}
	var toolInputError error
	status := firstNonEmpty(root.Get("status").String(), root.Get("interaction.status").String())
	sourceError := firstExisting(root.Get("error"), root.Get("interaction.error"))
	if patchEnabled && (status == "failed" || (sourceError.Exists() && sourceError.Type != ojson.Null)) {
		toolInputError = fmt.Errorf("upstream apply_patch interaction failed")
	}
	var outputs [][]byte
	fallbackItemPrefix := uuid.NewString()
	stepIndex := 0
	steps.ForEach(func(_, step ojson.Result) bool {
		currentStepIndex := stepIndex
		stepIndex++
		if toolInputError != nil {
			return false
		}
		if patchEnabled && step.Get("type").String() == "function_call" && step.Get("name").String() == "" {
			toolInputError = fmt.Errorf("unresolved Interactions apply_patch call identity")
			return false
		}
		if step.Get("type").String() == "function_call" && toolIdentityMap[step.Get("name").String()].ApplyPatch {
			if !ojson.ValidBytes(rawJSON) {
				toolInputError = fmt.Errorf("invalid Interactions apply_patch response JSON")
				return false
			}
			var patchCall translatorcommon.ApplyPatchCallState
			if _, _, errFinishArguments := patchCall.FinishArguments(jsonStringValue(step.Get("arguments"), "{}")); errFinishArguments != nil {
				toolInputError = errFinishArguments
				return false
			}
		}
		if step.Get("type").String() == "function_call" {
			if sig := interactionsThoughtSignature(step); sig != "" && !responsesOutputsEndWithReasoningSignature(outputs, sig) {
				reasoningDoc := ojson.NewDocString(`{"type":"reasoning","encrypted_content":"","summary":[]}`)
				_ = reasoningDoc.Set("encrypted_content", sig)
				outputs = append(outputs, reasoningDoc.Bytes())
			}
		}
		if item, ok := interactionsStepToResponsesOutput(step, currentStepIndex, fallbackItemPrefix, forAntigravity, toolIdentityMap); ok {
			outputs = append(outputs, item)
		}
		return true
	})
	if toolInputError != nil {
		if param != nil {
			state := &translatorcommon.ApplyPatchErrorState{}
			state.SetToolInputError(toolInputError)
			*param = state
		}
		return nil
	}
	if len(outputs) > 0 {
		_ = outDoc.SetRawBytes("output", translatorcommon.JoinRawArray(outputs))
	}
	interactionStatus := firstNonEmpty(root.Get("status").String(), root.Get("interaction.status").String())
	interactionFinishReason := firstNonEmpty(root.Get("finish_reason").String(), root.Get("interaction.finish_reason").String())
	if interactionFinishReason == "content_filter" {
		_ = outDoc.Set("status", "incomplete")
		_ = outDoc.Set("incomplete_details.reason", "content_filter")
	} else if interactionStatus == "incomplete" || interactionFinishReason == "length" || interactionFinishReason == "max_tokens" {
		_ = outDoc.Set("status", "incomplete")
		_ = outDoc.Set("incomplete_details.reason", "max_output_tokens")
	}
	if envID := firstNonEmpty(root.Get("environment_id").String(), root.Get("interaction.environment_id").String(), root.Get("environment.id").String(), root.Get("interaction.environment.id").String()); envID != "" {
		_ = outDoc.Set("environment_id", envID)
	}
	setResponsesUsageFromInteractionsDoc(outDoc, "usage", translatorcommon.InteractionsUsage(root))
	return outDoc.Bytes()
}

func convertInteractionsEventToResponses(modelName string, originalRequestRawJSON, requestRawJSON, rawJSON []byte, st *interactionsToResponsesStreamState) [][]byte {
	if st.Done || st.ToolInputError() != nil || st.SourceFailed {
		return nil
	}
	payload := interactionsSSEPayload(rawJSON)
	if len(payload) == 0 {
		return nil
	}
	// A source sentinel remains legal after response completion, but only once.
	isDone := bytes.Equal(bytes.TrimSpace(payload), []byte("[DONE]")) || (ojson.ValidBytes(payload) && ojson.GetBytesNoCopy(payload, "event_type").String() == "done")
	if isDone {
		events := interactionsFinishPatchCalls(st)
		if st.ToolInputError() != nil {
			return events
		}
		st.Done = true
		st.Terminal = true
		return append(events, []byte("data: [DONE]"))
	}
	if st.Terminal {
		return nil
	}
	root := util.ParseGJSONBytesNoCopy(payload)
	if !root.Exists() {
		return nil
	}
	if !ojson.ValidBytes(payload) {
		errJSON := fmt.Errorf("invalid Interactions apply_patch event JSON")
		index, errResolveStepIndex := interactionsResolveStepIndex(root.Get("index"), root.Get("step"), 0, st)
		if errResolveStepIndex != nil {
			return interactionsPatchFailure(st, errResolveStepIndex)
		}
		if strings.HasPrefix(root.Get("event_type").String(), "step.") {
			call := st.FunctionCalls[index]
			if call == nil {
				call = &interactionsFunctionCallState{ID: strings.Clone(root.Get("step.id").String()), CallID: strings.Clone(root.Get("step.call_id").String()), ItemIDSeen: root.Get("step.id").String() != "", CallIDSeen: root.Get("step.call_id").String() != ""}
				st.FunctionCalls[index] = call
			}
			if call.PendingError == nil {
				call.PendingError = errJSON
			}
			if st.ToolIdentityMap[call.RawName].ApplyPatch || st.ToolIdentityMap[root.Get("step.name").String()].ApplyPatch {
				return interactionsPatchFailure(st, errJSON)
			}
		} else {
			if st.PendingEnvelopeError == nil {
				st.PendingEnvelopeError = errJSON
			}
			for _, call := range st.FunctionCalls {
				if call.PatchCall != nil {
					return interactionsPatchFailure(st, st.PendingEnvelopeError)
				}
			}
		}
	}
	switch root.Get("event_type").String() {
	case "interaction.created":
		return [][]byte{responsesCreatedEvent(modelName, originalRequestRawJSON, requestRawJSON, root, st)}
	case "step.start":
		return interactionsStepStartToResponses(modelName, root, st)
	case "step.delta":
		return interactionsStepDeltaToResponses(root, st)
	case "step.stop":
		return interactionsStepStopToResponses(root, st)
	case "interaction.completed", "finish":
		var events [][]byte
		steps := firstExisting(root.Get("interaction.steps"), root.Get("steps"))
		patchEnabled := interactionsHasPatchBridge(st)
		steps.ForEach(func(key, step ojson.Result) bool {
			index, errResolveStepIndex := interactionsResolveStepIndex(step.Get("index"), step, int(key.Int()), st)
			if errResolveStepIndex != nil {
				events = append(events, interactionsPatchFailure(st, errResolveStepIndex)...)
				return false
			}
			call := st.FunctionCalls[index]
			// Patch-enabled unnamed functions retain evidence before final snapshot filtering.
			if call == nil || (call.PatchCall == nil && !st.ToolIdentityMap[call.RawName].ApplyPatch && (!patchEnabled || call.RawName != "")) {
				if step.Get("type").String() != "function_call" {
					return true
				}
				unresolved := patchEnabled && (step.Get("name").String() == "" || (call != nil && call.RawName == ""))
				if !st.ToolIdentityMap[step.Get("name").String()].ApplyPatch && !unresolved {
					return true
				}
			}
			events = append(events, interactionsUpdateFunctionCall(index, step, st, false)...)
			return !st.Terminal
		})
		if st.Terminal {
			return events
		}
		events = append(events, interactionsFinishPatchCalls(st)...)
		if st.Terminal {
			return events
		}
		events = append(events, interactionsReconcileCompletedThoughts(steps, st)...)
		st.Terminal = true
		return append(events, responsesCompletedEvent(modelName, root, st))
	case "response.failed", "interaction.failed":
		if interactionsHasPatchBridge(st) {
			return interactionsPatchFailure(st, fmt.Errorf("upstream apply_patch interaction failed"))
		}
		st.SourceFailed = true
		st.Terminal = true
		return [][]byte{responsesFailedEvent(modelName, root, st)}

	}
	return nil
}

func interactionsStepToResponsesOutput(step ojson.Result, stepIndex int, fallbackItemPrefix string, forAntigravity bool, toolIdentityMap map[string]util.ResponsesToolIdentity) ([]byte, bool) {
	switch step.Get("type").String() {
	case "model_output":
		itemDoc := ojson.NewDocString(`{"type":"message","role":"assistant","content":[]}`)
		if id := firstNonEmpty(step.Get("id").String(), step.Get("step_id").String()); id != "" {
			_ = itemDoc.Set("id", id)
		}
		content := step.Get("content")
		if content.Type == ojson.String {
			part := []byte(`{"type":"output_text","text":""}`)
			part, _ = ojson.SetBytes(part, "text", content.String())
			translatorcommon.SetRawArrayItemsDoc(itemDoc, "content", [][]byte{part})
		} else {
			var parts [][]byte
			content.ForEach(func(_, part ojson.Result) bool {
				if converted, ok := interactionsContentPartToResponses(part, "assistant"); ok {
					parts = append(parts, converted)
				}
				return true
			})
			if len(parts) > 0 {
				translatorcommon.SetRawArrayItemsDoc(itemDoc, "content", parts)
			}
		}
		return itemDoc.Bytes(), true
	case "thought":
		itemDoc := ojson.NewDocString(`{"type":"reasoning","summary":[]}`)
		if signature := interactionsThoughtSignature(step); signature != "" {
			_ = itemDoc.Set("encrypted_content", signature)
		}
		texts := interactionsThoughtSummaryTexts(step)
		if len(texts) > 0 {
			summaries := make([][]byte, 0, len(texts))
			for _, text := range texts {
				part := []byte(`{"type":"summary_text","text":""}`)
				part, _ = ojson.SetBytes(part, "text", text)
				summaries = append(summaries, part)
			}
			translatorcommon.SetRawArrayItemsDoc(itemDoc, "summary", summaries)
		}
		return itemDoc.Bytes(), true
	case "function_call":
		itemDoc := interactionsFunctionCallToResponsesDocWithIdentity(step, forAntigravity, toolIdentityMap)
		prefix := fallbackItemPrefix
		if prefix == "" {
			prefix = uuid.NewString()
		}
		itemID := firstNonEmpty(step.Get("id").String(), step.Get("call_id").String(), fmt.Sprintf("fc_%s_%d", prefix, stepIndex))
		callID := firstNonEmpty(itemDoc.Get("call_id").String(), itemID)
		_ = itemDoc.Set("id", itemID)
		_ = itemDoc.Set("call_id", callID)
		_ = itemDoc.Set("status", "completed")
		return itemDoc.Bytes(), true
	}
	return nil, false
}

func interactionsResponsesID(root ojson.Result, st *interactionsToResponsesStreamState) string {
	upstreamID := firstNonEmpty(root.Get("interaction.id").String(), root.Get("id").String())
	if st != nil && st.ID != "" {
		if upstreamID != "" && upstreamID != st.ID && isSyntheticResponsesID(st.ID) && !isSyntheticResponsesID(upstreamID) {
			recordSyntheticResponsesUpstreamID(st.ID, upstreamID)
		}
		return st.ID
	}
	if upstreamID != "" {
		if st != nil {
			st.ID = strings.Clone(upstreamID)
		}
		return upstreamID
	}
	synthetic := syntheticResponsesIDPrefix + uuid.NewString()
	if st != nil {
		if st.ItemIDPrefix != "" {
			synthetic = syntheticResponsesIDPrefix + st.ItemIDPrefix
		}
		st.ID = synthetic
		return st.ID
	}
	return synthetic
}

func responsesCreatedEvent(modelName string, originalRequestRawJSON, requestRawJSON []byte, root ojson.Result, st *interactionsToResponsesStreamState) []byte {
	payloadDoc := ojson.NewDocString(`{"type":"response.created","response":{"id":"","object":"response","status":"in_progress","model":"","output":[]}}`)
	_ = payloadDoc.Set("sequence_number", nextResponsesSeq(st))
	id := interactionsResponsesID(root, st)
	_ = payloadDoc.Set("response.id", id)
	_ = payloadDoc.Set("response.model", modelName)
	if envID := firstNonEmpty(root.Get("interaction.environment_id").String(), root.Get("environment_id").String(), root.Get("environment.id").String(), root.Get("interaction.environment.id").String()); envID != "" {
		if st != nil {
			st.EnvironmentID = strings.Clone(envID)
		}
		_ = payloadDoc.Set("response.environment_id", envID)
	}
	requestModelName := translatorcommon.RequestModelName(originalRequestRawJSON, requestRawJSON)
	if requestModelName == "" {
		requestModelName = modelName
	}
	if requestModelName != "" {
		_ = payloadDoc.Set("response.model", requestModelName)
	}
	return emitResponsesEvent("response.created", payloadDoc.Bytes())
}

func interactionsStepStartToResponses(modelName string, root ojson.Result, st *interactionsToResponsesStreamState) [][]byte {
	step := root.Get("step")
	index, errResolveStepIndex := interactionsResolveStepIndex(root.Get("index"), step, 0, st)
	if errResolveStepIndex != nil {
		return interactionsPatchFailure(st, errResolveStepIndex)
	}
	stepType := step.Get("type").String()
	// A repeated start must not overwrite a possible patch call's type evidence.
	if call := st.FunctionCalls[index]; call != nil && (call.PatchCall != nil || st.ToolIdentityMap[call.RawName].ApplyPatch || (call.RawName == "" && interactionsHasPatchBridge(st))) {
		return interactionsUpdateFunctionCall(index, step, st, true)
	}
	itemID := firstNonEmpty(step.Get("id").String(), step.Get("call_id").String(), interactionsFallbackItemID(st, index))
	if stepType == "function_call" {
		return interactionsUpdateFunctionCall(index, step, st, true)
	}
	// Starting any non-function_call step closes any preceding pending unsigned thought.
	prefixEvents := flushPendingResponsesThoughtsBefore(index, st)
	st.ItemIDs[index] = strings.Clone(itemID)
	st.ItemTypes[index] = strings.Clone(stepType)
	switch stepType {
	case "model_output":
		outIdx := responsesStepOutputIndex(index, st)
		addedDoc := ojson.NewDocString(`{"type":"response.output_item.added","output_index":0,"item":{"id":"","type":"message","status":"in_progress","role":"assistant","content":[]}}`)
		_ = addedDoc.Set("sequence_number", nextResponsesSeq(st))
		_ = addedDoc.Set("output_index", outIdx)
		_ = addedDoc.Set("item.id", itemID)
		partDoc := ojson.NewDocString(`{"type":"response.content_part.added","output_index":0,"content_index":0,"item_id":"","part":{"type":"output_text","text":""}}`)
		_ = partDoc.Set("sequence_number", nextResponsesSeq(st))
		_ = partDoc.Set("output_index", outIdx)
		_ = partDoc.Set("item_id", itemID)
		return append(prefixEvents, emitResponsesEvent("response.output_item.added", addedDoc.Bytes()), emitResponsesEvent("response.content_part.added", partDoc.Bytes()))
	case "thought":
		_, addedDelta := recordThoughtStepSnapshot(index, step, st)
		events := append(prefixEvents, ensureResponsesThoughtStarted(index, itemID, st)...)
		if addedDelta != "" {
			events = append(events, emitResponsesReasoningSummaryDelta(index, addedDelta, st))
		}
		return events

	}
	return prefixEvents
}

func interactionsStepDeltaToResponses(root ojson.Result, st *interactionsToResponsesStreamState) [][]byte {
	index, errResolveStepIndex := interactionsResolveStepIndex(root.Get("index"), root.Get("step"), 0, st)
	if errResolveStepIndex != nil {
		return interactionsPatchFailure(st, errResolveStepIndex)
	}
	// Check the source barrier before a same-event snapshot or identity update can
	// replay fragments and publish completion. Unknown names retain the violation.
	if call := st.FunctionCalls[index]; call != nil && call.SourceStopped && root.Get("delta.type").String() == "arguments_delta" && root.Get("delta.arguments").String() != "" {
		errSourceStop := fmt.Errorf("apply_patch delta after source stop")
		if call.PatchCall != nil || st.ToolIdentityMap[call.RawName].ApplyPatch || st.ToolIdentityMap[root.Get("step.name").String()].ApplyPatch {
			return interactionsPatchFailure(st, errSourceStop)
		}
		if call.RawName == "" && interactionsHasPatchBridge(st) && call.PendingError == nil {
			call.PendingError = errSourceStop
		}
	}
	if root.Get("step").IsObject() {
		updates := interactionsUpdateFunctionCall(index, root.Get("step"), st, false)
		if st.Terminal {
			return updates
		}
		// Process the same real delta after its late identity update, without
		// replaying the update or turning its snapshot into parameter fragments.
		rawDoc := ojson.NewDocString(root.Raw)
		_ = rawDoc.Delete("step")
		_ = rawDoc.Set("index", index)
		return append(updates, interactionsStepDeltaToResponses(util.ParseGJSONBytesNoCopy(rawDoc.Bytes()), st)...)
	}
	delta := root.Get("delta")
	switch delta.Get("type").String() {
	case "thought_summary", "thought", "raw_thought":
		if st.ReasoningStopped[index] {
			return nil
		}
		var events [][]byte
		if (st.ItemTypes[index] == "" || st.ItemTypes[index] == "thought") && !st.ReasoningStarted[index] {
			events = append(events, flushPendingResponsesThoughtsBefore(index, st)...)
			events = append(events, ensureResponsesThoughtStarted(index, "", st)...)
		}
		text := firstNonEmpty(delta.Get("content.text").String(), delta.Get("text").String())
		recordResponsesReasoningSummary(st, index, text)
		return append(events, emitResponsesReasoningSummaryDelta(index, text, st))
	case "thought_signature":
		if sig := interactionsThoughtSignature(delta); sig != "" {
			if st.ItemTypes[index] == "" {
				st.ItemTypes[index] = "thought"
				if st.ItemIDs[index] == "" {
					st.ItemIDs[index] = interactionsFallbackItemID(st, index)
				}
			}
			if st.ItemTypes[index] == "thought" {
				if st.ReasoningStopped[index] {
					return nil
				}
				st.ReasoningEncrypted[index] = strings.Clone(sig)
				if st.ReasoningStopPending[index] {
					return finishResponsesThoughtStep(index, st)
				}
			} else {
				return attachLateThoughtSignature(index, sig, st)
			}
		}
		return nil
	case "arguments_delta":
		arguments := delta.Get("arguments").String()
		if st.FunctionCalls[index] == nil {
			st.FunctionCalls[index] = &interactionsFunctionCallState{}
		}
		if call := st.FunctionCalls[index]; call != nil {
			if delta.Get("invalid_json_str").Exists() {
				call.PendingError = fmt.Errorf("legacy freeform arguments are invalid for apply_patch")
				if call.PatchCall != nil || st.ToolIdentityMap[call.RawName].ApplyPatch {
					return interactionsPatchFailure(st, call.PendingError)
				}
			}
			if call.PatchCall != nil {
				if call.ItemDoneEmitted && arguments != "" {
					return interactionsPatchFailure(st, fmt.Errorf("apply_patch delta after item completion"))
				}
				call.Arguments.WriteString(arguments)
				delta, errPushArguments := call.PatchCall.PushArguments(arguments)
				if errPushArguments != nil {
					return interactionsPatchFailure(st, errPushArguments)
				}
				return interactionsPatchDelta(st, call, delta)
			}
			if call.ItemDoneEmitted {
				return nil
			}
			call.Arguments.WriteString(arguments)
			if !call.SourceStopped && (call.RawName == "" || st.ToolIdentityMap[call.RawName].ApplyPatch) {
				call.ArgumentFragments = append(call.ArgumentFragments, strings.Clone(arguments))
			}
			if call.RawName == "" {
				return nil
			}
			if call.IsCustom {
				return nil
			}
		}
		return [][]byte{responsesFunctionCallArgumentsDeltaToResponses(index, st.ItemIDs[index], arguments, st)}
	default:
		var prefixEvents [][]byte
		if st.ItemTypes[index] != "thought" {
			prefixEvents = flushPendingResponsesThoughtsBefore(index, st)
		}
		outIdx := responsesStepOutputIndex(index, st)
		payloadDoc := ojson.NewDocString(`{"type":"response.output_text.delta","output_index":0,"content_index":0,"item_id":"","delta":""}`)
		_ = payloadDoc.Set("sequence_number", nextResponsesSeq(st))
		_ = payloadDoc.Set("output_index", outIdx)
		_ = payloadDoc.Set("item_id", st.ItemIDs[index])
		text := delta.Get("text").String()
		recordResponsesTextOutput(st, index, text)
		_ = payloadDoc.Set("delta", text)
		return append(prefixEvents, emitResponsesEvent("response.output_text.delta", payloadDoc.Bytes()))
	}
}

func responsesFunctionCallArgumentsDeltaToResponses(index int, itemID, arguments string, st *interactionsToResponsesStreamState) []byte {
	outIdx := responsesStepOutputIndex(index, st)
	payloadDoc := ojson.NewDocString(`{"type":"response.function_call_arguments.delta","output_index":0,"item_id":"","delta":""}`)
	_ = payloadDoc.Set("sequence_number", nextResponsesSeq(st))
	_ = payloadDoc.Set("output_index", outIdx)
	_ = payloadDoc.Set("item_id", itemID)
	_ = translatorcommon.SetStringWithoutHTMLEscapeDoc(payloadDoc, "delta", arguments)
	return emitResponsesEvent("response.function_call_arguments.delta", payloadDoc.Bytes())
}

func responsesFunctionCallArgumentsDoneToResponses(index int, itemID, arguments string, st *interactionsToResponsesStreamState) []byte {
	outIdx := responsesStepOutputIndex(index, st)
	payloadDoc := ojson.NewDocString(`{"type":"response.function_call_arguments.done","output_index":0,"item_id":"","arguments":""}`)
	_ = payloadDoc.Set("sequence_number", nextResponsesSeq(st))
	_ = payloadDoc.Set("output_index", outIdx)
	_ = payloadDoc.Set("item_id", itemID)
	_ = translatorcommon.SetStringWithoutHTMLEscapeDoc(payloadDoc, "arguments", arguments)
	return emitResponsesEvent("response.function_call_arguments.done", payloadDoc.Bytes())
}

func responsesCustomToolCallInputDoneToResponses(index int, itemID, input string, st *interactionsToResponsesStreamState) []byte {
	outIdx := responsesStepOutputIndex(index, st)
	payloadDoc := ojson.NewDocString(`{"type":"response.custom_tool_call_input.done","output_index":0,"item_id":"","input":""}`)
	_ = payloadDoc.Set("sequence_number", nextResponsesSeq(st))
	_ = payloadDoc.Set("output_index", outIdx)
	_ = payloadDoc.Set("item_id", itemID)
	_ = payloadDoc.Set("input", input)
	return emitResponsesEvent("response.custom_tool_call_input.done", payloadDoc.Bytes())
}

func interactionsStepStopToResponses(root ojson.Result, st *interactionsToResponsesStreamState) [][]byte {
	index, errResolveStepIndex := interactionsResolveStepIndex(root.Get("index"), root.Get("step"), 0, st)
	if errResolveStepIndex != nil {
		return interactionsPatchFailure(st, errResolveStepIndex)
	}
	// Source completion is independent of downstream identity and publication,
	// including candidates established by arguments before their first start.
	if call := st.FunctionCalls[index]; call != nil {
		call.SourceStopped = true
		if call.RawName == "" {
			call.StopPending = true
		}
	}
	var updates [][]byte
	if stepObj := root.Get("step"); stepObj.IsObject() {
		if st.ItemTypes[index] == "function_call" {
			updates = interactionsUpdateFunctionCall(index, stepObj, st, false)
			if st.Terminal {
				return updates
			}
		} else if st.ItemTypes[index] == "thought" || (st.ItemTypes[index] == "" && stepObj.Get("type").String() == "thought") {
			if st.ItemTypes[index] == "" {
				st.ItemTypes[index] = "thought"
				st.ItemIDs[index] = strings.Clone(firstNonEmpty(stepObj.Get("id").String(), interactionsFallbackItemID(st, index)))
			}
			_, addedDelta := recordThoughtStepSnapshot(index, stepObj, st)
			if addedDelta != "" && st.ReasoningStarted[index] && !st.ReasoningStopped[index] {
				updates = append(updates, emitResponsesReasoningSummaryDelta(index, addedDelta, st))
			}
		}
	}
	itemID := st.ItemIDs[index]
	switch st.ItemTypes[index] {
	case "model_output":
		outIdx := responsesStepOutputIndex(index, st)
		text := ""
		if builder := st.TextOutputs[index]; builder != nil {
			text = builder.String()
		}
		textDoneDoc := ojson.NewDocString(`{"type":"response.output_text.done","output_index":0,"content_index":0,"item_id":"","text":"","logprobs":[]}`)
		_ = textDoneDoc.Set("sequence_number", nextResponsesSeq(st))
		_ = textDoneDoc.Set("output_index", outIdx)
		_ = textDoneDoc.Set("item_id", itemID)
		_ = textDoneDoc.Set("text", text)
		partDoc := ojson.NewDocString(`{"type":"response.content_part.done","output_index":0,"content_index":0,"item_id":"","part":{"type":"output_text","text":""}}`)
		_ = partDoc.Set("sequence_number", nextResponsesSeq(st))
		_ = partDoc.Set("output_index", outIdx)
		_ = partDoc.Set("item_id", itemID)
		_ = partDoc.Set("part.text", text)
		doneDoc := ojson.NewDocString(`{"type":"response.output_item.done","output_index":0,"item":{"id":"","type":"message","status":"completed","role":"assistant","content":[]}}`)
		_ = doneDoc.Set("sequence_number", nextResponsesSeq(st))
		_ = doneDoc.Set("output_index", outIdx)
		_ = doneDoc.Set("item.id", itemID)
		outputText := []byte(`{"type":"output_text","text":""}`)
		outputText, _ = ojson.SetBytes(outputText, "text", text)
		_ = doneDoc.SetRawBytes("item.content.-1", outputText)
		return [][]byte{emitResponsesEvent("response.output_text.done", textDoneDoc.Bytes()), emitResponsesEvent("response.content_part.done", partDoc.Bytes()), emitResponsesEvent("response.output_item.done", doneDoc.Bytes())}
	case "function_call":
		call := st.FunctionCalls[index]
		if call == nil {
			call = &interactionsFunctionCallState{ID: strings.Clone(itemID), SourceStopped: true}
			st.FunctionCalls[index] = call
		}
		if call.RawName == "" {
			call.StopPending = true
			return updates
		}
		if st.ToolIdentityMap[call.RawName].ApplyPatch && call.PatchCall == nil {
			call.StopPending = true
			return updates
		}
		if call.ItemDoneEmitted {
			return updates
		}
		outIdx := responsesStepOutputIndex(index, st)
		events := updates
		if call.PatchCall != nil {
			args := call.SnapshotArguments
			if !call.HasSnapshot {
				args = call.Arguments.String()
			}
			if call.HasSnapshot && ojson.Valid(call.Arguments.String()) {
				var source translatorcommon.ApplyPatchCallState
				_, input, errFinishArguments := source.FinishArguments(call.Arguments.String())
				if errFinishArguments != nil {
					return interactionsPatchFailure(st, errFinishArguments)
				}
				if input != call.SnapshotInput {
					return interactionsPatchFailure(st, fmt.Errorf("apply_patch complete source conflicts with snapshot"))
				}
			}
			tail, input, errFinishArguments := call.PatchCall.FinishArguments(args)
			if errFinishArguments != nil {
				return interactionsPatchFailure(st, errFinishArguments)
			}
			events = append(events, interactionsPatchDelta(st, call, tail)...)
			events = append(events, emitResponsesEvent("response.custom_tool_call_input.done", translatorcommon.ApplyPatchInputDone(call.PatchCall, input, nextResponsesSeq(st))))
			item, _ := responsesCompletedOutputItem(index, "function_call", st)
			doneDoc := ojson.NewDocString(`{"type":"response.output_item.done"}`)
			_ = doneDoc.Set("sequence_number", nextResponsesSeq(st))
			_ = doneDoc.Set("output_index", outIdx)
			_ = doneDoc.SetRawBytes("item", item)
			call.ItemDoneEmitted = true
			call.ArgumentsDoneEmitted = true
			return append(events, emitResponsesEvent("response.output_item.done", doneDoc.Bytes()))
		}
		if call.IsCustom {
			input := util.UnwrapResponsesCustomToolInput(call.Arguments.String())
			if !call.ArgumentsDoneEmitted {
				events = append(events, responsesCustomToolCallInputDoneToResponses(index, itemID, input, st))
				call.ArgumentsDoneEmitted = true
			}
			doneDoc := ojson.NewDocString(`{"type":"response.output_item.done","output_index":0,"item":{"id":"","type":"custom_tool_call","call_id":"","name":"","input":"","status":"completed"}}`)
			_ = doneDoc.Set("sequence_number", nextResponsesSeq(st))
			_ = doneDoc.Set("output_index", outIdx)
			_ = doneDoc.Set("item.id", itemID)
			_ = doneDoc.Set("item.call_id", call.CallID)
			if call.Namespace != "" {
				_ = doneDoc.Set("item.namespace", call.Namespace)
			}
			_ = doneDoc.Set("item.name", call.Name)
			_ = doneDoc.Set("item.input", input)
			call.ItemDoneEmitted = true
			return append(events, emitResponsesEvent("response.output_item.done", doneDoc.Bytes()))
		}

		arguments := responsesFunctionCallArguments(call)
		if !call.ArgumentsDoneEmitted {
			events = append(events, responsesFunctionCallArgumentsDoneToResponses(index, itemID, arguments, st))
			call.ArgumentsDoneEmitted = true
		}
		doneDoc := ojson.NewDocString(`{"type":"response.output_item.done","output_index":0,"item":{"id":"","type":"function_call","call_id":"","name":"","arguments":"","status":"completed"}}`)
		_ = doneDoc.Set("sequence_number", nextResponsesSeq(st))
		_ = doneDoc.Set("output_index", outIdx)
		_ = doneDoc.Set("item.id", itemID)
		_ = doneDoc.Set("item.call_id", call.CallID)
		if call.Namespace != "" {
			_ = doneDoc.Set("item.namespace", call.Namespace)
		}
		_ = doneDoc.Set("item.name", call.Name)
		_ = translatorcommon.SetStringWithoutHTMLEscapeDoc(doneDoc, "item.arguments", arguments)
		call.ItemDoneEmitted = true
		return append(events, emitResponsesEvent("response.output_item.done", doneDoc.Bytes()))
	case "thought":
		if st.ReasoningStopped[index] {
			return updates
		}
		// Defer terminal done for an unsigned thought so a late signature (from a
		// subsequent delta, function_call step, or interaction.completed snapshot)
		// can attach before emitting a single output_item.done.
		if st.ReasoningEncrypted[index] == "" {
			st.ReasoningStopPending[index] = true
			return updates
		}
		return append(updates, finishResponsesThoughtStep(index, st)...)
	default:
		outIdx := responsesStepOutputIndex(index, st)
		doneDoc := ojson.NewDocString(`{"type":"response.output_item.done","output_index":0,"item":{}}`)
		_ = doneDoc.Set("sequence_number", nextResponsesSeq(st))
		_ = doneDoc.Set("output_index", outIdx)
		_ = doneDoc.SetRawBytes("item", responsesReasoningItem(index, st))
		return [][]byte{emitResponsesEvent("response.output_item.done", doneDoc.Bytes())}
	}
}

func responsesCompletedEvent(modelName string, root ojson.Result, st *interactionsToResponsesStreamState) []byte {
	eventType := "response.completed"
	status := "completed"
	interaction := root.Get("interaction")
	interactionStatus := firstNonEmpty(interaction.Get("status").String(), root.Get("status").String())
	interactionFinishReason := firstNonEmpty(interaction.Get("finish_reason").String(), root.Get("finish_reason").String())
	var incompleteReason string
	if interactionFinishReason == "content_filter" {
		eventType = "response.incomplete"
		status = "incomplete"
		incompleteReason = "content_filter"
	} else if interactionStatus == "incomplete" || interactionFinishReason == "length" || interactionFinishReason == "max_tokens" {
		eventType = "response.incomplete"
		status = "incomplete"
		incompleteReason = "max_output_tokens"
	}
	payloadDoc := ojson.NewDocString(`{"type":"response.completed","response":{"id":"","object":"response","status":"completed","model":"","output":[],"usage":{}}}`)
	_ = payloadDoc.Set("type", eventType)
	_ = payloadDoc.Set("response.status", status)
	if incompleteReason != "" {
		_ = payloadDoc.Set("response.incomplete_details.reason", incompleteReason)
	}
	_ = payloadDoc.Set("sequence_number", nextResponsesSeq(st))
	_ = payloadDoc.Set("response.id", interactionsResponsesID(root, st))
	_ = payloadDoc.Set("response.model", firstNonEmpty(interaction.Get("model").String(), modelName))
	envID := firstNonEmpty(interaction.Get("environment_id").String(), root.Get("environment_id").String(), interaction.Get("environment.id").String(), root.Get("environment.id").String())
	if envID == "" && st != nil {
		envID = st.EnvironmentID
	}
	if envID != "" {
		_ = payloadDoc.Set("response.environment_id", envID)
	}
	setResponsesCompletedOutputDoc(payloadDoc, st)
	setResponsesUsageFromInteractionsDoc(payloadDoc, "response.usage", translatorcommon.InteractionsUsage(root))
	return emitResponsesEvent(eventType, payloadDoc.Bytes())
}

func responsesFailedEvent(modelName string, root ojson.Result, st *interactionsToResponsesStreamState) []byte {
	eventType := "response.failed"
	payloadDoc := ojson.NewDocString(`{"type":"response.failed","response":{"id":"","object":"response","status":"failed","model":"","output":[],"error":{"message":"","code":"","type":"server_error"}}}`)
	_ = payloadDoc.Set("sequence_number", nextResponsesSeq(st))
	interaction := root.Get("interaction")
	_ = payloadDoc.Set("response.id", interactionsResponsesID(root, st))
	_ = payloadDoc.Set("response.model", firstNonEmpty(interaction.Get("model").String(), modelName))
	errNode := root.Get("error")
	if !errNode.Exists() && interaction.Exists() {
		errNode = interaction.Get("error")
	}
	msg := errNode.Get("message").String()
	if msg == "" {
		msg = "upstream execution failed"
	}
	code := errNode.Get("code").String()
	_ = payloadDoc.Set("response.error.message", msg)
	if code != "" {
		_ = payloadDoc.Set("response.error.code", code)
	} else {
		_ = payloadDoc.Delete("response.error.code")
	}
	errType := errNode.Get("type").String()
	if errType == "" {
		errType = "server_error"
	}
	_ = payloadDoc.Set("response.error.type", errType)
	return emitResponsesEvent(eventType, payloadDoc.Bytes())
}

func interactionsTypedThoughtSignature(step ojson.Result) string {
	raw := step.Get("signature")
	if raw.Type == ojson.String && step.Get("signature_type").String() == "openai" && signature.IsDevinOpenAIReasoningSignature(raw.String()) {
		return raw.String()
	}
	if sig := interactionsReasoningEncryptedContent(raw.String()); sig != "" {
		return sig
	}
	for _, path := range []string{
		"thought_signature",
		"thoughtSignature",
		"extra_content.google.thought_signature",
	} {
		if sig := interactionsReasoningEncryptedContent(step.Get(path).String()); sig != "" {
			return sig
		}
	}
	return ""
}

func interactionsThoughtSummaryTexts(step ojson.Result) []string {
	if summary := step.Get("summary"); summary.Exists() {
		if texts := interactionsContentTexts(summary); len(texts) > 0 {
			return texts
		}
	}
	if content := step.Get("content"); content.Exists() {
		if texts := interactionsContentTexts(content); len(texts) > 0 {
			return texts
		}
	}
	if text := step.Get("text"); text.Type == ojson.String && text.String() != "" {
		return []string{text.String()}
	}
	return nil
}

func responsesOutputsEndWithReasoningSignature(outputs [][]byte, sig string) bool {
	if len(outputs) == 0 || sig == "" {
		return false
	}
	last := util.ParseGJSONBytesNoCopy(outputs[len(outputs)-1])
	return last.Get("type").String() == "reasoning" && strings.TrimSpace(last.Get("encrypted_content").String()) == sig
}

func responsesOutputIndexUsed(candidate int, st *interactionsToResponsesStreamState) bool {
	for _, outIdx := range st.StepOutputIndexes {
		if outIdx == candidate {
			return true
		}
	}
	for _, list := range st.PreStepReasoning {
		for _, synth := range list {
			if synth != nil && synth.Added && synth.OutputIndex == candidate {
				return true
			}
		}
	}
	return false
}

func responsesStepOutputIndex(stepIndex int, st *interactionsToResponsesStreamState) int {
	if outIdx, ok := st.StepOutputIndexes[stepIndex]; ok {
		return outIdx
	}
	outIdx := stepIndex + st.OutputIndexOffset
	for responsesOutputIndexUsed(outIdx, st) {
		outIdx++
	}
	st.StepOutputIndexes[stepIndex] = outIdx
	return outIdx
}

func flushPendingResponsesThoughtsBefore(stepIndex int, st *interactionsToResponsesStreamState) [][]byte {
	var pending []int
	for idx, isPending := range st.ReasoningStopPending {
		if isPending && !st.ReasoningStopped[idx] && idx < stepIndex {
			pending = append(pending, idx)
		}
	}
	if len(pending) == 0 {
		return nil
	}
	sort.Ints(pending)
	var events [][]byte
	for _, idx := range pending {
		events = append(events, finishResponsesThoughtStep(idx, st)...)
	}
	return events
}

func emitResponsesReasoningSummaryDelta(index int, text string, st *interactionsToResponsesStreamState) []byte {
	outIdx := responsesStepOutputIndex(index, st)
	payloadDoc := ojson.NewDocString(`{"type":"response.reasoning_summary_text.delta","item_id":"","output_index":0,"summary_index":0,"delta":""}`)
	_ = payloadDoc.Set("sequence_number", nextResponsesSeq(st))
	_ = payloadDoc.Set("item_id", st.ItemIDs[index])
	_ = payloadDoc.Set("output_index", outIdx)
	_ = payloadDoc.Set("delta", text)
	return emitResponsesEvent("response.reasoning_summary_text.delta", payloadDoc.Bytes())
}

func recordThoughtStepSnapshot(index int, step ojson.Result, st *interactionsToResponsesStreamState) (bool, string) {
	// Once output_item.done has been emitted for a thought step, keep it immutable
	// so the final response.completed output matches the streamed item verbatim.
	if st.ReasoningStopped[index] {
		return false, ""
	}
	sigAdded := false
	if sig := interactionsThoughtSignature(step); sig != "" && st.ReasoningEncrypted[index] != sig {
		st.ReasoningEncrypted[index] = strings.Clone(sig)
		sigAdded = true
	}
	snapshot := strings.Join(interactionsThoughtSummaryTexts(step), "")
	if snapshot == "" {
		return sigAdded, ""
	}
	existing := strings.Join(st.ReasoningSummaries[index], "")
	if existing == snapshot {
		return sigAdded, ""
	}
	if existing == "" {
		recordResponsesReasoningSummary(st, index, snapshot)
		return sigAdded, snapshot
	}
	if strings.HasPrefix(snapshot, existing) {
		tail := snapshot[len(existing):]
		recordResponsesReasoningSummary(st, index, tail)
		return sigAdded, tail
	}
	if strings.HasPrefix(existing, snapshot) {
		return sigAdded, ""
	}
	st.ReasoningSummaries[index] = []string{strings.Clone(snapshot)}
	return sigAdded, ""
}

func ensureResponsesThoughtStarted(index int, itemID string, st *interactionsToResponsesStreamState) [][]byte {
	if st.ItemTypes[index] == "" {
		st.ItemTypes[index] = "thought"
	}
	if st.ItemIDs[index] == "" {
		st.ItemIDs[index] = strings.Clone(firstNonEmpty(itemID, interactionsFallbackItemID(st, index)))
	}
	if st.ReasoningStarted[index] {
		return nil
	}
	st.ReasoningStarted[index] = true
	outIdx := responsesStepOutputIndex(index, st)
	resolvedID := st.ItemIDs[index]
	addedDoc := ojson.NewDocString(`{"type":"response.output_item.added","output_index":0,"item":{"id":"","type":"reasoning","status":"in_progress","encrypted_content":"","summary":[]}}`)
	_ = addedDoc.Set("sequence_number", nextResponsesSeq(st))
	_ = addedDoc.Set("output_index", outIdx)
	_ = addedDoc.Set("item.id", resolvedID)
	if sig := st.ReasoningEncrypted[index]; sig != "" {
		_ = addedDoc.Set("item.encrypted_content", sig)
	}
	partDoc := ojson.NewDocString(`{"type":"response.reasoning_summary_part.added","item_id":"","output_index":0,"summary_index":0,"part":{"type":"summary_text","text":""}}`)
	_ = partDoc.Set("sequence_number", nextResponsesSeq(st))
	_ = partDoc.Set("item_id", resolvedID)
	_ = partDoc.Set("output_index", outIdx)
	return [][]byte{
		emitResponsesEvent("response.output_item.added", addedDoc.Bytes()),
		emitResponsesEvent("response.reasoning_summary_part.added", partDoc.Bytes()),
	}
}

func finishResponsesThoughtStep(index int, st *interactionsToResponsesStreamState) [][]byte {
	if st.ReasoningStopped[index] {
		return nil
	}
	events := ensureResponsesThoughtStarted(index, st.ItemIDs[index], st)
	outIdx := responsesStepOutputIndex(index, st)
	itemID := st.ItemIDs[index]
	text := strings.Join(st.ReasoningSummaries[index], "")
	textDoneDoc := ojson.NewDocString(`{"type":"response.reasoning_summary_text.done","item_id":"","output_index":0,"summary_index":0,"text":""}`)
	_ = textDoneDoc.Set("sequence_number", nextResponsesSeq(st))
	_ = textDoneDoc.Set("item_id", itemID)
	_ = textDoneDoc.Set("output_index", outIdx)
	_ = textDoneDoc.Set("text", text)
	partDoneDoc := ojson.NewDocString(`{"type":"response.reasoning_summary_part.done","item_id":"","output_index":0,"summary_index":0,"part":{"type":"summary_text","text":""}}`)
	_ = partDoneDoc.Set("sequence_number", nextResponsesSeq(st))
	_ = partDoneDoc.Set("item_id", itemID)
	_ = partDoneDoc.Set("output_index", outIdx)
	_ = partDoneDoc.Set("part.text", text)
	doneDoc := ojson.NewDocString(`{"type":"response.output_item.done","output_index":0,"item":{}}`)
	_ = doneDoc.Set("sequence_number", nextResponsesSeq(st))
	_ = doneDoc.Set("output_index", outIdx)
	_ = doneDoc.SetRawBytes("item", responsesReasoningItem(index, st))
	st.ReasoningStopPending[index] = false
	st.ReasoningStopped[index] = true
	return append(events,
		emitResponsesEvent("response.reasoning_summary_text.done", textDoneDoc.Bytes()),
		emitResponsesEvent("response.reasoning_summary_part.done", partDoneDoc.Bytes()),
		emitResponsesEvent("response.output_item.done", doneDoc.Bytes()),
	)
}

func responsesSyntheticReasoningItem(itemID, sig, summary string) []byte {
	itemDoc := ojson.NewDocString(`{"id":"","type":"reasoning","status":"completed","encrypted_content":"","summary":[{"type":"summary_text","text":""}]}`)
	_ = itemDoc.Set("id", itemID)
	if sig != "" {
		_ = itemDoc.Set("encrypted_content", sig)
	}
	if summary != "" {
		_ = itemDoc.Set("summary.0.text", summary)
	}
	return itemDoc.Bytes()
}

func emitSyntheticResponsesThoughtStart(outputIndex int, itemID, sig string, st *interactionsToResponsesStreamState) [][]byte {
	addedDoc := ojson.NewDocString(`{"type":"response.output_item.added","output_index":0,"item":{"id":"","type":"reasoning","status":"in_progress","encrypted_content":"","summary":[]}}`)
	_ = addedDoc.Set("sequence_number", nextResponsesSeq(st))
	_ = addedDoc.Set("output_index", outputIndex)
	_ = addedDoc.Set("item.id", itemID)
	if sig != "" {
		_ = addedDoc.Set("item.encrypted_content", sig)
	}
	partAddedDoc := ojson.NewDocString(`{"type":"response.reasoning_summary_part.added","item_id":"","output_index":0,"summary_index":0,"part":{"type":"summary_text","text":""}}`)
	_ = partAddedDoc.Set("sequence_number", nextResponsesSeq(st))
	_ = partAddedDoc.Set("item_id", itemID)
	_ = partAddedDoc.Set("output_index", outputIndex)
	return [][]byte{
		emitResponsesEvent("response.output_item.added", addedDoc.Bytes()),
		emitResponsesEvent("response.reasoning_summary_part.added", partAddedDoc.Bytes()),
	}
}

func emitSyntheticResponsesThoughtDone(outputIndex int, itemID, sig, summary string, st *interactionsToResponsesStreamState) [][]byte {
	var events [][]byte
	if summary != "" {
		deltaDoc := ojson.NewDocString(`{"type":"response.reasoning_summary_text.delta","item_id":"","output_index":0,"summary_index":0,"delta":""}`)
		_ = deltaDoc.Set("sequence_number", nextResponsesSeq(st))
		_ = deltaDoc.Set("item_id", itemID)
		_ = deltaDoc.Set("output_index", outputIndex)
		_ = deltaDoc.Set("delta", summary)
		events = append(events, emitResponsesEvent("response.reasoning_summary_text.delta", deltaDoc.Bytes()))
	}
	textDoneDoc := ojson.NewDocString(`{"type":"response.reasoning_summary_text.done","item_id":"","output_index":0,"summary_index":0,"text":""}`)
	_ = textDoneDoc.Set("sequence_number", nextResponsesSeq(st))
	_ = textDoneDoc.Set("item_id", itemID)
	_ = textDoneDoc.Set("output_index", outputIndex)
	_ = textDoneDoc.Set("text", summary)
	partDoneDoc := ojson.NewDocString(`{"type":"response.reasoning_summary_part.done","item_id":"","output_index":0,"summary_index":0,"part":{"type":"summary_text","text":""}}`)
	_ = partDoneDoc.Set("sequence_number", nextResponsesSeq(st))
	_ = partDoneDoc.Set("item_id", itemID)
	_ = partDoneDoc.Set("output_index", outputIndex)
	_ = partDoneDoc.Set("part.text", summary)
	doneDoc := ojson.NewDocString(`{"type":"response.output_item.done","output_index":0,"item":{}}`)
	_ = doneDoc.Set("sequence_number", nextResponsesSeq(st))
	_ = doneDoc.Set("output_index", outputIndex)
	_ = doneDoc.SetRawBytes("item", responsesSyntheticReasoningItem(itemID, sig, summary))
	return append(events,
		emitResponsesEvent("response.reasoning_summary_text.done", textDoneDoc.Bytes()),
		emitResponsesEvent("response.reasoning_summary_part.done", partDoneDoc.Bytes()),
		emitResponsesEvent("response.output_item.done", doneDoc.Bytes()),
	)
}

func interactionsHasAdjacentReasoningSignature(callIndex int, sig string, st *interactionsToResponsesStreamState) bool {
	if sig == "" {
		return false
	}
	for _, synth := range st.PreStepReasoning[callIndex] {
		if synth != nil && synth.Signature == sig {
			return true
		}
	}
	for idx, existing := range st.ReasoningEncrypted {
		if existing == sig && st.ItemTypes[idx] == "thought" && idx < callIndex && !hasNonThoughtStepBetween(idx, callIndex, st) {
			return true
		}
	}
	return false
}

func interactionsSyntheticReasoningID(st *interactionsToResponsesStreamState, stepIndex, ordinal int) string {
	suffix := fmt.Sprintf("%d", stepIndex)
	if ordinal > 0 {
		suffix = fmt.Sprintf("%d_%d", stepIndex, ordinal)
	}
	if st != nil && st.ItemIDPrefix != "" {
		return fmt.Sprintf("item_%s_reasoning_%s", st.ItemIDPrefix, suffix)
	}
	return fmt.Sprintf("item_reasoning_%s", suffix)
}

func nextFreeResponsesStepIndex(preferred int, st *interactionsToResponsesStreamState) int {
	if preferred >= 0 && st.ItemTypes[preferred] == "" && st.FunctionCalls[preferred] == nil {
		return preferred
	}
	for slot := 0; ; slot++ {
		if st.ItemTypes[slot] == "" && st.FunctionCalls[slot] == nil {
			return slot
		}
	}
}

func hasNonThoughtStepBetween(startIdx, endIdx int, st *interactionsToResponsesStreamState) bool {
	for mid := startIdx + 1; mid < endIdx; mid++ {
		itemType := st.ItemTypes[mid]
		if itemType != "" && itemType != "thought" {
			return true
		}
		if st.FunctionCalls[mid] != nil {
			return true
		}
	}
	return false
}

func attachLateThoughtSignature(callIndex int, sig string, st *interactionsToResponsesStreamState) [][]byte {
	if sig == "" || interactionsHasAdjacentReasoningSignature(callIndex, sig, st) {
		return nil
	}
	targetIdx := -1
	for idx, itemType := range st.ItemTypes {
		if itemType != "thought" || st.ReasoningEncrypted[idx] != "" || st.ReasoningStopped[idx] {
			continue
		}
		if idx < callIndex && !hasNonThoughtStepBetween(idx, callIndex, st) && (targetIdx == -1 || idx > targetIdx) {
			targetIdx = idx
		}
	}
	if targetIdx != -1 {
		st.ReasoningEncrypted[targetIdx] = strings.Clone(sig)
		if st.ReasoningStopPending[targetIdx] {
			return finishResponsesThoughtStep(targetIdx, st)
		}
		return nil
	}
	ordinal := len(st.PreStepReasoning[callIndex])
	synth := &interactionsSyntheticReasoningState{
		ItemID:    interactionsSyntheticReasoningID(st, callIndex, ordinal),
		Signature: strings.Clone(sig),
	}
	st.PreStepReasoning[callIndex] = append(st.PreStepReasoning[callIndex], synth)
	// When the call itself has not been assigned an output_index yet, start the
	// synthetic reasoning immediately before the call so streamed output_index
	// values and response.completed.output share the exact same order, while
	// deferring output_item.done until interaction.completed so any summary from
	// the completed snapshot can still be attached before completion.
	if _, assigned := st.StepOutputIndexes[callIndex]; !assigned {
		outIdx := callIndex + st.OutputIndexOffset
		for responsesOutputIndexUsed(outIdx, st) {
			outIdx++
		}
		synth.OutputIndex = outIdx
		synth.Added = true
		st.OutputIndexOffset++
		return emitSyntheticResponsesThoughtStart(outIdx, synth.ItemID, synth.Signature, st)
	}
	return nil
}

func findStreamedStepIndexForCompletedStep(step ojson.Result, st *interactionsToResponsesStreamState) (int, bool) {
	stepType := step.Get("type").String()
	stepID := step.Get("id").String()
	callID := step.Get("call_id").String()
	switch stepType {
	case "function_call":
		if stepID != "" {
			for idx, call := range st.FunctionCalls {
				if call != nil && (call.ID == stepID || st.ItemIDs[idx] == stepID) {
					return idx, true
				}
			}
		}
		if callID != "" {
			for idx, call := range st.FunctionCalls {
				if call != nil && call.CallID == callID {
					return idx, true
				}
			}
		}
	case "model_output", "thought":
		if stepID != "" {
			for idx, id := range st.ItemIDs {
				if id == stepID && st.ItemTypes[idx] == stepType {
					return idx, true
				}
			}
		}
	}
	if idxNode := step.Get("index"); idxNode.Exists() {
		idx := int(idxNode.Int())
		if st.ItemTypes[idx] == stepType {
			return idx, true
		}
	}
	return -1, false
}

func interactionsReconcileCompletedThoughts(steps ojson.Result, st *interactionsToResponsesStreamState) [][]byte {
	var events [][]byte
	if steps.IsArray() {
		stepList := steps.Array()
		stepsHaveThoughtOrSig := false
		for _, candidate := range stepList {
			candType := candidate.Get("type").String()
			if candType == "thought" || (candType == "function_call" && interactionsThoughtSignature(candidate) != "") {
				stepsHaveThoughtOrSig = true
				break
			}
		}
		for pos, step := range stepList {
			idx := pos
			if step.Get("index").Exists() {
				idx = int(step.Get("index").Int())
			}
			switch step.Get("type").String() {
			case "thought":
				sig := interactionsThoughtSignature(step)
				summary := strings.Join(interactionsThoughtSummaryTexts(step), "")
				// First match an existing streamed thought step (by ID, index, or pending unsigned slot).
				matched := -1
				if stepID := step.Get("id").String(); stepID != "" {
					for existingIdx, id := range st.ItemIDs {
						if id == stepID && st.ItemTypes[existingIdx] == "thought" {
							matched = existingIdx
							break
						}
					}
				}
				if matched == -1 && st.ItemTypes[idx] == "thought" && (sig == "" || st.ReasoningEncrypted[idx] == "" || st.ReasoningEncrypted[idx] == sig) {
					matched = idx
				}
				if matched == -1 {
					for existingIdx, itemType := range st.ItemTypes {
						if itemType == "thought" && st.ReasoningEncrypted[existingIdx] == "" && !st.ReasoningStopped[existingIdx] {
							if matched == -1 || existingIdx < matched {
								matched = existingIdx
							}
						}
					}
				}
				if matched != -1 {
					if !st.ReasoningStopped[matched] {
						_, addedDelta := recordThoughtStepSnapshot(matched, step, st)
						if addedDelta != "" && st.ReasoningStarted[matched] {
							events = append(events, emitResponsesReasoningSummaryDelta(matched, addedDelta, st))
						}
					}
					continue
				}
				// Anchor before the immediately following non-thought step only when that
				// step already exists in stream state; if an unstreamed step comes next,
				// materialize both in sequence so the thought stays before the unstreamed step.
				anchorStepIdx := -1
				for nextPos := pos + 1; nextPos < len(stepList); nextPos++ {
					if stepList[nextPos].Get("type").String() == "thought" {
						continue
					}
					if existingIdx, ok := findStreamedStepIndexForCompletedStep(stepList[nextPos], st); ok {
						anchorStepIdx = existingIdx
					}
					break
				}
				if anchorStepIdx >= 0 {
					// If a pre-step synthetic reasoning item for anchorStepIdx already carries this
					// signature, reconcile its summary in place instead of duplicating it.
					if sig != "" {
						var matchedSynth *interactionsSyntheticReasoningState
						for _, synth := range st.PreStepReasoning[anchorStepIdx] {
							if synth != nil && synth.Signature == sig {
								matchedSynth = synth
								break
							}
						}
						if matchedSynth != nil {
							if !matchedSynth.Done {
								if summary != "" && matchedSynth.Summary == "" {
									matchedSynth.Summary = strings.Clone(summary)
								}
								if !matchedSynth.Added {
									if stepID := step.Get("id").String(); stepID != "" {
										matchedSynth.ItemID = strings.Clone(stepID)
									}
								}
							}
							continue
						}
					}
					ordinal := len(st.PreStepReasoning[anchorStepIdx])
					itemID := firstNonEmpty(step.Get("id").String(), interactionsSyntheticReasoningID(st, anchorStepIdx, ordinal))
					st.PreStepReasoning[anchorStepIdx] = append(st.PreStepReasoning[anchorStepIdx], &interactionsSyntheticReasoningState{
						ItemID:    strings.Clone(itemID),
						Signature: strings.Clone(sig),
						Summary:   strings.Clone(summary),
					})
					continue
				}
				freeIdx := nextFreeResponsesStepIndex(idx, st)
				// Avoid duplicating a thought with the same signature only when no
				// non-thought step separates the existing thought from freeIdx.
				if sig != "" {
					duplicate := false
					for existingIdx, existingSig := range st.ReasoningEncrypted {
						if existingSig != sig || st.ItemTypes[existingIdx] != "thought" {
							continue
						}
						lo, hi := existingIdx, freeIdx
						if lo > hi {
							lo, hi = hi, lo
						}
						if !hasNonThoughtStepBetween(lo, hi, st) {
							duplicate = true
							break
						}
					}
					if duplicate {
						continue
					}
				}
				st.ItemTypes[freeIdx] = "thought"
				st.ItemIDs[freeIdx] = strings.Clone(firstNonEmpty(step.Get("id").String(), interactionsFallbackItemID(st, freeIdx)))
				_, addedDelta := recordThoughtStepSnapshot(freeIdx, step, st)
				if addedDelta != "" && st.ReasoningStarted[freeIdx] && !st.ReasoningStopped[freeIdx] {
					events = append(events, emitResponsesReasoningSummaryDelta(freeIdx, addedDelta, st))
				}
			case "function_call":
				existingIdx, found := findStreamedStepIndexForCompletedStep(step, st)
				if !found && st.ItemTypes[idx] == "function_call" && st.FunctionCalls[idx] != nil {
					stepID := step.Get("id").String()
					callID := step.Get("call_id").String()
					call := st.FunctionCalls[idx]
					if (stepID == "" || call.ID == stepID) && (callID == "" || call.CallID == callID) {
						existingIdx, found = idx, true
					}
				}
				if found {
					call := st.FunctionCalls[existingIdx]
					if call != nil && !call.ItemDoneEmitted && (call.Added || stepsHaveThoughtOrSig) && !st.ToolIdentityMap[call.RawName].ApplyPatch && !st.ToolIdentityMap[step.Get("name").String()].ApplyPatch {
						wasAdded := call.Added
						events = append(events, interactionsUpdateFunctionCall(existingIdx, step, st, false)...)
						if st.Terminal {
							return events
						}
						// If the call was already announced earlier with missing or partial
						// streamed arguments, reconcile the completed snapshot suffix before finalizing.
						if wasAdded && step.Get("arguments").Exists() {
							snapshotArgs := strings.TrimSpace(jsonStringValue(step.Get("arguments"), ""))
							if snapshotArgs != "" && snapshotArgs != "{}" {
								existingArgs := call.Arguments.String()
								if existingArgs == "" {
									call.Arguments.WriteString(snapshotArgs)
									if !call.IsCustom {
										events = append(events, responsesFunctionCallArgumentsDeltaToResponses(existingIdx, call.ID, snapshotArgs, st))
									}
								} else if strings.HasPrefix(snapshotArgs, existingArgs) && len(snapshotArgs) > len(existingArgs) {
									tail := snapshotArgs[len(existingArgs):]
									call.Arguments.WriteString(tail)
									if !call.IsCustom {
										events = append(events, responsesFunctionCallArgumentsDeltaToResponses(existingIdx, call.ID, tail, st))
									}
								}
							}
						}
						if !call.ItemDoneEmitted && call.RawName != "" {
							events = append(events, interactionsStepStopToResponses(ojson.Parse(fmt.Sprintf(`{"index":%d}`, existingIdx)), st)...)
							if st.Terminal {
								return events
							}
						}
					} else if sig := interactionsThoughtSignature(step); sig != "" {
						events = append(events, attachLateThoughtSignature(existingIdx, sig, st)...)
					}
					continue
				}
				// Materialize unstreamed ordinary function_call steps from interaction.completed.steps
				// only when the terminal snapshot carries thought steps or thought signatures, preserving
				// legacy final-only filtering for non-patch tools in plain streams.
				if !stepsHaveThoughtOrSig || st.ToolIdentityMap[step.Get("name").String()].ApplyPatch {
					continue
				}
				callIdx := nextFreeResponsesStepIndex(idx, st)
				// Finish any preceding already-signed thoughts before announcing this call
				// so output_index ordering matches response.completed.output.
				var readyThoughts []int
				for tIdx, itemType := range st.ItemTypes {
					if itemType == "thought" && !st.ReasoningStopped[tIdx] && tIdx < callIdx && st.ReasoningEncrypted[tIdx] != "" {
						readyThoughts = append(readyThoughts, tIdx)
					}
				}
				sort.Ints(readyThoughts)
				for _, tIdx := range readyThoughts {
					events = append(events, finishResponsesThoughtStep(tIdx, st)...)
				}
				events = append(events, interactionsUpdateFunctionCall(callIdx, step, st, true)...)
				if st.Terminal {
					return events
				}
				events = append(events, interactionsStepStopToResponses(ojson.Parse(fmt.Sprintf(`{"index":%d}`, callIdx)), st)...)
				if st.Terminal {
					return events
				}
			}
		}
	}
	var unstopped []int
	for idx, itemType := range st.ItemTypes {
		if itemType == "thought" && !st.ReasoningStopped[idx] {
			unstopped = append(unstopped, idx)
		}
	}
	sort.Ints(unstopped)
	for _, idx := range unstopped {
		events = append(events, finishResponsesThoughtStep(idx, st)...)
	}
	if len(st.PreStepReasoning) > 0 {
		var anchorIndexes []int
		for anchorIdx := range st.PreStepReasoning {
			anchorIndexes = append(anchorIndexes, anchorIdx)
		}
		sort.Ints(anchorIndexes)
		for _, anchorIdx := range anchorIndexes {
			for _, synth := range st.PreStepReasoning[anchorIdx] {
				if synth == nil || synth.Done || (synth.Signature == "" && synth.Summary == "") {
					continue
				}
				if !synth.Added {
					outIdx := 0
					for responsesOutputIndexUsed(outIdx, st) {
						outIdx++
					}
					synth.OutputIndex = outIdx
					synth.Added = true
					events = append(events, emitSyntheticResponsesThoughtStart(outIdx, synth.ItemID, synth.Signature, st)...)
				}
				synth.Done = true
				events = append(events, emitSyntheticResponsesThoughtDone(synth.OutputIndex, synth.ItemID, synth.Signature, synth.Summary, st)...)
			}
		}
	}
	return events
}

func interactionsThoughtSignature(step ojson.Result) string {
	if sig := interactionsReasoningEncryptedContent(step.Get("encrypted_content").String()); sig != "" {
		return sig
	}
	if sig := interactionsTypedThoughtSignature(step); sig != "" {
		return sig
	}
	for _, path := range []string{
		"thought_signature",
		"thoughtSignature",
		"extra_content.google.thought_signature",
	} {
		if signature := interactionsReasoningEncryptedContent(step.Get(path).String()); signature != "" {
			return signature
		}
	}
	content := step.Get("content")
	if content.IsArray() {
		var signature string
		content.ForEach(func(_, part ojson.Result) bool {
			candidate := firstNonEmpty(
				part.Get("signature").String(),
				part.Get("thought_signature").String(),
				part.Get("thoughtSignature").String(),
				part.Get("extra_content.google.thought_signature").String(),
			)
			if valid := interactionsReasoningEncryptedContent(candidate); valid != "" {
				signature = valid
				return false
			}
			return true
		})
		return signature
	}
	return ""
}

func interactionsReasoningEncryptedContent(rawSignature string) string {
	candidate := strings.TrimSpace(rawSignature)
	if candidate == "" {
		return ""
	}
	if signature.IsRecognizedReasoningSignature(candidate) {
		return candidate
	}
	return ""
}

func recordResponsesReasoningSummary(st *interactionsToResponsesStreamState, index int, text string) {
	if text == "" {
		return
	}
	st.ReasoningSummaries[index] = append(st.ReasoningSummaries[index], strings.Clone(text))
}

func recordResponsesTextOutput(st *interactionsToResponsesStreamState, index int, text string) {
	if text == "" {
		return
	}
	if st.TextOutputs[index] == nil {
		st.TextOutputs[index] = &strings.Builder{}
	}
	st.TextOutputs[index].WriteString(text)
}

func setResponsesCompletedOutputDoc(payloadDoc *ojson.Doc, st *interactionsToResponsesStreamState) {
	maxIndex := -1
	for index := range st.ItemTypes {
		if index > maxIndex {
			maxIndex = index
		}
	}
	for index := range st.PreStepReasoning {
		if index > maxIndex {
			maxIndex = index
		}
	}
	var outputItems [][]byte
	for index := 0; index <= maxIndex; index++ {
		for _, synth := range st.PreStepReasoning[index] {
			if synth == nil || (synth.Signature == "" && synth.Summary == "") {
				continue
			}
			outputItems = append(outputItems, responsesSyntheticReasoningItem(synth.ItemID, synth.Signature, synth.Summary))
		}
		itemType, ok := st.ItemTypes[index]
		if !ok {
			continue
		}
		item, ok := responsesCompletedOutputItem(index, itemType, st)
		if ok {
			outputItems = append(outputItems, item)
		}
	}
	if len(outputItems) > 0 {
		translatorcommon.SetRawArrayItemsDoc(payloadDoc, "response.output", outputItems)
	}
}

func responsesFunctionCallArguments(call *interactionsFunctionCallState) string {
	if call == nil || call.Arguments.Len() == 0 {
		return "{}"
	}
	return call.Arguments.String()
}

func responsesCompletedOutputItem(index int, itemType string, st *interactionsToResponsesStreamState) ([]byte, bool) {
	switch itemType {
	case "model_output":
		itemDoc := ojson.NewDocString(`{"id":"","type":"message","status":"completed","role":"assistant","content":[]}`)
		_ = itemDoc.Set("id", st.ItemIDs[index])
		if builder := st.TextOutputs[index]; builder != nil && builder.String() != "" {
			part := []byte(`{"type":"output_text","text":""}`)
			part, _ = ojson.SetBytes(part, "text", builder.String())
			translatorcommon.SetRawArrayItemsDoc(itemDoc, "content", [][]byte{part})
		}
		return itemDoc.Bytes(), true
	case "thought":
		return responsesReasoningItem(index, st), true
	case "function_call":
		if call := st.FunctionCalls[index]; call != nil && call.IsCustom {
			itemDoc := ojson.NewDocString(`{"id":"","type":"custom_tool_call","call_id":"","name":"","input":"","status":"completed"}`)
			itemID := st.ItemIDs[index]
			_ = itemDoc.Set("id", itemID)
			_ = itemDoc.Set("call_id", call.CallID)
			if call.Namespace != "" {
				_ = itemDoc.Set("namespace", call.Namespace)
			}
			_ = itemDoc.Set("name", call.Name)
			input := util.UnwrapResponsesCustomToolInput(responsesFunctionCallArguments(call))
			if call.PatchCall != nil {
				input = call.PatchCall.Decoder.Input()
			}
			_ = itemDoc.Set("input", input)
			return itemDoc.Bytes(), true
		}
		itemDoc := ojson.NewDocString(`{"id":"","type":"function_call","call_id":"","name":"","arguments":"{}","status":"completed"}`)
		itemID := st.ItemIDs[index]
		_ = itemDoc.Set("id", itemID)
		_ = itemDoc.Set("call_id", itemID)
		if call := st.FunctionCalls[index]; call != nil {
			_ = itemDoc.Set("call_id", call.CallID)
			if call.Namespace != "" {
				_ = itemDoc.Set("namespace", call.Namespace)
			}
			_ = itemDoc.Set("name", call.Name)
			_ = translatorcommon.SetStringWithoutHTMLEscapeDoc(itemDoc, "arguments", responsesFunctionCallArguments(call))
		}
		return itemDoc.Bytes(), true
	}
	return nil, false
}

func responsesReasoningItem(index int, st *interactionsToResponsesStreamState) []byte {
	itemDoc := ojson.NewDocString(`{"id":"","type":"reasoning","status":"completed","encrypted_content":"","summary":[]}`)
	_ = itemDoc.Set("id", st.ItemIDs[index])
	if signature := st.ReasoningEncrypted[index]; signature != "" {
		_ = itemDoc.Set("encrypted_content", signature)
	}
	part := []byte(`{"type":"summary_text","text":""}`)
	part, _ = ojson.SetBytes(part, "text", strings.Join(st.ReasoningSummaries[index], ""))
	translatorcommon.SetRawArrayItemsDoc(itemDoc, "summary", [][]byte{part})
	return itemDoc.Bytes()
}

func setResponsesUsageFromInteractionsDoc(outDoc *ojson.Doc, path string, usage ojson.Result) {
	var inputTokens int64
	var outputTokens int64
	var totalTokens int64
	if usage.Exists() {
		if v, ok := firstUsageInt(usage, "input_tokens", "total_input_tokens"); ok {
			inputTokens = v
		}
		if v, ok := firstUsageInt(usage, "output_tokens", "total_output_tokens"); ok {
			outputTokens = v
		}
		if v, ok := firstUsageInt(usage, "total_tokens"); ok {
			totalTokens = v
		} else {
			totalTokens = inputTokens + outputTokens
		}
	}
	_ = outDoc.Set(path+".input_tokens", inputTokens)
	_ = outDoc.Set(path+".output_tokens", outputTokens)
	_ = outDoc.Set(path+".total_tokens", totalTokens)
	if usage.Exists() {
		if v, ok := firstUsageInt(usage, "cached_tokens", "total_cached_tokens"); ok {
			_ = outDoc.Set(path+".input_tokens_details.cached_tokens", v)
		}
		if v, ok := firstUsageInt(usage, "reasoning_tokens", "total_thought_tokens"); ok {
			_ = outDoc.Set(path+".output_tokens_details.reasoning_tokens", v)
		}
	}
}

func ConvertOpenAIResponsesResponseToInteractions(ctx context.Context, modelName string, originalRequestRawJSON, requestRawJSON, rawJSON []byte, param *any) [][]byte {
	_ = ctx
	_ = originalRequestRawJSON
	_ = requestRawJSON
	if param == nil {
		var local any
		param = &local
	}
	if *param == nil {
		*param = &responsesToInteractionsStreamState{}
	}
	st := (*param).(*responsesToInteractionsStreamState)
	if st.FunctionCallIndexes == nil {
		st.FunctionCallIndexes = make(map[string]int)
	}
	if st.FunctionArgsSent == nil {
		st.FunctionArgsSent = make(map[string]bool)
	}
	return convertOpenAIResponsesEventToInteractions(modelName, rawJSON, st)
}

func ConvertOpenAIResponsesResponseToInteractionsNonStream(ctx context.Context, modelName string, originalRequestRawJSON, requestRawJSON, rawJSON []byte, _ *any) []byte {
	_ = ctx
	_ = originalRequestRawJSON
	_ = requestRawJSON
	root := util.ParseGJSONBytesNoCopy(rawJSON)
	outDoc := ojson.NewDocString(`{"id":"","object":"interaction","status":"completed","model":"","steps":[]}`)
	if status := root.Get("status").String(); status != "" {
		_ = outDoc.Set("status", status)
	}
	_ = outDoc.Set("id", root.Get("id").String())
	_ = outDoc.Set("model", responseModel(modelName, root))
	forAntigravity := isAntigravityModel(modelName)
	var stepItems [][]byte
	root.Get("output").ForEach(func(_, item ojson.Result) bool {
		if step, ok := openAIResponsesOutputItemToInteractionsStep(item, forAntigravity); ok {
			stepItems = append(stepItems, step)
		}
		return true
	})
	if len(stepItems) > 0 {
		_ = outDoc.SetRawBytes("steps", translatorcommon.JoinRawArray(stepItems))
	}
	setInteractionsUsageFromResponsesDoc(outDoc, "usage", root.Get("usage"))
	return outDoc.Bytes()
}

func convertOpenAIResponsesEventToInteractions(modelName string, rawJSON []byte, st *responsesToInteractionsStreamState) [][]byte {
	payload := interactionsSSEPayload(rawJSON)
	if len(payload) == 0 {
		return nil
	}
	if bytes.Equal(bytes.TrimSpace(payload), []byte("[DONE]")) {
		return appendInteractionsDoneDirect(nil, st)
	}
	root := util.ParseGJSONBytesNoCopy(payload)
	if !root.Exists() {
		return nil
	}
	switch root.Get("type").String() {
	case "response.created":
		return appendInteractionsCreatedDirect(nil, st, modelName, root.Get("response"))
	case "response.output_text.delta":
		out := ensureInteractionsStepDirect(nil, st, modelName, "model_output", ojson.Result{})
		out = appendInteractionsTextDeltaDirect(out, st, root.Get("delta").String(), false)
		st.markTextSent(textKeysFromResponsesEvent(root))
		return out
	case "response.reasoning_summary_text.delta":
		out := ensureInteractionsStepDirect(nil, st, modelName, "thought", ojson.Result{})
		return appendInteractionsTextDeltaDirect(out, st, root.Get("delta").String(), true)
	case "response.output_item.added":
		return openAIResponsesOutputItemAddedToInteractions(modelName, root, st)
	case "response.function_call_arguments.delta":
		out := ensureInteractionsFunctionCallStep(nil, st, modelName, root)
		out = appendInteractionsArgumentsDeltaDirect(out, st, root.Get("delta").String())
		st.markFunctionArgsSent(functionArgsKeysFromResponsesEvent(root))
		return out
	case "response.output_item.done":
		return openAIResponsesOutputItemDoneToInteractions(modelName, root, st)
	case "response.completed", "response.incomplete":
		return openAIResponsesCompletedToInteractions(modelName, root.Get("response"), st)
	}
	return nil
}

func openAIResponsesOutputItemToInteractionsStep(item ojson.Result, forAntigravity bool) ([]byte, bool) {
	switch item.Get("type").String() {
	case "message":
		var parts [][]byte
		item.Get("content").ForEach(func(_, part ojson.Result) bool {
			if converted, ok := responsesContentPartToInteractions(part); ok {
				parts = append(parts, converted)
			}
			return true
		})
		step := []byte(`{"type":"model_output","content":[]}`)
		if len(parts) > 0 {
			step = translatorcommon.SetRawArrayItems(step, "content", parts)
		}
		return step, true
	case "function_call":
		return responsesFunctionCallToInteractions(item, forAntigravity), true
	case "reasoning":
		var parts [][]byte
		item.Get("summary").ForEach(func(_, summary ojson.Result) bool {
			if text := summary.Get("text").String(); text != "" {
				part := []byte(`{"type":"text","text":""}`)
				part, _ = ojson.SetBytes(part, "text", text)
				parts = append(parts, part)
			}
			return true
		})
		step := []byte(`{"type":"thought","content":[]}`)
		if len(parts) > 0 {
			step = translatorcommon.SetRawArrayItems(step, "content", parts)
		}
		return step, true
	}
	return nil, false
}

func openAIResponsesOutputItemAddedToInteractions(modelName string, root ojson.Result, st *responsesToInteractionsStreamState) [][]byte {
	item := root.Get("item")
	switch item.Get("type").String() {
	case "function_call":
		out := ensureInteractionsCreatedDirect(nil, st, modelName)
		out = appendInteractionsStepStopDirect(out, st)
		stepDoc := ojson.NewDocString(`{"type":"function_call","name":"","arguments":{}}`)
		name := item.Get("name").String()
		if isAntigravityModel(modelName) {
			name = translatorcommon.AntigravityToolNameToUpstream(name)
		}
		_ = stepDoc.Set("name", name)
		if callID := firstNonEmpty(item.Get("call_id").String(), item.Get("id").String()); callID != "" {
			_ = stepDoc.Set("id", callID)
			_ = stepDoc.Set("call_id", callID)
			st.FunctionCallIndexes[strings.Clone(callID)] = st.StepIndex
		}
		out = appendInteractionsStepStartDirect(out, st, "function_call", util.ParseGJSONBytesNoCopy(stepDoc.Bytes()))
		return out
	case "message":
		return ensureInteractionsStepDirect(nil, st, modelName, "model_output", ojson.Result{})
	case "reasoning":
		return ensureInteractionsStepDirect(nil, st, modelName, "thought", ojson.Result{})
	}
	return nil
}

func openAIResponsesOutputItemDoneToInteractions(modelName string, root ojson.Result, st *responsesToInteractionsStreamState) [][]byte {
	item := root.Get("item")
	switch item.Get("type").String() {
	case "function_call":
		out := ensureInteractionsFunctionCallStep(nil, st, modelName, root)
		if args := item.Get("arguments"); args.Exists() && args.String() != "" && !st.hasSentFunctionArgs(functionArgsKeysFromResponsesEvent(root)) {
			out = appendInteractionsArgumentsDeltaDirect(out, st, jsonStringValue(args, "{}"))
		}
		return appendInteractionsStepStopDirect(out, st)
	case "reasoning":
		out := ensureInteractionsStepDirect(nil, st, modelName, "thought", ojson.Result{})
		item.Get("summary").ForEach(func(_, summary ojson.Result) bool {
			if text := summary.Get("text").String(); text != "" {
				out = appendInteractionsTextDeltaDirect(out, st, text, true)
			}
			return true
		})
		return appendInteractionsStepStopDirect(out, st)
	case "message":
		return appendResponsesMessageFallbackToInteractions(nil, modelName, item, root, st, true)
	}
	return nil
}

func openAIResponsesCompletedToInteractions(modelName string, response ojson.Result, st *responsesToInteractionsStreamState) [][]byte {
	var out [][]byte
	response.Get("output").ForEach(func(outputIndex, item ojson.Result) bool {
		if item.Get("type").String() == "message" {
			out = appendResponsesMessageFallbackToInteractions(out, modelName, item, responseOutputIndexRoot(item, outputIndex), st, false)
		}
		return true
	})
	out = appendInteractionsStepStopDirect(out, st)
	out = appendInteractionsCompletedDirect(out, st, modelName, response)
	return appendInteractionsDoneDirect(out, st)
}

func appendResponsesMessageFallbackToInteractions(out [][]byte, modelName string, item, root ojson.Result, st *responsesToInteractionsStreamState, stop bool) [][]byte {
	itemID := item.Get("id").String()
	outputIndex := int(root.Get("output_index").Int())
	hasOutputIndex := root.Get("output_index").Exists()
	item.Get("content").ForEach(func(contentIndex, part ojson.Result) bool {
		if part.Get("type").String() != "output_text" && part.Get("type").String() != "text" {
			return true
		}
		hasContentIndex := contentIndex.Exists()
		keys := openAIResponsesTextKeys(itemID, outputIndex, hasOutputIndex, int(contentIndex.Int()), hasContentIndex)
		unkeyedKeys := openAIResponsesUnkeyedTextKeys(itemID, outputIndex, hasOutputIndex)
		if st.hasSentText(keys, hasContentIndex) || st.hasSentUnkeyedText(unkeyedKeys) {
			return true
		}
		text := part.Get("text").String()
		if text == "" {
			return true
		}
		out = ensureInteractionsStepDirect(out, st, modelName, "model_output", ojson.Result{})
		out = appendInteractionsTextDeltaDirect(out, st, text, false)
		st.markTextSent(keys)
		return true
	})
	if stop {
		return appendInteractionsStepStopDirect(out, st)
	}
	return out
}

func responseOutputIndexRoot(item, outputIndex ojson.Result) ojson.Result {
	rawDoc := ojson.NewDocString(`{"output_index":0}`)
	_ = rawDoc.Set("output_index", outputIndex.Int())
	if id := item.Get("id").String(); id != "" {
		_ = rawDoc.Set("item_id", id)
	}
	return util.ParseGJSONBytesNoCopy(rawDoc.Bytes())
}

func appendInteractionsCreatedDirect(out [][]byte, st *responsesToInteractionsStreamState, modelName string, response ojson.Result, markStatus ...bool) [][]byte {
	if st.Created {
		return out
	}
	st.ID = strings.Clone(firstNonEmpty(response.Get("id").String(), st.ID, fmt.Sprintf("interaction_%d", time.Now().UnixNano())))
	createdDoc := ojson.NewDocString(`{"interaction":{"id":"","status":"in_progress","object":"interaction","model":""},"event_type":"interaction.created"}`)
	_ = createdDoc.Set("interaction.id", st.ID)
	_ = createdDoc.Set("interaction.model", responseModel(modelName, response))
	out = append(out, emitInteractionsEvent("interaction.created", createdDoc.Bytes()))
	st.Created = true
	if len(markStatus) == 0 || markStatus[0] {
		out = appendInteractionsStatusUpdateDirect(out, st)
	}
	return out
}

func appendInteractionsStatusUpdateDirect(out [][]byte, st *responsesToInteractionsStreamState) [][]byte {
	if st.StatusUpdated {
		return out
	}
	statusUpdate := []byte(`{"interaction_id":"","status":"in_progress","event_type":"interaction.status_update"}`)
	statusUpdate, _ = ojson.SetBytes(statusUpdate, "interaction_id", st.ID)
	out = append(out, emitInteractionsEvent("interaction.status_update", statusUpdate))
	st.StatusUpdated = true
	return out
}

func ensureInteractionsStepDirect(out [][]byte, st *responsesToInteractionsStreamState, modelName, stepType string, step ojson.Result) [][]byte {
	out = ensureInteractionsCreatedDirect(out, st, modelName)
	if st.ActiveStepOpen && st.ActiveStepType == stepType {
		return out
	}
	out = appendInteractionsStepStopDirect(out, st)
	return appendInteractionsStepStartDirect(out, st, stepType, step)
}

func ensureInteractionsCreatedDirect(out [][]byte, st *responsesToInteractionsStreamState, modelName string) [][]byte {
	return appendInteractionsCreatedDirect(out, st, modelName, ojson.Result{})
}

func appendInteractionsStepStartDirect(out [][]byte, st *responsesToInteractionsStreamState, stepType string, step ojson.Result) [][]byte {
	index := st.StepIndex
	st.StepIndex++
	st.ActiveStepIndex = index
	st.ActiveStepType = strings.Clone(stepType)
	st.ActiveStepOpen = true
	payloadDoc := ojson.NewDocString(`{"index":0,"step":{"type":""},"event_type":"step.start"}`)
	_ = payloadDoc.Set("index", index)
	_ = payloadDoc.Set("step.type", stepType)
	if stepType == "function_call" {
		if id := firstNonEmpty(step.Get("call_id").String(), step.Get("id").String()); id != "" {
			_ = payloadDoc.Set("step.id", id)
			_ = payloadDoc.Set("step.call_id", id)
		}
		_ = payloadDoc.Set("step.name", step.Get("name").String())
		_ = payloadDoc.SetRaw("step.arguments", `{}`)
	}
	return append(out, emitInteractionsEvent("step.start", payloadDoc.Bytes()))
}

func appendInteractionsTextDeltaDirect(out [][]byte, st *responsesToInteractionsStreamState, text string, thought bool) [][]byte {
	if thought {
		payloadDoc := ojson.NewDocString(`{"index":0,"delta":{"content":{"text":"","type":"text"},"type":"thought_summary"},"event_type":"step.delta"}`)
		_ = payloadDoc.Set("index", st.ActiveStepIndex)
		_ = payloadDoc.Set("delta.content.text", text)
		return append(out, emitInteractionsEvent("step.delta", payloadDoc.Bytes()))
	}
	payloadDoc := ojson.NewDocString(`{"index":0,"delta":{"text":"","type":"text"},"event_type":"step.delta"}`)
	_ = payloadDoc.Set("index", st.ActiveStepIndex)
	_ = payloadDoc.Set("delta.text", text)
	return append(out, emitInteractionsEvent("step.delta", payloadDoc.Bytes()))
}

func appendInteractionsArgumentsDeltaDirect(out [][]byte, st *responsesToInteractionsStreamState, arguments string) [][]byte {
	payloadDoc := ojson.NewDocString(`{"index":0,"delta":{"arguments":"","type":"arguments_delta"},"event_type":"step.delta"}`)
	_ = payloadDoc.Set("index", st.ActiveStepIndex)
	_ = translatorcommon.SetStringWithoutHTMLEscapeDoc(payloadDoc, "delta.arguments", arguments)
	return append(out, emitInteractionsEvent("step.delta", payloadDoc.Bytes()))
}

func appendInteractionsStepStopDirect(out [][]byte, st *responsesToInteractionsStreamState) [][]byte {
	if !st.ActiveStepOpen {
		return out
	}
	payload := []byte(`{"index":0,"event_type":"step.stop"}`)
	payload, _ = ojson.SetBytes(payload, "index", st.ActiveStepIndex)
	out = append(out, emitInteractionsEvent("step.stop", payload))
	st.ActiveStepOpen = false
	st.ActiveStepType = ""
	return out
}

func appendInteractionsCompletedDirect(out [][]byte, st *responsesToInteractionsStreamState, modelName string, response ojson.Result) [][]byte {
	if st.Completed {
		return out
	}
	now := time.Now().UTC().Format(time.RFC3339)
	payloadDoc := ojson.NewDocString(`{"interaction":{"id":"","status":"completed","usage":{},"created":"","updated":"","service_tier":"standard","object":"interaction","model":""},"event_type":"interaction.completed"}`)
	_ = payloadDoc.Set("interaction.id", st.ID)
	_ = payloadDoc.Set("interaction.created", now)
	_ = payloadDoc.Set("interaction.updated", now)
	_ = payloadDoc.Set("interaction.model", responseModel(modelName, response))
	if status := response.Get("status").String(); status != "" {
		_ = payloadDoc.Set("interaction.status", status)
	}
	setInteractionsUsageFromResponsesDoc(payloadDoc, "interaction.usage", response.Get("usage"))
	out = append(out, emitInteractionsEvent("interaction.completed", payloadDoc.Bytes()))
	st.Completed = true
	return out
}

func appendInteractionsDoneDirect(out [][]byte, st *responsesToInteractionsStreamState) [][]byte {
	if st.Done {
		return out
	}
	out = append(out, emitInteractionsEvent("done", []byte("[DONE]")))
	st.Done = true
	return out
}

func ensureInteractionsFunctionCallStep(out [][]byte, st *responsesToInteractionsStreamState, modelName string, root ojson.Result) [][]byte {
	if st.ActiveStepOpen && st.ActiveStepType == "function_call" {
		return out
	}
	item := root.Get("item")
	if !item.Exists() {
		item = root
	}
	stepDoc := ojson.NewDocString(`{"type":"function_call","name":"","arguments":{}}`)
	name := item.Get("name").String()
	if isAntigravityModel(modelName) {
		name = translatorcommon.AntigravityToolNameToUpstream(name)
	}
	_ = stepDoc.Set("name", name)
	if callID := firstNonEmpty(item.Get("call_id").String(), item.Get("id").String(), root.Get("call_id").String(), root.Get("item_id").String()); callID != "" {
		_ = stepDoc.Set("id", callID)
		_ = stepDoc.Set("call_id", callID)
	}
	out = ensureInteractionsCreatedDirect(out, st, modelName)
	out = appendInteractionsStepStopDirect(out, st)
	return appendInteractionsStepStartDirect(out, st, "function_call", util.ParseGJSONBytesNoCopy(stepDoc.Bytes()))
}

func setInteractionsUsageFromResponsesDoc(outDoc *ojson.Doc, path string, usage ojson.Result) {
	if !usage.Exists() {
		return
	}
	if v := usage.Get("input_tokens"); v.Exists() {
		_ = outDoc.Set(path+".input_tokens", v.Int())
		_ = outDoc.Set(path+".total_input_tokens", v.Int())
	}
	if v := usage.Get("output_tokens"); v.Exists() {
		_ = outDoc.Set(path+".output_tokens", v.Int())
		_ = outDoc.Set(path+".total_output_tokens", v.Int())
	}
	if v := usage.Get("total_tokens"); v.Exists() {
		_ = outDoc.Set(path+".total_tokens", v.Int())
	}
	if v := usage.Get("input_tokens_details.cached_tokens"); v.Exists() {
		_ = outDoc.Set(path+".cached_tokens", v.Int())
		_ = outDoc.Set(path+".total_cached_tokens", v.Int())
	}
	if v := usage.Get("output_tokens_details.reasoning_tokens"); v.Exists() {
		_ = outDoc.Set(path+".reasoning_tokens", v.Int())
		_ = outDoc.Set(path+".total_thought_tokens", v.Int())
	}
}

func interactionsSSEPayload(rawJSON []byte) []byte {
	trimmed := bytes.TrimSpace(rawJSON)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("[DONE]")) {
		return trimmed
	}
	if bytes.HasPrefix(trimmed, []byte("data:")) {
		return bytes.TrimSpace(trimmed[len("data:"):])
	}
	var dataLines [][]byte
	for _, line := range bytes.Split(trimmed, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if bytes.HasPrefix(line, []byte("data:")) {
			dataLines = append(dataLines, bytes.TrimSpace(line[len("data:"):]))
		}
	}
	if len(dataLines) > 0 {
		return bytes.Join(dataLines, []byte("\n"))
	}
	return trimmed
}

func responseModel(modelName string, root ojson.Result) string {
	return firstNonEmpty(modelName, root.Get("model").String(), root.Get("response.model").String(), root.Get("interaction.model").String())
}

func firstUsageInt(root ojson.Result, paths ...string) (int64, bool) {
	for _, path := range paths {
		if v := root.Get(path); v.Exists() {
			return v.Int(), true
		}
	}
	return 0, false
}

func interactionsFallbackItemID(st *interactionsToResponsesStreamState, index int) string {
	if st != nil && st.ItemIDPrefix != "" {
		return fmt.Sprintf("item_%s_%d", st.ItemIDPrefix, index)
	}
	return fmt.Sprintf("item_%d", index)
}

func nextResponsesSeq(st *interactionsToResponsesStreamState) int {
	st.Seq++
	return st.Seq
}

func emitResponsesEvent(event string, payload []byte) []byte {
	return translatorcommon.SSEEventData(event, payload)
}

func emitInteractionsEvent(event string, payload []byte) []byte {
	return translatorcommon.SSEEventData(event, payload)
}

func textKeysFromResponsesEvent(root ojson.Result) []string {
	itemID := root.Get("item_id").String()
	outputIndex := int(root.Get("output_index").Int())
	hasOutputIndex := root.Get("output_index").Exists()
	contentIndex := int(root.Get("content_index").Int())
	hasContentIndex := root.Get("content_index").Exists()
	if !hasContentIndex {
		return openAIResponsesUnkeyedTextKeys(itemID, outputIndex, hasOutputIndex)
	}
	return openAIResponsesTextKeys(itemID, outputIndex, hasOutputIndex, contentIndex, hasContentIndex)
}

func functionArgsKeysFromResponsesEvent(root ojson.Result) []string {
	item := root.Get("item")
	outputIndex := int(root.Get("output_index").Int())
	hasOutputIndex := root.Get("output_index").Exists()
	keys := make([]string, 0, 5)
	for _, id := range []string{
		root.Get("item_id").String(),
		root.Get("call_id").String(),
		item.Get("call_id").String(),
		item.Get("id").String(),
	} {
		if id == "" {
			continue
		}
		key := fmt.Sprintf("item:%s", id)
		if !stringSliceContains(keys, key) {
			keys = append(keys, key)
		}
	}
	if hasOutputIndex {
		keys = append(keys, fmt.Sprintf("output:%d", outputIndex))
	}
	return keys
}

func stringSliceContains(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func openAIResponsesTextKeys(itemID string, outputIndex int, hasOutputIndex bool, contentIndex int, hasContentIndex bool) []string {
	if !hasContentIndex {
		return nil
	}
	keys := make([]string, 0, 3)
	if itemID != "" {
		keys = append(keys, fmt.Sprintf("item:%s:content:%d", itemID, contentIndex))
	}
	if hasOutputIndex {
		keys = append(keys, fmt.Sprintf("output:%d:content:%d", outputIndex, contentIndex))
	}
	keys = append(keys, fmt.Sprintf("content:%d", contentIndex))
	return keys
}

func openAIResponsesUnkeyedTextKeys(itemID string, outputIndex int, hasOutputIndex bool) []string {
	keys := make([]string, 0, 2)
	if itemID != "" {
		keys = append(keys, fmt.Sprintf("item:%s", itemID))
	}
	if hasOutputIndex {
		keys = append(keys, fmt.Sprintf("output:%d", outputIndex))
	}
	return keys
}

func (st *responsesToInteractionsStreamState) markTextSent(keys []string) {
	if len(keys) == 0 {
		st.UnkeyedTextDelta = true
		return
	}
	if st.SentText == nil {
		st.SentText = map[string]bool{}
	}
	for _, key := range keys {
		st.SentText[key] = true
	}
}

func (st *responsesToInteractionsStreamState) hasSentText(keys []string, hasContentIndex bool) bool {
	if !hasContentIndex && st.UnkeyedTextDelta {
		return true
	}
	for _, key := range keys {
		if st.SentText[key] {
			return true
		}
	}
	return false
}

func (st *responsesToInteractionsStreamState) hasSentUnkeyedText(keys []string) bool {
	if len(keys) == 0 {
		return st.UnkeyedTextDelta
	}
	for _, key := range keys {
		if st.SentText[key] {
			return true
		}
	}
	return false
}

func (st *responsesToInteractionsStreamState) markFunctionArgsSent(keys []string) {
	for _, key := range keys {
		st.FunctionArgsSent[key] = true
	}
}

func (st *responsesToInteractionsStreamState) hasSentFunctionArgs(keys []string) bool {
	for _, key := range keys {
		if st.FunctionArgsSent[key] {
			return true
		}
	}
	return false
}

// Interactions uses qualified names directly, rather than Gemini's sanitized names.
func interactionsToolIdentityMap(rawJSON []byte, forAntigravity bool) map[string]util.ResponsesToolIdentity {
	root := util.ParseGJSONBytesNoCopy(rawJSON)
	if request := root.Get("request"); request.Exists() {
		root = request
	}
	identities := make(map[string]util.ResponsesToolIdentity)
	for name, descriptor := range util.CollectResponsesToolWinners(root) {
		identity := util.ResponsesToolIdentity{Name: strings.Clone(descriptor.LocalName), Namespace: strings.Clone(descriptor.Namespace), Custom: descriptor.ToolType == "custom", ApplyPatch: applypatch.IsCustomTool(descriptor.Tool)}
		if forAntigravity {
			name = translatorcommon.AntigravityToolNameToUpstream(name)
		}
		identities[strings.Clone(name)] = identity
	}
	return identities
}

func interactionsPatchFailure(st *interactionsToResponsesStreamState, err error) [][]byte {
	if st.Terminal {
		return nil
	}
	st.SetToolInputError(err)
	st.Terminal = true
	return [][]byte{emitResponsesEvent("response.failed", translatorcommon.ApplyPatchFailure(st.ID, nextResponsesSeq(st)))}
}

func interactionsPatchDelta(st *interactionsToResponsesStreamState, call *interactionsFunctionCallState, delta string) [][]byte {
	if delta == "" {
		return nil
	}
	return [][]byte{emitResponsesEvent("response.custom_tool_call_input.delta", translatorcommon.ApplyPatchInputDelta(call.PatchCall, delta, nextResponsesSeq(st)))}
}

// Reconcile every supplied index and ID before snapshot types are inspected.
func interactionsResolveStepIndex(explicitIndex, step ojson.Result, fallback int, st *interactionsToResponsesStreamState) (int, error) {
	stepIndex := step.Get("index")
	index, indexed := fallback, explicitIndex.Exists() || stepIndex.Exists()
	if explicitIndex.Exists() {
		index = int(explicitIndex.Int())
	} else if stepIndex.Exists() {
		index = int(stepIndex.Int())
	}
	itemID, callID := step.Get("id").String(), step.Get("call_id").String()
	matched := make(map[int]bool)
	if itemID != "" {
		if callIndex, exists := st.ItemIdentityIndexes[itemID]; exists {
			matched[callIndex] = true
		}
	}
	if callID != "" {
		if callIndex, exists := st.CallIdentityIndexes[callID]; exists {
			matched[callIndex] = true
		}
	}
	if !indexed && len(matched) > 0 {
		// The fallback array position is not evidence when a supplied alias matches.
		first := true
		for callIndex := range matched {
			if first || callIndex < index {
				index = callIndex
				first = false
			}
		}
	}
	for callIndex, call := range st.FunctionCalls {
		if (itemID != "" && (call.ItemIDSeen || call.Added) && itemID == call.ID) || (callID != "" && (call.CallIDSeen || call.Added) && callID == call.CallID) {
			if !indexed && (len(matched) == 0 || callIndex < index) {
				index = callIndex
			}
			matched[callIndex] = true
		}
	}
	if !indexed && len(matched) == 0 {
		found := false
		for itemIndex, id := range st.ItemIDs {
			if itemID != "" && itemID == id && (!found || itemIndex < index) {
				index, found = itemIndex, true
			}
		}
		// A final array position must not rebind an unrelated item with a different supplied ID.
		if !found && (itemID != "" || callID != "") {
			for st.FunctionCalls[index] != nil || st.ItemTypes[index] != "" {
				index++
			}
		}
	}
	related := map[int]bool{index: true}
	if explicitIndex.Exists() {
		related[int(explicitIndex.Int())] = true
	}
	if stepIndex.Exists() {
		related[int(stepIndex.Int())] = true
	}
	conflict := len(matched) > 1 || (explicitIndex.Exists() && stepIndex.Exists() && explicitIndex.Int() != stepIndex.Int())
	for callIndex := range matched {
		related[callIndex] = true
		if (explicitIndex.Exists() && int(explicitIndex.Int()) != callIndex) || (stepIndex.Exists() && int(stepIndex.Int()) != callIndex) {
			conflict = true
		}
	}
	patchRelated := st.ToolIdentityMap[step.Get("name").String()].ApplyPatch
	for callIndex := range related {
		if call := st.FunctionCalls[callIndex]; call != nil {
			patchRelated = patchRelated || call.PatchCall != nil || st.ToolIdentityMap[call.RawName].ApplyPatch
			if (itemID != "" && call.ItemIDSeen && itemID != call.ID) || (callID != "" && call.CallIDSeen && callID != call.CallID) {
				conflict = true
			}
		}
	}
	if conflict {
		errIdentity := fmt.Errorf("conflicting Interactions apply_patch step identity")
		if st.PendingIdentityErrors == nil {
			st.PendingIdentityErrors = make(map[int]error)
		}
		// Retain both sides even when an unnamed non-function snapshot is skipped.
		for callIndex := range related {
			if st.PendingIdentityErrors[callIndex] == nil {
				st.PendingIdentityErrors[callIndex] = errIdentity
			}
			if call := st.FunctionCalls[callIndex]; call != nil && call.PendingError == nil {
				call.PendingError = errIdentity
			}
		}
	}
	// Keep unmatched aliases even on conflicts or partial invalid snapshots, so
	// later provenance through any supplied key cannot erase the contradiction.
	if st.ItemIdentityIndexes == nil {
		st.ItemIdentityIndexes = make(map[string]int)
	}
	if st.CallIdentityIndexes == nil {
		st.CallIdentityIndexes = make(map[string]int)
	}
	if itemID != "" {
		if _, exists := st.ItemIdentityIndexes[itemID]; !exists {
			st.ItemIdentityIndexes[strings.Clone(itemID)] = index
		}
	}
	if callID != "" {
		if _, exists := st.CallIdentityIndexes[callID]; !exists {
			st.CallIdentityIndexes[strings.Clone(callID)] = index
		}
	}
	if patchRelated {
		for callIndex := range related {
			if errIdentity := st.PendingIdentityErrors[callIndex]; errIdentity != nil {
				return index, errIdentity
			}
		}
	}
	// Ordinary functions retain their explicit-index behavior; only patch identities fail closed.
	return index, nil
}

func interactionsHasPatchBridge(st *interactionsToResponsesStreamState) bool {
	for _, identity := range st.ToolIdentityMap {
		if identity.ApplyPatch {
			return true
		}
	}
	return false
}

// Keep evidence even before the upstream name identifies the winning declaration.
func interactionsUpdateFunctionCall(index int, step ojson.Result, st *interactionsToResponsesStreamState, initial bool) [][]byte {
	call := st.FunctionCalls[index]
	if call == nil {
		call = &interactionsFunctionCallState{}
		st.FunctionCalls[index] = call
	}
	recordError := func(err error) {
		if call.PendingError == nil {
			call.PendingError = err
		}
	}
	if step.Get("type").Exists() && step.Get("type").String() != "function_call" {
		recordError(fmt.Errorf("conflicting apply_patch item type"))
	}
	mergeID := func(target *string, seen *bool, value string) {
		if value == "" {
			return
		}
		if (*seen || (call.Added && !st.ToolIdentityMap[call.RawName].ApplyPatch)) && *target != value {
			recordError(fmt.Errorf("conflicting apply_patch call identity"))
			return
		}
		*target = strings.Clone(value)
		*seen = true
	}
	mergeID(&call.ID, &call.ItemIDSeen, step.Get("id").String())
	mergeID(&call.CallID, &call.CallIDSeen, step.Get("call_id").String())
	if sig := interactionsThoughtSignature(step); sig != "" {
		call.Signature = strings.Clone(sig)
	}
	if name := step.Get("name").String(); name != "" {
		if call.RawName != "" && call.RawName != name {
			recordError(fmt.Errorf("conflicting apply_patch call name"))
		} else {
			call.RawName = strings.Clone(name)
		}
	}
	if call.PendingError != nil && st.ToolIdentityMap[step.Get("name").String()].ApplyPatch {
		return interactionsPatchFailure(st, call.PendingError)
	}
	if args := step.Get("arguments"); args.Exists() && !(initial && !call.HasSnapshot && call.Arguments.Len() == 0 && !call.ItemDoneEmitted && strings.TrimSpace(jsonStringValue(args, "")) == "{}") {
		arguments := jsonStringValue(args, "{}")
		// A later complete snapshot is not a new prefix for already buffered fragments.
		if !call.Added && call.InitialArguments == "" && call.Arguments.Len() == 0 {
			call.InitialArguments = strings.Clone(arguments)
		}
		var snapshot translatorcommon.ApplyPatchCallState
		_, input, errFinishArguments := snapshot.FinishArguments(arguments)
		if errFinishArguments != nil {
			recordError(errFinishArguments)
		} else {
			if call.HasSnapshot && input != call.SnapshotInput {
				recordError(fmt.Errorf("conflicting apply_patch full snapshots"))
			}
			if call.PatchCall != nil && call.ItemDoneEmitted && input != call.PatchCall.Decoder.Input() {
				recordError(fmt.Errorf("apply_patch snapshot conflicts with completed input"))
			}
			call.HasSnapshot = true
			call.SnapshotInput = strings.Clone(input)
			call.SnapshotArguments = strings.Clone(arguments)
		}
	}
	st.ItemIDs[index] = call.ID
	st.ItemTypes[index] = "function_call"
	if call.RawName == "" {
		return nil
	}
	identity, known := st.ToolIdentityMap[call.RawName]
	if known {
		call.Name = identity.Name
		call.Namespace = identity.Namespace
		call.IsCustom = identity.Custom
	} else {
		call.Name = call.RawName
		if st.ForAntigravity {
			call.Name = translatorcommon.AntigravityUpstreamToolNameToClient(call.RawName)
		}
	}
	if identity.ApplyPatch {
		if st.PendingEnvelopeError != nil {
			return interactionsPatchFailure(st, st.PendingEnvelopeError)
		}
		if call.PendingError != nil {
			return interactionsPatchFailure(st, call.PendingError)
		}
		// Upstream evidence and downstream readiness are independent. A first late
		// ID may still be adopted; no provisional patch identity has escaped.
		if !(call.ItemIDSeen && call.CallIDSeen) && !call.IdentityFinalized {
			return nil
		}
	} else {
		call.ArgumentFragments = nil
		if !call.ItemIDSeen && !call.Added {
			call.ID = firstNonEmpty(call.CallID, interactionsFallbackItemID(st, index))
		}
		if !call.CallIDSeen && !call.Added {
			call.CallID = call.ID
		}
	}
	st.ItemIDs[index] = call.ID
	var events [][]byte
	if call.Signature != "" {
		events = append(events, attachLateThoughtSignature(index, call.Signature, st)...)
	}
	outIdx := responsesStepOutputIndex(index, st)
	// Replay buffered ordinary arguments only when the item is first announced.
	announced := !call.Added
	if announced {
		if !identity.ApplyPatch && call.InitialArguments != "" {
			fragments := call.Arguments.String()
			call.Arguments.Reset()
			call.Arguments.WriteString(call.InitialArguments)
			call.Arguments.WriteString(fragments)
		}
		itemType, inputKey := "function_call", "arguments"
		if call.IsCustom {
			itemType, inputKey = "custom_tool_call", "input"
		}
		addedDoc := ojson.NewDocString(`{"type":"response.output_item.added","item":{"status":"in_progress"}}`)
		_ = addedDoc.Set("sequence_number", nextResponsesSeq(st))
		_ = addedDoc.Set("output_index", outIdx)
		_ = addedDoc.Set("item.type", itemType)
		_ = addedDoc.Set("item."+inputKey, "")
		_ = addedDoc.Set("item.id", call.ID)
		_ = addedDoc.Set("item.call_id", call.CallID)
		translatorcommon.SetResponsesToolCallIdentityDoc(addedDoc, call.Name, call.Namespace, "item")
		events = append(events, emitResponsesEvent("response.output_item.added", addedDoc.Bytes()))
		call.Added = true
	}
	if identity.ApplyPatch && call.PatchCall == nil {
		call.PatchCall = &translatorcommon.ApplyPatchCallState{ItemID: call.ID, CallID: call.CallID, Name: call.Name, Namespace: call.Namespace, OutputIndex: outIdx}
		for _, fragment := range call.ArgumentFragments {
			delta, errPushArguments := call.PatchCall.PushArguments(fragment)
			if errPushArguments != nil {
				return append(events, interactionsPatchFailure(st, errPushArguments)...)
			}
			events = append(events, interactionsPatchDelta(st, call, delta)...)
		}
		call.ArgumentFragments = nil
	} else if !call.IsCustom && announced && call.Arguments.Len() > 0 {
		events = append(events, responsesFunctionCallArgumentsDeltaToResponses(index, call.ID, call.Arguments.String(), st))
	}
	if call.StopPending && call.PatchCall != nil {
		call.StopPending = false
		events = append(events, interactionsStepStopToResponses(ojson.Parse(fmt.Sprintf(`{"index":%d}`, index)), st)...)
	}
	return events
}

func interactionsFinishPatchCalls(st *interactionsToResponsesStreamState) [][]byte {
	if interactionsHasPatchBridge(st) {
		for _, call := range st.FunctionCalls {
			if call.RawName == "" {
				return interactionsPatchFailure(st, fmt.Errorf("unresolved Interactions apply_patch call identity"))
			}
		}
	}
	var indexes []int
	for index, call := range st.FunctionCalls {
		if st.ToolIdentityMap[call.RawName].ApplyPatch && !call.ItemDoneEmitted {
			indexes = append(indexes, index)
		}
	}
	sort.Ints(indexes)
	var events [][]byte
	for _, index := range indexes {
		call := st.FunctionCalls[index]
		if call.PatchCall == nil {
			// Interactions already maps an absent call_id to id (and an absent id
			// to call_id or a per-response fallback item ID). Freeze that compatibility
			// mapping only at the response terminal, after all supplied snapshot IDs were reconciled.
			if !call.ItemIDSeen {
				call.ID = firstNonEmpty(call.CallID, interactionsFallbackItemID(st, index))
			}
			if !call.CallIDSeen {
				call.CallID = call.ID
			}
			call.IdentityFinalized = true
			events = append(events, interactionsUpdateFunctionCall(index, ojson.Result{}, st, false)...)
			if st.Terminal {
				break
			}
		}
		root := ojson.Parse(fmt.Sprintf(`{"index":%d}`, index))
		events = append(events, interactionsStepStopToResponses(root, st)...)
		if st.Terminal {
			break
		}
	}
	return events
}

// FinalizeToolInput rejects a patch-enabled stream lacking its source terminator.
func (st *interactionsToResponsesStreamState) FinalizeToolInput() [][]byte {
	if st.ToolInputError() != nil || st.Terminal {
		return nil
	}
	enabled := false
	enabled = interactionsHasPatchBridge(st)
	if !enabled {
		return nil
	}
	st.SetToolInputError(fmt.Errorf("upstream apply_patch stream ended before protocol completion"))
	st.Terminal = true
	st.Seq++
	return [][]byte{emitResponsesEvent("response.failed", translatorcommon.ApplyPatchFailure(st.ID, st.Seq))}
}
