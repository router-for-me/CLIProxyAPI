package executor

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

const antigravityUnaryMaxResponseBytes = helps.StreamScannerBuffer

// antigravityUnaryMaxTotalResponseBytes bounds the cumulative response size
// across all unary legs (leg 1 plus continuation legs 2..32). Overridable in tests.
var antigravityUnaryMaxTotalResponseBytes int64 = antigravityUnaryMaxResponseBytes

func (e *AntigravityExecutor) unaryMaxResponseLimit() int64 {
	if e != nil && e.unaryMaxResponseBytes > 0 {
		return e.unaryMaxResponseBytes
	}
	if antigravityUnaryMaxTotalResponseBytes > 0 {
		return antigravityUnaryMaxTotalResponseBytes
	}
	return antigravityUnaryMaxResponseBytes
}

func isNonEmptyJSONArray(v ojson.Result) bool {
	if !v.IsArray() {
		return false
	}
	nonEmpty := false
	v.ForEach(func(_, _ ojson.Result) bool {
		nonEmpty = true
		return false
	})
	return nonEmpty
}

func isMeaningfulAntigravityContinuationFinishReason(reason string) bool {
	trimmed := strings.TrimSpace(reason)
	if trimmed == "" || trimmed == "0" {
		return false
	}
	if strings.EqualFold(trimmed, "FINISH_REASON_UNSPECIFIED") || helps.IsNonTerminalAntigravityFinishReason(trimmed) {
		return false
	}
	return true
}

func isMeaningfulAntigravityContinuationCandidate(cand ojson.Result) bool {
	if !cand.IsObject() {
		return false
	}
	if fr := cand.Get("finishReason"); fr.Type == ojson.String && isMeaningfulAntigravityContinuationFinishReason(fr.String()) {
		return true
	}
	if frSnake := cand.Get("finish_reason"); frSnake.Type == ojson.String && isMeaningfulAntigravityContinuationFinishReason(frSnake.String()) {
		return true
	}
	return isNonEmptyJSONArray(cand.Get("content.parts"))
}

func validateAntigravityUnaryContinuationLegPayload(body []byte) error {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return statusErr{code: http.StatusBadGateway, msg: "upstream returned empty body on continuation leg"}
	}
	if !ojson.ValidBytes(trimmed) {
		return statusErr{code: http.StatusBadGateway, msg: "upstream returned malformed JSON on continuation leg"}
	}
	root := util.ParseGJSONBytesNoCopy(trimmed)
	if !root.IsObject() {
		return statusErr{code: http.StatusBadGateway, msg: "upstream returned invalid response structure on continuation leg"}
	}
	candidates := root.Get("response.candidates")
	if !candidates.IsArray() {
		candidates = root.Get("candidates")
	}
	if !isNonEmptyJSONArray(candidates) {
		return statusErr{code: http.StatusBadGateway, msg: "upstream returned missing candidates on continuation leg"}
	}
	if !isMeaningfulAntigravityContinuationCandidate(candidates.Get("0")) {
		return statusErr{code: http.StatusBadGateway, msg: "upstream returned empty candidate on continuation leg"}
	}
	return nil
}

func isAntigravityUnaryContinuationBudgetExhausted(statusCode int, body []byte) bool {
	if !helps.IsAntigravityContinuationBudgetExhaustedError(statusCode, body) {
		return false
	}
	// A budget-like message must not mask a structured account or policy denial.
	_, strictDenial := helps.HasAntigravityStrictDenialErrorInfo(body)
	return !strictDenial
}

func isNonEmptyCandidateMetadataObject(v ojson.Result) bool {
	if !v.IsObject() || v.Raw == "" {
		return false
	}
	nonEmpty := false
	v.ForEach(func(_, fv ojson.Result) bool {
		switch fv.Type {
		case ojson.Null:
			return true
		case ojson.String:
			if fv.String() != "" {
				nonEmpty = true
				return false
			}
		case ojson.JSON:
			if fv.IsArray() {
				if isNonEmptyJSONArray(fv) {
					nonEmpty = true
					return false
				}
			} else if fv.IsObject() {
				if isNonEmptyCandidateMetadataObject(fv) {
					nonEmpty = true
					return false
				}
			}
		default:
			nonEmpty = true
			return false
		}
		return true
	})
	return nonEmpty
}

type antigravityCitationMetadataAccumulator struct {
	doc                 *ojson.Doc
	hasNonEmpty         bool
	fallbackEmptyRaw    string
	citationsSeen       map[string]struct{}
	citationSourcesSeen map[string]struct{}
}

func (a *antigravityCitationMetadataAccumulator) appendUniqueArray(field string, arr ojson.Result, seen *map[string]struct{}) {
	arr.ForEach(func(_, elem ojson.Result) bool {
		trimmed := strings.TrimSpace(elem.Raw)
		if trimmed == "" {
			return true
		}
		dedupKey := trimmed
		var compactBuf bytes.Buffer
		if errCompact := json.Compact(&compactBuf, []byte(trimmed)); errCompact == nil {
			dedupKey = compactBuf.String()
		}
		if *seen == nil {
			*seen = make(map[string]struct{})
		}
		if _, exists := (*seen)[dedupKey]; exists {
			return true
		}
		(*seen)[dedupKey] = struct{}{}
		_ = a.doc.SetRawBytes(field+".-1", []byte(trimmed))
		return true
	})
}

func (a *antigravityCitationMetadataAccumulator) merge(cv ojson.Result) {
	if !cv.IsObject() || cv.Raw == "" {
		return
	}
	if !isNonEmptyCandidateMetadataObject(cv) {
		if !a.hasNonEmpty {
			a.fallbackEmptyRaw = cv.Raw
		}
		return
	}
	a.hasNonEmpty = true
	if a.doc == nil {
		a.doc = ojson.NewDocString("{}")
	}
	cv.ForEach(func(k, v ojson.Result) bool {
		key := k.String()
		switch key {
		case "citations":
			if v.IsArray() {
				a.appendUniqueArray(key, v, &a.citationsSeen)
			}
		case "citationSources", "citation_sources":
			if v.IsArray() {
				a.appendUniqueArray("citationSources", v, &a.citationSourcesSeen)
			}
		default:
			if v.Raw != "" && v.Type != ojson.Null {
				_ = a.doc.SetRawBytes(key, []byte(v.Raw))
			}
		}
		return true
	})
}

