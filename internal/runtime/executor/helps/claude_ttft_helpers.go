package helps

import (
	"bytes"

	"github.com/MoeForge/moego/ojson"
)

// IsClaudeTokenEvent reports whether an Anthropic Messages SSE chunk carries
// substantive output token content (such as text delta, thinking delta, or tool input delta).
// It filters out message_start, ping, content_block_stop, and empty containers.
func IsClaudeTokenEvent(payload []byte) bool {
	payload = bytes.TrimSpace(payload)
	if len(payload) == 0 {
		return false
	}

	// Strip "event: ..." line if present in multi-line SSE buffer
	if bytes.HasPrefix(payload, []byte("event:")) {
		if idx := bytes.IndexByte(payload, '\n'); idx != -1 {
			payload = bytes.TrimSpace(payload[idx+1:])
		}
	}

	// Handle SSE data line prefix (e.g., "data: {...}")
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

	eventType := ojson.GetBytesNoCopy(payload, "type").String()
	switch eventType {
	// Substantive streaming block deltas
	case "content_block_delta":
		delta := ojson.GetBytesNoCopy(payload, "delta")
		if len(delta.Get("text").String()) > 0 {
			return true
		}
		if len(delta.Get("thinking").String()) > 0 {
			return true
		}
		if len(delta.Get("partial_json").String()) > 0 {
			return true
		}
		if len(delta.Get("signature").String()) > 0 {
			return true
		}
		return false

	// Initial block start when populated upfront
	case "content_block_start":
		cb := ojson.GetBytesNoCopy(payload, "content_block")
		if len(cb.Get("text").String()) > 0 || len(cb.Get("thinking").String()) > 0 {
			return true
		}
		return false

	// Terminal completion events fallback
	case "message_delta":
		return len(ojson.GetBytesNoCopy(payload, "delta.stop_reason").String()) > 0
	case "message_stop", "error":
		return true

	// Handshake metadata and container boundaries
	case "message_start", "ping", "content_block_stop":
		return false

	default:
		// Non-streaming / complete message payload fallback
		if ojson.GetBytesNoCopy(payload, "content").IsArray() {
			for _, block := range ojson.GetBytesNoCopy(payload, "content").Array() {
				if len(block.Get("text").String()) > 0 || len(block.Get("thinking").String()) > 0 {
					return true
				}
				if block.Get("type").String() == "tool_use" && len(block.Get("name").String()) > 0 {
					return true
				}
			}
		}
		return false
	}
}

// ObserveClaudeTokenEvent tracks the frame for enabled output timing and records TTFT.
func ObserveClaudeTokenEvent(reporter *UsageReporter, payload []byte) {
	if reporter != nil && len(payload) > 0 {
		reporter.ObserveResponseModel(payload)
	}
	if reporter == nil || len(payload) == 0 {
		return
	}
	if reporter.outputTimingBegun() {
		ObserveOutputFrame(reporter, OutputProtocolClaude, payload)
	}
	if reporter.IsTTFTSet() {
		return
	}
	reporter.ObserveTokenEvent(IsClaudeTokenEvent(payload))
}

type claudeThinkingBlock struct {
	text      bool
	signature bool
}

func (t *outputTimingTracker) classifyClaudeOutputFrame(root ojson.Result) outputFrame {
	frame := outputFrame{usage: root.Get("usage").IsObject() || root.Get("message.usage").IsObject()}
	index := root.Get("index").Int()
	var signature bool
	switch root.Get("type").String() {
	case "content_block_start":
		block := root.Get("content_block")
		frame.summaryReasoning = hasOutputText(block, "thinking")
		frame.output = frame.summaryReasoning || hasOutputText(block, "text")
		switch block.Get("type").String() {
		case "redacted_thinking":
			frame.opaqueReasoning = true
		case "tool_use", "server_tool_use":
			frame.output = hasOutputText(block, "name")
		}
	case "content_block_delta":
		delta := root.Get("delta")
		if delta.Get("type").String() == "signature_delta" {
			signature = hasOutputText(delta, "signature")
		} else {
			frame.summaryReasoning = hasOutputText(delta, "thinking")
			frame.output = frame.summaryReasoning || hasOutputText(delta, "text", "partial_json")
		}
	case "content_block_stop":
		block := t.claudeThinking[index]
		frame.opaqueReasoning = block.signature && !block.text
		delete(t.claudeThinking, index)
	case "message_stop":
		frame.terminal = true
	case "error":
		frame.terminalError = true
	}
	if frame.summaryReasoning || signature {
		if t.claudeThinking == nil {
			t.claudeThinking = make(map[int64]claudeThinkingBlock)
		}
		block := t.claudeThinking[index]
		block.text = block.text || frame.summaryReasoning
		block.signature = block.signature || signature
		t.claudeThinking[index] = block
	}
	return frame
}
