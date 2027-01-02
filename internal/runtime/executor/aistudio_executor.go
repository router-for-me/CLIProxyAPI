// Package executor provides runtime execution capabilities for various AI service providers.
// This file implements the AI Studio executor that routes requests through a websocket-backed
// transport for the AI Studio provider.
package executor

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	internalsignature "github.com/router-for-me/CLIProxyAPI/v8/internal/signature"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/wsrelay"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// AIStudioExecutor routes AI Studio requests through a websocket-backed transport.
type AIStudioExecutor struct {
	provider string
	relay    *wsrelay.Manager
	cfg      *config.Config
}

// NewAIStudioExecutor creates a new AI Studio executor instance.
//
// Parameters:
//   - cfg: The application configuration
//   - provider: The provider name
//   - relay: The websocket relay manager
//
// Returns:
//   - *AIStudioExecutor: A new AI Studio executor instance
func NewAIStudioExecutor(cfg *config.Config, provider string, relay *wsrelay.Manager) *AIStudioExecutor {
	return &AIStudioExecutor{provider: strings.ToLower(provider), relay: relay, cfg: cfg}
}

// Identifier returns the executor identifier.
func (e *AIStudioExecutor) Identifier() string { return "aistudio" }

// PrepareRequest prepares the HTTP request for execution.
func (e *AIStudioExecutor) PrepareRequest(req *http.Request, auth *cliproxyauth.Auth) error {
	if req == nil {
		return nil
	}
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	util.ApplyCustomHeadersFromAttrs(req, attrs)
	return nil
}

// HttpRequest forwards an arbitrary HTTP request through the websocket relay.
func (e *AIStudioExecutor) HttpRequest(ctx context.Context, auth *cliproxyauth.Auth, req *http.Request) (*http.Response, error) {
	if req == nil {
		return nil, fmt.Errorf("aistudio executor: request is nil")
	}
	if ctx == nil {
		ctx = req.Context()
	}
	if e.relay == nil {
		return nil, fmt.Errorf("aistudio executor: ws relay is nil")
	}
	if auth == nil || auth.ID == "" {
		return nil, fmt.Errorf("aistudio executor: missing auth")
	}
	httpReq := req.WithContext(ctx)
	if err := e.PrepareRequest(httpReq, auth); err != nil {
		return nil, err
	}
	if httpReq.URL == nil || strings.TrimSpace(httpReq.URL.String()) == "" {
		return nil, fmt.Errorf("aistudio executor: request URL is empty")
	}

	var body []byte
	if httpReq.Body != nil {
		b, errRead := io.ReadAll(httpReq.Body)
		if errRead != nil {
			return nil, errRead
		}
		body = b
		httpReq.Body = io.NopCloser(bytes.NewReader(b))
	}

	wsReq := &wsrelay.HTTPRequest{
		Method:  httpReq.Method,
		URL:     httpReq.URL.String(),
		Headers: httpReq.Header.Clone(),
		Body:    body,
	}
	wsResp, errRelay := e.relay.NonStream(ctx, auth.ID, wsReq)
	if errRelay != nil {
		return nil, errRelay
	}
	if wsResp == nil {
		return nil, fmt.Errorf("aistudio executor: ws response is nil")
	}

	statusText := http.StatusText(wsResp.Status)
	if statusText == "" {
		statusText = "Unknown"
	}
	resp := &http.Response{
		StatusCode:    wsResp.Status,
		Status:        fmt.Sprintf("%d %s", wsResp.Status, statusText),
		Header:        wsResp.Headers.Clone(),
		Body:          io.NopCloser(bytes.NewReader(wsResp.Body)),
		ContentLength: int64(len(wsResp.Body)),
		Request:       httpReq,
	}
	return resp, nil
}

