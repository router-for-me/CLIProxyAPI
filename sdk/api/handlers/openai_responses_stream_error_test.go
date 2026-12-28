package handlers

import (
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
)

func TestBuildOpenAIResponsesStreamErrorChunk(t *testing.T) {
	chunk := BuildOpenAIResponsesStreamErrorChunk(http.StatusInternalServerError, "unexpected EOF", 0)
	var payload map[string]any
	if err := json.Unmarshal(chunk, &payload); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if payload["type"] != "error" {
		t.Fatalf("type = %v, want %q", payload["type"], "error")
	}
	errorObj, ok := payload["error"].(map[string]any)
	if !ok {
		t.Fatalf("error is not an object: %v", payload["error"])
	}
	if errorObj["code"] != "internal_server_error" {
		t.Fatalf("code = %v, want %q", errorObj["code"], "internal_server_error")
	}
	if errorObj["message"] != "unexpected EOF" {
		t.Fatalf("message = %v, want %q", errorObj["message"], "unexpected EOF")
	}
	if payload["sequence_number"] != float64(0) {
		t.Fatalf("sequence_number = %v, want %v", payload["sequence_number"], 0)
	}
}

func TestBuildOpenAIResponsesStreamErrorChunkExtractsHTTPErrorBody(t *testing.T) {
	chunk := BuildOpenAIResponsesStreamErrorChunk(
		http.StatusInternalServerError,
		`{"error":{"message":"oops","type":"server_error","code":"internal_server_error"}}`,
		0,
	)
	var payload map[string]any
	if err := json.Unmarshal(chunk, &payload); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if payload["type"] != "error" {
		t.Fatalf("type = %v, want %q", payload["type"], "error")
	}
	errorObj, ok := payload["error"].(map[string]any)
	if !ok {
		t.Fatalf("error is not an object: %v", payload["error"])
	}
	if errorObj["code"] != "internal_server_error" {
		t.Fatalf("code = %v, want %q", errorObj["code"], "internal_server_error")
	}
	if errorObj["message"] != "oops" {
		t.Fatalf("message = %v, want %q", errorObj["message"], "oops")
	}
	if errorObj["type"] != "server_error" {
		t.Fatalf("error.type = %v, want %q", errorObj["type"], "server_error")
	}
}

func TestBuildOpenAIResponsesStreamErrorChunkPreservesNestedError(t *testing.T) {
	errText := `{"error":{"type":"invalid_request","code":"cyber_policy","message":"This content was flagged for possible cybersecurity risk.","param":null}}`
	chunk := BuildOpenAIResponsesStreamErrorChunk(http.StatusBadRequest, errText, 2)
	var payload struct {
		Type           string         `json:"type"`
		Error          map[string]any `json:"error"`
		SequenceNumber int            `json:"sequence_number"`
	}
	if err := json.Unmarshal(chunk, &payload); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if payload.Type != "error" {
		t.Fatalf("type = %q, want %q", payload.Type, "error")
	}
	if payload.SequenceNumber != 2 {
		t.Fatalf("sequence_number = %d, want 2", payload.SequenceNumber)
	}
	if payload.Error["type"] != "invalid_request" {
		t.Fatalf("error.type = %v, want invalid_request", payload.Error["type"])
	}
	if payload.Error["code"] != "cyber_policy" {
		t.Fatalf("error.code = %v, want cyber_policy", payload.Error["code"])
	}
	if payload.Error["message"] != "This content was flagged for possible cybersecurity risk." {
		t.Fatalf("error.message = %v", payload.Error["message"])
	}
	if param, exists := payload.Error["param"]; !exists || param != nil {
		t.Fatalf("error.param = %v, want nil", param)
	}
}

