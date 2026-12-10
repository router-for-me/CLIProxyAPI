package helps

import (
	"fmt"
	"strings"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
)

// KiroRequestOptions carries the per-request values that are not in the Claude body.
type KiroRequestOptions struct {
	ModelID        string
	ProfileArn     string
	ConversationID string
	// StripReasoning drops replayed thinking from history (retry after THINKING_SIGNATURE_INVALID).
	StripReasoning bool
}

// KiroRequestError marks a Claude request that cannot be expressed for Kiro.
type KiroRequestError struct{ Msg string }

func (e *KiroRequestError) Error() string { return "kiro: " + e.Msg }

type kiroPayload struct {
	ConversationState            kiroConversationState `json:"conversationState"`
	ProfileArn                   string                `json:"profileArn,omitempty"`
	AgentMode                    string                `json:"agentMode"`
	AdditionalModelRequestFields map[string]any        `json:"additionalModelRequestFields,omitempty"`
}

type kiroConversationState struct {
	ConversationID  string        `json:"conversationId"`
	CurrentMessage  kiroMessage   `json:"currentMessage"`
	History         []kiroMessage `json:"history"`
	ChatTriggerType string        `json:"chatTriggerType"`
}

// kiroMessage holds exactly one of the two roles.
type kiroMessage struct {
	User      *kiroUserInput `json:"userInputMessage,omitempty"`
	Assistant *kiroAssistant `json:"assistantResponseMessage,omitempty"`
}

type kiroUserInput struct {
	Content string           `json:"content"`
	ModelID string           `json:"modelId,omitempty"`
	Origin  string           `json:"origin"`
	Images  []kiroImage      `json:"images,omitempty"`
	Context *kiroUserContext `json:"userInputMessageContext,omitempty"`
}

type kiroUserContext struct {
	ToolResults []kiroToolResult `json:"toolResults,omitempty"`
	Tools       []kiroTool       `json:"tools,omitempty"`
}

type kiroToolResult struct {
	ToolUseID string     `json:"toolUseId"`
	Content   []kiroText `json:"content"`
	Status    string     `json:"status"`
}

type kiroText struct {
	Text string `json:"text"`
}

type kiroTool struct {
	ToolSpecification kiroToolSpec `json:"toolSpecification"`
}

type kiroToolSpec struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema kiroInputSchema `json:"inputSchema"`
}

type kiroInputSchema struct {
	JSON json.RawMessage `json:"json"`
}

type kiroImage struct {
	Format string          `json:"format"`
	Source kiroImageSource `json:"source"`
}

type kiroImageSource struct {
	Bytes string `json:"bytes"`
}

type kiroAssistant struct {
	Content          string         `json:"content"`
	ToolUses         []kiroToolUse  `json:"toolUses,omitempty"`
	ReasoningContent *kiroReasoning `json:"reasoningContent,omitempty"`
}

