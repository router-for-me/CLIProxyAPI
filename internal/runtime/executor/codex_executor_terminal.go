package executor

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const codexIncompleteStreamMessage = "stream error: stream disconnected before completion: stream closed before response.completed"

type codexIncompleteStreamError struct {
	statusErr
}

func newCodexIncompleteStreamError() codexIncompleteStreamError {
	return codexIncompleteStreamError{statusErr: statusErr{
		code: http.StatusRequestTimeout,
		msg:  codexIncompleteStreamMessage,
	}}
}

func (codexIncompleteStreamError) IsRequestScoped() bool {
	return true
}

type codexEmptyIncompleteStreamError struct {
	statusErr
}

func newCodexEmptyIncompleteStreamError() codexEmptyIncompleteStreamError {
	return codexEmptyIncompleteStreamError{statusErr: statusErr{
		code: http.StatusBadGateway,
		msg:  helps.CodexEmptyIncompleteStreamMessage,
	}}
}

func (codexEmptyIncompleteStreamError) IsRequestScoped() bool {
	return true
}

// Streamed Codex responses may emit response.output_item.done events while leaving
// response.completed.response.output empty. Keep the stream path aligned with the
// already-patched non-stream path by reconstructing response.output from those items.
func collectCodexOutputItemDone(eventData []byte, outputItemsByIndex map[int64][]byte, outputItemsFallback *[][]byte) {
	itemResult := ojson.GetBytesNoCopy(eventData, "item")
	if !itemResult.Exists() || itemResult.Type != ojson.JSON {
		return
	}
	outputIndexResult := ojson.GetBytesNoCopy(eventData, "output_index")
	if outputIndexResult.Exists() {
		outputItemsByIndex[outputIndexResult.Int()] = []byte(itemResult.Raw)
		return
	}
	*outputItemsFallback = append(*outputItemsFallback, []byte(itemResult.Raw))
}

func hydrateCodexCompletedOutputItemIDs(eventData []byte, outputItems []ojson.Result, outputItemsByIndex map[int64][]byte) []byte {
	var doc *ojson.Doc
	changed := false
	for outputIndex, outputItem := range outputItems {
		itemID := outputItem.Get("id")
		if itemID.Exists() && itemID.Type != ojson.Null && (itemID.Type != ojson.String || strings.TrimSpace(itemID.String()) != "") {
			continue
		}

		completedItem, ok := outputItemsByIndex[int64(outputIndex)]
		if !ok {
			continue
		}
		completedID := ojson.GetBytesNoCopy(completedItem, "id")
		if completedID.Type != ojson.String || strings.TrimSpace(completedID.String()) == "" {
			continue
		}

		if doc == nil {
			doc = ojson.NewDoc(eventData)
		}
		if errSet := doc.SetRawBytes("response.output."+strconv.Itoa(outputIndex)+".id", []byte(completedID.Raw)); errSet == nil {
			changed = true
		}
	}
	if !changed || doc == nil {
		return eventData
	}
	return doc.Bytes()
}

func patchCodexCompletedOutput(eventData []byte, outputItemsByIndex map[int64][]byte, outputItemsFallback [][]byte) []byte {
	outputResult := ojson.GetBytesNoCopy(eventData, "response.output")
	if outputResult.Exists() && outputResult.IsArray() && len(outputResult.Array()) > 0 {
		return hydrateCodexCompletedOutputItemIDs(eventData, outputResult.Array(), outputItemsByIndex)
	}

	shouldPatchOutput := (!outputResult.Exists() || !outputResult.IsArray() || len(outputResult.Array()) == 0) && (len(outputItemsByIndex) > 0 || len(outputItemsFallback) > 0)
	if !shouldPatchOutput {
		return eventData
	}

	indexes := make([]int64, 0, len(outputItemsByIndex))
	for idx := range outputItemsByIndex {
		indexes = append(indexes, idx)
	}
	sort.Slice(indexes, func(i, j int) bool {
		return indexes[i] < indexes[j]
	})

	items := make([][]byte, 0, len(outputItemsByIndex)+len(outputItemsFallback))
	for _, idx := range indexes {
		items = append(items, outputItemsByIndex[idx])
	}
	items = append(items, outputItemsFallback...)

	outputArray := []byte("[]")
	if len(items) > 0 {
		var buf bytes.Buffer
		totalLen := 2
		for _, item := range items {
			totalLen += len(item)
		}
		if len(items) > 1 {
			totalLen += len(items) - 1
		}
		buf.Grow(totalLen)
		buf.WriteByte('[')
		for i, item := range items {
			if i > 0 {
				buf.WriteByte(',')
			}
			buf.Write(item)
		}
		buf.WriteByte(']')
		outputArray = buf.Bytes()
	}

	completedDataPatched, _ := ojson.SetRawBytes(eventData, "response.output", outputArray)
	return completedDataPatched
}

func codexTerminalStreamContextLengthErr(eventData []byte) (statusErr, bool) {
	streamErr, body, ok := codexTerminalStreamErr(eventData)
	if !ok || !codexTerminalErrorIsContextLength(body) {
		return statusErr{}, false
	}
	return streamErr, true
}

func codexTerminalStreamErr(eventData []byte) (statusErr, []byte, bool) {
	return codexTerminalStreamErrWithCooling(eventData, false)
}

