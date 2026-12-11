package common

import (
	"strings"

	"github.com/MoeForge/moego/ojson"
)

// HasAntigravityResponsePayload reports whether a chunk carries actual generated
// content or non-zero output token accounting. Presence alone is not enough: an
// envelope such as `{}`, `{"response":{}}`, `{"response":{"candidates":[]}}`, or
// a signature-only empty-text part with zero output tokens must not count as a
// started stream, otherwise a keepalive or zero-output event would be enough to
// finalize a stream that produced nothing.
func HasAntigravityResponsePayload(rawJSON []byte) bool {
	for _, path := range []string{"response.candidates", "candidates"} {
		if candidates := ojson.GetBytesNoCopy(rawJSON, path); candidates.IsArray() {
			for _, cand := range candidates.Array() {
				if !cand.IsObject() {
					continue
				}
				if _, ok := AntigravityCandidateTerminalFinishReason(cand); ok {
					return true
				}
				if hasAntigravityGroundingChunks(cand) {
					return true
				}
				if parts := cand.Get("content.parts"); parts.IsArray() {
					for _, part := range parts.Array() {
						if !part.IsObject() {
							continue
						}
						hasVisibleInlineData := !part.Get("thought").Bool() && hasAntigravityInlineData(part)
						text := part.Get("text")
						if (text.Type == ojson.String && text.String() != "") ||
							part.Get("functionCall").IsObject() || part.Get("function_call").IsObject() ||
							hasVisibleInlineData ||
							part.Get("fileData").IsObject() || part.Get("file_data").IsObject() ||
							part.Get("executableCode").IsObject() || part.Get("executable_code").IsObject() ||
							part.Get("codeExecutionResult").IsObject() || part.Get("code_execution_result").IsObject() {
							return true
						}
					}
				}
			}
		}
	}
	// FilterSSEUsageMetadata renames non-terminal usage to cpaUsageMetadata before
	// the translator sees it, so both camelCase and snake_case spellings must be accepted.
	for _, path := range []string{
		"response.usageMetadata", "response.usage_metadata",
		"response.cpaUsageMetadata", "response.cpa_usage_metadata",
		"usageMetadata", "usage_metadata",
		"cpaUsageMetadata", "cpa_usage_metadata",
	} {
		if usage := ojson.GetBytesNoCopy(rawJSON, path); usage.IsObject() {
			if usage.Get("candidatesTokenCount").Int() > 0 ||
				usage.Get("candidates_token_count").Int() > 0 ||
				usage.Get("thoughtsTokenCount").Int() > 0 ||
				usage.Get("thoughts_token_count").Int() > 0 {
				return true
			}
		}
	}
	return false
}

// AntigravityCandidateTerminalFinishReason extracts a terminal finishReason or
// snake_case finish_reason from a candidate object, ignoring empty,
// FINISH_REASON_UNSPECIFIED, "0"/numeric 0, and CONTINUATION markers.
func AntigravityCandidateTerminalFinishReason(cand ojson.Result) (string, bool) {
	if !cand.IsObject() {
		return "", false
	}
	for _, key := range []string{"finishReason", "finish_reason"} {
		fr := cand.Get(key)
		if !fr.Exists() || (fr.Type != ojson.String && fr.Type != ojson.Number) {
			continue
		}
		if fr.Type == ojson.Number {
			if fr.Float() != 0 {
				return strings.TrimSpace(fr.String()), true
			}
			continue
		}
		reason := strings.TrimSpace(fr.String())
		if reason == "" || reason == "0" ||
			strings.EqualFold(reason, "FINISH_REASON_UNSPECIFIED") ||
			strings.EqualFold(reason, "CONTINUATION") {
			continue
		}
		return strings.ToUpper(reason), true
	}
	return "", false
}

