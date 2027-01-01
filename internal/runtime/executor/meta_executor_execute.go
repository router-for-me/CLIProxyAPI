package executor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
	"github.com/tiktoken-go/tokenizer"
)

type metaPreparedRequest struct {
	applyPatch      *helps.ApplyPatchResponsesState
	baseModel       string
	effectiveModel  string
	from            sdktranslator.Format
	responseFormat  sdktranslator.Format
	to              sdktranslator.Format
	originalPayload []byte
	body            []byte
}

func (e *MetaExecutor) prepareResponsesRequest(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, stream bool) (*metaPreparedRequest, error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	if baseModel == registry.MetaVideoModelID {
		return nil, statusErr{code: http.StatusBadRequest, msg: "use POST /v1/videos for Muse Video"}
	}
	from := opts.SourceFormat
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	to := sdktranslator.FromString("codex")

	originalPayloadSource := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalPayloadSource = opts.OriginalRequest
	}
	originalPayload := bytes.Clone(originalPayloadSource)
	isCompat := helps.APIKeyModelIsCompat(req)
	targetModel := resolveMetaSignatureTargetModel(baseModel, req, opts)
	originalTranslated := helps.TranslateRequestWithAPIKeyModelCompatibility(ctx, opts.Headers, e.cfg, from, to, targetModel, originalPayload, stream, isCompat)
	origDoc := ojson.NewDoc(originalTranslated)
	origChanged := helps.SetStringIfDifferentDoc(origDoc, "model", baseModel)
	if syncMetaPromptCacheRetentionDoc(origDoc, originalPayload) {
		origChanged = true
	}
	if sourceFormatEqual(from, sdktranslator.FormatOpenAIResponse) &&
		helps.StripResponsesIncludeValuesDoc(origDoc, "output.encrypted_content", "web_search_call.results") {
		origChanged = true
	}
	if origChanged {
		originalTranslated = origDoc.Bytes()
	}
	body, err := helps.TranslateRequestReturningError(ctx, opts.Headers, e.cfg, from, to, targetModel, bytes.Clone(req.Payload), stream, isCompat)
	if err != nil {
		return nil, err
	}

	doc := ojson.NewDoc(body)
	if errThinking := helps.ApplyRequestThinkingDocContext(ctx, doc, req, opts, from.String(), to.String(), e.Identifier()); errThinking != nil {
		return nil, errThinking
	}

	requestedModel := helps.PayloadRequestedModel(opts, req.Model)
	requestPath := helps.PayloadRequestPath(opts)
	helps.SetStringIfDifferentDoc(doc, "model", baseModel)
	helps.SetBoolIfDifferentDoc(doc, "stream", stream)
	_ = doc.Delete("generate")
	syncMetaPromptCacheRetentionDoc(doc, req.Payload)
	if sourceFormatEqual(from, sdktranslator.FormatOpenAIResponse) {
		helps.StripResponsesIncludeValuesDoc(doc, "output.encrypted_content", "web_search_call.results")
	}
	_ = doc.Delete("safety_identifier")
	_ = doc.Delete("stream_options")
	_ = doc.Delete("client_metadata")
	applyPatch := helps.NewApplyPatchResponsesState(from, originalPayload, originalTranslated)
	if errNormalizePatch := helps.NormalizeApplyPatchResponsesRequestDoc(doc, originalPayload); errNormalizePatch != nil {
		return nil, errNormalizePatch
	}
	normalizeCodexInstructionsDoc(doc)
	baseURL, _ := metaCreds(auth)
	sanitizeOpenAIResponsesReasoningEncryptedContentForMetaBaseURLDoc(ctx, "meta executor", doc, baseURL)
	helps.SanitizeMetaWebSearchToolsDoc(doc)
	if errInline := helps.InlineMetaToolRefsDoc(doc); errInline != nil {
		return nil, errInline
	}
	var extraCodexUAs []string
	if e.cfg != nil {
		extraCodexUAs = e.cfg.Client.Codex.ExtraUserAgents
	}
	helps.NormalizeCodexToolIntegerTypesDoc(doc, opts.Headers, extraCodexUAs...)
	helps.EnsureMetaMuseToolNamespaceDoc(doc)

	helps.ApplyPayloadConfigWithRequestDoc(e.cfg, baseModel, e.Identifier(), from.String(), "", doc, originalTranslated, requestedModel, requestPath, opts.Headers)
	effectiveModel := strings.TrimSpace(doc.Get("model").String())
	if effectiveModel == "" {
		effectiveModel = baseModel
	}
	body = doc.Bytes()
	return &metaPreparedRequest{
		applyPatch:      applyPatch,
		baseModel:       baseModel,
		effectiveModel:  effectiveModel,
		from:            from,
		responseFormat:  responseFormat,
		to:              to,
		originalPayload: originalPayload,
		body:            body,
	}, nil
}

