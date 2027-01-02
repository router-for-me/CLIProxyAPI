package executor

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type claudeCompactionSummaryContextKey struct{}

type claudeCompactionSummaryState struct {
	baseModel      string
	compactionOpts cliproxyexecutor.Options
	decision       cliproxyexecutor.CompactionHookResponse
}

// expandClaudeResponsesCompaction rewrites sealed compaction items into context
// before translation. Unrecognized capsules fail the request instead of being dropped.
func expandClaudeResponsesCompaction(ctx context.Context, req *cliproxyexecutor.Request, opts *cliproxyexecutor.Options) error {
	return helps.ExpandResponsesCompactionCapsulesWithContext(ctx, req, opts, "claude")
}

func dropForeignClaudeCompactionItems(payload []byte) []byte {
	return helps.DropForeignResponsesCompactionItems(payload, "claude")
}

func claudeResponsesCompactionRequested(req cliproxyexecutor.Request, opts cliproxyexecutor.Options) bool {
	return opts.Alt == "responses/compact" || helps.HasResponsesCompactionTriggerRequest(req, opts)
}

func claudeCompactionSourcePayload(req cliproxyexecutor.Request, opts cliproxyexecutor.Options) []byte {
	return helps.ResponsesCompactionSourcePayload(req, opts)
}

func (e *ClaudeExecutor) executeClaudeCompaction(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	var resp cliproxyexecutor.Response
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	sourcePayload := claudeCompactionSourcePayload(req, opts)
	decision := helps.EvaluatePluginCompaction(ctx, "claude", req, opts, baseModel, sourcePayload)
	if errReject := helps.PluginCompactionRejectionError(decision); errReject != nil {
		return resp, errReject
	}
	if helps.PluginCompactionHasTakeover(decision) {
		return helps.BuildPluginCompactionResponse(ctx, nil, auth, "claude", req, opts, baseModel, decision)
	}

	var summaryPayload []byte
	if decision.Handled && len(bytes.TrimSpace(decision.SummaryBody)) > 0 {
		var errSummaryBody error
		summaryPayload, errSummaryBody = helps.SanitizePluginCompactionSummaryBody(decision.SummaryBody, baseModel)
		if errSummaryBody != nil {
			return resp, statusErr{code: http.StatusBadRequest, msg: errSummaryBody.Error()}
		}
	} else {
		summaryPayload = prepareClaudeCompactionSummaryPayloadWithPrompt(sourcePayload, baseModel, decision.SummaryPrompt)
	}
	summaryReq := cliproxyexecutor.Request{
		Model:    req.Model,
		Payload:  summaryPayload,
		Metadata: req.Metadata,
	}
	summaryOpts := opts
	summaryOpts.Alt = ""
	summaryOpts.Stream = false
	summaryOpts.OriginalRequest = nil
	summaryOpts.SourceFormat = sdktranslator.FormatOpenAIResponse
	summaryOpts.ResponseFormat = sdktranslator.FormatClaude
	summaryOpts.CompactionHooks = nil

	return e.Execute(withClaudeCompactionSummary(ctx, baseModel, opts, decision), auth, summaryReq, summaryOpts)
}

func (e *ClaudeExecutor) executeClaudeCompactionStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	summaryResp, errSummary := e.executeClaudeCompaction(ctx, auth, req, opts)
	if errSummary != nil {
		return nil, errSummary
	}
	chunks, errChunks := helps.BuildResponsesCompactionStreamChunksFromResponse(baseModel, summaryResp.Payload)
	if errChunks != nil {
		return nil, statusErr{code: http.StatusBadGateway, msg: errChunks.Error(), requestScoped: true, requestStop: true}
	}
	out := make(chan cliproxyexecutor.StreamChunk, len(chunks))
	for _, chunk := range chunks {
		out <- cliproxyexecutor.StreamChunk{Payload: chunk}
	}
	close(out)

	headers := summaryResp.Headers.Clone()
	if headers == nil {
		headers = make(http.Header)
	}
	headers.Set("Content-Type", "text/event-stream")
	return &cliproxyexecutor.StreamResult{Headers: headers, Chunks: out}, nil
}

