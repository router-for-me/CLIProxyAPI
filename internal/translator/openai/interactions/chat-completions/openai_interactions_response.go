package chat_completions

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

type interactionsToOpenAIChatStreamState struct {
	ID                      string
	Model                   string
	EnvironmentID           string
	Created                 int64
	Started                 bool
	Completed               bool
	SawToolCall             bool
	StepTypes               map[int]string
	StepHasExplicitIndex    map[int]bool
	StoppedSteps            map[int]bool
	ToolIDs                 map[int]string
	ToolNames               map[int]string
	ToolArguments           map[int]*strings.Builder
	TextByStepIndex         map[int]*strings.Builder
	ToolCallIndexByStep     map[int]int
	NextToolCallIndex       int
	PendingThoughtSignature string
	PendingThoughtStepIndex int
	PendingThoughtHasIndex  bool
	DeferredToolThoughtSig  map[int]string
	ToolSignatureByStep     map[int]string
	ToolOwnSignedSteps      map[int]bool
	ToolHasEmptyObjectArgs  map[int]bool
	LastStepIndex           int
	HasLastStepIndex        bool
	NextFallbackStepIndex   int
}

func ConvertInteractionsResponseToOpenAI(ctx context.Context, modelName string, originalRequestRawJSON, requestRawJSON, rawJSON []byte, param *any) [][]byte {
	_ = ctx
	_ = originalRequestRawJSON
	_ = requestRawJSON
	if param == nil {
		var local any
		param = &local
	}
	if *param == nil {
		*param = &interactionsToOpenAIChatStreamState{Model: modelName}
	}
	st := (*param).(*interactionsToOpenAIChatStreamState)
	st.Model = firstNonEmpty(st.Model, modelName)
	st.ensureMaps()
	return convertInteractionsEventToOpenAIChat(modelName, rawJSON, st)
}

func ConvertInteractionsResponseToOpenAINonStream(ctx context.Context, modelName string, originalRequestRawJSON, requestRawJSON, rawJSON []byte, _ *any) []byte {
	_ = ctx
	_ = originalRequestRawJSON
	_ = requestRawJSON
	root := util.ParseGJSONBytesNoCopy(rawJSON)
	interaction := root
	if nested := root.Get("interaction"); nested.Exists() {
		interaction = nested
	}
	outDoc := ojson.NewDocString(`{"id":"","object":"chat.completion","created":0,"model":"","choices":[{"index":0,"message":{"role":"assistant","content":""},"finish_reason":"stop"}]}`)
	_ = outDoc.Set("id", firstNonEmpty(interaction.Get("id").String(), root.Get("id").String(), fmt.Sprintf("chatcmpl_%d", time.Now().UnixNano())))
	_ = outDoc.Set("created", time.Now().Unix())
	_ = outDoc.Set("model", firstNonEmpty(interaction.Get("model").String(), modelName))
	steps := interaction.Get("steps")
	if !steps.Exists() {
		steps = root.Get("steps")
	}
	var textBuilder strings.Builder
	var reasoningBuilder strings.Builder
	sawToolCall := false
	var toolCalls [][]byte
	var pendingThoughtSig string
	steps.ForEach(func(_, step ojson.Result) bool {
		switch step.Get("type").String() {
		case "model_output":
			for _, text := range interactionsContentTextsForOpenAIChat(step.Get("content")) {
				textBuilder.WriteString(text)
			}
		case "thought":
			if sig := interactionsStepGeminiSignature(step); sig != "" {
				pendingThoughtSig = sig
			}
			thoughtTexts := interactionsContentTextsForOpenAIChat(step.Get("summary"))
			if len(thoughtTexts) == 0 {
				thoughtTexts = interactionsContentTextsForOpenAIChat(step.Get("content"))
			}
			if len(thoughtTexts) == 0 {
				if text := step.Get("text"); text.Type == ojson.String && text.String() != "" {
					thoughtTexts = []string{text.String()}
				}
			}
			for _, text := range thoughtTexts {
				reasoningBuilder.WriteString(text)
			}
		case "function_call":
			sawToolCall = true
			forAntigravity := isAntigravityModel(firstNonEmpty(interaction.Get("model").String(), modelName))
			sig := firstNonEmpty(interactionsStepGeminiSignature(step), pendingThoughtSig)
			pendingThoughtSig = ""
			toolCalls = append(toolCalls, openAIChatToolCallFromInteractions(step, sig, forAntigravity))
		}
		return true
	})
	if textBuilder.Len() > 0 {
		_ = outDoc.Set("choices.0.message.content", textBuilder.String())
	}
	if reasoningBuilder.Len() > 0 {
		_ = outDoc.Set("choices.0.message.reasoning_content", reasoningBuilder.String())
	}
	if len(toolCalls) > 0 {
		translatorcommon.SetRawArrayItemsDoc(outDoc, "choices.0.message.tool_calls", toolCalls)
	}
	if sawToolCall {
		if textBuilder.Len() == 0 {
			_ = outDoc.Set("choices.0.message.content", nil)
		}
		_ = outDoc.Set("choices.0.finish_reason", "tool_calls")
	}
	status := firstNonEmpty(interaction.Get("status").String(), root.Get("status").String())
	interactionFinishReason := firstNonEmpty(interaction.Get("finish_reason").String(), root.Get("finish_reason").String())
	if interactionFinishReason == "content_filter" {
		_ = outDoc.Set("choices.0.finish_reason", "content_filter")
	} else if status == "incomplete" || interactionFinishReason == "length" || interactionFinishReason == "max_tokens" {
		_ = outDoc.Set("choices.0.finish_reason", "length")
	}
	if envID := firstNonEmpty(interaction.Get("environment_id").String(), root.Get("environment_id").String(), interaction.Get("environment.id").String(), root.Get("environment.id").String(), root.Get("interaction.environment_id").String()); envID != "" {
		_ = outDoc.Set("environment_id", envID)
	}
	setOpenAIChatUsageFromInteractionsDoc(outDoc, "usage", translatorcommon.InteractionsUsage(root))
	return outDoc.Bytes()
}