// syncMetaPromptCacheRetentionDoc preserves an explicit non-empty string
// prompt_cache_retention supplied by the caller without injecting a default,
// and removes null, blank, or non-string values before user payload rules run.
func syncMetaPromptCacheRetentionDoc(doc *ojson.Doc, source []byte) bool {
	if doc == nil {
		return false
	}
	if retention := extractMetaPromptCacheRetention(source); retention != "" {
		return helps.SetStringIfDifferentDoc(doc, "prompt_cache_retention", retention)
	}
	if !doc.Get("prompt_cache_retention").Exists() {
		return false
	}
	return doc.Delete("prompt_cache_retention") == nil
}

func extractMetaPromptCacheRetention(source []byte) string {
	if len(source) == 0 {
		return ""
	}
	val := ojson.GetBytesNoCopy(source, "prompt_cache_retention")
	if val.Type != ojson.String {
		return ""
	}
	return strings.TrimSpace(val.String())
}

func (e *MetaExecutor) Execute(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (resp cliproxyexecutor.Response, err error) {
	ctx = helps.EnsureSessionContext(ctx, opts, req.Payload)
	if opts.SourceFormat.String() == "meta-video" {
		return e.createVideo(ctx, auth, req, opts)
	}
	summaryState := metaCompactionSummaryStateFromContext(ctx)
	if summaryState != nil {
		ctx = withoutMetaCompactionSummary(ctx)
	}
	if summaryState == nil && opts.Alt == "responses/compact" {
		if opts.CompactionHooks != nil {
			if errExpand := helps.ExpandResponsesCompactionCapsulesWithContext(ctx, &req, &opts, "meta"); errExpand != nil {
				return resp, compactionExpandError(errExpand)
			}
			baseModel := thinking.ParseSuffix(req.Model).ModelName
			decision := helps.EvaluatePluginCompaction(ctx, "meta", req, opts, baseModel, helps.ResponsesCompactionSourcePayload(req, opts))
			if decision.Handled {
				return e.executeMetaCompactionWithDecision(ctx, auth, req, opts, decision)
			}
		}
		return resp, statusErr{code: http.StatusNotImplemented, msg: "/responses/compact not supported"}
	}
	if errExpand := helps.ExpandResponsesCompactionCapsulesWithContext(ctx, &req, &opts, "meta"); errExpand != nil {
		return resp, compactionExpandError(errExpand)
	}
	if summaryState == nil && helps.HasResponsesCompactionTriggerRequest(req, opts) {
		return e.executeMetaCompaction(ctx, auth, req, opts)
	}

	enriched, errAuth := e.ensureAuth(ctx, auth)
	if errAuth != nil {
		return resp, errAuth
	}

	prepared, errPrepare := e.prepareResponsesRequest(ctx, enriched, req, opts, true)
	if errPrepare != nil {
		return resp, errPrepare
	}

	reporter := helps.NewExecutorUsageReporter(ctx, e, prepared.baseModel, enriched)
	defer reporter.TrackFailure(ctx, &err)
	reporter.SetTranslatedReasoningEffort(prepared.body, prepared.to.String())

	baseURL, token := metaCreds(enriched)
	if strings.TrimSpace(baseURL) == "" {
		return resp, statusErr{code: http.StatusUnauthorized, msg: "meta executor: missing provider baseURL"}
	}

	url := strings.TrimSuffix(baseURL, "/") + "/responses"
	httpReq, errRequest := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(prepared.body))
	if errRequest != nil {
		return resp, errRequest
	}
	applyMetaAPIHeaders(httpReq, enriched, token, true, opts.Headers, prepared.effectiveModel)
	e.recordMetaRequest(ctx, enriched, url, httpReq.Header.Clone(), prepared.body)

	httpClient := helps.NewMetaHTTPClient(ctx, e.cfg, enriched, token, helps.MetaTransportLaneResponses, 0)
	httpClient = reporter.TrackHTTPClient(httpClient)
	httpResp, errDo := httpClient.Do(httpReq)
	if errDo != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, errDo)
		return resp, errDo
	}
	defer func() {
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("meta executor: close response body error: %v", errClose)
		}
	}()
	helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())

	data, errRead := io.ReadAll(httpResp.Body)
	helps.AppendAPIResponseChunk(ctx, e.cfg, data)
	if errRead != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, errRead)
		return resp, errRead
	}
	reporter.ObserveResponseModel(data)
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		if httpResp.StatusCode == http.StatusUnauthorized || httpResp.StatusCode == http.StatusForbidden {
			helps.CloseMetaAuthIdleTransports(enriched, token)
		}
		helps.LogWithRequestID(ctx).Debugf("request error, error status: %d, error message: %s", httpResp.StatusCode, helps.SummarizeErrorBody(httpResp.Header.Get("Content-Type"), data))
		return resp, wrapMetaUpstreamError(httpResp.StatusCode, data)
	}

	var upstreamUsage helps.StreamUsageBuffer
	out, errCompleted := e.translateMetaCompleted(ctx, req, prepared, data, &upstreamUsage)
	if errCompleted != nil {
		if summaryState != nil {
			var sErr statusErr
			if errors.As(errCompleted, &sErr) && sErr.msg == helps.ApplyPatchUpstreamErrorMessage {
				sErr.requestScoped = true
				sErr.requestStop = true
				errCompleted = sErr
			}
			helps.RecordAPIResponseError(ctx, e.cfg, errCompleted)
		}
		upstreamUsage.PublishFailure(ctx, reporter, errCompleted)
		return resp, errCompleted
	}
	if len(out.sourceEvent) > 0 {
		reporter.ObserveResponseModel(out.sourceEvent)
	}
	payload := out.payload
	if prepared.responseFormat == sdktranslator.FormatOpenAIResponse {
		payload = helps.EnsureResponsesUsageDetails(payload)
	}
	if summaryState != nil {
		var compactedPayload []byte
		var errBuild error
		switch {
		case strings.EqualFold(strings.TrimSpace(ojson.GetBytesNoCopy(out.sourceEvent, "type").String()), "response.incomplete"):
			errBuild = fmt.Errorf("compaction summary response status is \"incomplete\", want \"completed\"")
		case out.invalidCompactionItemErr != nil:
			errBuild = out.invalidCompactionItemErr
		default:
			compactedPayload, errBuild = helps.BuildResponsesCompactionResponseFromSummaryWithHooks(ctx, summaryState.provider, req.Model, summaryState.baseModel, summaryState.compactionOpts, summaryState.decision, payload)
		}
		if errBuild != nil {
			err = statusErr{code: http.StatusBadGateway, msg: errBuild.Error(), requestScoped: true, requestStop: true}
			helps.RecordAPIResponseError(ctx, e.cfg, err)
			if _, ok := upstreamUsage.Detail(); ok {
				upstreamUsage.PublishFailure(ctx, reporter, err)
			} else if detail, ok := helps.ParseCodexUsage(out.sourceEvent); ok {
				reporter.PublishFailureWithDetail(ctx, detail, err)
			} else {
				reporter.PublishFailure(ctx, err)
			}
			return cliproxyexecutor.Response{}, err
		}
		if detail, ok := upstreamUsage.Detail(); ok &&
			ojson.GetBytesNoCopy(compactedPayload, "usage.input_tokens").Int() == 0 &&
			ojson.GetBytesNoCopy(compactedPayload, "usage.output_tokens").Int() == 0 &&
			ojson.GetBytesNoCopy(compactedPayload, "usage.total_tokens").Int() == 0 &&
			(detail.InputTokens > 0 || detail.OutputTokens > 0 || detail.TotalTokens > 0 || detail.CachedTokens > 0 || detail.ReasoningTokens > 0) {
			totalTokens := detail.TotalTokens
			if totalTokens == 0 {
				totalTokens = detail.InputTokens + detail.OutputTokens
			}
			compactedDoc := ojson.NewDoc(compactedPayload)
			_ = compactedDoc.Set("usage.input_tokens", detail.InputTokens)
			_ = compactedDoc.Set("usage.output_tokens", detail.OutputTokens)
			_ = compactedDoc.Set("usage.total_tokens", totalTokens)
			_ = compactedDoc.Set("usage.input_tokens_details.cached_tokens", detail.CachedTokens)
			_ = compactedDoc.Set("usage.output_tokens_details.reasoning_tokens", detail.ReasoningTokens)
			compactedPayload = compactedDoc.Bytes()
		}
		if !upstreamUsage.Publish(ctx, reporter) {
			if detail, ok := helps.ParseCodexUsage(out.sourceEvent); ok {
				reporter.Publish(ctx, detail)
			} else {
				reporter.EnsurePublished(ctx)
			}
		}
		resp = cliproxyexecutor.Response{
			Payload: compactedPayload,
			Headers: helps.MergeCompactionHeaders(httpResp.Header.Clone(), summaryState.decision.Headers),
		}
		return resp, nil
	}
	if detail, ok := helps.ParseCodexUsage(out.sourceEvent); ok {
		reporter.Publish(ctx, detail)
	} else {
		reporter.EnsurePublished(ctx)
	}
	return cliproxyexecutor.Response{Payload: payload, Headers: httpResp.Header.Clone()}, nil
}

