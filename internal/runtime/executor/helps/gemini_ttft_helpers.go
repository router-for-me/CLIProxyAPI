package helps

import (
	"bytes"

	"github.com/MoeForge/moego/ojson"
)

// IsGeminiTokenEvent reports whether a Google Gemini / Antigravity streaming chunk carries
// substantive output token content (such as text parts, thought traces, or function calls).
// It filters out metadata-only chunks (e.g. standalone usageMetadata) and empty parts.
func IsGeminiTokenEvent(payload []byte) bool {
	payload = bytes.TrimSpace(payload)
	if len(payload) == 0 {
		return false
	}

	// Strip "data:" SSE prefix if present
	if bytes.HasPrefix(payload, []byte("data:")) {
		prefixLen := len("data:")
		if bytes.HasPrefix(payload, []byte("data: ")) {
			prefixLen = len("data: ")
		}
		payload = bytes.TrimSpace(payload[prefixLen:])
		if len(payload) == 0 {
			return false
		}
	}

	// Terminal error fallback
	if ojson.GetBytesNoCopy(payload, "error.message").Exists() || ojson.GetBytesNoCopy(payload, "error").Exists() || ojson.GetBytesNoCopy(payload, "response.error").Exists() {
		return true
	}

	candidatesNode := ojson.GetBytesNoCopy(payload, "candidates")
	if !candidatesNode.Exists() {
		candidatesNode = ojson.GetBytesNoCopy(payload, "response.candidates")
	}
	candidates := candidatesNode.Array()
	if len(candidates) == 0 {
		return false
	}

	for _, candidate := range candidates {
		// Inspect content parts
		parts := candidate.Get("content.parts").Array()
		for _, part := range parts {
			if len(part.Get("text").String()) > 0 {
				return true
			}
			if len(part.Get("thoughtText").String()) > 0 {
				return true
			}
			if thought := part.Get("thought"); thought.Type == ojson.String && len(thought.String()) > 0 {
				return true
			}
			if len(part.Get("functionCall.name").String()) > 0 {
				return true
			}
			if len(part.Get("inlineData.data").String()) > 0 {
				return true
			}
		}

		// Terminal finishReason fallback (e.g., STOP, MAX_TOKENS, SAFETY)
		if len(candidate.Get("finishReason").String()) > 0 {
			return true
		}
	}

	return false
}

// ObserveGeminiTokenEvent tracks the frame for enabled output timing and records TTFT.
func ObserveGeminiTokenEvent(reporter *UsageReporter, payload []byte) {
	if reporter != nil && len(payload) > 0 {
		reporter.ObserveResponseModel(payload)
	}
	if reporter == nil || len(payload) == 0 {
		return
	}
	if reporter.outputTimingBegun() {
		ObserveOutputFrame(reporter, OutputProtocolGemini, payload)
	}
	if reporter.IsTTFTSet() {
		return
	}
	reporter.ObserveTokenEvent(IsGeminiTokenEvent(payload))
}

func classifyGeminiOutputFrame(root ojson.Result) outputFrame {
	frame := outputFrame{
		terminalError: root.Get("error").Type != ojson.Null || root.Get("response.error").Type != ojson.Null,
		usage:         root.Get("usageMetadata").IsObject() || root.Get("usage_metadata").IsObject() || root.Get("response.usageMetadata").IsObject(),
	}
	candidates := root.Get("candidates")
	if !candidates.Exists() {
		candidates = root.Get("response.candidates")
	}
	for _, candidate := range candidates.Array() {
		for _, part := range candidate.Get("content.parts").Array() {
			text := hasOutputText(part, "text")
			summary := hasOutputText(part, "thoughtText", "thought") || (text && part.Get("thought").Type == ojson.True)
			frame.summaryReasoning = frame.summaryReasoning || summary
			frame.output = frame.output || text || summary || hasOutputText(part, "functionCall.name", "inlineData.data")
			frame.output = frame.output || len(part.Get("functionCall.args").Map()) > 0
		}
		frame.terminal = frame.terminal || hasOutputText(candidate, "finishReason")
	}
	return frame
}
