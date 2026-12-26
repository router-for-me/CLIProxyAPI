package helps

import (
	"bytes"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
)

const maxSoftErrorSummaryBytes = 256

// DetectHTTP200SoftError inspects an HTTP 200 JSON body for a structured error payload
// such as {"error": {...}}, {"error": "..."}, or {"type": "error", ...}.
// It returns a retryable HTTP status code (from nested status/status_code/code when in
// 400..599, otherwise 502 Bad Gateway), a safe bounded summary message, and true when
// a soft error is detected. No language-specific plaintext heuristics are used.
func DetectHTTP200SoftError(body []byte) (int, string, bool) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' || !json.Valid(trimmed) {
		return 0, "", false
	}

	isSoftError := false
	errorNode := ojson.GetBytesNoCopy(trimmed, "error")
	if errorNode.Exists() && errorNode.Type != ojson.Null {
		if errorNode.IsObject() {
			isSoftError = true
		} else if errorNode.Type == ojson.String && strings.TrimSpace(errorNode.String()) != "" {
			isSoftError = true
		}
	}
	if !isSoftError {
		typeNode := ojson.GetBytesNoCopy(trimmed, "type")
		if typeNode.Exists() && strings.EqualFold(strings.TrimSpace(typeNode.String()), "error") {
			isSoftError = true
		}
	}
	if !isSoftError {
		return 0, "", false
	}

	status := 0
	for _, path := range []string{"error.status", "error.status_code", "error.code", "status", "status_code", "code"} {
		candidate := int(ojson.GetBytesNoCopy(trimmed, path).Int())
		if candidate >= http.StatusBadRequest && candidate <= 599 {
			status = candidate
			break
		}
	}
	if status < http.StatusBadRequest || status > 599 {
		status = http.StatusBadGateway
	}

	msg := extractSoftErrorSummary(trimmed, errorNode)
	return status, msg, true
}

func extractSoftErrorSummary(body []byte, errorNode ojson.Result) string {
	candidates := []string{
		strings.TrimSpace(ojson.GetBytesNoCopy(body, "error.message").String()),
		strings.TrimSpace(ojson.GetBytesNoCopy(body, "message").String()),
	}
	if errorNode.Type == ojson.String {
		candidates = append(candidates, strings.TrimSpace(errorNode.String()))
	}
	candidates = append(candidates, strings.TrimSpace(ojson.GetBytesNoCopy(body, "error.type").String()))

	for _, c := range candidates {
		if c == "" {
			continue
		}
		collapsed := strings.Join(strings.Fields(c), " ")
		if len(collapsed) > maxSoftErrorSummaryBytes {
			return collapsed[:maxSoftErrorSummaryBytes]
		}
		return collapsed
	}
	return "upstream returned HTTP 200 error payload"
}

// HasOpenAICompatContentDelta reports whether an OpenAI-compatible SSE data payload
// contains real model output (non-empty content, reasoning, tool_calls, function_call,
// audio, message.content, or output_text). Role-only, usage-only, empty delta, and
// bare [DONE] frames return false.
func HasOpenAICompatContentDelta(data []byte) bool {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("[DONE]")) || trimmed[0] != '{' || !json.Valid(trimmed) {
		return false
	}

	for _, choice := range ojson.GetBytesNoCopy(trimmed, "choices").Array() {
		delta := choice.Get("delta")
		if delta.Exists() && delta.IsObject() {
			if hasNonEmptyStringOrArray(delta.Get("content")) {
				return true
			}
			if hasNonEmptyStringOrArray(delta.Get("reasoning_content")) {
				return true
			}
			if hasNonEmptyStringOrArray(delta.Get("reasoning")) {
				return true
			}
			if tc := delta.Get("tool_calls"); tc.IsArray() && len(tc.Array()) > 0 {
				return true
			}
			if hasNonEmptyObjectOrString(delta.Get("function_call")) {
				return true
			}
			if hasNonEmptyObjectOrString(delta.Get("audio")) {
				return true
			}
		}

		message := choice.Get("message")
		if message.Exists() && message.IsObject() {
			if hasNonEmptyStringOrArray(message.Get("content")) {
				return true
			}
			if tc := message.Get("tool_calls"); tc.IsArray() && len(tc.Array()) > 0 {
				return true
			}
			if hasNonEmptyObjectOrString(message.Get("function_call")) {
				return true
			}
		}
	}

	if hasNonEmptyStringOrArray(ojson.GetBytesNoCopy(trimmed, "output_text")) {
		return true
	}
	return false
}

func hasNonEmptyStringOrArray(res ojson.Result) bool {
	if !res.Exists() || res.Type == ojson.Null {
		return false
	}
	if res.Type == ojson.String {
		return len(res.String()) > 0
	}
	if res.IsArray() {
		return len(res.Array()) > 0
	}
	return false
}

func hasNonEmptyObjectOrString(res ojson.Result) bool {
	if !res.Exists() || res.Type == ojson.Null {
		return false
	}
	if res.Type == ojson.String {
		return len(res.String()) > 0
	}
	if res.IsObject() {
		return len(res.Map()) > 0
	}
	return false
}