type metaCompletedTranslation struct {
	payload                  []byte
	sourceEvent              []byte
	invalidCompactionItemErr error
}

func observeMetaCompactionEventItem(eventType string, eventData []byte, invalidErr *error) {
	if invalidErr == nil || *invalidErr != nil {
		return
	}
	switch eventType {
	case "response.output_item.added":
		if item := ojson.GetBytesNoCopy(eventData, "item"); item.Exists() && item.IsObject() {
			if errItem := helps.ValidateResponsesCompactionOutputItemType(item); errItem != nil {
				*invalidErr = errItem
			}
		}
	case "response.output_item.done":
		if item := ojson.GetBytesNoCopy(eventData, "item"); item.Exists() && item.IsObject() {
			if errItem := helps.ValidateResponsesCompactionOutputItem(item); errItem != nil {
				*invalidErr = errItem
			}
		}
	}
}

func metaNonZeroInt64Ptr(p *int64) bool {
	return p != nil && *p != 0
}

func metaUsageDetailHasTokens(d coreusage.Detail) bool {
	return d.InputTokens != 0 ||
		d.OutputTokens != 0 ||
		d.ReasoningTokens != 0 ||
		d.CachedTokens != 0 ||
		d.CacheReadTokens != 0 ||
		d.CacheCreationTokens != 0 ||
		d.TotalTokens != 0 ||
		d.TokenBreakdown.TotalTokens != 0 ||
		metaNonZeroInt64Ptr(d.CacheCreation5mTokens) ||
		metaNonZeroInt64Ptr(d.CacheCreation30mTokens) ||
		metaNonZeroInt64Ptr(d.CacheCreation1hTokens) ||
		metaNonZeroInt64Ptr(d.CacheCreation12hTokens) ||
		metaNonZeroInt64Ptr(d.TextInputTokens) ||
		metaNonZeroInt64Ptr(d.ImageInputTokens) ||
		metaNonZeroInt64Ptr(d.AudioInputTokens) ||
		metaNonZeroInt64Ptr(d.VideoInputTokens) ||
		metaNonZeroInt64Ptr(d.FileInputTokens) ||
		metaNonZeroInt64Ptr(d.CachedTextTokens) ||
		metaNonZeroInt64Ptr(d.CachedImageTokens) ||
		metaNonZeroInt64Ptr(d.CachedAudioTokens) ||
		metaNonZeroInt64Ptr(d.TextOutputTokens) ||
		metaNonZeroInt64Ptr(d.ImageOutputTokens) ||
		metaNonZeroInt64Ptr(d.AudioOutputTokens) ||
		metaNonZeroInt64Ptr(d.AcceptedPredictionTokens) ||
		metaNonZeroInt64Ptr(d.RejectedPredictionTokens)
}

