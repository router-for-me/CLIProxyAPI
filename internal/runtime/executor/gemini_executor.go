// Package executor provides runtime execution capabilities for various AI service providers.
// It includes stateless executors that handle API requests, streaming responses,
// token counting, and authentication refresh for different AI service providers.
package executor

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	internalsignature "github.com/router-for-me/CLIProxyAPI/v8/internal/signature"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

const (
	// glEndpoint is the base URL for the Google Generative Language API.
	glEndpoint = "https://generativelanguage.googleapis.com"

	// glAPIVersion is the API version used for Gemini requests.
	glAPIVersion = "v1beta"

	// streamScannerBuffer is the buffer size for SSE stream scanning.
	streamScannerBuffer = helps.StreamScannerBuffer
)

// GeminiExecutor is a stateless executor for the official Gemini API using API keys.
// It supports regular and streaming requests to the Google Generative Language API.
type GeminiExecutor struct {
	// cfg holds the application configuration.
	cfg        *config.Config
	identifier string
}

// NewGeminiExecutor creates a new Gemini executor instance.
//
// Parameters:
//   - cfg: The application configuration
//
// Returns:
//   - *GeminiExecutor: A new Gemini executor instance
func NewGeminiExecutor(cfg *config.Config) *GeminiExecutor {
	return &GeminiExecutor{cfg: cfg, identifier: "gemini"}
}

// NewGeminiInteractionsExecutor creates a Gemini executor bound to the native Interactions provider.
func NewGeminiInteractionsExecutor(cfg *config.Config) *GeminiExecutor {
	return &GeminiExecutor{cfg: cfg, identifier: "gemini-interactions"}
}

// Identifier returns the executor identifier.
func (e *GeminiExecutor) Identifier() string {
	if e == nil || strings.TrimSpace(e.identifier) == "" {
		return "gemini"
	}
	return e.identifier
}

// RequestToFormat reports the upstream request format used after auth selection.
func (e *GeminiExecutor) RequestToFormat(req cliproxyexecutor.Request, opts cliproxyexecutor.Options) sdktranslator.Format {
	if strings.EqualFold(strings.TrimSpace(e.Identifier()), "gemini-interactions") && nativeInteractionsSourceFormat(opts.SourceFormat) {
		// Native embedding/Decisions requests carry native Gemini JSON rather than an
		// interactions payload, so interceptors must not apply the interactions contract.
		if helps.GeminiEmbeddingAction(req) == "" && helps.GeminiDecisionAction(req) == "" {
			return sdktranslator.FormatInteractions
		}
	}
	return sdktranslator.FormatGemini
}

// PrepareRequest injects Gemini credentials into the outgoing HTTP request.
func (e *GeminiExecutor) PrepareRequest(req *http.Request, auth *cliproxyauth.Auth) error {
	if req == nil {
		return nil
	}
	apiKey := geminiAPIKey(auth)
	if apiKey != "" {
		req.Header.Set("x-goog-api-key", apiKey)
		req.Header.Del("Authorization")
	} else {
		req.Header.Del("x-goog-api-key")
		req.Header.Del("Authorization")
	}
	applyGeminiHeaders(req, auth)
	return nil
}

// HttpRequest injects Gemini credentials into the request and executes it.
func (e *GeminiExecutor) HttpRequest(ctx context.Context, auth *cliproxyauth.Auth, req *http.Request) (*http.Response, error) {
	if req == nil {
		return nil, fmt.Errorf("gemini executor: request is nil")
	}
	if ctx == nil {
		ctx = req.Context()
	}
	httpReq := req.WithContext(ctx)
	if err := e.PrepareRequest(httpReq, auth); err != nil {
		return nil, err
	}
	httpClient := helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, 0)
	return httpClient.Do(httpReq)
}