func convertInteractionsEventToOpenAIChat(modelName string, rawJSON []byte, st *interactionsToOpenAIChatStreamState) [][]byte {
	payload := openAIChatInteractionsPayload(rawJSON)
	if len(payload) == 0 || bytes.Equal(bytes.TrimSpace(payload), []byte("[DONE]")) {
		return nil
	}
	root := util.ParseGJSONBytesNoCopy(payload)
	if !root.Exists() {
		return nil
	}
	switch root.Get("event_type").String() {
	case "interaction.created":
		interaction := root.Get("interaction")
		st.ID = strings.Clone(firstNonEmpty(interaction.Get("id").String(), st.ID))
		st.Model = strings.Clone(firstNonEmpty(interaction.Get("model").String(), st.Model, modelName))
		if envID := firstNonEmpty(interaction.Get("environment_id").String(), root.Get("environment_id").String(), interaction.Get("environment.id").String(), root.Get("environment.id").String()); envID != "" {
			st.EnvironmentID = strings.Clone(envID)
		}
		return ensureOpenAIChatStarted(nil, st)
	case "step.start":
		return interactionsStepStartToOpenAIChat(modelName, root, st)
	case "step.delta":
		return interactionsStepDeltaToOpenAIChat(modelName, root, st)
	case "step.stop":
		return interactionsStepStopToOpenAIChat(root, st)
	case "interaction.completed", "finish":
		interaction := root.Get("interaction")
		if envID := firstNonEmpty(interaction.Get("environment_id").String(), root.Get("environment_id").String(), interaction.Get("environment.id").String(), root.Get("environment.id").String()); envID != "" {
			st.EnvironmentID = strings.Clone(envID)
		}
		return appendOpenAIChatCompleted(nil, root, st)
	case "response.failed", "interaction.failed":
		return interactionsFailedToOpenAIChat(root)
	case "done":
		return nil
	}
	return nil
}

func interactionsStepGeminiSignature(node ojson.Result) string {
	for _, path := range []string{
		"signature",
		"thought_signature",
		"thoughtSignature",
		chatToolSignaturePath,
	} {
		if sig := geminiInteractionsThoughtSignature(node.Get(path)); sig != "" {
			return sig
		}
	}
	return ""
}

func resolveInteractionsChatStepIndex(root ojson.Result, st *interactionsToOpenAIChatStreamState, startNew bool) (int, bool) {
	if idxNode := root.Get("index"); idxNode.Exists() {
		idx := int(idxNode.Int())
		if idx >= st.NextFallbackStepIndex {
			st.NextFallbackStepIndex = idx + 1
		}
		st.StepHasExplicitIndex[idx] = true
		st.LastStepIndex = idx
		st.HasLastStepIndex = true
		return idx, true
	}
	if idxNode := root.Get("step.index"); idxNode.Exists() {
		idx := int(idxNode.Int())
		if idx >= st.NextFallbackStepIndex {
			st.NextFallbackStepIndex = idx + 1
		}
		st.StepHasExplicitIndex[idx] = true
		st.LastStepIndex = idx
		st.HasLastStepIndex = true
		return idx, true
	}
	if !startNew && st.HasLastStepIndex {
		return st.LastStepIndex, false
	}
	idx := st.NextFallbackStepIndex
	st.NextFallbackStepIndex++
	st.LastStepIndex = idx
	st.HasLastStepIndex = true
	return idx, false
}