func observeMetaResponsesStreamUsage(upstreamUsage *helps.StreamUsageBuffer, eventData []byte) {
	if upstreamUsage == nil {
		return
	}
	prev, prevOK := upstreamUsage.Detail()
	upstreamUsage.ObserveResponsesStream(eventData)
	if !prevOK || !metaUsageDetailHasTokens(prev) {
		return
	}
	cur, curOK := upstreamUsage.Detail()
	if !curOK || metaUsageDetailHasTokens(cur) {
		return
	}
	// Preserve the full prior token breakdown (including modality/cache pointers)
	// and overlay only non-empty metadata fields from the metadata-only event.
	merged := prev
	if cur.ResponseServiceTier != "" {
		merged.ResponseServiceTier = cur.ResponseServiceTier
	}
	if cur.UpstreamServiceTier != "" {
		merged.UpstreamServiceTier = cur.UpstreamServiceTier
	}
	if cur.CacheDetails != nil {
		var cd *coreusage.CacheDetails
		if prev.CacheDetails != nil {
			cd = prev.CacheDetails.Clone()
		} else {
			cd = &coreusage.CacheDetails{}
		}
		if cur.CacheDetails.Mode != "" {
			cd.Mode = cur.CacheDetails.Mode
		}
		if cur.CacheDetails.TTL != "" {
			cd.TTL = cur.CacheDetails.TTL
		}
		if cur.CacheDetails.Retention != "" {
			cd.Retention = cur.CacheDetails.Retention
		}
		if cd.Mode != "" || cd.TTL != "" || cd.Retention != "" || prev.CacheDetails != nil {
			merged.CacheDetails = cd
		}
	}
	if cur.ToolUsageDetails != nil {
		merged.ToolUsageDetails = cur.ToolUsageDetails
	}
	if cur.CostDetails != nil {
		merged.CostDetails = cur.CostDetails
	}
	if cur.WebSearchRequests != nil {
		merged.WebSearchRequests = cur.WebSearchRequests
	}
	if cur.ImageCount != nil {
		merged.ImageCount = cur.ImageCount
	}
	if cur.RequestedImageDetails != nil {
		merged.RequestedImageDetails = cur.RequestedImageDetails
	}
	if cur.ImageDetails != nil {
		merged.ImageDetails = cur.ImageDetails
	}
	if cur.MediaCounts != nil {
		merged.MediaCounts = cur.MediaCounts
	}
	if cur.Iterations != nil {
		merged.Iterations = cur.Iterations
	}
	if cur.Measurements != nil {
		merged.Measurements = cur.Measurements
	}
	if cur.Speed != "" {
		merged.Speed = cur.Speed
	}
	if cur.InferenceGeo != "" {
		merged.InferenceGeo = cur.InferenceGeo
	}
	upstreamUsage.Observe(merged, true)
}

