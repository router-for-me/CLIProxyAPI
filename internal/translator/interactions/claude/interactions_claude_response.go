package claude

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

type interactionsToClaudeStreamState struct {
	ID                       string
	Model                    string
	Started                  bool
	ActiveBlock              bool
	ActiveBlockType          string
	BlockIndex               int
	SawToolCall              bool
	Completed                bool
	Stopped                  bool
	Done                     bool
	StepTypes                map[int]string
	ToolNames                map[int]string
	ToolIDs                  map[int]string
	ToolSignatures           map[int]string
	StreamedThoughtSigs      map[int]*strings.Builder
	StepStartThoughtSigs     map[int]string
	EmittedThoughtSignatures map[string]bool
	StreamedToolCallIDs      map[string]bool
	StreamedToolCallCount    int
	ToolIDPrefix             string
	LastStepIndex            int
	HasLastStepIndex         bool
	NextFallbackStepIndex    int
}

func ConvertInteractionsResponseToClaude(_ context.Context, modelName string, originalRequestRawJSON, requestRawJSON, rawJSON []byte, param *any) [][]byte {
	_ = originalRequestRawJSON
	_ = requestRawJSON
	if param == nil {
		var local any
		param = &local
	}
	if *param == nil {
		*param = &interactionsToClaudeStreamState{Model: modelName}
	}
	st := (*param).(*interactionsToClaudeStreamState)
	st.Model = firstNonEmpty(st.Model, modelName)
	st.ensureMaps()
	return convertInteractionsEventToClaude(modelName, rawJSON, st)
}

func ConvertInteractionsResponseToClaudeNonStream(_ context.Context, modelName string, originalRequestRawJSON, requestRawJSON, rawJSON []byte, _ *any) []byte {
	_ = originalRequestRawJSON
	_ = requestRawJSON
	root := util.ParseGJSONBytesNoCopy(rawJSON)
	interaction := root
	if nested := root.Get("interaction"); nested.Exists() {
		interaction = nested
	}
	outDoc := ojson.NewDocString(`{"id":"","type":"message","role":"assistant","model":"","content":[],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":0,"output_tokens":0}}`)
	_ = outDoc.Set("id", firstNonEmpty(interaction.Get("id").String(), root.Get("id").String(), fmt.Sprintf("msg_%d", time.Now().UnixNano())))
	_ = outDoc.Set("model", firstNonEmpty(interaction.Get("model").String(), modelName))
	steps := interaction.Get("steps")
	if !steps.Exists() {
		steps = root.Get("steps")
	}
	sawToolCall := false
	var contentBlocks [][]byte
	lastThinkingSig := ""
	toolFallbackPrefix := uuid.NewString()
	toolFallbackIndex := 0
	steps.ForEach(func(_, step ojson.Result) bool {
		switch step.Get("type").String() {
		case "thought":
			texts := interactionsThoughtTexts(step)
			signature := interactionsSignature(step)
			if signature != "" {
				lastThinkingSig = signature
			}
			if len(texts) == 0 && signature == "" {
				break
			}
			blockDoc := ojson.NewDocString(`{"type":"thinking","thinking":""}`)
			if len(texts) > 0 {
				_ = blockDoc.Set("thinking", strings.Join(texts, "\n"))
			}
			if signature != "" {
				_ = blockDoc.Set("signature", signature)
			}
			contentBlocks = append(contentBlocks, blockDoc.Bytes())
		case "function_call":
			sawToolCall = true
			stepSig := interactionsSignature(step)
			geminiSig := geminiInteractionsThoughtSignatureString(stepSig)
			if geminiSig != "" && lastThinkingSig != geminiSig {
				thinkDoc := ojson.NewDocString(`{"type":"thinking","thinking":""}`)
				_ = thinkDoc.Set("signature", geminiSig)
				contentBlocks = append(contentBlocks, thinkDoc.Bytes())
				lastThinkingSig = geminiSig
			}
			blockDoc := ojson.NewDocString(`{"type":"tool_use","id":"","name":"","input":{}}`)
			_ = blockDoc.Set("id", interactionsToolIDWithFallback(step, fmt.Sprintf("toolu_%s_%d", toolFallbackPrefix, toolFallbackIndex)))
			toolFallbackIndex++
			_ = blockDoc.Set("name", step.Get("name").String())
			if geminiSig == "" && stepSig != "" {
				_ = blockDoc.Set("signature", stepSig)
			}
			args := firstExisting(step, "arguments", "args")
			if args.Exists() && args.IsObject() {
				_ = blockDoc.SetRaw("input", args.Raw)
			}
			contentBlocks = append(contentBlocks, blockDoc.Bytes())
		default:
			lastThinkingSig = ""
			for _, text := range interactionsContentTexts(step.Get("content")) {
				blockDoc := ojson.NewDocString(`{"type":"text","text":""}`)
				_ = blockDoc.Set("text", text)
				contentBlocks = append(contentBlocks, blockDoc.Bytes())
			}
		}
		return true
	})
	if len(contentBlocks) > 0 {
		translatorcommon.SetRawArrayItemsDoc(outDoc, "content", contentBlocks)
	}
	_ = outDoc.Set("stop_reason", resolveInteractionsClaudeStopReason(root, interaction, sawToolCall))
	setClaudeUsageFromInteractionsDoc(outDoc, "usage", translatorcommon.InteractionsUsage(root))
	return outDoc.Bytes()
}