// Execute performs a non-streaming request to the Antigravity API.
func (e *AntigravityExecutor) Execute(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (resp cliproxyexecutor.Response, err error) {
	if helps.IsOpenAIImageRequest(opts) {
		return helps.ExecuteGeminiOpenAIImage(ctx, e.Identifier(), auth, req, opts, e.Execute)
	}
	if helps.HasResponsesCompactionItem(req.Payload) || helps.HasResponsesCompactionItem(opts.OriginalRequest) {
		if errExpand := helps.ExpandResponsesCompactionCapsulesWithContext(ctx, &req, &opts, e.Identifier()); errExpand != nil {
			return resp, compactionExpandError(errExpand)
		}
	}
	if opts.Alt == "responses/compact" || helps.HasResponsesCompactionTrigger(req.Payload) || helps.HasResponsesCompactionTrigger(opts.OriginalRequest) {
		return e.executeCompaction(ctx, auth, req, opts)
	}
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	if antigravityInTOSPause(e.cfg, auth) {
		return resp, newAntigravityTOSPauseStatusErr()
	}

	lowerModel := strings.ToLower(baseModel)
	isClaude := helps.IsAntigravityAnthropicModel(baseModel)
	if isClaude || strings.Contains(lowerModel, "gemini-3-pro") || helps.IsAntigravityImageModelForAuth(auth, baseModel, helps.PayloadRequestedModel(opts, req.Model)) {
		return e.executeClaudeNonStream(ctx, auth, req, opts)
	}

	reporter := helps.NewExecutorUsageReporter(ctx, e, baseModel, auth)

	from := opts.SourceFormat
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	to := sdktranslator.FromString("antigravity")

	prepared, errPrepare := e.prepareAntigravityRequest(ctx, auth, req, opts, baseModel, false, false)
	handedOffToStreamHelper := false
	if !prepared.cooldownRejected {
		defer func() {
			if !handedOffToStreamHelper {
				reporter.TrackFailure(ctx, &err)
			}
		}()
	}
	if errPrepare != nil {
		return resp, errPrepare
	}
	if !strings.EqualFold(prepared.model.ID, baseModel) &&
		(helps.IsAntigravityAnthropicModel(prepared.model.ID) ||
			strings.Contains(strings.ToLower(prepared.model.ID), "gemini-3-pro") ||
			helps.IsAntigravityImageModelForAuth(prepared.auth, prepared.model.ID)) {
		// Re-translate with stream=true reusing the already-selected model snapshot
		// and refreshed token so post-selection reroutes (e.g. deprecated ID ->
		// gemini-nano-banana-3) use executeClaudeNonStream with a single catalog read.
		streamPrepared := prepared
		if (from != sdktranslator.FormatGemini && from != sdktranslator.FormatAntigravity) ||
			!helps.HasAntigravityContinuationTokenDoc(ojson.NewDoc(streamPrepared.translated)) {
			translateCtx := helps.WithPayloadRequestPath(cache.WithSignatureCacheScope(ctx, antigravitySignatureCacheScope(streamPrepared.auth)), helps.PayloadRequestPath(opts))
			envelope := sdktranslator.RequestEnvelope{
				Format:    from,
				Model:     streamPrepared.model.ID,
				Body:      streamPrepared.originalPayload,
				Stream:    true,
				ModelInfo: streamPrepared.model.TranslationModelInfo(req, baseModel, from),
			}
			var errRetranslate error
			streamPrepared.originalTranslated, streamPrepared.translated, errRetranslate = helps.TranslateRequestEnvelopePairWithCodexMultiAgentV2(translateCtx, opts.Headers, e.cfg, from, to, envelope, streamPrepared.originalPayload, streamPrepared.originalPayload)
			if errRetranslate != nil {
				err = errRetranslate
				return resp, err
			}
		}
		handedOffToStreamHelper = true
		return e.executeClaudeNonStreamWithPrepared(ctx, streamPrepared.auth, req, opts, &streamPrepared)
	}
	if prepared.auth != auth {
		auth = prepared.auth
		reporter.UpdateAccessTokenFingerprint(auth)
	}
	ctx = cache.WithSignatureCacheScope(ctx, antigravitySignatureCacheScope(auth))
	originalPayload, translated := prepared.originalPayload, prepared.translated
	req.Payload = originalPayload
	selection := prepared.model
	if selection.ID != baseModel {
		reporter.SetAttemptModel(selection.ID)
	}
	doc := ojson.NewDoc(translated)
	incomingContToken := helps.ExtractAntigravityRequestContinuationTokenDoc(doc)
	isContinuationReq := incomingContToken != ""
	if !isContinuationReq {
		if errThinking := helps.ApplyAntigravityRequestThinkingDocContext(ctx, doc, req, opts, selection); errThinking != nil {
			return resp, errThinking
		}
	}

	finalize := helps.NewPayloadFinalizerWithSourceModels(e.cfg, e.Identifier(), selection.ID, "antigravity", "request", prepared.originalTranslated, req, opts, baseModel)
	ctx = helps.WithPayloadFinalizer(ctx, finalize)
	e.obfuscateSensitiveWordsDoc(doc)
	scrubAntigravityThoughtSignaturesDoc(ctx, doc, auth, selection.ID, opts, req)
	sanitizeAntigravityGeminiRequestSignaturesDocContext(ctx, selection.ID, doc)

	useCredits := cliproxyauth.AntigravityCreditsRequested(ctx) && antigravityCreditsRetryEnabled(e.cfg)

	baseURL := resolveAntigravityRequestBaseURL(auth)
	httpClient, releaseTurn := newAntigravityTurnClient(ctx, e.cfg, auth)
	defer releaseTurn()
	httpClient = reporter.TrackHTTPClient(httpClient)
	httpClient = withAntigravityUserProjectRedirectGuard(httpClient, auth)
	// Credential retry rounds are owned by the conductor. Perform one upstream
	// request per credential so request-retry is not consumed twice.
	if useCredits {
		if injectEnabledCreditTypesDoc(doc) {
			helps.MarkCreditsUsed(ctx)
		}
	}
	isKeepalive := isAntigravityPromptCacheKeepaliveDoc(doc) || isAntigravityPromptCacheKeepalivePayload(originalPayload)
	replayScope := antigravityReasoningReplayScope{}
	if !isKeepalive && !isContinuationReq && antigravityUsesReasoningReplayCache(selection.ID) {
		if isAntigravityPublicCompaction(ctx) {
			if _, errReplay := prepareAntigravityGeminiCompactionReasoningReplayPayloadDoc(ctx, selection.ID, req, opts, doc); errReplay != nil {
				err = errReplay
				return resp, err
			}
		} else {
			var errReplay error
			replayScope, _, errReplay = prepareAntigravityGeminiReasoningReplayPayloadDoc(ctx, selection.ID, req, opts, doc)
			if errReplay != nil {
				err = errReplay
				return resp, err
			}
		}
		// Scrub again after reasoning replay in case a cached replay entry restored a
		// thoughtSignature whose ownership lease has expired or was never recorded.
		scrubAntigravityThoughtSignaturesDoc(ctx, doc, auth, selection.ID, opts, req)
	}
	ensureAntigravityGeminiBoundaryUserContentDoc(selection.ID, doc)
	var replayRequestPayload []byte
	if replayScope.valid() {
		replayRequestPayload, _ = antigravityReplayRequestEnvelopeFromDoc(doc)
	}

	isNativePassthrough := helps.IsAntigravityNativeContinuationPassthrough(responseFormat)
	reqCtx := withAntigravityRequestOptions(ctx, opts, req)
	built, errReq := e.buildRequestForModelDocRouted(reqCtx, auth, prepared.token, selection.AntigravityModelSelection, doc, false, opts.Alt, baseURL, !isNativePassthrough, helps.AntigravitySessionIDForAuth(antigravityAuthID(auth), opts.Metadata, req.Metadata))
	if errReq != nil {
		err = errReq
		return resp, err
	}
	httpReq := built.httpReq
	requestPayload := built.payload
	leg1UnfinalizedBase := built.unfinalizedBase
	canonicalTranslated := built.canonicalPayload()
	usingAICode := built.usingAICode
	aicodeFallbackUsed := false
	translated = canonicalTranslated
	reporter.SetTranslatedRequestMetadata(requestPayload, to.String())

	tracedClient := helps.WithAntigravityHTTPClientTrace(httpClient, auth, "generate")
	sleepFn := antigravityTPURetrySleep
	var leg1BaseDoc *ojson.Doc
	if len(leg1UnfinalizedBase) > 0 {
		leg1BaseDoc = ojson.NewDoc(leg1UnfinalizedBase)
	}
	totalResponseLimit := e.unaryMaxResponseLimit()
	var (
		httpResp           *http.Response
		lastOKHeaders      http.Header
		bodyBytes          []byte
		rawPayloads        [][]byte
		accumulatedUsage   []byte
		lastValidPayload   []byte
		currentLegPayload  = requestPayload
		totalResponseBytes int64
		nextToken          string
		contTok            string
		sawCont            bool
		multiLeg           bool
	)
unaryLegLoop:
	for leg := 1; leg <= helps.AntigravityMaxContinuationLegs; leg++ {
		isContinuationLeg := leg > 1
		if isContinuationLeg {
			if usingAICode {
				// ContinuationToken is supported on v1internal CCPA only; route leg 2+ to v1internal.
				contReq, contPayload, ccpaBaseDoc, errCont := e.buildContinuationV1InternalRequest(reqCtx, auth, built, leg1BaseDoc, nextToken, selection.ID)
				if errCont != nil {
					err = errCont
					helps.RecordAPIResponseError(ctx, e.cfg, err)
					return resp, err
				}
				httpReq = contReq
				currentLegPayload = contPayload
				if ccpaBaseDoc != nil {
					leg1BaseDoc = ccpaBaseDoc
				}
				usingAICode = false
			} else {
				contPayload, errCont := buildContinuationV1InternalPayload(ctx, auth, built, leg1BaseDoc, nextToken, selection.ID)
				if errCont != nil {
					err = errCont
					helps.RecordAPIResponseError(ctx, e.cfg, err)
					return resp, err
				}
				currentLegPayload = contPayload
			}
		}

		maxRetries := helps.AntigravityMaxTPURetries
		if isContinuationLeg {
			maxRetries = helps.AntigravityMaxContinuationRetriesPerLeg
		}
		retried401 := false
		aicodeLocGen := uint64(0)
	unaryAttemptLoop:
		for attempt := 0; ; attempt++ {
			if usingAICode {
				aicodeLocGen = e.aicodeLocationBlockedGeneration(auth)
			}
			attemptReq := httpReq
			if attempt > 0 || isContinuationLeg {
				var errClone error
				attemptReq, errClone = helps.CloneAntigravityAttemptRequest(reqCtx, httpReq, currentLegPayload)
				if errClone != nil {
					err = errClone
					return resp, err
				}
			}
			cliproxyauth.RecordAntigravityBusinessExecutionAttempt(ctx, antigravityAuthID(auth))
			var errDo error
			httpResp, errDo = tracedClient.Do(attemptReq)
			if errDo != nil {
				if attempt < maxRetries && ctx.Err() == nil && !errors.Is(errDo, context.Canceled) && !errors.Is(errDo, context.DeadlineExceeded) && helps.IsAntigravityTPURetryableError(nil, errDo) {
					backoff := helps.AntigravityTPURetryBackoff(attempt, nil)
					if isContinuationLeg {
						backoff = helps.AntigravityContinuationRetryBackoff(attempt, nil)
					}
					log.Debugf("antigravity executor: same-auth retry %d/%d after transport error (leg=%d, backoff=%s)", attempt+1, maxRetries, leg, backoff)
					if errSleep := sleepFn(ctx, backoff); errSleep != nil {
						helps.RecordAPIResponseError(ctx, e.cfg, errSleep)
						if errors.Is(errSleep, context.Canceled) || errors.Is(errSleep, context.DeadlineExceeded) {
							return resp, errSleep
						}
						err = errSleep
						return resp, err
					}
					continue unaryAttemptLoop
				}
				helps.RecordAPIResponseError(ctx, e.cfg, errDo)
				if errors.Is(errDo, context.Canceled) || errors.Is(errDo, context.DeadlineExceeded) {
					return resp, errDo
				}
				err = errDo
				return resp, err
			}

			var (
				errRead       error
				bodyTruncated bool
			)
			if httpResp.StatusCode < http.StatusOK || httpResp.StatusCode >= http.StatusMultipleChoices {
				bodyBytes, bodyTruncated, errRead = readAntigravityErrorResponseBody(httpResp)
				if errRead == nil {
					rememberAntigravityAICodeWireDenial(auth, usingAICode, httpResp.StatusCode, bodyBytes, bodyTruncated)
				}
			} else {
				remainingLimit := totalResponseLimit - totalResponseBytes
				if remainingLimit < 0 {
					remainingLimit = 0
				}
				bodyBytes, errRead = io.ReadAll(io.LimitReader(httpResp.Body, remainingLimit+1))
				if errClose := httpResp.Body.Close(); errClose != nil {
					log.Errorf("antigravity executor: close response body error: %v", errClose)
				}
				if int64(len(bodyBytes)) > remainingLimit {
					bodyBytes = bodyBytes[:remainingLimit]
					bodyTruncated = true
				}
			}
			if errRead != nil {
				if (httpResp.StatusCode < http.StatusOK || httpResp.StatusCode >= http.StatusMultipleChoices) && ctx.Err() == nil && e.matchesRequestScopedStopRule(ctx, auth, httpResp.StatusCode, bodyBytes) {
					helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
					helps.AppendAPIResponseChunk(ctx, e.cfg, bodyBytes)
					err = e.applyAntigravityUpstreamStopError(ctx, auth, selection.ID, useCredits, replayScope, httpResp.StatusCode, httpResp.Header, bodyBytes, antigravityFailedAICodeToken(usingAICode, attemptReq))
					helps.RecordAPIResponseError(ctx, e.cfg, err)
					return resp, err
				}
				readBlocked := antigravityReadErrorRetryBlocked(httpResp.StatusCode, httpResp.Header, bodyBytes)
				if isContinuationLeg {
					readBlocked = antigravityContinuationReadErrorRetryBlocked(httpResp.StatusCode, httpResp.Header, bodyBytes)
				}
				if (httpResp.StatusCode < http.StatusOK || httpResp.StatusCode >= http.StatusMultipleChoices) && ctx.Err() == nil && !errors.Is(errRead, context.Canceled) && !errors.Is(errRead, context.DeadlineExceeded) && readBlocked {
					helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
					helps.AppendAPIResponseChunk(ctx, e.cfg, bodyBytes)
					err = e.applyAntigravityUpstreamError(ctx, auth, selection.ID, useCredits, replayScope, httpResp.StatusCode, httpResp.Header, antigravityReadErrFallbackBody(bodyBytes, errRead), antigravityFailedAICodeToken(usingAICode, attemptReq))
					if httpResp.StatusCode == http.StatusUnauthorized {
						err = annotateAntigravityUnauthorizedError(err, httpResp.StatusCode, retried401, usingAICode, httpResp.Header.Get("Content-Type"), bodyBytes, true)
					}
					helps.RecordAPIResponseError(ctx, e.cfg, err)
					return resp, err
				}
				if attempt < maxRetries && ctx.Err() == nil && !errors.Is(errRead, context.Canceled) && !errors.Is(errRead, context.DeadlineExceeded) && !readBlocked {
					var (
						canRetryRead bool
						backoff      time.Duration
					)
					if isContinuationLeg {
						var retryAfter *time.Duration
						canRetryRead, retryAfter = e.shouldAntigravityContinuationLegRetryWithErr(ctx, auth, httpResp.StatusCode, httpResp.Header, bodyBytes, errRead)
						if canRetryRead {
							backoff = helps.AntigravityContinuationRetryBackoff(attempt, retryAfter)
						}
					} else if helps.IsAntigravityTPURetryableError(nil, errRead) {
						canRetryRead = true
						backoff = helps.AntigravityTPURetryBackoff(attempt, nil)
					}
					if canRetryRead {
						log.Debugf("antigravity executor: same-auth retry %d/%d after body read error (leg=%d, backoff=%s)", attempt+1, maxRetries, leg, backoff)
						if errSleep := sleepFn(ctx, backoff); errSleep != nil {
							helps.RecordAPIResponseError(ctx, e.cfg, errSleep)
							if errors.Is(errSleep, context.Canceled) || errors.Is(errSleep, context.DeadlineExceeded) {
								return resp, errSleep
							}
							err = errSleep
							return resp, err
						}
						continue unaryAttemptLoop
					}
				}
				helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
				helps.AppendAPIResponseChunk(ctx, e.cfg, bodyBytes)
				helps.RecordAPIResponseError(ctx, e.cfg, errRead)
				err = errRead
				return resp, err
			}

			if httpResp.StatusCode < http.StatusOK || httpResp.StatusCode >= http.StatusMultipleChoices {
				if !isContinuationLeg && usingAICode && !aicodeFallbackUsed {
					if fbReason, okFB := e.shouldFallbackAICodeToV1InternalWithFlags(reqCtx, auth, built.aicodeExperimentFlags, httpResp.StatusCode, httpResp.StatusCode, bodyBytes); okFB {
						log.Debugf("antigravity executor: aicode returned %d %s for %s, falling back to v1internal", httpResp.StatusCode, fbReason, antigravityAuthID(auth))
						fbReq, fbPayload, fbUnfinalized, errFB := e.buildFallbackV1InternalRequest(reqCtx, auth, built)
						if errFB != nil {
							err = errFB
							return resp, err
						}
						httpReq = fbReq
						requestPayload = fbPayload
						currentLegPayload = fbPayload
						canonicalTranslated = fbPayload
						translated = fbPayload
						if len(fbUnfinalized) > 0 {
							leg1BaseDoc = ojson.NewDoc(fbUnfinalized)
						}
						usingAICode = false
						aicodeFallbackUsed = true
						retried401 = false
						reporter.SetTranslatedRequestMetadata(requestPayload, to.String())
						attempt = -1
						continue unaryAttemptLoop
					}
				}
				if httpResp.StatusCode == http.StatusUnauthorized && e.shouldAttemptAntigravity401RefreshRetry(ctx, auth, httpResp.Header.Get("Content-Type"), bodyBytes, bodyTruncated) {
					rejectedToken := antigravityBearerTokenFromRequest(attemptReq)
					if !retried401 {
						retried401 = true
						newToken, updatedAuth, errRefresh401 := e.forceRefreshAntigravityTokenOn401(ctx, auth, usingAICode, rejectedToken)
						if !usingAICode && updatedAuth != nil {
							auth = updatedAuth
							reporter.UpdateAccessTokenFingerprint(auth)
						}
						if errRefresh401 == nil && newToken != "" {
							if !usingAICode {
								prepared.token = newToken
								built.fallbackToken = newToken
							}
							refreshedReq, errClone := helps.CloneAntigravityAttemptRequest(reqCtx, httpReq, currentLegPayload)
							if errClone != nil {
								err = errClone
								return resp, err
							}
							refreshedReq.Header.Set("Authorization", "Bearer "+newToken)
							httpReq = refreshedReq
							attempt--
							continue unaryAttemptLoop
						}
						if ctx.Err() != nil && (errors.Is(errRefresh401, context.Canceled) || errors.Is(errRefresh401, context.DeadlineExceeded)) {
							err = errRefresh401
							helps.RecordAPIResponseError(ctx, e.cfg, err)
							return resp, err
						}
						if refreshErr, okReturn := antigravity401RefreshErrorToReturn(errRefresh401); okReturn {
							log.Warnf("antigravity executor: token refresh error after HTTP 401 (leg=%d): %v", leg, refreshErr)
							err = refreshErr
							helps.RecordAPIResponseError(ctx, e.cfg, err)
							return resp, err
						}
						log.Warnf("antigravity executor: token refresh after HTTP 401 failed (leg=%d): %v", leg, errRefresh401)
					} else if usingAICode {
						e.evictRejectedAICodeAccessToken(auth, rejectedToken)
					}
				}
				if isContinuationLeg && !e.matchesRequestScopedStopRule(ctx, auth, httpResp.StatusCode, bodyBytes) && isAntigravityUnaryContinuationBudgetExhausted(httpResp.StatusCode, bodyBytes) {
					log.Debugf("antigravity executor: unary continuation leg %d hit budget exhaustion (status=%d), converting to synthetic MAX_TOKENS", leg, httpResp.StatusCode)
					synthFrame := helps.SynthesizeAntigravityTerminalMaxTokensFrame(lastValidPayload, accumulatedUsage)
					rawPayloads = append(rawPayloads, synthFrame)
					multiLeg = true
					break unaryLegLoop
				}
				var (
					retryable  bool
					retryAfter *time.Duration
				)
				if isContinuationLeg {
					retryable, retryAfter = e.shouldAntigravityContinuationLegRetry(ctx, auth, httpResp.StatusCode, httpResp.Header, bodyBytes)
				} else {
					retryable, retryAfter = e.shouldAntigravitySameAuthMicroRetry(ctx, auth, httpResp.StatusCode, httpResp.Header, bodyBytes)
				}
				if retryable && attempt < maxRetries {
					backoff := helps.AntigravityTPURetryBackoff(attempt, retryAfter)
					if isContinuationLeg {
						backoff = helps.AntigravityContinuationRetryBackoff(attempt, retryAfter)
					}
					log.Debugf("antigravity executor: same-auth retry %d/%d on status %d (leg=%d, backoff=%s)", attempt+1, maxRetries, httpResp.StatusCode, leg, backoff)
					if errSleep := sleepFn(ctx, backoff); errSleep != nil {
						helps.RecordAPIResponseError(ctx, e.cfg, errSleep)
						if errors.Is(errSleep, context.Canceled) || errors.Is(errSleep, context.DeadlineExceeded) {
							return resp, errSleep
						}
						err = errSleep
						return resp, err
					}
					continue unaryAttemptLoop
				}
				helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
				helps.AppendAPIResponseChunk(ctx, e.cfg, bodyBytes)
				log.Debugf("antigravity executor: upstream error status: %d, body: %s", httpResp.StatusCode, helps.SummarizeErrorBody(httpResp.Header.Get("Content-Type"), bodyBytes))
				err = e.applyAntigravityUpstreamError(ctx, auth, selection.ID, useCredits, replayScope, httpResp.StatusCode, httpResp.Header, bodyBytes, antigravityFailedAICodeToken(usingAICode, attemptReq))
				err = annotateAntigravityUnauthorizedError(err, httpResp.StatusCode, retried401, usingAICode, httpResp.Header.Get("Content-Type"), bodyBytes, bodyTruncated)
				return resp, err
			}
			if bodyTruncated {
				helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
				helps.AppendAPIResponseChunk(ctx, e.cfg, bodyBytes)
				err = statusErr{code: http.StatusBadGateway, msg: fmt.Sprintf("antigravity response exceeded %d bytes", totalResponseLimit)}
				helps.RecordAPIResponseError(ctx, e.cfg, err)
				if len(accumulatedUsage) > 0 {
					antiDetail := helps.ParseAntigravityUsage(helps.InjectAntigravityUsageMetadata([]byte(`{"response":{}}`), accumulatedUsage))
					helps.ApplyGeminiRequestImageConfig(&antiDetail, canonicalTranslated)
					reporter.PublishFailureWithDetail(ctx, antiDetail, err)
				}
				return resp, err
			}

			// Surface any in-band JSON error payload on HTTP 2xx immediately with its
			// upstream status and 429/403/401/replay bookkeeping instead of clearing
			// credits failure state or falling through to translation.
			unwrappedBody := helps.UnwrapGoogleRPCErrorObjectBytes(bodyBytes)
			if errorResult, okErr := extractAntigravityInBandError(unwrappedBody); okErr {
				statusCode := antigravityInBandErrorStatusCode(errorResult)
				if !isContinuationLeg && usingAICode && !aicodeFallbackUsed {
					// Pass wire HTTP status 0 for HTTP 200 in-band errors so strict 06 §19.3
					// zero-ErrorInfo 403 PERMISSION_DENIED fallback never fires on HTTP 200.
					if fbReason, okFB := e.shouldFallbackAICodeToV1InternalWithFlags(reqCtx, auth, built.aicodeExperimentFlags, 0, statusCode, unwrappedBody); okFB {
						log.Debugf("antigravity executor: aicode in-band %d %s for %s, falling back to v1internal", statusCode, fbReason, antigravityAuthID(auth))
						fbReq, fbPayload, fbUnfinalized, errFB := e.buildFallbackV1InternalRequest(reqCtx, auth, built)
						if errFB != nil {
							err = errFB
							return resp, err
						}
						httpReq = fbReq
						requestPayload = fbPayload
						currentLegPayload = fbPayload
						canonicalTranslated = fbPayload
						translated = fbPayload
						if len(fbUnfinalized) > 0 {
							leg1BaseDoc = ojson.NewDoc(fbUnfinalized)
						}
						usingAICode = false
						aicodeFallbackUsed = true
						retried401 = false
						reporter.SetTranslatedRequestMetadata(requestPayload, to.String())
						attempt = -1
						continue unaryAttemptLoop
					}
				}
				if isContinuationLeg && !e.matchesRequestScopedStopRule(ctx, auth, statusCode, unwrappedBody) && isAntigravityUnaryContinuationBudgetExhausted(statusCode, unwrappedBody) {
					log.Debugf("antigravity executor: unary continuation leg %d hit in-band budget exhaustion (status=%d), converting to synthetic MAX_TOKENS", leg, statusCode)
					synthFrame := helps.SynthesizeAntigravityTerminalMaxTokensFrame(lastValidPayload, accumulatedUsage)
					rawPayloads = append(rawPayloads, synthFrame)
					multiLeg = true
					break unaryLegLoop
				}
				var (
					retryable  bool
					retryAfter *time.Duration
				)
				if isContinuationLeg {
					retryable, retryAfter = e.shouldAntigravityContinuationLegRetry(ctx, auth, statusCode, httpResp.Header, unwrappedBody)
				} else {
					retryable, retryAfter = e.shouldAntigravitySameAuthMicroRetry(ctx, auth, statusCode, httpResp.Header, unwrappedBody)
				}
				if retryable && attempt < maxRetries {
					backoff := helps.AntigravityTPURetryBackoff(attempt, retryAfter)
					if isContinuationLeg {
						backoff = helps.AntigravityContinuationRetryBackoff(attempt, retryAfter)
					}
					log.Debugf("antigravity executor: same-auth retry %d/%d on in-band status %d (leg=%d, backoff=%s)", attempt+1, maxRetries, statusCode, leg, backoff)
					if errSleep := sleepFn(ctx, backoff); errSleep != nil {
						helps.RecordAPIResponseError(ctx, e.cfg, errSleep)
						if errors.Is(errSleep, context.Canceled) || errors.Is(errSleep, context.DeadlineExceeded) {
							return resp, errSleep
						}
						err = errSleep
						return resp, err
					}
					continue unaryAttemptLoop
				}
				helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
				helps.AppendAPIResponseChunk(ctx, e.cfg, bodyBytes)
				log.Debugf("antigravity executor: upstream in-band error status: %d", statusCode)
				if usingAICode && statusCode == http.StatusUnauthorized && e.shouldAttemptAntigravity401RefreshRetry(ctx, auth, "application/json", unwrappedBody, false) {
					e.evictRejectedAICodeAccessToken(auth, antigravityBearerTokenFromRequest(attemptReq))
				}
				err = e.applyAntigravityUpstreamError(ctx, auth, selection.ID, useCredits, replayScope, statusCode, httpResp.Header, unwrappedBody, antigravityFailedAICodeToken(usingAICode, attemptReq))
				err = annotateAntigravityUnauthorizedError(err, statusCode, retried401, usingAICode, httpResp.Header.Get("Content-Type"), unwrappedBody, false)
				helps.RecordAPIResponseError(ctx, e.cfg, err)
				return resp, err
			}

			helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
			helps.AppendAPIResponseChunk(ctx, e.cfg, bodyBytes)
			lastOKHeaders = httpResp.Header.Clone()
			break unaryAttemptLoop
		}

		// Leg success
		totalResponseBytes += int64(len(bodyBytes))
		if usingAICode {
			e.clearAICodeLocationBlockedIfGeneration(auth, aicodeLocGen)
			bodyBytes = helps.FromAICodeGenerateContentPayload(bodyBytes)
		}
		if isContinuationLeg {
			if errLeg := validateAntigravityUnaryContinuationLegPayload(bodyBytes); errLeg != nil {
				err = errLeg
				helps.RecordAPIResponseError(ctx, e.cfg, err)
				if len(accumulatedUsage) > 0 {
					antiDetail := helps.ParseAntigravityUsage(helps.InjectAntigravityUsageMetadata([]byte(`{"response":{}}`), accumulatedUsage))
					helps.ApplyGeminiRequestImageConfig(&antiDetail, canonicalTranslated)
					reporter.PublishFailureWithDetail(ctx, antiDetail, err)
				}
				return cliproxyexecutor.Response{}, err
			}
		}
		helps.ObserveAntigravitySafetySignals(antigravityAuthID(auth), bodyBytes)
		reporter.ObserveResponseModel(bodyBytes)
		legContTok, legSawCont := helps.ExtractAntigravityContinuationToken(bodyBytes)
		if legSawCont && legContTok == "" {
			if rawUsage := helps.ExtractAntigravityUsageMetadataRaw(bodyBytes); len(rawUsage) > 0 {
				accumulatedUsage = helps.AccumulateAntigravityUsageMetadata(accumulatedUsage, rawUsage)
			}
			usageBody := bodyBytes
			if len(accumulatedUsage) > 0 {
				usageBody = helps.InjectAntigravityUsageMetadata(bodyBytes, accumulatedUsage)
			}
			antiDetail := helps.ParseAntigravityUsage(usageBody)
			helps.ApplyGeminiRequestImageConfig(&antiDetail, canonicalTranslated)
			err = statusErr{code: http.StatusBadGateway, msg: "upstream returned CONTINUATION finishReason without continuationToken"}
			helps.RecordAPIResponseError(ctx, e.cfg, err)
			reporter.PublishFailureWithDetail(ctx, antiDetail, err)
			return cliproxyexecutor.Response{}, err
		}
		if isNativePassthrough || (!legSawCont && !multiLeg) {
			contTok = legContTok
			sawCont = legSawCont
			break unaryLegLoop
		}

		multiLeg = true
		legPayload := bytes.Clone(bodyBytes)
		lastValidPayload = legPayload
		if rawUsage := helps.ExtractAntigravityUsageMetadataRaw(legPayload); len(rawUsage) > 0 {
			accumulatedUsage = helps.AccumulateAntigravityUsageMetadata(accumulatedUsage, rawUsage)
		}
		if legSawCont {
			rawPayloads = append(rawPayloads, helps.StripAntigravityIntermediateContinuationPayload(legPayload))
			if leg < helps.AntigravityMaxContinuationLegs {
				nextToken = legContTok
				log.Debugf("antigravity executor: resuming unary continuation leg %d/%d on same auth", leg+1, helps.AntigravityMaxContinuationLegs)
				continue unaryLegLoop
			}
			synthFrame := helps.SynthesizeAntigravityTerminalMaxTokensFrame(lastValidPayload, accumulatedUsage)
			rawPayloads = append(rawPayloads, synthFrame)
			break unaryLegLoop
		}
		rawPayloads = append(rawPayloads, legPayload)
		break unaryLegLoop
	}

	var rawResponseBody []byte
	if multiLeg {
		bodyBytes = e.convertStreamChunksToNonStream(rawPayloads)
		if len(accumulatedUsage) > 0 {
			bodyBytes = helps.InjectAntigravityUsageMetadata(bodyBytes, accumulatedUsage)
		}
		rawResponseBody = bodyBytes
		contTok = ""
		sawCont = false
	} else {
		rawResponseBody = bodyBytes
	}
	if _, zeroErrMsg, zeroOutput := helps.CheckGeminiZeroOutputNonStream(responseFormat, bodyBytes, true); zeroOutput {
		antiDetail := helps.ParseAntigravityUsage(bodyBytes)
		helps.ApplyGeminiRequestImageConfig(&antiDetail, canonicalTranslated)
		err = newGeminiZeroOutputStatusErr(zeroErrMsg)
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		reporter.PublishFailureWithDetail(ctx, antiDetail, err)
		return cliproxyexecutor.Response{}, err
	}
	if isNativePassthrough && contTok != "" {
		callerScope := cliproxysession.AntigravityContinuationCallerScope(helps.APIKeyFromContext(ctx), opts.Metadata, req.Metadata)
		cliproxysession.RememberAntigravityContinuationAuth(callerScope, contTok, antigravityAuthID(auth))
	}
	if !isKeepalive {
		if multiLeg {
			for _, rawChunk := range rawPayloads {
				recordAntigravityResponseThoughtSignatures(ctx, auth, rawChunk)
			}
		}
		recordAntigravityResponseThoughtSignatures(ctx, auth, rawResponseBody)
	}
	bodyBytes = e.resolveWebSearchGroundingURLs(ctx, auth, baseURL, prepared.token, from, originalPayload, translated, bodyBytes)
	var param any
	converted := sdktranslator.TranslateNonStream(ctx, to, responseFormat, req.Model, helps.ApplyPatchOriginalRequest(req, opts), translated, bodyBytes, &param)
	if helps.ApplyPatchTranslationError(param) != nil || len(converted) == 0 {
		return cliproxyexecutor.Response{}, statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage}
	}
	if errPayload, okErr := helps.TranslatedClaudeErrorPayload(responseFormat, converted); okErr {
		err = newGeminiTranslatedClaudeErrorStatusErr(errPayload)
		antiDetail := helps.ParseAntigravityUsage(bodyBytes)
		helps.ApplyGeminiRequestImageConfig(&antiDetail, canonicalTranslated)
		reporter.PublishFailureWithDetail(ctx, antiDetail, err)
		return cliproxyexecutor.Response{}, err
	}
	if isAntigravityPublicCompaction(ctx) {
		if errCompaction := validateAntigravityPublicCompactionSummary(converted); errCompaction != nil {
			err = errCompaction
			antiDetail := helps.ParseAntigravityUsage(bodyBytes)
			helps.ApplyGeminiRequestImageConfig(&antiDetail, canonicalTranslated)
			helps.RecordAPIResponseError(ctx, e.cfg, err)
			reporter.PublishFailureWithDetail(ctx, antiDetail, err)
			return cliproxyexecutor.Response{}, err
		}
	}
	if len(replayRequestPayload) == 0 {
		replayRequestPayload = canonicalTranslated
	}
	settleAntigravityUnaryContinuationReplay(ctx, antigravitySignatureOwnershipScope(auth), incomingContToken, isNativePassthrough, sawCont, contTok, replayScope, replayRequestPayload, rawResponseBody)
	if useCredits {
		clearAntigravityCreditsFailureState(auth)
	}
	antiDetail := helps.ParseAntigravityUsage(bodyBytes)
	helps.ApplyGeminiRequestImageConfig(&antiDetail, canonicalTranslated)
	reporter.Publish(ctx, antiDetail)
	if responseFormat == sdktranslator.FormatOpenAIResponse {
		converted = helps.EnsureResponsesUsageDetails(converted)
	}
	respHeaders := lastOKHeaders.Clone()
	if respHeaders == nil && httpResp != nil {
		respHeaders = httpResp.Header.Clone()
	}
	resp = cliproxyexecutor.Response{Payload: converted, Headers: respHeaders}
	reporter.EnsurePublished(ctx)
	return resp, nil
}