func observeMetaRemainingStreamUsage(lines [][]byte, upstreamUsage *helps.StreamUsageBuffer, filteringSubscriptionUsage bool) {
	if upstreamUsage == nil {
		return
	}
	for _, line := range lines {
		trimmedLine := bytes.TrimSpace(line)
		if len(trimmedLine) == 0 {
			filteringSubscriptionUsage = false
			continue
		}
		if bytes.HasPrefix(trimmedLine, metaEventTag) {
			eventName := bytes.TrimSpace(trimmedLine[len(metaEventTag):])
			filteringSubscriptionUsage = bytes.Equal(eventName, []byte(metaSubscriptionUsageEventType))
			continue
		}
		if !bytes.HasPrefix(trimmedLine, dataTag) {
			continue
		}
		eventData := bytes.TrimSpace(trimmedLine[len(dataTag):])
		eventType := ojson.GetBytesNoCopy(eventData, "type").String()
		if isMetaSubscriptionUsageEvent(eventType, eventData) {
			filteringSubscriptionUsage = false
			continue
		}
		if filteringSubscriptionUsage {
			if eventType == "" {
				if ojson.ValidBytes(eventData) {
					filteringSubscriptionUsage = false
				}
				continue
			}
			filteringSubscriptionUsage = false
		}
		observeMetaResponsesStreamUsage(upstreamUsage, eventData)
	}
}

