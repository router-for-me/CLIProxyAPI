package helps

import (
	"bytes"
	"strings"

	"github.com/MoeForge/moego/ojson"
)

// IsGeminiTerminalStreamChunk recognizes terminal output from Gemini stream translators.
func IsGeminiTerminalStreamChunk(chunk []byte) bool {
	for _, line := range bytes.Split(chunk, []byte("\n")) {
		trimmed := bytes.TrimSpace(line)
		if bytes.Equal(trimmed, []byte("data: [DONE]")) || bytes.Equal(trimmed, []byte("[DONE]")) {
			return true
		}
		payload := JSONPayload(line)
		if len(payload) == 0 {
			continue
		}
		eventType := ojson.GetBytesNoCopy(payload, "type").String()
		if eventType == "response.completed" || eventType == "response.incomplete" || eventType == "response.done" || eventType == "message_stop" {
			return true
		}
		for _, path := range []string{
			"choices.0.finish_reason",
			"response.choices.0.finish_reason",
			"candidates.0.finishReason",
			"response.candidates.0.finishReason",
		} {
			if finishReason := ojson.GetBytesNoCopy(payload, path); finishReason.Exists() && strings.TrimSpace(finishReason.String()) != "" {
				return true
			}
		}
	}
	return false
}

// GeminiStreamHasFinishSignal reports whether a Gemini stream payload, bare JSON
// or SSE-framed, carries a finish reason or a prompt block reason.
func GeminiStreamHasFinishSignal(payload []byte) bool {
	if geminiJSONHasFinishSignal(JSONPayload(payload)) {
		return true
	}
	for _, line := range bytes.Split(payload, []byte("\n")) {
		if geminiJSONHasFinishSignal(JSONPayload(line)) {
			return true
		}
	}
	return false
}

func geminiJSONHasFinishSignal(payload []byte) bool {
	if len(payload) == 0 {
		return false
	}
	for _, path := range []string{
		"candidates.#.finishReason",
		"response.candidates.#.finishReason",
		"promptFeedback.blockReason",
		"response.promptFeedback.blockReason",
	} {
		res := ojson.GetBytesNoCopy(payload, path)
		if res.IsArray() {
			for _, item := range res.Array() {
				if strings.TrimSpace(item.String()) != "" {
					return true
				}
			}
		} else if res.Exists() && strings.TrimSpace(res.String()) != "" {
			return true
		}
	}
	return false
}