func interactionsStepStartToOpenAIChat(modelName string, root ojson.Result, st *interactionsToOpenAIChatStreamState) [][]byte {
	out := ensureOpenAIChatStarted(nil, st)
	index, explicit := resolveInteractionsChatStepIndex(root, st, true)
	if explicit {
		st.StepHasExplicitIndex[index] = true
	}
	step := root.Get("step")
	stepType := step.Get("type").String()
	st.StepTypes[index] = strings.Clone(stepType)
	st.StoppedSteps[index] = false
	stepSig := interactionsStepGeminiSignature(step)
	switch stepType {
	case "thought":
		if stepSig != "" {
			st.PendingThoughtSignature = strings.Clone(stepSig)
			st.PendingThoughtStepIndex = index
			st.PendingThoughtHasIndex = explicit
		}
		return out
	case "function_call":
		st.SawToolCall = true
		toolCallIndex := st.NextToolCallIndex
		if existingIndex, ok := st.ToolCallIndexByStep[index]; ok {
			toolCallIndex = existingIndex
		} else {
			st.ToolCallIndexByStep[index] = toolCallIndex
			st.NextToolCallIndex++
		}
		st.ToolIDs[index] = strings.Clone(firstNonEmpty(step.Get("call_id").String(), step.Get("id").String(), fmt.Sprintf("call_%d", toolCallIndex)))
		name := step.Get("name").String()
		if isAntigravityModel(modelName) || (st != nil && isAntigravityModel(st.Model)) {
			name = translatorcommon.AntigravityUpstreamToolNameToClient(name)
		}
		st.ToolNames[index] = strings.Clone(name)
		if st.ToolArguments[index] == nil {
			st.ToolArguments[index] = &strings.Builder{}
		}
		// Emit a tool call's own inline signature immediately; defer an inherited thought
		// signature until completion so a late tool-owned signature replaces it cleanly
		// instead of emitting two signatures on the same tool index.
		if stepSig != "" {
			st.PendingThoughtSignature = ""
			st.PendingThoughtHasIndex = false
			delete(st.DeferredToolThoughtSig, index)
			out = append(out, openAIChatToolCallStartChunk(st, index, stepSig, true))
		} else {
			if st.PendingThoughtSignature != "" {
				st.DeferredToolThoughtSig[index] = st.PendingThoughtSignature
				st.PendingThoughtSignature = ""
				st.PendingThoughtHasIndex = false
			}
			out = append(out, openAIChatToolCallStartChunk(st, index, "", false))
		}
		if args := step.Get("arguments"); args.Exists() && args.Type != ojson.Null {
			if args.IsObject() && len(args.Map()) == 0 {
				st.ToolHasEmptyObjectArgs[index] = true
			} else if inlineArgs := jsonStringValue(args, ""); inlineArgs != "" {
				if strings.TrimSpace(inlineArgs) == "{}" {
					st.ToolHasEmptyObjectArgs[index] = true
				} else {
					st.ToolArguments[index].WriteString(inlineArgs)
					out = append(out, openAIChatToolCallArgumentsChunk(st, index, inlineArgs))
				}
			}
		}
		return out
	default:
		return out
	}
}

func interactionsStepDeltaToOpenAIChat(modelName string, root ojson.Result, st *interactionsToOpenAIChatStreamState) [][]byte {
	_ = modelName
	delta := root.Get("delta")
	switch delta.Get("type").String() {
	case "thought_signature":
		return interactionsChatSignatureDelta(root, delta, st, false)
	case "thought_summary":
		index, _ := resolveInteractionsChatStepIndex(root, st, false)
		if st.StepTypes[index] == "" {
			st.StepTypes[index] = "thought"
		}
		out := ensureOpenAIChatStarted(nil, st)
		text := firstNonEmpty(delta.Get("content.text").String(), delta.Get("text").String())
		if text == "" {
			return out
		}
		return append(out, openAIChatDeltaChunk(st, "reasoning_content", text))
	case "arguments_delta":
		index, _ := resolveInteractionsChatStepIndex(root, st, false)
		out := ensureOpenAIChatStarted(nil, st)
		args := delta.Get("arguments").String()
		if st.ToolArguments[index] == nil {
			st.ToolArguments[index] = &strings.Builder{}
		}
		st.ToolArguments[index].WriteString(args)
		return append(out, openAIChatToolCallArgumentsChunk(st, index, args))
	default:
		index, _ := resolveInteractionsChatStepIndex(root, st, false)
		out := ensureOpenAIChatStarted(nil, st)
		text := delta.Get("text").String()
		if text == "" {
			return out
		}
		if st.TextByStepIndex[index] == nil {
			st.TextByStepIndex[index] = &strings.Builder{}
		}
		st.TextByStepIndex[index].WriteString(text)
		return append(out, openAIChatDeltaChunk(st, "content", text))
	}
}