func (e *MetaExecutor) translateMetaCompleted(ctx context.Context, req cliproxyexecutor.Request, prepared *metaPreparedRequest, data []byte, upstreamUsage *helps.StreamUsageBuffer) (metaCompletedTranslation, error) {
	outputItemsByIndex := make(map[int64][]byte)
	var outputItemsFallback [][]byte
	var filteringSubscriptionUsage bool
	var invalidCompactionItemErr error
	lines := bytes.Split(data, []byte("\n"))
	for idx, line := range lines {
		trimmedLine := bytes.TrimSpace(line)
		if len(trimmedLine) == 0 {
			filteringSubscriptionUsage = false
			continue
		}
		if bytes.HasPrefix(trimmedLine, metaEventTag) {
			eventName := bytes.TrimSpace(trimmedLine[len(metaEventTag):])
			filteringSubscriptionUsage = bytes.Equal(eventName, []byte(metaSubscriptionUsageEventType))
			continue
		}
		if !bytes.HasPrefix(trimmedLine, dataTag) {
			continue
		}
		eventData := bytes.TrimSpace(trimmedLine[len(dataTag):])
		eventType := ojson.GetBytesNoCopy(eventData, "type").String()
		if isMetaSubscriptionUsageEvent(eventType, eventData) {
			filteringSubscriptionUsage = false
			continue
		}
		if filteringSubscriptionUsage {
			if eventType == "" {
				if ojson.ValidBytes(eventData) {
					filteringSubscriptionUsage = false
				}
				continue
			}
			filteringSubscriptionUsage = false
		}
		observeMetaResponsesStreamUsage(upstreamUsage, eventData)
		observeMetaCompactionEventItem(eventType, eventData, &invalidCompactionItemErr)
		if errEvent := metaStreamEventError(eventData); errEvent != nil {
			return metaCompletedTranslation{}, errEvent
		}
		events, errBridge := prepared.applyPatch.Transform(eventData)
		if errBridge != nil {
			observeMetaRemainingStreamUsage(lines[idx+1:], upstreamUsage, filteringSubscriptionUsage)
			errBridge = statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage}
			return metaCompletedTranslation{}, errBridge
		}
		for _, eventData := range events {
			eventType := ojson.GetBytesNoCopy(eventData, "type").String()
			observeMetaCompactionEventItem(eventType, eventData, &invalidCompactionItemErr)
			switch eventType {
			case "response.output_item.done":
				xaiCollectOutputItemDone(eventData, outputItemsByIndex, &outputItemsFallback)
			case "response.completed", "response.incomplete", "response.done":
				completedData := patchCodexCompletedOutput(eventData, outputItemsByIndex, outputItemsFallback)
				_, completedData = normalizeMetaTerminalEventForTranslation(completedData, eventType)
				observeMetaResponsesStreamUsage(upstreamUsage, completedData)
				var param any
				out := sdktranslator.TranslateNonStream(ctx, prepared.to, prepared.responseFormat, req.Model, prepared.originalPayload, prepared.body, completedData, &param)
				if helps.ApplyPatchTranslationError(param) != nil || len(out) == 0 {
					return metaCompletedTranslation{}, statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage}
				}
				return metaCompletedTranslation{payload: out, sourceEvent: completedData, invalidCompactionItemErr: invalidCompactionItemErr}, nil
			}
		}
	}

	if completedData, ok := metaAsCompletedEvent(data); ok {
		if detail, okUsage := helps.ParseCodexUsage(completedData); okUsage {
			upstreamUsage.Observe(detail, true)
		}
		completedData = patchCodexCompletedOutput(completedData, outputItemsByIndex, outputItemsFallback)
		var errBridge error
		completedData, errBridge = prepared.applyPatch.Bridge.TransformNonStream(completedData)
		if errBridge != nil {
			errBridge = statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage}
			return metaCompletedTranslation{}, errBridge
		}
		var param any
		out := sdktranslator.TranslateNonStream(ctx, prepared.to, prepared.responseFormat, req.Model, prepared.originalPayload, prepared.body, completedData, &param)
		if helps.ApplyPatchTranslationError(param) != nil || len(out) == 0 {
			return metaCompletedTranslation{}, statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage}
		}
		return metaCompletedTranslation{payload: out, sourceEvent: completedData, invalidCompactionItemErr: invalidCompactionItemErr}, nil
	}

	if errFinish := prepared.applyPatch.Finish(); errFinish != nil {
		return metaCompletedTranslation{}, statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage}
	}
	return metaCompletedTranslation{}, statusErr{code: http.StatusRequestTimeout, msg: "meta stream error: stream disconnected before response.completed or response.incomplete"}
}

func (e *MetaExecutor) executeMetaCompaction(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	decision := helps.EvaluatePluginCompaction(ctx, "meta", req, opts, baseModel, helps.ResponsesCompactionSourcePayload(req, opts))
	return e.executeMetaCompactionWithDecision(ctx, auth, req, opts, decision)
}

func (e *MetaExecutor) executeMetaCompactionWithDecision(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, decision cliproxyexecutor.CompactionHookResponse) (cliproxyexecutor.Response, error) {
	var resp cliproxyexecutor.Response
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	if errReject := helps.PluginCompactionRejectionError(decision); errReject != nil {
		return resp, errReject
	}
	if helps.PluginCompactionHasTakeover(decision) {
		return helps.BuildPluginCompactionResponse(ctx, nil, auth, "meta", req, opts, baseModel, decision)
	}
	summaryPayload, errPrep := helps.PreparePluginOrDefaultCompactionSummaryPayload(helps.ResponsesCompactionSourcePayload(req, opts), baseModel, decision, false)
	if errPrep != nil {
		return resp, statusErr{code: http.StatusBadRequest, msg: errPrep.Error()}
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
	summaryOpts.ResponseFormat = sdktranslator.FormatOpenAIResponse
	summaryOpts.CompactionHooks = nil

	return e.Execute(withMetaCompactionSummary(ctx, "meta", baseModel, opts, decision), auth, summaryReq, summaryOpts)
}

type metaCompactionSummaryContextKey struct{}

type metaCompactionSummaryState struct {
	provider       string
	baseModel      string
	compactionOpts cliproxyexecutor.Options
	decision       cliproxyexecutor.CompactionHookResponse
}

func withMetaCompactionSummary(ctx context.Context, provider, baseModel string, compactionOpts cliproxyexecutor.Options, decision cliproxyexecutor.CompactionHookResponse) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	decisionCopy := decision
	decisionCopy.Headers = decision.Headers.Clone()
	return context.WithValue(ctx, metaCompactionSummaryContextKey{}, &metaCompactionSummaryState{
		provider:       provider,
		baseModel:      baseModel,
		compactionOpts: compactionOpts,
		decision:       decisionCopy,
	})
}