// Execute performs a non-streaming request to the AI Studio API.
func (e *AIStudioExecutor) Execute(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (resp cliproxyexecutor.Response, err error) {
	if opts.Alt == "responses/compact" {
		return resp, statusErr{code: http.StatusNotImplemented, msg: "/responses/compact not supported"}
	}
	if helps.IsOpenAIImageRequest(opts) {
		return helps.ExecuteGeminiOpenAIImage(ctx, e.Identifier(), auth, req, opts, e.Execute)
	}
	ctx = helps.EnsureSessionContext(ctx, opts, req.Payload)
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	// Native embedding actions must bypass chat translation and its content,
	// thinking, and replay normalization.
	if action := helps.GeminiEmbeddingAction(req); action != "" {
		return e.executeEmbedding(ctx, auth, req, opts, helps.NormalizeGeminiModelResourceName(baseModel), action)
	}
	// The Decisions API is native, non-streaming, and names its model in the body,
	// so it must bypass chat translation as well.
	if helps.GeminiDecisionAction(req) != "" {
		return e.executeDecisions(ctx, auth, req, opts, helps.NormalizeGeminiModelResourceName(baseModel))
	}
	reporter := helps.NewExecutorUsageReporter(ctx, e, baseModel, auth)
	defer reporter.TrackFailure(ctx, &err)

	translatedReq, body, err := e.translateRequest(ctx, req, opts, false)
	if err != nil {
		return resp, err
	}
	reporter.SetTranslatedReasoningEffort(body.payload, body.toFormat.String())

	endpoint := e.buildEndpoint(baseModel, body.action, opts.Alt)
	wsReq := &wsrelay.HTTPRequest{
		Method:  http.MethodPost,
		URL:     endpoint,
		Headers: http.Header{"Content-Type": []string{"application/json"}},
		Body:    body.payload,
	}
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	customHeaderReq := &http.Request{Header: wsReq.Headers}
	if ctx != nil {
		customHeaderReq = customHeaderReq.WithContext(ctx)
	}
	util.ApplyCustomHeadersFromAttrs(customHeaderReq, attrs, opts.Headers)

	var authID, authLabel, authType, authValue string
	if auth != nil {
		authID = auth.ID
		authLabel = auth.Label
		authType, authValue = auth.AccountInfo()
	}
	helps.RecordAPIRequest(ctx, e.cfg, helps.UpstreamRequestLog{
		URL:       endpoint,
		Method:    http.MethodPost,
		Headers:   wsReq.Headers.Clone(),
		Body:      body.payload,
		Provider:  e.Identifier(),
		AuthID:    authID,
		AuthLabel: authLabel,
		AuthType:  authType,
		AuthValue: authValue,
	})

	reporter.StartResponseTTFT()
	wsResp, err := e.relay.NonStream(reporter.Upstream.WithContext(ctx), authID, wsReq)
	if err != nil {
		if wsResp != nil {
			if wsResp.Status > 0 {
				helps.RecordAPIResponseMetadata(ctx, e.cfg, wsResp.Status, wsResp.Headers.Clone())
			}
			if len(wsResp.Body) > 0 {
				reporter.MarkFirstResponseByte()
				helps.AppendAPIResponseChunk(ctx, e.cfg, wsResp.Body)
				reporter.ObserveResponseModel(wsResp.Body)
				gemDetail := helps.ParseGeminiUsage(wsResp.Body)
				helps.ApplyGeminiRequestImageConfig(&gemDetail, body.payload)
				helps.RecordAPIResponseError(ctx, e.cfg, err)
				reporter.PublishFailureWithDetail(ctx, gemDetail, err)
				return resp, err
			}
		}
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return resp, err
	}
	helps.RecordAPIResponseMetadata(ctx, e.cfg, wsResp.Status, wsResp.Headers.Clone())
	reporter.StartResponseTTFT()
	if len(wsResp.Body) > 0 {
		reporter.MarkFirstResponseByte()
		helps.AppendAPIResponseChunk(ctx, e.cfg, wsResp.Body)
	}
	if wsResp.Status < 200 || wsResp.Status >= 300 {
		if errClear := clearAntigravityReasoningReplayOnInvalidSignature(ctx, body.replayScope, wsResp.Status, wsResp.Body); errClear != nil {
			logAntigravityReasoningReplayDegraded(ctx, body.replayScope, "invalidate", errClear)
		}
		err = statusErr{code: wsResp.Status, msg: string(wsResp.Body)}
		if len(wsResp.StreamBody) > 0 || len(wsResp.Body) > 0 {
			gemDetail := helps.ParseGeminiUsage(wsResp.StreamBody)
			if len(wsResp.StreamBody) > 0 {
				reporter.ObserveResponseModel(wsResp.StreamBody)
			}
			if gemDetail.TotalTokens == 0 && gemDetail.InputTokens == 0 && gemDetail.OutputTokens == 0 && len(wsResp.Body) > 0 {
				reporter.ObserveResponseModel(wsResp.Body)
				gemDetail = helps.ParseGeminiUsage(wsResp.Body)
			}
			helps.ApplyGeminiRequestImageConfig(&gemDetail, body.payload)
			reporter.PublishFailureWithDetail(ctx, gemDetail, err)
		}
		return resp, err
	}
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	reporter.ObserveResponseModel(wsResp.Body)
	if body.action != "countTokens" {
		if _, zeroErrMsg, zeroOutput := helps.CheckGeminiZeroOutputNonStream(responseFormat, wsResp.Body, false); zeroOutput {
			gemDetail := helps.ParseGeminiUsage(wsResp.Body)
			helps.ApplyGeminiRequestImageConfig(&gemDetail, body.payload)
			err = newGeminiZeroOutputStatusErr(zeroErrMsg)
			helps.RecordAPIResponseError(ctx, e.cfg, err)
			reporter.PublishFailureWithDetail(ctx, gemDetail, err)
			return cliproxyexecutor.Response{}, err
		}
		cacheAntigravityReasoningReplayFromResponse(ctx, body.replayScope, body.replayRequestPayload, wsResp.Body)
	}
	var param any
	out := sdktranslator.TranslateNonStream(ctx, body.toFormat, responseFormat, req.Model, helps.ApplyPatchOriginalRequest(req, opts), translatedReq, wsResp.Body, &param)
	if helps.ApplyPatchTranslationError(param) != nil || len(out) == 0 {
		return cliproxyexecutor.Response{}, statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage}
	}
	if errPayload, okErr := helps.TranslatedClaudeErrorPayload(responseFormat, out); okErr {
		err = newGeminiTranslatedClaudeErrorStatusErr(errPayload)
		reporter.PublishFailureWithDetail(ctx, helps.ParseGeminiUsage(wsResp.Body), err)
		return cliproxyexecutor.Response{}, err
	}
	gemDetail := helps.ParseGeminiUsage(wsResp.Body)
	helps.ApplyGeminiRequestImageConfig(&gemDetail, body.payload)
	reporter.Publish(ctx, gemDetail)
	if responseFormat == sdktranslator.FormatOpenAIResponse {
		out = helps.EnsureResponsesUsageDetails(out)
	}
	resp = cliproxyexecutor.Response{Payload: ensureColonSpacedJSON(out), Headers: wsResp.Headers.Clone()}
	return resp, nil
}

// executeEmbedding performs a native non-streaming embedding request over the ws relay.
//
// Embedding responses are returned unchanged: no translation, zero-output
// detection, or prompt-block handling applies, and no alt/SSE parameters are added.
func (e *AIStudioExecutor) executeEmbedding(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, baseModel, action string) (resp cliproxyexecutor.Response, err error) {
	doc, errPrepare := helps.PrepareGeminiEmbeddingDoc(req.Payload, baseModel, action)
	if errPrepare != nil {
		return resp, statusErr{code: http.StatusBadRequest, msg: errPrepare.Error()}
	}
	return e.executeNativeRelayNonStream(ctx, auth, req, opts, baseModel, e.buildEndpoint(baseModel, action, ""), doc, helps.ParseGeminiUsage)
}

// executeDecisions performs a native non-streaming Decisions request over the ws relay.
//
// The Decisions endpoint is model-less (the model travels in the body), so the
// chat-oriented buildEndpoint helper must not be used here. The response is returned
// unchanged and reports usage with the snake_case top-level "usage" shape.
func (e *AIStudioExecutor) executeDecisions(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, baseModel string) (resp cliproxyexecutor.Response, err error) {
	doc, errPrepare := helps.PrepareGeminiDecisionsDoc(req.Payload, baseModel)
	if errPrepare != nil {
		return resp, statusErr{code: http.StatusBadRequest, msg: errPrepare.Error()}
	}
	endpoint := fmt.Sprintf("%s/%s/%s", glEndpoint, glAPIVersion, helps.GeminiDecisionsAction)
	return e.executeNativeRelayNonStream(ctx, auth, req, opts, baseModel, endpoint, doc, helps.ParseGeminiDecisionsUsage)
}