func interactionsStepStopToOpenAIChat(root ojson.Result, st *interactionsToOpenAIChatStreamState) [][]byte {
	index, _ := resolveInteractionsChatStepIndex(root, st, false)
	step := root.Get("step")
	out := interactionsChatSignatureDelta(root, step, st, true)
	if st.StepTypes[index] == "function_call" {
		if st.ToolArguments[index] == nil {
			st.ToolArguments[index] = &strings.Builder{}
		}
		if st.ToolArguments[index].Len() == 0 {
			if args := step.Get("arguments"); args.Exists() && args.Type != ojson.Null {
				if args.IsObject() && len(args.Map()) == 0 {
					st.ToolHasEmptyObjectArgs[index] = true
				} else if argsStr := jsonStringValue(args, ""); argsStr != "" {
					if strings.TrimSpace(argsStr) == "{}" {
						st.ToolHasEmptyObjectArgs[index] = true
					} else {
						out = ensureOpenAIChatStarted(out, st)
						st.ToolArguments[index].WriteString(argsStr)
						out = append(out, openAIChatToolCallArgumentsChunk(st, index, argsStr))
					}
				}
			}
		}
	}
	st.StoppedSteps[index] = true
	return out
}

func interactionsChatSignatureDelta(root, part ojson.Result, st *interactionsToOpenAIChatStreamState, fromStop bool) [][]byte {
	sig := interactionsStepGeminiSignature(part)
	if sig == "" {
		return nil
	}
	index, explicit := resolveInteractionsChatStepIndex(root, st, false)
	if !explicit && st.StepTypes[index] != "" && st.StepTypes[index] != "thought" && st.StepTypes[index] != "function_call" {
		// An unindexed thought_signature after a non-thought/non-tool step (such as a stopped
		// model_output) starts a new thought step for an upcoming function_call.
		st.PendingThoughtSignature = strings.Clone(sig)
		st.PendingThoughtHasIndex = false
		return nil
	}
	if !explicit && !fromStop && st.StepTypes[index] == "function_call" && st.StoppedSteps[index] && (st.ToolSignatureByStep[index] != "" || st.DeferredToolThoughtSig[index] != "") {
		st.PendingThoughtSignature = strings.Clone(sig)
		st.PendingThoughtHasIndex = false
		return nil
	}
	if toolIndex, ok := st.ToolCallIndexByStep[index]; ok {
		if st.ToolOwnSignedSteps[index] || st.ToolSignatureByStep[index] == sig {
			return nil
		}
		out := ensureOpenAIChatStarted(nil, st)
		delete(st.DeferredToolThoughtSig, index)
		st.ToolSignatureByStep[index] = strings.Clone(sig)
		st.ToolOwnSignedSteps[index] = true
		return append(out, openAIChatToolCallSignatureChunk(st, toolIndex, sig))
	}
	partType := part.Get("type").String()
	if st.StepTypes[index] == "thought" || partType == "thought" || partType == "thought_signature" || st.StepTypes[index] == "" {
		if st.StepTypes[index] == "" {
			st.StepTypes[index] = "thought"
		}
		if explicit {
			st.StepHasExplicitIndex[index] = true
		}
		st.PendingThoughtSignature = strings.Clone(sig)
		st.PendingThoughtStepIndex = index
		st.PendingThoughtHasIndex = explicit || st.StepHasExplicitIndex[index]
	}
	return nil
}

func openAIChatToolCallSignatureChunk(st *interactionsToOpenAIChatStreamState, toolCallIndex int, sig string) []byte {
	chunkDoc := openAIChatBaseChunkDoc(st)
	toolDoc := ojson.NewDocString(`{"index":0}`)
	_ = toolDoc.Set("index", toolCallIndex)
	_ = toolDoc.Set(chatToolSignaturePath, sig)
	_ = chunkDoc.SetRawBytes("choices.0.delta.tool_calls.-1", toolDoc.Bytes())
	return chunkDoc.Bytes()
}

func ensureOpenAIChatStarted(out [][]byte, st *interactionsToOpenAIChatStreamState) [][]byte {
	if st.Started {
		return out
	}
	chunkDoc := openAIChatBaseChunkDoc(st)
	_ = chunkDoc.Set("choices.0.delta.role", "assistant")
	st.Started = true
	return append(out, chunkDoc.Bytes())
}