func withClaudeCompactionSummary(ctx context.Context, baseModel string, compactionOpts cliproxyexecutor.Options, decision cliproxyexecutor.CompactionHookResponse) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	decisionCopy := decision
	decisionCopy.Headers = decision.Headers.Clone()
	return context.WithValue(ctx, claudeCompactionSummaryContextKey{}, &claudeCompactionSummaryState{
		baseModel:      baseModel,
		compactionOpts: compactionOpts,
		decision:       decisionCopy,
	})
}

func withoutClaudeCompactionSummary(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, claudeCompactionSummaryContextKey{}, (*claudeCompactionSummaryState)(nil))
}

func claudeCompactionSummaryStateFromContext(ctx context.Context) *claudeCompactionSummaryState {
	if ctx == nil {
		return nil
	}
	state, _ := ctx.Value(claudeCompactionSummaryContextKey{}).(*claudeCompactionSummaryState)
	return state
}

func validateAndExtractClaudeCompactionSummary(payload []byte) (string, error) {
	if !ojson.ValidBytes(payload) {
		return "", fmt.Errorf("compaction summary is not valid JSON")
	}
	if ojson.GetBytesNoCopy(payload, "error").Type != ojson.Null || ojson.GetBytesNoCopy(payload, "type").Str == "error" {
		return "", fmt.Errorf("compaction summary contains an upstream error")
	}
	if _, blocked := clienterror.ClaudePolicyRefusalMessage(payload); blocked {
		return "", fmt.Errorf("compaction summary contains a policy refusal")
	}
	stopReasonNode := ojson.GetBytesNoCopy(payload, "stop_reason")
	// Gateways may omit stop_reason, but an explicit null or non-string is invalid.
	if stopReasonNode.Exists() && stopReasonNode.Type != ojson.String {
		return "", fmt.Errorf("compaction summary stop_reason must be a string")
	}
	switch stopReason := strings.ToLower(strings.TrimSpace(stopReasonNode.Str)); stopReason {
	case "", "end_turn", "stop_sequence":
	default:
		return "", fmt.Errorf("compaction summary stop_reason is %q, want \"end_turn\" or \"stop_sequence\"", stopReason)
	}
	// A Claude content array is authoritative, even when empty or invalid.
	content := ojson.GetBytesNoCopy(payload, "content")
	if !content.IsArray() {
		return helps.ExtractGatewayCompactionSummary(payload)
	}
	var textParts []string
	for _, block := range content.Array() {
		typeNode := block.Get("type")
		blockType := ""
		if typeNode.Type == ojson.String {
			blockType = strings.ToLower(strings.TrimSpace(typeNode.String()))
		}
		switch blockType {
		case "text":
			textNode := block.Get("text")
			if textNode.Type != ojson.String {
				return "", fmt.Errorf("compaction summary text block has non-string text")
			}
			if textNode.String() != "" {
				textParts = append(textParts, textNode.String())
			}
		case "thinking", "redacted_thinking":
		default:
			if blockType == "" {
				blockType = "missing"
			}
			return "", fmt.Errorf("compaction summary content block type is %q, want \"text\" or thinking", blockType)
		}
	}
	joined := strings.Join(textParts, "\n")
	if strings.TrimSpace(joined) == "" {
		return "", fmt.Errorf("extract summary: no summary text found in upstream response")
	}
	return strings.Clone(joined), nil
}