// executeNativeRelayNonStream sends a prepared native payload over the ws relay and
// returns the raw upstream body. Shared by the embedding and decisions paths, which
// are both non-chat, non-streaming endpoints.
func (e *AIStudioExecutor) executeNativeRelayNonStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, baseModel, endpoint string, doc *ojson.Doc, parseUsage func([]byte) usage.Detail) (resp cliproxyexecutor.Response, err error) {
	reporter := helps.NewExecutorUsageReporter(ctx, e, baseModel, auth)
	defer reporter.TrackFailure(ctx, &err)

	original := req.Payload
	if len(opts.OriginalRequest) > 0 {
		original = opts.OriginalRequest
	}
	ctx = helps.WithPayloadFinalizer(ctx, helps.NewPayloadFinalizer(e.cfg, e.Identifier(), baseModel, "gemini", "", original, req, opts))
	helps.FinalizePayloadDoc(ctx, doc)
	payload := doc.Bytes()

	wsReq := &wsrelay.HTTPRequest{
		Method:  http.MethodPost,
		URL:     endpoint,
		Headers: http.Header{"Content-Type": []string{"application/json"}},
		Body:    payload,
	}
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	customHeaderReq := &http.Request{Header: wsReq.Headers}
	if ctx != nil {
		customHeaderReq = customHeaderReq.WithContext(ctx)
	}
	util.ApplyCustomHeadersFromAttrs(customHeaderReq, attrs, opts.Headers)

	var authID, authLabel, authType, authValue string
	if auth != nil {
		authID = auth.ID
		authLabel = auth.Label
		authType, authValue = auth.AccountInfo()
	}
	helps.RecordAPIRequest(ctx, e.cfg, helps.UpstreamRequestLog{
		URL:       endpoint,
		Method:    http.MethodPost,
		Headers:   wsReq.Headers.Clone(),
		Body:      payload,
		Provider:  e.Identifier(),
		AuthID:    authID,
		AuthLabel: authLabel,
		AuthType:  authType,
		AuthValue: authValue,
	})

	reporter.StartResponseTTFT()
	wsResp, errRelay := e.relay.NonStream(reporter.Upstream.WithContext(ctx), authID, wsReq)
	if errRelay != nil {
		// The relay returns the partial response alongside the error when chunks
		// were already delivered, so their usage must still be accounted for
		// instead of reporting an all-zero failure.
		if wsResp != nil {
			if wsResp.Status > 0 {
				helps.RecordAPIResponseMetadata(ctx, e.cfg, wsResp.Status, wsResp.Headers.Clone())
			}
			if len(wsResp.Body) > 0 {
				reporter.MarkFirstResponseByte()
				helps.AppendAPIResponseChunk(ctx, e.cfg, wsResp.Body)
				reporter.ObserveResponseModel(wsResp.Body)
				helps.RecordAPIResponseError(ctx, e.cfg, errRelay)
				reporter.PublishFailureWithDetail(ctx, parseUsage(wsResp.Body), errRelay)
				return resp, errRelay
			}
		}
		helps.RecordAPIResponseError(ctx, e.cfg, errRelay)
		return resp, errRelay
	}
	helps.RecordAPIResponseMetadata(ctx, e.cfg, wsResp.Status, wsResp.Headers.Clone())
	if len(wsResp.Body) > 0 {
		reporter.MarkFirstResponseByte()
		helps.AppendAPIResponseChunk(ctx, e.cfg, wsResp.Body)
	}
	if wsResp.Status < 200 || wsResp.Status >= 300 {
		statusError := statusErr{code: wsResp.Status, msg: string(wsResp.Body)}
		// A relay that streamed usage-bearing JSON before a terminal non-2xx
		// http_resp keeps those bytes in StreamBody, so they must still be
		// accounted for instead of reporting an all-zero failure.
		if len(wsResp.StreamBody) > 0 || len(wsResp.Body) > 0 {
			detail := parseUsage(wsResp.StreamBody)
			if len(wsResp.StreamBody) > 0 {
				reporter.ObserveResponseModel(wsResp.StreamBody)
			}
			if detail.InputTokens == 0 && detail.OutputTokens == 0 && detail.TotalTokens == 0 && len(wsResp.Body) > 0 {
				reporter.ObserveResponseModel(wsResp.Body)
				detail = parseUsage(wsResp.Body)
			}
			reporter.PublishFailureWithDetail(ctx, detail, statusError)
		}
		return resp, statusError
	}

	reporter.ObserveResponseModel(wsResp.Body)
	reporter.Publish(ctx, parseUsage(wsResp.Body))
	resp = cliproxyexecutor.Response{Payload: wsResp.Body, Headers: wsResp.Headers.Clone()}
	reporter.EnsurePublished(ctx)
	return resp, nil
}