func appendOpenAIChatCompleted(out [][]byte, root ojson.Result, st *interactionsToOpenAIChatStreamState) [][]byte {
	if st.Completed {
		return out
	}
	interaction := root.Get("interaction")
	status := firstNonEmpty(interaction.Get("status").String(), root.Get("status").String())
	interactionFinishReason := firstNonEmpty(interaction.Get("finish_reason").String(), root.Get("finish_reason").String())
	isTruncated := status == "incomplete" || interactionFinishReason == "length" || interactionFinishReason == "max_tokens"
	out = ensureOpenAIChatStarted(out, st)
	out = appendOpenAIChatCompletedSteps(out, root, st, isTruncated)
	chunkDoc := openAIChatBaseChunkDoc(st)
	finishReason := "stop"
	if st.SawToolCall {
		finishReason = "tool_calls"
	}
	if interactionFinishReason == "content_filter" {
		finishReason = "content_filter"
	} else if status == "incomplete" || interactionFinishReason == "length" || interactionFinishReason == "max_tokens" {
		finishReason = "length"
	}
	_ = chunkDoc.Set("choices.0.finish_reason", finishReason)
	setOpenAIChatUsageFromInteractionsDoc(chunkDoc, "usage", translatorcommon.InteractionsUsage(root))
	st.Completed = true
	return append(out, chunkDoc.Bytes())
}

func interactionsFailedToOpenAIChat(root ojson.Result) [][]byte {
	errNode := root.Get("error")
	if !errNode.Exists() {
		errNode = root.Get("interaction.error")
	}
	msg := errNode.Get("message").String()
	if msg == "" {
		msg = "upstream error occurred"
	}
	code := errNode.Get("code").String()
	errType := errNode.Get("type").String()
	if errType == "" {
		errType = "server_error"
	}

	errorDoc := ojson.NewDocString(`{"error":{"message":"","type":"","code":""}}`)
	_ = errorDoc.Set("error.message", msg)
	_ = errorDoc.Set("error.type", errType)
	if code != "" {
		_ = errorDoc.Set("error.code", code)
	} else {
		_ = errorDoc.Delete("error.code")
	}
	return [][]byte{errorDoc.Bytes()}
}

func openAIChatBaseChunkDoc(st *interactionsToOpenAIChatStreamState) *ojson.Doc {
	chunkDoc := ojson.NewDocString(`{"id":"","object":"chat.completion.chunk","created":0,"model":"","choices":[{"index":0,"delta":{},"finish_reason":null}]}`)
	_ = chunkDoc.Set("id", firstNonEmpty(st.ID, fmt.Sprintf("chatcmpl_%d", time.Now().UnixNano())))
	_ = chunkDoc.Set("created", openAIChatCreated(st))
	_ = chunkDoc.Set("model", st.Model)
	if st != nil && st.EnvironmentID != "" {
		_ = chunkDoc.Set("environment_id", st.EnvironmentID)
	}
	return chunkDoc
}

func openAIChatDeltaChunk(st *interactionsToOpenAIChatStreamState, field, value string) []byte {
	chunkDoc := openAIChatBaseChunkDoc(st)
	_ = chunkDoc.Set("choices.0.delta."+field, value)
	return chunkDoc.Bytes()
}

