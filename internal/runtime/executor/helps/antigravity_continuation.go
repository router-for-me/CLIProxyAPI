package helps

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const (
	// AntigravityMaxContinuationLegs caps multi-leg continuationToken resumption
	// matching native Hub openCCPAContinuationStream (0x20 = 32 legs).
	AntigravityMaxContinuationLegs = 32
	// AntigravityMaxContinuationRetriesPerLeg caps same-auth retries for transient
	// errors during a continuation leg.
	AntigravityMaxContinuationRetriesPerLeg = 3
	// AntigravityContinuationInitialBackoff is the initial exponential backoff delay
	// (100ms, 200ms, 400ms) for continuation leg retries.
	AntigravityContinuationInitialBackoff = 100 * time.Millisecond
)

// AntigravityContinuationRetryBackoff computes the exponential backoff delay
// (100ms, 200ms, 400ms) for a 0-indexed continuation leg retry attempt, honoring
// a smaller non-negative upstream retryAfter hint when present.
func AntigravityContinuationRetryBackoff(attempt int, retryAfter *time.Duration) time.Duration {
	if attempt < 0 {
		attempt = 0
	}
	backoff := AntigravityContinuationInitialBackoff << attempt
	if retryAfter != nil && *retryAfter >= 0 && *retryAfter < backoff {
		return *retryAfter
	}
	return backoff
}

// IsNonTerminalAntigravityFinishReason reports whether reason indicates a
// non-terminal continuation boundary (finishReason == "CONTINUATION") rather
// than turn completion.
func IsNonTerminalAntigravityFinishReason(reason string) bool {
	return strings.EqualFold(strings.TrimSpace(reason), "CONTINUATION")
}

// HasAntigravityContinuationTokenDoc reports whether doc carries a non-empty
// continuationToken in either nested v1internal or flat request form.
func HasAntigravityContinuationTokenDoc(doc *ojson.Doc) bool {
	if doc == nil {
		return false
	}
	for _, path := range []string{
		"request.continuationToken",
		"request.continuation_token",
		"continuationToken",
		"continuation_token",
	} {
		val := doc.Get(path)
		if val.Type == ojson.String && strings.TrimSpace(val.String()) != "" {
			return true
		}
	}
	return false
}

// HasAntigravityContinuationTokenBytes reports whether raw JSON carries a
// non-empty continuationToken in either nested v1internal or flat request form.
func HasAntigravityContinuationTokenBytes(raw []byte) bool {
	if len(raw) == 0 || !bytes.Contains(raw, []byte("continuation")) {
		return false
	}
	for _, path := range []string{
		"request.continuationToken",
		"request.continuation_token",
		"continuationToken",
		"continuation_token",
	} {
		val := ojson.GetBytesNoCopy(raw, path)
		if val.Type == ojson.String && strings.TrimSpace(val.String()) != "" {
			return true
		}
	}
	return false
}

// ExtractAntigravityContinuationToken inspects both top-level candidates.0 and
// nested response.candidates.0 for finishReason=="CONTINUATION" and
// continuationToken. When finishReason is CONTINUATION, isContinuation is true
// alongside any extracted token.
func ExtractAntigravityContinuationToken(payload []byte) (token string, isContinuation bool) {
	if len(payload) == 0 {
		return "", false
	}
	jsonBytes := JSONPayload(payload)
	if len(jsonBytes) == 0 {
		trimmed := bytes.TrimSpace(payload)
		if len(trimmed) > 0 && trimmed[0] == '{' {
			jsonBytes = trimmed
		} else {
			return "", false
		}
	}
	if !ojson.ValidBytes(jsonBytes) {
		return "", false
	}
	root := util.ParseGJSONBytesNoCopy(jsonBytes)

	var finishReason string
	var tok string
	for _, prefix := range []string{"response.candidates.0", "candidates.0"} {
		cand := root.Get(prefix)
		if !cand.IsObject() {
			continue
		}
		if finishReason == "" {
			if fr := strings.TrimSpace(cand.Get("finishReason").String()); fr != "" {
				finishReason = fr
			}
		}
		if tok == "" {
			if ct := strings.TrimSpace(cand.Get("continuationToken").String()); ct != "" {
				tok = ct
			} else if ctSnake := strings.TrimSpace(cand.Get("continuation_token").String()); ctSnake != "" {
				tok = ctSnake
			}
		}
	}

	if IsNonTerminalAntigravityFinishReason(finishReason) {
		return strings.Clone(tok), true
	}
	if finishReason != "" {
		return "", false
	}
	if tok != "" {
		return strings.Clone(tok), false
	}
	return "", false
}

