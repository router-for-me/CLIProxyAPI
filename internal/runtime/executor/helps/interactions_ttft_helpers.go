package helps

import (
	"github.com/MoeForge/moego/ojson"
)

func interactionsContentHasSubstantivePayload(node ojson.Result) bool {
	if !node.Exists() || node.Type == ojson.Null {
		return false
	}
	if node.Type == ojson.String {
		return len(node.String()) > 0
	}
	if node.IsObject() {
		return len(node.Get("text").String()) > 0 ||
			len(node.Get("data").String()) > 0 ||
			len(node.Get("uri").String()) > 0
	}
	if node.IsArray() {
		found := false
		node.ForEach(func(_, item ojson.Result) bool {
			if interactionsContentHasSubstantivePayload(item) {
				found = true
				return false
			}
			return true
		})
		return found
	}
	return false
}

func interactionsStepHasSubstantivePayload(step ojson.Result) bool {
	if !step.Exists() || !step.IsObject() {
		return false
	}
	if step.Get("type").String() == "function_call" {
		return len(step.Get("name").String()) > 0
	}
	if interactionsContentHasSubstantivePayload(step.Get("content")) ||
		interactionsContentHasSubstantivePayload(step.Get("summary")) {
		return true
	}
	if text := step.Get("text"); text.Type == ojson.String && len(text.String()) > 0 {
		return true
	}
	return false
}

// IsInteractionsTokenEvent reports whether a Google Interactions streaming chunk carries
// substantive output token content (such as text, thought summaries, function call starts,
// or function argument deltas). It filters out lifecycle metadata events and thought signatures.
func IsInteractionsTokenEvent(payload []byte) bool {
	data := jsonPayload(payload)
	if len(data) == 0 {
		return false
	}

	root := ojson.ParseBytes(data)
	if !root.Exists() || !root.IsObject() {
		return false
	}

	if errNode := root.Get("error"); errNode.Exists() && errNode.Type != ojson.Null {
		return true
	}
	if errNode := root.Get("interaction.error"); errNode.Exists() && errNode.Type != ojson.Null {
		return true
	}

	eventType := root.Get("event_type").String()
	switch eventType {
	case "done", "interaction.created", "interaction.status_update":
		return false
	case "step.delta":
		delta := root.Get("delta")
		if !delta.Exists() || !delta.IsObject() {
			return false
		}
		switch delta.Get("type").String() {
		case "text":
			return len(delta.Get("text").String()) > 0 || len(delta.Get("content.text").String()) > 0
		case "thought_summary", "thought", "raw_thought":
			return len(delta.Get("content.text").String()) > 0 || len(delta.Get("text").String()) > 0
		case "arguments_delta":
			return len(delta.Get("arguments").String()) > 0
		case "thought_signature":
			return false
		default:
			return interactionsContentHasSubstantivePayload(delta) ||
				interactionsContentHasSubstantivePayload(delta.Get("content"))
		}
	case "step.start", "step.stop":
		return interactionsStepHasSubstantivePayload(root.Get("step"))
	case "finish", "response.failed", "error":
		return true
	default:
		return isInteractionsTerminal(eventType, root.Get("interaction.status").String())
	}
}

// ObserveInteractionsTokenEvent inspects a Google Interactions streaming chunk and records TTFT
// if the frame represents the first meaningful token event. It records first-packet arrival time
// as fallback and returns immediately once effective token TTFT is set.
func ObserveInteractionsTokenEvent(reporter *UsageReporter, payload []byte) {
	if reporter != nil && len(payload) > 0 {
		reporter.ObserveResponseModel(payload)
	}
	if reporter == nil || len(payload) == 0 {
		return
	}
	if reporter.IsTTFTSet() {
		return
	}
	reporter.ObserveTokenEvent(IsInteractionsTokenEvent(payload))
}