func appendOpenAIChatCompletedSteps(out [][]byte, root ojson.Result, st *interactionsToOpenAIChatStreamState, isTruncated bool) [][]byte {
	steps := root.Get("interaction.steps")
	if !steps.Exists() {
		steps = root.Get("steps")
	}
	// Keep a trailing streamed thought_signature separate from snapshot-local thoughts so an
	// already-streamed earlier call cannot steal it and snapshot steps bind to it cleanly.
	streamedTrailingSig := st.PendingThoughtSignature
	streamedTrailingStepIdx := st.PendingThoughtStepIndex
	streamedTrailingHasIdx := st.PendingThoughtHasIndex
	st.PendingThoughtSignature = ""
	st.PendingThoughtHasIndex = false
	var snapshotPendingSig string
	if steps.IsArray() {
		stepArr := steps.Array()
		boundThoughtSnapIdx := -1
		if streamedTrailingSig != "" {
			for _, s := range stepArr {
				if s.Get("type").String() == "thought" && interactionsStepGeminiSignature(s) == streamedTrailingSig {
					streamedTrailingSig = ""
					break
				}
			}
		}
		// Exact integer bounds for strictly increasing step indices (0 <= I[0] < I[1] < ...):
		// I[pos] >= max(pos, I[i]+(pos-i)) for i <= pos, and I[pos] <= I[j]-(j-pos) for j >= pos.
		thoughtPosConflicts := func(pos int) bool {
			if !streamedTrailingHasIdx {
				return false
			}
			if pos > streamedTrailingStepIdx {
				return true
			}
			for i := 0; i <= pos; i++ {
				if idxNode := stepArr[i].Get("index"); idxNode.Exists() && int(idxNode.Int())+(pos-i) > streamedTrailingStepIdx {
					return true
				}
			}
			for j := pos; j < len(stepArr); j++ {
				if idxNode := stepArr[j].Get("index"); idxNode.Exists() && int(idxNode.Int())-(j-pos) < streamedTrailingStepIdx {
					return true
				}
			}
			return false
		}
		callStrictlyPrecedesTrailing := func(pos int) bool {
			if !streamedTrailingHasIdx {
				return false
			}
			for j := pos; j < len(stepArr); j++ {
				if idxNode := stepArr[j].Get("index"); idxNode.Exists() && int(idxNode.Int())-(j-pos) < streamedTrailingStepIdx {
					return true
				}
			}
			return false
		}
		if streamedTrailingSig != "" {
			if streamedTrailingHasIdx {
				for i, s := range stepArr {
					if s.Get("type").String() != "thought" || interactionsStepGeminiSignature(s) != "" {
						continue
					}
					if idxNode := s.Get("index"); idxNode.Exists() && int(idxNode.Int()) == streamedTrailingStepIdx {
						boundThoughtSnapIdx = i
						break
					}
				}
				if boundThoughtSnapIdx < 0 && streamedTrailingStepIdx >= 0 && streamedTrailingStepIdx < len(stepArr) &&
					stepArr[streamedTrailingStepIdx].Get("type").String() == "thought" &&
					interactionsStepGeminiSignature(stepArr[streamedTrailingStepIdx]) == "" &&
					!thoughtPosConflicts(streamedTrailingStepIdx) {
					boundThoughtSnapIdx = streamedTrailingStepIdx
				}
			}
			if boundThoughtSnapIdx < 0 {
				unsignedCount := 0
				lastUnsigned := -1
				for i, s := range stepArr {
					if s.Get("type").String() == "thought" && interactionsStepGeminiSignature(s) == "" {
						unsignedCount++
						lastUnsigned = i
					}
				}
				if unsignedCount == 1 && !thoughtPosConflicts(lastUnsigned) {
					boundThoughtSnapIdx = lastUnsigned
				}
			}
		}
		toolOrdinal := 0
		for currentSnapIdx, step := range stepArr {
			switch step.Get("type").String() {
			case "thought":
				if sig := interactionsStepGeminiSignature(step); sig != "" {
					snapshotPendingSig = sig
				} else if currentSnapIdx == boundThoughtSnapIdx && streamedTrailingSig != "" {
					snapshotPendingSig = streamedTrailingSig
					streamedTrailingSig = ""
					boundThoughtSnapIdx = -1
				}
			case "function_call":
				ownSig := interactionsStepGeminiSignature(step)
				matchedStep := -1
				callID := firstNonEmpty(step.Get("call_id").String(), step.Get("id").String())
				if callID != "" {
					for stepIdx := range st.ToolCallIndexByStep {
						if st.ToolIDs[stepIdx] == callID {
							matchedStep = stepIdx
							break
						}
					}
				} else {
					for stepIdx, tcIdx := range st.ToolCallIndexByStep {
						if tcIdx == toolOrdinal {
							matchedStep = stepIdx
							break
						}
					}
				}
				if matchedStep >= 0 {
					snapshotSig := snapshotPendingSig
					snapshotPendingSig = ""
					if st.ToolSignatureByStep[matchedStep] == "" {
						finalSig := firstNonEmpty(ownSig, st.DeferredToolThoughtSig[matchedStep], snapshotSig)
						delete(st.DeferredToolThoughtSig, matchedStep)
						if finalSig != "" {
							st.ToolSignatureByStep[matchedStep] = strings.Clone(finalSig)
							if ownSig != "" {
								st.ToolOwnSignedSteps[matchedStep] = true
							}
							out = append(out, openAIChatToolCallSignatureChunk(st, st.ToolCallIndexByStep[matchedStep], finalSig))
						}
					} else {
						delete(st.DeferredToolThoughtSig, matchedStep)
					}
					if st.ToolArguments[matchedStep] == nil {
						st.ToolArguments[matchedStep] = &strings.Builder{}
					}
					if st.ToolArguments[matchedStep].Len() == 0 && (!isTruncated || st.StoppedSteps[matchedStep]) {
						if args := step.Get("arguments"); args.Exists() && args.Type != ojson.Null {
							if argsStr := jsonStringValue(args, "{}"); argsStr != "" {
								st.ToolArguments[matchedStep].WriteString(argsStr)
								out = append(out, openAIChatToolCallArgumentsChunk(st, matchedStep, argsStr))
							}
						}
					}
				} else {
					// Emit a function_call that appeared only in the terminal snapshot without step.start.
					canConsumeTrailing := streamedTrailingSig != "" && boundThoughtSnapIdx < 0 && !callStrictlyPrecedesTrailing(currentSnapIdx)
					applicableTrailing := ""
					if canConsumeTrailing {
						applicableTrailing = streamedTrailingSig
						streamedTrailingSig = ""
					}
					effectiveSig := firstNonEmpty(ownSig, snapshotPendingSig, applicableTrailing)
					snapshotPendingSig = ""
					stepIdx := st.NextFallbackStepIndex
					st.NextFallbackStepIndex++
					toolCallIndex := st.NextToolCallIndex
					st.NextToolCallIndex++
					st.SawToolCall = true
					st.StepTypes[stepIdx] = "function_call"
					st.ToolCallIndexByStep[stepIdx] = toolCallIndex
					st.ToolIDs[stepIdx] = strings.Clone(firstNonEmpty(callID, fmt.Sprintf("call_%d", toolCallIndex)))
					name := step.Get("name").String()
					if st != nil && isAntigravityModel(st.Model) {
						name = translatorcommon.AntigravityUpstreamToolNameToClient(name)
					}
					st.ToolNames[stepIdx] = strings.Clone(name)
					st.ToolArguments[stepIdx] = &strings.Builder{}
					out = append(out, openAIChatToolCallStartChunk(st, stepIdx, effectiveSig, ownSig != ""))
					argsStr := jsonStringValue(step.Get("arguments"), "{}")
					st.ToolArguments[stepIdx].WriteString(argsStr)
					out = append(out, openAIChatToolCallArgumentsChunk(st, stepIdx, argsStr))
				}
				toolOrdinal++
			}
		}
	}
	if st.NextToolCallIndex > 0 {
		// Flush deferred inherited thought signatures and finalize zero-argument tool calls
		// in deterministic tool_call index order once completion confirms no tool-owned override arrived.
		for tcIdx := 0; tcIdx < st.NextToolCallIndex; tcIdx++ {
			for stepIdx, idx := range st.ToolCallIndexByStep {
				if idx != tcIdx {
					continue
				}
				if deferredSig := st.DeferredToolThoughtSig[stepIdx]; deferredSig != "" {
					delete(st.DeferredToolThoughtSig, stepIdx)
					if st.ToolSignatureByStep[stepIdx] == "" {
						st.ToolSignatureByStep[stepIdx] = strings.Clone(deferredSig)
						out = append(out, openAIChatToolCallSignatureChunk(st, tcIdx, deferredSig))
					}
				}
				if (!isTruncated || st.StoppedSteps[stepIdx]) && st.ToolHasEmptyObjectArgs[stepIdx] && (st.ToolArguments[stepIdx] == nil || st.ToolArguments[stepIdx].Len() == 0) {
					if st.ToolArguments[stepIdx] == nil {
						st.ToolArguments[stepIdx] = &strings.Builder{}
					}
					st.ToolArguments[stepIdx].WriteString("{}")
					out = append(out, openAIChatToolCallArgumentsChunk(st, stepIdx, "{}"))
				}
				break
			}
		}
	}
	return out
}