// AntigravityTerminalFinishReason extracts the first terminal finishReason or
// snake_case finish_reason from response.candidates or candidates.
func AntigravityTerminalFinishReason(rawJSON []byte) (string, bool) {
	for _, path := range []string{"response.candidates", "candidates"} {
		if candidates := ojson.GetBytesNoCopy(rawJSON, path); candidates.IsArray() {
			for _, cand := range candidates.Array() {
				if reason, ok := AntigravityCandidateTerminalFinishReason(cand); ok {
					return reason, true
				}
			}
		}
	}
	return "", false
}

func hasAntigravityGroundingChunks(cand ojson.Result) bool {
	for _, metaKey := range []string{"groundingMetadata", "grounding_metadata"} {
		gm := cand.Get(metaKey)
		if !gm.IsObject() {
			continue
		}
		for _, chunksKey := range []string{"groundingChunks", "grounding_chunks"} {
			if chunks := gm.Get(chunksKey); chunks.IsArray() && len(chunks.Array()) > 0 {
				return true
			}
		}
	}
	return false
}

func hasAntigravityInlineData(part ojson.Result) bool {
	for _, key := range []string{"inlineData", "inline_data"} {
		if inline := part.Get(key); inline.IsObject() {
			if data := inline.Get("data"); data.Type == ojson.String && data.String() != "" {
				return true
			}
		}
	}
	return false
}

// IsGeminiThoughtPart reports whether a Gemini part contains hidden model thought.
func IsGeminiThoughtPart(part ojson.Result) bool {
	return part.Get("thought").Bool()
}

// MergeAdjacentGeminiContents merges consecutive user Content turns.
// Mid-conversation system messages in Claude requests are downgraded to user
// reminder turns. When followed or preceded by other user turns or tool results,
// their parts are merged into a single user turn.
// Consecutive model turns are strictly kept unmerged to avoid shifting part
// indices and breaking cryptographic thought signatures and reasoning replay.
func MergeAdjacentGeminiContents(contents [][]byte) [][]byte {
	if len(contents) <= 1 {
		return contents
	}
	merged := make([][]byte, 0, len(contents))
	for _, content := range contents {
		if len(content) == 0 {
			continue
		}
		role := ojson.GetBytesNoCopy(content, "role").String()
		partsResult := ojson.GetBytesNoCopy(content, "parts")
		if !partsResult.IsArray() || len(partsResult.Array()) == 0 {
			continue
		}
		if len(merged) > 0 {
			lastIndex := len(merged) - 1
			lastJSON := merged[lastIndex]
			lastRole := ojson.GetBytesNoCopy(lastJSON, "role").String()
			if lastRole == "user" && role == "user" {
				lastParts := ojson.GetBytesNoCopy(lastJSON, "parts").Array()
				combinedParts := make([][]byte, 0, len(lastParts)+len(partsResult.Array()))
				for _, p := range lastParts {
					combinedParts = append(combinedParts, []byte(p.Raw))
				}
				for _, p := range partsResult.Array() {
					combinedParts = append(combinedParts, []byte(p.Raw))
				}
				combinedParts = ReorderGeminiUserParts(combinedParts)
				updated, err := ojson.SetRawBytes(lastJSON, "parts", JoinRawArray(combinedParts))
				if err == nil {
					merged[lastIndex] = updated
					continue
				}
			}
		}
		merged = append(merged, content)
	}
	return merged
}

// ContentHasGeminiFunctionCall reports whether a Gemini content turn contains any functionCall part.
func ContentHasGeminiFunctionCall(content []byte) bool {
	return GeminiPartsHaveFunctionCall(ojson.GetBytesNoCopy(content, "parts"))
}

// GeminiPartsHaveFunctionCall reports whether a parsed Gemini parts array contains any functionCall part
// without copying or re-parsing the enclosing content raw bytes.
func GeminiPartsHaveFunctionCall(parts ojson.Result) bool {
	if !parts.IsArray() {
		return false
	}
	hasFC := false
	parts.ForEach(func(_, part ojson.Result) bool {
		if GeminiPartFunctionCall(part).IsObject() {
			hasFC = true
			return false
		}
		return true
	})
	return hasFC
}