func withoutMetaCompactionSummary(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, metaCompactionSummaryContextKey{}, (*metaCompactionSummaryState)(nil))
}

func metaCompactionSummaryStateFromContext(ctx context.Context) *metaCompactionSummaryState {
	if ctx == nil {
		return nil
	}
	state, _ := ctx.Value(metaCompactionSummaryContextKey{}).(*metaCompactionSummaryState)
	return state
}

func (e *MetaExecutor) executeMetaCompactionStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	summaryResp, errSummary := e.executeMetaCompaction(ctx, auth, req, opts)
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

func (e *MetaExecutor) CountTokens(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	if errExpand := helps.ExpandResponsesCompactionCapsulesWithContext(ctx, &req, &opts, "meta"); errExpand != nil {
		return cliproxyexecutor.Response{}, compactionExpandError(errExpand)
	}
	enriched, errAuth := e.ensureAuth(ctx, auth)
	if errAuth != nil {
		return cliproxyexecutor.Response{}, errAuth
	}
	prepared, errPrepare := e.prepareResponsesRequest(ctx, enriched, req, opts, false)
	if errPrepare != nil {
		return cliproxyexecutor.Response{}, errPrepare
	}
	enc, errEnc := tokenizer.Get(tokenizer.O200kBase)
	if errEnc != nil {
		return cliproxyexecutor.Response{}, fmt.Errorf("meta executor: tokenizer init failed: %w", errEnc)
	}
	count, errCount := countCodexInputTokens(enc, prepared.body)
	if errCount != nil {
		return cliproxyexecutor.Response{}, fmt.Errorf("meta executor: token counting failed: %w", errCount)
	}
	usageJSON := fmt.Sprintf(`{"response":{"usage":{"input_tokens":%d,"output_tokens":0,"total_tokens":%d}}}`, count, count)
	translated := sdktranslator.TranslateTokenCount(ctx, prepared.to, prepared.responseFormat, count, []byte(usageJSON))
	return cliproxyexecutor.Response{Payload: translated}, nil
}

func (e *MetaExecutor) recordMetaRequest(ctx context.Context, auth *cliproxyauth.Auth, url string, headers http.Header, body []byte) {
	var authID, authLabel, authType, authValue string
	if auth != nil {
		authID = auth.ID
		authLabel = auth.Label
		authType, authValue = auth.AccountInfo()
	}
	helps.RecordAPIRequest(ctx, e.cfg, helps.UpstreamRequestLog{
		URL:       url,
		Method:    http.MethodPost,
		Headers:   headers,
		Body:      body,
		Provider:  e.Identifier(),
		AuthID:    authID,
		AuthLabel: authLabel,
		AuthType:  authType,
		AuthValue: authValue,
	})
}

// applyMetaClientIdentity stamps the headers Muse Code 1.4.14 sends on
// /v1/responses. Tool-bearing subscription requests also need the canonical
// tool namespace. Session ids are a fresh UUID-7 per request so
// proxy traffic does not reuse one Muse session across unrelated clients.
func applyMetaClientIdentity(req *http.Request) {
	if req == nil {
		return
	}
	req.Header.Set("User-Agent", metaUserAgent())
	req.Header.Set("X-Client-Id", metaClientSurface)
	if strings.TrimSpace(req.Header.Get("X-Tbh-Session-Id")) != "" {
		return
	}
	sessionID := uuid.Must(uuid.NewV7()).String()
	req.Header.Set("X-Tbh-Session-Id", sessionID)
	req.Header.Set("X-Meta-Ai-Gateway-Session-Id", sessionID)
	req.Header.Set("X-Tbh-Thread-Id", sessionID)
	req.Header.Set("X-Tbh-Root-Session-Id", sessionID)
	req.Header.Set("X-Tbh-Agent-Role", "main")
}