// BuildAntigravityContinuationDoc clones baseDoc via *ojson.Doc, preserves
// envelope fields (project, model, requestId, userAgent, requestType,
// enabledCreditTypes, request.labels, request.sessionId, request.toolConfig,
// etc.), explicitly deletes the exact 5 fields omitted by native Hub on leg 2+
// (contents, tools, systemInstruction, generationConfig, continuationToken,
// including snake_case variants), and sets continuationToken to token.
func BuildAntigravityContinuationDoc(baseDoc *ojson.Doc, token string) *ojson.Doc {
	var raw []byte
	if baseDoc != nil {
		raw = baseDoc.Bytes()
	}
	if len(raw) == 0 || !ojson.ValidBytes(raw) {
		raw = []byte(`{}`)
	}
	doc := ojson.NewDoc(raw)

	prefix := ""
	if doc.Get("request").IsObject() {
		prefix = "request."
	}

	// Explicitly delete the exact 5 fields (and snake_case spellings) omitted on continuation legs.
	for _, field := range []string{
		"contents",
		"tools",
		"systemInstruction",
		"system_instruction",
		"generationConfig",
		"generation_config",
		"continuationToken",
		"continuation_token",
	} {
		_ = doc.Delete(prefix + field)
	}
	if trimmed := strings.TrimSpace(token); trimmed != "" {
		_ = doc.Set(prefix+"continuationToken", trimmed)
	}
	return doc
}

// StripAntigravityIntermediateContinuationPayload removes non-terminal
// finishReason=="CONTINUATION" and continuationToken from an intermediate leg
// frame before forwarding to non-native downstream translators so they do not
// prematurely emit finish_reason or message_stop mid-continuation.
func StripAntigravityIntermediateContinuationPayload(payload []byte) []byte {
	if len(payload) == 0 || !ojson.ValidBytes(payload) {
		return payload
	}
	if !bytes.Contains(payload, []byte("CONTINUATION")) &&
		!bytes.Contains(payload, []byte("continuation")) &&
		!bytes.Contains(payload, []byte("continuationToken")) &&
		!bytes.Contains(payload, []byte("continuation_token")) {
		return payload
	}
	root := util.ParseGJSONBytesNoCopy(payload)
	needsEdit := false
	for _, prefix := range []string{"response.candidates.0", "candidates.0"} {
		cand := root.Get(prefix)
		if !cand.IsObject() {
			continue
		}
		if IsNonTerminalAntigravityFinishReason(cand.Get("finishReason").String()) ||
			cand.Get("continuationToken").Exists() ||
			cand.Get("continuation_token").Exists() {
			needsEdit = true
			break
		}
	}
	if !needsEdit {
		return payload
	}

	doc := ojson.NewDoc(payload)
	for _, prefix := range []string{"response.candidates.0", "candidates.0"} {
		if !doc.Get(prefix).IsObject() {
			continue
		}
		if IsNonTerminalAntigravityFinishReason(doc.Get(prefix + ".finishReason").String()) {
			_ = doc.Delete(prefix + ".finishReason")
		}
		_ = doc.Delete(prefix + ".continuationToken")
		_ = doc.Delete(prefix + ".continuation_token")
	}
	return doc.Bytes()
}