func ClaudeTokenCount(_ context.Context, count int64) []byte {
	return translatorcommon.ClaudeInputTokensJSON(count)
}

func convertInteractionsEventToClaude(modelName string, rawJSON []byte, st *interactionsToClaudeStreamState) [][]byte {
	payload := interactionsSSEPayload(rawJSON)
	if len(payload) == 0 {
		return nil
	}
	if bytes.Equal(bytes.TrimSpace(payload), []byte("[DONE]")) {
		return appendClaudeMessageStop(nil, st)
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
		return appendClaudeMessageStart(nil, st)
	case "step.start":
		return interactionsStepStartToClaude(modelName, root, st)
	case "step.delta":
		return interactionsStepDeltaToClaude(modelName, root, st)
	case "step.stop":
		return interactionsStepStopToClaude(root, st)
	case "interaction.completed", "finish":
		status := strings.ToLower(strings.TrimSpace(firstNonEmpty(
			root.Get("interaction.status").String(),
			root.Get("status").String(),
		)))
		if status == "failed" || status == "cancelled" {
			return appendClaudeError(nil, root, st)
		}
		out := appendClaudeMessageDelta(nil, root, st)
		return appendClaudeMessageStop(out, st)
	case "error", "response.failed", "interaction.failed":
		return appendClaudeError(nil, root, st)
	case "done":
		return appendClaudeMessageStop(nil, st)
	}
	return nil
}

func resolveClaudeInteractionsStepIndex(root ojson.Result, st *interactionsToClaudeStreamState, startNew bool) int {
	if idxNode := root.Get("index"); idxNode.Exists() {
		idx := int(idxNode.Int())
		if idx >= st.NextFallbackStepIndex {
			st.NextFallbackStepIndex = idx + 1
		}
		st.LastStepIndex = idx
		st.HasLastStepIndex = true
		return idx
	}
	if idxNode := root.Get("step.index"); idxNode.Exists() {
		idx := int(idxNode.Int())
		if idx >= st.NextFallbackStepIndex {
			st.NextFallbackStepIndex = idx + 1
		}
		st.LastStepIndex = idx
		st.HasLastStepIndex = true
		return idx
	}
	if !startNew && st.HasLastStepIndex {
		return st.LastStepIndex
	}
	idx := st.NextFallbackStepIndex
	st.NextFallbackStepIndex++
	st.LastStepIndex = idx
	st.HasLastStepIndex = true
	return idx
}