// Execute performs a non-streaming request to the Gemini API.
// It translates the request to Gemini format, sends it to the API, and translates
// the response back to the requested format.
//
// Parameters:
//   - ctx: The context for the request
//   - auth: The authentication information
//   - req: The request to execute
//   - opts: Additional execution options
//
// Returns:
//   - cliproxyexecutor.Response: The response from the API
//   - error: An error if the request fails
func (e *GeminiExecutor) Execute(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (resp cliproxyexecutor.Response, err error) {
	ctx = helps.EnsureSessionContext(ctx, opts, req.Payload)
	if opts.Alt == "responses/compact" {
		return resp, statusErr{code: http.StatusNotImplemented, msg: "/responses/compact not supported"}
	}
	if helps.IsOpenAIImageRequest(opts) {
		return helps.ExecuteGeminiOpenAIImage(ctx, e.Identifier(), auth, req, opts, e.Execute)
	}
	// Native embedding actions are not chat requests and must bypass interactions,
	// translation, thinking normalization, content synthesis, and zero-output checks.
	if action := helps.GeminiEmbeddingAction(req); action != "" {
		return e.executeEmbedding(ctx, auth, req, opts, action)
	}
	// The Decisions API is also native and non-streaming, and its model is named in
	// the body, so it must never reach the interactions or chat paths.
	if helps.GeminiDecisionAction(req) != "" {
		return e.executeDecisions(ctx, auth, req, opts)
	}
	if shouldExecuteNativeInteractions(auth, opts) {
		return e.executeInteractions(ctx, auth, req, opts)
	}
	if opts.SourceFormat == sdktranslator.FormatOpenAIResponse {
		if errExpand := helps.ExpandResponsesCompactionCapsulesWithContext(ctx, &req, &opts, e.Identifier()); errExpand != nil {
			return resp, compactionExpandError(errExpand)
		}
		if !isGeminiCompactionSummary(ctx) && !isGeminiCountTokensAction(req, opts) && helps.HasResponsesCompactionTriggerRequest(req, opts) {
			return e.executeGeminiResponsesCompaction(ctx, auth, req, opts)
		}
	}
	baseModel := thinking.ParseSuffix(req.Model).ModelName

	apiKey := geminiAPIKey(auth)

	reporter := helps.NewExecutorUsageReporter(ctx, e, baseModel, auth)
	defer reporter.TrackFailure(ctx, &err)

	// Official Gemini API via API key.
	from := opts.SourceFormat
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	to := sdktranslator.FromString("gemini")
	originalPayloadSource := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalPayloadSource = opts.OriginalRequest
	}
	originalPayload := originalPayloadSource
	isCompat := helps.APIKeyModelIsCompat(req)
	translateCtx := helps.WithPayloadRequestPath(ctx, helps.PayloadRequestPath(opts))
	originalTranslated, body, err := helps.TranslateRequestPairReturningError(translateCtx, opts.Headers, e.cfg, from, to, baseModel, originalPayload, req.Payload, false, isCompat)
	if err != nil {
		return resp, err
	}

	doc := ojson.NewDoc(body)
	if err = helps.ApplyRequestThinkingDocContext(ctx, doc, req, opts, from.String(), to.String(), e.Identifier()); err != nil {
		return resp, err
	}

	fixGeminiImageAspectRatioDoc(baseModel, doc)
	requestedModel := helps.PayloadRequestedModel(opts, req.Model)
	requestPath := helps.PayloadRequestPath(opts)
	helps.SetStringIfDifferentDoc(doc, "model", baseModel)
	capGeminiMaxOutputTokensDoc(doc, baseModel)
	sanitizeGeminiThoughtSignaturesDocContext(ctx, auth, doc, "contents")

	action := "generateContent"
	if req.Metadata != nil {
		if a, _ := req.Metadata["action"].(string); a == "countTokens" {
			action = "countTokens"
		}
	}
	helps.EnsureGeminiLeadingUserContentDoc(doc, "contents")
	if action != "countTokens" {
		helps.EnsureGeminiTrailingUserContentDoc(doc, "contents")
	}
	isCompactionSummary := isGeminiCompactionSummary(ctx)
	if isCompactionSummary {
		disableGeminiCompactionToolExecutionDoc(doc)
	}
	replayScope := antigravityReasoningReplayScope{}
	var replayRequestPayload []byte
	if antigravityUsesReasoningReplayCache(baseModel) {
		var changedReplay bool
		var errReplay error
		if isCompactionSummary {
			changedReplay, errReplay = prepareGeminiTopLevelCompactionReasoningReplayPayloadDoc(ctx, baseModel, req, opts, doc)
		} else {
			replayScope, replayRequestPayload, changedReplay, errReplay = prepareGeminiTopLevelReasoningReplayPayloadDoc(ctx, baseModel, req, opts, doc)
		}
		if errReplay != nil {
			return resp, errReplay
		}
		if changedReplay {
			sanitizeGeminiThoughtSignaturesDocContext(ctx, auth, doc, "contents")
		}
	}
	baseURL := resolveGeminiBaseURL(auth)
	endpointURL := fmt.Sprintf("%s/%s/models/%s:%s", baseURL, glAPIVersion, baseModel, action)
	if opts.Alt != "" && action != "countTokens" {
		endpointURL = endpointURL + "?$alt=" + url.QueryEscape(opts.Alt)
	}

	_ = doc.Delete("session_id")

	helps.ApplyPayloadConfigWithRequestDoc(e.cfg, baseModel, to.String(), from.String(), "", doc, originalTranslated, requestedModel, requestPath, opts.Headers)
	if isCompactionSummary {
		if errTools := validateGeminiCompactionTools(doc); errTools != nil {
			return resp, errTools
		}
	}
	body = doc.Bytes()
	reporter.SetTranslatedReasoningEffort(body, to.String())
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointURL, bytes.NewReader(body))
	if err != nil {
		return resp, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		httpReq.Header.Set("x-goog-api-key", apiKey)
	}
	applyGeminiHeaders(httpReq, auth, opts.Headers)
	var authID, authLabel, authType, authValue string
	if auth != nil {
		authID = auth.ID
		authLabel = auth.Label
		authType, authValue = auth.AccountInfo()
	}
	helps.RecordAPIRequest(ctx, e.cfg, helps.UpstreamRequestLog{
		URL:       endpointURL,
		Method:    http.MethodPost,
		Headers:   httpReq.Header.Clone(),
		Body:      body,
		Provider:  e.Identifier(),
		AuthID:    authID,
		AuthLabel: authLabel,
		AuthType:  authType,
		AuthValue: authValue,
	})

	httpClient := helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, 0)
	httpClient = reporter.TrackHTTPClient(httpClient)
	httpResp, err := httpClient.Do(httpReq)
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return resp, err
	}
	defer func() {
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("gemini executor: close response body error: %v", errClose)
		}
	}()
	helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		b, errRead := io.ReadAll(httpResp.Body)
		helps.AppendAPIResponseChunk(ctx, e.cfg, b)
		if errRead != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, errRead)
		}
		helps.LogWithRequestID(ctx).Debugf("request error, error status: %d, error message: %s", httpResp.StatusCode, helps.SummarizeErrorBody(httpResp.Header.Get("Content-Type"), b))
		if errClear := clearAntigravityReasoningReplayOnInvalidSignature(ctx, replayScope, httpResp.StatusCode, b); errClear != nil {
			logAntigravityReasoningReplayDegraded(ctx, replayScope, "invalidate", errClear)
		}
		err = newGeminiStatusErr(httpResp.StatusCode, httpResp.Header, b)
		return resp, err
	}
	data, err := io.ReadAll(httpResp.Body)
	helps.AppendAPIResponseChunk(ctx, e.cfg, data)
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return resp, err
	}
	if action != "countTokens" {
		if _, zeroErrMsg, zeroOutput := helps.CheckGeminiZeroOutputNonStream(responseFormat, data, false); zeroOutput {
			gemDetail := helps.ParseGeminiUsage(data)
			helps.ApplyGeminiRequestImageConfig(&gemDetail, body)
			err = newGeminiZeroOutputStatusErr(zeroErrMsg)
			helps.RecordAPIResponseError(ctx, e.cfg, err)
			reporter.PublishFailureWithDetail(ctx, gemDetail, err)
			return cliproxyexecutor.Response{}, err
		}
		cacheAntigravityReasoningReplayFromResponse(ctx, replayScope, replayRequestPayload, data)
	}
	reporter.ObserveResponseModel(data)
	if blockMsg, blocked := geminiPromptBlockErrorMessage(data); blocked {
		err = statusErr{code: http.StatusBadGateway, msg: blockMsg}
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		reporter.PublishFailureWithDetail(ctx, helps.ParseGeminiUsage(data), err)
		return cliproxyexecutor.Response{}, err
	}
	if isCompactionSummary && action != "countTokens" {
		if errFinish := validateGeminiRawCompactionSummaryFinishReason(data); errFinish != nil {
			err = errFinish
			helps.RecordAPIResponseError(ctx, e.cfg, err)
			gemDetail := helps.ParseGeminiUsage(data)
			helps.ApplyGeminiRequestImageConfig(&gemDetail, body)
			reporter.PublishFailureWithDetail(ctx, gemDetail, err)
			return cliproxyexecutor.Response{}, err
		}
	}
	var param any
	out := sdktranslator.TranslateNonStream(ctx, to, responseFormat, req.Model, helps.ApplyPatchOriginalRequest(req, opts), body, data, &param)
	if helps.ApplyPatchTranslationError(param) != nil || len(out) == 0 {
		return cliproxyexecutor.Response{}, statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage}
	}
	if errPayload, okErr := helps.TranslatedClaudeErrorPayload(responseFormat, out); okErr {
		err = newGeminiTranslatedClaudeErrorStatusErr(errPayload)
		reporter.PublishFailureWithDetail(ctx, helps.ParseGeminiUsage(data), err)
		return cliproxyexecutor.Response{}, err
	}
	gemDetail := helps.ParseGeminiUsage(data)
	helps.ApplyGeminiRequestImageConfig(&gemDetail, body)
	if isCompactionSummary && action != "countTokens" {
		if errSummary := validateGeminiCompactionSummaryOutput(out); errSummary != nil {
			err = errSummary
			helps.RecordAPIResponseError(ctx, e.cfg, err)
			reporter.PublishFailureWithDetail(ctx, gemDetail, err)
			return cliproxyexecutor.Response{}, err
		}
	}
	reporter.Publish(ctx, gemDetail)
	if responseFormat == sdktranslator.FormatOpenAIResponse {
		out = helps.EnsureResponsesUsageDetails(out)
	}
	resp = cliproxyexecutor.Response{Payload: out, Headers: httpResp.Header.Clone()}
	return resp, nil
}

