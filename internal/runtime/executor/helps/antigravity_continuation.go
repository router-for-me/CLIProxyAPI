package helps

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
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
	// (100ms, 200ms, 400ms, ..., capped at 5s) for continuation leg retries.
	AntigravityContinuationInitialBackoff = 100 * time.Millisecond
	// AntigravityContinuationMaxRetryBackoff caps continuation exponential backoff
	// matching native Hub 2.36.0 (0x14255c580).
	AntigravityContinuationMaxRetryBackoff = 5 * time.Second
	// AntigravityContinuationMaxErrorResumeDelay caps mid-continuation error resume
	// delay matching native Hub 2.36.0 canResumeOnError (0x14255bca0).
	AntigravityContinuationMaxErrorResumeDelay = 60 * time.Second
)

var antigravityContinuationRequestSeq atomic.Uint64
var antigravityContinuationJitterFactorFn atomic.Pointer[func() float64]

// SetAntigravityContinuationJitterFactorForTest overrides the [0, 1] jitter
// factor source used by AntigravityContinuationRetryBackoff and returns a
// restore function. Passing nil restores the default math/rand/v2 source.
func SetAntigravityContinuationJitterFactorForTest(fn func() float64) func() {
	var next *func() float64
	if fn != nil {
		next = &fn
	}
	prev := antigravityContinuationJitterFactorFn.Swap(next)
	return func() {
		antigravityContinuationJitterFactorFn.Store(prev)
	}
}

// AntigravityContinuationRetryBackoff computes the exponential backoff delay
// (100ms, 200ms, 400ms, ..., capped at 5s) with half-interval [0.5x, 1.0x]
// jitter for a 0-indexed continuation leg retry attempt, honoring an upstream
// non-429 retryAfter floor when <= 60s.
func AntigravityContinuationRetryBackoff(attempt int, retryAfter *time.Duration) time.Duration {
	if attempt < 0 {
		attempt = 0
	}
	backoff := AntigravityContinuationInitialBackoff
	for i := 0; i < attempt && backoff < AntigravityContinuationMaxRetryBackoff; i++ {
		if backoff > AntigravityContinuationMaxRetryBackoff/2 {
			backoff = AntigravityContinuationMaxRetryBackoff
			break
		}
		backoff *= 2
	}
	factor := rand.Float64()
	if fnPtr := antigravityContinuationJitterFactorFn.Load(); fnPtr != nil && *fnPtr != nil {
		factor = (*fnPtr)()
	}
	if factor < 0 {
		factor = 0
	} else if factor > 1 {
		factor = 1
	}
	half := backoff / 2
	jittered := half + time.Duration(float64(backoff-half)*factor)
	if retryAfter != nil && *retryAfter > jittered && *retryAfter <= AntigravityContinuationMaxErrorResumeDelay {
		return *retryAfter
	}
	return jittered
}