func (st *interactionsToClaudeStreamState) hasEmittedThoughtSignature(signature string) bool {
	if signature == "" {
		return false
	}
	if st.EmittedThoughtSignatures[signature] {
		return true
	}
	for _, buf := range st.StreamedThoughtSigs {
		if buf != nil && buf.String() == signature {
			return true
		}
	}
	return false
}

func appendClaudeThinkingSignature(out [][]byte, signature string, st *interactionsToClaudeStreamState) [][]byte {
	if signature == "" || st.hasEmittedThoughtSignature(signature) {
		return out
	}
	out = appendClaudeMessageStart(out, st)
	out = ensureClaudeContentBlock(out, "thinking", st)
	st.EmittedThoughtSignatures[signature] = true
	return appendClaudeContentDelta(out, "signature_delta", "signature", signature, st)
}

func interactionsStepStartToClaude(modelName string, root ojson.Result, st *interactionsToClaudeStreamState) [][]byte {
	index := resolveClaudeInteractionsStepIndex(root, st, true)
	step := root.Get("step")
	stepType := step.Get("type").String()
	st.StepTypes[index] = strings.Clone(stepType)
	switch stepType {
	case "function_call":
		out := appendClaudeMessageStart(nil, st)
		stepSig := interactionsSignature(step)
		geminiSig := geminiInteractionsThoughtSignatureString(stepSig)
		if geminiSig != "" {
			st.StepStartThoughtSigs[index] = strings.Clone(geminiSig)
			out = appendClaudeThinkingSignature(out, geminiSig, st)
			st.ToolSignatures[index] = ""
		} else {
			st.ToolSignatures[index] = strings.Clone(stepSig)
		}
		out = appendClaudeContentBlockStop(out, st)
		st.SawToolCall = true
		st.ToolNames[index] = strings.Clone(step.Get("name").String())
		st.ToolIDs[index] = strings.Clone(interactionsToolIDWithFallback(step, st.toolFallbackID(index)))
		if rawCallID := firstNonEmpty(step.Get("call_id").String(), step.Get("id").String(), step.Get("tool_use_id").String()); rawCallID != "" {
			st.StreamedToolCallIDs[rawCallID] = true
		}
		st.StreamedToolCallCount++
		out = appendClaudeToolBlockStart(out, index, st)
		args := firstExisting(step, "arguments", "args")
		if !args.Exists() {
			return out
		}
		arguments := args.Raw
		if args.Type == ojson.String {
			arguments = args.String()
		}
		if strings.TrimSpace(arguments) == "" || (args.IsObject() && len(args.Map()) == 0) {
			return out
		}
		return appendClaudeContentDelta(out, "input_json_delta", "partial_json", arguments, st)
	case "thought":
		out := appendClaudeMessageStart(nil, st)
		out = appendClaudeContentBlockStop(out, st)
		out = appendClaudeContentBlockStart(out, "thinking", st)
		for _, text := range interactionsThoughtTexts(step) {
			out = appendClaudeContentDelta(out, "thinking_delta", "thinking", text, st)
		}
		if sig := interactionsSignature(step); sig != "" {
			st.StepStartThoughtSigs[index] = strings.Clone(sig)
			out = appendClaudeThinkingSignature(out, sig, st)
		}
		return out
	case "model_output", "text":
		out := appendClaudeMessageStart(nil, st)
		out = appendClaudeContentBlockStop(out, st)
		return appendClaudeContentBlockStart(out, "text", st)
	default:
		_ = modelName
		return appendClaudeContentBlockStop(nil, st)
	}
}