// ExecuteStream performs a streaming request to the Gemini API.
func (e *GeminiExecutor) ExecuteStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (_ *cliproxyexecutor.StreamResult, err error) {
	ctx = helps.EnsureSessionContext(ctx, opts, req.Payload)
	if opts.Alt == "responses/compact" {
		return nil, statusErr{code: http.StatusNotImplemented, msg: "/responses/compact not supported"}
	}
	if helps.IsOpenAIImageRequest(opts) {
		return helps.ExecuteGeminiOpenAIImageStream(ctx, e.Identifier(), auth, req, opts, e.ExecuteStream)
	}
	if shouldExecuteNativeInteractions(auth, opts) {
		return e.executeInteractionsStream(ctx, auth, req, opts)
	}
	if opts.SourceFormat == sdktranslator.FormatOpenAIResponse {
		if errExpand := helps.ExpandResponsesCompactionCapsulesWithContext(ctx, &req, &opts, e.Identifier()); errExpand != nil {
			return nil, compactionExpandError(errExpand)
		}
		if !isGeminiCompactionSummary(ctx) && helps.HasResponsesCompactionTriggerRequest(req, opts) {
			return e.executeGeminiResponsesCompactionStream(ctx, auth, req, opts)
		}
	}
	baseModel := thinking.ParseSuffix(req.Model).ModelName

	apiKey := geminiAPIKey(auth)

	reporter := helps.NewExecutorUsageReporter(ctx, e, baseModel, auth)
	defer reporter.TrackFailure(ctx, &err)

	from := opts.SourceFormat
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	to := sdktranslator.FromString("gemini")
	originalPayloadSource := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalPayloadSource = opts.OriginalRequest
	}
	originalPayload := originalPayloadSource
	isCompat := helps.APIKeyModelIsCompat(req)
	translateCtx := helps.WithPayloadRequestPath(ctx, helps.PayloadRequestPath(opts))
	originalTranslated, body, err := helps.TranslateRequestPairReturningError(translateCtx, opts.Headers, e.cfg, from, to, baseModel, originalPayload, req.Payload, true, isCompat)
	if err != nil {
		return nil, err
	}

	doc := ojson.NewDoc(body)
	if err = helps.ApplyRequestThinkingDocContext(ctx, doc, req, opts, from.String(), to.String(), e.Identifier()); err != nil {
		return nil, err
	}

	fixGeminiImageAspectRatioDoc(baseModel, doc)
	requestedModel := helps.PayloadRequestedModel(opts, req.Model)
	requestPath := helps.PayloadRequestPath(opts)
	helps.SetStringIfDifferentDoc(doc, "model", baseModel)
	capGeminiMaxOutputTokensDoc(doc, baseModel)
	sanitizeGeminiThoughtSignaturesDocContext(ctx, auth, doc, "contents")
	helps.EnsureGeminiBoundaryUserContentDoc(doc, "contents")
	replayScope := antigravityReasoningReplayScope{}
	var replayRequestPayload []byte
	if antigravityUsesReasoningReplayCache(baseModel) {
		var changedReplay bool
		var errReplay error
		replayScope, replayRequestPayload, changedReplay, errReplay = prepareGeminiTopLevelReasoningReplayPayloadDoc(ctx, baseModel, req, opts, doc)
		if errReplay != nil {
			return nil, errReplay
		}
		if changedReplay {
			sanitizeGeminiThoughtSignaturesDocContext(ctx, auth, doc, "contents")
		}
	}

	baseURL := resolveGeminiBaseURL(auth)
	endpointURL := fmt.Sprintf("%s/%s/models/%s:%s", baseURL, glAPIVersion, baseModel, "streamGenerateContent")
	if opts.Alt == "" {
		endpointURL = endpointURL + "?alt=sse"
	} else {
		endpointURL = endpointURL + "?$alt=" + url.QueryEscape(opts.Alt)
	}

	_ = doc.Delete("session_id")

	helps.ApplyPayloadConfigWithRequestDoc(e.cfg, baseModel, to.String(), from.String(), "", doc, originalTranslated, requestedModel, requestPath, opts.Headers)
	body = doc.Bytes()
	reporter.SetTranslatedReasoningEffort(body, to.String())
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		httpReq.Header.Set("x-goog-api-key", apiKey)
	}
	applyGeminiHeaders(httpReq, auth, opts.Headers)
	var authID, authLabel, authType, authValue string
	if auth != nil {
		authID = auth.ID
		authLabel = auth.Label
		authType, authValue = auth.AccountInfo()
	}
	helps.RecordAPIRequest(ctx, e.cfg, helps.UpstreamRequestLog{
		URL:       endpointURL,
		Method:    http.MethodPost,
		Headers:   httpReq.Header.Clone(),
		Body:      body,
		Provider:  e.Identifier(),
		AuthID:    authID,
		AuthLabel: authLabel,
		AuthType:  authType,
		AuthValue: authValue,
	})

	httpClient := helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, 0)
	httpClient = reporter.TrackHTTPClient(httpClient)
	httpResp, err := httpClient.Do(httpReq)
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return nil, err
	}
	helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		b, errRead := io.ReadAll(httpResp.Body)
		helps.AppendAPIResponseChunk(ctx, e.cfg, b)
		if errRead != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, errRead)
		}
		helps.LogWithRequestID(ctx).Debugf("request error, error status: %d, error message: %s", httpResp.StatusCode, helps.SummarizeErrorBody(httpResp.Header.Get("Content-Type"), b))
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("gemini executor: close response body error: %v", errClose)
		}
		if errClear := clearAntigravityReasoningReplayOnInvalidSignature(ctx, replayScope, httpResp.StatusCode, b); errClear != nil {
			logAntigravityReasoningReplayDegraded(ctx, replayScope, "invalidate", errClear)
		}
		err = newGeminiStatusErr(httpResp.StatusCode, httpResp.Header, b)
		return nil, err
	}
	replayAccumulator := newAntigravityReasoningReplayAccumulator(replayScope, replayRequestPayload)
	out := make(chan cliproxyexecutor.StreamChunk, 2)
	go func() {
		defer close(out)
		defer reporter.EnsurePublished(ctx)
		defer func() {
			if errClose := httpResp.Body.Close(); errClose != nil {
				log.Errorf("gemini executor: close response body error: %v", errClose)
			}
		}()
		scanner := bufio.NewScanner(httpResp.Body)
		scanner.Buffer(nil, streamScannerBuffer)
		claudeInputTokens := helps.NewClaudeInputTokenState(from, to, responseFormat, originalPayload)
		var streamUsage helps.StreamUsageBuffer
		streamUsage.SetRequestPayload(body)
		var terminalDelivered bool
		defer func() {
			if errContext := ctx.Err(); errContext != nil && !terminalDelivered {
				streamUsage.PublishFailure(ctx, reporter, errContext)
				return
			}
			streamUsage.Publish(ctx, reporter)
		}()
		var streamErr error
		defer func() {
			_ = helps.StopTranslatedClaudeStream(ctx, &streamErr, reporter, &streamUsage, out)
		}()
		var param any
		var sawFinishReason bool
		var replayCommitted bool
		commitReplay := func() {
			if !replayCommitted && replayAccumulator != nil && replayAccumulator.terminal && streamErr == nil && helps.ApplyPatchTranslationError(param) == nil {
				replayAccumulator.Commit(ctx)
				replayCommitted = true
			}
		}
		var pendingFilterPayload []byte
		var pendingFilterMsg string
		zeroOutputGuard := helps.NewGeminiZeroOutputStreamGuard(false, responseFormat)
		failZeroOutput := func(finishReason string) bool {
			streamErr = newGeminiZeroOutputStatusErr(helps.GeminiZeroOutputErrorMessage(responseFormat, finishReason))
			helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
			_ = helps.StopTranslatedClaudeStream(ctx, &streamErr, reporter, &streamUsage, out)
			return false
		}
		translateCtx := context.WithValue(ctx, "alt", opts.Alt)
		helps.InitializeApplyPatchStream(ctx, to, responseFormat, req.Model, helps.ApplyPatchOriginalRequest(req, opts), body, &param)
		emitTranslatedPayload := func(payload []byte) bool {
			lines := helps.TranslateStreamWithClaudeInputTokens(translateCtx, to, responseFormat, req.Model, helps.ApplyPatchOriginalRequest(req, opts), body, bytes.Clone(payload), &param, claudeInputTokens)
			helps.RecordApplyPatchStreamFailure(ctx, param, reporter, statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage})
			helps.CaptureTranslatedClaudeStreamError(responseFormat, lines, &streamErr, func(msg string) error {
				return newGeminiTranslatedClaudeErrorStatusErr(msg)
			})
			if replayAccumulator != nil && replayAccumulator.terminal && !replayCommitted && antigravityStreamChunksHaveTerminalCommitEvent(lines) {
				commitReplay()
			}
			for i := range lines {
				chunk := cliproxyexecutor.StreamChunk{
					Payload:             lines[i],
					PairedTerminalError: streamErr != nil && helps.IsTranslatedClaudeStreamErrorChunk(responseFormat, lines[i]),
				}
				select {
				case out <- chunk:
					if len(lines[i]) > 0 {
						zeroOutputGuard.MarkEmitted()
					}
					if helps.IsGeminiTerminalStreamChunk(lines[i]) {
						terminalDelivered = true
					}
				case <-ctx.Done():
					return false
				}
			}
			return !helps.StopApplyPatchStream(ctx, param, reporter, out, statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage})
		}
		filterAndEmitPayload := func(raw []byte) bool {
			filtered := helps.FilterSSEUsageMetadata(append([]byte("data: "), raw...))
			payload := helps.JSONPayload(filtered)
			if len(payload) == 0 {
				return true
			}
			return emitTranslatedPayload(payload)
		}
		guardAndEmitPayload := func(raw []byte) bool {
			shells, action, finishReason := zeroOutputGuard.Observe(raw)
			switch action {
			case helps.GeminiZeroOutputContinue:
				return true
			case helps.GeminiZeroOutputFailNow:
				return failZeroOutput(finishReason)
			case helps.GeminiZeroOutputEmitErrorThenFail:
				errFrame := zeroOutputGuard.AbnormalFrame()
				if len(errFrame) == 0 {
					errFrame = raw
				}
				if !filterAndEmitPayload(errFrame) {
					return false
				}
				return failZeroOutput(finishReason)
			default:
				for _, shell := range shells {
					if !filterAndEmitPayload(shell) {
						return false
					}
				}
				return filterAndEmitPayload(raw)
			}
		}
		sseJSON := helps.NewSSEJSONAssembler(streamScannerBuffer)
		eofDrained := false
		for {
			var frames [][]byte
			if !eofDrained && scanner.Scan() {
				line := scanner.Bytes()
				helps.AppendAPIResponseChunk(ctx, e.cfg, line)
				frames = sseJSON.PushFrames(line)
			} else if !eofDrained && scanner.Err() == nil {
				eofDrained = true
				frames = sseJSON.Drain()
			} else {
				break
			}
			for _, frame := range frames {
				rawPayload := normalizeGeminiSSEFrame(frame)
				if len(rawPayload) == 0 {
					continue
				}
				if replayAccumulator != nil {
					replayAccumulator.ObserveSSELine(rawPayload)
				}
				reporter.ObserveResponseModel(rawPayload)
				if len(pendingFilterPayload) > 0 && !ojson.ValidBytes(rawPayload) {
					continue
				}
				if filterMsg, blocked := clienterror.GeminiFilterBlockMessage(rawPayload); blocked {
					pendingFilterPayload = bytes.Clone(rawPayload)
					pendingFilterMsg = filterMsg
					continue
				}
				if inBandErr, hasInBandErr := geminiInBandError(rawPayload); hasInBandErr {
					streamUsage.ObserveGeminiStream(rawPayload)
					helps.LogWithRequestID(ctx).Debugf("request error, error status: %d, error message: %s", inBandErr.code, helps.SummarizeErrorBody("application/json", rawPayload))
					if errClear := clearAntigravityReasoningReplayOnInvalidSignature(ctx, replayScope, inBandErr.code, rawPayload); errClear != nil {
						logAntigravityReasoningReplayDegraded(ctx, replayScope, "invalidate", errClear)
					}
					helps.RecordAPIResponseError(ctx, e.cfg, inBandErr)
					if !streamUsage.PublishFailure(ctx, reporter, inBandErr) {
						reporter.PublishFailure(ctx, inBandErr)
					}
					select {
					case out <- cliproxyexecutor.StreamChunk{Err: inBandErr}:
					case <-ctx.Done():
					}
					return
				}
				if blockMsg, blocked := geminiPromptBlockErrorMessage(rawPayload); blocked {
					streamUsage.ObserveGeminiStream(rawPayload)
					blockErr := statusErr{code: http.StatusBadGateway, msg: blockMsg}
					helps.RecordAPIResponseError(ctx, e.cfg, blockErr)
					if !streamUsage.PublishFailure(ctx, reporter, blockErr) {
						reporter.PublishFailure(ctx, blockErr)
					}
					select {
					case out <- cliproxyexecutor.StreamChunk{Err: blockErr}:
					case <-ctx.Done():
					}
					return
				}
				if len(pendingFilterPayload) > 0 {
					flushed := pendingFilterPayload
					pendingFilterPayload = nil
					pendingFilterMsg = ""
					if !sawFinishReason && geminiStreamHasFinishSignal(flushed) {
						sawFinishReason = true
					}
					if !guardAndEmitPayload(flushed) {
						return
					}
				}
				streamUsage.ObserveGeminiStream(rawPayload)
				if !sawFinishReason && geminiStreamHasFinishSignal(rawPayload) {
					sawFinishReason = true
				}
				if !guardAndEmitPayload(rawPayload) {
					return
				}
			}
		}
		if pendingFilterMsg != "" && scanner.Err() == nil && !sawFinishReason {
			filterErr := statusErr{code: http.StatusBadRequest, msg: pendingFilterMsg}
			helps.RecordAPIResponseError(ctx, e.cfg, filterErr)
			if !streamUsage.PublishFailure(ctx, reporter, filterErr) {
				reporter.PublishFailure(ctx, filterErr)
			}
			select {
			case out <- cliproxyexecutor.StreamChunk{Err: filterErr}:
			case <-ctx.Done():
			}
			return
		}
		if scanner.Err() == nil && len(pendingFilterPayload) > 0 {
			if !guardAndEmitPayload(pendingFilterPayload) {
				return
			}
			pendingFilterPayload = nil
			pendingFilterMsg = ""
		}
		if scanner.Err() == nil && ctx.Err() == nil && zeroOutputGuard.HasAbnormalFinish() {
			_, action, finishReason := zeroOutputGuard.Finalize()
			if action == helps.GeminiZeroOutputEmitErrorThenFail {
				errFrame := zeroOutputGuard.AbnormalFrame()
				if len(errFrame) == 0 {
					errFrame = []byte("[DONE]")
				}
				if !filterAndEmitPayload(errFrame) {
					return
				}
			}
			failZeroOutput(finishReason)
			return
		}
		if helps.EndApplyPatchStream(ctx, param, reporter, out, statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage}) {
			return
		}
		if helps.StopTranslatedClaudeStream(ctx, &streamErr, reporter, &streamUsage, out) {
			return
		}
		if errScan := scanner.Err(); errScan != nil {
			if terminalDelivered && errors.Is(errScan, context.Canceled) {
				return
			}
			helps.RecordAPIResponseError(ctx, e.cfg, errScan)
			streamUsage.PublishFailure(ctx, reporter, errScan)
			select {
			case out <- cliproxyexecutor.StreamChunk{Err: errScan}:
			case <-ctx.Done():
			}
			return
		}
		if ctx.Err() != nil {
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
			if !filterAndEmitPayload(errFrame) {
				return
			}
			failZeroOutput(finishReason)
			return
		default:
			for _, shell := range shells {
				if !filterAndEmitPayload(shell) {
					return
				}
			}
		}
		if (responseFormat == sdktranslator.FormatClaude || responseFormat == sdktranslator.FormatOpenAI) && !sawFinishReason {
			truncErr := statusErr{code: http.StatusBadGateway, msg: "upstream stream closed before finishReason", streamTruncated: true}
			helps.RecordAPIResponseError(ctx, e.cfg, truncErr)
			if !streamUsage.PublishFailure(ctx, reporter, truncErr) {
				reporter.PublishFailure(ctx, truncErr)
			}
			select {
			case out <- cliproxyexecutor.StreamChunk{Err: truncErr}:
			case <-ctx.Done():
			}
			return
		}
		lines := helps.TranslateStreamWithClaudeInputTokens(translateCtx, to, responseFormat, req.Model, helps.ApplyPatchOriginalRequest(req, opts), body, []byte("[DONE]"), &param, claudeInputTokens)
		helps.RecordApplyPatchStreamFailure(ctx, param, reporter, statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage})
		helps.CaptureTranslatedClaudeStreamError(responseFormat, lines, &streamErr, func(msg string) error {
			return newGeminiTranslatedClaudeErrorStatusErr(msg)
		})
		commitReplay()
		for i := range lines {
			chunk := cliproxyexecutor.StreamChunk{
				Payload:             lines[i],
				PairedTerminalError: streamErr != nil && helps.IsTranslatedClaudeStreamErrorChunk(responseFormat, lines[i]),
			}
			select {
			case out <- chunk:
				if helps.IsGeminiTerminalStreamChunk(lines[i]) {
					terminalDelivered = true
				}
			case <-ctx.Done():
				return
			}
		}
		if helps.StopApplyPatchStream(ctx, param, reporter, out, statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage}) {
			return
		}
		if helps.StopTranslatedClaudeStream(ctx, &streamErr, reporter, &streamUsage, out) {
			return
		}
	}()
	return &cliproxyexecutor.StreamResult{Headers: httpResp.Header.Clone(), Chunks: out}, nil
}