// ContentHasGeminiFunctionResponse reports whether a Gemini content turn contains any functionResponse part.
func ContentHasGeminiFunctionResponse(content []byte) bool {
	return GeminiPartsHaveFunctionResponse(ojson.GetBytesNoCopy(content, "parts"))
}

// GeminiPartsHaveFunctionResponse reports whether a parsed Gemini parts array contains any functionResponse part
// without copying or re-parsing the enclosing content raw bytes.
func GeminiPartsHaveFunctionResponse(parts ojson.Result) bool {
	if !parts.IsArray() {
		return false
	}
	hasFR := false
	parts.ForEach(func(_, part ojson.Result) bool {
		if GeminiPartFunctionResponse(part).IsObject() {
			hasFR = true
			return false
		}
		return true
	})
	return hasFR
}

// GeminiPartFunctionCall returns the functionCall or snake_case function_call object from a Gemini part.
func GeminiPartFunctionCall(part ojson.Result) ojson.Result {
	if !part.IsObject() {
		return ojson.Result{}
	}
	if fc := part.Get("functionCall"); fc.IsObject() {
		return fc
	}
	if fc := part.Get("function_call"); fc.IsObject() {
		return fc
	}
	return ojson.Result{}
}

// GeminiPartFunctionResponse returns the functionResponse or snake_case function_response object from a Gemini part.
func GeminiPartFunctionResponse(part ojson.Result) ojson.Result {
	if !part.IsObject() {
		return ojson.Result{}
	}
	if fr := part.Get("functionResponse"); fr.IsObject() {
		return fr
	}
	if fr := part.Get("function_response"); fr.IsObject() {
		return fr
	}
	return ojson.Result{}
}

// NormalizeGeminiTurnRole maps a Gemini content role to "user" or "assistant",
// inferring missing or unrecognized roles from functionCall/functionResponse parts
// or alternating from previousRole (matching Gemini ingress normalization).
func NormalizeGeminiTurnRole(rawRole string, parts ojson.Result, previousRole string) string {
	switch strings.ToLower(strings.TrimSpace(rawRole)) {
	case "model", "assistant":
		return "assistant"
	case "user", "function", "tool":
		return "user"
	default:
		if GeminiPartsHaveFunctionCall(parts) {
			return "assistant"
		}
		if GeminiPartsHaveFunctionResponse(parts) {
			return "user"
		}
		if previousRole == "user" {
			return "assistant"
		}
		return "user"
	}
}

// ReorderGeminiUserParts reorders parts within a Gemini user turn so that
// text parts (such as prompt text and system reminders) precede functionResponse
// parts. This resolves upstream provider validation failures (such as Google Cloud
// Vertex AI returning 400 "Requests ending with a model turn are not supported" when
// functionResponse is followed by text in the same turn).
func ReorderGeminiUserParts(parts [][]byte) [][]byte {
	hasFR := false
	hasTrailingText := false
	for _, p := range parts {
		isFR := ojson.GetBytesNoCopy(p, "functionResponse").Exists() || ojson.GetBytesNoCopy(p, "function_response").Exists()
		if isFR {
			hasFR = true
		} else if hasFR && ojson.GetBytesNoCopy(p, "text").Exists() {
			hasTrailingText = true
			break
		}
	}
	if !hasFR || !hasTrailingText {
		return parts
	}

	promptParts := make([][]byte, 0, len(parts))
	toolParts := make([][]byte, 0, len(parts))
	for _, p := range parts {
		if ojson.GetBytesNoCopy(p, "text").Exists() {
			promptParts = append(promptParts, p)
		} else {
			toolParts = append(toolParts, p)
		}
	}
	return append(promptParts, toolParts...)
}

type geminiAlignCallRef struct {
	id   string
	name string
}

