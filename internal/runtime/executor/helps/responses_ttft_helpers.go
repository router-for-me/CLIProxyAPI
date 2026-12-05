package helps

import (
	"bytes"
	"strings"

	"github.com/MoeForge/moego/ojson"
)

// IsResponsesTokenEvent reports whether the given OpenAI/xAI Responses API WebSocket or SSE event
// payload carries an actual output token, reasoning trace, tool call argument, or multimodal delta,
// according to the official Responses API streaming / websocket specification plus Codex-compatible private events.
func IsResponsesTokenEvent(payload []byte) bool {
	payload = bytes.TrimSpace(payload)
	if len(payload) == 0 {
		return false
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
	}

	eventType := ojson.GetBytesNoCopy(payload, "type").String()
	switch eventType {
	// Substantive text, reasoning, and tool argument streaming deltas
	case "response.reasoning_summary_text.delta",
		"response.reasoning.delta",
		"response.reasoning_text.delta",
		"response.output_text.delta",
		"response.text.delta",
		"response.function_call_arguments.delta",
		"response.custom_tool_call_input.delta",
		"response.code_interpreter_call_code.delta",
		"response.mcp_call_arguments.delta",
		"response.shell_call_command.delta",
		"response.refusal.delta",
		"response.audio.transcript.delta":
		return len(ojson.GetBytesNoCopy(payload, "delta").String()) > 0

	// Multimodal streaming deltas (audio and image generation preview)
	case "response.audio.delta":
		return len(ojson.GetBytesNoCopy(payload, "delta").String()) > 0 || len(ojson.GetBytesNoCopy(payload, "data").String()) > 0
	case "response.image_generation_call.partial_image":
		return len(ojson.GetBytesNoCopy(payload, "partial_image_b64").String()) > 0

	// Shell call command added event when command is populated upfront
	case "response.shell_call_command.added":
		return len(ojson.GetBytesNoCopy(payload, "command").String()) > 0

	// Single-chunk / non-stream completed items
	case "response.reasoning_summary_text.done",
		"response.reasoning_text.done",
		"response.output_text.done":
		return len(ojson.GetBytesNoCopy(payload, "text").String()) > 0
	case "response.refusal.done":
		return len(ojson.GetBytesNoCopy(payload, "refusal").String()) > 0
	case "response.function_call_arguments.done",
		"response.mcp_call_arguments.done":
		return len(ojson.GetBytesNoCopy(payload, "arguments").String()) > 0
	case "response.custom_tool_call_input.done":
		return len(ojson.GetBytesNoCopy(payload, "input").String()) > 0
	case "response.code_interpreter_call_code.done":
		return len(ojson.GetBytesNoCopy(payload, "code").String()) > 0
	case "response.shell_call_command.done":
		return len(ojson.GetBytesNoCopy(payload, "command").String()) > 0
	case "response.reasoning_summary_part.done":
		return len(ojson.GetBytesNoCopy(payload, "part.text").String()) > 0
	case "response.content_part.done":
		return len(ojson.GetBytesNoCopy(payload, "part.text").String()) > 0 || len(ojson.GetBytesNoCopy(payload, "part.refusal").String()) > 0
	case "response.output_item.done":
		itemType := ojson.GetBytesNoCopy(payload, "item.type").String()
		switch itemType {
		case "function_call":
			return len(ojson.GetBytesNoCopy(payload, "item.arguments").String()) > 0
		case "custom_tool_call":
			return len(ojson.GetBytesNoCopy(payload, "item.input").String()) > 0
		case "reasoning":
			for _, field := range []string{"item.summary", "item.content"} {
				for _, part := range ojson.GetBytesNoCopy(payload, field).Array() {
					text := part.Get("text")
					if text.Type == ojson.String && text.String() != "" {
						return true
					}
				}
			}
		case "message":
			for _, content := range ojson.GetBytesNoCopy(payload, "item.content").Array() {
				if len(content.Get("text").String()) > 0 || len(content.Get("refusal").String()) > 0 {
					return true
				}
			}
		}
		return false

	// Terminal events fallback to guarantee TTFT is never missed on truncated, failed, or fast turns
	case "response.completed",
		"response.done",
		"response.incomplete",
		"response.failed",
		"error":
		return true

	// All other container lifecycles (added, created, in_progress, search state machines, metadata)
	default:
		return false
	}
}