type kiroToolUse struct {
	ToolUseID string          `json:"toolUseId"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
}

type kiroReasoning struct {
	ReasoningText   *kiroReasoningText `json:"reasoningText,omitempty"`
	RedactedContent string             `json:"redactedContent,omitempty"`
}

type kiroReasoningText struct {
	Text      string `json:"text"`
	Signature string `json:"signature"`
}

const (
	kiroOrigin           = "AI_EDITOR"
	kiroSystemAck        = "I will follow these instructions."
	kiroToolFailedText   = "Tool execution failed"
	kiroMaxToolDescRunes = 10000
)

var kiroImageFormats = map[string]string{
	"image/png":  "png",
	"image/jpeg": "jpeg",
	"image/jpg":  "jpeg",
	"image/gif":  "gif",
	"image/webp": "webp",
}

// BuildKiroPayload converts a Claude Messages request into a Kiro
// GenerateAssistantResponse body. The caller applies payload config to the result.
func BuildKiroPayload(claudeBody []byte, opts KiroRequestOptions) ([]byte, error) {
	root := ojson.ParseBytes(claudeBody)
	var msgs []kiroMessage
	if system := kiroSystemText(root.Get("system")); system != "" {
		msgs = append(msgs,
			kiroMessage{User: &kiroUserInput{Content: system}},
			kiroMessage{Assistant: &kiroAssistant{Content: kiroSystemAck}},
		)
	}
	for _, m := range root.Get("messages").Array() {
		switch m.Get("role").String() {
		case "user":
			msg, err := kiroUserFromClaude(m.Get("content"))
			if err != nil {
				return nil, err
			}
			msgs = append(msgs, msg)
		case "assistant":
			msgs = append(msgs, kiroAssistantFromClaude(m.Get("content"), opts.StripReasoning))
		}
	}
	msgs = normalizeKiroConversation(mergeAdjacentKiroRoles(msgs))
	for _, msg := range msgs {
		if msg.User != nil {
			msg.User.ModelID = opts.ModelID
			msg.User.Origin = kiroOrigin
		}
	}

	current := msgs[len(msgs)-1]
	tools, err := kiroToolsFromClaude(root.Get("tools"))
	if err != nil {
		return nil, err
	}
	if len(tools) == 0 {
		tools = kiroPlaceholderTools(msgs)
	}
	// Kiro has no tool_choice; "none" is honored by declaring no tools.
	// History that holds tool calls still needs its placeholders.
	if root.Get("tool_choice.type").String() == "none" {
		tools = kiroPlaceholderTools(msgs)
	}
	if len(tools) > 0 {
		if current.User.Context == nil {
			current.User.Context = &kiroUserContext{}
		}
		current.User.Context.Tools = tools
	}

	payload := kiroPayload{
		ConversationState: kiroConversationState{
			ConversationID:  opts.ConversationID,
			CurrentMessage:  current,
			History:         msgs[:len(msgs)-1],
			ChatTriggerType: "MANUAL",
		},
		ProfileArn:                   opts.ProfileArn,
		AgentMode:                    "vibe",
		AdditionalModelRequestFields: KiroModelRequestFields(root, opts.ModelID),
	}
	return json.Marshal(payload)
}

func kiroSystemText(system ojson.Result) string {
	if system.Type == ojson.String {
		return system.String()
	}
	var parts []string
	for _, block := range system.Array() {
		if text := block.Get("text"); text.Exists() {
			parts = append(parts, text.String())
		}
	}
	return strings.Join(parts, "\n")
}

func kiroUserFromClaude(content ojson.Result) (kiroMessage, error) {
	user := &kiroUserInput{}
	if content.Type == ojson.String {
		user.Content = content.String()
		return kiroMessage{User: user}, nil
	}
	var text strings.Builder
	var results []kiroToolResult
	for _, block := range content.Array() {
		switch block.Get("type").String() {
		case "text":
			text.WriteString(block.Get("text").String())
		case "image":
			img, err := kiroImageFromClaude(block.Get("source"))
			if err != nil {
				return kiroMessage{}, err
			}
			user.Images = append(user.Images, img)
		case "tool_result":
			results = append(results, kiroToolResultFromClaude(block))
		}
	}
	user.Content = text.String()
	if len(results) > 0 {
		user.Context = &kiroUserContext{ToolResults: results}
	}
	return kiroMessage{User: user}, nil
}

func kiroImageFromClaude(source ojson.Result) (kiroImage, error) {
	mediaType, data := source.Get("media_type").String(), source.Get("data").String()
	switch source.Get("type").String() {
	case "base64":
	case "url":
		url := source.Get("url").String()
		header, encoded, ok := strings.Cut(url, ",")
		if !strings.HasPrefix(url, "data:") || !ok || !strings.HasSuffix(header, ";base64") {
			return kiroImage{}, &KiroRequestError{Msg: "only base64 or data: URL images are supported"}
		}
		mediaType, data = strings.TrimSuffix(strings.TrimPrefix(header, "data:"), ";base64"), encoded
	default:
		return kiroImage{}, &KiroRequestError{Msg: fmt.Sprintf("unsupported image source type %q", source.Get("type").String())}
	}
	format, ok := kiroImageFormats[strings.ToLower(mediaType)]
	if !ok {
		return kiroImage{}, &KiroRequestError{Msg: fmt.Sprintf("unsupported image format %q", mediaType)}
	}
	raw, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		raw, err = base64.RawStdEncoding.DecodeString(strings.TrimRight(data, "="))
	}
	if err != nil || len(raw) == 0 {
		return kiroImage{}, &KiroRequestError{Msg: "image contains invalid or empty base64 data"}
	}
	return kiroImage{Format: format, Source: kiroImageSource{Bytes: base64.StdEncoding.EncodeToString(raw)}}, nil
}

func kiroToolResultFromClaude(block ojson.Result) kiroToolResult {
	result := kiroToolResult{ToolUseID: block.Get("tool_use_id").String(), Status: "success"}
	if block.Get("is_error").Bool() {
		result.Status = "error"
	}
	content := block.Get("content")
	switch {
	case content.Type == ojson.String:
		result.Content = []kiroText{{Text: content.String()}}
	case content.IsArray():
		for _, part := range content.Array() {
			switch {
			case part.Type == ojson.String:
				result.Content = append(result.Content, kiroText{Text: part.String()})
			case part.Get("type").String() == "text":
				result.Content = append(result.Content, kiroText{Text: part.Get("text").String()})
			default:
				result.Content = append(result.Content, kiroText{Text: part.Raw})
			}
		}
	}
	if len(result.Content) == 0 {
		result.Content = []kiroText{{Text: ""}}
	}
	return result
}

func kiroAssistantFromClaude(content ojson.Result, stripReasoning bool) kiroMessage {
	assistant := &kiroAssistant{}
	if content.Type == ojson.String {
		assistant.Content = content.String()
		return kiroMessage{Assistant: assistant}
	}
	var text, thinking strings.Builder
	var signature, redacted string
	for _, block := range content.Array() {
		switch block.Get("type").String() {
		case "text":
			text.WriteString(block.Get("text").String())
		case "tool_use":
			input := json.RawMessage(block.Get("input").Raw)
			if !block.Get("input").IsObject() {
				input = json.RawMessage(`{}`)
			}
			assistant.ToolUses = append(assistant.ToolUses, kiroToolUse{
				ToolUseID: block.Get("id").String(),
				Name:      block.Get("name").String(),
				Input:     input,
			})
		case "thinking":
			thinking.WriteString(block.Get("thinking").String())
			if sig := block.Get("signature").String(); sig != "" && signature == "" {
				signature = sig
			}
		case "redacted_thinking":
			if data := block.Get("data").String(); data != "" && redacted == "" {
				redacted = data
			}
		}
	}
	assistant.Content = text.String()
	// Kiro only accepts replayed reasoning that carries the model's signature.
	switch {
	case stripReasoning:
	case redacted != "":
		assistant.ReasoningContent = &kiroReasoning{RedactedContent: redacted}
	case thinking.Len() > 0 && signature != "":
		assistant.ReasoningContent = &kiroReasoning{ReasoningText: &kiroReasoningText{Text: thinking.String(), Signature: signature}}
	}
	return kiroMessage{Assistant: assistant}
}

// mergeAdjacentKiroRoles folds consecutive same-role messages into one, so
// parallel tool results become one batch and roles alternate.
func mergeAdjacentKiroRoles(msgs []kiroMessage) []kiroMessage {
	out := make([]kiroMessage, 0, len(msgs))
	for _, msg := range msgs {
		if len(out) == 0 {
			out = append(out, msg)
			continue
		}
		last := out[len(out)-1]
		switch {
		case last.User != nil && msg.User != nil:
			last.User.Content = joinKiroText(last.User.Content, msg.User.Content)
			last.User.Images = append(last.User.Images, msg.User.Images...)
			if msg.User.Context != nil {
				if last.User.Context == nil {
					last.User.Context = &kiroUserContext{}
				}
				last.User.Context.ToolResults = append(last.User.Context.ToolResults, msg.User.Context.ToolResults...)
			}
		case last.Assistant != nil && msg.Assistant != nil:
			last.Assistant.Content = joinKiroText(last.Assistant.Content, msg.Assistant.Content)
			last.Assistant.ToolUses = append(last.Assistant.ToolUses, msg.Assistant.ToolUses...)
			if last.Assistant.ReasoningContent == nil {
				last.Assistant.ReasoningContent = msg.Assistant.ReasoningContent
			}
		default:
			out = append(out, msg)
		}
	}
	return out
}

func joinKiroText(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	default:
		return a + "\n\n" + b
	}
}

// normalizeKiroConversation enforces Kiro's history rules on alternating
// messages: start and end with a user turn, tool-use IDs unique, and every
// tool-use batch answered by exactly its results in the next user turn.
func normalizeKiroConversation(msgs []kiroMessage) []kiroMessage {
	if len(msgs) == 0 || msgs[0].User == nil {
		msgs = append([]kiroMessage{{User: &kiroUserInput{Content: "Hello"}}}, msgs...)
	}
	out := make([]kiroMessage, 0, len(msgs)+1)
	var pending []string
	for _, msg := range msgs {
		if msg.Assistant != nil {
			if len(pending) > 0 {
				out = append(out, kiroMessage{User: &kiroUserInput{Context: &kiroUserContext{ToolResults: kiroFailedResults(pending)}}})
			}
			msg.Assistant.ToolUses = dedupeKiroToolUses(msg.Assistant.ToolUses)
			pending = pending[:0]
			for _, use := range msg.Assistant.ToolUses {
				pending = append(pending, use.ToolUseID)
			}
			out = append(out, msg)
			continue
		}
		var given []kiroToolResult
		if msg.User.Context != nil {
			given = msg.User.Context.ToolResults
		}
		// Match even without results so unanswered tool uses get failure results.
		results := matchKiroToolResults(given, pending)
		pending = pending[:0]
		if len(results) > 0 {
			msg.User.Context = &kiroUserContext{ToolResults: results}
		} else {
			msg.User.Context = nil
		}
		if msg.User.Content == "" && len(msg.User.Images) == 0 && len(results) == 0 && len(out) > 0 {
			// An emptied user turn would break alternation; keep a minimal one.
			msg.User.Content = "Continue"
		}
		out = append(out, msg)
	}
	if len(pending) > 0 {
		out = append(out, kiroMessage{User: &kiroUserInput{Context: &kiroUserContext{ToolResults: kiroFailedResults(pending)}}})
	} else if out[len(out)-1].User == nil {
		out = append(out, kiroMessage{User: &kiroUserInput{Content: "Continue"}})
	}
	return out
}

func dedupeKiroToolUses(uses []kiroToolUse) []kiroToolUse {
	seen := make(map[string]bool, len(uses))
	out := uses[:0]
	for i, use := range uses {
		if use.ToolUseID == "" {
			use.ToolUseID = fmt.Sprintf("toolUse_%d", i+1)
		}
		if seen[use.ToolUseID] {
			continue
		}
		seen[use.ToolUseID] = true
		out = append(out, use)
	}
	return out
}

// matchKiroToolResults keeps one result per expected ID in order and
// synthesizes failures for missing ones. Orphan results are dropped.
func matchKiroToolResults(results []kiroToolResult, expected []string) []kiroToolResult {
	if len(expected) == 0 {
		return nil
	}
	byID := make(map[string]kiroToolResult, len(results))
	for _, r := range results {
		if _, dup := byID[r.ToolUseID]; !dup {
			byID[r.ToolUseID] = r
		}
	}
	out := make([]kiroToolResult, 0, len(expected))
	for _, id := range expected {
		if r, ok := byID[id]; ok {
			out = append(out, r)
		} else {
			out = append(out, kiroFailedResults([]string{id})...)
		}
	}
	return out
}

func kiroFailedResults(ids []string) []kiroToolResult {
	out := make([]kiroToolResult, 0, len(ids))
	for _, id := range ids {
		out = append(out, kiroToolResult{ToolUseID: id, Content: []kiroText{{Text: kiroToolFailedText}}, Status: "error"})
	}
	return out
}

func kiroToolsFromClaude(tools ojson.Result) ([]kiroTool, error) {
	var out []kiroTool
	for _, tool := range tools.Array() {
		name := tool.Get("name").String()
		toolType := tool.Get("type").String()
		// Server tools (web_search_*, code_execution_*, ...) have no Kiro equivalent.
		// They are recognized by type; a client function that happens to be named
		// web_search is an ordinary tool.
		if toolType != "" && toolType != "custom" {
			continue
		}
		schema, err := normalizeKiroToolSchema(tool.Get("input_schema"))
		if err != nil {
			return nil, err
		}
		desc := strings.TrimSpace(tool.Get("description").String())
		if desc == "" {
			desc = name
		}
		if runes := []rune(desc); len(runes) > kiroMaxToolDescRunes {
			desc = string(runes[:kiroMaxToolDescRunes])
		}
		out = append(out, kiroTool{ToolSpecification: kiroToolSpec{Name: name, Description: desc, InputSchema: kiroInputSchema{JSON: schema}}})
	}
	return out, nil
}

func normalizeKiroToolSchema(schema ojson.Result) (json.RawMessage, error) {
	if !schema.IsObject() {
		return json.RawMessage(`{"type":"object","properties":{}}`), nil
	}
	doc := ojson.NewDocString(schema.Raw)
	for _, key := range []string{"title", "default", "examples", "$id", "$schema"} {
		if doc.Get(ojson.Escape(key)).Exists() {
			if err := doc.Delete(ojson.Escape(key)); err != nil {
				return nil, fmt.Errorf("kiro: normalize tool schema: %w", err)
			}
		}
	}
	if required := doc.Get("required"); required.Exists() && !required.IsArray() {
		if err := doc.Delete("required"); err != nil {
			return nil, fmt.Errorf("kiro: normalize tool schema: %w", err)
		}
	}
	if !doc.Get("type").Exists() {
		if err := doc.Set("type", "object"); err != nil {
			return nil, fmt.Errorf("kiro: normalize tool schema: %w", err)
		}
	}
	if doc.Get("type").String() == "object" && !doc.Get("properties").Exists() {
		if err := doc.SetRaw("properties", "{}"); err != nil {
			return nil, fmt.Errorf("kiro: normalize tool schema: %w", err)
		}
	}
	return json.RawMessage(doc.Bytes()), nil
}

// kiroPlaceholderTools declares tools referenced by history when the request
// sends none; Kiro rejects history that names undeclared tools.
func kiroPlaceholderTools(msgs []kiroMessage) []kiroTool {
	seen := map[string]bool{}
	var out []kiroTool
	for _, msg := range msgs {
		if msg.Assistant == nil {
			continue
		}
		for _, use := range msg.Assistant.ToolUses {
			if use.Name == "" || seen[use.Name] {
				continue
			}
			seen[use.Name] = true
			out = append(out, kiroTool{ToolSpecification: kiroToolSpec{Name: use.Name, Description: use.Name, InputSchema: kiroInputSchema{JSON: json.RawMessage(`{"type":"object"}`)}}})
		}
	}
	return out
}

var kiroBudgetEffort = []struct {
	limit  int64
	effort string
}{{2048, "low"}, {8192, "medium"}, {16384, "high"}, {32768, "xhigh"}}

// KiroModelRequestFields maps Claude thinking/effort settings to Kiro's
// additionalModelRequestFields for the model family. Claude models take
// thinking + output_config.effort, GPT models take reasoning.effort.
func KiroModelRequestFields(claudeRoot ojson.Result, modelID string) map[string]any {
	thinkingType := ""
	switch claudeRoot.Get("thinking.type").String() {
	case "enabled", "adaptive":
		thinkingType = "adaptive"
	case "disabled":
		thinkingType = "disabled"
	}
	effort := claudeRoot.Get("output_config.effort").String()
	if budget := claudeRoot.Get("thinking.budget_tokens").Int(); effort == "" && budget > 0 {
		effort = "max"
		for _, step := range kiroBudgetEffort {
			if budget <= step.limit {
				effort = step.effort
				break
			}
		}
	}
	display := claudeRoot.Get("thinking.display").String()

	fields := map[string]any{}
	model := strings.ToLower(modelID)
	switch {
	case strings.HasPrefix(model, "claude-"):
		if effort == "none" {
			thinkingType = "disabled"
		}
		if thinkingType != "" {
			thinking := map[string]any{"type": thinkingType}
			if display == "summarized" || display == "omitted" {
				thinking["display"] = display
			}
			fields["thinking"] = thinking
		}
		if effort != "" && thinkingType != "disabled" && !strings.Contains(model, "haiku") {
			fields["output_config"] = map[string]any{"effort": kiroClampEffort(effort, []string{"low", "medium", "high", "max"}, "high")}
		}
	case strings.HasPrefix(model, "gpt-"):
		if thinkingType == "disabled" {
			effort = "none"
		}
		if effort != "" {
			fields["reasoning"] = map[string]any{"effort": kiroClampEffort(effort, []string{"none", "low", "medium", "high", "xhigh", "max"}, "high")}
		}
	}
	if len(fields) == 0 {
		return nil
	}
	return fields
}

func kiroClampEffort(effort string, levels []string, fallback string) string {
	for _, level := range levels {
		if level == effort {
			return effort
		}
	}
	if effort == "minimal" {
		if levels[0] == "none" {
			return "none"
		}
		return "low"
	}
	return fallback
}