func codexTerminalStreamErrWithCooling(eventData []byte, modelLevelCooling bool) (statusErr, []byte, bool) {
	body, ok := codexTerminalFailureBody(eventData)
	if !ok || !codexTerminalStreamErrShouldHandle(body) {
		return statusErr{}, nil, false
	}
	headers := parseCodexWebsocketErrorHeaders(eventData)
	return newCodexStatusErrWithHeadersAndCooling(http.StatusBadRequest, headers, body, modelLevelCooling), body, true
}

func codexTerminalFailureErr(eventData []byte) (statusErr, []byte, bool) {
	return codexTerminalFailureErrWithCooling(eventData, false)
}

func codexTerminalFailureErrWithCooling(eventData []byte, modelLevelCooling bool) (statusErr, []byte, bool) {
	if streamErr, body, ok := codexTerminalStreamErrWithCooling(eventData, modelLevelCooling); ok {
		return streamErr, body, true
	}
	body, ok := codexTerminalFailureBody(eventData)
	if !ok {
		return statusErr{}, nil, false
	}
	headers := parseCodexWebsocketErrorHeaders(eventData)
	return newCodexStatusErrWithHeadersAndCooling(codexTerminalFailureStatus(body), headers, body, modelLevelCooling), body, true
}

func codexTerminalFailureStatus(body []byte) int {
	for _, path := range []string{"error.status_code", "error.status", "status_code", "status"} {
		if status := int(ojson.GetBytesNoCopy(body, path).Int()); status >= 400 && status <= 599 {
			return status
		}
	}

	errorType := strings.ToLower(strings.TrimSpace(ojson.GetBytesNoCopy(body, "error.type").String()))
	errorCode := strings.ToLower(strings.TrimSpace(ojson.GetBytesNoCopy(body, "error.code").String()))
	switch {
	case errorCode == "cyber_policy",
		errorCode == "cyber_policy_violation",
		errorCode == "bio_policy",
		errorCode == "misalignment_policy_violation",
		errorCode == "invalid_prompt",
		errorCode == "content_policy_violation",
		errorCode == "image_content_policy_violation":
		return http.StatusBadRequest
	case errorType == "not_found_error", errorCode == "not_found", errorCode == "model_not_found":
		return http.StatusNotFound
	case errorType == "authentication_error", errorCode == "invalid_api_key", errorCode == "unauthorized":
		return http.StatusUnauthorized
	case errorType == "permission_error", errorCode == "forbidden", errorCode == "permission_denied":
		return http.StatusForbidden
	case errorType == "rate_limit_error", errorCode == "rate_limit_exceeded",
		errorType == "usage_limit_reached", errorCode == "usage_limit_reached",
		errorType == "model_cooldown", errorCode == "model_cooldown",
		errorType == "insufficient_quota", errorCode == "insufficient_quota", errorCode == "credit_balance_exhausted",
		errorCode == "subscription_sharing_usage_limit_exceeded":
		return http.StatusTooManyRequests
	case errorType == "invalid_request_error", errorType == "bad_request_error", errorType == "image_generation_user_error", errorCode == "invalid_value", errorCode == "invalid_request_error":
		return http.StatusBadRequest
	default:
		return http.StatusBadGateway
	}
}

func codexTerminalFailureBody(eventData []byte) ([]byte, bool) {
	eventType := helps.CodexResponseEventType(eventData)
	paths := []string{"error", "body.error", "response.error"}
	switch eventType {
	case "error":
	case "response.failed":
		paths = []string{"response.error", "error", "body.error"}
	default:
		return nil, false
	}
	var doc *ojson.Doc
	for _, path := range paths {
		if doc = codexTerminalErrorBody(eventData, path); doc != nil {
			break
		}
	}
	if doc == nil {
		doc = codexTerminalTopLevelErrorBody(eventData)
	}
	if doc == nil {
		doc = ojson.NewDocString(`{"error":{"message":"upstream stream failed without error details"}}`)
	}
	for _, statusPath := range []string{"status_code", "status", "body.status_code", "body.status"} {
		if status := int(ojson.GetBytesNoCopy(eventData, statusPath).Int()); status >= 400 && status <= 599 {
			_ = doc.Set("status", status)
			break
		}
	}
	if seq := ojson.GetBytesNoCopy(eventData, "sequence_number"); seq.Exists() {
		_ = doc.Set("sequence_number", seq.Int())
	}
	return doc.Bytes(), true
}

func codexTerminalStreamErrShouldHandle(body []byte) bool {
	if codexTerminalErrorIsContextLength(body) {
		return true
	}
	if isCodexUsageLimitError(body) || isCodexAccountQuotaError(body) || isCodexTransientCapacityError(body) {
		return true
	}
	code, _, ok := codexStatusErrorClassification(http.StatusBadRequest, body)
	return ok && code == "thinking_signature_invalid"
}

