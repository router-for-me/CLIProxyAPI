package executor

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/codexvideo"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

type codexCompactionSummaryContextKey struct{}

type codexCompactionSummaryState struct {
	provider       string
	baseModel      string
	compactionOpts cliproxyexecutor.Options
	decision       cliproxyexecutor.CompactionHookResponse
}

func withCodexCompactionSummary(ctx context.Context, provider, baseModel string, compactionOpts cliproxyexecutor.Options, decision cliproxyexecutor.CompactionHookResponse) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	decisionCopy := decision
	decisionCopy.Headers = decision.Headers.Clone()
	return context.WithValue(ctx, codexCompactionSummaryContextKey{}, &codexCompactionSummaryState{
		provider:       provider,
		baseModel:      baseModel,
		compactionOpts: compactionOpts,
		decision:       decisionCopy,
	})
}

func withoutCodexCompactionSummary(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, codexCompactionSummaryContextKey{}, (*codexCompactionSummaryState)(nil))
}

func codexCompactionSummaryStateFromContext(ctx context.Context) *codexCompactionSummaryState {
	if ctx == nil {
		return nil
	}
	state, _ := ctx.Value(codexCompactionSummaryContextKey{}).(*codexCompactionSummaryState)
	return state
}

func codexCompactionSummaryFromContext(ctx context.Context) bool {
	return codexCompactionSummaryStateFromContext(ctx) != nil
}

func rejectSyntheticCompactionPreviousResponseID(ctx context.Context, payload []byte) error {
	prevID := strings.TrimSpace(ojson.GetBytesNoCopy(payload, "previous_response_id").String())
	if !helps.RecognizedResponsesCompactionResponseID(prevID) {
		return nil
	}
	if cliproxyexecutor.DownstreamWebsocket(ctx) {
		return &cliproxyexecutor.UpstreamWebsocketTurnError{
			FullContextRequired: true,
			EventID:             strings.Clone(strings.TrimSpace(ojson.GetBytesNoCopy(payload, "event_id").String())),
		}
	}
	return statusErr{
		code: http.StatusBadRequest,
		msg:  "previous_response_id references a local compaction response; resend full conversation input without previous_response_id",
	}
}

func validateCodexLocalCompactionSource(ctx context.Context, payload []byte) error {
	prevID := strings.TrimSpace(ojson.GetBytesNoCopy(payload, "previous_response_id").String())
	reqType := strings.TrimSpace(ojson.GetBytesNoCopy(payload, "type").String())
	if prevID != "" || reqType == "response.append" {
		if cliproxyexecutor.DownstreamWebsocket(ctx) {
			return &cliproxyexecutor.UpstreamWebsocketTurnError{
				FullContextRequired: true,
				EventID:             strings.Clone(strings.TrimSpace(ojson.GetBytesNoCopy(payload, "event_id").String())),
			}
		}
		return statusErr{
			code: http.StatusBadRequest,
			msg:  "local summary compaction requires full conversation input without previous_response_id",
		}
	}
	if !helps.HasResponsesCompactionConversationInput(payload) {
		return statusErr{
			code: http.StatusBadRequest,
			msg:  "local summary compaction requires non-empty conversation input",
		}
	}
	return nil
}

func (e *CodexExecutor) expandCodexResponsesCompaction(ctx context.Context, auth *cliproxyauth.Auth, req *cliproxyexecutor.Request, opts *cliproxyexecutor.Options, baseModel string) (bool, error) {
	if req == nil || opts == nil {
		return false, nil
	}
	isCompat := e.resolveCodexModelIsCompat(auth, *req, baseModel)
	if isCompat && opts.SourceFormat == sdktranslator.FormatOpenAIResponse && opts.Alt != "responses/compact" {
		return true, helps.ExpandResponsesCompactionCapsulesWithContext(ctx, req, opts, e.Identifier())
	}
	return isCompat, helps.ExpandRecognizedResponsesCompactionCapsulesWithContext(ctx, req, opts, e.Identifier())
}

func (e *CodexExecutor) shouldCompactCompatResponsesTrigger(isCompat bool, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) bool {
	return isCompat && opts.SourceFormat == sdktranslator.FormatOpenAIResponse && opts.Alt != "responses/compact" && helps.HasResponsesCompactionTriggerRequest(req, opts)
}