// ExecuteStream performs a streaming request to the AI Studio API.
func (e *AIStudioExecutor) ExecuteStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (_ *cliproxyexecutor.StreamResult, err error) {
	if opts.Alt == "responses/compact" {
		return nil, statusErr{code: http.StatusNotImplemented, msg: "/responses/compact not supported"}
	}
	if helps.IsOpenAIImageRequest(opts) {
		return helps.ExecuteGeminiOpenAIImageStream(ctx, e.Identifier(), auth, req, opts, e.ExecuteStream)
	}
	ctx = helps.EnsureSessionContext(ctx, opts, req.Payload)
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	reporter := helps.NewExecutorUsageReporter(ctx, e, baseModel, auth)
	defer reporter.TrackFailure(ctx, &err)

	translatedReq, body, err := e.translateRequest(ctx, req, opts, true)
	if err != nil {
		return nil, err
	}
	reporter.SetTranslatedReasoningEffort(body.payload, body.toFormat.String())

	endpoint := e.buildEndpoint(baseModel, body.action, opts.Alt)
	wsReq := &wsrelay.HTTPRequest{
		Method:  http.MethodPost,
		URL:     endpoint,
		Headers: http.Header{"Content-Type": []string{"application/json"}},
		Body:    body.payload,
	}
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	customHeaderReq := &http.Request{Header: wsReq.Headers}
	if ctx != nil {
		customHeaderReq = customHeaderReq.WithContext(ctx)
	}
	util.ApplyCustomHeadersFromAttrs(customHeaderReq, attrs, opts.Headers)
	var authID, authLabel, authType, authValue string
	if auth != nil {
		authID = auth.ID
		authLabel = auth.Label
		authType, authValue = auth.AccountInfo()
	}
	helps.RecordAPIRequest(ctx, e.cfg, helps.UpstreamRequestLog{
		URL:       endpoint,
		Method:    http.MethodPost,
		Headers:   wsReq.Headers.Clone(),
		Body:      body.payload,
		Provider:  e.Identifier(),
		AuthID:    authID,
		AuthLabel: authLabel,
		AuthType:  authType,
		AuthValue: authValue,
	})
	reporter.StartResponseTTFT()
	streamCtx, cancelStream := context.WithCancel(ctx)
	defer func() {
		if err != nil {
			cancelStream()
		}
	}()
	wsStream, err := e.relay.Stream(reporter.Upstream.WithContext(streamCtx), authID, wsReq)
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return nil, err
	}
	firstEvent, ok := <-wsStream
	if !ok {
		err = fmt.Errorf("wsrelay: stream closed before start")
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return nil, err
	}
	if firstEvent.Status > 0 && (firstEvent.Status < http.StatusOK || firstEvent.Status >= http.StatusMultipleChoices) {
		metadataLogged := false
		if firstEvent.Status > 0 {
			helps.RecordAPIResponseMetadata(ctx, e.cfg, firstEvent.Status, firstEvent.Headers.Clone())
			reporter.StartResponseTTFT()
			metadataLogged = true
		}
		var errBody bytes.Buffer
		if len(firstEvent.Payload) > 0 {
			reporter.MarkFirstResponseByte()
			helps.AppendAPIResponseChunk(ctx, e.cfg, firstEvent.Payload)
			errBody.Write(firstEvent.Payload)
		}
		publishNon2xxStreamFailure := func() error {
			errBytes := errBody.Bytes()
			if errClear := clearAntigravityReasoningReplayOnInvalidSignature(ctx, body.replayScope, firstEvent.Status, errBytes); errClear != nil {
				logAntigravityReasoningReplayDegraded(ctx, body.replayScope, "invalidate", errClear)
			}
			statusError := statusErr{code: firstEvent.Status, msg: errBody.String()}
			streamUsage := observeAIStudioRelayUsageBody(errBytes, body.payload, reporter)
			if !streamUsage.PublishFailure(ctx, reporter, statusError) {
				reporter.PublishFailure(ctx, statusError)
			}
			return statusError
		}
		if firstEvent.Type == wsrelay.MessageTypeStreamEnd {
			return nil, publishNon2xxStreamFailure()
		}
		for event := range wsStream {
			if event.Err != nil {
				helps.RecordAPIResponseError(ctx, e.cfg, event.Err)
				if errBody.Len() == 0 {
					errBody.WriteString(event.Err.Error())
				}
				break
			}
			if !metadataLogged && event.Status > 0 {
				helps.RecordAPIResponseMetadata(ctx, e.cfg, event.Status, event.Headers.Clone())
				reporter.StartResponseTTFT()
				metadataLogged = true
			}
			if len(event.Payload) > 0 {
				reporter.MarkFirstResponseByte()
				helps.AppendAPIResponseChunk(ctx, e.cfg, event.Payload)
				errBody.Write(event.Payload)
			}
			if event.Type == wsrelay.MessageTypeStreamEnd {
				break
			}
		}
		return nil, publishNon2xxStreamFailure()
	}
	replayAccumulator := newAntigravityReasoningReplayAccumulator(body.replayScope, body.replayRequestPayload)
	out := e.consumeStream(ctx, cancelStream, req, opts, body, translatedReq, reporter, replayAccumulator, firstEvent, wsStream)
	return &cliproxyexecutor.StreamResult{Headers: firstEvent.Headers.Clone(), Chunks: out}, nil
}