// AlignGeminiFunctionResponses aligns functionResponse parts in a non-model turn
// to the order of the preceding model turn's functionCall parts while preserving
// the indices and relative order of any non-functionResponse parts. If a complete
// one-to-one match is unavailable or the responses are already aligned, the turn
// is left unchanged.
func AlignGeminiFunctionResponses(contents [][]byte) [][]byte {
	if len(contents) <= 1 {
		return contents
	}

	var pending []geminiAlignCallRef
	var out [][]byte
	for idx, content := range contents {
		if len(content) == 0 {
			pending = nil
			if out != nil {
				out[idx] = content
			}
			continue
		}
		role := strings.ToLower(strings.TrimSpace(ojson.GetBytesNoCopy(content, "role").String()))
		if role != "model" && len(pending) == 0 {
			if out != nil {
				out[idx] = content
			}
			continue
		}
		parts := ojson.GetBytesNoCopy(content, "parts")
		if !parts.IsArray() || !parts.Get("0").Exists() {
			pending = nil
			if out != nil {
				out[idx] = content
			}
			continue
		}

		if role == "model" {
			var calls []geminiAlignCallRef
			hasResponse := false
			parts.ForEach(func(_, part ojson.Result) bool {
				if GeminiPartFunctionResponse(part).Exists() {
					hasResponse = true
					return false
				}
				if fc := GeminiPartFunctionCall(part); fc.Exists() {
					calls = append(calls, geminiAlignCallRef{
						id:   fc.Get("id").String(),
						name: strings.TrimSpace(fc.Get("name").String()),
					})
				}
				return true
			})
			// Single-call turns can never be out of order; only track parallel call groups.
			if len(calls) > 1 && !hasResponse {
				pending = calls
			} else {
				pending = nil
			}
			if out != nil {
				out[idx] = content
			}
			continue
		}

		var responseIndices []int
		var responses []geminiAlignCallRef
		hasCall := false
		partIdx := 0
		parts.ForEach(func(_, part ojson.Result) bool {
			if GeminiPartFunctionCall(part).Exists() {
				hasCall = true
				return false
			}
			if fr := GeminiPartFunctionResponse(part); fr.Exists() {
				if responses == nil {
					responseIndices = make([]int, 0, len(pending))
					responses = make([]geminiAlignCallRef, 0, len(pending))
				}
				responseIndices = append(responseIndices, partIdx)
				responses = append(responses, geminiAlignCallRef{
					id:   fr.Get("id").String(),
					name: strings.TrimSpace(fr.Get("name").String()),
				})
			}
			partIdx++
			return true
		})

		if hasCall {
			pending = nil
			if out != nil {
				out[idx] = content
			}
			continue
		}
		if len(responses) == 0 {
			if out != nil {
				out[idx] = content
			}
			continue
		}

		if len(responses) == len(pending) {
			if order, changed := matchGeminiFunctionResponseOrder(responses, pending); changed {
				partList := parts.Array()
				orderedParts := make([][]byte, len(partList))
				for pIdx, part := range partList {
					orderedParts[pIdx] = []byte(part.Raw)
				}
				for slotIdx, srcResponseIdx := range order {
					orderedParts[responseIndices[slotIdx]] = []byte(partList[responseIndices[srcResponseIdx]].Raw)
				}
				contentDoc := ojson.NewDoc(content)
				if errSet := contentDoc.SetRawBytes("parts", JoinRawArray(orderedParts)); errSet == nil {
					if out == nil {
						out = make([][]byte, len(contents))
						copy(out[:idx], contents[:idx])
					}
					out[idx] = contentDoc.Bytes()
					pending = nil
					continue
				}
			}
		}

		pending = nil
		if out != nil {
			out[idx] = content
		}
	}

	if out == nil {
		return contents
	}
	return out
}