func codexTerminalErrorBody(eventData []byte, path string) *ojson.Doc {
	errorResult := ojson.GetBytesNoCopy(eventData, path)
	if !errorResult.Exists() || errorResult.Type == ojson.Null {
		return nil
	}
	doc := ojson.NewDoc([]byte(`{"error":{}}`))
	if errorResult.Type == ojson.JSON {
		_ = doc.SetRawBytes("error", []byte(errorResult.Raw))
	} else if message := strings.TrimSpace(errorResult.String()); message != "" {
		_ = doc.Set("error.message", message)
	}
	if strings.TrimSpace(doc.Get("error.message").String()) == "" {
		if message := strings.TrimSpace(ojson.GetBytesNoCopy(eventData, "response.error.message").String()); message != "" {
			_ = doc.Set("error.message", message)
		}
	}
	if strings.TrimSpace(doc.Get("error.message").String()) == "" {
		if code := strings.TrimSpace(doc.Get("error.code").String()); code != "" {
			_ = doc.Set("error.message", codexPolicyFallbackMessage(code))
		}
	}
	if strings.TrimSpace(doc.Get("error.message").String()) == "" {
		if errorType := strings.TrimSpace(doc.Get("error.type").String()); errorType != "" {
			_ = doc.Set("error.message", errorType)
		}
	}
	if strings.EqualFold(strings.TrimSpace(doc.Get("error.type").String()), "image_generation_user_error") {
		msg := strings.TrimSpace(doc.Get("error.message").String())
		param := strings.ToLower(strings.TrimSpace(doc.Get("error.param").String()))
		if (param == "complexity" || strings.Contains(strings.ToLower(msg), "complexity")) && !strings.Contains(msg, "/v1/images/generations") {
			_ = doc.Set("error.message", msg+` (Set tool_choice to {"type":"image_generation"}, use a compatible Responses model such as gpt-5.4-mini, or call /v1/images/generations directly.)`)
		}
	}
	return doc
}

func codexTerminalTopLevelErrorBody(eventData []byte) *ojson.Doc {
	message := strings.TrimSpace(ojson.GetBytesNoCopy(eventData, "message").String())
	code := strings.TrimSpace(ojson.GetBytesNoCopy(eventData, "code").String())
	errorType := strings.TrimSpace(ojson.GetBytesNoCopy(eventData, "error_type").String())
	param := strings.TrimSpace(ojson.GetBytesNoCopy(eventData, "param").String())
	if message == "" && code == "" && errorType == "" && param == "" {
		return nil
	}

	doc := ojson.NewDoc([]byte(`{"error":{}}`))
	if message != "" {
		_ = doc.Set("error.message", message)
	}
	if code != "" {
		_ = doc.Set("error.code", code)
	}
	if errorType != "" {
		_ = doc.Set("error.type", errorType)
	}
	if param != "" {
		_ = doc.Set("error.param", param)
	}
	if resetsAt := ojson.GetBytesNoCopy(eventData, "resets_at"); resetsAt.Exists() && resetsAt.Type != ojson.Null {
		_ = doc.SetRawBytes("error.resets_at", []byte(resetsAt.Raw))
	}
	if resetsIn := ojson.GetBytesNoCopy(eventData, "resets_in_seconds"); resetsIn.Exists() && resetsIn.Type != ojson.Null {
		_ = doc.SetRawBytes("error.resets_in_seconds", []byte(resetsIn.Raw))
	}
	if strings.TrimSpace(doc.Get("error.message").String()) == "" {
		if code != "" {
			_ = doc.Set("error.message", codexPolicyFallbackMessage(code))
		} else if errorType != "" {
			_ = doc.Set("error.message", errorType)
		}
	}
	return doc
}

func codexPolicyFallbackMessage(code string) string {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "bio_policy":
		return "This content was flagged for possible biological risk."
	case "cyber_policy", "cyber_policy_violation":
		return "This request has been flagged for possible cybersecurity risk."
	case "misalignment_policy_violation":
		return "This request was blocked due to a misalignment policy violation."
	case "invalid_prompt":
		return "Invalid request."
	default:
		return code
	}
}

func codexTerminalErrorIsContextLength(body []byte) bool {
	errorCode := strings.ToLower(strings.TrimSpace(ojson.GetBytesNoCopy(body, "error.code").String()))
	message := strings.ToLower(strings.TrimSpace(ojson.GetBytesNoCopy(body, "error.message").String()))
	return errorCode == "context_length_exceeded" ||
		errorCode == "context_too_large" ||
		strings.Contains(message, "context window") ||
		strings.Contains(message, "context length") ||
		strings.Contains(message, "too many tokens")
}

func newCodexStatusErr(statusCode int, body []byte) statusErr {
	return newCodexStatusErrWithCooling(statusCode, body, false)
}

func newCodexStatusErrWithHeaders(statusCode int, headers http.Header, body []byte) statusErr {
	return newCodexStatusErrWithHeadersAndCooling(statusCode, headers, body, false)
}

func newCodexStatusErrWithCooling(statusCode int, body []byte, modelLevelCooling bool) statusErr {
	return newCodexStatusErrWithHeadersAndCooling(statusCode, nil, body, modelLevelCooling)
}

// codexQuotaErrorScope classifies a Codex error body once so HTTP, SSE, and
// WebSocket error builders share the exact same credential-scope and capacity
// decisions.
func codexQuotaErrorScope(body []byte, modelLevelCooling bool) (isUsageLimit bool, isAccountQuota bool, credentialScoped bool, transientCapacity bool) {
	isUsageLimit = isCodexUsageLimitError(body)
	isAccountQuota = isCodexAccountQuotaError(body)
	credentialScoped = isAccountQuota || (isUsageLimit && !modelLevelCooling)
	transientCapacity = !isUsageLimit && !isAccountQuota && isCodexTransientCapacityError(body)
	return isUsageLimit, isAccountQuota, credentialScoped, transientCapacity
}