func interactionsStepStopToClaude(root ojson.Result, st *interactionsToClaudeStreamState) [][]byte {
	index := resolveClaudeInteractionsStepIndex(root, st, false)
	step := root.Get("step")
	var out [][]byte
	if step.Exists() {
		stepType := firstNonEmpty(step.Get("type").String(), st.StepTypes[index])
		if sig := interactionsSignature(step); sig != "" && !st.hasEmittedThoughtSignature(sig) {
			if stepType == "thought" || (st.ActiveBlock && st.ActiveBlockType == "thinking") || geminiInteractionsThoughtSignatureString(sig) != "" {
				out = appendClaudeThinkingSignature(out, sig, st)
			}
		}
	}
	return appendClaudeContentBlockStop(out, st)
}

func interactionsStepDeltaToClaude(modelName string, root ojson.Result, st *interactionsToClaudeStreamState) [][]byte {
	index := resolveClaudeInteractionsStepIndex(root, st, false)
	delta := root.Get("delta")
	switch delta.Get("type").String() {
	case "thought_summary":
		if st.StepTypes[index] == "" {
			st.StepTypes[index] = "thought"
		}
		out := appendClaudeMessageStart(nil, st)
		out = ensureClaudeContentBlock(out, "thinking", st)
		text := firstNonEmpty(delta.Get("content.text").String(), delta.Get("text").String())
		return appendClaudeContentDelta(out, "thinking_delta", "thinking", text, st)
	case "thought_signature":
		signature := interactionsSignature(delta)
		if signature == "" {
			return nil
		}
		if st.StepStartThoughtSigs[index] == signature && st.StreamedThoughtSigs[index] == nil {
			return nil
		}
		if st.StreamedThoughtSigs[index] == nil {
			st.StreamedThoughtSigs[index] = &strings.Builder{}
		}
		st.StreamedThoughtSigs[index].WriteString(signature)
		out := appendClaudeMessageStart(nil, st)
		out = ensureClaudeContentBlock(out, "thinking", st)
		return appendClaudeContentDelta(out, "signature_delta", "signature", signature, st)
	case "arguments_delta":
		out := appendClaudeMessageStart(nil, st)
		if !st.ActiveBlock || st.ActiveBlockType != "tool_use" {
			out = appendClaudeContentBlockStop(out, st)
			if st.ToolNames[index] == "" {
				st.ToolNames[index] = strings.Clone(root.Get("step.name").String())
			}
			if st.ToolIDs[index] == "" {
				st.ToolIDs[index] = st.toolFallbackID(index)
			}
			st.SawToolCall = true
			st.StreamedToolCallCount++
			out = appendClaudeToolBlockStart(out, index, st)
		}
		return appendClaudeContentDelta(out, "input_json_delta", "partial_json", delta.Get("arguments").String(), st)
	default:
		_ = modelName
		text := delta.Get("text").String()
		if text == "" {
			return nil
		}
		out := appendClaudeMessageStart(nil, st)
		out = ensureClaudeContentBlock(out, "text", st)
		return appendClaudeContentDelta(out, "text_delta", "text", text, st)
	}
}

func appendClaudeMessageStart(out [][]byte, st *interactionsToClaudeStreamState) [][]byte {
	if st.Started {
		return out
	}
	msgDoc := ojson.NewDocString(`{"type":"message_start","message":{"id":"","type":"message","role":"assistant","content":[],"model":"","stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":0,"output_tokens":0}}}`)
	_ = msgDoc.Set("message.id", firstNonEmpty(st.ID, fmt.Sprintf("msg_%d", time.Now().UnixNano())))
	_ = msgDoc.Set("message.model", st.Model)
	st.Started = true
	return append(out, translatorcommon.AppendSSEEventBytes(nil, "message_start", msgDoc.Bytes(), 3))
}

