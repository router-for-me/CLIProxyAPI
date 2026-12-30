package executor

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type geminiCompactionSummaryKey struct{}

type geminiCompactionReplaySessionKey struct{}

func withGeminiCompactionSummary(ctx context.Context, replaySessionKey string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx = context.WithValue(ctx, geminiCompactionSummaryKey{}, true)
	if replaySessionKey = strings.TrimSpace(replaySessionKey); replaySessionKey != "" {
		ctx = context.WithValue(ctx, geminiCompactionReplaySessionKey{}, replaySessionKey)
	}
	return ctx
}

func isGeminiCompactionSummary(ctx context.Context) bool {
	return ctx != nil && ctx.Value(geminiCompactionSummaryKey{}) == true
}

func geminiCompactionReplaySessionKeyFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if value, ok := ctx.Value(geminiCompactionReplaySessionKey{}).(string); ok {
		return strings.TrimSpace(value)
	}
	return ""
}

// disableGeminiCompactionToolExecutionDoc keeps inert function declarations so
// historical functionCall/functionResponse turns remain valid while disabling
// all tool execution on compaction summary requests before payload finalization.
func disableGeminiCompactionToolExecutionDoc(doc *ojson.Doc) {
	if doc == nil {
		return
	}
	hadTools := false
	if tools := doc.Get("tools"); tools.IsArray() {
		kept := make([]string, 0, len(tools.Array()))
		for _, entry := range tools.Array() {
			if !entry.IsObject() {
				continue
			}
			for _, field := range []string{"functionDeclarations", "function_declarations"} {
				decls := entry.Get(field)
				if decls.IsArray() && len(decls.Array()) > 0 {
					toolDoc := ojson.NewDocString("{}")
					if toolDoc.SetRawBytes("functionDeclarations", []byte(decls.Raw)) == nil {
						kept = append(kept, toolDoc.String())
					}
					break
				}
			}
		}
		if len(kept) > 0 {
			hadTools = true
			_ = doc.SetRaw("tools", "["+strings.Join(kept, ",")+"]")
		} else {
			_ = doc.Delete("tools")
		}
	}
	for _, field := range []string{"additional_tools", "additionalTools", "tool_choice", "toolChoice"} {
		if doc.Get(field).Exists() {
			_ = doc.Delete(field)
		}
	}
	if hadTools || doc.Get("toolConfig").Exists() || doc.Get("tool_config").Exists() {
		_ = doc.Delete("tool_config")
		_ = doc.SetRaw("toolConfig", `{"functionCallingConfig":{"mode":"NONE"}}`)
	}
}

// validateGeminiCompactionTools performs read-only verification after payload
// finalization so user payload rules remain authoritative without allowing
// active tool execution on a summary turn.
func validateGeminiCompactionTools(doc *ojson.Doc) error {
	if doc == nil {
		return nil
	}
	if !helps.AntigravityCompactionToolsSafe(doc) {
		return statusErr{
			code:          http.StatusBadRequest,
			msg:           "gemini compaction requires unambiguous, disabled tool controls",
			requestScoped: true,
			requestStop:   true,
		}
	}
	return nil
}

// validateGeminiRawCompactionSummaryFinishReason verifies that the raw Gemini
// candidate terminated cleanly with STOP before response translation maps
// missing or unspecified finish reasons to completed.
func validateGeminiRawCompactionSummaryFinishReason(data []byte) error {
	candidates := ojson.GetBytesNoCopy(data, "candidates")
	if !candidates.IsArray() {
		candidates = ojson.GetBytesNoCopy(data, "response.candidates")
	}
	candList := candidates.Array()
	if len(candList) == 0 {
		return statusErr{
			code:          http.StatusBadGateway,
			msg:           "gemini compaction summary returned no candidates",
			requestScoped: true,
			requestStop:   true,
		}
	}
	cand := candList[0]
	finishReason := strings.TrimSpace(cand.Get("finishReason").String())
	if finishReason == "" {
		finishReason = strings.TrimSpace(cand.Get("finish_reason").String())
	}
	if strings.ToUpper(finishReason) != "STOP" {
		display := finishReason
		if display == "" {
			display = "missing"
		}
		return statusErr{
			code:          http.StatusBadGateway,
			msg:           fmt.Sprintf("gemini compaction summary finished with %q, want \"STOP\"", display),
			requestScoped: true,
			requestStop:   true,
		}
	}
	return nil
}

