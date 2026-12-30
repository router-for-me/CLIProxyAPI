package executor

import (
	"context"
	"net/http"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// SupportsResponsesCompactionReplay advertises only the implemented Gemini route.
// Native Interactions has a separate identifier and retains its existing behavior.
func (e *GeminiExecutor) SupportsResponsesCompactionReplay(auth *cliproxyauth.Auth) bool {
	return e != nil && e.Identifier() == "gemini" && auth != nil && strings.EqualFold(strings.TrimSpace(auth.Provider), "gemini")
}

// SupportsResponsesCompactionReplayFormats limits Gemini to core CPA replay.
func (e *GeminiExecutor) SupportsResponsesCompactionReplayFormats(auth *cliproxyauth.Auth, formats cliproxyauth.ResponsesCompactionReplayFormats) bool {
	return e.SupportsResponsesCompactionReplay(auth) && cliproxyauth.ResponsesCompactionReplayCPA.Supports(formats)
}

// executeGeminiResponsesCompaction summarizes through the selected Gemini credential
// and returns a CPA capsule that subsequent Responses requests can replay.
func (e *GeminiExecutor) executeGeminiResponsesCompaction(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	var resp cliproxyexecutor.Response
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	source := helps.ResponsesCompactionSourcePayload(req, opts)
	decision := helps.EvaluatePluginCompaction(ctx, e.Identifier(), req, opts, baseModel, source)
	if errReject := helps.PluginCompactionRejectionError(decision); errReject != nil {
		return resp, errReject
	}
	if helps.PluginCompactionHasTakeover(decision) {
		return helps.BuildPluginCompactionResponse(ctx, nil, auth, e.Identifier(), req, opts, baseModel, decision)
	}
	state := helps.GeminiCompactionStateCarrierFromContext(ctx)
	if state == nil {
		state = new(helps.GeminiCompactionSummaryState)
	}
	state.Provider, state.Model, state.BaseModel = e.Identifier(), req.Model, baseModel
	state.Options, state.Decision = opts, decision
	sourceReq := req
	sourceReq.Payload = source
	// Capture client identity before summary preparation can remove source fields.
	// Without one, let replay derive its fallback from translated Gemini contents.
	state.ReplaySessionKey = antigravityReasoningReplayClientSessionKey(ctx, sourceReq, opts)
	summaryPayload, errPrepare := helps.PrepareGeminiCompactionSummaryPayload(source, baseModel, decision)
	if errPrepare != nil {
		return resp, statusErr{code: http.StatusBadRequest, msg: errPrepare.Error()}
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
	summaryCtx := helps.WithGeminiCompactionSummaryState(ctx, state)
	summaryResp, errSummary := e.Execute(summaryCtx, auth, summaryReq, summaryOpts)
	if errSummary != nil {
		return resp, errSummary
	}
	return cliproxyexecutor.Response{Payload: summaryResp.Payload, Headers: helps.MergeCompactionHeaders(summaryResp.Headers, decision.Headers)}, nil
}

func (e *GeminiExecutor) executeGeminiResponsesCompactionStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	cliproxyexecutor.MarkLocalWebsocketTurn(ctx)
	state := &helps.GeminiCompactionSummaryState{Stream: true}
	ctx = helps.WithGeminiCompactionStateCarrier(ctx, state)
	resp, errCompact := e.executeGeminiResponsesCompaction(ctx, auth, req, opts)
	if errCompact != nil {
		return nil, errCompact
	}
	chunks := state.Frames
	if chunks == nil {
		// Plugin takeover returns a completed capsule without nested generation.
		var errChunks error
		chunks, errChunks = helps.BuildResponsesCompactionStreamChunksFromResponse(thinking.ParseSuffix(req.Model).ModelName, resp.Payload)
		if errChunks != nil {
			return nil, newGeminiCompactionResultError(errChunks)
		}
	}
	out := make(chan cliproxyexecutor.StreamChunk, len(chunks))
	for _, chunk := range chunks {
		out <- cliproxyexecutor.StreamChunk{Payload: chunk}
	}
	close(out)
	headers := resp.Headers.Clone()
	if headers == nil {
		headers = make(http.Header)
	}
	headers.Set("Content-Type", "text/event-stream")
	return &cliproxyexecutor.StreamResult{Headers: headers, Chunks: out}, nil
}

// Local post-generation failures belong to this request, not its healthy credential.
func newGeminiCompactionResultError(err error) error {
	return statusErr{code: http.StatusBadGateway, msg: err.Error(), cause: err, requestScoped: true, requestStop: true}
}