// A policy rejection takes precedence over a trailing transport error. Never
// expose the original challenge bytes to diagnostics or a retry decision.
func readCodexResponseBody(ctx context.Context, resp *http.Response) ([]byte, error) {
	data, err := io.ReadAll(resp.Body)
	status := resp.StatusCode
	if status >= 200 && status < 300 {
		status = http.StatusBadRequest
	}
	if challenge, ok := codexRejectionChallenge(ctx, status, data); ok {
		return []byte(challenge.Error()), challenge
	}
	return data, err
}

func mayContainCodexPolicyError(body []byte) bool {
	return bytes.Contains(body, []byte(`"code"`)) || bytes.Contains(body, []byte(`"message"`))
}

// HTTP rejections (including failed WebSocket upgrades) can carry either a
// single JSON error or a sequence of SSE events, regardless of Content-Type.
func codexRejectionChallenge(ctx context.Context, status int, body []byte) (statusErr, bool) {
	if !mayContainCodexPolicyError(body) {
		return statusErr{}, false
	}
	events := helps.NewCodexResponseScanner(ctx, bytes.NewReader(body), len(body)+1, nil)
	for events.Scan() {
		if challenge, matched := codexPolicyRejection(status, codexChallengeData(events.Bytes())); matched {
			return challenge, true
		}
	}
	return statusErr{}, false
}

func codexChallengeData(event []byte) []byte {
	event = bytes.TrimPrefix(event, dataTag)
	// The scanner preserves the original data lines of a truncated event.
	// Rejoin them for classification only, leaving other events untouched.
	if bytes.Contains(event, []byte("\ndata:")) {
		event = bytes.ReplaceAll(event, []byte("\ndata:"), []byte("\n"))
	}
	return bytes.TrimSpace(event)
}

// A streaming endpoint can send a bare JSON rejection with a 200 status.
// The terminal event handler expects SSE framing even in that case.
func sanitizeCodexSSELine(line []byte) []byte {
	if mayContainCodexPolicyError(line) {
		event := codexChallengeData(line)
		if frame := codexChallengeFrame(event); frame != nil {
			return append([]byte("data: "), frame...)
		}
	}
	return line
}

func sanitizeCodexChallenge(payload []byte) []byte {
	if mayContainCodexPolicyError(payload) {
		if frame := codexChallengeFrame(payload); frame != nil {
			return frame
		}
	}
	return payload
}

// Replace the whole event before logging, observer delivery or downstream
// forwarding. A challenge can include private fields at any depth.
func codexChallengeFrame(event []byte) []byte {
	frame := codexPolicyErrorDoc(event, true)
	if frame == nil {
		return nil
	}
	if status := codexWebsocketErrorStatus(event); status >= 400 && status <= 599 {
		_ = frame.Set("status", status)
	}
	return frame.Bytes()
}

// Preserve the policy code even for 401 or authentication_error. Token
// refresh cannot satisfy a hardware-key challenge.
func codexPolicyRejection(status int, body []byte) (statusErr, bool) {
	doc := codexPolicyErrorDoc(body, false)
	if doc == nil {
		return statusErr{}, false
	}
	return statusErr{code: status, msg: doc.String(), requestScoped: true, requestStop: true}, true
}

func codexPolicyErrorDoc(body []byte, stream bool) *ojson.Doc {
	code := cliproxyauth.CodexPolicyStopCode(statusErr{msg: string(body)})
	if code == "" {
		return nil
	}
	// Do not relay provider metadata, URLs, or free-form sign-in instructions.
	doc := ojson.NewDocString(`{}`)
	path := "error"
	if stream {
		if helps.CodexResponseEventType(body) == "response.failed" {
			_ = doc.Set("type", "response.failed")
			_ = doc.Set("response.status", "failed")
			path = "response.error"
		} else {
			_ = doc.Set("type", "error")
		}
	}
	message := "To use Daybreak Blue, re-authenticate this Codex account with your registered hardware key, reconnect, and retry."
	if code == cliproxyauth.IncompleteCodexPolicyResponse {
		message = "Codex returned an incomplete policy response."
	}
	_ = doc.Set(path+".type", "invalid_request_error")
	_ = doc.Set(path+".message", message)
	_ = doc.Set(path+".code", code)
	return doc
}

func newCodexStatusErrWithHeadersAndCooling(statusCode int, headers http.Header, body []byte, modelLevelCooling bool) statusErr {
	if challenge, ok := codexPolicyRejection(statusCode, body); ok {
		return challenge
	}
	errCode := statusCode
	isUsageLimit, isAccountQuota, credentialScoped, transientCapacity := codexQuotaErrorScope(body, modelLevelCooling)
	if transientCapacity || isUsageLimit || isAccountQuota || isCodexModelCooldownError(body) {
		errCode = http.StatusTooManyRequests
	}
	body = classifyCodexStatusError(errCode, body)
	err := statusErr{code: errCode, msg: string(body), credentialScoped: credentialScoped, transientRateLimit: transientCapacity && errCode == http.StatusTooManyRequests}
	// A usage_limit_reached body reset describes quota recovery and wins over
	// the generic Retry-After header. Other 429s and recoverable transient
	// upstream errors honour the upstream header so capacity rejections cool
	// until their real deadline.
	if retryAfter := parseCodexRetryAfter(errCode, body, time.Now()); retryAfter != nil {
		err.retryAfter = retryAfter
	} else if shouldParseCodexRetryAfterHeader(errCode) {
		if retryAfter := parseRetryAfterHeader(headers, time.Now()); retryAfter != nil {
			err.retryAfter = retryAfter
		}
	}
	return err
}

