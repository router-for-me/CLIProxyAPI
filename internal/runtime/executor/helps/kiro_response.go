package helps

import (
	"fmt"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
)

// KiroUpstreamError is an exception reported inside the Kiro event stream or
// in a non-2xx response body.
type KiroUpstreamError struct {
	// Type is the exception name, e.g. ThrottlingException or ValidationException.
	Type    string
	Message string
	Reason  string
}

func (e *KiroUpstreamError) Error() string {
	msg := e.Message
	if msg == "" {
		msg = "request failed"
	}
	if e.Reason != "" {
		return fmt.Sprintf("kiro %s (%s): %s", e.Type, e.Reason, msg)
	}
	return fmt.Sprintf("kiro %s: %s", e.Type, msg)
}

var kiroEventErrorAliases = map[string]string{
	"error":                   "InternalServerException",
	"throttlingError":         "ThrottlingException",
	"validationError":         "ValidationException",
	"serviceUnavailableError": "ServiceUnavailableException",
}

// ParseKiroErrorBody reads the AWS JSON error shape ({"__type": "...#Name", "message", "reason"}).
func ParseKiroErrorBody(body []byte) *KiroUpstreamError {
	root := ojson.ParseBytes(body)
	errType := root.Get("__type").String()
	if i := strings.LastIndex(errType, "#"); i >= 0 {
		errType = errType[i+1:]
	}
	msg := root.Get("message").String()
	if msg == "" {
		msg = root.Get("Message").String()
	}
	if msg == "" && !root.IsObject() {
		msg = strings.TrimSpace(string(body))
	}
	return &KiroUpstreamError{Type: errType, Message: msg, Reason: root.Get("reason").String()}
}

// KiroUsage is the token accounting reported by Kiro's metadataEvent.
type KiroUsage struct {
	InputTokens      int64
	OutputTokens     int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	// Reported is false when Kiro sent no tokenUsage and the counts are estimates.
	Reported bool
}

type kiroBlockKind int

const (
	kiroBlockNone kiroBlockKind = iota
	kiroBlockText
	kiroBlockThinking
	kiroBlockToolUse
)

// kiroClaudeBlock mirrors one Claude content block for the non-stream message.
type kiroClaudeBlock struct {
	Type      string          `json:"type"`
	Text      *string         `json:"text,omitempty"`
	Thinking  *string         `json:"thinking,omitempty"`
	Signature *string         `json:"signature,omitempty"`
	Data      string          `json:"data,omitempty"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`

	body strings.Builder
}

// KiroClaudeConverter turns Kiro runtime events into Claude Messages SSE
// events and, for non-streaming callers, the equivalent Claude message.
type KiroClaudeConverter struct {
	model     string
	messageID string
	usage     KiroUsage

	blocks     []*kiroClaudeBlock
	open       kiroBlockKind
	openToolID string
	sawToolUse bool
	stopReason string
	output     strings.Builder
}

// NewKiroClaudeConverter starts a converter; estimatedInputTokens seeds
// usage until Kiro reports real counts.
func NewKiroClaudeConverter(model string, estimatedInputTokens int64) *KiroClaudeConverter {
	return &KiroClaudeConverter{
		model:     model,
		messageID: "msg_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:24],
		usage:     KiroUsage{InputTokens: estimatedInputTokens},
	}
}

// Start returns the message_start event.
func (c *KiroClaudeConverter) Start() [][]byte {
	return [][]byte{kiroSSE("message_start", map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id": c.messageID, "type": "message", "role": "assistant", "content": []any{},
			"model": c.model, "stop_reason": nil, "stop_sequence": nil,
			"usage": map[string]any{"input_tokens": c.usage.InputTokens, "output_tokens": 0},
		},
	})}
}

// Handle converts one Kiro event into zero or more Claude SSE events.
func (c *KiroClaudeConverter) Handle(ev KiroEvent) ([][]byte, error) {
	if ev.ExceptionType != "" || ev.MessageType == "exception" {
		upstream := ParseKiroErrorBody(ev.Payload)
		upstream.Type = ev.ExceptionType
		return nil, upstream
	}
	if ev.MessageType == "error" {
		return nil, &KiroUpstreamError{Type: ev.ErrorCode, Message: ev.ErrorMessage}
	}
	if alias, isErr := kiroEventErrorAliases[ev.EventType]; isErr {
		upstream := ParseKiroErrorBody(ev.Payload)
		upstream.Type = alias
		return nil, upstream
	}
	p := ojson.ParseBytes(ev.Payload)
	switch ev.EventType {
	case "assistantResponseEvent":
		return c.text(p.Get("content").String()), nil
	case "reasoningContentEvent":
		return c.reasoning(p), nil
	case "toolUseEvent":
		return c.toolUse(p), nil
	case "metadataEvent":
		if tu := p.Get("tokenUsage"); tu.Exists() {
			c.usage = KiroUsage{
				InputTokens:      tu.Get("uncachedInputTokens").Int(),
				OutputTokens:     tu.Get("outputTokens").Int(),
				CacheReadTokens:  tu.Get("cacheReadInputTokens").Int(),
				CacheWriteTokens: tu.Get("cacheWriteInputTokens").Int(),
				Reported:         true,
			}
		}
		if reason := p.Get("stopReason").String(); reason != "" {
			c.stopReason = normalizeKiroStopReason(reason)
		}
	case "invalidStateEvent":
		return nil, &KiroUpstreamError{Type: "InvalidStateException", Reason: p.Get("reason").String(), Message: p.Get("message").String()}
	}
	return nil, nil
}

