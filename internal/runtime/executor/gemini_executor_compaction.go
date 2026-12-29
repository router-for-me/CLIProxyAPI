package executor

import (
	"context"
	"net/http"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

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
	summaryCtx := helps.WithGeminiCompactionSummary(ctx)
	summaryResp, errSummary := e.Execute(summaryCtx, auth, summaryReq, summaryOpts)
	if errSummary != nil {
		return resp, errSummary
	}
	if errValidate := helps.ValidateGeminiCompactionSummaryResponse(summaryResp.Payload); errValidate != nil {
		return resp, statusErr{code: http.StatusBadGateway, msg: errValidate.Error()}
	}
	payload, errBuild := helps.BuildResponsesCompactionResponseFromSummaryWithHooks(ctx, e.Identifier(), req.Model, baseModel, opts, decision, summaryResp.Payload)
	if errBuild != nil {
		return resp, statusErr{code: http.StatusBadGateway, msg: errBuild.Error()}
	}
	return cliproxyexecutor.Response{Payload: payload, Headers: helps.MergeCompactionHeaders(summaryResp.Headers, decision.Headers)}, nil
}

func (e *GeminiExecutor) executeGeminiResponsesCompactionStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	resp, errCompact := e.executeGeminiResponsesCompaction(ctx, auth, req, opts)
	if errCompact != nil {
		return nil, errCompact
	}
	chunks, errChunks := helps.BuildResponsesCompactionStreamChunksFromResponse(thinking.ParseSuffix(req.Model).ModelName, resp.Payload)
	if errChunks != nil {
		return nil, statusErr{code: http.StatusBadGateway, msg: errChunks.Error()}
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