func classifyCodexStatusError(statusCode int, body []byte) []byte {
	code, errType, ok := codexStatusErrorClassification(statusCode, body)
	if !ok {
		return body
	}
	message := ojson.GetBytesNoCopy(body, "error.message").String()
	if message == "" {
		message = ojson.GetBytesNoCopy(body, "message").String()
	}
	if message == "" {
		message = strings.TrimSpace(string(body))
	}
	if message == "" {
		message = http.StatusText(statusCode)
	}
	doc := ojson.NewDoc([]byte(`{"error":{}}`))
	_ = doc.Set("error.message", message)
	_ = doc.Set("error.type", errType)
	_ = doc.Set("error.code", code)
	return doc.Bytes()
}

func codexStatusErrorClassification(statusCode int, body []byte) (code string, errType string, ok bool) {
	errorMessage := strings.ToLower(strings.TrimSpace(ojson.GetBytesNoCopy(body, "error.message").String()))
	if errorMessage == "" {
		errorMessage = strings.ToLower(strings.TrimSpace(ojson.GetBytesNoCopy(body, "message").String()))
	}
	lower := strings.ToLower(strings.TrimSpace(string(body)))
	upstreamCode := strings.ToLower(strings.TrimSpace(ojson.GetBytesNoCopy(body, "error.code").String()))
	upstreamType := strings.ToLower(strings.TrimSpace(ojson.GetBytesNoCopy(body, "error.type").String()))
	isInvalidRequest := upstreamType == "" || upstreamType == "invalid_request_error"

	switch {
	case statusCode == http.StatusRequestEntityTooLarge || upstreamCode == "context_length_exceeded" || upstreamCode == "context_too_large" || isInvalidRequest && (strings.Contains(errorMessage, "context length") || strings.Contains(errorMessage, "context_length") || strings.Contains(errorMessage, "maximum context") || strings.Contains(errorMessage, "too many tokens")):
		return "context_too_large", "invalid_request_error", true
	case strings.Contains(lower, "invalid signature in thinking block") || strings.Contains(lower, "invalid_encrypted_content"):
		return "thinking_signature_invalid", "invalid_request_error", true
	case upstreamCode == "previous_response_not_found" || strings.Contains(lower, "previous_response_not_found") || strings.Contains(lower, "previous_response_id") && strings.Contains(lower, "not found"):
		return "previous_response_not_found", "invalid_request_error", true
	case statusCode == http.StatusUnauthorized || upstreamType == "authentication_error" || upstreamCode == "invalid_api_key" || strings.Contains(lower, "invalid or expired token") || strings.Contains(lower, "refresh_token_reused"):
		return "auth_unavailable", "authentication_error", true
	default:
		return "", "", false
	}
}

// isCodexTurnRateLimitError reports whether the error body is Codex's
// per-turn admission rejection (issue 7017): the upstream is at capacity for
// this turn while the credential quota is not exhausted. The stable signal
// is the dedicated error code; when the code is absent, a rate_limit_error
// whose message says the service is at capacity is accepted. Generic
// rate_limit_exceeded rejections are intentionally excluded: they keep their
// existing generic 429 handling.
func isCodexTurnRateLimitError(errorBody []byte) bool {
	if len(errorBody) == 0 {
		return false
	}
	codes := []string{
		ojson.GetBytesNoCopy(errorBody, "error.code").String(),
		ojson.GetBytesNoCopy(errorBody, "code").String(),
		ojson.GetBytesNoCopy(errorBody, "body.error.code").String(),
	}
	hasOtherCode := false
	for _, candidate := range codes {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" {
			continue
		}
		if strings.EqualFold(candidate, "turn_rate_limit_exceeded") {
			return true
		}
		hasOtherCode = true
	}
	// The capacity-message fallback applies only when no dedicated error
	// code is present; an explicit other code keeps its existing handling.
	if hasOtherCode {
		return false
	}
	errorTypes := []string{
		ojson.GetBytesNoCopy(errorBody, "error.type").String(),
		ojson.GetBytesNoCopy(errorBody, "type").String(),
		ojson.GetBytesNoCopy(errorBody, "body.error.type").String(),
	}
	rateLimitTyped := false
	for _, candidate := range errorTypes {
		if strings.EqualFold(strings.TrimSpace(candidate), "rate_limit_error") {
			rateLimitTyped = true
			break
		}
	}
	if !rateLimitTyped {
		return false
	}
	messages := []string{
		ojson.GetBytesNoCopy(errorBody, "error.message").String(),
		ojson.GetBytesNoCopy(errorBody, "message").String(),
		ojson.GetBytesNoCopy(errorBody, "body.error.message").String(),
	}
	for _, candidate := range messages {
		if strings.Contains(strings.ToLower(strings.TrimSpace(candidate)), "at capacity") {
			return true
		}
	}
	return false
}