func (e *AIStudioExecutor) consumeStream(
	ctx context.Context,
	cancelStream context.CancelFunc,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
	body translatedPayload,
	translatedReq []byte,
	reporter *helps.UsageReporter,
	replayAccumulator *antigravityReasoningReplayAccumulator,
	firstEvent wsrelay.StreamEvent,
	wsStream <-chan wsrelay.StreamEvent,
) <-chan cliproxyexecutor.StreamChunk {
	out := make(chan cliproxyexecutor.StreamChunk, 2)
	go func(first wsrelay.StreamEvent) {
		defer close(out)
		if cancelStream != nil {
			defer cancelStream()
		}
		defer reporter.EnsurePublished(ctx)
		responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
		originalRequest := opts.OriginalRequest
		if len(originalRequest) == 0 {
			originalRequest = req.Payload
		}
		claudeInputTokens := helps.NewClaudeInputTokenState(opts.SourceFormat, body.toFormat, responseFormat, originalRequest)
		var streamUsage helps.StreamUsageBuffer
		streamUsage.SetRequestPayload(body.payload)
		var relayFrames helps.RelaySSEBuffer
		observeRelayPayloadsForUsage := func(payloads [][]byte) {
			for _, payload := range payloads {
				for _, frame := range splitRelayFrames(payload) {
					reporter.ObserveResponseModel(frame)
					streamUsage.ObserveGeminiStream(frame)
				}
			}
		}
		observePendingRelayUsage := func() {
			observeRelayPayloadsForUsage(relayFrames.Finish())
		}
		publishStreamFailure := func(failureErr error) {
			observePendingRelayUsage()
			if !streamUsage.PublishFailure(ctx, reporter, failureErr) {
				reporter.PublishFailure(ctx, failureErr)
			}
		}
		defer streamUsage.Publish(ctx, reporter)
		defer func() {
			if ctx != nil && ctx.Err() != nil {
				publishStreamFailure(ctx.Err())
			}
		}()
		var streamErr error
		defer func() {
			if streamErr != nil {
				observePendingRelayUsage()
			}
			_ = helps.StopTranslatedClaudeStream(ctx, &streamErr, reporter, &streamUsage, out)
		}()
		var param any
		var replayCommitted bool
		commitReplay := func() {
			if !replayCommitted && replayAccumulator != nil && replayAccumulator.terminal && streamErr == nil && helps.ApplyPatchTranslationError(param) == nil {
				replayAccumulator.Commit(ctx)
				replayCommitted = true
			}
		}
		helps.InitializeApplyPatchStream(ctx, body.toFormat, responseFormat, req.Model, helps.ApplyPatchOriginalRequest(req, opts), translatedReq, &param)
		metadataLogged := false
		zeroOutputGuard := helps.NewGeminiZeroOutputStreamGuard(false, responseFormat)
		failZeroOutput := func(finishReason string) bool {
			streamErr = newGeminiZeroOutputStatusErr(helps.GeminiZeroOutputErrorMessage(responseFormat, finishReason))
			helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
			_ = helps.StopTranslatedClaudeStream(ctx, &streamErr, reporter, &streamUsage, out)
			return false
		}
		translateCtx := context.WithValue(ctx, "alt", opts.Alt)
		emitRelayFrame := func(frame []byte) bool {
			filtered := helps.FilterSSEUsageMetadata(frame)
			lines := helps.TranslateStreamWithClaudeInputTokens(translateCtx, body.toFormat, responseFormat, req.Model, helps.ApplyPatchOriginalRequest(req, opts), translatedReq, filtered, &param, claudeInputTokens)
			helps.RecordApplyPatchStreamFailure(ctx, param, reporter, statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage})
			helps.CaptureTranslatedClaudeStreamError(responseFormat, lines, &streamErr, func(msg string) error {
				return newGeminiTranslatedClaudeErrorStatusErr(msg)
			})
			if replayAccumulator != nil && replayAccumulator.terminal && !replayCommitted && antigravityStreamChunksHaveTerminalCommitEvent(lines) {
				commitReplay()
			}
			for i := range lines {
				spaced := ensureColonSpacedJSON(lines[i])
				chunk := cliproxyexecutor.StreamChunk{
					Payload:             spaced,
					PairedTerminalError: streamErr != nil && helps.IsTranslatedClaudeStreamErrorChunk(responseFormat, lines[i]),
				}
				select {
				case out <- chunk:
					if len(spaced) > 0 {
						zeroOutputGuard.MarkEmitted()
					}
				case <-ctx.Done():
					return false
				}
			}
			return !helps.StopApplyPatchStream(ctx, param, reporter, out, statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage})
		}
		processRelayFrames := func(payloads [][]byte) bool {
			for _, payload := range payloads {
				for _, frame := range splitRelayFrames(payload) {
					if replayAccumulator != nil {
						replayAccumulator.ObserveSSELine(frame)
					}
					reporter.ObserveResponseModel(frame)
					streamUsage.ObserveGeminiStream(frame)
					if len(helps.JSONPayload(frame)) == 0 {
						continue
					}
					shells, action, finishReason := zeroOutputGuard.Observe(frame)
					switch action {
					case helps.GeminiZeroOutputContinue:
						continue
					case helps.GeminiZeroOutputFailNow:
						return failZeroOutput(finishReason)
					case helps.GeminiZeroOutputEmitErrorThenFail:
						errFrame := zeroOutputGuard.AbnormalFrame()
						if len(errFrame) == 0 {
							errFrame = frame
						}
						if !emitRelayFrame(errFrame) {
							return false
						}
						return failZeroOutput(finishReason)
					default:
						for _, shell := range shells {
							if !emitRelayFrame(shell) {
								return false
							}
						}
						if !emitRelayFrame(frame) {
							return false
						}
					}
				}
			}
			return true
		}
		finishStream := func() {
			if !processRelayFrames(relayFrames.Finish()) {
				return
			}
			shells, action, finishReason := zeroOutputGuard.Finalize()
			switch action {
			case helps.GeminiZeroOutputFailNow:
				failZeroOutput(finishReason)
				return
			case helps.GeminiZeroOutputEmitErrorThenFail:
				errFrame := zeroOutputGuard.AbnormalFrame()
				if len(errFrame) == 0 {
					errFrame = []byte("[DONE]")
				}
				if !emitRelayFrame(errFrame) {
					return
				}
				failZeroOutput(finishReason)
				return
			default:
				for _, shell := range shells {
					if !emitRelayFrame(shell) {
						return
					}
				}
			}
			if helps.EndApplyPatchStream(ctx, param, reporter, out, statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage}) {
				return
			}
			if helps.StopTranslatedClaudeStream(ctx, &streamErr, reporter, &streamUsage, out) {
				return
			}
			if ctx.Err() != nil {
				return
			}
			lines := helps.TranslateStreamWithClaudeInputTokens(translateCtx, body.toFormat, responseFormat, req.Model, helps.ApplyPatchOriginalRequest(req, opts), translatedReq, []byte("[DONE]"), &param, claudeInputTokens)
			helps.RecordApplyPatchStreamFailure(ctx, param, reporter, statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage})
			helps.CaptureTranslatedClaudeStreamError(responseFormat, lines, &streamErr, func(msg string) error {
				return newGeminiTranslatedClaudeErrorStatusErr(msg)
			})
			commitReplay()
			for _, line := range lines {
				chunk := cliproxyexecutor.StreamChunk{
					Payload:             ensureColonSpacedJSON(line),
					PairedTerminalError: streamErr != nil && helps.IsTranslatedClaudeStreamErrorChunk(responseFormat, line),
				}
				select {
				case out <- chunk:
				case <-ctx.Done():
					return
				}
			}
			_ = helps.StopApplyPatchStream(ctx, param, reporter, out, statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage})
			_ = helps.StopTranslatedClaudeStream(ctx, &streamErr, reporter, &streamUsage, out)
		}
		processEvent := func(event wsrelay.StreamEvent) bool {
			if event.Err != nil {
				observePendingRelayUsage()
				if helps.StopTranslatedClaudeStream(ctx, &streamErr, reporter, &streamUsage, out) {
					return false
				}
				helps.RecordAPIResponseError(ctx, e.cfg, event.Err)
				publishStreamFailure(event.Err)
				select {
				case out <- cliproxyexecutor.StreamChunk{Err: fmt.Errorf("wsrelay: %v", event.Err)}:
				case <-ctx.Done():
				}
				return false
			}
			switch event.Type {
			case wsrelay.MessageTypeStreamStart:
				if !metadataLogged && event.Status > 0 {
					helps.RecordAPIResponseMetadata(ctx, e.cfg, event.Status, event.Headers.Clone())
					reporter.StartResponseTTFT()
					metadataLogged = true
				}
			case wsrelay.MessageTypeStreamChunk:
				if len(event.Payload) > 0 {
					reporter.MarkFirstResponseByte()
					helps.AppendAPIResponseChunk(ctx, e.cfg, event.Payload)
					if ctx != nil && ctx.Err() != nil {
						observeRelayPayloadsForUsage(relayFrames.Feed(event.Payload))
						break
					}
					if !processRelayFrames(relayFrames.Feed(event.Payload)) {
						return false
					}
					break
				}
			case wsrelay.MessageTypeStreamEnd:
				if ctx != nil && ctx.Err() != nil {
					observePendingRelayUsage()
					if helps.StopTranslatedClaudeStream(ctx, &streamErr, reporter, &streamUsage, out) {
						return false
					}
					publishStreamFailure(ctx.Err())
					return false
				}
				finishStream()
				return false
			case wsrelay.MessageTypeHTTPResp:
				if !metadataLogged && event.Status > 0 {
					helps.RecordAPIResponseMetadata(ctx, e.cfg, event.Status, event.Headers.Clone())
					reporter.StartResponseTTFT()
					metadataLogged = true
				}
				if len(event.Payload) > 0 {
					reporter.MarkFirstResponseByte()
					helps.AppendAPIResponseChunk(ctx, e.cfg, event.Payload)
				}
				if event.Status < http.StatusOK || event.Status >= http.StatusMultipleChoices {
					if errClear := clearAntigravityReasoningReplayOnInvalidSignature(ctx, body.replayScope, event.Status, event.Payload); errClear != nil {
						logAntigravityReasoningReplayDegraded(ctx, body.replayScope, "invalidate", errClear)
					}
					errResponse := statusErr{code: event.Status, msg: string(event.Payload)}
					helps.RecordAPIResponseError(ctx, e.cfg, errResponse)
					publishStreamFailure(errResponse)
					select {
					case out <- cliproxyexecutor.StreamChunk{Err: errResponse}:
					case <-ctx.Done():
					}
					return false
				}
				if ctx != nil && ctx.Err() != nil {
					if len(event.Payload) > 0 {
						reporter.ObserveResponseModel(event.Payload)
						streamUsage.Observe(helps.ParseGeminiUsage(event.Payload), true)
					}
					publishStreamFailure(ctx.Err())
					return false
				}
				if !processRelayFrames(relayFrames.Finish()) {
					return false
				}
				reporter.ObserveResponseModel(event.Payload)
				streamUsage.Observe(helps.ParseGeminiUsage(event.Payload), true)
				shells, action, finishReason := zeroOutputGuard.Observe(event.Payload)
				if action == helps.GeminiZeroOutputContinue {
					var finShells [][]byte
					finShells, action, finishReason = zeroOutputGuard.Finalize()
					if len(finShells) > 0 {
						shells = append(shells, finShells...)
					}
				}
				switch action {
				case helps.GeminiZeroOutputFailNow:
					return failZeroOutput(finishReason)
				case helps.GeminiZeroOutputEmitErrorThenFail:
					errFrame := zeroOutputGuard.AbnormalFrame()
					if len(errFrame) == 0 {
						errFrame = event.Payload
					}
					if !emitRelayFrame(errFrame) {
						return false
					}
					return failZeroOutput(finishReason)
				default:
					for _, shell := range shells {
						if !emitRelayFrame(shell) {
							return false
						}
					}
				}
				if replayAccumulator != nil {
					replayAccumulator.observeResponsePayload(event.Payload)
					if !replayAccumulator.terminal && (ojson.GetBytesNoCopy(event.Payload, "response.candidates.0").Exists() || ojson.GetBytesNoCopy(event.Payload, "candidates.0").Exists()) {
						replayAccumulator.terminal = true
					}
				}
				lines := helps.TranslateStreamWithClaudeInputTokens(translateCtx, body.toFormat, responseFormat, req.Model, helps.ApplyPatchOriginalRequest(req, opts), translatedReq, event.Payload, &param, claudeInputTokens)
				helps.RecordApplyPatchStreamFailure(ctx, param, reporter, statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage})
				helps.CaptureTranslatedClaudeStreamError(responseFormat, lines, &streamErr, func(msg string) error {
					return newGeminiTranslatedClaudeErrorStatusErr(msg)
				})
				commitReplay()
				for i := range lines {
					chunk := cliproxyexecutor.StreamChunk{
						Payload:             ensureColonSpacedJSON(lines[i]),
						PairedTerminalError: streamErr != nil && helps.IsTranslatedClaudeStreamErrorChunk(responseFormat, lines[i]),
					}
					select {
					case out <- chunk:
					case <-ctx.Done():
						return false
					}
				}
				if helps.StopApplyPatchStream(ctx, param, reporter, out, statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage}) {
					return false
				}
				finishStream()
				return false
			case wsrelay.MessageTypeError:
				observePendingRelayUsage()
				if helps.StopTranslatedClaudeStream(ctx, &streamErr, reporter, &streamUsage, out) {
					return false
				}
				helps.RecordAPIResponseError(ctx, e.cfg, event.Err)
				publishStreamFailure(event.Err)
				select {
				case out <- cliproxyexecutor.StreamChunk{Err: fmt.Errorf("wsrelay: %v", event.Err)}:
				case <-ctx.Done():
				}
				return false
			}
			return true
		}
		if !processEvent(first) {
			return
		}
		for event := range wsStream {
			if !processEvent(event) {
				return
			}
		}
		if ctx.Err() == nil {
			if !processRelayFrames(relayFrames.Finish()) {
				return
			}
			shells, action, finishReason := zeroOutputGuard.Finalize()
			switch action {
			case helps.GeminiZeroOutputFailNow:
				failZeroOutput(finishReason)
				return
			case helps.GeminiZeroOutputEmitErrorThenFail:
				errFrame := zeroOutputGuard.AbnormalFrame()
				if len(errFrame) == 0 {
					errFrame = []byte("[DONE]")
				}
				if !emitRelayFrame(errFrame) {
					return
				}
				failZeroOutput(finishReason)
				return
			default:
				for _, shell := range shells {
					if !emitRelayFrame(shell) {
						return
					}
				}
			}
		}
		_ = helps.EndApplyPatchStream(ctx, param, reporter, out, statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage})
		if streamErr != nil {
			observePendingRelayUsage()
		}
		_ = helps.StopTranslatedClaudeStream(ctx, &streamErr, reporter, &streamUsage, out)
	}(firstEvent)
	return out
}

