package pluginhost

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/homeplugins"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type pluginCompactionStatusError struct {
	code int
	msg  string
}

func (e *pluginCompactionStatusError) Error() string {
	if e == nil {
		return ""
	}
	return e.msg
}

func (e *pluginCompactionStatusError) StatusCode() int {
	if e == nil {
		return http.StatusInternalServerError
	}
	return e.code
}

func pluginCompactionExpandError(err error) error {
	if err == nil {
		return nil
	}
	var hookErr *helps.CompactionHookError
	if errors.As(err, &hookErr) {
		return hookErr
	}
	return &pluginCompactionStatusError{
		code: http.StatusBadRequest,
		msg:  err.Error(),
	}
}

func validatePluginLocalCompactionSource(ctx context.Context, payload []byte) error {
	prevID := strings.TrimSpace(ojson.GetBytesNoCopy(payload, "previous_response_id").String())
	reqType := strings.TrimSpace(ojson.GetBytesNoCopy(payload, "type").String())
	if prevID != "" || reqType == "response.append" {
		if coreexecutor.DownstreamWebsocket(ctx) {
			return &coreexecutor.UpstreamWebsocketTurnError{
				FullContextRequired: true,
				EventID:             strings.Clone(strings.TrimSpace(ojson.GetBytesNoCopy(payload, "event_id").String())),
			}
		}
		return &pluginCompactionStatusError{
			code: http.StatusBadRequest,
			msg:  "local summary compaction requires full conversation input without previous_response_id",
		}
	}
	if !helps.HasResponsesCompactionConversationInput(payload) {
		return &pluginCompactionStatusError{
			code: http.StatusBadRequest,
			msg:  "local summary compaction requires non-empty conversation input",
		}
	}
	return nil
}

func (a *executorAdapter) expandResponsesCompactionCapsules(ctx context.Context, req *coreexecutor.Request, opts *coreexecutor.Options, inputFormat sdktranslator.Format) error {
	var errExpand error
	if inputFormat == sdktranslator.FormatOpenAIResponse {
		errExpand = helps.ExpandRecognizedResponsesCompactionCapsulesWithContext(ctx, req, opts, a.Identifier())
	} else {
		errExpand = helps.ExpandResponsesCompactionCapsulesWithContext(ctx, req, opts, a.Identifier())
	}
	return pluginCompactionExpandError(errExpand)
}

func (a *executorAdapter) usesHostResponsesCompaction(req coreexecutor.Request, opts coreexecutor.Options) (bool, error) {
	inputRequested := executorInputFormat(req, opts)
	if inputRequested != sdktranslator.FormatOpenAIResponse {
		return false, nil
	}
	requestedFormat := executorRequestedFormat(req, opts)
	inputFormat, errInput := a.selectExecutorInputFormat(inputRequested)
	if errInput != nil {
		return false, errInput
	}
	outputFormat, errOutput := a.selectExecutorOutputFormat(requestedFormat, inputFormat)
	if errOutput != nil {
		return false, errOutput
	}
	if inputFormat == sdktranslator.FormatOpenAIResponse && outputFormat == sdktranslator.FormatOpenAIResponse {
		return false, nil
	}
	if requestedFormat != "" && requestedFormat != sdktranslator.FormatOpenAIResponse {
		return false, &pluginCompactionStatusError{
			code: http.StatusBadRequest,
			msg:  fmt.Sprintf("responses compaction requires openai-response output format, got %q", requestedFormat),
		}
	}
	return true, nil
}

func (a *executorAdapter) resolveCompactionBaseModel(ctx context.Context, model string) string {
	grant, local := homeplugins.ExecutorGrant(ctx)
	baseModel := strings.TrimSpace(model)
	if local {
		baseModel = grant.Model
	}
	modelInfo := a.lookupPluginModelInfo(baseModel)
	if parsed := thinking.ParseSuffix(model); !local && parsed.HasSuffix && modelInfo == nil {
		baseModel = strings.TrimSpace(parsed.ModelName)
	}
	if baseModel == "" {
		baseModel = model
	}
	return baseModel
}