// ObserveResponsesTokenEvent tracks the frame for enabled output timing and records TTFT.
func ObserveResponsesTokenEvent(reporter *UsageReporter, payload []byte) {
	if reporter != nil && reporter.outputTimingBegun() {
		ObserveOutputFrame(reporter, OutputProtocolResponses, payload)
	}
	ObserveResponsesTTFT(reporter, payload)
}

// ObserveResponsesTTFT records the response model and observes the event for TTFT.
func ObserveResponsesTTFT(reporter *UsageReporter, payload []byte) {
	if reporter == nil || len(payload) == 0 {
		return
	}
	reporter.ObserveResponseModel(payload)
	if reporter.IsTTFTSet() {
		return
	}
	reporter.ObserveTokenEvent(IsResponsesTokenEvent(payload))
}

func classifyResponsesOutputFrame(root ojson.Result, payload []byte, hasPriorOutput bool) outputFrame {
	frame := outputFrame{usage: root.Get("response.usage").IsObject()}
	event := CodexResponseEventType(payload)
	switch event {
	case "response.completed", "response.done", "response.incomplete":
		frame.terminalError = event == "response.incomplete"
		frame.terminal = !frame.terminalError
		frame.outputDone = !hasPriorOutput && hasResponsesTerminalOutput(root.Get("response.output"))
	case "response.failed", "error":
		frame.terminalError = true
	case "response.reasoning_text.delta", "response.reasoning.delta":
		frame.rawReasoning = hasOutputText(root, "delta")
		frame.output = frame.rawReasoning
	case "response.reasoning_summary_text.delta":
		frame.summaryReasoning = hasOutputText(root, "delta")
		frame.output = frame.summaryReasoning
	case "response.reasoning_text.done":
		frame.rawReasoning = hasOutputText(root, "text")
		frame.outputDone = frame.rawReasoning
	case "response.reasoning_summary_text.done", "response.reasoning_summary_part.done":
		frame.summaryReasoning = hasOutputText(root, "text", "part.text")
		frame.outputDone = frame.summaryReasoning
	case "response.output_item.added", "response.output_item.done":
		item := root.Get("item")
		itemType := item.Get("type").String()
		frame.opaqueReasoning = itemType == "reasoning" && hasOutputText(item, "encrypted_content")
		if event == "response.output_item.added" {
			break
		}
		switch itemType {
		case "reasoning":
			for _, part := range item.Get("summary").Array() {
				frame.summaryReasoning = frame.summaryReasoning || hasOutputText(part, "text")
			}
			for _, part := range item.Get("content").Array() {
				frame.rawReasoning = frame.rawReasoning || hasOutputText(part, "text")
			}
			frame.outputDone = frame.summaryReasoning || frame.rawReasoning
		case "function_call", "custom_tool_call":
			frame.outputDone = hasOutputText(item, "name", "arguments", "input")
		default:
			frame.outputDone = IsResponsesTokenEvent(payload)
		}
	default:
		isOutput := IsResponsesTokenEvent(payload)
		if strings.HasSuffix(event, ".done") {
			frame.outputDone = isOutput
		} else {
			frame.output = isOutput
		}
	}
	return frame
}

func hasResponsesTerminalOutput(output ojson.Result) bool {
	for _, item := range output.Array() {
		switch item.Get("type").String() {
		case "function_call", "custom_tool_call":
			return true
		case "message":
			for _, part := range item.Get("content").Array() {
				switch part.Get("type").String() {
				case "output_text":
					if hasOutputText(part, "text") {
						return true
					}
				case "refusal":
					if hasOutputText(part, "refusal") {
						return true
					}
				}
			}
		}
	}
	return false
}