func matchGeminiFunctionResponseOrder(responses, pending []geminiAlignCallRef) ([]int, bool) {
	if len(responses) != len(pending) || len(responses) <= 1 {
		return nil, false
	}

	alreadyAligned := true
	for i, call := range pending {
		resp := responses[i]
		if call.id != "" {
			if resp.id != call.id || (call.name != "" && resp.name != "" && resp.name != call.name) {
				alreadyAligned = false
				break
			}
		} else if call.name != "" && resp.name != call.name {
			alreadyAligned = false
			break
		}
	}
	if alreadyAligned {
		return nil, false
	}

	used := make([]bool, len(responses))
	order := make([]int, len(pending))
	matched := make([]bool, len(pending))

	// First pass: prefer exact (id, name) matches.
	for slot, call := range pending {
		if call.id == "" || call.name == "" {
			continue
		}
		for respIdx, resp := range responses {
			if !used[respIdx] && resp.id == call.id && resp.name == call.name {
				used[respIdx] = true
				order[slot] = respIdx
				matched[slot] = true
				break
			}
		}
	}

	// Second pass: match remaining calls with non-empty id by id.
	for slot, call := range pending {
		if matched[slot] || call.id == "" {
			continue
		}
		for respIdx, resp := range responses {
			if !used[respIdx] && resp.id == call.id {
				used[respIdx] = true
				order[slot] = respIdx
				matched[slot] = true
				break
			}
		}
	}

	// Third pass: match remaining id-less calls by name.
	for slot, call := range pending {
		if matched[slot] || call.id != "" || call.name == "" {
			continue
		}
		for respIdx, resp := range responses {
			if !used[respIdx] && resp.name == call.name {
				used[respIdx] = true
				order[slot] = respIdx
				matched[slot] = true
				break
			}
		}
	}

	changed := false
	for slot := range pending {
		if !matched[slot] {
			return nil, false
		}
		if order[slot] != slot {
			changed = true
		}
	}
	return order, changed
}

// MergeAdjacentGeminiUserContents merges consecutive user Content turns,
// but leaves turns containing functionResponse unmerged to preserve tool-call/response boundaries.
func MergeAdjacentGeminiUserContents(contents [][]byte) [][]byte {
	if len(contents) <= 1 {
		return contents
	}
	merged := make([][]byte, 0, len(contents))
	pendingContents := make([][]byte, 0, len(contents))
	pendingParts := make([][]byte, 0, len(contents))
	flushPending := func() {
		if len(pendingContents) == 0 {
			return
		}
		if len(pendingContents) == 1 {
			merged = append(merged, pendingContents[0])
		} else if updated, errSet := ojson.SetRawBytes(pendingContents[0], "parts", JoinRawArray(pendingParts)); errSet == nil {
			merged = append(merged, updated)
		} else {
			merged = append(merged, pendingContents...)
		}
		pendingContents = pendingContents[:0]
		pendingParts = pendingParts[:0]
	}

	for _, content := range contents {
		if len(content) == 0 {
			continue
		}
		role := ojson.GetBytesNoCopy(content, "role").String()
		partsResult := ojson.GetBytesNoCopy(content, "parts")
		if !partsResult.IsArray() || partsResult.Raw == "[]" || !partsResult.Get("0").Exists() {
			continue
		}
		if role == "user" && !ContentHasGeminiFunctionResponse(content) {
			pendingContents = append(pendingContents, content)
			for _, part := range partsResult.Array() {
				pendingParts = append(pendingParts, []byte(part.Raw))
			}
			continue
		}
		flushPending()
		merged = append(merged, content)
	}
	flushPending()
	return merged
}

func isGeminiRole(content []byte, target string) bool {
	return strings.EqualFold(strings.TrimSpace(ojson.GetBytesNoCopy(content, "role").String()), target)
}

func isGeminiFunctionResponsePart(part ojson.Result) bool {
	return part.Get("functionResponse").IsObject() || part.Get("function_response").IsObject()
}