// codexErrorCodeOf returns the dedicated error code across the layouts the
// Codex upstream uses.
func codexErrorCodeOf(errorBody []byte) string {
	for _, path := range []string{"error.code", "code", "body.error.code"} {
		if code := strings.TrimSpace(ojson.GetBytesNoCopy(errorBody, path).String()); code != "" {
			return strings.Clone(code)
		}
	}
	return ""
}

// isCodexTransientCapacityError covers every Codex capacity rejection that
// is transient and model-scoped: the legacy model-at-capacity wording and
// the per-turn admission rejection. An explicit error code other than the
// capacity codes keeps its existing handling, so a generic
// rate_limit_exceeded rejection is never downgraded by message text.
func isCodexTransientCapacityError(errorBody []byte) bool {
	if code := codexErrorCodeOf(errorBody); code != "" &&
		!strings.EqualFold(code, "turn_rate_limit_exceeded") &&
		!strings.EqualFold(code, "model_at_capacity") &&
		!strings.EqualFold(code, "model_is_at_capacity") {
		return false
	}
	return isCodexModelCapacityError(errorBody) || isCodexTurnRateLimitError(errorBody)
}

func isCodexModelCapacityError(errorBody []byte) bool {
	if len(errorBody) == 0 {
		return false
	}
	candidates := []string{
		ojson.GetBytesNoCopy(errorBody, "error.message").String(),
		ojson.GetBytesNoCopy(errorBody, "message").String(),
		string(errorBody),
	}
	for _, candidate := range candidates {
		lower := strings.ToLower(strings.TrimSpace(candidate))
		if lower == "" {
			continue
		}
		if strings.Contains(lower, "model is at capacity") ||
			strings.Contains(lower, "model_at_capacity") ||
			strings.Contains(lower, "model_is_at_capacity") ||
			(strings.Contains(lower, "model") && strings.Contains(lower, "at capacity")) {
			return true
		}
	}
	return false
}

// isCodexUsageLimitError reports whether the error body represents a Codex
// quota/plan-limit exhaustion (error.type == "usage_limit_reached"). This is the
// signal Codex emits when a credential's usage quota is depleted, and it carries
// reset timing (resets_at/resets_in_seconds) parsed by parseCodexRetryAfter.
// Transient per-minute rate limits (rate_limit_error/rate_limit_exceeded) are
// intentionally excluded, as they should be retried rather than cooled down.
func isCodexUsageLimitError(errorBody []byte) bool {
	if len(errorBody) == 0 {
		return false
	}
	candidates := []string{
		ojson.GetBytesNoCopy(errorBody, "error.type").String(),
		ojson.GetBytesNoCopy(errorBody, "type").String(),
		ojson.GetBytesNoCopy(errorBody, "body.error.type").String(),
		ojson.GetBytesNoCopy(errorBody, "error.code").String(),
		ojson.GetBytesNoCopy(errorBody, "code").String(),
		ojson.GetBytesNoCopy(errorBody, "body.error.code").String(),
	}
	for _, candidate := range candidates {
		if strings.EqualFold(strings.TrimSpace(candidate), "usage_limit_reached") {
			return true
		}
	}
	return false
}

func isCodexModelCooldownError(errorBody []byte) bool {
	if len(errorBody) == 0 {
		return false
	}
	for _, path := range []string{
		"error.type", "type", "body.error.type", "response.error.type",
		"error.code", "code", "body.error.code", "response.error.code",
	} {
		if strings.EqualFold(strings.TrimSpace(ojson.GetBytesNoCopy(errorBody, path).String()), "model_cooldown") {
			return true
		}
	}
	return false
}

// isCodexBillingQuotaError reports whether the error body represents a
// structured account/API-key billing quota exhaustion (insufficient_quota or
// credit_balance_exhausted). Billing exhaustion belongs to the credential rather
// than a single model, so it always produces a credential-scoped 429 cooldown.
func isCodexBillingQuotaError(errorBody []byte) bool {
	if len(errorBody) == 0 {
		return false
	}
	for _, path := range []string{"error.type", "type", "body.error.type", "response.error.type"} {
		if strings.EqualFold(strings.TrimSpace(ojson.GetBytesNoCopy(errorBody, path).String()), "insufficient_quota") {
			return true
		}
	}
	for _, path := range []string{"error.code", "code", "body.error.code", "response.error.code"} {
		switch strings.ToLower(strings.TrimSpace(ojson.GetBytesNoCopy(errorBody, path).String())) {
		case "insufficient_quota", "credit_balance_exhausted":
			return true
		}
	}
	return false
}

// isCodexSubscriptionSharingUsageLimitError reports whether the error body
// represents a ChatGPT account-wide Subscription Sharing usage limit exhaustion
// (code == "subscription_sharing_usage_limit_exceeded"). Because the limit
// applies to the ChatGPT account rather than a single model, it always produces
// a credential-scoped HTTP 429 cooldown even when model-level cooling is enabled.
func isCodexSubscriptionSharingUsageLimitError(errorBody []byte) bool {
	if len(errorBody) == 0 {
		return false
	}
	for _, path := range []string{"error.code", "code", "body.error.code", "response.error.code"} {
		if strings.EqualFold(strings.TrimSpace(ojson.GetBytesNoCopy(errorBody, path).String()), "subscription_sharing_usage_limit_exceeded") {
			return true
		}
	}
	return false
}