// normalizeGeminiSSEFrame unwraps single-element Google RPC error arrays and
// compacts multi-line JSON frames onto a single line for downstream SSE handling.
func normalizeGeminiSSEFrame(frame []byte) []byte {
	trimmed := bytes.TrimSpace(helps.UnwrapGoogleRPCErrorObjectBytes(frame))
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil
	}
	if bytes.IndexByte(trimmed, '\n') < 0 && bytes.IndexByte(trimmed, '\r') < 0 {
		return trimmed
	}
	var compacted bytes.Buffer
	if errCompact := json.Compact(&compacted, trimmed); errCompact == nil {
		return compacted.Bytes()
	}
	return trimmed
}

func parseGeminiInBandErrorInt(res ojson.Result) (int, bool) {
	if !res.Exists() {
		return 0, false
	}
	var raw string
	switch res.Type {
	case ojson.Number:
		raw = strings.TrimSpace(res.Raw)
	case ojson.String:
		raw = strings.TrimSpace(res.String())
	default:
		return 0, false
	}
	if raw == "" {
		return 0, false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return 0, false
		}
	}
	val, errParse := strconv.ParseInt(raw, 10, 64)
	if errParse != nil || val <= 0 || val > math.MaxInt {
		return 0, false
	}
	return int(val), true
}

// geminiInBandError extracts an in-band JSON error frame (error or response.error)
// from an HTTP 200 Gemini SSE payload that contains no candidates.
func geminiInBandError(payload []byte) (statusErr, bool) {
	if len(payload) == 0 || !ojson.ValidBytes(payload) {
		return statusErr{}, false
	}
	for _, cPath := range []string{"candidates", "response.candidates"} {
		if candidates := ojson.GetBytesNoCopy(payload, cPath); candidates.IsArray() && len(candidates.Array()) > 0 {
			return statusErr{}, false
		}
	}
	var errorResult ojson.Result
	for _, errPath := range []string{"error", "response.error"} {
		candidate := ojson.GetBytesNoCopy(payload, errPath)
		if !candidate.Exists() {
			continue
		}
		if candidate.IsObject() || (candidate.Type == ojson.String && strings.TrimSpace(candidate.String()) != "") {
			errorResult = candidate
			break
		}
	}
	if !errorResult.Exists() {
		return statusErr{}, false
	}
	code, hasCode := parseGeminiInBandErrorInt(errorResult.Get("code"))
	if !hasCode {
		code, _ = parseGeminiInBandErrorInt(errorResult.Get("status_code"))
	} else if code < http.StatusBadRequest || code > 599 {
		if sc, hasSC := parseGeminiInBandErrorInt(errorResult.Get("status_code")); hasSC && sc >= http.StatusBadRequest && sc <= 599 {
			code = sc
		}
	}
	var status string
	if statusRes := errorResult.Get("status"); statusRes.Exists() && statusRes.Type == ojson.String {
		status = statusRes.String()
	}
	statusCode := helps.MapGoogleRPCStatusToHTTP(code, status)
	return newGeminiStatusErr(statusCode, nil, payload), true
}