// SplitGeminiFunctionResponseTurns separates functionResponse parts from
// other user parts. Gemini/Antigravity requires a function response turn to
// immediately follow the model turn containing the corresponding call; text
// or reminders in the same user turn or intervening reminder turns can otherwise
// make the response appear orphaned to the upstream validator.
func SplitGeminiFunctionResponseTurns(contents [][]byte) [][]byte {
	if len(contents) == 0 {
		return contents
	}
	split := make([][]byte, 0, len(contents))
	splitHasFR := make([]bool, 0, len(contents))
	for _, content := range contents {
		if !isGeminiRole(content, "user") {
			split = append(split, content)
			splitHasFR = append(splitHasFR, false)
			continue
		}
		partsResult := ojson.GetBytesNoCopy(content, "parts")
		if !partsResult.IsArray() {
			split = append(split, content)
			splitHasFR = append(splitHasFR, false)
			continue
		}
		hasFRPart := false
		hasOtherPart := false
		partsResult.ForEach(func(_, part ojson.Result) bool {
			if isGeminiFunctionResponsePart(part) {
				hasFRPart = true
			} else {
				hasOtherPart = true
			}
			return !(hasFRPart && hasOtherPart)
		})
		if !hasFRPart || !hasOtherPart {
			split = append(split, content)
			splitHasFR = append(splitHasFR, hasFRPart)
			continue
		}
		parts := partsResult.Array()
		responseParts := make([][]byte, 0, len(parts))
		otherParts := make([][]byte, 0, len(parts))
		for _, part := range parts {
			if isGeminiFunctionResponsePart(part) {
				responseParts = append(responseParts, []byte(part.Raw))
			} else {
				otherParts = append(otherParts, []byte(part.Raw))
			}
		}
		responseDoc := ojson.NewDoc(content)
		responseErr := responseDoc.SetRawBytes("parts", JoinRawArray(responseParts))
		otherDoc := ojson.NewDoc(content)
		otherErr := otherDoc.SetRawBytes("parts", JoinRawArray(otherParts))
		if responseErr != nil || otherErr != nil {
			// Preserve the original turn if rebuilding either split turn fails.
			split = append(split, content)
			splitHasFR = append(splitHasFR, true)
			continue
		}
		split = append(split, responseDoc.Bytes(), otherDoc.Bytes())
		splitHasFR = append(splitHasFR, true, false)
	}

	// For any consecutive block of user turns immediately following a model turn
	// containing function calls, ensure that turns containing functionResponse
	// precede pure text/reminder turns. This guarantees that function responses
	// immediately follow the preceding model turn even when mid-session system
	// or developer reminders were inserted between the model and tool_result turns.
	out := make([][]byte, 0, len(split))
	n := len(split)
	for i := 0; i < n; {
		if !isGeminiRole(split[i], "user") {
			out = append(out, split[i])
			i++
			continue
		}
		precedingModelHasFC := len(out) > 0 &&
			isGeminiRole(out[len(out)-1], "model") &&
			ContentHasGeminiFunctionCall(out[len(out)-1])

		j := i
		hasFR := false
		for j < n && isGeminiRole(split[j], "user") {
			if splitHasFR[j] {
				hasFR = true
			}
			j++
		}
		userRun := split[i:j]
		if precedingModelHasFC && hasFR && len(userRun) > 1 {
			var combinedFRParts [][]byte
			otherTurns := make([][]byte, 0, len(userRun))
			for idx := i; idx < j; idx++ {
				turn := split[idx]
				if splitHasFR[idx] {
					turnParts := ojson.GetBytesNoCopy(turn, "parts").Array()
					for _, p := range turnParts {
						combinedFRParts = append(combinedFRParts, []byte(p.Raw))
					}
				} else {
					otherTurns = append(otherTurns, turn)
				}
			}
			if len(combinedFRParts) > 0 {
				frDoc := ojson.NewDocString(`{"role":"user","parts":[]}`)
				_ = frDoc.SetRawBytes("parts", JoinRawArray(combinedFRParts))
				out = append(out, frDoc.Bytes())
			}
			out = append(out, otherTurns...)
		} else {
			out = append(out, userRun...)
		}
		i = j
	}
	return out
}