// AntigravityContinuationFrameHasContent reports whether a stripped
// continuation payload carries any candidate parts, grounding metadata, or
// prompt block metadata that must still be forwarded downstream.
func AntigravityContinuationFrameHasContent(payload []byte) bool {
	if len(payload) == 0 || !ojson.ValidBytes(payload) {
		return false
	}
	insp := InspectGeminiZeroOutputPayload(payload, true)
	if insp.HasVisibleOutput || insp.HasThoughtOutput || insp.HasPromptBlock {
		return true
	}
	root := util.ParseGJSONBytesNoCopy(payload)
	for _, prefix := range []string{"response.candidates.0", "candidates.0"} {
		cand := root.Get(prefix)
		if !cand.IsObject() {
			continue
		}
		if gm := cand.Get("groundingMetadata"); gm.IsObject() && len(gm.Map()) > 0 {
			return true
		}
		parts := cand.Get("content.parts")
		if !parts.IsArray() {
			continue
		}
		for _, part := range parts.Array() {
			if part.Get("text").String() != "" ||
				strings.TrimSpace(part.Get("thoughtSignature").String()) != "" ||
				strings.TrimSpace(part.Get("thought_signature").String()) != "" ||
				part.Get("functionCall").Exists() || part.Get("function_call").Exists() ||
				part.Get("inlineData").Exists() || part.Get("inline_data").Exists() ||
				part.Get("fileData").Exists() || part.Get("file_data").Exists() ||
				part.Get("executableCode").Exists() || part.Get("executable_code").Exists() ||
				part.Get("codeExecutionResult").Exists() || part.Get("code_execution_result").Exists() ||
				part.Get("audioTranscription").Exists() || part.Get("audio_transcription").Exists() {
				return true
			}
		}
	}
	return false
}

// SynthesizeAntigravityMaxTokensPayload replaces finishReason "CONTINUATION"
// (or missing finishReason) with "MAX_TOKENS" and removes continuationToken
// when all 32 continuation legs exhaust without a terminal finish.
func SynthesizeAntigravityMaxTokensPayload(lastPayload []byte) []byte {
	trimmed := bytes.TrimSpace(lastPayload)
	if len(trimmed) == 0 || !ojson.ValidBytes(trimmed) {
		doc := ojson.NewDocString(`{"response":{"candidates":[{"finishReason":"MAX_TOKENS"}]}}`)
		return doc.Bytes()
	}
	doc := ojson.NewDoc(trimmed)
	switch {
	case doc.Get("response").IsObject():
		_ = doc.Set("response.candidates.0.finishReason", "MAX_TOKENS")
		_ = doc.Delete("response.candidates.0.continuationToken")
		_ = doc.Delete("response.candidates.0.continuation_token")
	case doc.Get("candidates.0").Exists():
		_ = doc.Set("candidates.0.finishReason", "MAX_TOKENS")
		_ = doc.Delete("candidates.0.continuationToken")
		_ = doc.Delete("candidates.0.continuation_token")
	default:
		_ = doc.Set("response.candidates.0.finishReason", "MAX_TOKENS")
	}
	return doc.Bytes()
}

// SynthesizeAntigravityTerminalMaxTokensFrame builds a content-free terminal
// MAX_TOKENS frame carrying response metadata from lastPayload and optional
// accumulated usageMetadata, preventing already-emitted leg-32 parts from being
// duplicated downstream.
func SynthesizeAntigravityTerminalMaxTokensFrame(lastPayload, usageRaw []byte) []byte {
	synth := SynthesizeAntigravityMaxTokensPayload(lastPayload)
	doc := ojson.NewDoc(synth)
	if doc.Get("response.candidates.0").IsObject() {
		_ = doc.Delete("response.candidates.0.content")
	} else if doc.Get("candidates.0").IsObject() {
		_ = doc.Delete("candidates.0.content")
	}
	out := doc.Bytes()
	if len(usageRaw) > 0 {
		out = InjectAntigravityUsageMetadata(out, usageRaw)
	}
	return out
}

// ExtractAntigravityUsageMetadataRaw extracts the raw JSON object bytes of
// usageMetadata (or usage_metadata) from a top-level or response-wrapped
// Antigravity payload.
func ExtractAntigravityUsageMetadataRaw(payload []byte) []byte {
	if len(payload) == 0 || !ojson.ValidBytes(payload) {
		return nil
	}
	if !bytes.Contains(payload, geminiUsageMetaMarker) && !bytes.Contains(payload, geminiUsageMetaSnakeMarker) {
		return nil
	}
	root := util.ParseGJSONBytesNoCopy(payload)
	for _, path := range []string{
		"response.usageMetadata",
		"response.usage_metadata",
		"usageMetadata",
		"usage_metadata",
	} {
		node := root.Get(path)
		if node.Exists() && node.IsObject() && node.Raw != "" {
			return []byte(node.Raw)
		}
	}
	return nil
}