func geminiPromptBlockErrorMessage(payload []byte) (string, bool) {
	if len(payload) == 0 {
		return "", false
	}
	for _, cPath := range []string{"candidates", "response.candidates"} {
		if candidates := ojson.GetBytesNoCopy(payload, cPath); candidates.IsArray() && len(candidates.Array()) > 0 {
			return "", false
		}
	}
	for _, prefix := range []string{"promptFeedback", "response.promptFeedback"} {
		reason := strings.TrimSpace(ojson.GetBytesNoCopy(payload, prefix+".blockReason").String())
		if reason == "" {
			continue
		}
		if detail := strings.TrimSpace(ojson.GetBytesNoCopy(payload, prefix+".blockReasonMessage").String()); detail != "" {
			return fmt.Sprintf("upstream blocked the prompt: %s - %s", reason, detail), true
		}
		return fmt.Sprintf("upstream blocked the prompt: %s", reason), true
	}
	return "", false
}

func geminiStreamHasFinishSignal(payload []byte) bool {
	if len(payload) == 0 {
		return false
	}
	for _, path := range []string{
		"candidates.#.finishReason",
		"response.candidates.#.finishReason",
		"promptFeedback.blockReason",
		"response.promptFeedback.blockReason",
	} {
		res := ojson.GetBytesNoCopy(payload, path)
		if res.IsArray() {
			for _, item := range res.Array() {
				if strings.TrimSpace(item.String()) != "" {
					return true
				}
			}
		} else if res.Exists() && strings.TrimSpace(res.String()) != "" {
			return true
		}
	}
	return false
}

func (e *GeminiExecutor) executeInteractions(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (resp cliproxyexecutor.Response, err error) {
	targetName := thinking.ParseSuffix(req.Model).ModelName
	apiKey := geminiAPIKey(auth)
	reporter := helps.NewExecutorUsageReporter(ctx, e, targetName, auth)
	defer reporter.TrackFailure(ctx, &err)

	isCompat := helps.APIKeyModelIsCompat(req)
	originalTranslated, body, err := translateGeminiInteractionsRequestPair(ctx, e.cfg, targetName, req.Payload, opts, false, isCompat)
	if err != nil {
		return resp, err
	}
	doc := ojson.NewDoc(body)
	if doc.Get("model").Exists() && targetName != "" {
		helps.SetStringIfDifferentDoc(doc, "model", targetName)
	}
	if err = applyGeminiInteractionsThinkingDocContext(ctx, doc, req, opts); err != nil {
		return resp, err
	}
	requestedModel := helps.PayloadRequestedModel(opts, req.Model)
	requestPath := helps.PayloadRequestPath(opts)
	fromProtocol := opts.SourceFormat.String()
	sanitizeGeminiInteractionsUnsupportedInputIDsDoc(auth, doc)
	helps.SanitizeGeminiInteractionsToolSchemasDoc(doc)
	continuation := helps.PrepareAntigravityInteractionsDoc(auth, req, opts, targetName, doc)

	baseURL := resolveGeminiBaseURL(auth)
	url := fmt.Sprintf("%s/%s/interactions", baseURL, glAPIVersion)
	helps.ApplyPayloadConfigWithRequestDoc(e.cfg, targetName, "interactions", fromProtocol, "", doc, originalTranslated, requestedModel, requestPath, opts.Headers)
	body = doc.Bytes()
	reporter.SetTranslatedRequestMetadata(body, "interactions")
	httpReq, errRequest := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if errRequest != nil {
		return resp, errRequest
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		httpReq.Header.Set("x-goog-api-key", apiKey)
	}
	applyGeminiHeaders(httpReq, auth, opts.Headers)
	applyGeminiInteractionsRequestHeaders(httpReq, opts.Headers)
	applyGeminiInteractionsRevisionHeader(httpReq)

	authID, authLabel, authType, authValue := geminiAuthLogFields(auth)
	helps.RecordAPIRequest(ctx, e.cfg, helps.UpstreamRequestLog{
		URL:       url,
		Method:    http.MethodPost,
		Headers:   httpReq.Header.Clone(),
		Body:      body,
		Provider:  e.Identifier(),
		AuthID:    authID,
		AuthLabel: authLabel,
		AuthType:  authType,
		AuthValue: authValue,
	})

	httpClient := reporter.TrackHTTPClient(helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, 0))
	httpResp, errDo := httpClient.Do(httpReq)
	if errDo != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, errDo)
		return resp, errDo
	}
	defer func() {
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("gemini executor: close interactions response body error: %v", errClose)
		}
	}()
	helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
	data, errRead := io.ReadAll(httpResp.Body)
	helps.AppendAPIResponseChunk(ctx, e.cfg, data)
	if errRead != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, errRead)
		return resp, errRead
	}
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		helps.LogWithRequestID(ctx).Debugf("request error, error status: %d, error message: %s", httpResp.StatusCode, helps.SummarizeErrorBody(httpResp.Header.Get("Content-Type"), data))
		err = newGeminiStatusErr(httpResp.StatusCode, httpResp.Header, data)
		return resp, err
	}
	continuation.Observe(data)
	reporter.ObserveResponseModel(data)
	targetFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	var param any
	out := sdktranslator.TranslateNonStream(ctx, sdktranslator.FormatInteractions, targetFormat, req.Model, helps.ApplyPatchOriginalRequest(req, opts), body, data, &param)
	if helps.ApplyPatchTranslationError(param) != nil || len(out) == 0 {
		return cliproxyexecutor.Response{}, statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage}
	}
	reporter.Publish(ctx, helps.ParseInteractionsUsage(data))
	if targetFormat == sdktranslator.FormatOpenAIResponse {
		out = helps.EnsureResponsesUsageDetails(out)
	}
	return cliproxyexecutor.Response{Payload: out, Headers: httpResp.Header.Clone()}, nil
}