// CountTokens counts tokens for the given request using the AI Studio API.
func (e *AIStudioExecutor) CountTokens(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	countReq := req
	countMetadata := make(map[string]any, len(req.Metadata)+1)
	for k, v := range req.Metadata {
		countMetadata[k] = v
	}
	countMetadata["action"] = "countTokens"
	countReq.Metadata = countMetadata

	_, body, err := e.translateRequest(ctx, countReq, opts, false)
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}

	endpoint := e.buildEndpoint(baseModel, "countTokens", "")
	wsReq := &wsrelay.HTTPRequest{
		Method:  http.MethodPost,
		URL:     endpoint,
		Headers: http.Header{"Content-Type": []string{"application/json"}},
		Body:    body.payload,
	}
	var authID, authLabel, authType, authValue string
	if auth != nil {
		authID = auth.ID
		authLabel = auth.Label
		authType, authValue = auth.AccountInfo()
	}
	helps.RecordAPIRequest(ctx, e.cfg, helps.UpstreamRequestLog{
		URL:       endpoint,
		Method:    http.MethodPost,
		Headers:   wsReq.Headers.Clone(),
		Body:      body.payload,
		Provider:  e.Identifier(),
		AuthID:    authID,
		AuthLabel: authLabel,
		AuthType:  authType,
		AuthValue: authValue,
	})
	resp, err := e.relay.NonStream(ctx, authID, wsReq)
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return cliproxyexecutor.Response{}, err
	}
	helps.RecordAPIResponseMetadata(ctx, e.cfg, resp.Status, resp.Headers.Clone())
	if len(resp.Body) > 0 {
		helps.AppendAPIResponseChunk(ctx, e.cfg, resp.Body)
	}
	if resp.Status < 200 || resp.Status >= 300 {
		return cliproxyexecutor.Response{}, statusErr{code: resp.Status, msg: string(resp.Body)}
	}
	totalTokens := ojson.GetBytesNoCopy(resp.Body, "totalTokens").Int()
	if totalTokens <= 0 {
		return cliproxyexecutor.Response{}, fmt.Errorf("wsrelay: totalTokens missing in response")
	}
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	translated := sdktranslator.TranslateTokenCount(ctx, body.toFormat, responseFormat, totalTokens, resp.Body)
	return cliproxyexecutor.Response{Payload: translated}, nil
}