func (c *KiroClaudeConverter) text(text string) [][]byte {
	if text == "" {
		return nil
	}
	var out [][]byte
	if c.open != kiroBlockText {
		out = append(out, c.closeBlock()...)
		empty := ""
		c.blocks = append(c.blocks, &kiroClaudeBlock{Type: "text", Text: &empty})
		c.open = kiroBlockText
		out = append(out, c.blockStart(map[string]any{"type": "text", "text": ""}))
	}
	c.current().body.WriteString(text)
	c.output.WriteString(text)
	return append(out, c.blockDelta(map[string]any{"type": "text_delta", "text": text}))
}

func (c *KiroClaudeConverter) reasoning(p ojson.Result) [][]byte {
	var out [][]byte
	if redacted := p.Get("redactedContent"); redacted.Exists() && redacted.String() != "" {
		out = append(out, c.closeBlock()...)
		c.blocks = append(c.blocks, &kiroClaudeBlock{Type: "redacted_thinking", Data: redacted.String()})
		out = append(out, c.blockStart(map[string]any{"type": "redacted_thinking", "data": redacted.String()}))
		out = append(out, c.blockStop())
	}
	if text := p.Get("text").String(); text != "" {
		if c.open != kiroBlockThinking {
			out = append(out, c.closeBlock()...)
			empty := ""
			c.blocks = append(c.blocks, &kiroClaudeBlock{Type: "thinking", Thinking: &empty, Signature: &empty})
			c.open = kiroBlockThinking
			out = append(out, c.blockStart(map[string]any{"type": "thinking", "thinking": ""}))
		}
		c.current().body.WriteString(text)
		c.output.WriteString(text)
		out = append(out, c.blockDelta(map[string]any{"type": "thinking_delta", "thinking": text}))
	}
	if sig := p.Get("signature").String(); sig != "" && c.open == kiroBlockThinking {
		*c.current().Signature = sig
		out = append(out, c.blockDelta(map[string]any{"type": "signature_delta", "signature": sig}))
		out = append(out, c.closeBlock()...)
	}
	return out
}

func (c *KiroClaudeConverter) toolUse(p ojson.Result) [][]byte {
	var out [][]byte
	id, name := p.Get("toolUseId").String(), p.Get("name").String()
	if id != "" && (c.open != kiroBlockToolUse || id != c.openToolID) {
		out = append(out, c.closeBlock()...)
		c.blocks = append(c.blocks, &kiroClaudeBlock{Type: "tool_use", ID: id, Name: name})
		c.open, c.openToolID, c.sawToolUse = kiroBlockToolUse, id, true
		out = append(out, c.blockStart(map[string]any{"type": "tool_use", "id": id, "name": name, "input": map[string]any{}}))
	}
	if c.open == kiroBlockToolUse {
		if input := p.Get("input").String(); input != "" {
			c.current().body.WriteString(input)
			c.output.WriteString(input)
			out = append(out, c.blockDelta(map[string]any{"type": "input_json_delta", "partial_json": input}))
		}
		if p.Get("stop").Bool() {
			out = append(out, c.closeBlock()...)
		}
	}
	return out
}

func (c *KiroClaudeConverter) current() *kiroClaudeBlock { return c.blocks[len(c.blocks)-1] }

func (c *KiroClaudeConverter) index() int { return len(c.blocks) - 1 }

func (c *KiroClaudeConverter) blockStart(block map[string]any) []byte {
	return kiroSSE("content_block_start", map[string]any{"type": "content_block_start", "index": c.index(), "content_block": block})
}

func (c *KiroClaudeConverter) blockDelta(delta map[string]any) []byte {
	return kiroSSE("content_block_delta", map[string]any{"type": "content_block_delta", "index": c.index(), "delta": delta})
}

func (c *KiroClaudeConverter) blockStop() []byte {
	return kiroSSE("content_block_stop", map[string]any{"type": "content_block_stop", "index": c.index()})
}