func (e *GeminiExecutor) executeInteractionsStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (_ *cliproxyexecutor.StreamResult, err error) {
	targetName := thinking.ParseSuffix(req.Model).ModelName
	apiKey := geminiAPIKey(auth)
	reporter := helps.NewExecutorUsageReporter(ctx, e, targetName, auth)
	defer reporter.TrackFailure(ctx, &err)

	isCompat := helps.APIKeyModelIsCompat(req)
	originalTranslated, body, err := translateGeminiInteractionsRequestPair(ctx, e.cfg, targetName, req.Payload, opts, true, isCompat)
	if err != nil {
		return nil, err
	}
	doc := ojson.NewDoc(body)
	if doc.Get("model").Exists() && targetName != "" {
		helps.SetStringIfDifferentDoc(doc, "model", targetName)
	}
	if err = applyGeminiInteractionsThinkingDocContext(ctx, doc, req, opts); err != nil {
		return nil, err
	}
	requestedModel := helps.PayloadRequestedModel(opts, req.Model)
	requestPath := helps.PayloadRequestPath(opts)
	fromProtocol := opts.SourceFormat.String()
	sanitizeGeminiInteractionsUnsupportedInputIDsDoc(auth, doc)
	helps.SanitizeGeminiInteractionsToolSchemasDoc(doc)
	continuation := helps.PrepareAntigravityInteractionsDoc(auth, req, opts, targetName, doc)
	helps.SetBoolIfDifferentDoc(doc, "stream", true)
	baseURL := resolveGeminiBaseURL(auth)
	url := fmt.Sprintf("%s/%s/interactions", baseURL, glAPIVersion)
	helps.ApplyPayloadConfigWithRequestDoc(e.cfg, targetName, "interactions", fromProtocol, "", doc, originalTranslated, requestedModel, requestPath, opts.Headers)
	body = doc.Bytes()
	reporter.SetTranslatedRequestMetadata(body, "interactions")
	httpReq, errRequest := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if errRequest != nil {
		return nil, errRequest
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		httpReq.Header.Set("x-goog-api-key", apiKey)
	}
	applyGeminiHeaders(httpReq, auth, opts.Headers)
	applyGeminiInteractionsRequestHeaders(httpReq, opts.Headers)
	applyGeminiInteractionsRevisionHeader(httpReq)

	authID, authLabel, authType, authValue := geminiAuthLogFields(auth)
	helps.RecordAPIRequest(ctx, e.cfg, helps.UpstreamRequestLog{
		URL:       url,
		Method:    http.MethodPost,
		Headers:   httpReq.Header.Clone(),
		Body:      body,
		Provider:  e.Identifier(),
		AuthID:    authID,
		AuthLabel: authLabel,
		AuthType:  authType,
		AuthValue: authValue,
	})

	httpClient := reporter.TrackHTTPClient(helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, 0))
	httpResp, errDo := httpClient.Do(httpReq)
	if errDo != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, errDo)
		return nil, errDo
	}
	helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		data, errRead := io.ReadAll(httpResp.Body)
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("gemini executor: close interactions error response body error: %v", errClose)
		}
		helps.AppendAPIResponseChunk(ctx, e.cfg, data)
		if errRead != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, errRead)
		}
		helps.LogWithRequestID(ctx).Debugf("request error, error status: %d, error message: %s", httpResp.StatusCode, helps.SummarizeErrorBody(httpResp.Header.Get("Content-Type"), data))
		err = newGeminiStatusErr(httpResp.StatusCode, httpResp.Header, data)
		return nil, err
	}

	out := make(chan cliproxyexecutor.StreamChunk)
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	go func() {
		defer close(out)
		defer reporter.EnsurePublished(ctx)
		defer func() {
			if errClose := httpResp.Body.Close(); errClose != nil {
				log.Errorf("gemini executor: close interactions stream body error: %v", errClose)
			}
		}()
		scanner := bufio.NewScanner(httpResp.Body)
		scanner.Buffer(nil, streamScannerBuffer)
		scanner.Split(helps.ScanInteractionsSSELines)
		originalRequest := opts.OriginalRequest
		if len(originalRequest) == 0 {
			originalRequest = req.Payload
		}
		claudeInputTokens := helps.NewClaudeInputTokenState(opts.SourceFormat, sdktranslator.FormatInteractions, responseFormat, originalRequest)
		var streamUsage helps.StreamUsageBuffer
		defer streamUsage.Publish(ctx, reporter)
		var param any
		helps.InitializeApplyPatchStream(ctx, sdktranslator.FormatInteractions, responseFormat, req.Model, helps.ApplyPatchOriginalRequest(req, opts), body, &param)
		var frame []byte
		emitFrame := func() bool {
			rawFrame := bytes.Clone(frame)
			trimmed := bytes.TrimSpace(rawFrame)
			frame = frame[:0]
			if len(trimmed) == 0 {
				return true
			}
			payload := geminiInteractionsSSEPayload(rawFrame)
			if len(payload) == 0 && geminiInteractionsSSEDone(rawFrame) {
				payload = []byte("[DONE]")
			}
			if len(payload) == 0 && len(trimmed) > 0 && trimmed[0] == '{' {
				payload = trimmed
			}
			if len(payload) > 0 {
				continuation.Observe(payload)
				reporter.ObserveResponseModel(payload)
				if detail, ok := helps.ParseInteractionsStreamUsage(payload); ok {
					streamUsage.Observe(detail, true)
				}
			}
			if responseFormat == sdktranslator.FormatInteractions {
				visibleFrame := append(bytes.TrimRight(rawFrame, "\r\n"), '\n', '\n')
				select {
				case out <- cliproxyexecutor.StreamChunk{Payload: visibleFrame}:
				case <-ctx.Done():
					return false
				}
				return true
			}
			if len(payload) == 0 {
				return true
			}
			var lines [][]byte
			lines = helps.TranslateStreamWithClaudeInputTokens(ctx, sdktranslator.FormatInteractions, responseFormat, req.Model, helps.ApplyPatchOriginalRequest(req, opts), body, payload, &param, claudeInputTokens)
			helps.RecordApplyPatchStreamFailure(ctx, param, reporter, statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage})
			for i := range lines {
				select {
				case out <- cliproxyexecutor.StreamChunk{Payload: lines[i]}:
				case <-ctx.Done():
					return false
				}
			}
			if helps.StopApplyPatchStream(ctx, param, reporter, out, statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage}) {
				return false
			}
			return true
		}
		for scanner.Scan() {
			rawLine := scanner.Bytes()
			hasNewline := len(rawLine) > 0 && rawLine[len(rawLine)-1] == '\n'
			line := rawLine
			if hasNewline {
				line = line[:len(line)-1]
			}
			if len(line) > 0 && line[len(line)-1] == '\r' {
				line = line[:len(line)-1]
			}
			helps.AppendAPIResponseChunk(ctx, e.cfg, line)
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) == 0 {
				if hasNewline && !emitFrame() {
					return
				}
				continue
			}
			if len(frame) > 0 {
				frame = append(frame, '\n')
			}
			frame = append(frame, line...)
		}
		errScan := scanner.Err()
		if errScan != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, errScan)
		}
		if errScan == nil && ctx.Err() == nil {
			if !emitFrame() {
				return
			}
		}
		if helps.EndApplyPatchStream(ctx, param, reporter, out, statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage}) {
			return
		}
		if errScan != nil {
			reporter.PublishFailure(ctx, errScan)
			select {
			case out <- cliproxyexecutor.StreamChunk{Err: errScan}:
			case <-ctx.Done():
			}
		}
	}()
	return &cliproxyexecutor.StreamResult{Headers: httpResp.Header.Clone(), Chunks: out}, nil
}

// CountTokens counts tokens for the given request using the Gemini API.
func (e *GeminiExecutor) CountTokens(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	if opts.SourceFormat == sdktranslator.FormatOpenAIResponse && opts.Alt != "responses/compact" {
		if errExpand := helps.ExpandResponsesCompactionCapsulesWithContext(ctx, &req, &opts, e.Identifier()); errExpand != nil {
			return cliproxyexecutor.Response{}, compactionExpandError(errExpand)
		}
	}
	baseModel := thinking.ParseSuffix(req.Model).ModelName

	apiKey := geminiAPIKey(auth)

	from := opts.SourceFormat
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	to := sdktranslator.FromString("gemini")
	translateCtx := helps.WithPayloadRequestPath(ctx, helps.PayloadRequestPath(opts))
	translatedReq, err := helps.TranslateRequestReturningError(translateCtx, opts.Headers, e.cfg, from, to, baseModel, req.Payload, false, helps.APIKeyModelIsCompat(req))
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	originalTranslatedForPayload := append([]byte(nil), translatedReq...)
	if len(opts.OriginalRequest) > 0 {
		originalTranslatedForPayload = helps.TranslateRequestWithAPIKeyModelCompatibility(translateCtx, opts.Headers, e.cfg, from, to, baseModel, opts.OriginalRequest, false, helps.APIKeyModelIsCompat(req))
	}

	doc := ojson.NewDoc(translatedReq)
	if err = helps.ApplyRequestThinkingDocContext(ctx, doc, req, opts, from.String(), to.String(), e.Identifier()); err != nil {
		return cliproxyexecutor.Response{}, err
	}

	fixGeminiImageAspectRatioDoc(baseModel, doc)
	respCtx := context.WithValue(ctx, "alt", opts.Alt)
	_ = doc.Delete("tools")
	_ = doc.Delete("generationConfig")
	_ = doc.Delete("safetySettings")
	helps.SetStringIfDifferentDoc(doc, "model", baseModel)
	sanitizeGeminiThoughtSignaturesDocContext(ctx, auth, doc, "contents")
	helps.EnsureGeminiLeadingUserContentDoc(doc, "contents")
	if antigravityUsesReasoningReplayCache(baseModel) {
		changedReplay, errReplay := prepareGeminiTopLevelCountTokensReasoningReplayPayloadDoc(ctx, baseModel, req, opts, doc)
		if errReplay != nil {
			return cliproxyexecutor.Response{}, errReplay
		}
		if changedReplay {
			sanitizeGeminiThoughtSignaturesDocContext(ctx, auth, doc, "contents")
		}
	}

	baseURL := resolveGeminiBaseURL(auth)
	url := fmt.Sprintf("%s/%s/models/%s:%s", baseURL, glAPIVersion, baseModel, "countTokens")

	ctx = helps.WithPayloadFinalizer(ctx, helps.NewPayloadFinalizer(e.cfg, e.Identifier(), baseModel, to.String(), "", originalTranslatedForPayload, req, opts))
	helps.FinalizePayloadDoc(ctx, doc)
	translatedReq = doc.Bytes()
	requestBody := bytes.NewReader(translatedReq)

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, requestBody)
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		httpReq.Header.Set("x-goog-api-key", apiKey)
	}
	applyGeminiHeaders(httpReq, auth, opts.Headers)
	var authID, authLabel, authType, authValue string
	if auth != nil {
		authID = auth.ID
		authLabel = auth.Label
		authType, authValue = auth.AccountInfo()
	}
	helps.RecordAPIRequest(ctx, e.cfg, helps.UpstreamRequestLog{
		URL:       url,
		Method:    http.MethodPost,
		Headers:   httpReq.Header.Clone(),
		Body:      translatedReq,
		Provider:  e.Identifier(),
		AuthID:    authID,
		AuthLabel: authLabel,
		AuthType:  authType,
		AuthValue: authValue,
	})

	httpClient := helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, 0)
	cliproxyexecutor.MarkUpstreamAttempt(ctx)
	resp, err := httpClient.Do(httpReq)
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return cliproxyexecutor.Response{}, err
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			helps.LogWithRequestID(ctx).Errorf("response body close error: %v", errClose)
		}
	}()
	helps.RecordAPIResponseMetadata(ctx, e.cfg, resp.StatusCode, resp.Header.Clone())

	data, err := io.ReadAll(resp.Body)
	helps.AppendAPIResponseChunk(ctx, e.cfg, data)
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return cliproxyexecutor.Response{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		helps.LogWithRequestID(ctx).Debugf("request error, error status: %d, error message: %s", resp.StatusCode, helps.SummarizeErrorBody(resp.Header.Get("Content-Type"), data))
		return cliproxyexecutor.Response{}, newGeminiStatusErr(resp.StatusCode, resp.Header, data)
	}

	count := ojson.GetBytesNoCopy(data, "totalTokens").Int()
	translated := sdktranslator.TranslateTokenCount(respCtx, to, responseFormat, count, data)
	return cliproxyexecutor.Response{Payload: translated, Headers: resp.Header.Clone()}, nil
}

