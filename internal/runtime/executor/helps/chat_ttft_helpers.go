package helps

import (
	"bytes"

	"github.com/MoeForge/moego/ojson"
)

// IsChatTokenEvent reports whether the given OpenAI-compatible Chat Completions SSE or JSON chunk
// carries substantive output token content (such as text delta, reasoning content, or tool call arguments).
// It filters out container metadata, role announcements, and empty delta frames.
func IsChatTokenEvent(payload []byte) bool {
	payload = bytes.TrimSpace(payload)
	if len(payload) == 0 {
		return false
	}

	// Handle SSE stream terminal marker
	if bytes.Equal(payload, []byte("data: [DONE]")) || bytes.Equal(payload, []byte("[DONE]")) {
		return true
	}

	// Handle SSE line format (e.g., "data: {...}")
	if bytes.HasPrefix(payload, []byte("data:")) {
		prefixLen := len("data:")
		if bytes.HasPrefix(payload, []byte("data: ")) {
			prefixLen = len("data: ")
		}
		payload = bytes.TrimSpace(payload[prefixLen:])
		if len(payload) == 0 {
			return false
		}
		if bytes.Equal(payload, []byte("[DONE]")) {
			return true
		}
	}

	// Terminal error envelope fallback
	if ojson.GetBytesNoCopy(payload, "error.message").Exists() || ojson.GetBytesNoCopy(payload, "error").Exists() {
		return true
	}

	choices := ojson.GetBytesNoCopy(payload, "choices").Array()
	if len(choices) == 0 {
		return false
	}

	for _, choice := range choices {
		// Streaming delta checks
		delta := choice.Get("delta")
		if delta.Exists() {
			if len(delta.Get("content").String()) > 0 {
				return true
			}
			if len(delta.Get("reasoning_content").String()) > 0 {
				return true
			}
			if len(delta.Get("reasoning").String()) > 0 {
				return true
			}
			if len(delta.Get("refusal").String()) > 0 {
				return true
			}
			for _, tc := range delta.Get("tool_calls").Array() {
				if len(tc.Get("function.arguments").String()) > 0 || len(tc.Get("function.name").String()) > 0 {
					return true
				}
				if len(tc.Get("custom.input").String()) > 0 {
					return true
				}
			}
		}

		// Non-streaming / completed message fallback
		message := choice.Get("message")
		if message.Exists() {
			if len(message.Get("content").String()) > 0 {
				return true
			}
			if len(message.Get("reasoning_content").String()) > 0 {
				return true
			}
			if len(message.Get("refusal").String()) > 0 {
				return true
			}
			for _, tc := range message.Get("tool_calls").Array() {
				if len(tc.Get("function.arguments").String()) > 0 || len(tc.Get("function.name").String()) > 0 {
					return true
				}
			}
		}

		// Finish reason terminal fallback
		if len(choice.Get("finish_reason").String()) > 0 {
			return true
		}
	}

	return false
}

// ObserveChatTokenEvent tracks the frame for enabled output timing and records TTFT.
func ObserveChatTokenEvent(reporter *UsageReporter, payload []byte) {
	if reporter != nil && len(payload) > 0 {
		reporter.ObserveResponseModel(payload)
	}
	if reporter == nil || len(payload) == 0 {
		return
	}
	if reporter.outputTimingBegun() {
		ObserveOutputFrame(reporter, OutputProtocolChat, payload)
	}
	if reporter.IsTTFTSet() {
		return
	}
	reporter.ObserveTokenEvent(IsChatTokenEvent(payload))
}

func classifyChatOutputFrame(root ojson.Result, done bool) outputFrame {
	frame := outputFrame{
		terminal:      done,
		terminalError: root.Get("error").Type != ojson.Null || root.Get("response.error").Type != ojson.Null,
		usage:         root.Get("usage").IsObject(),
	}
	switch root.Get("type").String() {
	case "error", "response.error", "response.failed":
		frame.terminalError = true
	}
	frame.terminalError = frame.terminalError || (root.Get("code").Exists() && root.Get("message").Exists())
	for _, choice := range root.Get("choices").Array() {
		delta := choice.Get("delta")
		raw := hasOutputText(delta, "reasoning_content", "reasoning")
		frame.rawReasoning = frame.rawReasoning || raw
		frame.output = frame.output || raw || hasOutputText(delta, "content", "refusal")
		for _, call := range delta.Get("tool_calls").Array() {
			frame.output = frame.output || hasOutputText(call, "function.name", "function.arguments", "custom.name", "custom.input")
		}
		frame.terminal = frame.terminal || hasOutputText(choice, "finish_reason")
	}
	return frame
}