func (a *executorAdapter) executeHostResponsesCompaction(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (coreexecutor.Response, *pluginapi.UsageAttribution, error) {
	if auth == nil {
		if errGrant := a.validateHomeLocalExecutorGrant(ctx); errGrant != nil {
			return coreexecutor.Response{}, nil, errGrant
		}
	}
	if opts.SourceFormat == "" {
		opts.SourceFormat = executorInputFormat(req, opts)
	}
	if errExpand := a.expandResponsesCompactionCapsules(ctx, &req, &opts, sdktranslator.FormatOpenAI); errExpand != nil {
		return coreexecutor.Response{}, nil, errExpand
	}

	baseModel := a.resolveCompactionBaseModel(ctx, req.Model)
	sourcePayload := helps.ResponsesCompactionSourcePayload(req, opts)
	decision := helps.EvaluatePluginCompaction(ctx, a.Identifier(), req, opts, baseModel, sourcePayload)
	if errReject := helps.PluginCompactionRejectionError(decision); errReject != nil {
		return coreexecutor.Response{}, nil, errReject
	}
	if helps.PluginCompactionHasTakeover(decision) {
		resp, errBuild := helps.BuildPluginCompactionResponse(ctx, a.newUsageReporter(ctx, auth, req.Model), auth, a.Identifier(), req, opts, baseModel, decision)
		return resp, nil, errBuild
	}
	if !decision.Handled || len(bytes.TrimSpace(decision.SummaryBody)) == 0 {
		if errValidate := validatePluginLocalCompactionSource(ctx, sourcePayload); errValidate != nil {
			return coreexecutor.Response{}, nil, errValidate
		}
	}

	summaryPayload, errPrep := helps.PreparePluginOrDefaultCompactionSummaryPayload(sourcePayload, baseModel, decision, false)
	if errPrep != nil {
		return coreexecutor.Response{}, nil, &pluginCompactionStatusError{
			code: http.StatusBadRequest,
			msg:  errPrep.Error(),
		}
	}

	summaryReq := req
	summaryReq.Format = sdktranslator.FormatOpenAIResponse
	summaryReq.Payload = summaryPayload

	summaryOpts := opts
	summaryOpts.Alt = ""
	summaryOpts.Stream = false
	summaryOpts.OriginalRequest = nil
	summaryOpts.SourceFormat = sdktranslator.FormatOpenAIResponse
	summaryOpts.ResponseFormat = sdktranslator.FormatOpenAIResponse
	summaryOpts.CompactionHooks = nil

	return a.executePreparedWithAttribution(ctx, auth, summaryReq, summaryOpts, func(summaryResp coreexecutor.Response) (coreexecutor.Response, error) {
		respPayload, errBuild := helps.BuildResponsesCompactionResponseFromSummaryWithHooks(ctx, a.Identifier(), req.Model, baseModel, opts, decision, summaryResp.Payload)
		if errBuild != nil {
			return coreexecutor.Response{}, &pluginCompactionStatusError{
				code: http.StatusBadGateway,
				msg:  errBuild.Error(),
			}
		}
		return coreexecutor.Response{
			Payload:  respPayload,
			Metadata: cloneAnyMap(summaryResp.Metadata),
			Headers:  helps.MergeCompactionHeaders(summaryResp.Headers, decision.Headers),
		}, nil
	})
}

func (a *executorAdapter) executeHostResponsesCompactionStream(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (*coreexecutor.StreamResult, *pluginapi.UsageAttribution, error) {
	baseModel := a.resolveCompactionBaseModel(ctx, req.Model)
	summaryResp, attribution, errSummary := a.executeHostResponsesCompaction(ctx, auth, req, opts)
	if errSummary != nil {
		return nil, attribution, errSummary
	}

	chunks, errChunks := helps.BuildResponsesCompactionStreamChunksFromResponse(baseModel, summaryResp.Payload)
	if errChunks != nil {
		return nil, attribution, &pluginCompactionStatusError{
			code: http.StatusBadGateway,
			msg:  errChunks.Error(),
		}
	}

	out := make(chan coreexecutor.StreamChunk, len(chunks))
	for _, chunk := range chunks {
		out <- coreexecutor.StreamChunk{Payload: chunk}
	}
	close(out)

	headers := cloneHeader(summaryResp.Headers)
	if headers == nil {
		headers = make(http.Header)
	}
	headers.Set("Content-Type", "text/event-stream")

	return &coreexecutor.StreamResult{
		Headers: headers,
		Chunks:  out,
	}, attribution, nil
}