// executeEmbedding performs a native non-streaming Gemini embedding request.
//
// The upstream body is returned unchanged: embedding responses are not chat
// responses, so no translation, zero-output detection, or prompt-block handling
// applies. Payload rules run once, after native preparation, as the final
// semantic barrier.
func (e *GeminiExecutor) executeEmbedding(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, action string) (resp cliproxyexecutor.Response, err error) {
	baseModel := helps.NormalizeGeminiModelResourceName(thinking.ParseSuffix(req.Model).ModelName)
	doc, errPrepare := helps.PrepareGeminiEmbeddingDoc(req.Payload, baseModel, action)
	if errPrepare != nil {
		return resp, statusErr{code: http.StatusBadRequest, msg: errPrepare.Error()}
	}
	url := fmt.Sprintf("%s/%s/models/%s:%s", resolveGeminiBaseURL(auth), glAPIVersion, baseModel, action)
	return e.executeNativeNonStream(ctx, auth, req, opts, baseModel, url, "embedding", doc, helps.ParseGeminiUsage)
}

// executeDecisions performs a native non-streaming Gemini Decisions request.
//
// The Decisions API takes the model in the request body and exposes a model-less
// endpoint, so the upstream URL carries no models/<id> segment. The response is
// returned unchanged, and its usage uses the snake_case top-level "usage" shape.
func (e *GeminiExecutor) executeDecisions(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (resp cliproxyexecutor.Response, err error) {
	baseModel := helps.NormalizeGeminiModelResourceName(thinking.ParseSuffix(req.Model).ModelName)
	doc, errPrepare := helps.PrepareGeminiDecisionsDoc(req.Payload, baseModel)
	if errPrepare != nil {
		return resp, statusErr{code: http.StatusBadRequest, msg: errPrepare.Error()}
	}
	url := fmt.Sprintf("%s/%s/%s", resolveGeminiBaseURL(auth), glAPIVersion, helps.GeminiDecisionsAction)
	return e.executeNativeNonStream(ctx, auth, req, opts, baseModel, url, "decisions", doc, helps.ParseGeminiDecisionsUsage)
}

// executeNativeNonStream posts a prepared native Gemini payload and returns the raw
// upstream body. Shared by the embedding and decisions paths, which are both
// non-chat, non-streaming endpoints that must not be translated or inspected for
// zero-output chat artifacts.
func (e *GeminiExecutor) executeNativeNonStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, baseModel, url, logLabel string, doc *ojson.Doc, parseUsage func([]byte) usage.Detail) (resp cliproxyexecutor.Response, err error) {
	apiKey := geminiAPIKey(auth)

	reporter := helps.NewExecutorUsageReporter(ctx, e, baseModel, auth)
	defer reporter.TrackFailure(ctx, &err)

	original := req.Payload
	if len(opts.OriginalRequest) > 0 {
		original = opts.OriginalRequest
	}

	ctx = helps.WithPayloadFinalizer(ctx, helps.NewPayloadFinalizer(e.cfg, e.Identifier(), baseModel, "gemini", "", original, req, opts))
	helps.FinalizePayloadDoc(ctx, doc)
	body := doc.Bytes()

	httpReq, errNewReq := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if errNewReq != nil {
		return resp, errNewReq
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		httpReq.Header.Set("x-goog-api-key", apiKey)
	}
	applyGeminiHeaders(httpReq, auth, opts.Headers)

	var authID, authLabel, authType, authValue string
	if auth != nil {
		authID = auth.ID
		authLabel = auth.Label
		authType, authValue = auth.AccountInfo()
	}
	helps.RecordAPIRequest(ctx, e.cfg, helps.UpstreamRequestLog{
		URL:       url,
		Method:    http.MethodPost,
		Headers:   httpReq.Header.Clone(),
		Body:      body,
		Provider:  e.Identifier(),
		AuthID:    authID,
		AuthLabel: authLabel,
		AuthType:  authType,
		AuthValue: authValue,
	})

	httpClient := helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, 0)
	httpClient = reporter.TrackHTTPClient(httpClient)
	cliproxyexecutor.MarkUpstreamAttempt(ctx)
	httpResp, errDo := httpClient.Do(httpReq)
	if errDo != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, errDo)
		return resp, errDo
	}
	defer func() {
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("gemini executor: close %s response body error: %v", logLabel, errClose)
		}
	}()
	helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		// Read errors are tolerated here: the HTTP status carries the retry/cooldown
		// signal, so it must survive a truncated error body.
		data, errRead := io.ReadAll(httpResp.Body)
		helps.AppendAPIResponseChunk(ctx, e.cfg, data)
		if errRead != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, errRead)
		}
		helps.LogWithRequestID(ctx).Debugf("%s request error, error status: %d, error message: %s", logLabel, httpResp.StatusCode, helps.SummarizeErrorBody(httpResp.Header.Get("Content-Type"), data))
		return resp, newGeminiStatusErr(httpResp.StatusCode, httpResp.Header, data)
	}

	data, errRead := io.ReadAll(httpResp.Body)
	helps.AppendAPIResponseChunk(ctx, e.cfg, data)
	if errRead != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, errRead)
		return resp, errRead
	}

	reporter.ObserveResponseModel(data)
	reporter.Publish(ctx, parseUsage(data))
	resp = cliproxyexecutor.Response{Payload: data, Headers: httpResp.Header.Clone()}
	reporter.EnsurePublished(ctx)
	return resp, nil
}

// Refresh refreshes the authentication credentials (no-op for Gemini API key).
func (e *GeminiExecutor) Refresh(ctx context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	if refreshed, handled, err := helps.RefreshAuthViaHome(ctx, e.cfg, auth); handled {
		return refreshed, err
	}
	return auth, nil
}

func geminiAPIKey(a *cliproxyauth.Auth) string {
	if a == nil {
		return ""
	}
	if a.Attributes != nil {
		if v := a.Attributes["api_key"]; v != "" {
			return v
		}
	}
	return ""
}

func resolveGeminiBaseURL(auth *cliproxyauth.Auth) string {
	base := glEndpoint
	if auth != nil && auth.Attributes != nil {
		if custom := strings.TrimSpace(auth.Attributes["base_url"]); custom != "" {
			base = strings.TrimRight(custom, "/")
		}
	}
	if base == "" {
		return glEndpoint
	}
	return base
}

func (e *GeminiExecutor) resolveGeminiConfig(auth *cliproxyauth.Auth) *config.GeminiKey {
	if auth == nil || e.cfg == nil {
		return nil
	}
	var attrKey, attrBase string
	if auth.Attributes != nil {
		attrKey = strings.TrimSpace(auth.Attributes["api_key"])
		attrBase = strings.TrimSpace(auth.Attributes["base_url"])
	}
	for i := range e.cfg.GeminiKey {
		entry := &e.cfg.GeminiKey[i]
		cfgKey := strings.TrimSpace(entry.APIKey)
		cfgBase := strings.TrimSpace(entry.BaseURL)
		if attrKey != "" && attrBase != "" {
			if strings.EqualFold(cfgKey, attrKey) && strings.EqualFold(cfgBase, attrBase) {
				return entry
			}
			continue
		}
		if attrKey != "" && strings.EqualFold(cfgKey, attrKey) {
			if cfgBase == "" || strings.EqualFold(cfgBase, attrBase) {
				return entry
			}
		}
		if attrKey == "" && attrBase != "" && strings.EqualFold(cfgBase, attrBase) {
			return entry
		}
	}
	if attrKey != "" {
		for i := range e.cfg.GeminiKey {
			entry := &e.cfg.GeminiKey[i]
			if strings.EqualFold(strings.TrimSpace(entry.APIKey), attrKey) {
				return entry
			}
		}
	}
	return nil
}

func shouldExecuteNativeInteractions(auth *cliproxyauth.Auth, opts cliproxyexecutor.Options) bool {
	return nativeInteractionsSourceFormat(opts.SourceFormat) && isNativeInteractionsAuth(auth)
}

func nativeInteractionsSourceFormat(format sdktranslator.Format) bool {
	switch format {
	case sdktranslator.FormatInteractions, sdktranslator.FormatOpenAI, sdktranslator.FormatOpenAIResponse, sdktranslator.FormatClaude, sdktranslator.FormatGemini:
		return true
	default:
		return false
	}
}

// sanitizeGeminiInteractionsUnsupportedInputIDs aligns input step IDs with the
// official Gemini Interactions API schema:
// - `function_call` (FunctionCallStep) requires `id` and rejects `call_id`
// - `function_result` (FunctionResultStep) requires `call_id` and rejects `id`
// - other steps and content parts do not support `id`
func sanitizeGeminiInteractionsUnsupportedInputIDs(body []byte) []byte {
	return helps.SanitizeGeminiInteractionsUnsupportedInputIDs(body, false)
}