// IsAntigravityContinuationBudgetExhaustedError reports whether an error on a
// continuation leg (leg >= 2) indicates output/input token budget exhaustion
// matching Hub 2.36.0 isContinuationBudgetExhaustedError (0x14255c800) so the
// executor can convert it into a clean synthetic MAX_TOKENS completion.
func IsAntigravityContinuationBudgetExhaustedError(statusCode int, body []byte) bool {
	if statusCode != 0 && statusCode != http.StatusBadRequest && statusCode != 3 && statusCode != 11 {
		return false
	}
	if len(body) == 0 {
		return false
	}
	if _, strictDenial := HasAntigravityStrictDenialErrorInfo(body); strictDenial {
		return false
	}
	unwrapped := UnwrapGoogleRPCErrorObjectBytes(body)
	var (
		hasCode bool
		code    int64
		status  string
		msg     string
	)
	if ojson.ValidBytes(unwrapped) {
		root := util.ParseGJSONBytesNoCopy(unwrapped)
		errObj := root.Get("error")
		if !errObj.IsObject() {
			errObj = root.Get("response.error")
		}
		if errObj.IsObject() {
			codeRes := errObj.Get("code")
			if codeRes.Exists() {
				parsedCode, okCode := antigravity.ParseExactJSONInt64(codeRes)
				if !okCode {
					return false
				}
				if parsedCode != 3 && parsedCode != 11 && parsedCode != http.StatusBadRequest {
					return false
				}
				hasCode = true
				code = parsedCode
			}
			status = strings.ToUpper(strings.TrimSpace(errObj.Get("status").String()))
			msg = errObj.Get("message").String()
		}
	}
	if status != "" && status != "INVALID_ARGUMENT" && status != "OUT_OF_RANGE" {
		return false
	}
	// Reject explicit non-INVALID_ARGUMENT/non-OUT_OF_RANGE numeric error codes
	// (such as gRPC code 9 FAILED_PRECONDITION) even when mapped to HTTP 400.
	if hasCode && code != 3 && code != 11 && code != http.StatusBadRequest {
		return false
	}
	codeEligible := status == "INVALID_ARGUMENT" ||
		status == "OUT_OF_RANGE" ||
		(hasCode && (code == 3 || code == 11)) ||
		(statusCode == http.StatusBadRequest && (!hasCode || code == http.StatusBadRequest))
	if !codeEligible {
		return false
	}
	if strings.TrimSpace(msg) == "" {
		msg = string(unwrapped)
	}
	lower := strings.ToLower(msg)
	if strings.Contains(lower, "max_output_tokens") && strings.Contains(lower, "has already been exhausted") {
		return true
	}
	if strings.Contains(lower, "the input token count exceeds the maximum number of tokens allowed") {
		return true
	}
	if strings.Contains(lower, "more than the max tokens limit allowed") {
		return true
	}
	return false
}

func isAntigravityContinuationFinishReason(reason string) bool {
	return strings.EqualFold(strings.TrimSpace(reason), "CONTINUATION")
}

// IsNonTerminalAntigravityFinishReason reports whether reason indicates a
// non-terminal finish reason ("CONTINUATION", "FINISH_REASON_UNSPECIFIED", or
// "0") rather than turn completion.
func IsNonTerminalAntigravityFinishReason(reason string) bool {
	switch strings.ToUpper(strings.TrimSpace(reason)) {
	case "CONTINUATION", "FINISH_REASON_UNSPECIFIED", "0":
		return true
	default:
		return false
	}
}

// IsTerminalAntigravityFinishReason reports whether reason indicates a
// terminal candidate finish reason rather than an empty, unspecified, or
// continuation marker.
func IsTerminalAntigravityFinishReason(reason string) bool {
	trimmed := strings.TrimSpace(reason)
	if trimmed == "" || trimmed == "0" || strings.EqualFold(trimmed, "FINISH_REASON_UNSPECIFIED") {
		return false
	}
	return !IsNonTerminalAntigravityFinishReason(trimmed)
}

func antigravityCandidateFinishReason(cand ojson.Result) (string, bool) {
	for _, key := range []string{"finishReason", "finish_reason"} {
		fr := cand.Get(key)
		if !fr.Exists() || (fr.Type != ojson.String && fr.Type != ojson.Number) {
			continue
		}
		if fr.Type == ojson.Number {
			if fr.Float() == 0 {
				return "0", true
			}
			return strings.TrimSpace(fr.String()), true
		}
		if trimmed := strings.TrimSpace(fr.String()); trimmed != "" {
			return trimmed, true
		}
	}
	return "", false
}

func antigravityCandidatesHaveTerminalFinishReason(candidates ojson.Result) bool {
	if !candidates.IsArray() {
		return false
	}
	found := false
	candidates.ForEach(func(_, cand ojson.Result) bool {
		if !cand.IsObject() {
			return true
		}
		if reason, ok := antigravityCandidateFinishReason(cand); ok && IsTerminalAntigravityFinishReason(reason) {
			found = true
			return false
		}
		return true
	})
	return found
}