// closeBlock finalizes the open block and returns its stop event.
func (c *KiroClaudeConverter) closeBlock() [][]byte {
	if c.open == kiroBlockNone {
		return nil
	}
	var out [][]byte
	block := c.current()
	body := block.body.String()
	switch c.open {
	case kiroBlockText:
		block.Text = &body
	case kiroBlockThinking:
		block.Thinking = &body
	case kiroBlockToolUse:
		input := strings.TrimSpace(body)
		switch {
		case input == "":
			// Clients assemble input from deltas; send an explicit empty object.
			out = append(out, c.blockDelta(map[string]any{"type": "input_json_delta", "partial_json": "{}"}))
			block.Input = json.RawMessage(`{}`)
		case ojson.Valid(input) && ojson.Parse(input).IsObject():
			block.Input = json.RawMessage(input)
		default:
			raw, _ := json.Marshal(map[string]string{"raw": body})
			block.Input = raw
		}
	}
	c.open, c.openToolID = kiroBlockNone, ""
	return append(out, c.blockStop())
}

// UnfinishedToolUse reports a tool call whose stop marker never arrived and
// that was not cut off by the token limit: the stream ended mid-arguments.
func (c *KiroClaudeConverter) UnfinishedToolUse() bool {
	return c.open == kiroBlockToolUse && c.stopReason != "max_tokens"
}

// Finish closes the message. estimateOutput counts output tokens when Kiro reported none.
func (c *KiroClaudeConverter) Finish(estimateOutput func(string) int64) [][]byte {
	out := c.closeBlock()
	if !c.usage.Reported && estimateOutput != nil {
		c.usage.OutputTokens = estimateOutput(c.output.String())
	}
	usage := map[string]any{"input_tokens": c.usage.InputTokens, "output_tokens": c.usage.OutputTokens}
	if c.usage.CacheReadTokens > 0 {
		usage["cache_read_input_tokens"] = c.usage.CacheReadTokens
	}
	if c.usage.CacheWriteTokens > 0 {
		usage["cache_creation_input_tokens"] = c.usage.CacheWriteTokens
	}
	out = append(out, kiroSSE("message_delta", map[string]any{
		"type":  "message_delta",
		"delta": map[string]any{"stop_reason": c.StopReason(), "stop_sequence": nil},
		"usage": usage,
	}))
	return append(out, kiroSSE("message_stop", map[string]any{"type": "message_stop"}))
}

// StopReason is tool_use when the turn called tools, else Kiro's normalized reason.
func (c *KiroClaudeConverter) StopReason() string {
	if c.stopReason == "max_tokens" {
		// Truncation must stay visible even when it cut off a tool call.
		return c.stopReason
	}
	if c.sawToolUse {
		return "tool_use"
	}
	if c.stopReason == "" {
		return "end_turn"
	}
	return c.stopReason
}

// Usage returns the final token accounting; call after Finish.
func (c *KiroClaudeConverter) Usage() KiroUsage { return c.usage }

// Message returns the non-streaming Claude message; call after Finish.
func (c *KiroClaudeConverter) Message() ([]byte, error) {
	usage := map[string]any{"input_tokens": c.usage.InputTokens, "output_tokens": c.usage.OutputTokens}
	if c.usage.CacheReadTokens > 0 {
		usage["cache_read_input_tokens"] = c.usage.CacheReadTokens
	}
	if c.usage.CacheWriteTokens > 0 {
		usage["cache_creation_input_tokens"] = c.usage.CacheWriteTokens
	}
	content := c.blocks
	if content == nil {
		content = []*kiroClaudeBlock{}
	}
	return json.Marshal(map[string]any{
		"id": c.messageID, "type": "message", "role": "assistant", "model": c.model,
		"content": content, "stop_reason": c.StopReason(), "stop_sequence": nil, "usage": usage,
	})
}

func normalizeKiroStopReason(reason string) string {
	r := strings.ToLower(reason)
	switch {
	case strings.Contains(r, "tool"):
		return "tool_use"
	case strings.Contains(r, "max"), strings.Contains(r, "length"):
		return "max_tokens"
	case strings.Contains(r, "stop_sequence"):
		return "stop_sequence"
	case strings.Contains(r, "refusal"):
		return "refusal"
	default:
		return "end_turn"
	}
}

func kiroSSE(event string, data map[string]any) []byte {
	raw, err := json.Marshal(data)
	if err != nil {
		raw = []byte(`{}`)
	}
	out := make([]byte, 0, len(event)+len(raw)+16)
	out = append(out, "event: "...)
	out = append(out, event...)
	out = append(out, "\ndata: "...)
	out = append(out, raw...)
	return append(out, '\n', '\n')
}