func (e *CodexExecutor) Execute(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (resp cliproxyexecutor.Response, err error) {
	ctx = e.withCodexExtraUserAgents(ctx)
	if codexvideo.File(ctx) == nil {
		return e.executeTurn(ctx, auth, req, opts, nil)
	}
	// Bind upload, viewing and inference to this exact OAuth selection. In
	// particular, never forward a video to a configured OpenAI-compatible URL.
	if !cliproxyauth.SupportsCodexVideo(ctx, auth, opts.Headers) || opts.SourceFormat != sdktranslator.FormatOpenAIResponse {
		return resp, codexvideo.ErrUnsupported
	}
	token, _ := codexCredsForRequest(ctx, auth, opts.Headers)
	account, _ := auth.Metadata["account_id"].(string)
	if strings.TrimSpace(token) == "" || strings.TrimSpace(account) == "" {
		return resp, codexvideo.ErrUnsupported
	}
	remote := codexvideo.Remote{Client: helps.NewUtlsHTTPClient(ctx, e.cfg, auth, 0), Token: token, AccountID: account}
	payload, err := codexvideo.Run(ctx, req.Payload, remote, func(body []byte, video *codexvideo.Turn) ([]byte, error) {
		req.Payload, opts.OriginalRequest = body, body
		turn, errTurn := e.executeTurn(ctx, auth, req, opts, video)
		resp = turn
		return turn.Payload, errTurn
	})
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	resp.Payload = payload
	return resp, nil
}

func (e *CodexExecutor) executeTurn(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, video *codexvideo.Turn) (resp cliproxyexecutor.Response, err error) {
	ctx = helps.EnsureSessionContext(ctx, opts, req.Payload)
	ctx = helps.WithCodexCommentaryPolicy(ctx, e.cfg)
	if opts.Alt == "responses/compact" {
		return e.executeCompact(ctx, auth, req, opts)
	}
	if isCodexOpenAIImageRequest(opts) {
		if errExpand := helps.ExpandRecognizedResponsesCompactionCapsulesWithContext(ctx, &req, &opts, e.Identifier()); errExpand != nil {
			return resp, compactionExpandError(errExpand)
		}
		return e.executeOpenAIImage(ctx, auth, req, opts)
	}
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	isCompat, errExpand := e.expandCodexResponsesCompaction(ctx, auth, &req, &opts, baseModel)
	if errExpand != nil {
		return resp, compactionExpandError(errExpand)
	}
	if !codexCompactionSummaryFromContext(ctx) && e.shouldCompactCompatResponsesTrigger(isCompat, req, opts) {
		return e.executeCodexResponsesCompaction(ctx, auth, req, opts)
	}
	if errPrev := rejectSyntheticCompactionPreviousResponseID(ctx, req.Payload); errPrev != nil {
		return resp, errPrev
	}

	apiKey, baseURL := codexCredsForRequest(ctx, auth, opts.Headers)
	if errSIWC := ensureCodexSIWCCredentialsForRequest(ctx, auth, apiKey, opts.Headers); errSIWC != nil {
		return resp, errSIWC
	}
	if baseURL == "" {
		baseURL = "https://chatgpt.com/backend-api/codex"
	}

	reporter := helps.NewExecutorUsageReporter(ctx, e, baseModel, auth)
	defer reporter.TrackFailure(ctx, &err)

	from := opts.SourceFormat
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	to := sdktranslator.FromString("codex")
	originalPayload := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalPayload = opts.OriginalRequest
	}
	useSIWC := codexUseSIWCForRequest(ctx, auth, opts.Headers)
	isCompactionSummary := codexCompactionSummaryFromContext(ctx)
	translateOriginal, useDocForOriginalTools := prepareCodexOriginalPayloadMode(e.cfg, e.Identifier(), baseModel, to.String(), originalPayload, req.Payload, req, opts, auth, !useSIWC && video == nil && !isCompactionSummary)
	var translateOriginalPayload []byte
	if translateOriginal {
		translateOriginalPayload = originalPayload
	}
	targetModel := resolveResponsesSignatureTargetModel(baseModel, req, opts)
	originalTranslated, doc, inputItems, updatesChanged, err := translateCodexRequestPairDocWithUpdateIntentContext(ctx, from, to, targetModel, translateOriginalPayload, req.Payload, false, isCompat)
	if err != nil {
		return resp, err
	}
	if translateOriginal {
		originalTranslated = helps.SetStringIfDifferent(originalTranslated, "model", baseModel)
	}
	if shouldPreserveFullCodexOpenAIInclude(ctx, auth, baseURL, opts.Headers) {
		if translateOriginal {
			originalTranslated = helps.PreserveCodexOpenAIResponsesInclude(originalTranslated, originalPayload, from)
		}
		helps.PreserveCodexOpenAIResponsesIncludeDoc(doc, req.Payload, from)
	}
	if shouldNormalizeCodexInputAudioToDataURL(ctx, auth, baseURL, opts.Headers) {
		if translateOriginal {
			originalTranslated = helps.NormalizeCodexInputAudio(originalTranslated)
		}
		inputItems, _ = helps.NormalizeCodexInputAudioDocWithItems(doc, inputItems)
	}
	normalizeCodexOutputBudgetDoc(doc)
	helps.SetStringIfDifferentDoc(doc, "model", baseModel)

	persistent, inputItems, err := helps.ApplyCodexRequestThinkingDocWithItemsContext(ctx, doc, inputItems, req, opts, to, codexTargetsChatGPTBackend(ctx, auth, baseURL, opts.Headers), updatesChanged)
	if err != nil {
		return resp, err
	}

	var originalDoc *ojson.Doc
	if useDocForOriginalTools {
		originalDoc = doc
	}
	ctx = helps.WithPayloadFinalizer(ctx, helps.NewPayloadFinalizerWithOriginalDoc(e.cfg, e.Identifier(), baseModel, to.String(), "", originalTranslated, originalDoc, req, opts, auth))
	helps.SetStringIfDifferentDoc(doc, "model", baseModel)
	helps.SetBoolIfDifferentDoc(doc, "stream", true)
	_ = doc.Delete("previous_response_id")
	normalizeCodexHTTPOptionsDoc(doc, false)
	instructionsResult := ojson.GetBytesNoCopy(req.Payload, "instructions")
	hasExplicitInstructions := instructionsResult.Exists() && strings.TrimSpace(instructionsResult.String()) != ""
	if !isCompactionSummary {
		inputItems, _ = ensureWebSearchToolForHistoryDocWithItems(doc, inputItems, opts.Headers)
	}
	if !useSIWC {
		normalizeCodexInstructionsDoc(doc, helps.IsNativeCodexRequest(req.Payload, opts))
		if video == nil && !isCompactionSummary && helps.ResolveCodexDisableImageGenerationMode(e.cfg, auth) == config.DisableImageGenerationOff {
			checkModel := req.Model
			if strings.TrimSpace(checkModel) == "" {
				checkModel = baseModel
			}
			ensureImageGenerationToolDocWithItems(doc, inputItems, checkModel, auth, opts.Headers)
			if !codexAuthUsesAPIKey(auth) {
				inputItems, _ = normalizeCodexImageGenerationToolsDocWithItems(doc, inputItems)
			}
		}
	} else {
		inputItems, _ = applyCodexSIWCRequestBodyRulesDocWithItems(doc, inputItems, hasExplicitInstructions, cliproxyexecutor.Options{KeepTopLevelEffort: thinking.HasThinkingSuffix(req.Model)})
	}
	if video == nil {
		normalizeCodexParallelToolCallsDoc(doc, opts.Headers)
	}
	helps.NormalizeCodexToolSchemasDoc(doc)
	inputItems, optimizeMultiAgentV2 := helps.OptimizeCodexMultiAgentV2RequestForAuthDocWithItems(doc, inputItems, ctx, opts.Headers, e.cfg, auth, isCompat)
	replayScope, replayChanged, errReplay := applyCodexReasoningReplayCacheRequiredDocWithItems(ctx, from, req, opts, doc, inputItems)
	if errReplay != nil {
		return resp, errReplay
	}
	if replayChanged {
		inputItems = nil
	}
	replayScope.persistent = persistent
	inputItems, _ = sanitizeOpenAIResponsesReasoningEncryptedContentWithCompatModelAndBaseURLItemsDocWithItems(ctx, "codex executor", doc, inputItems, isCompat, targetModel, baseURL)

	sessionInstructions, errSession := helps.PrepareCodexSessionInstructions(ctx, doc, req, opts, nil, nil, isCompactionSummary)
	if errSession != nil {
		return resp, errSession
	}
	if !isCompactionSummary {
		if err = persistent.Apply(ctx, doc, req, opts, false); err != nil {
			return resp, err
		}
	}
	// Developer messages can shift the indices used for input ID normalization.
	if sessionInstructions.Managed() || persistent != nil {
		inputItems = nil
	}
	url := strings.TrimSuffix(baseURL, "/") + "/responses"
	httpReq, err := e.prepareCodexHTTPRequestDocWithInputItems(ctx, from, url, req, doc, inputItems, auth, opts.Headers)
	if err != nil {
		return resp, err
	}
	if errFinal := sessionInstructions.CheckFinalDoc(doc); errFinal != nil {
		return resp, errFinal
	}
	if helps.PayloadFinalizerMutated(ctx) {
		inputItems = nil
	}
	upstreamModel := strings.Clone(strings.TrimSpace(doc.Get("model").String()))
	if upstreamModel != "" && upstreamModel != baseModel {
		reporter.SetUpstreamModel(upstreamModel)
	}
	reporter.SetTranslatedCodexRequestMetadataDoc(doc, inputItems, to.String())
	serviceTier := codexRoutingServiceTierDoc(doc)
	prepareHeaders := func(request *http.Request) {
		applyCodexHeaders(request, auth, apiKey, true, e.cfg, opts.Headers)
		applyCodexRoutingHintWithServiceTier(ctx, request.Header, auth, upstreamModel, serviceTier, opts.Headers)
		applyCodexModelHeaders(ctx, auth, request.Header, upstreamModel, nil)
		alignCodexContentEncoding(request)
	}
	prepareHeaders(httpReq)
	if errValidate := helps.ValidateCodexHostedImageGenerationDocWithItems(doc, inputItems, httpReq.Header, e.cfg, !useSIWC && !codexAuthUsesAPIKey(auth)); errValidate != nil {
		return resp, errValidate
	}
	var authID, authLabel, authType, authValue string
	if auth != nil {
		authID = auth.ID
		authLabel = auth.Label
		authType, authValue = auth.AccountInfo()
	}
	logReq := helps.UpstreamRequestLog{
		URL:       url,
		Method:    http.MethodPost,
		Headers:   httpReq.Header.Clone(),
		Provider:  e.Identifier(),
		AuthID:    authID,
		AuthLabel: authLabel,
		AuthType:  authType,
		AuthValue: authValue,
	}
	if video != nil {
		// Custom auth headers and model overrides must not move frames to another account.
		account, _ := auth.Metadata["account_id"].(string)
		if httpReq.Host != "chatgpt.com" || httpReq.Header.Get("Authorization") != "Bearer "+strings.TrimSpace(apiKey) ||
			httpReq.Header.Get("ChatGPT-Account-ID") != strings.TrimSpace(account) {
			return resp, codexvideo.ErrUnsupported
		}
		if errAccess := codexRequestBinding(httpReq).validate(ctx, httpReq.Header, nil); errAccess != nil {
			return resp, errAccess
		}
		if errPrepare := video.Prepare(ctx, doc); errPrepare != nil {
			return resp, errPrepare
		}
		// The uncompressed retry clones the verified headers. Do not reapply overrides.
		prepareHeaders = nil
	} else if !sessionInstructions.Managed() && doc != nil && doc.Len() > 0 {
		logReq.BodyWriter = doc
		logReq.BodyLen = doc.Len()
	}
	helps.RecordAPIRequest(ctx, e.cfg, logReq)

	var modelOnlyNonStream sdktranslator.ResponseNonStreamTransform
	if from == sdktranslator.FormatOpenAIResponse && responseFormat == from {
		modelOnlyNonStream = sdktranslator.Default().ModelOnlyNonStream(to, responseFormat)
	}
	var imageModel string
	var imageDetails *usage.ImageDetails
	if modelOnlyNonStream != nil {
		imageModel = codexImageGenerationToolModelDoc(doc)
		imageDetails = helps.ParseRequestImageDetailsDoc(doc)
	}
	inputItems = nil

	httpClient := helps.NewUtlsHTTPClient(ctx, e.cfg, auth, 0)
	httpClient = reporter.TrackHTTPClient(httpClient)
	if video != nil {
		httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	httpResp, err := doCodexRequestWithDoc(httpClient, httpReq, doc, prepareHeaders, nil)
	if modelOnlyNonStream != nil {
		doc = nil
	}
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return resp, err
	}
	defer func() {
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("codex executor: close response body error: %v", errClose)
		}
	}()
	helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		b, errRead := readCodexResponseBody(ctx, httpResp)
		helps.AppendAPIResponseChunk(ctx, e.cfg, b)
		if errRead != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, errRead)
		}
		if errClearReplay := clearCodexReasoningReplayOnInvalidSignature(ctx, replayScope, httpResp.StatusCode, b); errClearReplay != nil {
			return resp, errClearReplay
		}
		helps.LogWithRequestID(ctx).Debugf("request error, error status: %d, error message: %s", httpResp.StatusCode, helps.SummarizeErrorBody(httpResp.Header.Get("Content-Type"), b))
		err = newCodexStatusErrWithHeadersAndCooling(httpResp.StatusCode, httpResp.Header, b, e.modelLevelCooling())
		return resp, err
	}
	data, errRead := io.ReadAll(httpResp.Body)

	events := helps.NewCodexResponseScanner(ctx, bytes.NewReader(data), len(data)+1, nil)
	outputItemsByIndex := make(map[int64][]byte)
	var outputItemsFallback [][]byte
	sawOutputDelta := false
	for events.Scan() {
		line := sanitizeCodexSSELine(events.Bytes())
		helps.AppendAPIResponseChunk(ctx, e.cfg, line)
		if !bytes.HasPrefix(line, dataTag) {
			continue
		}

		eventData := bytes.TrimSpace(line[5:])
		eventData = helps.RestoreCodexMultiAgentV2Response(eventData, optimizeMultiAgentV2)
		reporter.ObserveResponseModel(eventData)
		eventType := ojson.GetBytesNoCopy(eventData, "type").String()

		if helps.HasMeaningfulCodexOutputDelta(eventData) {
			sawOutputDelta = true
		}

		if streamErr, terminalBody, ok := codexTerminalFailureErrWithCooling(eventData, e.modelLevelCooling()); ok {
			if errClearReplay := clearCodexReasoningReplayOnInvalidSignature(ctx, replayScope, streamErr.StatusCode(), terminalBody); errClearReplay != nil {
				if detail, hasDetail := helps.ParseCodexUsageWithOutputItems(eventData, outputItemsByIndex, outputItemsFallback); hasDetail {
					reporter.PublishFailureWithDetail(ctx, detail, errClearReplay)
				}
				return resp, errClearReplay
			}
			err = streamErr
			if detail, hasDetail := helps.ParseCodexUsageWithOutputItems(eventData, outputItemsByIndex, outputItemsFallback); hasDetail {
				reporter.PublishFailureWithDetail(ctx, detail, err)
			}
			return resp, err
		}

		if eventType == "response.output_item.done" {
			itemResult := ojson.GetBytesNoCopy(eventData, "item")
			if !itemResult.Exists() || itemResult.Type != ojson.JSON {
				continue
			}
			outputIndexResult := ojson.GetBytesNoCopy(eventData, "output_index")
			if outputIndexResult.Exists() {
				outputItemsByIndex[outputIndexResult.Int()] = []byte(itemResult.Raw)
			} else {
				outputItemsFallback = append(outputItemsFallback, []byte(itemResult.Raw))
			}
			continue
		}

		if eventType != "response.completed" && eventType != "response.incomplete" {
			continue
		}

		if helps.IsCodexTerminalEmptyIncomplete(eventData, len(outputItemsByIndex)+len(outputItemsFallback), sawOutputDelta) {
			err = newCodexEmptyIncompleteStreamError()
			if detail, hasDetail := helps.ParseCodexUsageWithOutputItems(eventData, outputItemsByIndex, outputItemsFallback); hasDetail {
				reporter.PublishFailureWithDetail(ctx, detail, err)
			}
			return resp, err
		}

		completedData := patchCodexCompletedOutput(eventData, outputItemsByIndex, outputItemsFallback)
		if eventType == "response.completed" {
			cacheCodexReasoningReplayFromCompleted(replayScope, completedData)
		}

		var body []byte
		if modelOnlyNonStream == nil {
			body = docBytes(doc)
		}
		doc = nil
		publishImageUsage := func() {
			if modelOnlyNonStream == nil {
				publishCodexImageToolUsageWithOutputItems(ctx, reporter, body, completedData, outputItemsByIndex, outputItemsFallback)
				return
			}
			if imgDetail, okImg := helps.ParseCodexImageToolUsageWithOutputItems(nil, completedData, outputItemsByIndex, outputItemsFallback); okImg {
				imgDetail.RequestedImageDetails = imageDetails
				reporter.EnsurePublished(ctx)
				reporter.PublishAdditionalModel(ctx, imageModel, imgDetail)
			}
		}
		var param any
		var out []byte
		if modelOnlyNonStream != nil {
			out = modelOnlyNonStream(ctx, req.Model, nil, nil, completedData, &param)
		} else {
			out = sdktranslator.TranslateNonStream(ctx, to, responseFormat, req.Model, originalPayload, body, completedData, &param)
		}
		if helps.ApplyPatchTranslationError(param) != nil || len(out) == 0 {
			return cliproxyexecutor.Response{}, statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage}
		}
		detail, hasDetail := helps.ParseCodexUsageWithOutputItems(completedData, outputItemsByIndex, outputItemsFallback)
		if responseFormat == sdktranslator.FormatOpenAIResponse {
			out = helps.EnsureResponsesUsageDetails(out)
		}
		if summaryState := codexCompactionSummaryStateFromContext(ctx); summaryState != nil {
			if eventType == "response.incomplete" {
				err = statusErr{code: http.StatusBadGateway, msg: "compaction summary response status is \"incomplete\", want \"completed\""}
				if hasDetail {
					reporter.PublishFailureWithDetail(ctx, detail, err)
				} else {
					reporter.PublishFailure(ctx, err)
				}
				return cliproxyexecutor.Response{}, err
			}
			compactedPayload, errBuild := helps.BuildResponsesCompactionResponseFromSummaryWithHooks(withoutCodexCompactionSummary(ctx), summaryState.provider, req.Model, summaryState.baseModel, summaryState.compactionOpts, summaryState.decision, out)
			if errBuild != nil {
				err = statusErr{code: http.StatusBadGateway, msg: errBuild.Error(), requestScoped: true, requestStop: true}
				if hasDetail {
					reporter.PublishFailureWithDetail(ctx, detail, err)
				} else {
					reporter.PublishFailure(ctx, err)
				}
				return cliproxyexecutor.Response{}, err
			}
			if hasDetail {
				reporter.Publish(ctx, detail)
			} else {
				reporter.EnsurePublished(ctx)
			}
			publishImageUsage()
			resp = cliproxyexecutor.Response{
				Payload: compactedPayload,
				Headers: helps.MergeCompactionHeaders(httpResp.Header.Clone(), summaryState.decision.Headers),
			}
			return resp, nil
		}
		if hasDetail {
			reporter.Publish(ctx, detail)
		}
		publishImageUsage()
		resp = cliproxyexecutor.Response{Payload: out, Incomplete: eventType == "response.incomplete", Headers: httpResp.Header.Clone()}
		return resp, nil
	}
	if errRead != nil {
		if errCtx := ctx.Err(); errCtx != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, errCtx)
			err = errCtx
			return resp, err
		}
		helps.RecordAPIResponseError(ctx, e.cfg, errRead)
	}
	err = newCodexIncompleteStreamError()
	return resp, err
}