// AccumulateAntigravityUsageMetadata merges two per-leg usageMetadata JSON
// objects by summing token counters across continuation legs using *ojson.Doc.
func AccumulateAntigravityUsageMetadata(prevRaw, currentRaw []byte) []byte {
	prevValid := len(prevRaw) > 0 && ojson.ValidBytes(prevRaw)
	currValid := len(currentRaw) > 0 && ojson.ValidBytes(currentRaw)
	switch {
	case !prevValid && !currValid:
		return nil
	case !prevValid:
		return bytes.Clone(currentRaw)
	case !currValid:
		return bytes.Clone(prevRaw)
	}

	prev := util.ParseGJSONBytesNoCopy(prevRaw)
	curr := util.ParseGJSONBytesNoCopy(currentRaw)
	doc := ojson.NewDoc(currentRaw)

	tokenFields := []string{
		"promptTokenCount",
		"candidatesTokenCount",
		"thoughtsTokenCount",
		"cachedContentTokenCount",
		"toolUsePromptTokenCount",
	}
	for _, field := range tokenFields {
		pVal := prev.Get(field)
		cVal := curr.Get(field)
		if pVal.Exists() || cVal.Exists() {
			_ = doc.Set(field, pVal.Int()+cVal.Int())
		}
	}

	pTotal := prev.Get("totalTokenCount")
	cTotal := curr.Get("totalTokenCount")
	if pTotal.Exists() || cTotal.Exists() {
		prevLegTotal := pTotal.Int()
		if !pTotal.Exists() {
			prevLegTotal = prev.Get("promptTokenCount").Int() +
				prev.Get("candidatesTokenCount").Int() +
				prev.Get("thoughtsTokenCount").Int() +
				prev.Get("toolUsePromptTokenCount").Int()
		}
		currLegTotal := cTotal.Int()
		if !cTotal.Exists() {
			currLegTotal = curr.Get("promptTokenCount").Int() +
				curr.Get("candidatesTokenCount").Int() +
				curr.Get("thoughtsTokenCount").Int() +
				curr.Get("toolUsePromptTokenCount").Int()
		}
		_ = doc.Set("totalTokenCount", prevLegTotal+currLegTotal)
	}

	return doc.Bytes()
}

// InjectAntigravityUsageMetadata writes usageRaw onto payload's usageMetadata
// path (response.usageMetadata when response-wrapped, else top-level
// usageMetadata) using *ojson.Doc.
func InjectAntigravityUsageMetadata(payload, usageRaw []byte) []byte {
	if len(payload) == 0 || len(usageRaw) == 0 || !ojson.ValidBytes(payload) || !ojson.ValidBytes(usageRaw) {
		return payload
	}
	doc := ojson.NewDoc(payload)
	if doc.Get("response").IsObject() {
		_ = doc.SetRawBytes("response.usageMetadata", usageRaw)
		_ = doc.Delete("response.usage_metadata")
		_ = doc.Delete("response.cpaUsageMetadata")
	} else {
		_ = doc.SetRawBytes("usageMetadata", usageRaw)
		_ = doc.Delete("usage_metadata")
		_ = doc.Delete("cpaUsageMetadata")
	}
	return doc.Bytes()
}

// IsAntigravityNativeContinuationPassthrough reports whether the downstream
// response format natively handles Antigravity continuationToken passthrough.
func IsAntigravityNativeContinuationPassthrough(responseFormat sdktranslator.Format) bool {
	return responseFormat == sdktranslator.FormatGemini || responseFormat == sdktranslator.FormatAntigravity
}

// AntigravityPayloadIsAgentOrder reports whether doc should be serialized using
// Antigravity agent key ordering.
func AntigravityPayloadIsAgentOrder(doc *ojson.Doc, modelName string) bool {
	if doc == nil || strings.Contains(strings.ToLower(modelName), "image") {
		return false
	}
	requestType := doc.Get("requestType")
	if !requestType.Exists() {
		return true
	}
	switch strings.TrimSpace(requestType.String()) {
	case "agent", "custom_agent":
		return true
	default:
		return false
	}
}