func TestBuildOpenAIResponsesStreamErrorChunkPreservesCustomAndEmptyFields(t *testing.T) {
	// Preserves empty error object {}
	emptyChunk := BuildOpenAIResponsesStreamErrorChunk(http.StatusBadRequest, `{"error":{}}`, 0)
	var emptyPayload struct {
		Type           string         `json:"type"`
		Error          map[string]any `json:"error"`
		SequenceNumber int            `json:"sequence_number"`
	}
	if err := json.Unmarshal(emptyChunk, &emptyPayload); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(emptyPayload.Error) != 0 {
		t.Fatalf("expected empty error object, got %v", emptyPayload.Error)
	}

	// Preserves custom fields and types without dropping
	customText := `{"error":{"type":"custom_type","code":"custom_code","custom_key":"custom_val","is_flag":true,"count":42}}`
	customChunk := BuildOpenAIResponsesStreamErrorChunk(http.StatusBadRequest, customText, 5)
	var customPayload struct {
		Type           string         `json:"type"`
		Error          map[string]any `json:"error"`
		SequenceNumber int            `json:"sequence_number"`
	}
	if err := json.Unmarshal(customChunk, &customPayload); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if customPayload.SequenceNumber != 5 {
		t.Fatalf("sequence_number = %d, want 5", customPayload.SequenceNumber)
	}
	if customPayload.Error["custom_key"] != "custom_val" {
		t.Fatalf("custom_key = %v, want custom_val", customPayload.Error["custom_key"])
	}
	if customPayload.Error["is_flag"] != true {
		t.Fatalf("is_flag = %v, want true", customPayload.Error["is_flag"])
	}
	if customPayload.Error["count"] != float64(42) {
		t.Fatalf("count = %v, want 42", customPayload.Error["count"])
	}
}

func TestBuildOpenAIResponsesStreamErrorChunkPrioritizesPayloadSequenceNumber(t *testing.T) {
	errText := `{"error":{"type":"invalid_request","code":"blocked"},"sequence_number":7}`
	chunk := BuildOpenAIResponsesStreamErrorChunk(http.StatusBadRequest, errText, 2)
	var payload struct {
		Type           string         `json:"type"`
		Error          map[string]any `json:"error"`
		SequenceNumber int            `json:"sequence_number"`
	}
	if err := json.Unmarshal(chunk, &payload); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if payload.SequenceNumber != 7 {
		t.Fatalf("sequence_number = %d, want 7 (from payload)", payload.SequenceNumber)
	}
}