func openAIChatToolCallStartChunk(st *interactionsToOpenAIChatStreamState, index int, sig string, ownSig bool) []byte {
	chunkDoc := openAIChatBaseChunkDoc(st)
	toolCallIndex := index
	if st != nil && st.ToolCallIndexByStep != nil {
		if idx, ok := st.ToolCallIndexByStep[index]; ok {
			toolCallIndex = idx
		}
	}
	toolCallDoc := ojson.NewDocString(`{"index":0,"id":"","type":"function","function":{"name":"","arguments":""}}`)
	_ = toolCallDoc.Set("index", toolCallIndex)
	_ = toolCallDoc.Set("id", firstNonEmpty(st.ToolIDs[index], fmt.Sprintf("call_%d", toolCallIndex)))
	_ = toolCallDoc.Set("function.name", st.ToolNames[index])
	if sig != "" {
		_ = toolCallDoc.Set(chatToolSignaturePath, sig)
		st.ToolSignatureByStep[index] = strings.Clone(sig)
		if ownSig {
			st.ToolOwnSignedSteps[index] = true
		}
	}
	_ = chunkDoc.SetRawBytes("choices.0.delta.tool_calls.-1", toolCallDoc.Bytes())
	return chunkDoc.Bytes()
}

func openAIChatToolCallArgumentsChunk(st *interactionsToOpenAIChatStreamState, index int, arguments string) []byte {
	chunkDoc := openAIChatBaseChunkDoc(st)
	toolCallIndex := index
	if st != nil && st.ToolCallIndexByStep != nil {
		if idx, ok := st.ToolCallIndexByStep[index]; ok {
			toolCallIndex = idx
		}
	}
	toolCallDoc := ojson.NewDocString(`{"index":0,"function":{"arguments":""}}`)
	_ = toolCallDoc.Set("index", toolCallIndex)
	_ = toolCallDoc.Set("function.arguments", arguments)
	_ = chunkDoc.SetRawBytes("choices.0.delta.tool_calls.-1", toolCallDoc.Bytes())
	return chunkDoc.Bytes()
}