type antigravityPublicCompactionKey struct{}

type antigravityPublicCompactionReplaySessionKey struct{}

func withAntigravityPublicCompaction(ctx context.Context, replaySessionKey string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx = context.WithValue(ctx, antigravityPublicCompactionKey{}, true)
	if replaySessionKey = strings.TrimSpace(replaySessionKey); replaySessionKey != "" {
		ctx = context.WithValue(ctx, antigravityPublicCompactionReplaySessionKey{}, replaySessionKey)
	}
	return ctx
}

func isAntigravityPublicCompaction(ctx context.Context) bool {
	return ctx != nil && ctx.Value(antigravityPublicCompactionKey{}) == true
}

func antigravityPublicCompactionReplaySessionKeyFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if value, ok := ctx.Value(antigravityPublicCompactionReplaySessionKey{}).(string); ok {
		return strings.TrimSpace(value)
	}
	return ""
}

// A summary can carry only inert function declarations. Payload rules remain
// authoritative: an unsafe override aborts the request instead of being changed.
func validateAntigravityCompactionTools(doc *ojson.Doc) error {
	if doc == nil {
		return nil
	}
	if !helps.AntigravityCompactionToolsSafe(doc) {
		return statusErr{code: http.StatusBadRequest, msg: "antigravity compaction requires unambiguous, disabled tool controls", requestScoped: true, requestStop: true}
	}
	return nil
}