// ContainsJSONRef reports whether value (recursively) contains a string-valued "$ref" property.
func ContainsJSONRef(value ojson.Result) bool {
	if !value.IsObject() && !value.IsArray() {
		return false
	}
	found := false
	value.ForEach(func(key, child ojson.Result) bool {
		if value.IsObject() && key.String() == "$ref" && child.Type == ojson.String {
			found = true
			return false
		}
		if ContainsJSONRef(child) {
			found = true
			return false
		}
		return true
	})
	return found
}

func isGeminiFunctionResponseObjectPath(path string) bool {
	return path == "response" || strings.HasSuffix(path, ".response")
}

// SetGeminiFunctionResponseResult sets the Gemini functionResponse result or response field.
// If the result contains a JSON Schema or OpenAPI "$ref" property with a string value, it is
// preserved as opaque JSON text. This prevents Gemini/Vertex AI from interpreting "$ref" as a
// reference to a media part in function_response.parts and rejecting the request with HTTP 400.
// If path points to "functionResponse.response" or "response", non-object values and stringified
// "$ref" payloads are placed under the ".result" child key to satisfy Gemini's requirement that
// "response" is a JSON object (google.protobuf.Struct).
func SetGeminiFunctionResponseResult(part []byte, path string, result ojson.Result) []byte {
	doc := ojson.NewDoc(part)
	SetGeminiFunctionResponseResultDoc(doc, path, result)
	return doc.Bytes()
}

// SetGeminiFunctionResponseRaw is a convenience wrapper around SetGeminiFunctionResponseResult
// for raw JSON strings.
func SetGeminiFunctionResponseRaw(part []byte, path string, rawJSON string) []byte {
	doc := ojson.NewDoc(part)
	SetGeminiFunctionResponseRawDoc(doc, path, rawJSON)
	return doc.Bytes()
}

// SetGeminiFunctionResponseResultDoc sets the Gemini functionResponse result or response field on doc.
func SetGeminiFunctionResponseResultDoc(doc *ojson.Doc, path string, result ojson.Result) {
	if doc == nil {
		return
	}
	objectPath := isGeminiFunctionResponseObjectPath(path)
	if !result.Exists() {
		if objectPath {
			_ = doc.SetRaw(path, `{}`)
			_ = doc.Set(path+".result", "")
			return
		}
		_ = doc.Set(path, "")
		return
	}
	if ContainsJSONRef(result) {
		targetPath := path
		if objectPath {
			_ = doc.SetRaw(path, `{}`)
			targetPath = path + ".result"
		}
		_ = doc.Set(targetPath, result.Raw)
		return
	}
	raw := strings.TrimSpace(result.Raw)
	if objectPath && !result.IsObject() {
		_ = doc.SetRaw(path, `{}`)
		if raw != "" && ojson.Valid(raw) {
			_ = doc.SetRaw(path+".result", raw)
		} else {
			_ = doc.Set(path+".result", result.String())
		}
		return
	}
	if objectPath && (raw == "" || !ojson.Valid(raw)) {
		_ = doc.SetRaw(path, `{}`)
		return
	}
	if raw != "" {
		_ = doc.SetRaw(path, raw)
		return
	}
	_ = doc.Set(path, result.String())
}

// SetGeminiFunctionResponseRawDoc is a convenience wrapper around SetGeminiFunctionResponseResultDoc
// for raw JSON strings.
func SetGeminiFunctionResponseRawDoc(doc *ojson.Doc, path string, rawJSON string) {
	if doc == nil {
		return
	}
	trimmed := strings.TrimSpace(rawJSON)
	if trimmed == "" {
		if isGeminiFunctionResponseObjectPath(path) {
			_ = doc.SetRaw(path, `{}`)
			_ = doc.Set(path+".result", "")
			return
		}
		_ = doc.Set(path, "")
		return
	}
	if isGeminiFunctionResponseObjectPath(path) && !ojson.Valid(trimmed) {
		_ = doc.SetRaw(path, `{}`)
		_ = doc.Set(path+".result", trimmed)
		return
	}
	SetGeminiFunctionResponseResultDoc(doc, path, ojson.Parse(trimmed))
}