func appendClaudeContentBlockStart(out [][]byte, blockType string, st *interactionsToClaudeStreamState) [][]byte {
	if st.ActiveBlock && st.ActiveBlockType == blockType {
		return out
	}
	out = appendClaudeContentBlockStop(out, st)
	var block []byte
	if blockType == "thinking" {
		block = []byte(`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`)
	} else {
		block = []byte(`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
	}
	block, _ = ojson.SetBytes(block, "index", st.BlockIndex)
	st.ActiveBlock = true
	st.ActiveBlockType = blockType
	return append(out, translatorcommon.AppendSSEEventBytes(nil, "content_block_start", block, 3))
}

func appendClaudeToolBlockStart(out [][]byte, stepIndex int, st *interactionsToClaudeStreamState) [][]byte {
	out = appendClaudeContentBlockStop(out, st)
	blockDoc := ojson.NewDocString(`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"","name":"","input":{}}}`)
	_ = blockDoc.Set("index", st.BlockIndex)
	_ = blockDoc.Set("content_block.id", firstNonEmpty(st.ToolIDs[stepIndex], fmt.Sprintf("toolu_%d", stepIndex)))
	_ = blockDoc.Set("content_block.name", st.ToolNames[stepIndex])
	if signature := st.ToolSignatures[stepIndex]; signature != "" {
		_ = blockDoc.Set("content_block.signature", signature)
	}
	st.ActiveBlock = true
	st.ActiveBlockType = "tool_use"
	return append(out, translatorcommon.AppendSSEEventBytes(nil, "content_block_start", blockDoc.Bytes(), 3))
}

func ensureClaudeContentBlock(out [][]byte, blockType string, st *interactionsToClaudeStreamState) [][]byte {
	if st.ActiveBlock && st.ActiveBlockType == blockType {
		return out
	}
	return appendClaudeContentBlockStart(out, blockType, st)
}

func appendClaudeContentDelta(out [][]byte, deltaType, field, value string, st *interactionsToClaudeStreamState) [][]byte {
	if value == "" && deltaType != "input_json_delta" {
		return out
	}
	deltaDoc := ojson.NewDocString(`{"type":"content_block_delta","index":0,"delta":{"type":""}}`)
	_ = deltaDoc.Set("index", st.BlockIndex)
	_ = deltaDoc.Set("delta.type", deltaType)
	_ = deltaDoc.Set("delta."+field, value)
	return append(out, translatorcommon.AppendSSEEventBytes(nil, "content_block_delta", deltaDoc.Bytes(), 3))
}

func appendClaudeContentBlockStop(out [][]byte, st *interactionsToClaudeStreamState) [][]byte {
	if !st.ActiveBlock {
		return out
	}
	stop := []byte(`{"type":"content_block_stop","index":0}`)
	stop, _ = ojson.SetBytes(stop, "index", st.BlockIndex)
	out = append(out, translatorcommon.AppendSSEEventBytes(nil, "content_block_stop", stop, 3))
	st.ActiveBlock = false
	st.ActiveBlockType = ""
	st.BlockIndex++
	return out
}

func appendClaudeCompletedSteps(out [][]byte, root ojson.Result, st *interactionsToClaudeStreamState) [][]byte {
	steps := firstExisting(root, "interaction.steps", "steps")
	if !steps.IsArray() {
		return out
	}
	completedToolOrdinal := 0
	steps.ForEach(func(_, step ojson.Result) bool {
		switch step.Get("type").String() {
		case "thought":
			sig := interactionsSignature(step)
			if sig == "" || st.hasEmittedThoughtSignature(sig) {
				return true
			}
			out = appendClaudeContentBlockStop(out, st)
			out = appendClaudeContentBlockStart(out, "thinking", st)
			if texts := interactionsThoughtTexts(step); len(texts) > 0 {
				out = appendClaudeContentDelta(out, "thinking_delta", "thinking", strings.Join(texts, "\n"), st)
			}
			st.EmittedThoughtSignatures[sig] = true
			out = appendClaudeContentDelta(out, "signature_delta", "signature", sig, st)
			out = appendClaudeContentBlockStop(out, st)
		case "function_call":
			stepSig := interactionsSignature(step)
			geminiSig := geminiInteractionsThoughtSignatureString(stepSig)
			if geminiSig != "" && !st.hasEmittedThoughtSignature(geminiSig) {
				out = appendClaudeContentBlockStop(out, st)
				out = appendClaudeThinkingSignature(out, geminiSig, st)
				out = appendClaudeContentBlockStop(out, st)
			}
			rawCallID := firstNonEmpty(step.Get("call_id").String(), step.Get("id").String(), step.Get("tool_use_id").String())
			alreadyStreamed := (rawCallID != "" && st.StreamedToolCallIDs[rawCallID]) ||
				(rawCallID == "" && completedToolOrdinal < st.StreamedToolCallCount)
			completedToolOrdinal++
			if alreadyStreamed {
				return true
			}
			// Emit a function_call that appeared only in the terminal snapshot without step.start.
			stepIdx := st.NextFallbackStepIndex
			st.NextFallbackStepIndex++
			st.SawToolCall = true
			st.ToolNames[stepIdx] = strings.Clone(step.Get("name").String())
			st.ToolIDs[stepIdx] = strings.Clone(interactionsToolIDWithFallback(step, st.toolFallbackID(stepIdx)))
			if geminiSig == "" && stepSig != "" {
				st.ToolSignatures[stepIdx] = strings.Clone(stepSig)
			}
			if rawCallID != "" {
				st.StreamedToolCallIDs[rawCallID] = true
			}
			st.StreamedToolCallCount++
			out = appendClaudeToolBlockStart(out, stepIdx, st)
			args := firstExisting(step, "arguments", "args")
			if args.Exists() {
				arguments := args.Raw
				if args.Type == ojson.String {
					arguments = args.String()
				}
				if strings.TrimSpace(arguments) != "" && !(args.IsObject() && len(args.Map()) == 0) {
					out = appendClaudeContentDelta(out, "input_json_delta", "partial_json", arguments, st)
				}
			}
			out = appendClaudeContentBlockStop(out, st)
		}
		return true
	})
	return out
}

func appendClaudeMessageDelta(out [][]byte, root ojson.Result, st *interactionsToClaudeStreamState) [][]byte {
	if st.Completed {
		return out
	}
	out = appendClaudeMessageStart(out, st)
	out = appendClaudeCompletedSteps(out, root, st)
	out = appendClaudeContentBlockStop(out, st)
	payloadDoc := ojson.NewDocString(`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"input_tokens":0,"output_tokens":0}}`)
	interaction := root.Get("interaction")
	_ = payloadDoc.Set("delta.stop_reason", resolveInteractionsClaudeStopReason(root, interaction, st.SawToolCall))
	setClaudeUsageFromInteractionsDoc(payloadDoc, "usage", translatorcommon.InteractionsUsage(root))
	out = append(out, translatorcommon.AppendSSEEventBytes(nil, "message_delta", payloadDoc.Bytes(), 3))
	st.Completed = true
	return out
}

func resolveInteractionsClaudeStopReason(root, interaction ojson.Result, sawToolCall bool) string {
	finishReason := strings.ToLower(strings.TrimSpace(firstNonEmpty(
		interaction.Get("finish_reason").String(),
		root.Get("finish_reason").String(),
	)))
	switch finishReason {
	case "content_filter", "safety", "recitation", "prohibited_content", "spii", "blocklist", "image_safety", "image_prohibited_content", "malformed_response", "refusal":
		return "refusal"
	case "length", "max_tokens", "max_output_tokens":
		return "max_tokens"
	}
	status := strings.ToLower(strings.TrimSpace(firstNonEmpty(
		interaction.Get("status").String(),
		root.Get("status").String(),
	)))
	if status == "incomplete" {
		return "max_tokens"
	}
	if sawToolCall {
		return "tool_use"
	}
	return "end_turn"
}

func appendClaudeMessageStop(out [][]byte, st *interactionsToClaudeStreamState) [][]byte {
	if st.Done {
		return out
	}
	out = appendClaudeContentBlockStop(out, st)
	if !st.Completed {
		out = appendClaudeMessageDelta(out, ojson.Result{}, st)
	}
	if !st.Stopped {
		out = append(out, translatorcommon.AppendSSEEventString(nil, "message_stop", `{"type":"message_stop"}`, 3))
		st.Stopped = true
	}
	st.Done = true
	return out
}

func appendClaudeError(out [][]byte, root ojson.Result, st *interactionsToClaudeStreamState) [][]byte {
	out = appendClaudeContentBlockStop(out, st)
	errNode := root.Get("error")
	if !errNode.Exists() {
		errNode = root.Get("interaction.error")
	}
	if !errNode.Exists() {
		errNode = root.Get("interaction.errors.0")
	}
	if !errNode.Exists() {
		errNode = root.Get("errors.0")
	}
	msg := strings.TrimSpace(errNode.Get("message").String())
	if msg == "" {
		status := strings.ToLower(strings.TrimSpace(firstNonEmpty(
			root.Get("interaction.status").String(),
			root.Get("status").String(),
		)))
		switch status {
		case "cancelled":
			msg = "interaction cancelled"
		case "failed":
			msg = "interaction failed"
		default:
			msg = "upstream error occurred"
		}
	}
	errType := resolveInteractionsClaudeErrorType(errNode)
	payloadDoc := ojson.NewDocString(`{"type":"error","error":{"type":"","message":""}}`)
	_ = payloadDoc.Set("error.type", errType)
	_ = payloadDoc.Set("error.message", msg)
	st.Done = true
	return append(out, translatorcommon.AppendSSEEventBytes(nil, "error", payloadDoc.Bytes(), 3))
}

func resolveInteractionsClaudeErrorType(errNode ojson.Result) string {
	if errType := strings.TrimSpace(errNode.Get("type").String()); errType != "" {
		return errType
	}
	switch strings.ToLower(strings.TrimSpace(errNode.Get("code").String())) {
	case "invalid_request", "invalid_request_error", "invalid_argument", "failed_precondition", "out_of_range", "3", "9", "11", "400":
		return "invalid_request_error"
	case "unauthenticated", "authentication_error", "16", "401":
		return "authentication_error"
	case "billing_error", "402":
		return "billing_error"
	case "permission_denied", "permission_error", "7", "403":
		return "permission_error"
	case "not_found", "not_found_error", "5", "404":
		return "not_found_error"
	case "conflict", "conflict_error", "aborted", "already_exists", "6", "10", "409":
		return "conflict_error"
	case "rate_limit_exceeded", "rate_limit_error", "resource_exhausted", "too_many_requests", "8", "429":
		return "rate_limit_error"
	case "deadline_exceeded", "timeout", "timeout_error", "4", "408", "504":
		return "timeout_error"
	case "unavailable", "overloaded", "overloaded_error", "14", "503", "529":
		return "overloaded_error"
	default:
		return "api_error"
	}
}

func setClaudeUsageFromInteractionsDoc(doc *ojson.Doc, path string, usage ojson.Result) {
	if !usage.Exists() {
		return
	}
	outputTokens, hasOutput := translatorcommon.InteractionsOutputTokens(usage)
	cachedTokens, hasCached := firstUsageInt(usage, "cache_read_input_tokens", "cache_read_tokens", "cached_tokens", "total_cached_tokens")
	cacheWriteTokens, hasCacheWrite := firstUsageInt(usage, "cache_creation_input_tokens", "cache_creation_tokens", "cache_write_tokens")

	totalCache := int64(0)
	if hasCached && cachedTokens > 0 {
		totalCache += cachedTokens
	}
	if hasCacheWrite && cacheWriteTokens > 0 {
		totalCache += cacheWriteTokens
	}

	hasInput := false
	var inputTokens int64

	// Preserve explicit uncached input_tokens semantics (including Claude -> Interactions round-trips);
	// subtract cache tokens only from inclusive total_input_tokens / prompt_tokens counts.
	if inNode := usage.Get("input_tokens"); inNode.Exists() {
		hasInput = true
		inputTokens = inNode.Int()
	} else if totalVal, ok := firstUsageInt(usage, "total_input_tokens", "prompt_tokens"); ok {
		hasInput = true
		if totalVal >= totalCache {
			inputTokens = totalVal - totalCache
		} else {
			inputTokens = 0
		}
	}

	if hasInput {
		_ = doc.Set(path+".input_tokens", inputTokens)
	}
	if hasOutput {
		_ = doc.Set(path+".output_tokens", outputTokens)
	}
	if hasCached && cachedTokens > 0 {
		_ = doc.Set(path+".cache_read_input_tokens", cachedTokens)
	}
	if hasCacheWrite && cacheWriteTokens > 0 {
		_ = doc.Set(path+".cache_creation_input_tokens", cacheWriteTokens)
	}
}

func interactionsSSEPayload(rawJSON []byte) []byte {
	trimmed := bytes.TrimSpace(rawJSON)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("[DONE]")) {
		return trimmed
	}
	if bytes.HasPrefix(trimmed, []byte("data:")) && !bytes.ContainsRune(trimmed, '\n') {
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

func interactionsThoughtTexts(step ojson.Result) []string {
	texts := interactionsContentTexts(step.Get("summary"))
	if len(texts) == 0 {
		texts = interactionsContentTexts(step.Get("content"))
	}
	if len(texts) == 0 {
		if text := step.Get("text"); text.Type == ojson.String && text.String() != "" {
			texts = []string{text.String()}
		}
	}
	return texts
}

func interactionsContentTexts(content ojson.Result) []string {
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

func interactionsToolIDWithFallback(root ojson.Result, fallback string) string {
	return firstNonEmpty(root.Get("call_id").String(), root.Get("id").String(), root.Get("tool_use_id").String(), fallback)
}

func (st *interactionsToClaudeStreamState) toolFallbackID(stepIdx int) string {
	if st.ToolIDPrefix == "" {
		st.ToolIDPrefix = uuid.NewString()
	}
	return fmt.Sprintf("toolu_%s_%d", st.ToolIDPrefix, stepIdx)
}

func interactionsSignature(root ojson.Result) string {
	return firstNonEmpty(
		root.Get("signature").String(),
		root.Get("thought_signature").String(),
		root.Get("thoughtSignature").String(),
		root.Get("extra_content.google.thought_signature").String(),
	)
}

func firstExisting(root ojson.Result, paths ...string) ojson.Result {
	for _, path := range paths {
		if value := root.Get(path); value.Exists() {
			return value
		}
	}
	return ojson.Result{}
}

func firstUsageInt(root ojson.Result, paths ...string) (int64, bool) {
	for _, path := range paths {
		if value := root.Get(path); value.Exists() {
			return value.Int(), true
		}
	}
	return 0, false
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func (st *interactionsToClaudeStreamState) ensureMaps() {
	if st.StepTypes == nil {
		st.StepTypes = make(map[int]string)
	}
	if st.ToolNames == nil {
		st.ToolNames = make(map[int]string)
	}
	if st.ToolIDs == nil {
		st.ToolIDs = make(map[int]string)
	}
	if st.ToolSignatures == nil {
		st.ToolSignatures = make(map[int]string)
	}
	if st.StreamedThoughtSigs == nil {
		st.StreamedThoughtSigs = make(map[int]*strings.Builder)
	}
	if st.StepStartThoughtSigs == nil {
		st.StepStartThoughtSigs = make(map[int]string)
	}
	if st.EmittedThoughtSignatures == nil {
		st.EmittedThoughtSignatures = make(map[string]bool)
	}
	if st.StreamedToolCallIDs == nil {
		st.StreamedToolCallIDs = make(map[string]bool)
	}
}