func validateAntigravityCompactionSummaryOutput(payload []byte) error {
	for _, path := range []string{"output", "response.output"} {
		if output := ojson.GetBytesNoCopy(payload, path); output.IsArray() {
			for _, item := range output.Array() {
				switch item.Get("type").Str {
				case "message", "reasoning":
				default:
					return statusErr{code: http.StatusBadGateway, msg: "antigravity compaction returned a non-summary output item", requestStop: true}
				}
			}
		}
	}
	return nil
}

func validateAntigravityPublicCompactionSummary(payload []byte) error {
	if errTools := validateAntigravityCompactionSummaryOutput(payload); errTools != nil {
		return errTools
	}
	if errStatus := helps.ValidateResponsesCompactionSummaryStatus(payload); errStatus != nil {
		return statusErr{code: http.StatusBadGateway, msg: errStatus.Error()}
	}
	if _, errExtract := helps.ExtractAntigravitySummaryText(payload); errExtract != nil {
		return statusErr{code: http.StatusBadGateway, msg: fmt.Errorf("extract summary: %w", errExtract).Error()}
	}
	return nil
}

func (e *AntigravityExecutor) executeCompaction(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (resp cliproxyexecutor.Response, err error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	payload := helps.ResponsesCompactionSourcePayload(req, opts)
	decision := helps.EvaluatePluginCompaction(ctx, e.Identifier(), req, opts, baseModel, payload)
	if errReject := helps.PluginCompactionRejectionError(decision); errReject != nil {
		return resp, errReject
	}
	if helps.PluginCompactionHasTakeover(decision) {
		return helps.BuildPluginCompactionResponse(ctx, nil, auth, e.Identifier(), req, opts, baseModel, decision)
	}

	replaySessionKey := antigravityReasoningReplayClientSessionKey(ctx, req, opts)
	summaryPayload, errPrep := helps.PreparePluginOrDefaultCompactionSummaryPayload(payload, baseModel, decision, true)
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

	summaryResp, errSummary := e.Execute(withAntigravityPublicCompaction(ctx, replaySessionKey), auth, summaryReq, summaryOpts)
	if errSummary != nil {
		return resp, errSummary
	}
	if errTools := validateAntigravityCompactionSummaryOutput(summaryResp.Payload); errTools != nil {
		return resp, errTools
	}

	respBytes, errBuild := helps.BuildResponsesCompactionResponseFromSummaryWithHooks(ctx, e.Identifier(), req.Model, baseModel, opts, decision, summaryResp.Payload)
	if errBuild != nil {
		errCompaction := statusErr{code: http.StatusBadGateway, msg: errBuild.Error()}
		helps.RecordAPIResponseError(ctx, e.cfg, errCompaction)
		return resp, errCompaction
	}
	return cliproxyexecutor.Response{
		Payload: respBytes,
		Headers: helps.MergeCompactionHeaders(summaryResp.Headers, decision.Headers),
	}, nil
}

// executeClaudeNonStream performs a claude non-streaming request to the Antigravity API.
func (e *AntigravityExecutor) executeClaudeNonStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (resp cliproxyexecutor.Response, err error) {
	return e.executeClaudeNonStreamWithPrepared(ctx, auth, req, opts, nil)
}

func (e *AntigravityExecutor) executeClaudeNonStreamWithPrepared(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, prePrepared *antigravityPreparedRequest) (resp cliproxyexecutor.Response, err error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	if antigravityInTOSPause(e.cfg, auth) {
		return resp, newAntigravityTOSPauseStatusErr()
	}

	reporter := helps.NewExecutorUsageReporter(ctx, e, baseModel, auth)

	from := opts.SourceFormat
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	to := sdktranslator.FromString("antigravity")

	var (
		prepared   antigravityPreparedRequest
		errPrepare error
	)
	if prePrepared != nil {
		prepared = *prePrepared
	} else {
		prepared, errPrepare = e.prepareAntigravityRequest(ctx, auth, req, opts, baseModel, true, false)
	}
	if !prepared.cooldownRejected {
		defer reporter.TrackFailure(ctx, &err)
	}
	if errPrepare != nil {
		return resp, errPrepare
	}
	if prepared.auth != auth {
		auth = prepared.auth
		reporter.UpdateAccessTokenFingerprint(auth)
	}
	ctx = cache.WithSignatureCacheScope(ctx, antigravitySignatureCacheScope(auth))
	originalPayload, translated := prepared.originalPayload, prepared.translated
	req.Payload = originalPayload
	selection := prepared.model
	if selection.ID != baseModel {
		reporter.SetAttemptModel(selection.ID)
	}
	doc := ojson.NewDoc(translated)
	incomingContToken := helps.ExtractAntigravityRequestContinuationTokenDoc(doc)
	isContinuationReq := incomingContToken != ""
	if !isContinuationReq {
		if errThinking := helps.ApplyAntigravityRequestThinkingDocContext(ctx, doc, req, opts, selection); errThinking != nil {
			return resp, errThinking
		}
	}

	finalize := helps.NewPayloadFinalizerWithSourceModels(e.cfg, e.Identifier(), selection.ID, "antigravity", "request", prepared.originalTranslated, req, opts, baseModel)
	ctx = helps.WithPayloadFinalizer(ctx, finalize)
	e.obfuscateSensitiveWordsDoc(doc)
	scrubAntigravityThoughtSignaturesDoc(ctx, doc, auth, selection.ID, opts, req)
	sanitizeAntigravityGeminiRequestSignaturesDocContext(ctx, selection.ID, doc)

	useCredits := cliproxyauth.AntigravityCreditsRequested(ctx) && antigravityCreditsRetryEnabled(e.cfg)

	baseURL := resolveAntigravityRequestBaseURL(auth)
	httpClient, releaseTurn := newAntigravityTurnClient(ctx, e.cfg, auth)
	defer releaseTurn()
	httpClient = reporter.TrackHTTPClient(httpClient)
	httpClient = withAntigravityUserProjectRedirectGuard(httpClient, auth)

	// Credential retry rounds are owned by the conductor. Perform one upstream
	// request per credential so request-retry is not consumed twice.
	if useCredits {
		if injectEnabledCreditTypesDoc(doc) {
			helps.MarkCreditsUsed(ctx)
		}
	}
	isKeepalive := isAntigravityPromptCacheKeepaliveDoc(doc) || isAntigravityPromptCacheKeepalivePayload(originalPayload)
	replayScope := antigravityReasoningReplayScope{}
	if !isKeepalive && !isContinuationReq && antigravityUsesReasoningReplayCache(selection.ID) {
		if isAntigravityPublicCompaction(ctx) {
			if _, errReplay := prepareAntigravityGeminiCompactionReasoningReplayPayloadDoc(ctx, selection.ID, req, opts, doc); errReplay != nil {
				err = errReplay
				return resp, err
			}
		} else {
			var errReplay error
			replayScope, _, errReplay = prepareAntigravityGeminiReasoningReplayPayloadDoc(ctx, selection.ID, req, opts, doc)
			if errReplay != nil {
				err = errReplay
				return resp, err
			}
		}
		// Scrub again after reasoning replay in case a cached replay entry restored a
		// thoughtSignature whose ownership lease has expired or was never recorded.
		scrubAntigravityThoughtSignaturesDoc(ctx, doc, auth, selection.ID, opts, req)
	}
	ensureAntigravityGeminiBoundaryUserContentDoc(selection.ID, doc)
	var replayRequestPayload []byte
	if replayScope.valid() {
		replayRequestPayload, _ = antigravityReplayRequestEnvelopeFromDoc(doc)
	}
	isNativePassthrough := helps.IsAntigravityNativeContinuationPassthrough(responseFormat)
	reqCtx := withAntigravityRequestOptions(ctx, opts, req)
	built, errReq := e.buildRequestForModelDocRouted(reqCtx, auth, prepared.token, selection.AntigravityModelSelection, doc, true, opts.Alt, baseURL, !isNativePassthrough, helps.AntigravitySessionIDForAuth(antigravityAuthID(auth), opts.Metadata, req.Metadata))
	if errReq != nil {
		err = errReq
		return resp, err
	}
	httpReq := built.httpReq
	requestPayload := built.payload
	leg1UnfinalizedBase := built.unfinalizedBase
	canonicalTranslated := built.canonicalPayload()
	usingAICode := built.usingAICode
	aicodeFallbackUsed := false
	translated = canonicalTranslated
	reporter.SetTranslatedRequestMetadata(requestPayload, to.String())

	if len(replayRequestPayload) == 0 {
		replayRequestPayload = canonicalTranslated
	}
	tracedClient := helps.WithAntigravityHTTPClientTrace(httpClient, auth, "generate")
	sleepFn := antigravityTPURetrySleep
	var leg1BaseDoc *ojson.Doc
	if len(leg1UnfinalizedBase) > 0 {
		leg1BaseDoc = ojson.NewDoc(leg1UnfinalizedBase)
	}
	sigOwnershipScope := antigravitySignatureOwnershipScope(auth)
	var replayAccumulator *antigravityReasoningReplayAccumulator
	if isContinuationReq && incomingContToken != "" {
		replayAccumulator = peekAntigravityPendingContinuationReplay(sigOwnershipScope, incomingContToken)
		if replayAccumulator != nil {
			// Require output observed during the current request before implicit clean-EOF
			// completion can fire; an explicit terminal finishReason still marks terminal.
			replayAccumulator.observedOutput = false
		}
	}
	if replayAccumulator == nil {
		replayAccumulator = newAntigravityReasoningReplayAccumulator(replayScope, replayRequestPayload)
	}
	var (
		httpResp          *http.Response
		lastOKHeaders     http.Header
		rawPayloads       [][]byte
		pendingFilterMsg  string
		sseJSON           *helps.SSEJSONAssembler
		accumulatedUsage  []byte
		usedMultipleLegs  bool
		lastValidPayload  []byte
		currentLegPayload = requestPayload
		nextToken         string
		contTok           string
		sawCont           bool
	)
claudeLegLoop:
	for leg := 1; leg <= helps.AntigravityMaxContinuationLegs; leg++ {
		isContinuationLeg := leg > 1
		usedMultipleLegs = isContinuationLeg
		if isContinuationLeg {
			if usingAICode {
				// ContinuationToken is supported on v1internal CCPA only; route leg 2+ to v1internal.
				contReq, contPayload, ccpaBaseDoc, errCont := e.buildContinuationV1InternalRequest(reqCtx, auth, built, leg1BaseDoc, nextToken, selection.ID)
				if errCont != nil {
					err = errCont
					helps.RecordAPIResponseError(ctx, e.cfg, err)
					reporter.PublishFailure(ctx, err)
					return cliproxyexecutor.Response{}, err
				}
				httpReq = contReq
				currentLegPayload = contPayload
				if ccpaBaseDoc != nil {
					leg1BaseDoc = ccpaBaseDoc
				}
				usingAICode = false
			} else {
				contPayload, errCont := buildContinuationV1InternalPayload(ctx, auth, built, leg1BaseDoc, nextToken, selection.ID)
				if errCont != nil {
					err = errCont
					helps.RecordAPIResponseError(ctx, e.cfg, err)
					reporter.PublishFailure(ctx, err)
					return cliproxyexecutor.Response{}, err
				}
				currentLegPayload = contPayload
			}
		}
		maxRetries := helps.AntigravityMaxTPURetries
		if isContinuationLeg {
			maxRetries = helps.AntigravityMaxContinuationRetriesPerLeg
		}
		var (
			legRawPayloads       [][]byte
			legPendingPayload    []byte
			legPendingFilterMsg  string
			legUsageRaw          []byte
			legContinuationToken string
			legSawContinuation   bool
			legSawTerminalFinish bool
			legLastPayload       []byte
		)
		legRetried401 := false
		aicodeLocGen := uint64(0)
	claudeAttemptLoop:
		for attempt := 0; ; attempt++ {
			if usingAICode {
				aicodeLocGen = e.aicodeLocationBlockedGeneration(auth)
			}
			attemptReq := httpReq
			if attempt > 0 || isContinuationLeg {
				var errClone error
				attemptReq, errClone = helps.CloneAntigravityAttemptRequest(reqCtx, httpReq, currentLegPayload)
				if errClone != nil {
					err = errClone
					return resp, err
				}
			}
			cliproxyauth.RecordAntigravityBusinessExecutionAttempt(ctx, antigravityAuthID(auth))
			var errDo error
			httpResp, errDo = tracedClient.Do(attemptReq)
			if errDo != nil {
				if attempt < maxRetries && ctx.Err() == nil && !errors.Is(errDo, context.Canceled) && !errors.Is(errDo, context.DeadlineExceeded) && helps.IsAntigravityTPURetryableError(nil, errDo) {
					backoff := helps.AntigravityTPURetryBackoff(attempt, nil)
					if isContinuationLeg {
						backoff = helps.AntigravityContinuationRetryBackoff(attempt, nil)
					}
					log.Debugf("antigravity executor: same-auth retry %d/%d after transport error (leg=%d, backoff=%s)", attempt+1, maxRetries, leg, backoff)
					if errSleep := sleepFn(ctx, backoff); errSleep != nil {
						helps.RecordAPIResponseError(ctx, e.cfg, errSleep)
						if errors.Is(errSleep, context.Canceled) || errors.Is(errSleep, context.DeadlineExceeded) {
							return resp, errSleep
						}
						err = errSleep
						return resp, err
					}
					continue
				}
				helps.RecordAPIResponseError(ctx, e.cfg, errDo)
				if errors.Is(errDo, context.Canceled) || errors.Is(errDo, context.DeadlineExceeded) {
					return resp, errDo
				}
				err = errDo
				return resp, err
			}
			if httpResp.StatusCode < http.StatusOK || httpResp.StatusCode >= http.StatusMultipleChoices {
				bodyBytes, bodyTruncated, errRead := readAntigravityErrorResponseBody(httpResp)
				if errRead == nil {
					rememberAntigravityAICodeWireDenial(auth, usingAICode, httpResp.StatusCode, bodyBytes, bodyTruncated)
				}
				if errRead != nil {
					if ctx.Err() == nil && e.matchesRequestScopedStopRule(ctx, auth, httpResp.StatusCode, bodyBytes) {
						helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
						helps.AppendAPIResponseChunk(ctx, e.cfg, bodyBytes)
						err = e.applyAntigravityUpstreamStopError(ctx, auth, selection.ID, useCredits, replayScope, httpResp.StatusCode, httpResp.Header, bodyBytes, antigravityFailedAICodeToken(usingAICode, attemptReq))
						helps.RecordAPIResponseError(ctx, e.cfg, err)
						return resp, err
					}
					readBlocked := antigravityReadErrorRetryBlocked(httpResp.StatusCode, httpResp.Header, bodyBytes)
					if isContinuationLeg {
						readBlocked = antigravityContinuationReadErrorRetryBlocked(httpResp.StatusCode, httpResp.Header, bodyBytes)
					}
					if ctx.Err() == nil && !errors.Is(errRead, context.Canceled) && !errors.Is(errRead, context.DeadlineExceeded) && readBlocked {
						helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
						helps.AppendAPIResponseChunk(ctx, e.cfg, bodyBytes)
						err = e.applyAntigravityUpstreamError(ctx, auth, selection.ID, useCredits, replayScope, httpResp.StatusCode, httpResp.Header, antigravityReadErrFallbackBody(bodyBytes, errRead), antigravityFailedAICodeToken(usingAICode, attemptReq))
						if httpResp.StatusCode == http.StatusUnauthorized {
							err = annotateAntigravityUnauthorizedError(err, httpResp.StatusCode, legRetried401, usingAICode, httpResp.Header.Get("Content-Type"), bodyBytes, true)
						}
						helps.RecordAPIResponseError(ctx, e.cfg, err)
						return resp, err
					}
					if attempt < maxRetries && ctx.Err() == nil && !errors.Is(errRead, context.Canceled) && !errors.Is(errRead, context.DeadlineExceeded) && !readBlocked {
						var canRetryRead bool
						var backoff time.Duration
						if isContinuationLeg {
							var retryAfter *time.Duration
							canRetryRead, retryAfter = e.shouldAntigravityContinuationLegRetryWithErr(ctx, auth, httpResp.StatusCode, httpResp.Header, bodyBytes, errRead)
							if canRetryRead {
								backoff = helps.AntigravityContinuationRetryBackoff(attempt, retryAfter)
							}
						} else if helps.IsAntigravityTPURetryableError(nil, errRead) {
							canRetryRead = true
							backoff = helps.AntigravityTPURetryBackoff(attempt, nil)
						}
						if canRetryRead {
							log.Debugf("antigravity executor: same-auth retry %d/%d after error body read failure (leg=%d, backoff=%s)", attempt+1, maxRetries, leg, backoff)
							if errSleep := sleepFn(ctx, backoff); errSleep != nil {
								helps.RecordAPIResponseError(ctx, e.cfg, errSleep)
								if errors.Is(errSleep, context.Canceled) || errors.Is(errSleep, context.DeadlineExceeded) {
									return resp, errSleep
								}
								err = errSleep
								return resp, err
							}
							continue
						}
					}
					helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
					helps.AppendAPIResponseChunk(ctx, e.cfg, bodyBytes)
					helps.RecordAPIResponseError(ctx, e.cfg, errRead)
					if errors.Is(errRead, context.Canceled) || errors.Is(errRead, context.DeadlineExceeded) {
						err = errRead
						return resp, err
					}
					if errCtx := ctx.Err(); errCtx != nil {
						err = errCtx
						return resp, err
					}
					err = errRead
					return resp, err
				}
				if !isContinuationLeg && usingAICode && !aicodeFallbackUsed {
					if fbReason, okFB := e.shouldFallbackAICodeToV1InternalWithFlags(reqCtx, auth, built.aicodeExperimentFlags, httpResp.StatusCode, httpResp.StatusCode, bodyBytes); okFB {
						log.Debugf("antigravity executor: aicode returned %d %s for %s, falling back to v1internal", httpResp.StatusCode, fbReason, antigravityAuthID(auth))
						fbReq, fbPayload, fbUnfinalized, errFB := e.buildFallbackV1InternalRequest(reqCtx, auth, built)
						if errFB != nil {
							err = errFB
							return resp, err
						}
						httpReq = fbReq
						requestPayload = fbPayload
						currentLegPayload = fbPayload
						canonicalTranslated = fbPayload
						translated = fbPayload
						if len(fbUnfinalized) > 0 {
							leg1BaseDoc = ojson.NewDoc(fbUnfinalized)
						}
						usingAICode = false
						aicodeFallbackUsed = true
						legRetried401 = false
						reporter.SetTranslatedRequestMetadata(requestPayload, to.String())
						attempt = -1
						continue claudeAttemptLoop
					}
				}
				if httpResp.StatusCode == http.StatusUnauthorized && e.shouldAttemptAntigravity401RefreshRetry(ctx, auth, httpResp.Header.Get("Content-Type"), bodyBytes, bodyTruncated) {
					rejectedToken := antigravityBearerTokenFromRequest(attemptReq)
					if !legRetried401 {
						legRetried401 = true
						newToken, updatedAuth, errRefresh401 := e.forceRefreshAntigravityTokenOn401(ctx, auth, usingAICode, rejectedToken)
						if !usingAICode && updatedAuth != nil {
							auth = updatedAuth
							reporter.UpdateAccessTokenFingerprint(auth)
						}
						if errRefresh401 == nil && newToken != "" {
							if !usingAICode {
								prepared.token = newToken
							}
							refreshedReq, errClone := helps.CloneAntigravityAttemptRequest(reqCtx, httpReq, currentLegPayload)
							if errClone != nil {
								err = errClone
								return resp, err
							}
							refreshedReq.Header.Set("Authorization", "Bearer "+newToken)
							httpReq = refreshedReq
							attempt--
							continue claudeAttemptLoop
						}
						if ctx.Err() != nil && (errors.Is(errRefresh401, context.Canceled) || errors.Is(errRefresh401, context.DeadlineExceeded)) {
							err = errRefresh401
							helps.RecordAPIResponseError(ctx, e.cfg, err)
							return resp, err
						}
						if refreshErr, okReturn := antigravity401RefreshErrorToReturn(errRefresh401); okReturn {
							log.Warnf("antigravity executor: token refresh error after HTTP 401 (leg=%d): %v", leg, refreshErr)
							err = refreshErr
							helps.RecordAPIResponseError(ctx, e.cfg, err)
							return resp, err
						}
						log.Warnf("antigravity executor: token refresh after HTTP 401 failed (leg=%d): %v", leg, errRefresh401)
					} else if usingAICode {
						e.evictRejectedAICodeAccessToken(auth, rejectedToken)
					}
				}
				if isContinuationLeg && !e.matchesRequestScopedStopRule(ctx, auth, httpResp.StatusCode, bodyBytes) && helps.IsAntigravityContinuationBudgetExhaustedError(httpResp.StatusCode, bodyBytes) {
					log.Debugf("antigravity executor: non-stream continuation leg %d hit budget exhaustion (status=%d), converting to synthetic MAX_TOKENS", leg, httpResp.StatusCode)
					synthFrame := helps.SynthesizeAntigravityTerminalMaxTokensFrame(lastValidPayload, accumulatedUsage)
					if replayAccumulator != nil {
						replayAccumulator.ObserveSSELine(synthFrame)
					}
					rawPayloads = append(rawPayloads, synthFrame)
					break claudeLegLoop
				}
				var retryable bool
				var retryAfter *time.Duration
				if isContinuationLeg {
					retryable, retryAfter = e.shouldAntigravityContinuationLegRetry(ctx, auth, httpResp.StatusCode, httpResp.Header, bodyBytes)
				} else {
					retryable, retryAfter = e.shouldAntigravitySameAuthMicroRetry(ctx, auth, httpResp.StatusCode, httpResp.Header, bodyBytes)
				}
				if retryable && attempt < maxRetries {
					backoff := helps.AntigravityTPURetryBackoff(attempt, retryAfter)
					if isContinuationLeg {
						backoff = helps.AntigravityContinuationRetryBackoff(attempt, retryAfter)
					}
					log.Debugf("antigravity executor: same-auth retry %d/%d on status %d (leg=%d, backoff=%s)", attempt+1, maxRetries, httpResp.StatusCode, leg, backoff)
					if errSleep := sleepFn(ctx, backoff); errSleep != nil {
						helps.RecordAPIResponseError(ctx, e.cfg, errSleep)
						if errors.Is(errSleep, context.Canceled) || errors.Is(errSleep, context.DeadlineExceeded) {
							return resp, errSleep
						}
						err = errSleep
						return resp, err
					}
					continue
				}
				helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
				helps.AppendAPIResponseChunk(ctx, e.cfg, bodyBytes)
				err = e.applyAntigravityUpstreamError(ctx, auth, selection.ID, useCredits, replayScope, httpResp.StatusCode, httpResp.Header, bodyBytes, antigravityFailedAICodeToken(usingAICode, attemptReq))
				err = annotateAntigravityUnauthorizedError(err, httpResp.StatusCode, legRetried401, usingAICode, httpResp.Header.Get("Content-Type"), bodyBytes, bodyTruncated)
				return resp, err
			}
			helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())

			legRawPayloads = nil
			legPendingPayload = nil
			legPendingFilterMsg = ""
			legUsageRaw = nil
			legContinuationToken = ""
			legSawContinuation = false
			legSawTerminalFinish = false
			legLastPayload = nil
			sseJSON = helps.NewSSEJSONAssembler(streamScannerBuffer)
			scanner := bufio.NewScanner(httpResp.Body)
			scanner.Buffer(nil, streamScannerBuffer)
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
				for _, payload := range frames {
					// Surface any mid-stream JSON error frame on HTTP 200 immediately with its
					// upstream status and 429/TOS/replay bookkeeping instead of letting it
					// degrade into a synthetic zero-output 502 or truncated HTTP 200 response.
					unwrappedPayload := helps.UnwrapGoogleRPCErrorObjectBytes(payload)
					if errorResult, okErr := extractAntigravityInBandError(unwrappedPayload); okErr {
						statusCode := antigravityInBandErrorStatusCode(errorResult)
						if errClose := httpResp.Body.Close(); errClose != nil {
							log.Errorf("antigravity executor: close response body error: %v", errClose)
						}
						// Non-stream Claude aggregation emits nothing downstream until completion,
						// so fallback remains safe even if earlier metadata frames were buffered.
						if !isContinuationLeg && usingAICode && !aicodeFallbackUsed {
							// Pass wire HTTP status 0 for HTTP 200 in-band SSE frames so strict
							// 06 §19.3 zero-ErrorInfo 403 PERMISSION_DENIED fallback never fires on HTTP 200.
							if fbReason, okFB := e.shouldFallbackAICodeToV1InternalWithFlags(reqCtx, auth, built.aicodeExperimentFlags, 0, statusCode, unwrappedPayload); okFB {
								log.Debugf("antigravity executor: aicode in-band %d %s for %s, falling back to v1internal", statusCode, fbReason, antigravityAuthID(auth))
								fbReq, fbPayload, fbUnfinalized, errFB := e.buildFallbackV1InternalRequest(reqCtx, auth, built)
								if errFB != nil {
									err = errFB
									return resp, err
								}
								httpReq = fbReq
								requestPayload = fbPayload
								currentLegPayload = fbPayload
								canonicalTranslated = fbPayload
								translated = fbPayload
								if len(fbUnfinalized) > 0 {
									leg1BaseDoc = ojson.NewDoc(fbUnfinalized)
								}
								usingAICode = false
								aicodeFallbackUsed = true
								legRetried401 = false
								reporter.SetTranslatedRequestMetadata(requestPayload, to.String())
								attempt = -1
								continue claudeAttemptLoop
							}
						}
						if isContinuationLeg && !e.matchesRequestScopedStopRule(ctx, auth, statusCode, unwrappedPayload) && helps.IsAntigravityContinuationBudgetExhaustedError(statusCode, unwrappedPayload) {
							for _, p := range legRawPayloads {
								if replayAccumulator != nil {
									replayAccumulator.ObserveSSELine(p)
								}
								rawPayloads = append(rawPayloads, helps.StripAntigravityIntermediateContinuationPayload(p))
							}
							accumulatedUsage = helps.AccumulateAntigravityUsageMetadata(accumulatedUsage, legUsageRaw)
							log.Debugf("antigravity executor: non-stream continuation leg %d hit in-band budget exhaustion (status=%d), converting to synthetic MAX_TOKENS", leg, statusCode)
							synthFrame := helps.SynthesizeAntigravityTerminalMaxTokensFrame(lastValidPayload, accumulatedUsage)
							if replayAccumulator != nil {
								replayAccumulator.ObserveSSELine(synthFrame)
							}
							rawPayloads = append(rawPayloads, synthFrame)
							break claudeLegLoop
						}
						var retryable bool
						var retryAfter *time.Duration
						if isContinuationLeg {
							retryable, retryAfter = e.shouldAntigravityContinuationLegRetry(ctx, auth, statusCode, nil, unwrappedPayload)
						} else {
							retryable, retryAfter = e.shouldAntigravitySameAuthMicroRetry(ctx, auth, statusCode, nil, unwrappedPayload)
						}
						if retryable && attempt < maxRetries {
							backoff := helps.AntigravityTPURetryBackoff(attempt, retryAfter)
							if isContinuationLeg {
								backoff = helps.AntigravityContinuationRetryBackoff(attempt, retryAfter)
							}
							log.Debugf("antigravity executor: same-auth retry %d/%d on in-band status %d (leg=%d, backoff=%s)", attempt+1, maxRetries, statusCode, leg, backoff)
							if errSleep := sleepFn(ctx, backoff); errSleep != nil {
								helps.RecordAPIResponseError(ctx, e.cfg, errSleep)
								if errors.Is(errSleep, context.Canceled) || errors.Is(errSleep, context.DeadlineExceeded) {
									return resp, errSleep
								}
								err = errSleep
								return resp, err
							}
							continue claudeAttemptLoop
						}
						if usingAICode && statusCode == http.StatusUnauthorized && e.shouldAttemptAntigravity401RefreshRetry(ctx, auth, "application/json", unwrappedPayload, false) {
							e.evictRejectedAICodeAccessToken(auth, antigravityBearerTokenFromRequest(attemptReq))
						}
						err = e.applyAntigravityUpstreamError(ctx, auth, selection.ID, useCredits, replayScope, statusCode, antigravityInBandSSEHeaders(httpResp.Header), unwrappedPayload, antigravityFailedAICodeToken(usingAICode, attemptReq))
						err = annotateAntigravityUnauthorizedError(err, statusCode, legRetried401, usingAICode, "application/json", unwrappedPayload, false)
						helps.RecordAPIResponseError(ctx, e.cfg, err)
						reporter.PublishFailure(ctx, err)
						return resp, err
					}
					if usingAICode {
						e.clearAICodeLocationBlockedIfGeneration(auth, aicodeLocGen)
						payload = helps.FromAICodeGenerateContentPayload(payload)
					}
					helps.ObserveAntigravitySafetySignals(antigravityAuthID(auth), payload)
					legLastPayload = bytes.Clone(payload)
					lastValidPayload = legLastPayload
					if lastOKHeaders == nil || len(legRawPayloads) == 0 {
						lastOKHeaders = httpResp.Header.Clone()
					}
					if rawUsage := helps.ExtractAntigravityUsageMetadataRaw(payload); len(rawUsage) > 0 {
						legUsageRaw = rawUsage
					}
					if helps.HasTerminalAntigravityFinishReason(payload) {
						legSawTerminalFinish = true
						legSawContinuation = false
						legContinuationToken = ""
					} else if !legSawTerminalFinish {
						tok, isCont := helps.ExtractAntigravityContinuationToken(payload)
						if tok != "" {
							legContinuationToken = tok
						}
						if isCont {
							legSawContinuation = true
						}
					}
					if len(legPendingPayload) > 0 && geminiPayloadHasContentParts(payload) {
						reporter.ObserveResponseModel(legPendingPayload)
						legRawPayloads = append(legRawPayloads, legPendingPayload)
						legPendingPayload = nil
						legPendingFilterMsg = ""
					}
					if filterMsg, blocked := clienterror.GeminiFilterBlockMessage(payload); blocked {
						legPendingPayload = legLastPayload
						legPendingFilterMsg = filterMsg
						continue
					}
					reporter.ObserveResponseModel(payload)
					legRawPayloads = append(legRawPayloads, legLastPayload)
				}
			}
			scanErr := scanner.Err()
			if errClose := httpResp.Body.Close(); errClose != nil {
				log.Errorf("antigravity executor: close response body error: %v", errClose)
			}
			if scanErr != nil {
				if attempt < maxRetries && ctx.Err() == nil && !errors.Is(scanErr, context.Canceled) && !errors.Is(scanErr, context.DeadlineExceeded) && helps.IsAntigravityTPURetryableError(nil, scanErr) {
					backoff := helps.AntigravityTPURetryBackoff(attempt, nil)
					if isContinuationLeg {
						backoff = helps.AntigravityContinuationRetryBackoff(attempt, nil)
					}
					log.Debugf("antigravity executor: same-auth retry %d/%d after stream read error (leg=%d, backoff=%s)", attempt+1, maxRetries, leg, backoff)
					if errSleep := sleepFn(ctx, backoff); errSleep != nil {
						helps.RecordAPIResponseError(ctx, e.cfg, errSleep)
						if errors.Is(errSleep, context.Canceled) || errors.Is(errSleep, context.DeadlineExceeded) {
							return resp, errSleep
						}
						err = errSleep
						return resp, err
					}
					continue claudeAttemptLoop
				}
				helps.RecordAPIResponseError(ctx, e.cfg, scanErr)
				reporter.PublishFailure(ctx, scanErr)
				return resp, scanErr
			}
			break
		}

		if legPendingFilterMsg != "" {
			pendingFilterMsg = legPendingFilterMsg
			break claudeLegLoop
		}
		if leg > 1 && len(legRawPayloads) == 0 {
			err = newGeminiZeroOutputStatusErr(helps.GeminiZeroOutputErrorMessage(responseFormat, ""))
			helps.RecordAPIResponseError(ctx, e.cfg, err)
			reporter.PublishFailure(ctx, err)
			return cliproxyexecutor.Response{}, err
		}
		for _, p := range legRawPayloads {
			if replayAccumulator != nil {
				replayAccumulator.ObserveSSELine(p)
			}
			if !isNativePassthrough && (legSawContinuation || legContinuationToken != "") {
				p = helps.StripAntigravityIntermediateContinuationPayload(p)
			}
			rawPayloads = append(rawPayloads, p)
		}
		accumulatedUsage = helps.AccumulateAntigravityUsageMetadata(accumulatedUsage, legUsageRaw)
		if isNativePassthrough && legContinuationToken != "" {
			contTok = legContinuationToken
		}
		if legSawContinuation {
			if legContinuationToken == "" {
				err = statusErr{code: http.StatusBadGateway, msg: "upstream returned CONTINUATION finishReason without continuationToken"}
				helps.RecordAPIResponseError(ctx, e.cfg, err)
				reporter.PublishFailure(ctx, err)
				return cliproxyexecutor.Response{}, err
			}
			if isNativePassthrough {
				sawCont = true
				break claudeLegLoop
			}
			if leg < helps.AntigravityMaxContinuationLegs {
				nextToken = legContinuationToken
				log.Debugf("antigravity executor: resuming non-stream continuation leg %d/%d on same auth", leg+1, helps.AntigravityMaxContinuationLegs)
				continue claudeLegLoop
			}
			synthFrame := helps.SynthesizeAntigravityTerminalMaxTokensFrame(lastValidPayload, accumulatedUsage)
			if replayAccumulator != nil {
				replayAccumulator.ObserveSSELine(synthFrame)
			}
			rawPayloads = append(rawPayloads, synthFrame)
		}
		break claudeLegLoop
	}
	if pendingFilterMsg != "" {
		filterErr := statusErr{code: http.StatusBadRequest, msg: pendingFilterMsg}
		helps.RecordAPIResponseError(ctx, e.cfg, filterErr)
		reporter.PublishFailure(ctx, filterErr)
		return resp, filterErr
	}
	if len(rawPayloads) == 0 {
		if errCtx := ctx.Err(); errCtx != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, errCtx)
			reporter.PublishFailure(ctx, errCtx)
			err = errCtx
			return cliproxyexecutor.Response{}, err
		}
		err = newGeminiZeroOutputStatusErr(helps.GeminiZeroOutputErrorMessage(responseFormat, ""))
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		reporter.PublishFailure(ctx, err)
		return cliproxyexecutor.Response{}, err
	}
	aggregatedPayload := e.convertStreamChunksToNonStream(rawPayloads)
	if usedMultipleLegs && len(accumulatedUsage) > 0 {
		aggregatedPayload = helps.InjectAntigravityUsageMetadata(aggregatedPayload, accumulatedUsage)
	}
	if !isKeepalive {
		for _, rawChunk := range rawPayloads {
			recordAntigravityResponseThoughtSignatures(ctx, auth, rawChunk)
		}
		recordAntigravityResponseThoughtSignatures(ctx, auth, aggregatedPayload)
	}
	reporter.ObserveResponseModel(aggregatedPayload)
	if _, zeroErrMsg, zeroOutput := helps.CheckGeminiZeroOutputNonStream(responseFormat, aggregatedPayload, true); zeroOutput {
		antiDetail := helps.ParseAntigravityUsage(aggregatedPayload)
		helps.ApplyGeminiRequestImageConfig(&antiDetail, canonicalTranslated)
		err = newGeminiZeroOutputStatusErr(zeroErrMsg)
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		reporter.PublishFailureWithDetail(ctx, antiDetail, err)
		return cliproxyexecutor.Response{}, err
	}
	if isNativePassthrough && contTok != "" {
		callerScope := cliproxysession.AntigravityContinuationCallerScope(helps.APIKeyFromContext(ctx), opts.Metadata, req.Metadata)
		cliproxysession.RememberAntigravityContinuationAuth(callerScope, contTok, antigravityAuthID(auth))
	}
	resp = cliproxyexecutor.Response{Payload: aggregatedPayload}

	resp.Payload = e.resolveWebSearchGroundingURLs(ctx, auth, baseURL, prepared.token, from, originalPayload, translated, resp.Payload)
	reporter.ObserveResponseModel(resp.Payload)
	var param any
	converted := sdktranslator.TranslateNonStream(ctx, to, responseFormat, req.Model, helps.ApplyPatchOriginalRequest(req, opts), translated, resp.Payload, &param)
	if helps.ApplyPatchTranslationError(param) != nil || len(converted) == 0 {
		return cliproxyexecutor.Response{}, statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage}
	}
	if errPayload, okErr := helps.TranslatedClaudeErrorPayload(responseFormat, converted); okErr {
		err = newGeminiTranslatedClaudeErrorStatusErr(errPayload)
		antiDetail := helps.ParseAntigravityUsage(resp.Payload)
		helps.ApplyGeminiRequestImageConfig(&antiDetail, canonicalTranslated)
		reporter.PublishFailureWithDetail(ctx, antiDetail, err)
		return cliproxyexecutor.Response{}, err
	}
	if isAntigravityPublicCompaction(ctx) {
		if errCompaction := validateAntigravityPublicCompactionSummary(converted); errCompaction != nil {
			err = errCompaction
			antiDetail := helps.ParseAntigravityUsage(resp.Payload)
			helps.ApplyGeminiRequestImageConfig(&antiDetail, canonicalTranslated)
			helps.RecordAPIResponseError(ctx, e.cfg, err)
			reporter.PublishFailureWithDetail(ctx, antiDetail, err)
			return cliproxyexecutor.Response{}, err
		}
	}
	if replayAccumulator != nil {
		if isNativePassthrough && sawCont {
			if contTok != "" && !replayAccumulator.terminal {
				storeAntigravityPendingContinuationReplay(sigOwnershipScope, contTok, replayAccumulator)
			}
		} else {
			if ctx.Err() == nil && !sseJSON.HasPending() {
				replayAccumulator.MarkCleanEOF()
			}
			if replayAccumulator.Commit(ctx) {
				clearAntigravityPendingContinuationReplays(sigOwnershipScope, replayAccumulator, incomingContToken, contTok)
			}
		}
	}
	if useCredits {
		clearAntigravityCreditsFailureState(auth)
	}
	antiDetail := helps.ParseAntigravityUsage(resp.Payload)
	helps.ApplyGeminiRequestImageConfig(&antiDetail, canonicalTranslated)
	reporter.Publish(ctx, antiDetail)
	if responseFormat == sdktranslator.FormatOpenAIResponse {
		converted = helps.EnsureResponsesUsageDetails(converted)
	}
	respHeaders := lastOKHeaders.Clone()
	if respHeaders == nil && httpResp != nil {
		respHeaders = httpResp.Header.Clone()
	}
	resp = cliproxyexecutor.Response{Payload: converted, Headers: respHeaders}
	reporter.EnsurePublished(ctx)

	return resp, nil
}