// Refresh refreshes the authentication credentials (no-op for AI Studio).
func (e *AIStudioExecutor) Refresh(ctx context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	if refreshed, handled, err := helps.RefreshAuthViaHome(ctx, e.cfg, auth); handled {
		return refreshed, err
	}
	return auth, nil
}

type translatedPayload struct {
	payload              []byte
	action               string
	toFormat             sdktranslator.Format
	replayScope          antigravityReasoningReplayScope
	replayRequestPayload []byte
}

func (e *AIStudioExecutor) translateRequest(ctx context.Context, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, stream bool) ([]byte, translatedPayload, error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName

	from := opts.SourceFormat
	to := sdktranslator.FromString("gemini")
	originalPayloadSource := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalPayloadSource = opts.OriginalRequest
	}
	originalPayload := originalPayloadSource
	translateCtx := helps.WithPayloadRequestPath(ctx, helps.PayloadRequestPath(opts))
	originalTranslated := helps.TranslateRequestWithCodexMultiAgentV2(translateCtx, opts.Headers, e.cfg, from, to, baseModel, originalPayload, stream)
	payload, err := helps.TranslateRequestReturningError(translateCtx, opts.Headers, e.cfg, from, to, baseModel, req.Payload, stream, false)
	if err != nil {
		return nil, translatedPayload{}, err
	}
	doc := ojson.NewDoc(payload)
	if err = helps.ApplyThinkingWithSourcePayloadDocContext(ctx, doc, req.Payload, originalPayloadSource, req.Model, from.String(), to.String(), e.Identifier()); err != nil {
		return nil, translatedPayload{}, err
	}
	fixGeminiImageAspectRatioDoc(baseModel, doc)
	requestedModel := helps.PayloadRequestedModel(opts, req.Model)
	requestPath := helps.PayloadRequestPath(opts)
	_ = doc.Delete("generationConfig.maxOutputTokens")
	_ = doc.Delete("generationConfig.responseMimeType")
	_ = doc.Delete("generationConfig.responseJsonSchema")
	metadataAction := "generateContent"
	if req.Metadata != nil {
		if action, _ := req.Metadata["action"].(string); action == "countTokens" {
			metadataAction = action
		}
	}
	action := metadataAction
	if stream && action != "countTokens" {
		action = "streamGenerateContent"
	}
	_ = doc.Delete("session_id")
	helps.EnsureGeminiLeadingUserContentDoc(doc, "contents")
	if action != "countTokens" {
		helps.EnsureGeminiTrailingUserContentDoc(doc, "contents")
	}
	normalizeAIStudioThinkingLevelDoc(doc)
	internalsignature.SanitizeNonVertexGeminiRequestThoughtSignaturesDocContext(ctx, doc, "contents")
	replayScope := antigravityReasoningReplayScope{}
	var replayRequestPayload []byte
	if antigravityUsesReasoningReplayCache(baseModel) {
		var changedReplay bool
		var errReplay error
		replayScope, replayRequestPayload, changedReplay, errReplay = prepareGeminiTopLevelReasoningReplayPayloadDoc(ctx, baseModel, req, opts, doc)
		if errReplay != nil {
			return nil, translatedPayload{}, errReplay
		}
		if changedReplay {
			internalsignature.SanitizeNonVertexGeminiRequestThoughtSignaturesDocContext(ctx, doc, "contents")
		}
	}
	if action == "countTokens" {
		_ = doc.Delete("generationConfig")
		_ = doc.Delete("tools")
		_ = doc.Delete("safetySettings")
	}
	helps.ApplyPayloadConfigWithRequestDoc(e.cfg, baseModel, to.String(), from.String(), "", doc, originalTranslated, requestedModel, requestPath, opts.Headers)
	payload = doc.Bytes()
	return payload, translatedPayload{
		payload:              payload,
		action:               action,
		toFormat:             to,
		replayScope:          replayScope,
		replayRequestPayload: replayRequestPayload,
	}, nil
}