func collectGeminiFunctionResponseMediaRefs(parts ojson.Result) map[string]struct{} {
	if !parts.IsArray() {
		return nil
	}
	var refs map[string]struct{}
	parts.ForEach(func(_, p ojson.Result) bool {
		for _, containerKey := range [4]string{"inlineData", "inline_data", "fileData", "file_data"} {
			container := p.Get(containerKey)
			if !container.IsObject() {
				continue
			}
			for _, nameKey := range [2]string{"displayName", "display_name"} {
				if name := container.Get(nameKey); name.Type == ojson.String && name.String() != "" {
					if refs == nil {
						refs = make(map[string]struct{})
					}
					refs[name.String()] = struct{}{}
				}
			}
		}
		return true
	})
	return refs
}

func containsUnmatchedJSONRef(value ojson.Result, mediaRefs map[string]struct{}) bool {
	if !value.IsObject() && !value.IsArray() {
		return false
	}
	found := false
	value.ForEach(func(key, child ojson.Result) bool {
		if value.IsObject() && key.String() == "$ref" && child.Type == ojson.String {
			if _, matched := mediaRefs[child.String()]; !matched {
				found = true
				return false
			}
			return true
		}
		if containsUnmatchedJSONRef(child, mediaRefs) {
			found = true
			return false
		}
		return true
	})
	return found
}

// NormalizeGeminiFunctionResponsePart ensures a native Gemini functionResponse part carries a valid
// JSON object in functionResponse.response while preserving all other fields on the part, including
// structured multimodal "$ref" links whose target matches a displayName in functionResponse.parts.
func NormalizeGeminiFunctionResponsePart(part ojson.Result) []byte {
	resp := part.Get("functionResponse.response")
	mediaRefs := collectGeminiFunctionResponseMediaRefs(part.Get("functionResponse.parts"))
	if resp.IsObject() && ojson.Valid(strings.TrimSpace(resp.Raw)) && !containsUnmatchedJSONRef(resp, mediaRefs) {
		return []byte(part.Raw)
	}
	partDoc := ojson.NewDoc([]byte(part.Raw))
	SetGeminiFunctionResponseResultDoc(partDoc, "functionResponse.response", resp)
	return partDoc.Bytes()
}

// SetGeminiFunctionCallArgsDoc writes a valid JSON object to path on doc for Gemini functionCall.args.
// Valid JSON-object strings are unwrapped; all other non-object or invalid inputs fall back to {}.
func SetGeminiFunctionCallArgsDoc(doc *ojson.Doc, path string, value ojson.Result) {
	if doc == nil {
		return
	}
	if value.IsObject() {
		raw := strings.TrimSpace(value.Raw)
		if ojson.Valid(raw) {
			_ = doc.SetRaw(path, raw)
			return
		}
	}
	if value.Type == ojson.String {
		raw := strings.TrimSpace(value.String())
		if raw != "" && ojson.Valid(raw) && ojson.Parse(raw).IsObject() {
			_ = doc.SetRaw(path, raw)
			return
		}
	}
	_ = doc.SetRaw(path, `{}`)
}

// NormalizeGeminiFunctionCallPart ensures a native Gemini functionCall part carries a valid JSON object
// in functionCall.args while preserving all other fields on the part.
func NormalizeGeminiFunctionCallPart(part ojson.Result) []byte {
	if args := part.Get("functionCall.args"); args.IsObject() && ojson.Valid(strings.TrimSpace(args.Raw)) {
		return []byte(part.Raw)
	}
	partDoc := ojson.NewDoc([]byte(part.Raw))
	SetGeminiFunctionCallArgsDoc(partDoc, "functionCall.args", part.Get("functionCall.args"))
	return partDoc.Bytes()
}