func openAIChatToolCallFromInteractions(step ojson.Result, sig string, forAntigravity bool) []byte {
	toolCallDoc := ojson.NewDocString(`{"id":"","type":"function","function":{"name":"","arguments":"{}"}}`)
	callID := firstNonEmpty(step.Get("call_id").String(), step.Get("id").String(), "call_0")
	_ = toolCallDoc.Set("id", callID)
	name := step.Get("name").String()
	if forAntigravity {
		name = translatorcommon.AntigravityUpstreamToolNameToClient(name)
	}
	_ = toolCallDoc.Set("function.name", name)
	if sig != "" {
		_ = toolCallDoc.Set(chatToolSignaturePath, sig)
	}
	_ = toolCallDoc.Set("function.arguments", jsonStringValue(step.Get("arguments"), "{}"))
	return toolCallDoc.Bytes()
}

func setOpenAIChatUsageFromInteractionsDoc(outDoc *ojson.Doc, path string, usage ojson.Result) {
	if !usage.Exists() {
		return
	}
	if value, ok := interactionsUsageInt(usage, "input_tokens", "total_input_tokens"); ok {
		_ = outDoc.Set(path+".prompt_tokens", value)
	}
	if value, ok := interactionsUsageInt(usage, "output_tokens", "total_output_tokens"); ok {
		_ = outDoc.Set(path+".completion_tokens", value)
	}
	if value, ok := interactionsUsageInt(usage, "total_tokens"); ok {
		_ = outDoc.Set(path+".total_tokens", value)
	}
	if value, ok := interactionsUsageInt(usage, "cached_tokens", "total_cached_tokens"); ok {
		_ = outDoc.Set(path+".prompt_tokens_details.cached_tokens", value)
	}
	if value, ok := interactionsUsageInt(usage, "reasoning_tokens", "total_thought_tokens"); ok {
		_ = outDoc.Set(path+".completion_tokens_details.reasoning_tokens", value)
	}
}

func interactionsUsageInt(root ojson.Result, paths ...string) (int64, bool) {
	for _, path := range paths {
		if value := root.Get(path); value.Exists() {
			return value.Int(), true
		}
	}
	return 0, false
}

func interactionsContentTextsForOpenAIChat(content ojson.Result) []string {
	if !content.Exists() {
		return nil
	}
	if content.Type == ojson.String {
		return []string{content.String()}
	}
	var out []string
	content.ForEach(func(_, part ojson.Result) bool {
		if text := firstNonEmpty(part.Get("text").String(), part.Get("content.text").String()); text != "" {
			out = append(out, text)
		}
		return true
	})
	return out
}

func openAIChatInteractionsPayload(rawJSON []byte) []byte {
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

func openAIChatCreated(st *interactionsToOpenAIChatStreamState) int64 {
	if st.Created == 0 {
		st.Created = time.Now().Unix()
	}
	return st.Created
}

func (st *interactionsToOpenAIChatStreamState) ensureMaps() {
	if st.StepTypes == nil {
		st.StepTypes = make(map[int]string)
	}
	if st.StepHasExplicitIndex == nil {
		st.StepHasExplicitIndex = make(map[int]bool)
	}
	if st.ToolIDs == nil {
		st.ToolIDs = make(map[int]string)
	}
	if st.ToolNames == nil {
		st.ToolNames = make(map[int]string)
	}
	if st.ToolArguments == nil {
		st.ToolArguments = make(map[int]*strings.Builder)
	}
	if st.TextByStepIndex == nil {
		st.TextByStepIndex = make(map[int]*strings.Builder)
	}
	if st.StoppedSteps == nil {
		st.StoppedSteps = make(map[int]bool)
	}
	if st.DeferredToolThoughtSig == nil {
		st.DeferredToolThoughtSig = make(map[int]string)
	}
	if st.ToolSignatureByStep == nil {
		st.ToolSignatureByStep = make(map[int]string)
	}
	if st.ToolOwnSignedSteps == nil {
		st.ToolOwnSignedSteps = make(map[int]bool)
	}
	if st.ToolHasEmptyObjectArgs == nil {
		st.ToolHasEmptyObjectArgs = make(map[int]bool)
	}
	if st.ToolCallIndexByStep == nil {
		st.ToolCallIndexByStep = make(map[int]int)
	}
}