func validateGeminiCompactionSummaryOutput(payload []byte) error {
	for _, path := range []string{"output", "response.output"} {
		if output := ojson.GetBytesNoCopy(payload, path); output.IsArray() {
			for _, item := range output.Array() {
				switch item.Get("type").Str {
				case "message", "reasoning":
				default:
					return statusErr{
						code:          http.StatusBadGateway,
						msg:           "gemini compaction returned a non-summary output item",
						requestScoped: true,
						requestStop:   true,
					}
				}
			}
		}
	}
	if errStatus := helps.ValidateResponsesCompactionSummaryStatus(payload); errStatus != nil {
		return statusErr{
			code:          http.StatusBadGateway,
			msg:           errStatus.Error(),
			requestScoped: true,
			requestStop:   true,
		}
	}
	summaryText, errExtract := helps.ExtractAntigravitySummaryText(payload)
	if errExtract != nil {
		return statusErr{
			code:          http.StatusBadGateway,
			msg:           fmt.Errorf("extract summary: %w", errExtract).Error(),
			requestScoped: true,
			requestStop:   true,
		}
	}
	if strings.TrimSpace(summaryText) == "" {
		return statusErr{
			code:          http.StatusBadGateway,
			msg:           "gemini compaction summary is empty",
			requestScoped: true,
			requestStop:   true,
		}
	}
	return nil
}

func (e *GeminiExecutor) executeGeminiResponsesCompaction(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (resp cliproxyexecutor.Response, err error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	sourcePayload := helps.ResponsesCompactionSourcePayload(req, opts)
	decision := helps.EvaluatePluginCompaction(ctx, e.Identifier(), req, opts, baseModel, sourcePayload)
	if errReject := helps.PluginCompactionRejectionError(decision); errReject != nil {
		return resp, errReject
	}
	if helps.PluginCompactionHasTakeover(decision) {
		return helps.BuildPluginCompactionResponse(ctx, nil, auth, e.Identifier(), req, opts, baseModel, decision)
	}
	if !(decision.Handled && len(bytes.TrimSpace(decision.SummaryBody)) > 0) && !helps.HasResponsesCompactionConversationInput(sourcePayload) {
		return resp, statusErr{
			code:          http.StatusBadRequest,
			msg:           "local summary compaction requires non-empty conversation input",
			requestScoped: true,
			requestStop:   true,
		}
	}

	replaySessionKey := antigravityReasoningReplayClientSessionKey(ctx, req, opts)
	summaryPayload, errPrep := helps.PreparePluginOrDefaultCompactionSummaryPayloadWithTools(sourcePayload, baseModel, decision)
	if errPrep != nil {
		return resp, statusErr{
			code:          http.StatusBadRequest,
			msg:           errPrep.Error(),
			requestScoped: true,
			requestStop:   true,
		}
	}

	summaryReq := req
	summaryReq.Payload = summaryPayload
	summaryOpts := opts
	summaryOpts.Alt = ""
	summaryOpts.Stream = false
	summaryOpts.OriginalRequest = nil
	summaryOpts.SourceFormat = sdktranslator.FormatOpenAIResponse
	summaryOpts.ResponseFormat = sdktranslator.FormatOpenAIResponse
	summaryOpts.CompactionHooks = nil

	summaryResp, errSummary := e.Execute(withGeminiCompactionSummary(ctx, replaySessionKey), auth, summaryReq, summaryOpts)
	if errSummary != nil {
		return resp, errSummary
	}
	if errVal := validateGeminiCompactionSummaryOutput(summaryResp.Payload); errVal != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, errVal)
		return resp, errVal
	}

	respBytes, errBuild := helps.BuildResponsesCompactionResponseFromSummaryWithHooks(ctx, e.Identifier(), req.Model, baseModel, opts, decision, summaryResp.Payload)
	if errBuild != nil {
		errCompaction := statusErr{
			code:          http.StatusBadGateway,
			msg:           errBuild.Error(),
			requestScoped: true,
			requestStop:   true,
		}
		helps.RecordAPIResponseError(ctx, e.cfg, errCompaction)
		return resp, errCompaction
	}
	return cliproxyexecutor.Response{
		Payload: respBytes,
		Headers: helps.MergeCompactionHeaders(summaryResp.Headers, decision.Headers),
	}, nil
}

func (e *GeminiExecutor) executeGeminiResponsesCompactionStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	cliproxyexecutor.MarkLocalWebsocketTurn(ctx)
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	compactionResp, errCompact := e.executeGeminiResponsesCompaction(ctx, auth, req, opts)
	if errCompact != nil {
		return nil, errCompact
	}
	chunks, errChunks := helps.BuildResponsesCompactionStreamChunksFromResponse(baseModel, compactionResp.Payload)
	if errChunks != nil {
		errCompaction := statusErr{
			code:          http.StatusBadGateway,
			msg:           errChunks.Error(),
			requestScoped: true,
			requestStop:   true,
		}
		helps.RecordAPIResponseError(ctx, e.cfg, errCompaction)
		return nil, errCompaction
	}
	out := make(chan cliproxyexecutor.StreamChunk, len(chunks))
	for _, chunk := range chunks {
		out <- cliproxyexecutor.StreamChunk{Payload: chunk}
	}
	close(out)

	headers := compactionResp.Headers.Clone()
	if headers == nil {
		headers = make(http.Header)
	}
	headers.Set("Content-Type", "text/event-stream")
	return &cliproxyexecutor.StreamResult{
		Headers: headers,
		Chunks:  out,
	}, nil
}