func buildClaudeCompactionResponse(ctx context.Context, modelName string, state *claudeCompactionSummaryState, summaryPayload []byte, detail usage.Detail, headers http.Header) (cliproxyexecutor.Response, error) {
	summaryText, errValidate := validateAndExtractClaudeCompactionSummary(summaryPayload)
	if errValidate != nil {
		return cliproxyexecutor.Response{}, statusErr{code: http.StatusBadGateway, msg: errValidate.Error(), requestScoped: true, requestStop: true}
	}
	capsule, sealedResponseID, sealedItemID, errSeal := helps.SealResponsesCompactionSummary(withoutClaudeCompactionSummary(ctx), "claude", modelName, state.baseModel, state.compactionOpts, summaryText)
	if errSeal != nil {
		return cliproxyexecutor.Response{}, statusErr{code: http.StatusBadGateway, msg: fmt.Errorf("seal compaction capsule: %w", errSeal).Error(), requestScoped: true, requestStop: true}
	}
	responseID, itemID := helps.ResolveCompactionIDs(state.decision, sealedResponseID, sealedItemID, capsule)
	return cliproxyexecutor.Response{
		Payload: helps.BuildResponsesCompactionResponseWithUsage(state.baseModel, capsule, responseID, itemID, claudeCompactionResponsesUsage(detail)),
		Headers: helps.MergeCompactionHeaders(headers, state.decision.Headers),
	}, nil
}

// prepareClaudeCompactionSummaryPayload keeps tool definitions that Claude needs
// in order to accept tool_use history, while still asking for a text summary.
func prepareClaudeCompactionSummaryPayload(payload []byte, modelName string) []byte {
	return prepareClaudeCompactionSummaryPayloadWithPrompt(payload, modelName, "")
}

func prepareClaudeCompactionSummaryPayloadWithPrompt(payload []byte, modelName, summaryPrompt string) []byte {
	doc := ojson.NewDoc(payload)
	helps.PrepareCompactionSummaryPayloadWithToolsDocWithPrompt(doc, modelName, summaryPrompt)
	// Clear tool_choice so allowed_tools cannot filter out historical tools
	// before finalizeClaudeCompactionSummaryBodyDoc sets tool_choice=none.
	if doc.Get("tool_choice").Exists() {
		_ = doc.Delete("tool_choice")
	}
	return doc.Bytes()
}

// finalizeClaudeCompactionSummaryBody runs after built-in translation and before
// user payload rules. Tool history stays structured when definitions exist, and
// tool_choice none stops the summary turn from calling a tool. History without
// definitions is flattened so Anthropic does not reject orphan tool blocks.
func finalizeClaudeCompactionSummaryBody(body []byte) []byte {
	doc := ojson.NewDoc(body)
	if !finalizeClaudeCompactionSummaryBodyDoc(doc) {
		return body
	}
	return doc.Bytes()
}

func finalizeClaudeCompactionSummaryBodyDoc(doc *ojson.Doc) bool {
	if doc == nil {
		return false
	}
	if claudeDocHasToolDefinitions(doc) {
		return doc.SetRawBytes("tool_choice", []byte(`{"type":"none"}`)) == nil
	}
	return flattenClaudeToolBlocksForCompactionDoc(doc)
}

func claudeBodyHasToolDefinitions(body []byte) bool {
	tools := ojson.GetBytesNoCopy(body, "tools")
	if tools.IsArray() && len(tools.Array()) > 0 {
		return true
	}
	return claudeMessagesHaveInlineToolDefinition(ojson.GetBytesNoCopy(body, "messages"))
}

func claudeDocHasToolDefinitions(doc *ojson.Doc) bool {
	if doc == nil {
		return false
	}
	tools := doc.Get("tools")
	if tools.IsArray() && len(tools.Array()) > 0 {
		return true
	}
	return claudeMessagesHaveInlineToolDefinition(doc.Get("messages"))
}

func claudeMessagesHaveInlineToolDefinition(messages ojson.Result) bool {
	if !messages.IsArray() {
		return false
	}
	found := false
	messages.ForEach(func(_, msg ojson.Result) bool {
		content := msg.Get("content")
		if !content.IsArray() {
			return true
		}
		content.ForEach(func(_, part ojson.Result) bool {
			if part.Get("type").String() == "tool_addition" &&
				part.Get("tool.type").String() == "tool_definition" &&
				part.Get("tool.definition").IsObject() {
				found = true
				return false
			}
			return true
		})
		return !found
	})
	return found
}