// ExtractAntigravityRequestContinuationTokenDoc returns the non-empty
// continuationToken present on request.continuationToken, request.continuation_token,
// continuationToken, or continuation_token.
func ExtractAntigravityRequestContinuationTokenDoc(doc *ojson.Doc) string {
	if doc == nil || doc.Len() == 0 {
		return ""
	}
	for _, path := range []string{
		"request.continuationToken",
		"request.continuation_token",
		"continuationToken",
		"continuation_token",
	} {
		if tok := doc.Get(path); tok.Exists() && tok.Type == ojson.String {
			if trimmed := strings.TrimSpace(tok.String()); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}

// AntigravityDocHasContents reports whether doc carries a non-empty contents
// array under either request.contents or top-level contents.
func AntigravityDocHasContents(doc *ojson.Doc) bool {
	if doc == nil || doc.Len() == 0 {
		return false
	}
	if reqContents := doc.Get("request.contents"); reqContents.IsArray() && len(reqContents.Array()) > 0 {
		return true
	}
	if topContents := doc.Get("contents"); topContents.IsArray() && len(topContents.Array()) > 0 {
		return true
	}
	return false
}

// AntigravityPendingContinuationReplayKey computes the scoped SHA-256 cache key
// for a pending native continuation replay accumulator.
func AntigravityPendingContinuationReplayKey(authScope, continuationToken string) string {
	authScope = strings.TrimSpace(authScope)
	continuationToken = strings.TrimSpace(continuationToken)
	if continuationToken == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(authScope + "\x00" + continuationToken))
	return hex.EncodeToString(sum[:])
}

// BuildCompactAntigravityContinuationPayload converts an incoming compact Gemini or
// Antigravity leg 2+ continuation request (carrying continuationToken without
// contents) into an Antigravity envelope before invoking protocol translators.
func BuildCompactAntigravityContinuationPayload(source []byte, modelID string) ([]byte, bool) {
	if len(source) == 0 || !ojson.ValidBytes(source) {
		return nil, false
	}
	srcDoc := ojson.NewDoc(source)
	token := ExtractAntigravityRequestContinuationTokenDoc(srcDoc)
	if token == "" {
		return nil, false
	}
	if AntigravityDocHasContents(srcDoc) {
		return nil, false
	}

	trimmedModel := strings.TrimSpace(modelID)
	if srcDoc.Get("request").IsObject() {
		outDoc := ojson.NewDoc(source)
		_ = outDoc.Delete("request.contents")
		_ = outDoc.Delete("request.continuation_token")
		_ = outDoc.Set("request.continuationToken", token)
		if trimmedModel != "" {
			_ = outDoc.Set("model", trimmedModel)
		}
		return outDoc.Bytes(), true
	}

	outDoc := ojson.NewDocString("{}")
	for _, field := range []string{"project", "userAgent", "requestType", "requestId"} {
		if v := srcDoc.Get(field); v.Exists() && v.Type != ojson.Null {
			_ = outDoc.SetRaw(field, v.Raw)
		}
	}
	if trimmedModel != "" {
		_ = outDoc.Set("model", trimmedModel)
	} else if v := srcDoc.Get("model"); v.Exists() && v.Type == ojson.String {
		_ = outDoc.Set("model", v.String())
	}
	if v := srcDoc.Get("enabledCreditTypes"); v.Exists() && v.IsArray() {
		_ = outDoc.SetRaw("enabledCreditTypes", v.Raw)
	}
	ojson.ParseBytes(source).ForEach(func(key, value ojson.Result) bool {
		switch key.Str {
		case "project", "userAgent", "requestType", "requestId", "model", "enabledCreditTypes",
			"contents", "tools", "systemInstruction", "system_instruction",
			"generationConfig", "generation_config",
			"continuationToken", "continuation_token":
			return true
		}
		if key.Str == "" {
			return true
		}
		_ = outDoc.SetRaw("request."+ojson.Escape(key.Str), value.Raw)
		return true
	})
	_ = outDoc.Set("request.continuationToken", token)
	return outDoc.Bytes(), true
}