func geminiPayloadHasContentParts(payload []byte) bool {
	return helps.InspectGeminiZeroOutputPayload(payload, true).HasVisibleOutput
}

const antigravityPartsPlaceholder = `"__cpa_parts_placeholder__"`

func (e *AntigravityExecutor) convertStreamToNonStream(stream []byte) []byte {
	var chunks [][]byte
	remaining := stream
	for len(remaining) > 0 {
		var line []byte
		if nl := bytes.IndexByte(remaining, '\n'); nl >= 0 {
			line = remaining[:nl]
			remaining = remaining[nl+1:]
		} else {
			line = remaining
			remaining = nil
		}
		if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
			chunks = append(chunks, trimmed)
		}
	}
	return e.convertStreamChunksToNonStream(chunks)
}

func encodeAntigravityNonStreamJSON(value any) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(value) // Callers supply only strings and maps of strings/bools.
	return bytes.TrimSuffix(buf.Bytes(), []byte{'\n'})
}

type antigravityStreamCandidateAccumulator struct {
	key                       int
	templateRaw               string
	finishReason              string
	continuationToken         string
	role                      string
	groundingMetadataRaw      string
	groundingMetadataNonEmpty bool
	citationMetadata          antigravityCitationMetadataAccumulator
	logprobsResultRaw         string
	logprobsResultNonEmpty    bool
	safetyRatingsRaw          string
	candidateIndexRaw         string
	avgLogprobsRaw            string
	parts                     []string
	pendingKind               string
	pendingText               strings.Builder
	pendingThoughtSig         string
	pendingFromCurrentChunk   bool
}

