package common

import (
	"context"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

type claudeTopLevelSystemItemsContextKey struct{}

// WithClaudeTopLevelSystemItems pins, for one request, whether every
// system-level message becomes a top-level Claude system block instead of an
// in-place role=system turn. The executor sets it before translation when
// model compatibility, wire policy, or local token counting requires the
// top-level path.
func WithClaudeTopLevelSystemItems(ctx context.Context, topLevel bool) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, claudeTopLevelSystemItemsContextKey{}, topLevel)
}

// ClaudeTopLevelSystemItemsFor returns the value pinned in ctx or, when ctx
// carries none, whether modelName rejects mid-conversation role=system turns.
func ClaudeTopLevelSystemItemsFor(ctx context.Context, modelName string) bool {
	if ctx != nil {
		if topLevel, ok := ctx.Value(claudeTopLevelSystemItemsContextKey{}).(bool); ok {
			return topLevel
		}
	}
	return util.IsClaudeLegacySystemReminderModel(modelName)
}

// ClaudeMessageAccumulator groups consecutive Claude messages by role.
type ClaudeMessageAccumulator struct {
	messages           [][]byte
	role               string
	content            [][]byte
	toolUseParts       [][]byte
	pendingSystemTurns [][][]byte
	leftoverSystem     [][]byte
	nonSystemCount     int
	assistantCount     int
	openTextBytes      int
}

// NewClaudeMessageAccumulator creates an accumulator sized for the expected messages.
func NewClaudeMessageAccumulator(capacity int) *ClaudeMessageAccumulator {
	return &ClaudeMessageAccumulator{
		messages: NewRawArrayItems(int64(capacity)),
	}
}

// Append adds one Claude-shaped message to the current role turn.
func (a *ClaudeMessageAccumulator) Append(message []byte) {
	if len(message) == 0 {
		return
	}
	root := util.ParseGJSONBytesNoCopy(message)
	role := root.Get("role").String()
	if role != "user" && role != "assistant" {
		return
	}
	parts := claudeMessageContentParts(root.Get("content"))
	if len(parts) == 0 {
		return
	}
	if a.role != "" && a.role != role {
		a.Flush()
	}
	a.role = strings.Clone(role)
	for _, part := range parts {
		partType := ojson.GetBytesNoCopy(part, "type").String()
		if role == "assistant" && partType == "tool_use" {
			a.toolUseParts = append(a.toolUseParts, part)
			continue
		}
		if partType == "text" {
			a.openTextBytes += len(ojson.GetBytesNoCopy(part, "text").String())
		}
		a.content = append(a.content, part)
	}
}

// Flush closes the current role turn while keeping accumulated messages.
func (a *ClaudeMessageAccumulator) Flush() {
	if a.role == "" {
		return
	}
	parts := a.content
	if len(a.toolUseParts) > 0 {
		combined := make([][]byte, 0, len(a.content)+len(a.toolUseParts))
		combined = append(combined, a.content...)
		combined = append(combined, a.toolUseParts...)
		parts = combined
	}
	if len(parts) > 0 {
		messageDoc := ojson.NewDoc([]byte(`{"role":"","content":[]}`))
		_ = messageDoc.Set("role", a.role)
		_ = messageDoc.SetRawBytes("content", JoinRawArray(parts))
		a.messages = append(a.messages, messageDoc.Bytes())
		switch a.role {
		case "assistant":
			a.assistantCount++
			a.nonSystemCount++
		case "user":
			a.nonSystemCount++
		}
		if a.role == "user" && len(a.pendingSystemTurns) > 0 {
			for _, turnBlocks := range a.pendingSystemTurns {
				if len(turnBlocks) == 0 {
					continue
				}
				systemDoc := ojson.NewDoc([]byte(`{"role":"system","content":[]}`))
				_ = systemDoc.SetRawBytes("content", JoinRawArray(turnBlocks))
				a.messages = append(a.messages, systemDoc.Bytes())
			}
			a.pendingSystemTurns = nil
		}
	}
	a.role = ""
	a.content = nil
	a.toolUseParts = nil
	a.openTextBytes = 0
}

// EmittedRoleCounts returns in O(1) the number of flushed non-system ("user"
// or "assistant") messages and flushed "assistant" messages, along with whether
// an assistant or user turn is currently open, how many content parts and text
// bytes have been accumulated in the open turn.
func (a *ClaudeMessageAccumulator) EmittedRoleCounts() (nonSystemCount, assistantCount, openPartCount, openTextBytes int, assistantOpen, userOpen bool) {
	openPartCount = len(a.content) + len(a.toolUseParts)
	hasOpenParts := openPartCount > 0
	return a.nonSystemCount, a.assistantCount, openPartCount, a.openTextBytes, a.role == "assistant" && hasOpenParts, a.role == "user" && hasOpenParts
}

// Messages flushes the final turn and returns all accumulated messages.
func (a *ClaudeMessageAccumulator) Messages() [][]byte {
	a.Flush()
	for _, turnBlocks := range a.pendingSystemTurns {
		a.leftoverSystem = append(a.leftoverSystem, turnBlocks...)
	}
	a.pendingSystemTurns = nil
	return a.messages
}

// QueueSystemTurn holds one mid-session system message's blocks until the
// current or next user turn is closed. Anthropic accepts a role=system turn
// only after a user message and before an assistant message or the end of
// messages.
func (a *ClaudeMessageAccumulator) QueueSystemTurn(blocks [][]byte) {
	if len(blocks) == 0 {
		return
	}
	cloned := append([][]byte(nil), blocks...)
	a.pendingSystemTurns = append(a.pendingSystemTurns, cloned)
}