func TestBuildOpenAIResponsesStreamFailedChunkPreservesNestedError(t *testing.T) {
	chunk := BuildOpenAIResponsesStreamFailedChunk(
		http.StatusBadRequest,
		`{"error":{"type":"invalid_request","code":"cyber_policy","message":"blocked","param":null}}`,
		0,
	)

	var payload struct {
		Type           string `json:"type"`
		SequenceNumber int    `json:"sequence_number"`
		Response       struct {
			Status string `json:"status"`
			Error  struct {
				Type    string `json:"type"`
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		} `json:"response"`
	}
	if err := json.Unmarshal(chunk, &payload); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if payload.Type != "response.failed" {
		t.Fatalf("type = %q, want %q", payload.Type, "response.failed")
	}
	if payload.SequenceNumber != 0 {
		t.Fatalf("sequence_number = %d, want 0", payload.SequenceNumber)
	}
	if payload.Response.Status != "failed" {
		t.Fatalf("response.status = %q, want %q", payload.Response.Status, "failed")
	}
	if payload.Response.Error.Type != "invalid_request" {
		t.Fatalf("response.error.type = %q, want %q", payload.Response.Error.Type, "invalid_request")
	}
	if payload.Response.Error.Code != "cyber_policy" {
		t.Fatalf("response.error.code = %q, want %q", payload.Response.Error.Code, "cyber_policy")
	}
	if payload.Response.Error.Message != "blocked" {
		t.Fatalf("response.error.message = %q, want %q", payload.Response.Error.Message, "blocked")
	}
}

func TestBuildOpenAIResponsesStreamFailedChunkPrioritizesPayloadSequenceNumber(t *testing.T) {
	chunk := BuildOpenAIResponsesStreamFailedChunk(
		http.StatusBadRequest,
		`{"error":{"type":"invalid_request","code":"cyber_policy","message":"blocked"},"sequence_number":7}`,
		2,
	)

	var payload struct {
		Type           string `json:"type"`
		SequenceNumber int    `json:"sequence_number"`
	}
	if err := json.Unmarshal(chunk, &payload); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if payload.SequenceNumber != 7 {
		t.Fatalf("sequence_number = %d, want 7 (from payload over arg 2)", payload.SequenceNumber)
	}
}

func TestBuildOpenAIResponsesStreamErrorChunkPreservesLargeIntPrecision(t *testing.T) {
	errText := `{"error":{"type":"invalid_request","code":"blocked","request_id":9007199254740993}}`
	chunk := BuildOpenAIResponsesStreamErrorChunk(http.StatusBadRequest, errText, 0)
	raw := string(chunk)
	if !strings.Contains(raw, "9007199254740993") {
		t.Fatalf("large integer precision was lost in error chunk: %s", raw)
	}
	if strings.Contains(raw, "9007199254740992") {
		t.Fatalf("large integer was corrupted by float64 in error chunk: %s", raw)
	}

	failedChunk := BuildOpenAIResponsesStreamFailedChunk(http.StatusBadRequest, errText, 0)
	failedRaw := string(failedChunk)
	if !strings.Contains(failedRaw, "9007199254740993") {
		t.Fatalf("large integer precision was lost in failed chunk: %s", failedRaw)
	}
	if strings.Contains(failedRaw, "9007199254740992") {
		t.Fatalf("large integer was corrupted by float64 in failed chunk: %s", failedRaw)
	}
}

func TestBuildOpenAIResponsesStreamErrorChunkRequestTimeoutIsServerError(t *testing.T) {
	chunk := BuildOpenAIResponsesStreamErrorChunk(http.StatusRequestTimeout, "stream disconnected before completion", 0)
	var payload struct {
		Type           string         `json:"type"`
		Error          map[string]any `json:"error"`
		SequenceNumber int            `json:"sequence_number"`
	}
	if errUnmarshal := json.Unmarshal(chunk, &payload); errUnmarshal != nil {
		t.Fatalf("unmarshal: %v", errUnmarshal)
	}
	if payload.Type != "error" {
		t.Fatalf("type = %q, want %q", payload.Type, "error")
	}
	if got := payload.Error["code"]; got != "request_timeout" {
		t.Fatalf("error.code = %v, want %q", got, "request_timeout")
	}
	if got := payload.Error["type"]; got != "server_error" {
		t.Fatalf("error.type = %v, want %q", got, "server_error")
	}

	failedChunk := BuildOpenAIResponsesStreamFailedChunk(http.StatusRequestTimeout, "stream disconnected before completion", 0)
	var failedPayload struct {
		Type     string `json:"type"`
		Response struct {
			Status string         `json:"status"`
			Error  map[string]any `json:"error"`
		} `json:"response"`
	}
	if errUnmarshal := json.Unmarshal(failedChunk, &failedPayload); errUnmarshal != nil {
		t.Fatalf("unmarshal: %v", errUnmarshal)
	}
	if got := failedPayload.Response.Error["code"]; got != "request_timeout" {
		t.Fatalf("failed.response.error.code = %v, want %q", got, "request_timeout")
	}
	if got := failedPayload.Response.Error["type"]; got != "server_error" {
		t.Fatalf("failed.response.error.type = %v, want %q", got, "server_error")
	}
}

func TestBuildOpenAIResponsesStreamChunksMapAnthropicPromptTooLongToContextLengthExceeded(t *testing.T) {
	errText := `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 210000 tokens > 200000 maximum"}}`

	chunk := BuildOpenAIResponsesStreamErrorChunk(http.StatusBadRequest, errText, 0)
	var payload struct {
		Type  string         `json:"type"`
		Error map[string]any `json:"error"`
	}
	if errUnmarshal := json.Unmarshal(chunk, &payload); errUnmarshal != nil {
		t.Fatalf("unmarshal error chunk: %v", errUnmarshal)
	}
	if got := payload.Error["code"]; got != "context_length_exceeded" {
		t.Fatalf("error.code = %v, want %q; raw=%s", got, "context_length_exceeded", string(chunk))
	}
	if got := payload.Error["type"]; got != "invalid_request_error" {
		t.Fatalf("error.type = %v, want %q", got, "invalid_request_error")
	}
	if got := payload.Error["message"]; got != "prompt is too long: 210000 tokens > 200000 maximum" {
		t.Fatalf("error.message = %v", got)
	}

	failedChunk := BuildOpenAIResponsesStreamFailedChunk(http.StatusBadRequest, errText, 0)
	var failedPayload struct {
		Type     string `json:"type"`
		Response struct {
			Status string         `json:"status"`
			Error  map[string]any `json:"error"`
		} `json:"response"`
	}
	if errUnmarshal := json.Unmarshal(failedChunk, &failedPayload); errUnmarshal != nil {
		t.Fatalf("unmarshal failed chunk: %v", errUnmarshal)
	}
	if got := failedPayload.Response.Error["code"]; got != "context_length_exceeded" {
		t.Fatalf("failed.response.error.code = %v, want %q; raw=%s", got, "context_length_exceeded", string(failedChunk))
	}
	if got := failedPayload.Response.Error["type"]; got != "invalid_request_error" {
		t.Fatalf("failed.response.error.type = %v, want %q", got, "invalid_request_error")
	}

	// Existing code must be preserved.
	withCode := BuildOpenAIResponsesStreamFailedChunk(
		http.StatusBadRequest,
		`{"type":"error","error":{"type":"invalid_request_error","code":"custom_code","message":"prompt is too long: 210000 tokens > 200000 maximum"}}`,
		0,
	)
	var withCodePayload struct {
		Response struct {
			Error map[string]any `json:"error"`
		} `json:"response"`
	}
	if errUnmarshal := json.Unmarshal(withCode, &withCodePayload); errUnmarshal != nil {
		t.Fatalf("unmarshal withCode chunk: %v", errUnmarshal)
	}
	if got := withCodePayload.Response.Error["code"]; got != "custom_code" {
		t.Fatalf("failed.response.error.code with existing code = %v, want %q", got, "custom_code")
	}

	// Unrelated invalid_request_error without a code remains unchanged.
	otherErr := BuildOpenAIResponsesStreamFailedChunk(
		http.StatusBadRequest,
		`{"type":"error","error":{"type":"invalid_request_error","message":"messages.0.content: Field required"}}`,
		0,
	)
	var otherPayload struct {
		Response struct {
			Error map[string]any `json:"error"`
		} `json:"response"`
	}
	if errUnmarshal := json.Unmarshal(otherErr, &otherPayload); errUnmarshal != nil {
		t.Fatalf("unmarshal otherErr chunk: %v", errUnmarshal)
	}
	if _, hasCode := otherPayload.Response.Error["code"]; hasCode {
		t.Fatalf("unrelated invalid_request_error unexpectedly gained code: %v", otherPayload.Response.Error)
	}
}

func TestBuildOpenAIResponsesStreamErrorChunk_BodyErrorLayoutAndBlankPolicyFallback(t *testing.T) {
	bodyWrapped := BuildOpenAIResponsesStreamErrorChunk(
		http.StatusBadRequest,
		`{"type":"error","body":{"error":{"code":"bio_policy","message":"   "}},"sequence_number":9}`,
		1,
	)
	var chunk openAIResponsesStreamErrorChunk
	if err := json.Unmarshal(bodyWrapped, &chunk); err != nil {
		t.Fatalf("unmarshal error chunk: %v (%s)", err, bodyWrapped)
	}
	if chunk.SequenceNumber != 9 {
		t.Fatalf("sequence_number = %d, want 9", chunk.SequenceNumber)
	}
	if chunk.Error["code"] != "bio_policy" {
		t.Fatalf("error.code = %v, want bio_policy", chunk.Error["code"])
	}
	if chunk.Error["message"] != "This content was flagged for possible biological risk." {
		t.Fatalf("error.message = %v, want official bio_policy fallback", chunk.Error["message"])
	}

	genericPolicy := BuildOpenAIResponsesStreamErrorChunk(
		http.StatusBadRequest,
		`{"error":{"code":"content_policy_violation","message":"   "}}`,
		2,
	)
	var genericChunk openAIResponsesStreamErrorChunk
	if err := json.Unmarshal(genericPolicy, &genericChunk); err != nil {
		t.Fatalf("unmarshal generic policy chunk: %v", err)
	}
	if genericChunk.Error["message"] != "content_policy_violation" {
		t.Fatalf("error.message = %v, want content_policy_violation", genericChunk.Error["message"])
	}

	for _, body := range []string{
		`{"code":"cyberPolicy"}`,
		`{"code":"cyberPolicy","message":"   "}`,
		`{"error":{"code":"cyberPolicy"}}`,
		`{"error":{"code":"cyberPolicy","message":"   "}}`,
	} {
		legacy := BuildOpenAIResponsesStreamErrorChunk(http.StatusBadGateway, body, 0)
		if got := ojson.GetBytesNoCopy(legacy, "error.message").String(); got != "cyberPolicy" {
			t.Errorf("error.message for %s = %q, want cyberPolicy", body, got)
		}
		failed := BuildOpenAIResponsesStreamFailedChunk(http.StatusBadGateway, body, 0)
		if got := ojson.GetBytesNoCopy(failed, "response.error.message").String(); got != "cyberPolicy" {
			t.Errorf("response.error.message for %s = %q, want cyberPolicy", body, got)
		}
	}

	scalarBody := BuildOpenAIResponsesStreamErrorChunk(
		http.StatusServiceUnavailable,
		`{"type":"error","body":{"error":"model is at capacity"},"sequence_number":4}`,
		0,
	)
	var scalarChunk openAIResponsesStreamErrorChunk
	if err := json.Unmarshal(scalarBody, &scalarChunk); err != nil {
		t.Fatalf("unmarshal scalar body chunk: %v", err)
	}
	if scalarChunk.SequenceNumber != 4 {
		t.Fatalf("sequence_number = %d, want 4", scalarChunk.SequenceNumber)
	}
	if scalarChunk.Error["message"] != "model is at capacity" {
		t.Fatalf("error.message = %v, want scalar message", scalarChunk.Error["message"])
	}

	scalarFailed := BuildOpenAIResponsesStreamFailedChunk(
		http.StatusServiceUnavailable,
		`{"error":"model is at capacity","sequence_number":6}`,
		0,
	)
	var failedPayload struct {
		SequenceNumber int `json:"sequence_number"`
		Response       struct {
			Error map[string]any `json:"error"`
		} `json:"response"`
	}
	if err := json.Unmarshal(scalarFailed, &failedPayload); err != nil {
		t.Fatalf("unmarshal scalar failed chunk: %v", err)
	}
	if failedPayload.SequenceNumber != 6 || failedPayload.Response.Error["message"] != "model is at capacity" {
		t.Fatalf("unexpected scalar failed payload: %+v", failedPayload)
	}
}

func TestBuildOpenAIResponsesStreamErrorChunk_DevinContentPolicyUsesUnauthorizedClient(t *testing.T) {
	const devinPolicyMsg = "devin upstream error (permission_denied): Your request was blocked by our content policy. Please remove sensitive or unsafe content from your prompt, memories, and other settings and try again."

	errChunkBytes := BuildOpenAIResponsesStreamErrorChunk(http.StatusForbidden, devinPolicyMsg, 1)
	var errChunk openAIResponsesStreamErrorChunk
	if errUnmarshal := json.Unmarshal(errChunkBytes, &errChunk); errUnmarshal != nil {
		t.Fatalf("unmarshal error chunk: %v", errUnmarshal)
	}
	if errChunk.Error["code"] != "unauthorized_client" {
		t.Fatalf("error.code = %v, want unauthorized_client (chunk=%s)", errChunk.Error["code"], string(errChunkBytes))
	}

	failedChunkBytes := BuildOpenAIResponsesStreamFailedChunk(http.StatusForbidden, devinPolicyMsg, 2)
	var failedPayload struct {
		Response struct {
			Error map[string]any `json:"error"`
		} `json:"response"`
	}
	if errUnmarshal := json.Unmarshal(failedChunkBytes, &failedPayload); errUnmarshal != nil {
		t.Fatalf("unmarshal failed chunk: %v", errUnmarshal)
	}
	if failedPayload.Response.Error["code"] != "unauthorized_client" {
		t.Fatalf("response.error.code = %v, want unauthorized_client (chunk=%s)", failedPayload.Response.Error["code"], string(failedChunkBytes))
	}

	genericChunkBytes := BuildOpenAIResponsesStreamErrorChunk(http.StatusForbidden, "forbidden", 3)
	var genericChunk openAIResponsesStreamErrorChunk
	if errUnmarshal := json.Unmarshal(genericChunkBytes, &genericChunk); errUnmarshal != nil {
		t.Fatalf("unmarshal generic chunk: %v", errUnmarshal)
	}
	if genericChunk.Error["code"] != "insufficient_quota" {
		t.Fatalf("generic 403 error.code = %v, want insufficient_quota (chunk=%s)", genericChunk.Error["code"], string(genericChunkBytes))
	}

	nonDevinChunkBytes := BuildOpenAIResponsesStreamErrorChunk(http.StatusForbidden, "permission_denied: Your request was blocked by our content policy.", 4)
	var nonDevinChunk openAIResponsesStreamErrorChunk
	if errUnmarshal := json.Unmarshal(nonDevinChunkBytes, &nonDevinChunk); errUnmarshal != nil {
		t.Fatalf("unmarshal non-devin chunk: %v", errUnmarshal)
	}
	if nonDevinChunk.Error["code"] != "insufficient_quota" {
		t.Fatalf("non-devin 403 error.code = %v, want insufficient_quota (chunk=%s)", nonDevinChunk.Error["code"], string(nonDevinChunkBytes))
	}
}

func TestBuildOpenAIResponsesStreamErrorChunk_CloudflareSignatureBlockUsesUnauthorizedClient(t *testing.T) {
	const cf1010Msg = "error code: 1010"

	errChunkBytes := BuildOpenAIResponsesStreamErrorChunk(http.StatusForbidden, cf1010Msg, 1)
	var errChunk openAIResponsesStreamErrorChunk
	if errUnmarshal := json.Unmarshal(errChunkBytes, &errChunk); errUnmarshal != nil {
		t.Fatalf("unmarshal error chunk: %v", errUnmarshal)
	}
	if errChunk.Error["code"] != "unauthorized_client" {
		t.Fatalf("error.code = %v, want unauthorized_client (chunk=%s)", errChunk.Error["code"], string(errChunkBytes))
	}

	failedChunkBytes := BuildOpenAIResponsesStreamFailedChunk(http.StatusForbidden, cf1010Msg, 2)
	var failedPayload struct {
		Response struct {
			Error map[string]any `json:"error"`
		} `json:"response"`
	}
	if errUnmarshal := json.Unmarshal(failedChunkBytes, &failedPayload); errUnmarshal != nil {
		t.Fatalf("unmarshal failed chunk: %v", errUnmarshal)
	}
	if failedPayload.Response.Error["code"] != "unauthorized_client" {
		t.Fatalf("response.error.code = %v, want unauthorized_client (chunk=%s)", failedPayload.Response.Error["code"], string(failedChunkBytes))
	}

	collisionChunkBytes := BuildOpenAIResponsesStreamErrorChunk(http.StatusForbidden, "error code: 10100", 3)
	var collisionChunk openAIResponsesStreamErrorChunk
	if errUnmarshal := json.Unmarshal(collisionChunkBytes, &collisionChunk); errUnmarshal != nil {
		t.Fatalf("unmarshal collision chunk: %v", errUnmarshal)
	}
	if collisionChunk.Error["code"] != "insufficient_quota" {
		t.Fatalf("collision 403 error.code = %v, want insufficient_quota (chunk=%s)", collisionChunk.Error["code"], string(collisionChunkBytes))
	}
}