func (c *antigravityStreamCandidateAccumulator) flushPending() {
	if c.pendingKind == "" {
		return
	}
	text := c.pendingText.String()
	switch c.pendingKind {
	case "text":
		if text == "" && c.pendingThoughtSig == "" {
			c.pendingKind = ""
			c.pendingText.Reset()
			c.pendingThoughtSig = ""
			c.pendingFromCurrentChunk = false
			return
		}
		part := map[string]any{"text": text}
		if c.pendingThoughtSig != "" {
			part["thoughtSignature"] = c.pendingThoughtSig
		}
		c.parts = append(c.parts, string(encodeAntigravityNonStreamJSON(part)))
	case "thought":
		if text == "" && c.pendingThoughtSig == "" {
			c.pendingKind = ""
			c.pendingText.Reset()
			c.pendingThoughtSig = ""
			c.pendingFromCurrentChunk = false
			return
		}
		part := map[string]any{"thought": true, "text": text}
		if c.pendingThoughtSig != "" {
			part["thoughtSignature"] = c.pendingThoughtSig
		}
		c.parts = append(c.parts, string(encodeAntigravityNonStreamJSON(part)))
	}
	c.pendingKind = ""
	c.pendingText.Reset()
	c.pendingThoughtSig = ""
	c.pendingFromCurrentChunk = false
}