// UnemittedSystemBlocks returns queued system blocks that no user turn
// followed. Callers keep them in the top-level system field.
func (a *ClaudeMessageAccumulator) UnemittedSystemBlocks() [][]byte {
	return a.leftoverSystem
}

// AlignClaudeToolResults orders tool_result blocks by the preceding tool_use IDs,
// preserving non-result content blocks at their existing indexes. If a complete
// one-to-one match is unavailable, the original content is returned.
func AlignClaudeToolResults(content ojson.Result, toolUseIDs []string) ojson.Result {
	if !content.IsArray() || len(toolUseIDs) == 0 {
		return content
	}

	parts := content.Array()
	toolResults := make([]ojson.Result, 0, len(toolUseIDs))
	toolResultIndices := make([]int, 0, len(toolUseIDs))
	for i, part := range parts {
		if part.Get("type").String() == "tool_result" {
			toolResults = append(toolResults, part)
			toolResultIndices = append(toolResultIndices, i)
		}
	}
	if len(toolResults) != len(toolUseIDs) {
		return content
	}

	reorderedResults := make([]ojson.Result, 0, len(toolUseIDs))
	used := make([]bool, len(toolResults))
	for _, toolUseID := range toolUseIDs {
		matched := -1
		for resultIndex, toolResult := range toolResults {
			if !used[resultIndex] && toolUseID != "" && toolResult.Get("tool_use_id").String() == toolUseID {
				matched = resultIndex
				break
			}
		}
		if matched < 0 {
			return content
		}
		used[matched] = true
		reorderedResults = append(reorderedResults, toolResults[matched])
	}

	ordered := make([][]byte, len(parts))
	for i, part := range parts {
		ordered[i] = []byte(part.Raw)
	}
	for i, slotIndex := range toolResultIndices {
		ordered[slotIndex] = []byte(reorderedResults[i].Raw)
	}
	return util.ParseGJSONBytesNoCopy(JoinRawArray(ordered))
}

func claudeMessageContentParts(content ojson.Result) [][]byte {
	if !content.Exists() || content.Type == ojson.Null {
		return nil
	}
	if content.Type == ojson.String {
		if content.String() == "" {
			return nil
		}
		part := []byte(`{"type":"text","text":""}`)
		part, _ = ojson.SetBytes(part, "text", content.String())
		return [][]byte{part}
	}
	if !content.IsArray() {
		return nil
	}
	parts := make([][]byte, 0, len(content.Array()))
	content.ForEach(func(_, part ojson.Result) bool {
		if part.IsObject() {
			parts = append(parts, []byte(part.Raw))
		}
		return true
	})
	return parts
}

// ClaudeDocumentHeader returns a formatted metadata header for optional title
// and context fields on a Claude document block, or "" when neither is set.
func ClaudeDocumentHeader(part ojson.Result) string {
	title := strings.TrimSpace(part.Get("title").String())
	contextText := strings.TrimSpace(part.Get("context").String())
	if title == "" && contextText == "" {
		return ""
	}
	var b strings.Builder
	if title != "" {
		b.WriteString("Document: ")
		b.WriteString(title)
	}
	if contextText != "" {
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString("Context: ")
		b.WriteString(contextText)
	}
	return b.String()
}

// ClaudeDocumentTextBlock formats a Claude plain-text document block
// (source.type == "text") into text preserving optional title and context.
// Returns ("", false) when the source is not a text source or carries no text.
func ClaudeDocumentTextBlock(part ojson.Result) (string, bool) {
	source := part.Get("source")
	if source.Get("type").String() != "text" {
		return "", false
	}
	data := source.Get("data").String()
	if strings.TrimSpace(data) == "" {
		return "", false
	}
	header := ClaudeDocumentHeader(part)
	if header == "" {
		return data, true
	}
	return header + "\n" + data, true
}

// ExpandClaudeContentDocument walks a Claude document block with
// source.type == "content", converting nested text and image blocks. An
// optional title/context header is emitted before the first converted item only
// if at least one item succeeds. Returns true if any item was emitted.
func ExpandClaudeContentDocument(
	part ojson.Result,
	emitText func(string),
	convertImage func(ojson.Result) ([]byte, bool),
	emitImage func([]byte),
	onImageDrop func(),
) bool {
	source := part.Get("source")
	if source.Get("type").String() != "content" {
		return false
	}
	content := source.Get("content")
	if !content.Exists() {
		return false
	}
	header := ClaudeDocumentHeader(part)
	headerEmitted := false
	emitHeader := func() {
		if header != "" && !headerEmitted {
			emitText(header)
			headerEmitted = true
		}
	}
	emitted := false
	if content.Type == ojson.String {
		if text := content.String(); strings.TrimSpace(text) != "" {
			emitHeader()
			emitText(text)
			emitted = true
		}
		return emitted
	}
	if !content.IsArray() {
		return false
	}
	content.ForEach(func(_, item ojson.Result) bool {
		if item.Type == ojson.String {
			if text := item.String(); strings.TrimSpace(text) != "" {
				emitHeader()
				emitText(text)
				emitted = true
			}
			return true
		}
		if !item.IsObject() {
			return true
		}
		switch item.Get("type").String() {
		case "text":
			if text := item.Get("text").String(); strings.TrimSpace(text) != "" {
				emitHeader()
				emitText(text)
				emitted = true
			}
		case "image":
			if convertImage != nil && emitImage != nil {
				if img, ok := convertImage(item); ok {
					emitHeader()
					emitImage(img)
					emitted = true
				} else if onImageDrop != nil {
					onImageDrop()
				}
			} else if onImageDrop != nil {
				onImageDrop()
			}
		}
		return true
	})
	return emitted
}