func (e *CodexExecutor) executeCodexResponsesCompaction(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	var resp cliproxyexecutor.Response
	sourcePayload := helps.ResponsesCompactionSourcePayload(req, opts)
	if errValidate := validateCodexLocalCompactionSource(ctx, sourcePayload); errValidate != nil {
		return resp, errValidate
	}
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	decision := helps.EvaluatePluginCompaction(ctx, e.Identifier(), req, opts, baseModel, sourcePayload)
	if errReject := helps.PluginCompactionRejectionError(decision); errReject != nil {
		return resp, errReject
	}
	if helps.PluginCompactionHasTakeover(decision) {
		return helps.BuildPluginCompactionResponse(ctx, nil, auth, e.Identifier(), req, opts, baseModel, decision)
	}

	summaryPayload, errPrep := helps.PreparePluginOrDefaultCompactionSummaryPayload(sourcePayload, baseModel, decision, false)
	if errPrep != nil {
		return resp, statusErr{code: http.StatusBadRequest, msg: errPrep.Error()}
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

	return e.Execute(withCodexCompactionSummary(ctx, e.Identifier(), baseModel, opts, decision), auth, summaryReq, summaryOpts)
}

func (e *CodexExecutor) executeCodexResponsesCompactionStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	cliproxyexecutor.MarkLocalWebsocketTurn(ctx)
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	summaryResp, errSummary := e.executeCodexResponsesCompaction(ctx, auth, req, opts)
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

func (e *CodexExecutor) executeCompact(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (resp cliproxyexecutor.Response, err error) {
	if errExpand := helps.ExpandRecognizedResponsesCompactionCapsulesWithContext(ctx, &req, &opts, e.Identifier()); errExpand != nil {
		return resp, compactionExpandError(errExpand)
	}
	baseModel := thinking.ParseSuffix(req.Model).ModelName

	apiKey, baseURL := codexCredsForRequest(ctx, auth, opts.Headers)
	if errSIWC := ensureCodexSIWCCredentialsForRequest(ctx, auth, apiKey, opts.Headers); errSIWC != nil {
		return resp, errSIWC
	}
	if baseURL == "" {
		baseURL = "https://chatgpt.com/backend-api/codex"
	}

	reporter := helps.NewExecutorUsageReporter(ctx, e, baseModel, auth)
	defer reporter.TrackFailure(ctx, &err)

	from := opts.SourceFormat
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	to := sdktranslator.FromString("openai-response")
	originalPayload := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalPayload = opts.OriginalRequest
	}
	translateOriginal, _ := prepareCodexOriginalPayloadMode(e.cfg, e.Identifier(), baseModel, to.String(), originalPayload, req.Payload, req, opts, auth, false)
	var translateOriginalPayload []byte
	if translateOriginal {
		translateOriginalPayload = originalPayload
	}
	isCompat := e.resolveCodexModelIsCompat(auth, req, baseModel)
	targetModel := resolveResponsesSignatureTargetModel(baseModel, req, opts)
	originalTranslated, doc, inputItems, updatesChanged, err := translateCodexRequestPairDocWithUpdateIntentContext(ctx, from, to, targetModel, translateOriginalPayload, req.Payload, false, isCompat)
	if err != nil {
		return resp, err
	}
	if translateOriginal {
		originalTranslated = helps.SetStringIfDifferent(originalTranslated, "model", baseModel)
	}

	if shouldNormalizeCodexInputAudioToDataURL(ctx, auth, baseURL, opts.Headers) {
		if translateOriginal {
			originalTranslated = helps.NormalizeCodexInputAudio(originalTranslated)
		}
		inputItems, _ = helps.NormalizeCodexInputAudioDocWithItems(doc, inputItems)
	}
	_, inputItems, err = helps.ApplyCodexRequestThinkingDocWithItemsContext(ctx, doc, inputItems, req, opts, to, codexTargetsChatGPTBackend(ctx, auth, baseURL, opts.Headers), updatesChanged)
	if err != nil {
		return resp, err
	}

	ctx = helps.WithPayloadFinalizer(ctx, helps.NewPayloadFinalizer(e.cfg, e.Identifier(), baseModel, to.String(), "", originalTranslated, req, opts, auth))
	helps.SetStringIfDifferentDoc(doc, "model", baseModel)
	_ = doc.Delete("stream")
	if !codexUseSIWCForRequest(ctx, auth, opts.Headers) {
		normalizeCodexInstructionsDoc(doc, helps.IsNativeCodexRequest(req.Payload, opts))
	} else {
		instructionsResult := ojson.GetBytesNoCopy(req.Payload, "instructions")
		hasExplicitInstructions := instructionsResult.Exists() && strings.TrimSpace(instructionsResult.String()) != ""
		inputItems, _ = applyCodexSIWCCompactBodyRulesDocWithItems(doc, inputItems, hasExplicitInstructions, cliproxyexecutor.Options{KeepTopLevelEffort: thinking.HasThinkingSuffix(req.Model)})
	}
	inputItems, _ = ensureWebSearchToolForHistoryDocWithItems(doc, inputItems, opts.Headers)
	normalizeCodexParallelToolCallsDoc(doc, opts.Headers)
	helps.NormalizeCodexToolSchemasDoc(doc)
	inputItems, optimizeMultiAgentV2 := helps.OptimizeCodexMultiAgentV2RequestForAuthDocWithItems(doc, inputItems, ctx, opts.Headers, e.cfg, auth, isCompat)
	inputItems, _ = sanitizeOpenAIResponsesReasoningEncryptedContentWithCompatModelAndBaseURLItemsDocWithItems(ctx, "codex executor", doc, inputItems, isCompat, resolveResponsesSignatureTargetModel(baseModel, req, opts), baseURL)

	helps.StripCodexSessionInstructionMarker(doc, from)
	url := strings.TrimSuffix(baseURL, "/") + "/responses/compact"
	httpReq, err := e.prepareCodexHTTPRequestDocWithInputItems(ctx, from, url, req, doc, inputItems, auth, opts.Headers)
	if err != nil {
		return resp, err
	}
	if helps.PayloadFinalizerMutated(ctx) {
		inputItems = nil
	}
	reporter.SetTranslatedCodexRequestMetadataDoc(doc, inputItems, to.String())
	serviceTier := codexRoutingServiceTierDoc(doc)
	inputItems = nil
	modelOnlyCompact := sdktranslator.Default().ModelOnlyNonStream(to, responseFormat)
	prepareHeaders := func(request *http.Request) {
		applyCodexHeaders(request, auth, apiKey, false, e.cfg, opts.Headers)
		applyCodexRoutingHintWithServiceTier(ctx, request.Header, auth, baseModel, serviceTier, opts.Headers)
		applyCodexModelHeaders(ctx, auth, request.Header, baseModel, nil)
		alignCodexContentEncoding(request)
	}
	prepareHeaders(httpReq)
	var authID, authLabel, authType, authValue string
	if auth != nil {
		authID = auth.ID
		authLabel = auth.Label
		authType, authValue = auth.AccountInfo()
	}
	logReq := helps.UpstreamRequestLog{
		URL:       url,
		Method:    http.MethodPost,
		Headers:   httpReq.Header.Clone(),
		Provider:  e.Identifier(),
		AuthID:    authID,
		AuthLabel: authLabel,
		AuthType:  authType,
		AuthValue: authValue,
	}
	if doc != nil && doc.Len() > 0 {
		logReq.BodyWriter = doc
		logReq.BodyLen = doc.Len()
	}
	helps.RecordAPIRequest(ctx, e.cfg, logReq)
	httpClient := helps.NewUtlsHTTPClient(ctx, e.cfg, auth, 0)
	httpClient = reporter.TrackHTTPClient(httpClient)
	httpResp, err := doCodexRequestWithDoc(httpClient, httpReq, doc, prepareHeaders, nil)
	if modelOnlyCompact != nil {
		doc = nil
	}
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return resp, err
	}
	defer func() {
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("codex executor: close response body error: %v", errClose)
		}
	}()
	helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		b, errRead := readCodexResponseBody(ctx, httpResp)
		helps.AppendAPIResponseChunk(ctx, e.cfg, b)
		if errRead != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, errRead)
		}
		helps.LogWithRequestID(ctx).Debugf("request error, error status: %d, error message: %s", httpResp.StatusCode, helps.SummarizeErrorBody(httpResp.Header.Get("Content-Type"), b))
		err = newCodexStatusErrWithHeadersAndCooling(httpResp.StatusCode, httpResp.Header, b, e.modelLevelCooling())
		return resp, err
	}
	data, err := readCodexResponseBody(ctx, httpResp)
	helps.AppendAPIResponseChunk(ctx, e.cfg, data)
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return resp, err
	}
	upstreamData := helps.RestoreCodexMultiAgentV2Response(data, optimizeMultiAgentV2)
	var param any
	var out []byte
	if modelOnlyCompact != nil {
		out = modelOnlyCompact(ctx, req.Model, nil, nil, upstreamData, &param)
	} else {
		body := docBytes(doc)
		doc = nil
		out = sdktranslator.TranslateNonStream(ctx, to, responseFormat, req.Model, originalPayload, body, upstreamData, &param)
	}
	if helps.ApplyPatchTranslationError(param) != nil || len(out) == 0 {
		return cliproxyexecutor.Response{}, statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage}
	}
	reporter.Publish(ctx, helps.ParseOpenAIUsage(upstreamData))
	if responseFormat == sdktranslator.FormatOpenAIResponse {
		out = helps.EnsureResponsesUsageDetails(out)
	}
	resp = cliproxyexecutor.Response{Payload: out, Headers: httpResp.Header.Clone()}
	return resp, nil
}
