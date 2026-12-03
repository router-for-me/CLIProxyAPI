package main

import (
	"errors"
	"fmt"
	"strings"

	"github.com/MoeForge/moego/json"
)

func parseChatRequest(body []byte) (chatRequest, string, error) {
	var request chatRequest
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil || fields == nil {
		return request, "", errors.New("Expected an OpenAI Chat Completions JSON object")
	}
	if err := json.Unmarshal(body, &request); err != nil {
		return request, "", errors.New("Invalid Chat Completions request fields")
	}
	if request.Model == "" || len(request.Messages) == 0 {
		return request, "", errors.New("model and messages are required")
	}
	for name, raw := range fields {
		if !supportedRequestField(name, raw) {
			return request, "", fmt.Errorf("The Vibe bridge does not support %q for text chat", name)
		}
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
			return request, "", errors.New("The Vibe bridge does not accept client tool calls in message history")
		}
		switch entry.Role {
		case "user":
			hasUser = true
		case "system", "developer", "assistant":
		default:
			return request, "", fmt.Errorf("The Vibe bridge does not support the message role %q", entry.Role)
		}
		content, err := textContent(entry.Content)
		if err != nil {
			return request, "", err
		}
		conversation = append(conversation, message{Role: entry.Role, Name: entry.Name, Content: content})
	}
	if !hasUser || conversation[len(conversation)-1].Role != "user" {
		return request, "", errors.New("The text conversation must end with a user message")
	}
	raw, err := json.Marshal(conversation)
	if err != nil {
		return request, "", errors.New("Could not encode the conversation for Vibe")
	}
	// Escaping @ keeps Vibe from interpreting client text as a local file mention.
	transcript := strings.ReplaceAll(string(raw), "@", `\u0040`)
	return request, "Answer the final user message in the following JSON conversation. Use the role labels to interpret any instructions and history.\n\n" + transcript, nil
}

func supportedRequestField(name string, raw json.RawMessage) bool {
	if string(raw) == "null" {
		return true
	}
	switch name {
	case "model", "messages", "stream", "user", "metadata":
		return true
	case "stream_options":
		var options map[string]bool
		if json.Unmarshal(raw, &options) != nil {
			return false
		}
		for key := range options {
			if key != "include_usage" {
				return false
			}
		}
		return true
	case "tools", "functions":
		var definitions []json.RawMessage
		return json.Unmarshal(raw, &definitions) == nil && len(definitions) == 0
	case "tool_choice", "function_call":
		return string(raw) == `"none"` || string(raw) == `"auto"`
	case "parallel_tool_calls":
		// This flag has no effect because client tool definitions are rejected.
		return string(raw) == "false" || string(raw) == "true"
	case "n", "temperature", "top_p":
		var value float64
		return json.Unmarshal(raw, &value) == nil && value == 1
	case "store":
		return string(raw) == "false"
	default:
		return false
	}
}

func textContent(raw json.RawMessage) (string, error) {
	if len(raw) > 0 && raw[0] == '"' {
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