// isCodexAccountQuotaError reports whether the error body represents an
// account-wide quota exhaustion (billing quota or ChatGPT Subscription Sharing
// usage limit) that always applies to the entire credential regardless of
// model-level cooling.
func isCodexAccountQuotaError(errorBody []byte) bool {
	return isCodexBillingQuotaError(errorBody) || isCodexSubscriptionSharingUsageLimitError(errorBody)
}

func isCodexRetryAfterQuotaObject(quota ojson.Result) bool {
	if strings.EqualFold(strings.TrimSpace(quota.Get("type").String()), "usage_limit_reached") {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(quota.Get("code").String())) {
	case "usage_limit_reached", "subscription_sharing_usage_limit_exceeded":
		return true
	}
	return false
}

func parseCodexRetryAfter(statusCode int, errorBody []byte, now time.Time) *time.Duration {
	if statusCode != http.StatusTooManyRequests || len(errorBody) == 0 {
		return nil
	}
	for _, quota := range []ojson.Result{
		ojson.GetBytesNoCopy(errorBody, "error"),
		util.ParseGJSONBytesNoCopy(errorBody),
		ojson.GetBytesNoCopy(errorBody, "body.error"),
		ojson.GetBytesNoCopy(errorBody, "response.error"),
	} {
		if !isCodexRetryAfterQuotaObject(quota) {
			continue
		}
		if resetsAt := quota.Get("resets_at").Int(); resetsAt > 0 {
			resetAtTime := time.Unix(resetsAt, 0)
			if resetAtTime.After(now) {
				retryAfter := resetAtTime.Sub(now)
				return &retryAfter
			}
		}
		if resetsInSeconds := quota.Get("resets_in_seconds").Int(); resetsInSeconds > 0 {
			retryAfter := time.Duration(resetsInSeconds) * time.Second
			return &retryAfter
		}
	}
	return nil
}

// codexBootstrapNowMu protects codexBootstrapNow across concurrent tests and goroutines.
var (
	codexBootstrapNowMu sync.RWMutex
	codexBootstrapNow   = time.Now
)

func nowCodexBootstrap() time.Time {
	codexBootstrapNowMu.RLock()
	fn := codexBootstrapNow
	codexBootstrapNowMu.RUnlock()
	if fn != nil {
		return fn()
	}
	return time.Now()
}

func setCodexBootstrapNowForTest(fn func() time.Time) func() {
	codexBootstrapNowMu.Lock()
	orig := codexBootstrapNow
	codexBootstrapNow = fn
	codexBootstrapNowMu.Unlock()
	return func() {
		codexBootstrapNowMu.Lock()
		codexBootstrapNow = orig
		codexBootstrapNowMu.Unlock()
	}
}

// codexBootstrapMaxBufferedFrames bounds how many upstream frames may be held back while probing
// for a rejection embedded in an HTTP 200 stream. It counts frames read from the upstream, not
// chunks handed downstream: a frame the downstream translator does not recognise renders as zero
// chunks, so a chunk count is a bound only for the formats that happen to render every frame.
//
// The two transports spend the budget differently: the SSE executor charges one unit per line it
// holds, the websocket executor one per message it reads whether or not it holds it. So the same
// number protects 15 heartbeats under the three-line event:/data:/blank shape a keepalive arrives
// in - 45 lines, with the rejection frame's own event: line spending a 46th - and more under terser
// framings; config.example.yaml lists the measured count for each. It is sized for that worst case
// rather than for a fixed event count, because deriving the unit from the framing is what lets an
// upstream evade the bound.
const codexBootstrapMaxBufferedFrames = 48

// codexBootstrapMaxBufferedBytes caps what a single bootstrap retains, counted over the upstream
// frames and the chunks they translate into. A frame budget alone would not bound that: on SSE
// scanner.Buffer allows 50MB per line, and the websocket dialer sets no read limit at all. The check
// runs before the frame is taken, so one oversized frame cannot be admitted on the strength of an
// empty buffer - but it bounds what is retained, not the peak: the transport has already
// materialised the frame by the time it is consulted.
const codexBootstrapMaxBufferedBytes = 1 << 20

// isCodexBootstrapBufferableEvent reports whether a frame may be held back before the downstream
// response headers are committed, i.e. whether nothing observable has happened yet.
//
// The list is closed on purpose. "Nothing has happened yet" cannot be derived from the absence of a
// TTFT token: TTFT deliberately ignores server-side tool traffic such as
// response.shell_call_output_content.delta and its .done counterpart, and holding one of those back
// would let a later rejection replay a tool call, and its side effects, on another credential. An
// unrecognised frame therefore releases the stream.
//
// Beyond the handshake preamble the list covers what upstream interleaves before the first token:
// keepalive heartbeats, and the *.added frames that announce an item or part with no content yet.
func isCodexBootstrapBufferableEvent(eventType string, payload []byte) bool {
	// An empty data: frame is the SSE heartbeat idiom and carries nothing at all, which is how the
	// websocket loop already treats an empty message. Without this it would fall through to the
	// default and release the stream, turning the feature off for any upstream that sends one.
	if len(bytes.TrimSpace(payload)) == 0 {
		return true
	}
	switch eventType {
	// response.metadata carries prompt-moderation flags, not generated output. Upstream now sends it
	// between response.in_progress and a server_is_overloaded rejection, so releasing on it leaked
	// the rejection to the client instead of failing over (issue #6856).
	case "response.created", "response.in_progress", "codex.rate_limits", "codex.response.metadata", "response.metadata", "keepalive":
		return true
	case "response.output_item.added":
		return isCodexBufferableOutputItem(payload)
	case "response.content_part.added":
		return isCodexEmptyPart(payload)
	case "response.reasoning_summary_part.added":
		return isCodexEmptyPart(payload)
	default:
		return false
	}
}

