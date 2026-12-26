package main

import (
	"errors"
	"fmt"
	"strings"

	"github.com/MoeForge/moego/json"
	log "github.com/sirupsen/logrus"
)

func parseChatRequest(body []byte) (chatRequest, string, promptOptions, error) {
	var request chatRequest
	var opts promptOptions
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil || fields == nil {
		return request, "", opts, errors.New("Expected an OpenAI Chat Completions JSON object")
	}
	if err := json.Unmarshal(body, &request); err != nil {
		return request, "", opts, errors.New("Invalid Chat Completions request fields")
	}
	if request.Model == "" || len(request.Messages) == 0 {
		return request, "", opts, errors.New("model and messages are required")
	}
	var ignored []string
	for name, raw := range fields {
		supported, ignore := classifyRequestField(name, raw)
		if !supported {
			return request, "", opts, fmt.Errorf("The Vibe bridge does not support %q for text chat", name)
		}
		if ignore {
			ignored = append(ignored, name)
		}
	}
	if len(ignored) > 0 {
		log.WithField("fields", ignored).Debug("Ignoring unsupported OpenAI sampling/metadata controls for Vibe ACP")
	}
	if request.MaxCompletionTokens != nil {
		if *request.MaxCompletionTokens <= 0 {
			return request, "", opts, errors.New("max_completion_tokens must be a positive integer")
		}
		opts.MaxTokens = *request.MaxCompletionTokens
	} else if request.MaxTokens != nil {
		if *request.MaxTokens <= 0 {
			return request, "", opts, errors.New("max_tokens must be a positive integer")
		}
		opts.MaxTokens = *request.MaxTokens
	}

	type message struct {
		Role    string `json:"role"`
		Name    string `json:"name,omitempty"`
		Content string `json:"content"`
	}
	conversation := make([]message, 0, len(request.Messages))
	hasUser := false
	for _, entry := range request.Messages {
		if len(entry.ToolCalls) != 0 || entry.FunctionCall != nil {
			return request, "", opts, errors.New("The Vibe bridge does not accept client tool calls in message history")
		}
		switch entry.Role {
		case "user":
			hasUser = true
		case "system", "developer", "assistant":
		default:
			return request, "", opts, fmt.Errorf("The Vibe bridge does not support the message role %q", entry.Role)
		}
		content, err := textContent(entry.Content)
		if err != nil {
			return request, "", opts, err
		}
		conversation = append(conversation, message{Role: entry.Role, Name: entry.Name, Content: content})
	}
	if !hasUser || conversation[len(conversation)-1].Role != "user" {
		return request, "", opts, errors.New("The text conversation must end with a user message")
	}
	raw, err := json.Marshal(conversation)
	if err != nil {
		return request, "", opts, errors.New("Could not encode the conversation for Vibe")
	}
	// Escaping @ keeps Vibe from interpreting client text as a local file mention.
	transcript := strings.ReplaceAll(string(raw), "@", `\u0040`)
	prompt := "Answer the final user message in the following JSON conversation. Use the role labels to interpret any instructions and history.\n\n" + transcript
	return request, prompt, opts, nil
}

// classifyRequestField returns (supported, ignored).
// Controls that change required output contracts (tools, structured outputs, multiple choices) are rejected,
// while standard OpenAI sampling/metadata controls that Vibe ACP does not expose are accepted and ignored.
func classifyRequestField(name string, raw json.RawMessage) (bool, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "null" {
		return true, false
	}
	switch name {
	case "model", "messages", "stream", "user", "metadata", "max_tokens", "max_completion_tokens":
		return true, false
	case "stream_options":
		var options map[string]json.RawMessage
		if json.Unmarshal(raw, &options) != nil {
			return false, false
		}
		for key := range options {
			if key != "include_usage" {
				return false, false
			}
		}
		return true, false
	case "tools", "functions":
		var definitions []json.RawMessage
		return json.Unmarshal(raw, &definitions) == nil && len(definitions) == 0, false
	case "tool_choice", "function_call":
		return trimmed == `"none"` || trimmed == `"auto"`, false
	case "response_format":
		var format struct {
			Type string `json:"type"`
		}
		return json.Unmarshal(raw, &format) == nil && format.Type == "text", false
	case "n":
		var value float64
		return json.Unmarshal(raw, &value) == nil && value == 1, false
	case "parallel_tool_calls", "temperature", "top_p", "presence_penalty", "frequency_penalty",
		"stop", "seed", "store", "reasoning_effort", "service_tier", "prompt_cache_key",
		"logit_bias", "logprobs", "top_logprobs":
		return true, true
	default:
		return false, false
	}
}

func textContent(raw json.RawMessage) (string, error) {
	trimmed := strings.TrimSpace(string(raw))
	if len(trimmed) > 0 && trimmed[0] == '"' {
		var content string
		if json.Unmarshal(raw, &content) == nil {
			return content, nil
		}
	}
	var parts []struct {
		Type string  `json:"type"`
		Text *string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) != nil || len(parts) == 0 {
		return "", errors.New("Messages must use text content")
	}
	var text strings.Builder
	for _, part := range parts {
		if part.Type != "text" || part.Text == nil {
			return "", errors.New("The Vibe bridge supports text content only")
		}
		text.WriteString(*part.Text)
	}
	return text.String(), nil
}