func normalizeAntigravityNonStreamRawPart(partResult ojson.Result, hasSnakeSig, hasSnakeInline bool, sig string, inlineRaw string) string {
	if !hasSnakeSig && !hasSnakeInline {
		return partResult.Raw
	}
	partDoc := ojson.NewDoc([]byte(partResult.Raw))
	if hasSnakeSig {
		if sig != "" {
			_ = partDoc.Set("thoughtSignature", sig)
		}
		_ = partDoc.Delete("thought_signature")
	}
	if hasSnakeInline {
		if inlineRaw != "" {
			_ = partDoc.SetRawBytes("inlineData", []byte(inlineRaw))
		}
		_ = partDoc.Delete("inline_data")
	}
	return string(partDoc.Bytes())
}

func (c *antigravityStreamCandidateAccumulator) consumeParts(partsResult ojson.Result) {
	if !partsResult.IsArray() {
		return
	}
	c.pendingFromCurrentChunk = false
	partsResult.ForEach(func(_, part ojson.Result) bool {
		var (
			hasOtherField  bool
			hasSnakeInline bool
			hasSnakeSig    bool
			hasText        bool
			sig            string
			inlineRaw      string
			text           string
			thought        bool
		)
		part.ForEach(func(pk, pv ojson.Result) bool {
			switch pk.String() {
			case "inline_data":
				hasOtherField = true
				hasSnakeInline = true
				inlineRaw = pv.Raw
			case "thoughtSignature":
				sig = pv.String()
			case "thought_signature":
				hasSnakeSig = true
				if sig == "" {
					sig = pv.String()
				}
			case "text":
				hasText = true
				text = pv.String()
			case "thought":
				thought = pv.Bool()
			default:
				hasOtherField = true
			}
			return true
		})

		if hasOtherField {
			c.flushPending()
			c.parts = append(c.parts, normalizeAntigravityNonStreamRawPart(part, hasSnakeSig, hasSnakeInline, sig, inlineRaw))
			return true
		}

		if thought || hasText {
			if text == "" && sig == "" {
				return true
			}
			kind := "text"
			if thought {
				kind = "thought"
			}
			if !thought && text == "" && sig != "" {
				// Preserve standalone empty-text signature carriers as distinct parts so
				// downstream translators keep streaming/non-streaming parity and never
				// overwrite consecutive detached signatures.
				c.flushPending()
				c.parts = append(c.parts, string(encodeAntigravityNonStreamJSON(map[string]any{"text": "", "thoughtSignature": sig})))
				return true
			}
			isThoughtTrailingSig := thought && text == "" && sig != "" && c.pendingKind == "thought" && c.pendingThoughtSig == ""
			if c.pendingKind != "" && (c.pendingKind != kind || c.pendingThoughtSig != "" || (c.pendingFromCurrentChunk && !isThoughtTrailingSig)) {
				c.flushPending()
			}
			c.pendingKind = kind
			c.pendingText.WriteString(text)
			if sig != "" {
				c.pendingThoughtSig = sig
			}
			c.pendingFromCurrentChunk = true
			return true
		}

		c.flushPending()
		c.parts = append(c.parts, normalizeAntigravityNonStreamRawPart(part, hasSnakeSig, hasSnakeInline, sig, inlineRaw))
		return true
	})
}

func (c *antigravityStreamCandidateAccumulator) applyMetadataToDoc(doc *ojson.Doc, prefix string) {
	if c.role != "" {
		_ = doc.Set(prefix+"content.role", c.role)
	}
	if c.candidateIndexRaw != "" {
		_ = doc.SetRaw(prefix+"index", c.candidateIndexRaw)
	}
	if c.avgLogprobsRaw != "" {
		_ = doc.SetRaw(prefix+"avgLogprobs", c.avgLogprobsRaw)
	}
	for _, alias := range []string{
		"finish_reason", "continuation_token", "avg_logprobs", "safety_ratings",
		"grounding_metadata", "citation_metadata", "logprobs_result",
	} {
		_ = doc.Delete(prefix + alias)
	}
	if c.finishReason != "" {
		_ = doc.Set(prefix+"finishReason", c.finishReason)
	} else {
		_ = doc.Delete(prefix + "finishReason")
	}
	if c.finishReason != "" && !helps.IsNonTerminalAntigravityFinishReason(c.finishReason) {
		_ = doc.Delete(prefix + "continuationToken")
	} else if c.continuationToken != "" {
		_ = doc.Set(prefix+"continuationToken", c.continuationToken)
	}
	if c.groundingMetadataRaw != "" && (c.groundingMetadataNonEmpty || !doc.Get(prefix+"groundingMetadata").Exists()) {
		_ = doc.SetRawBytes(prefix+"groundingMetadata", []byte(c.groundingMetadataRaw))
	}
	if c.citationMetadata.hasNonEmpty {
		_ = doc.SetRawBytes(prefix+"citationMetadata", c.citationMetadata.doc.Bytes())
	} else if c.citationMetadata.fallbackEmptyRaw != "" && !doc.Get(prefix+"citationMetadata").Exists() {
		_ = doc.SetRawBytes(prefix+"citationMetadata", []byte(c.citationMetadata.fallbackEmptyRaw))
	}
	if c.logprobsResultRaw != "" && (c.logprobsResultNonEmpty || !doc.Get(prefix+"logprobsResult").Exists()) {
		_ = doc.SetRawBytes(prefix+"logprobsResult", []byte(c.logprobsResultRaw))
	}
	if c.safetyRatingsRaw != "" {
		_ = doc.SetRawBytes(prefix+"safetyRatings", []byte(c.safetyRatingsRaw))
	}
}

func (c *antigravityStreamCandidateAccumulator) buildPartsJSON() []byte {
	partsTotalLen := 2
	for i, p := range c.parts {
		if i > 0 {
			partsTotalLen++
		}
		partsTotalLen += len(p)
	}
	partsJSON := make([]byte, 0, partsTotalLen)
	partsJSON = append(partsJSON, '[')
	for i, p := range c.parts {
		if i > 0 {
			partsJSON = append(partsJSON, ',')
		}
		partsJSON = append(partsJSON, p...)
	}
	partsJSON = append(partsJSON, ']')
	return partsJSON
}