// isCodexBufferableOutputItem reports whether an announced output item is one the model produces by
// itself and has not started producing, so nothing is running upstream yet. The emptiness checks
// cover message and reasoning text, tool arguments, and encrypted reasoning. Every other item type
// is released, which covers the server-side operations that may already have been dispatched - a
// web_search_call is announced with status "in_progress" and its searching event follows
// immediately, and failing the attempt over after one would run it again on another credential - and
// errs the same way for anything else this list has not been taught about.
func isCodexBufferableOutputItem(payload []byte) bool {
	item := ojson.GetBytesNoCopy(payload, "item")
	switch item.Get("type").String() {
	case "message":
		return isCodexEmptyContentList(item.Get("content"))
	case "reasoning":
		if item.Get("encrypted_content").String() != "" {
			return false
		}
		return isCodexEmptyContentList(item.Get("summary")) && isCodexEmptyContentList(item.Get("content"))
	case "function_call":
		return item.Get("arguments").String() == ""
	case "custom_tool_call":
		return item.Get("input").String() == ""
	default:
		return false
	}
}

// isCodexEmptyContentList reports whether every entry of an item's content or summary array is a
// textual shape this list knows about and is still empty. An entry whose type is not on the list may
// carry content in a field this check cannot see - an output_audio entry keeps it in "audio" - so it
// is treated as already produced.
func isCodexEmptyContentList(list ojson.Result) bool {
	for _, entry := range list.Array() {
		switch entry.Get("type").String() {
		case "output_text", "summary_text", "text", "reasoning_text":
			if entry.Get("text").String() != "" {
				return false
			}
		case "refusal":
			if entry.Get("refusal").String() != "" {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// isCodexEmptyPart reports whether an announced part is a textual one that is still empty. The part
// type is matched against a closed list for the same reason the event type is: a part shape this
// list has not been taught about may carry content in a field the emptiness check cannot see, so it
// releases the stream instead.
func isCodexEmptyPart(payload []byte) bool {
	part := ojson.GetBytesNoCopy(payload, "part")
	switch part.Get("type").String() {
	case "output_text", "summary_text", "text", "reasoning_text":
		return part.Get("text").String() == ""
	case "refusal":
		return part.Get("refusal").String() == ""
	default:
		return false
	}
}

// observeCodexTokenEvent inspects a stream payload, marks TTFT on the first substantive
// token event, and records the model the upstream reports serving.
func observeCodexTokenEvent(reporter *helps.UsageReporter, payload []byte) {
	helps.ObserveResponsesTokenEvent(reporter, payload)
	reporter.ObserveResponseModel(payload)
}

// newCodexBootstrapOverloadErr reports a buffered overload rejection with its real status.
//
// The status is deliberately produced here instead of in codexTerminalFailureStatus: that mapping
// is shared with the unbuffered path, where the rejection is delivered in-stream and a status
// change would alter cooldown classification and retry-after parsing for everyone. Keeping 503
// scoped to this path means disabling the feature restores the previous behaviour exactly.
func newCodexBootstrapOverloadErr(body []byte) statusErr {
	return newCodexStatusErrWithHeaders(http.StatusServiceUnavailable, parseCodexWebsocketErrorHeaders(body), body)
}

func newCodexBootstrapOverloadErrWithRetryAfter(body []byte, preferredRetryAfter *time.Duration) statusErr {
	err := newCodexStatusErr(http.StatusServiceUnavailable, body)
	if preferredRetryAfter != nil {
		delay := *preferredRetryAfter
		err.retryAfter = &delay
	}
	return err
}

// isCodexOverloadBootstrapFailure reports whether a terminal failure delivered inside an HTTP 200
// stream is a transient capacity rejection that a different credential may be able to serve.
// Only these failures justify replacing the whole attempt during bootstrap; every other terminal
// failure keeps the original in-stream delivery semantics so downstream behaviour is unchanged.
func isCodexOverloadBootstrapFailure(body []byte) bool {
	if isCodexTransientCapacityError(body) {
		return true
	}
	errorType := strings.ToLower(strings.TrimSpace(ojson.GetBytesNoCopy(body, "error.type").String()))
	errorCode := strings.ToLower(strings.TrimSpace(ojson.GetBytesNoCopy(body, "error.code").String()))
	errorMessage := strings.ToLower(strings.TrimSpace(ojson.GetBytesNoCopy(body, "error.message").String()))
	if errorMessage == "" {
		errorMessage = strings.ToLower(strings.TrimSpace(ojson.GetBytesNoCopy(body, "message").String()))
	}
	switch {
	case errorType == "service_unavailable_error", errorCode == "server_is_overloaded":
		return true
	case errorType == "rate_limit_error", errorCode == "rate_limit_exceeded":
		return true
	case (errorType == "server_error" || errorCode == "server_error") && strings.Contains(errorMessage, "you can retry your request"):
		return true
	default:
		return false
	}
}