// HasTerminalAntigravityFinishReason reports whether payload contains any
// candidate under candidates or response.candidates with a terminal
// finishReason or finish_reason value.
func HasTerminalAntigravityFinishReason(payload []byte) bool {
	if len(payload) == 0 {
		return false
	}
	root := util.ParseGJSONBytesNoCopy(payload)
	if !root.IsObject() {
		return false
	}
	for _, path := range []string{"candidates", "response.candidates"} {
		if antigravityCandidatesHaveTerminalFinishReason(root.Get(path)) {
			return true
		}
	}
	return false
}

func extractAntigravityRequestContinuationTokenResult(root ojson.Result) string {
	if !root.IsObject() {
		return ""
	}
	for _, path := range [][]string{
		{"request", "continuationToken"},
		{"request", "continuation_token"},
		{"continuationToken"},
		{"continuation_token"},
	} {
		if tok := getFirstWinsAntigravityJSONPath(root, path...); tok.Exists() && tok.Type == ojson.String {
			if trimmed := strings.TrimSpace(tok.String()); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}

// HasAntigravityContinuationTokenDoc reports whether doc carries a non-empty
// continuationToken in either nested v1internal or flat request form using
// strict level-by-level first-wins lookup.
func HasAntigravityContinuationTokenDoc(doc *ojson.Doc) bool {
	return ExtractAntigravityRequestContinuationTokenDoc(doc) != ""
}

// HasAntigravityWireContinuationTokenDoc reports whether doc retains a non-empty
// continuationToken at the actual wire location sent to CCPA: request.continuationToken
// (or request.continuation_token) when a request container object exists, else top-level.
func HasAntigravityWireContinuationTokenDoc(doc *ojson.Doc) bool {
	if doc == nil || doc.Len() == 0 {
		return false
	}
	root := util.ParseGJSONBytesNoCopy(doc.Bytes())
	if !root.IsObject() {
		return false
	}
	if reqObj := getFirstWinsAntigravityJSONPath(root, "request"); reqObj.Exists() && reqObj.IsObject() {
		for _, key := range []string{"continuationToken", "continuation_token"} {
			if tok := getFirstWinsAntigravityJSONPath(reqObj, key); tok.Exists() && tok.Type == ojson.String {
				if strings.TrimSpace(tok.String()) != "" {
					return true
				}
			}
		}
		return false
	}
	for _, key := range []string{"continuationToken", "continuation_token"} {
		if tok := getFirstWinsAntigravityJSONPath(root, key); tok.Exists() && tok.Type == ojson.String {
			if strings.TrimSpace(tok.String()) != "" {
				return true
			}
		}
	}
	return false
}

// HasAntigravityContinuationTokenBytes reports whether raw JSON carries a
// non-empty continuationToken in either nested v1internal or flat request form
// using strict level-by-level first-wins lookup.
func HasAntigravityContinuationTokenBytes(raw []byte) bool {
	if len(raw) == 0 || (!bytes.Contains(raw, []byte("continuation")) && !bytes.Contains(raw, []byte("\\u"))) {
		return false
	}
	return extractAntigravityRequestContinuationTokenResult(util.ParseGJSONBytesNoCopy(raw)) != ""
}

func antigravityFieldAlias(parent ojson.Result, camel, snake string) ojson.Result {
	if field := parent.Get(camel); field.Exists() && field.Type != ojson.Null {
		return field
	}
	return parent.Get(snake)
}

// ExtractAntigravityContinuationToken inspects both top-level candidates.0 and
// nested response.candidates.0 for a CONTINUATION finish reason and a token,
// accepting camelCase and snake_case. A non-empty camelCase reason takes precedence.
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
			finishReason = strings.TrimSpace(cand.Get("finishReason").String())
			if finishReason == "" {
				finishReason = strings.TrimSpace(cand.Get("finish_reason").String())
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

	if isAntigravityContinuationFinishReason(finishReason) {
		return strings.Clone(tok), true
	}
	if finishReason != "" && !IsNonTerminalAntigravityFinishReason(finishReason) {
		return "", false
	}
	if tok != "" {
		return strings.Clone(tok), false
	}
	return "", false
}

// BuildAntigravityContinuationDoc clones baseDoc via *ojson.Doc, preserves
// envelope and conversation fields (contents, tools, systemInstruction,
// generationConfig, labels, sessionId, toolConfig) matching Hub 2.36.0
// cloneCCPARequestWithContinuationToken (0x14256fd80), deletes snake_case
// continuation_token, writes continuationToken, and refreshes the outer
// requestId when present.
func BuildAntigravityContinuationDoc(baseDoc *ojson.Doc, token string) *ojson.Doc {
	var raw []byte
	if baseDoc != nil {
		raw = baseDoc.Bytes()
	}
	if len(raw) == 0 || !ojson.ValidBytes(raw) {
		raw = []byte(`{}`)
	}
	doc := ojson.NewDoc(raw)
	DeduplicateAntigravityPayloadObjectKeysDoc(doc)

	prefix := ""
	root := doc.Get("@this")
	if getFirstWinsAntigravityObjectField(root, "request").IsObject() {
		prefix = "request."
	}

	_ = doc.Delete(prefix + "continuationToken")
	_ = doc.Delete(prefix + "continuation_token")
	if trimmed := strings.TrimSpace(token); trimmed != "" {
		_ = doc.Set(prefix+"continuationToken", trimmed)
	}
	if reqIDNode := getFirstWinsAntigravityObjectField(root, "requestId"); reqIDNode.Exists() && reqIDNode.Type == ojson.String {
		if refreshed := nextAntigravityContinuationRequestID(reqIDNode.String()); refreshed != "" {
			_ = doc.Set("requestId", refreshed)
		}
	}
	return doc
}

func nextAntigravityContinuationRequestID(current string) string {
	trimmed := strings.TrimSpace(current)
	if trimmed == "" {
		return ""
	}
	parts := strings.Split(trimmed, "/")
	if len(parts) == 5 || len(parts) == 4 {
		if step, errParse := strconv.ParseInt(parts[len(parts)-1], 10, 64); errParse == nil {
			delta := int64(antigravityContinuationRequestSeq.Add(1))
			parts[len(parts)-1] = strconv.FormatInt(step+delta, 10)
			return strings.Join(parts, "/")
		}
	}
	if len(parts) == 2 && strings.TrimSpace(parts[0]) != "" {
		return parts[0] + "/" + uuid.NewString()
	}
	return uuid.NewString()
}

// StripAntigravityIntermediateContinuationPayload removes non-terminal
// finishReason values (such as "CONTINUATION", "FINISH_REASON_UNSPECIFIED", or
// "0") and continuationToken from an intermediate frame before forwarding to
// non-native downstream translators so they do not prematurely emit
// finish_reason or message_stop mid-stream.
func StripAntigravityIntermediateContinuationPayload(payload []byte) []byte {
	if len(payload) == 0 || !ojson.ValidBytes(payload) {
		return payload
	}
	if !bytes.Contains(payload, []byte("finishReason")) &&
		!bytes.Contains(payload, []byte("finish_reason")) &&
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
			IsNonTerminalAntigravityFinishReason(cand.Get("finish_reason").String()) ||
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
		for _, key := range []string{"finishReason", "finish_reason"} {
			path := prefix + "." + key
			if IsNonTerminalAntigravityFinishReason(doc.Get(path).String()) {
				_ = doc.Delete(path)
			}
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
		if gm := antigravityFieldAlias(cand, "groundingMetadata", "grounding_metadata"); gm.IsObject() && len(gm.Map()) > 0 {
			return true
		}
		parts := cand.Get("content.parts")
		if !parts.IsArray() {
			continue
		}
		for _, part := range parts.Array() {
			if !part.IsObject() {
				continue
			}
			if part.Get("text").String() != "" ||
				strings.TrimSpace(part.Get("thoughtSignature").String()) != "" ||
				strings.TrimSpace(part.Get("thought_signature").String()) != "" ||
				part.Get("functionCall").IsObject() || part.Get("function_call").IsObject() ||
				part.Get("inlineData").IsObject() || part.Get("inline_data").IsObject() ||
				part.Get("fileData").IsObject() || part.Get("file_data").IsObject() ||
				part.Get("executableCode").IsObject() || part.Get("executable_code").IsObject() ||
				part.Get("codeExecutionResult").IsObject() || part.Get("code_execution_result").IsObject() ||
				part.Get("audioTranscription").IsObject() || part.Get("audio_transcription").IsObject() {
				return true
			}
		}
	}
	return false
}

// SynthesizeAntigravityMaxTokensPayload replaces finishReason "CONTINUATION"
// (or missing finishReason) with "MAX_TOKENS", normalizes missing or malformed
// candidates containers into a single-element array, and drops secondary
// candidates[1:] when continuation legs exhaust without a terminal finish.
func SynthesizeAntigravityMaxTokensPayload(lastPayload []byte) []byte {
	const fallbackPayload = `{"response":{"candidates":[{"finishReason":"MAX_TOKENS"}]}}`
	trimmed := bytes.TrimSpace(lastPayload)
	if len(trimmed) == 0 || !ojson.ValidBytes(trimmed) {
		doc := ojson.NewDocString(fallbackPayload)
		return doc.Bytes()
	}
	doc := ojson.NewDoc(trimmed)
	if !doc.Get("@this").IsObject() {
		doc = ojson.NewDocString(fallbackPayload)
		return doc.Bytes()
	}
	switch {
	case doc.Get("response").IsObject():
		synthesizeAntigravityMaxTokensCandidatesDoc(doc, "response.candidates")
	case doc.Get("candidates").IsArray() && doc.Get("candidates.0").IsObject():
		synthesizeAntigravityMaxTokensCandidatesDoc(doc, "candidates")
	default:
		_ = doc.Delete("candidates")
		_ = doc.SetRaw("response", `{"candidates":[{"finishReason":"MAX_TOKENS"}]}`)
	}
	return doc.Bytes()
}

func synthesizeAntigravityMaxTokensCandidatesDoc(doc *ojson.Doc, candidatesPath string) {
	candidates := doc.Get(candidatesPath)
	cand0Path := candidatesPath + ".0"
	if !candidates.IsArray() || !doc.Get(cand0Path).IsObject() {
		_ = doc.SetRaw(candidatesPath, `[{"finishReason":"MAX_TOKENS"}]`)
		return
	}
	_ = doc.Set(cand0Path+".finishReason", "MAX_TOKENS")
	_ = doc.Delete(cand0Path + ".finish_reason")
	_ = doc.Delete(cand0Path + ".continuationToken")
	_ = doc.Delete(cand0Path + ".continuation_token")
	if len(candidates.Array()) > 1 {
		if cand0 := doc.Get(cand0Path); cand0.IsObject() && cand0.Raw != "" {
			_ = doc.SetRaw(candidatesPath, "["+cand0.Raw+"]")
		}
	}
}

// SynthesizeAntigravityTerminalMaxTokensFrame builds a fresh single-candidate
// terminal MAX_TOKENS frame with content {"role":"model"} (no duplicate parts
// and no carried-over candidates[1:]), copying only modelVersion, responseId,
// and optional accumulated usageMetadata while preserving wrapped vs flat shape,
// matching Hub 2.36.0 newSyntheticMaxTokens (0x1425712a0).
func SynthesizeAntigravityTerminalMaxTokensFrame(lastPayload, usageRaw []byte) []byte {
	wrapped := true
	var modelVersion, responseID string
	if len(lastPayload) > 0 && ojson.ValidBytes(lastPayload) {
		root := util.ParseGJSONBytesNoCopy(lastPayload)
		if respObj := root.Get("response"); respObj.IsObject() {
			wrapped = true
			modelVersion = strings.TrimSpace(antigravityFieldAlias(respObj, "modelVersion", "model_version").String())
			responseID = strings.TrimSpace(antigravityFieldAlias(respObj, "responseId", "response_id").String())
		} else {
			wrapped = false
			modelVersion = strings.TrimSpace(antigravityFieldAlias(root, "modelVersion", "model_version").String())
			responseID = strings.TrimSpace(antigravityFieldAlias(root, "responseId", "response_id").String())
		}
	}
	var doc *ojson.Doc
	prefix := ""
	if wrapped {
		doc = ojson.NewDocString(`{"response":{"candidates":[{"content":{"role":"model"},"finishReason":"MAX_TOKENS"}]}}`)
		prefix = "response."
	} else {
		doc = ojson.NewDocString(`{"candidates":[{"content":{"role":"model"},"finishReason":"MAX_TOKENS"}]}`)
	}
	if modelVersion != "" {
		_ = doc.Set(prefix+"modelVersion", modelVersion)
	}
	if responseID != "" {
		_ = doc.Set(prefix+"responseId", responseID)
	}
	if len(usageRaw) > 0 && ojson.ValidBytes(usageRaw) {
		_ = doc.SetRawBytes(prefix+"usageMetadata", usageRaw)
	}
	return doc.Bytes()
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
// objects matching Hub 2.36.0 applyUsageOutcome (0x1425707a0): latest present
// promptTokenCount/cachedContentTokenCount/toolUsePromptTokenCount (explicit 0
// overwrites while omitted preserves prior), summed
// candidatesTokenCount/thoughtsTokenCount, merged modality detail arrays, and
// recomputed totalTokenCount.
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

	resolveLatestPresent := func(field, snake string) (int64, bool) {
		pVal := antigravityFieldAlias(prev, field, snake)
		cVal := antigravityFieldAlias(curr, field, snake)
		if cVal.Exists() && cVal.Type != ojson.Null {
			val := cVal.Int()
			_ = doc.Set(field, val)
			_ = doc.Delete(snake)
			return val, true
		}
		if pVal.Exists() && pVal.Type != ojson.Null {
			val := pVal.Int()
			_ = doc.Set(field, val)
			_ = doc.Delete(snake)
			return val, true
		}
		return 0, false
	}

	resolveSum := func(field, snake string) (int64, bool) {
		pVal := antigravityFieldAlias(prev, field, snake)
		cVal := antigravityFieldAlias(curr, field, snake)
		if !pVal.Exists() && !cVal.Exists() {
			return 0, false
		}
		val := pVal.Int() + cVal.Int()
		_ = doc.Set(field, val)
		_ = doc.Delete(snake)
		return val, true
	}

	promptCount, hasPrompt := resolveLatestPresent("promptTokenCount", "prompt_token_count")
	_, _ = resolveLatestPresent("cachedContentTokenCount", "cached_content_token_count")
	toolUsePromptCount, hasToolUsePrompt := resolveLatestPresent("toolUsePromptTokenCount", "tool_use_prompt_token_count")
	candidatesCount, hasCandidates := resolveSum("candidatesTokenCount", "candidates_token_count")
	thoughtsCount, hasThoughts := resolveSum("thoughtsTokenCount", "thoughts_token_count")

	for _, names := range [][2]string{
		{"promptTokensDetails", "prompt_tokens_details"},
		{"cacheTokensDetails", "cache_tokens_details"},
		{"cachedContentTokenDetails", "cached_content_token_details"},
		{"toolUsePromptTokensDetails", "tool_use_prompt_tokens_details"},
		{"candidatesTokensDetails", "candidates_tokens_details"},
	} {
		field, snake := names[0], names[1]
		if mergedRaw, ok := mergeAntigravityModalityDetails(antigravityFieldAlias(prev, field, snake), antigravityFieldAlias(curr, field, snake), field == "candidatesTokensDetails"); ok {
			_ = doc.SetRawBytes(field, mergedRaw)
			_ = doc.Delete(snake)
		}
	}

	pTotal := antigravityFieldAlias(prev, "totalTokenCount", "total_token_count")
	cTotal := antigravityFieldAlias(curr, "totalTokenCount", "total_token_count")
	if hasPrompt || hasCandidates || hasThoughts || hasToolUsePrompt || pTotal.Exists() || cTotal.Exists() {
		recomputed := promptCount + candidatesCount + thoughtsCount + toolUsePromptCount
		if recomputed > 0 || hasPrompt || hasCandidates || hasThoughts || hasToolUsePrompt {
			_ = doc.Set("totalTokenCount", recomputed)
		} else if cTotal.Exists() && cTotal.Int() > 0 {
			_ = doc.Set("totalTokenCount", cTotal.Int())
		} else if pTotal.Exists() {
			_ = doc.Set("totalTokenCount", pTotal.Int())
		}
		if doc.Get("totalTokenCount").Exists() {
			_ = doc.Delete("total_token_count")
		}
	}

	return doc.Bytes()
}

func mergeAntigravityModalityDetails(prevArr, currArr ojson.Result, sum bool) ([]byte, bool) {
	hasPrev := prevArr.IsArray() && len(prevArr.Array()) > 0
	hasCurr := currArr.IsArray() && len(currArr.Array()) > 0
	if !hasPrev && !hasCurr {
		return nil, false
	}
	type modalityEntry struct {
		modality   string
		tokenCount int64
	}
	var order []string
	entries := make(map[string]*modalityEntry)

	ingest := func(arr ojson.Result, isCurr bool) {
		if !arr.IsArray() {
			return
		}
		for _, item := range arr.Array() {
			if !item.IsObject() {
				continue
			}
			mod := strings.TrimSpace(item.Get("modality").String())
			if mod == "" {
				continue
			}
			countRes := antigravityFieldAlias(item, "tokenCount", "token_count")
			hasCount := countRes.Exists() && countRes.Type != ojson.Null
			count := countRes.Int()
			if existing, exists := entries[mod]; exists {
				if sum {
					existing.tokenCount += count
				} else if !isCurr || hasCount {
					existing.tokenCount = count
				}
			} else {
				entries[mod] = &modalityEntry{modality: mod, tokenCount: count}
				order = append(order, mod)
			}
		}
	}

	ingest(prevArr, false)
	ingest(currArr, true)
	if len(order) == 0 {
		return nil, false
	}
	arrDoc := ojson.NewDocString("[]")
	for i, mod := range order {
		entry := entries[mod]
		idx := strconv.Itoa(i)
		_ = arrDoc.Set(idx+".modality", entry.modality)
		_ = arrDoc.Set(idx+".tokenCount", entry.tokenCount)
	}
	return arrDoc.Bytes(), true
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

// IsAntigravityImageModel reports whether modelName is an Antigravity image
// generation model, matching Antigravity registry/static metadata declaring
// Gemini image output (with explicit non-image overrides vetoing fallback) or
// legacy "image" naming.
func IsAntigravityImageModel(modelName string) bool {
	return IsAntigravityImageModelForAuth(nil, modelName)
}

// IsAntigravityImageModelForAuth reports whether any of modelCandidates is an
// Antigravity image generation model for auth, scoping registry checks to
// auth.ID (and auth.Prefix) when present so credentials never cross-pollute.
// Explicit non-image output modalities on the credential/provider veto both
// static catalog fallback and legacy "image" substring matching.
func IsAntigravityImageModelForAuth(auth *cliproxyauth.Auth, modelCandidates ...string) bool {
	hasNonEmpty := false
	for _, raw := range modelCandidates {
		if strings.TrimSpace(raw) != "" {
			hasNonEmpty = true
			break
		}
	}
	if !hasNonEmpty {
		return false
	}
	switch classifyGeminiImageModelForAuth(auth, "antigravity", modelCandidates...) {
	case geminiImageMatchYes:
		return true
	case geminiImageMatchExplicitNo:
		return false
	}
	for _, raw := range modelCandidates {
		if strings.Contains(strings.ToLower(strings.TrimSpace(raw)), "image") {
			return true
		}
	}
	return false
}

// AntigravityPayloadIsAgentOrder reports whether doc should be serialized using
// Antigravity agent key ordering.
func AntigravityPayloadIsAgentOrder(doc *ojson.Doc, modelName string) bool {
	return AntigravityPayloadIsAgentOrderForAuth(doc, nil, modelName)
}

// AntigravityPayloadIsAgentOrderForAuth reports whether doc should be serialized
// using Antigravity agent key ordering for auth and modelCandidates.
func AntigravityPayloadIsAgentOrderForAuth(doc *ojson.Doc, auth *cliproxyauth.Auth, modelCandidates ...string) bool {
	if doc == nil || IsAntigravityImageModelForAuth(auth, modelCandidates...) {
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
// continuationToken, or continuation_token using strict level-by-level first-wins
// lookup matching session.ExtractAntigravityContinuationTokenFromRequest.
func ExtractAntigravityRequestContinuationTokenDoc(doc *ojson.Doc) string {
	if doc == nil || doc.Len() == 0 {
		return ""
	}
	return extractAntigravityRequestContinuationTokenResult(doc.Get("@this"))
}

// AntigravityDocHasContents reports whether doc carries a non-empty contents
// array under either request.contents or top-level contents using strict
// level-by-level first-wins lookup.
func AntigravityDocHasContents(doc *ojson.Doc) bool {
	if doc == nil || doc.Len() == 0 {
		return false
	}
	root := doc.Get("@this")
	if !root.IsObject() {
		return false
	}
	if reqContents := getFirstWinsAntigravityJSONPath(root, "request", "contents"); reqContents.IsArray() && len(reqContents.Array()) > 0 {
		return true
	}
	if topContents := getFirstWinsAntigravityJSONPath(root, "contents"); topContents.IsArray() && len(topContents.Array()) > 0 {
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
	// Collapse duplicate keys strictly first-wins before building the compact
	// continuation payload so trailing duplicate containers never survive or
	// overwrite first-wins fields.
	DeduplicateAntigravityPayloadObjectKeysDoc(srcDoc)
	root := srcDoc.Get("@this")

	trimmedModel := strings.TrimSpace(modelID)
	if getFirstWinsAntigravityObjectField(root, "request").IsObject() {
		_ = srcDoc.Delete("contents")
		_ = srcDoc.Delete("continuationToken")
		_ = srcDoc.Delete("continuation_token")
		_ = srcDoc.Delete("request.contents")
		_ = srcDoc.Delete("request.continuation_token")
		_ = srcDoc.Set("request.continuationToken", token)
		if trimmedModel != "" {
			_ = srcDoc.Set("model", trimmedModel)
		}
		return srcDoc.Bytes(), true
	}

	outDoc := ojson.NewDocString("{}")
	for _, field := range [][2]string{
		{"project", ""},
		{"userAgent", "user_agent"},
		{"requestType", "request_type"},
		{"requestId", "request_id"},
	} {
		if v := resolveCompactAntigravityEnvelopeField(root, field[0], field[1]); v.Exists() {
			_ = outDoc.SetRaw(field[0], v.Raw)
		}
	}
	if trimmedModel != "" {
		_ = outDoc.Set("model", trimmedModel)
	} else if v := getFirstWinsAntigravityObjectField(root, "model"); v.Exists() && v.Type == ojson.String {
		_ = outDoc.Set("model", v.String())
	}
	if v := resolveCompactAntigravityEnvelopeField(root, "enabledCreditTypes", "enabled_credit_types"); v.Exists() && v.IsArray() {
		_ = outDoc.SetRaw("enabledCreditTypes", v.Raw)
	}
	root.ForEach(func(key, value ojson.Result) bool {
		switch key.Str {
		case "project", "userAgent", "user_agent",
			"requestType", "request_type",
			"requestId", "request_id",
			"model", "enabledCreditTypes", "enabled_credit_types",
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

func resolveCompactAntigravityEnvelopeField(root ojson.Result, camel, snake string) ojson.Result {
	camelVal := getFirstWinsAntigravityObjectField(root, camel)
	var snakeVal ojson.Result
	if snake != "" {
		snakeVal = getFirstWinsAntigravityObjectField(root, snake)
	}
	if camelVal.Exists() && camelVal.Type != ojson.Null {
		if camelVal.Type == ojson.String && strings.TrimSpace(camelVal.Str) == "" &&
			snakeVal.Exists() && snakeVal.Type == ojson.String && strings.TrimSpace(snakeVal.Str) != "" {
			return snakeVal
		}
		return camelVal
	}
	if snakeVal.Exists() && snakeVal.Type != ojson.Null {
		return snakeVal
	}
	return ojson.Result{}
}