func flattenClaudeToolBlocksForCompaction(body []byte) []byte {
	doc := ojson.NewDoc(body)
	if !flattenClaudeToolBlocksForCompactionDoc(doc) {
		return body
	}
	return doc.Bytes()
}

func flattenClaudeToolBlocksForCompactionDoc(doc *ojson.Doc) bool {
	if doc == nil {
		return false
	}
	messages := doc.Get("messages")
	if !messages.IsArray() {
		return false
	}
	changed := false
	rewritten := make([]string, 0, len(messages.Array()))
	for _, msg := range messages.Array() {
		content := msg.Get("content")
		if !content.IsArray() {
			rewritten = append(rewritten, msg.Raw)
			continue
		}
		parts := make([]string, 0, len(content.Array()))
		msgChanged := false
		for _, part := range content.Array() {
			switch part.Get("type").String() {
			case "tool_use":
				text := fmt.Sprintf("Tool call %s (%s): %s", part.Get("name").String(), part.Get("id").String(), part.Get("input").Raw)
				block, _ := ojson.SetBytes([]byte(`{"type":"text","text":""}`), "text", text)
				parts = append(parts, string(block))
				msgChanged = true
			case "tool_result":
				result := part.Get("content")
				resultText := result.Raw
				if result.Type == ojson.String {
					resultText = result.String()
				}
				text := fmt.Sprintf("Tool result %s: %s", part.Get("tool_use_id").String(), resultText)
				block, _ := ojson.SetBytes([]byte(`{"type":"text","text":""}`), "text", text)
				parts = append(parts, string(block))
				msgChanged = true
			default:
				parts = append(parts, part.Raw)
			}
		}
		if !msgChanged {
			rewritten = append(rewritten, msg.Raw)
			continue
		}
		changed = true
		updated, _ := ojson.SetRawBytes([]byte(msg.Raw), "content", []byte("["+strings.Join(parts, ",")+"]"))
		rewritten = append(rewritten, string(updated))
	}
	if !changed {
		return false
	}
	return doc.SetRawBytes("messages", []byte("["+strings.Join(rewritten, ",")+"]")) == nil
}

func parseClaudeCompactionUsage(payload []byte) usage.Detail {
	switch {
	case ojson.GetBytesNoCopy(payload, "content").IsArray():
		return helps.ParseClaudeUsage(payload)
	case ojson.GetBytesNoCopy(payload, "candidates").IsArray(), ojson.GetBytesNoCopy(payload, "response.candidates").IsArray():
		return helps.ParseGeminiUsage(payload)
	case ojson.GetBytesNoCopy(payload, "response.usage").IsObject():
		// ParseCodexUsage can succeed on service_tier alone, with counts at the top level.
		detail, ok := helps.ParseCodexUsage(payload)
		if ok && (detail.InputTokens > 0 || detail.OutputTokens > 0 || detail.TotalTokens > 0 ||
			detail.CacheReadTokens > 0 || detail.ReasoningTokens > 0) {
			return detail
		}
	}
	// Both Chat and unwrapped Responses carry OpenAI usage at the top level.
	return helps.ParseOpenAIUsage(payload)
}

func claudeCompactionResponsesUsage(detail usage.Detail) cliproxyexecutor.CompactionUsage {
	// Responses includes Claude cache reads and writes in input and Gemini
	// thoughts in output. Keep the original provider counters for reporting.
	input, output := detail.InputTokens, detail.OutputTokens
	if b := detail.TokenBreakdown; b.Quality == usage.TokenAccountingQualityComplete {
		input, output = b.Input.TotalTokens, b.Output.TotalTokens
	}
	return cliproxyexecutor.CompactionUsage{
		InputTokens:     int(input),
		OutputTokens:    int(output),
		TotalTokens:     int(detail.TotalTokens),
		CachedTokens:    int(detail.CacheReadTokens),
		ReasoningTokens: int(detail.ReasoningTokens),
	}
}