// normalizeAIStudioThinkingLevel normalizes thinking levels to Google's canonical uppercase enum values.
// The AI Studio upstream validates generationConfig.thinkingConfig.thinkingLevel case-sensitively
// and rejects lowercase values with a 400 invalid argument error.
func normalizeAIStudioThinkingLevel(payload []byte) []byte {
	doc := ojson.NewDoc(payload)
	if !normalizeAIStudioThinkingLevelDoc(doc) {
		return payload
	}
	return doc.Bytes()
}

func normalizeAIStudioThinkingLevelDoc(doc *ojson.Doc) bool {
	if doc == nil {
		return false
	}
	const path = "generationConfig.thinkingConfig.thinkingLevel"
	level := doc.Get(path)
	if level.Type != ojson.String {
		return false
	}

	normalized := strings.ToUpper(level.String())
	switch normalized {
	case "MINIMAL", "LOW", "MEDIUM", "HIGH":
	default:
		return false
	}
	if normalized == level.String() {
		return false
	}

	return doc.Set(path, normalized) == nil
}

func (e *AIStudioExecutor) buildEndpoint(model, action, alt string) string {
	base := fmt.Sprintf("%s/%s/models/%s:%s", glEndpoint, glAPIVersion, model, action)
	if action == "streamGenerateContent" {
		if alt == "" {
			return base + "?alt=sse"
		}
		return base + "?$alt=" + url.QueryEscape(alt)
	}
	if alt != "" && action != "countTokens" {
		return base + "?$alt=" + url.QueryEscape(alt)
	}
	return base
}

// splitRelayFrames splits one relay stream chunk into the SSE frames it holds. A chunk that starts with an SSE field (data:, event:,
// id:, retry: or a comment) is cut at its blank lines and each frame is reduced to its data: lines (the translators read data
// lines; event:, id:, retry: and comment lines carry nothing they use, and a frame without data, a keep-alive comment, is dropped),
// each frame ending with the blank line. A chunk that starts anything else (a bare or pretty-printed JSON value, "[DONE]") is one
// frame as it is, never cut.
func observeAIStudioRelayUsageBody(rawBody, requestPayload []byte, reporter *helps.UsageReporter) helps.StreamUsageBuffer {
	var streamUsage helps.StreamUsageBuffer
	streamUsage.SetRequestPayload(requestPayload)
	if len(rawBody) == 0 {
		return streamUsage
	}
	var relayFrames helps.RelaySSEBuffer
	for _, payload := range relayFrames.Feed(rawBody) {
		for _, frame := range splitRelayFrames(payload) {
			reporter.ObserveResponseModel(frame)
			streamUsage.ObserveGeminiStream(frame)
		}
	}
	for _, payload := range relayFrames.Finish() {
		for _, frame := range splitRelayFrames(payload) {
			reporter.ObserveResponseModel(frame)
			streamUsage.ObserveGeminiStream(frame)
		}
	}
	return streamUsage
}

func splitRelayFrames(payload []byte) [][]byte {
	trimmed := bytes.TrimLeft(payload, " \t\r\n")
	if !startsWithSSEField(trimmed) {
		return [][]byte{payload}
	}
	normalized := bytes.ReplaceAll(payload, []byte("\r\n"), []byte("\n"))
	var frames [][]byte
	for _, block := range bytes.Split(normalized, []byte("\n\n")) {
		var frame []byte
		for _, line := range bytes.Split(block, []byte("\n")) {
			if bytes.HasPrefix(bytes.TrimLeft(line, " \t"), []byte("data:")) {
				frame = append(frame, bytes.TrimLeft(line, " \t")...)
				frame = append(frame, '\n')
			}
		}
		if len(frame) > 0 {
			frames = append(frames, append(frame, '\n'))
		}
	}
	return frames
}

func startsWithSSEField(b []byte) bool {
	for _, prefix := range []string{"data:", "event:", "id:", "retry:", ":"} {
		if bytes.HasPrefix(b, []byte(prefix)) {
			return true
		}
	}
	return false
}

// ensureColonSpacedJSON normalizes JSON objects so that colons are followed by a single space while
// keeping the payload otherwise compact. Non-JSON inputs are returned unchanged.
func ensureColonSpacedJSON(payload []byte) []byte {
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) == 0 {
		return payload
	}

	var decoded any
	if err := json.Unmarshal(trimmed, &decoded); err != nil {
		return payload
	}

	indented, err := json.MarshalIndent(decoded, "", "  ")
	if err != nil {
		return payload
	}

	compacted := make([]byte, 0, len(indented))
	inString := false
	skipSpace := false

	for i := 0; i < len(indented); i++ {
		ch := indented[i]
		if ch == '"' {
			// A quote is escaped only when preceded by an odd number of consecutive backslashes.
			// For example: "\\\"" keeps the quote inside the string, but "\\\\" closes the string.
			backslashes := 0
			for j := i - 1; j >= 0 && indented[j] == '\\'; j-- {
				backslashes++
			}
			if backslashes%2 == 0 {
				inString = !inString
			}
		}

		if !inString {
			if ch == '\n' || ch == '\r' {
				skipSpace = true
				continue
			}
			if skipSpace {
				if ch == ' ' || ch == '\t' {
					continue
				}
				skipSpace = false
			}
		}

		compacted = append(compacted, ch)
	}

	return compacted
}

// SupportsApplyPatch reports the actual executor contract, independent of its provider name.
func (e *AIStudioExecutor) SupportsApplyPatch() bool { return e != nil }

// SupportsGeminiNativeAction reports that this executor dispatches native Gemini
// embedding and Decisions actions.
func (e *AIStudioExecutor) SupportsGeminiNativeAction() bool { return e != nil }