func isMetaContributorModel(model string) bool {
	base := strings.TrimSpace(thinking.ParseSuffix(strings.TrimSpace(model)).ModelName)
	return strings.HasSuffix(strings.ToLower(base), "-contributor")
}

func applyMetaAPIHeaders(req *http.Request, auth *cliproxyauth.Auth, token string, stream bool, clientHeaders http.Header, model ...string) {
	req.Header.Set("Content-Type", "application/json")
	if strings.TrimSpace(token) != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	} else {
		req.Header.Del("Authorization")
	}
	applyMetaClientIdentity(req)
	for _, m := range model {
		if isMetaContributorModel(m) {
			req.Header.Set("X-Tbh-Contributor-Mode", "1")
			break
		}
	}
	if stream {
		req.Header.Set("Accept", "text/event-stream")
		req.Header.Set("Cache-Control", "no-cache")
	} else {
		req.Header.Set("Accept", "application/json")
	}
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	util.ApplyCustomHeadersFromAttrs(req, attrs, clientHeaders)
}

const (
	metaNotFoundCooldown           = 5 * time.Minute
	metaSubscriptionUsageEventType = "response.subscription_usage"
)

var metaEventTag = []byte("event:")

func isMetaSubscriptionUsageEvent(eventType string, eventData []byte) bool {
	if eventType == metaSubscriptionUsageEventType {
		return true
	}
	if eventType == "" && len(eventData) > 0 && ojson.GetBytesNoCopy(eventData, "subscription").IsObject() {
		return true
	}
	return false
}

func wrapMetaUpstreamError(statusCode int, body []byte) error {
	se := statusErr{code: statusCode, msg: string(body)}
	if statusCode == http.StatusTooManyRequests {
		if retryAfter := parseMetaRetryAfter(statusCode, body, time.Now()); retryAfter != nil {
			se.retryAfter = retryAfter
		}
		if isMetaSubscriptionQuota(statusCode, body) {
			return metaRateLimitError{statusErr: se, credentialScoped: true}
		}
	}
	if statusCode == http.StatusNotFound {
		if retryAfter := parseMetaRetryAfter(statusCode, body, time.Now()); retryAfter != nil {
			se.retryAfter = retryAfter
		} else {
			retry := metaNotFoundCooldown
			se.retryAfter = &retry
		}
	}
	return se
}

func metaStreamEventError(eventData []byte) error {
	eventType := ojson.GetBytesNoCopy(eventData, "type").String()
	if eventType != "error" && eventType != "response.failed" {
		return nil
	}
	statusCode := http.StatusBadGateway
	if code := int(ojson.GetBytesNoCopy(eventData, "error.code").Int()); code >= 400 && code <= 599 {
		statusCode = code
	}
	return wrapMetaUpstreamError(statusCode, eventData)
}

func isMetaTerminalResponseEvent(eventType string) bool {
	return eventType == "response.completed" || eventType == "response.incomplete" || eventType == "response.done"
}

func normalizeMetaTerminalEventForTranslation(eventData []byte, eventType string) (string, []byte) {
	if eventType != "response.done" {
		return eventType, eventData
	}
	targetType := "response.completed"
	if strings.EqualFold(strings.TrimSpace(ojson.GetBytesNoCopy(eventData, "response.status").String()), "incomplete") {
		targetType = "response.incomplete"
	}
	doc := ojson.NewDoc(eventData)
	if errSet := doc.Set("type", targetType); errSet != nil {
		return eventType, eventData
	}
	return targetType, doc.Bytes()
}

func metaAsCompletedEvent(data []byte) ([]byte, bool) {
	trimmed := bytes.TrimSpace(data)
	if !ojson.ValidBytes(trimmed) {
		return nil, false
	}
	root := util.ParseGJSONBytesNoCopy(trimmed)
	eventType := root.Get("type").String()
	switch eventType {
	case "response.completed", "response.incomplete", "response.done":
		_, normalized := normalizeMetaTerminalEventForTranslation(trimmed, eventType)
		return normalized, true
	}
	if root.Get("object").String() == "response" || root.Get("output").Exists() {
		wrapped, errSet := ojson.SetRawBytes([]byte(`{"type":"response.completed"}`), "response", trimmed)
		if errSet != nil {
			return nil, false
		}
		return wrapped, true
	}
	return nil, false
}