func sanitizeGeminiInteractionsUnsupportedInputIDsDoc(auth *cliproxyauth.Auth, doc *ojson.Doc) bool {
	return helps.SanitizeGeminiInteractionsUnsupportedInputIDsDoc(doc, allowVertexThoughtSignatures(auth))
}

func allowVertexThoughtSignatures(auth *cliproxyauth.Auth) bool {
	if auth == nil {
		return false
	}
	if auth.Attributes != nil {
		if v := strings.TrimSpace(auth.Attributes["allow_vertex_signatures"]); v != "" {
			return strings.EqualFold(v, "true") || v == "1"
		}
	}
	if auth.Metadata != nil {
		if v, ok := auth.Metadata["allow_vertex_signatures"].(bool); ok {
			return v
		}
	}
	return false
}

func sanitizeGeminiThoughtSignaturesDoc(auth *cliproxyauth.Auth, doc *ojson.Doc, contentsPath string) {
	sanitizeGeminiThoughtSignaturesDocContext(context.Background(), auth, doc, contentsPath)
}

func sanitizeGeminiThoughtSignaturesDocContext(ctx context.Context, auth *cliproxyauth.Auth, doc *ojson.Doc, contentsPath string) {
	if allowVertexThoughtSignatures(auth) {
		internalsignature.SanitizeGeminiRequestThoughtSignaturesDocContext(ctx, doc, contentsPath)
		return
	}
	internalsignature.SanitizeNonVertexGeminiRequestThoughtSignaturesDocContext(ctx, doc, contentsPath)
}

func translateGeminiInteractionsRequestBody(ctx context.Context, cfg *config.Config, model string, payload []byte, opts cliproxyexecutor.Options, stream, isCompat bool) ([]byte, error) {
	return helps.TranslateGeminiInteractionsRequestBody(ctx, cfg, model, payload, opts, stream, isCompat)
}

// translateGeminiInteractionsRequestPair translates the working payload and the
// payload-config baseline. Identical inputs are translated once, including plugin
// hooks. The baseline is captured before model and thinking mutations, and the
// working buffer is a separate copy so those mutations cannot change it. Distinct
// inputs keep the existing order: working payload first, then the payload-config
// source.
func translateGeminiInteractionsRequestPair(ctx context.Context, cfg *config.Config, model string, payload []byte, opts cliproxyexecutor.Options, stream, isCompat bool) (original, working []byte, err error) {
	return helps.TranslateGeminiInteractionsRequestPair(ctx, cfg, model, payload, opts, stream, isCompat)
}

func geminiInteractionsPayloadConfigSource(ctx context.Context, cfg *config.Config, model string, payload []byte, opts cliproxyexecutor.Options, stream, isCompat bool) ([]byte, error) {
	return helps.TranslateGeminiInteractionsRequestBody(ctx, cfg, model, geminiInteractionsPayloadConfigInput(opts, payload), opts, stream, isCompat)
}

func geminiInteractionsPayloadConfigInput(opts cliproxyexecutor.Options, payload []byte) []byte {
	if len(opts.OriginalRequest) == 0 {
		return payload
	}
	return opts.OriginalRequest
}

// geminiInteractionsSameByteSlice reports whether both slices describe the same
// bytes of the same backing array. It compares identity rather than content so
// the check stays constant time on large payloads.
func geminiInteractionsSameByteSlice(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	if len(a) == 0 {
		return true
	}
	return &a[0] == &b[0]
}

func isNativeInteractionsAuth(auth *cliproxyauth.Auth) bool {
	if auth == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(auth.Provider), "gemini-interactions")
}

func applyGeminiInteractionsThinking(body []byte, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) ([]byte, error) {
	return helps.ApplyGeminiInteractionsThinking(body, req, opts)
}

func applyGeminiInteractionsThinkingDoc(doc *ojson.Doc, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) error {
	return applyGeminiInteractionsThinkingDocContext(context.Background(), doc, req, opts)
}

func applyGeminiInteractionsThinkingDocContext(ctx context.Context, doc *ojson.Doc, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) error {
	return helps.ApplyGeminiInteractionsThinkingDocContext(ctx, doc, req, opts)
}

func applyGeminiInteractionsRevisionHeader(req *http.Request) {
	helps.ApplyGeminiInteractionsRevisionHeader(req)
}

func applyGeminiInteractionsRequestHeaders(req *http.Request, headers http.Header) {
	helps.ApplyGeminiInteractionsRequestHeaders(req, headers)
}

func geminiInteractionsSSEPayload(frame []byte) []byte {
	return helps.GeminiInteractionsSSEPayload(frame)
}

func geminiInteractionsSSEDone(frame []byte) bool {
	return helps.GeminiInteractionsSSEDone(frame)
}

func geminiAuthLogFields(auth *cliproxyauth.Auth) (string, string, string, string) {
	if auth == nil {
		return "", "", "", ""
	}
	authType, authValue := auth.AccountInfo()
	return auth.ID, auth.Label, authType, authValue
}

func applyGeminiHeaders(req *http.Request, auth *cliproxyauth.Auth, clientHeaders ...http.Header) {
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	util.ApplyCustomHeadersFromAttrs(req, attrs, clientHeaders...)
}

func capGeminiMaxOutputTokens(body []byte, modelName string) []byte {
	doc := ojson.NewDoc(body)
	if !capGeminiMaxOutputTokensDoc(doc, modelName) {
		return body
	}
	return doc.Bytes()
}

func capGeminiMaxOutputTokensDoc(doc *ojson.Doc, modelName string) bool {
	if doc == nil {
		return false
	}
	maxOut := doc.Get("generationConfig.maxOutputTokens")
	if !maxOut.Exists() || maxOut.Type != ojson.Number {
		return false
	}
	modelInfo := registry.LookupModelInfo(modelName, "gemini")
	if modelInfo == nil {
		return false
	}
	limit := modelInfo.OutputTokenLimit
	if limit <= 0 {
		limit = modelInfo.MaxCompletionTokens
	}
	if limit <= 0 || maxOut.Num <= float64(limit) {
		return false
	}
	return doc.Set("generationConfig.maxOutputTokens", limit) == nil
}

func fixGeminiImageAspectRatio(modelName string, rawJSON []byte) []byte {
	if modelName != "gemini-2.5-flash-image-preview" {
		return rawJSON
	}
	doc := ojson.NewDoc(rawJSON)
	if !fixGeminiImageAspectRatioDoc(modelName, doc) {
		return rawJSON
	}
	return doc.Bytes()
}

func fixGeminiImageAspectRatioDoc(modelName string, doc *ojson.Doc) bool {
	if doc == nil || modelName != "gemini-2.5-flash-image-preview" {
		return false
	}
	aspectRatioResult := doc.Get("generationConfig.imageConfig.aspectRatio")
	if !aspectRatioResult.Exists() {
		return false
	}
	contents := doc.Get("contents")
	contentArray := contents.Array()
	if len(contentArray) > 0 {
		hasInlineData := false
	loopContent:
		for i := 0; i < len(contentArray); i++ {
			parts := contentArray[i].Get("parts").Array()
			for j := 0; j < len(parts); j++ {
				if parts[j].Get("inlineData").Exists() {
					hasInlineData = true
					break loopContent
				}
			}
		}

		if !hasInlineData {
			emptyImageBase64ed, _ := util.CreateWhiteImageBase64(aspectRatioResult.String())
			emptyImagePart, _ := ojson.SetBytes([]byte(`{"inlineData":{"mime_type":"image/png","data":""}}`), "inlineData.data", emptyImageBase64ed)
			parts := contentArray[0].Get("parts").Array()
			rawParts := make([][]byte, 0, len(parts)+2)
			rawParts = append(rawParts, []byte(`{"text": "Based on the following requirements, create an image within the uploaded picture. The new content *MUST* completely cover the entire area of the original picture, maintaining its exact proportions, and *NO* blank areas should appear."}`))
			rawParts = append(rawParts, emptyImagePart)
			for j := 0; j < len(parts); j++ {
				rawParts = append(rawParts, []byte(parts[j].Raw))
			}

			_ = doc.SetRawBytes("contents.0.parts", helps.JoinRawJSONArray(rawParts))
			_ = doc.SetRawBytes("generationConfig.responseModalities", []byte(`["IMAGE", "TEXT"]`))
		}
	}
	_ = doc.Delete("generationConfig.imageConfig")
	return true
}

func newGeminiStatusErr(statusCode int, headers http.Header, body []byte) statusErr {
	return statusErr{
		code:       statusCode,
		msg:        string(body),
		retryAfter: helps.ParseGoogleRetryAfter(statusCode, headers, body, time.Now()),
	}
}

// SupportsApplyPatch reports the actual executor contract, independent of its provider name.
func (e *GeminiExecutor) SupportsApplyPatch() bool { return e != nil }

// SupportsGeminiNativeAction reports that this executor dispatches native Gemini
// embedding and Decisions actions. Vertex overrides this to false.
func (e *GeminiExecutor) SupportsGeminiNativeAction() bool { return e != nil }