func (e *AntigravityExecutor) convertStreamChunksToNonStream(chunks [][]byte) []byte {
	var (
		responseNodeRaw    string
		responsePartsRaw   string
		responsePartsIndex int
		traceID            string
		modelVersion       string
		responseID         string
		usageRaw           string
		promptFeedbackRaw  string
		candidates         []*antigravityStreamCandidateAccumulator
	)

	getOrCreateCandidate := func(key int) *antigravityStreamCandidateAccumulator {
		for _, c := range candidates {
			if c.key == key {
				return c
			}
		}
		c := &antigravityStreamCandidateAccumulator{key: key}
		candidates = append(candidates, c)
		return c
	}

	for _, line := range chunks {
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 || !ojson.ValidBytes(trimmed) {
			continue
		}

		root := util.GetGJSONBytesNoCopy(trimmed, "@this")
		responseNode := root.Get("response")
		if !responseNode.IsObject() {
			responseNode = root
		}
		if trace := root.Get("traceId"); trace.String() != "" {
			traceID = trace.String()
		} else if trace := root.Get("trace_id"); trace.String() != "" {
			traceID = trace.String()
		}
		var frameUsage, frameSnakeUsage, frameFallbackUsage ojson.Result
		sawResponseCandidatesArray := false
		applyCandidates := func(rv ojson.Result, isFallbackRoot bool) {
			frameCandCount := 0
			rv.ForEach(func(_, cand ojson.Result) bool {
				if cand.IsObject() {
					frameCandCount++
				}
				return true
			})
			if frameCandCount == 0 {
				return
			}
			// Candidate-less usage frames cannot replace the response template.
			if isFallbackRoot {
				fallbackDoc := ojson.NewDoc([]byte(responseNode.Raw))
				_ = fallbackDoc.SetRawBytes("candidates", []byte(rv.Raw))
				responseNodeRaw = string(fallbackDoc.Bytes())
			} else {
				responseNodeRaw = responseNode.Raw
			}
			responsePartsRaw = ""
			responsePartsIndex = -1

			candPos := 0
			rv.ForEach(func(_, cand ojson.Result) bool {
				if !cand.IsObject() {
					candPos++
					return true
				}
				var acc *antigravityStreamCandidateAccumulator
				if idxField := cand.Get("index"); idxField.Type == ojson.Number {
					acc = getOrCreateCandidate(int(idxField.Int()))
				} else if frameCandCount == 1 && len(candidates) == 1 {
					// A trailing single-candidate finishReason frame without an explicit
					// index updates the sole existing candidate even when its earlier
					// index was non-zero.
					acc = candidates[0]
				} else {
					acc = getOrCreateCandidate(candPos)
				}
				acc.templateRaw = cand.Raw

				var (
					partsResult         ojson.Result
					frameContToken      string
					frameSnakeContToken string
				)
				cand.ForEach(func(ck, cv ojson.Result) bool {
					switch ck.String() {
					case "finishReason", "finish_reason":
						if cv.Type != ojson.String && cv.Type != ojson.Number {
							break
						}
						val := strings.TrimSpace(cv.String())
						if cv.Type == ojson.Number && cv.Float() == 0 {
							val = "0"
						}
						if val == "" {
							break
						}
						if helps.IsNonTerminalAntigravityFinishReason(val) {
							if strings.EqualFold(val, "CONTINUATION") && (acc.finishReason == "" || helps.IsNonTerminalAntigravityFinishReason(acc.finishReason)) {
								acc.finishReason = val
							}
							break
						}
						acc.finishReason = val
					case "continuationToken":
						if frameContToken == "" {
							if trimmedTok := strings.TrimSpace(cv.String()); trimmedTok != "" {
								frameContToken = trimmedTok
							}
						}
					case "continuation_token":
						if frameSnakeContToken == "" {
							if trimmedTok := strings.TrimSpace(cv.String()); trimmedTok != "" {
								frameSnakeContToken = trimmedTok
							}
						}
					case "index":
						if cv.Type == ojson.Number {
							acc.candidateIndexRaw = cv.Raw
						}
					case "avgLogprobs", "avg_logprobs":
						if cv.Type == ojson.Number {
							acc.avgLogprobsRaw = cv.Raw
						}
					case "safetyRatings", "safety_ratings":
						if isNonEmptyJSONArray(cv) && cv.Raw != "" {
							acc.safetyRatingsRaw = cv.Raw
						}
					case "groundingMetadata", "grounding_metadata":
						if cv.IsObject() && cv.Raw != "" {
							if isNonEmptyCandidateMetadataObject(cv) {
								acc.groundingMetadataRaw = cv.Raw
								acc.groundingMetadataNonEmpty = true
							} else if !acc.groundingMetadataNonEmpty {
								acc.groundingMetadataRaw = cv.Raw
							}
						}
					case "citationMetadata", "citation_metadata":
						acc.citationMetadata.merge(cv)
					case "logprobsResult", "logprobs_result":
						if cv.IsObject() && cv.Raw != "" {
							if isNonEmptyCandidateMetadataObject(cv) {
								acc.logprobsResultRaw = cv.Raw
								acc.logprobsResultNonEmpty = true
							} else if !acc.logprobsResultNonEmpty {
								acc.logprobsResultRaw = cv.Raw
							}
						}
					case "content":
						if cv.IsObject() {
							cv.ForEach(func(ctk, ctv ojson.Result) bool {
								switch ctk.String() {
								case "role":
									if ctv.Type == ojson.String {
										if trimmedRole := strings.TrimSpace(ctv.String()); trimmedRole != "" {
											acc.role = trimmedRole
										}
									}
								case "parts":
									partsResult = ctv
									if !isFallbackRoot && candPos == 0 && len(candidates) == 1 {
										responsePartsRaw = ctv.Raw
										responsePartsIndex = ctv.Index - responseNode.Index
									}
								}
								return true
							})
						}
					}
					return true
				})
				if frameContToken != "" {
					acc.continuationToken = frameContToken
				} else if frameSnakeContToken != "" {
					acc.continuationToken = frameSnakeContToken
				}
				acc.consumeParts(partsResult)
				candPos++
				return true
			})
		}
		responseNode.ForEach(func(rk, rv ojson.Result) bool {
			switch rk.String() {
			case "modelVersion", "model_version":
				if rv.String() != "" {
					modelVersion = rv.String()
				}
			case "responseId", "response_id":
				if rv.String() != "" {
					responseID = rv.String()
				}
			case "promptFeedback", "prompt_feedback":
				if rv.IsObject() && (promptFeedbackRaw == "" || isNonEmptyCandidateMetadataObject(rv)) {
					promptFeedbackRaw = rv.Raw
				}
			case "usageMetadata":
				frameUsage = rv
			case "usage_metadata":
				frameSnakeUsage = rv
			case "cpaUsageMetadata":
				frameFallbackUsage = rv
			case "candidates":
				if rv.IsArray() {
					sawResponseCandidatesArray = true
					applyCandidates(rv, false)
				}
			}
			return true
		})
		if !sawResponseCandidatesArray && responseNode.Index != root.Index {
			if topCandidates := root.Get("candidates"); topCandidates.IsArray() {
				applyCandidates(topCandidates, true)
			}
		}
		if !frameUsage.IsObject() && !frameSnakeUsage.IsObject() && responseNode.Index != root.Index {
			frameUsage = root.Get("usageMetadata")
			frameSnakeUsage = root.Get("usage_metadata")
		}
		switch {
		case frameUsage.IsObject():
			usageRaw = frameUsage.Raw
		case frameSnakeUsage.IsObject():
			usageRaw = frameSnakeUsage.Raw
		case usageRaw == "" && frameFallbackUsage.IsObject():
			usageRaw = frameFallbackUsage.Raw
		}
	}
	for _, c := range candidates {
		c.flushPending()
	}

	applyResponseLevelMetadata := func(templateDoc *ojson.Doc) {
		if promptFeedbackRaw != "" {
			_ = templateDoc.SetRaw("promptFeedback", promptFeedbackRaw)
		}
		for _, alias := range []string{"model_version", "response_id", "prompt_feedback", "usage_metadata"} {
			_ = templateDoc.Delete(alias)
		}
		if modelVersion != "" {
			_ = templateDoc.Set("modelVersion", modelVersion)
		}
		if responseID != "" {
			_ = templateDoc.Set("responseId", responseID)
		}
		if usageRaw != "" {
			_ = templateDoc.SetRawBytes("usageMetadata", []byte(usageRaw))
		} else if !templateDoc.Get("usageMetadata").Exists() {
			_ = templateDoc.SetRawBytes("usageMetadata", []byte(`{"promptTokenCount":0,"candidatesTokenCount":0,"totalTokenCount":0}`))
		}
		_ = templateDoc.Delete("cpaUsageMetadata")
	}

	traceJSON := encodeAntigravityNonStreamJSON(traceID)

	if len(candidates) > 1 {
		sort.SliceStable(candidates, func(i, j int) bool {
			return candidates[i].key < candidates[j].key
		})
		var templateDoc *ojson.Doc
		if responseNodeRaw == "" {
			templateDoc = ojson.NewDocString(`{"candidates":[]}`)
		} else {
			templateDoc = ojson.NewDoc([]byte(responseNodeRaw))
		}
		var candArray bytes.Buffer
		candArray.WriteByte('[')
		for i, c := range candidates {
			if i > 0 {
				candArray.WriteByte(',')
			}
			candRaw := c.templateRaw
			if strings.TrimSpace(candRaw) == "" {
				candRaw = `{"content":{"role":"model","parts":[]}}`
			}
			candDoc := ojson.NewDoc([]byte(candRaw))
			c.applyMetadataToDoc(candDoc, "")
			if len(c.parts) > 0 || c.role != "" || candDoc.Get("content").IsObject() {
				_ = candDoc.SetRawBytes("content.parts", c.buildPartsJSON())
			}
			candArray.Write(candDoc.Bytes())
		}
		candArray.WriteByte(']')
		_ = templateDoc.SetRawBytes("candidates", candArray.Bytes())
		applyResponseLevelMetadata(templateDoc)
		templateBytes := templateDoc.Bytes()
		output := make([]byte, 0, len(templateBytes)+len(traceJSON)+28)
		output = append(output, `{"response":`...)
		output = append(output, templateBytes...)
		output = append(output, `,"traceId":`...)
		output = append(output, traceJSON...)
		output = append(output, '}')
		return output
	}

	var singleCand *antigravityStreamCandidateAccumulator
	if len(candidates) == 1 {
		singleCand = candidates[0]
	} else {
		singleCand = &antigravityStreamCandidateAccumulator{}
	}

	var templateDoc *ojson.Doc
	if responseNodeRaw == "" {
		templateDoc = ojson.NewDoc([]byte(`{"candidates":[{"content":{"role":"model","parts":` + antigravityPartsPlaceholder + `}}]}`))
	} else if responsePartsRaw != "" {
		if idx := responsePartsIndex; idx >= 0 && idx+len(responsePartsRaw) <= len(responseNodeRaw) {
			templateBytes := make([]byte, 0, len(responseNodeRaw)-len(responsePartsRaw)+len(antigravityPartsPlaceholder))
			templateBytes = append(templateBytes, responseNodeRaw[:idx]...)
			templateBytes = append(templateBytes, antigravityPartsPlaceholder...)
			templateBytes = append(templateBytes, responseNodeRaw[idx+len(responsePartsRaw):]...)
			templateDoc = ojson.NewDoc(templateBytes)
		} else {
			templateDoc = ojson.NewDoc([]byte(responseNodeRaw))
			_ = templateDoc.SetRawBytes("candidates.0.content.parts", []byte(antigravityPartsPlaceholder))
		}
	} else {
		templateDoc = ojson.NewDoc([]byte(responseNodeRaw))
		_ = templateDoc.SetRawBytes("candidates.0.content.parts", []byte(antigravityPartsPlaceholder))
	}

	singleCand.applyMetadataToDoc(templateDoc, "candidates.0.")
	applyResponseLevelMetadata(templateDoc)
	templateBytes := templateDoc.Bytes()

	partsTotalLen := 2
	for i, p := range singleCand.parts {
		if i > 0 {
			partsTotalLen++
		}
		partsTotalLen += len(p)
	}

	placeholder := ojson.GetBytesNoCopy(templateBytes, "candidates.0.content.parts")
	placeholderIdx := placeholder.Index
	if placeholder.Raw != antigravityPartsPlaceholder || placeholderIdx <= 0 {
		_ = templateDoc.SetRawBytes("candidates.0.content.parts", singleCand.buildPartsJSON())
		templateBytes = templateDoc.Bytes()
		output := make([]byte, 0, len(templateBytes)+len(traceJSON)+28)
		output = append(output, `{"response":`...)
		output = append(output, templateBytes...)
		output = append(output, `,"traceId":`...)
		output = append(output, traceJSON...)
		output = append(output, '}')
		return output
	}

	output := make([]byte, 0, len(templateBytes)-len(antigravityPartsPlaceholder)+partsTotalLen+len(traceJSON)+28)
	output = append(output, `{"response":`...)
	output = append(output, templateBytes[:placeholderIdx]...)
	output = append(output, '[')
	for i, p := range singleCand.parts {
		if i > 0 {
			output = append(output, ',')
		}
		output = append(output, p...)
	}
	output = append(output, ']')
	output = append(output, templateBytes[placeholderIdx+len(antigravityPartsPlaceholder):]...)
	output = append(output, `,"traceId":`...)
	output = append(output, traceJSON...)
	output = append(output, '}')
	return output
}
