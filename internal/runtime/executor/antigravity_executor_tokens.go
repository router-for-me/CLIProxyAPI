package executor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	antigravitygemini "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/antigravity/gemini"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

const antigravityCountTokensMaxResponseBytes = 1 << 20

// CountTokens counts tokens for the given request using the Antigravity API.
func (e *AntigravityExecutor) CountTokens(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	if antigravityInTOSPause(e.cfg, auth) {
		return cliproxyexecutor.Response{}, newAntigravityTOSPauseStatusErr()
	}

	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	to := sdktranslator.FromString("antigravity")
	respCtx := context.WithValue(ctx, "alt", opts.Alt)
	prepared, errPrepare := e.prepareAntigravityRequest(ctx, auth, req, opts, baseModel, false, true)
	if errPrepare != nil {
		return cliproxyexecutor.Response{}, errPrepare
	}
	auth = prepared.auth
	ctx = cache.WithSignatureCacheScope(ctx, antigravitySignatureCacheScope(auth))
	cliproxyauth.NotifyAccessTokenFingerprint(ctx, auth)
	if strings.TrimSpace(prepared.token) == "" {
		return cliproxyexecutor.Response{}, statusErr{code: http.StatusUnauthorized, msg: "missing access token"}
	}

	req.Payload = prepared.originalPayload
	selection := prepared.model
	doc := ojson.NewDoc(prepared.translated)
	if errThinking := helps.ApplyAntigravityRequestThinkingDoc(doc, req, opts, selection); errThinking != nil {
		return cliproxyexecutor.Response{}, errThinking
	}
	e.obfuscateSensitiveWordsDoc(doc)
	helps.PrepareAntigravityClaudeStructuredOutputDoc(selection.ID, doc)
	antigravitygemini.NormalizeAntigravityRequestDoc(doc)
	scrubAntigravityThoughtSignaturesDoc(ctx, doc, auth, selection.ID, opts, req)
	sanitizeAntigravityGeminiRequestSignaturesDoc(selection.ID, doc)
	if _, errReplay := prepareAntigravityGeminiCountTokensReasoningReplayPayloadDoc(ctx, selection.ID, req, opts, doc); errReplay != nil {
		return cliproxyexecutor.Response{}, errReplay
	}
	ensureAntigravityGeminiLeadingUserContentDoc(selection.ID, doc)

	if selection.MaxOutputTokens > 0 {
		_ = doc.Set("request.model", formatAntigravityCountTokensModel(selection.ID))
		_, isClaudeModel := antigravitySchemaSanitizationFlags(selection.ID)
		helps.CapAntigravityMaxOutputTokensDoc(doc, selection.MaxOutputTokens, isClaudeModel)
	} else if selection.ID != baseModel {
		_ = doc.Set("request.model", formatAntigravityCountTokensModel(selection.ID))
	} else {
		populateAntigravityCountTokensModelDoc(doc, selection.ID)
	}

	_ = doc.Delete("project")
	_ = doc.Delete("model")
	_ = doc.Delete("request.safetySettings")
	_ = doc.Delete("request.safety_settings")
	_ = doc.Delete("request.toolConfig")
	_ = doc.Delete("request.tool_config")
	_ = doc.Delete("request.labels")
	_ = doc.Delete("request.sessionId")
	_ = doc.Delete("request.session_id")
	_ = doc.Delete("request.stream")
	sanitizeAntigravityRequestSchemasForModelIfNeededDoc(selection.ID, doc)

	base := resolveAntigravityRequestBaseURL(auth)
	httpClient := withAntigravityUserProjectRedirectGuard(newAntigravityHTTPClient(ctx, e.cfg, auth, 0), auth)

	var authID, authLabel, authType, authValue string
	if auth != nil {
		authID = auth.ID
		authLabel = auth.Label
		authType, authValue = auth.AccountInfo()
	}

	var requestURL strings.Builder
	requestURL.WriteString(base)
	requestURL.WriteString(antigravityCountTokensPath)
	if opts.Alt != "" {
		requestURL.WriteString("?$alt=")
		requestURL.WriteString(url.QueryEscape(opts.Alt))
	}

	helps.StripAntigravityAICodeOnlyFieldsDoc(doc)
	ctx = helps.WithPayloadFinalizer(ctx, helps.NewPayloadFinalizerWithSourceModels(e.cfg, e.Identifier(), selection.ID, to.String(), "request", prepared.originalTranslated, req, opts, baseModel))
	helps.FinalizePayloadDoc(ctx, doc)
	if errLabels := validateAntigravityRequestLabels(doc); errLabels != nil {
		return cliproxyexecutor.Response{}, errLabels
	}
	wireDoc := helps.FrameAntigravityV1InternalCountTokensDoc(doc)
	payload := helps.SerializeAntigravityPayload(wireDoc, false)
	httpReq, errReq := http.NewRequestWithContext(ctx, http.MethodPost, requestURL.String(), bytes.NewReader(payload))
	if errReq != nil {
		return cliproxyexecutor.Response{}, errReq
	}
	// No httpReq.Close: keep the shared Antigravity connection pool usable.
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+prepared.token)
	httpReq.Header.Set("User-Agent", resolveUserAgent(auth))
	if host := resolveHost(base); host != "" {
		httpReq.Host = host
	}
	helps.ForwardAntigravityNativeHeaders(httpReq.Header, opts.Headers)
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	util.ApplyCustomHeadersFromAttrs(httpReq, attrs)
	if antigravity.ShouldOmitAntigravityUserProjectHeader(helps.AntigravityAuthMode(auth), requestURL.String()) {
		httpReq.Header.Del("X-Goog-User-Project")
	}

	helps.RecordAPIRequest(ctx, e.cfg, helps.UpstreamRequestLog{
		URL:       requestURL.String(),
		Method:    http.MethodPost,
		Headers:   httpReq.Header.Clone(),
		Body:      payload,
		Provider:  e.Identifier(),
		AuthID:    authID,
		AuthLabel: authLabel,
		AuthType:  authType,
		AuthValue: authValue,
	})

	cliproxyexecutor.MarkUpstreamAttempt(ctx)
	if errPace := e.acquireAntigravityPace(ctx, auth); errPace != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, errPace)
		return cliproxyexecutor.Response{}, errPace
	}
	if errRecheck := e.recheckAfterAntigravityPace(ctx, auth, selection.ID, true); errRecheck != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, errRecheck)
		return cliproxyexecutor.Response{}, errRecheck
	}
	if e.cfg != nil && e.cfg.Antigravity.RateLimit.RPM > 0 {
		// The token was prepared before the pacing wait; revalidate it so a long
		// queue does not send an expired bearer token.
		freshToken, freshAuth, errToken := e.ensureAccessToken(ctx, auth)
		if errToken != nil || strings.TrimSpace(freshToken) == "" {
			if auth != nil {
				helps.RefundAntigravityPace(auth.ID)
			}
			if errToken == nil {
				errToken = statusErr{code: http.StatusUnauthorized, msg: "missing access token"}
			}
			helps.RecordAPIResponseError(ctx, e.cfg, errToken)
			return cliproxyexecutor.Response{}, errToken
		}
		if freshAuth != nil {
			auth = freshAuth
		}
		httpReq.Header.Set("Authorization", "Bearer "+freshToken)
	}
	httpResp, errDo := e.withPacedRedirects(helps.WithAntigravityHTTPClientTrace(httpClient, auth, "count_tokens"), auth).Do(httpReq)
	if errDo != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, errDo)
		return cliproxyexecutor.Response{}, errDo
	}

	helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
	bodyBytes, errRead := io.ReadAll(io.LimitReader(httpResp.Body, antigravityCountTokensMaxResponseBytes+1))
	if errClose := httpResp.Body.Close(); errClose != nil {
		log.Errorf("antigravity executor: close response body error: %v", errClose)
	}
	bodyTruncated := len(bodyBytes) > antigravityCountTokensMaxResponseBytes
	if bodyTruncated {
		bodyBytes = bodyBytes[:antigravityCountTokensMaxResponseBytes]
	}
	helps.AppendAPIResponseChunk(ctx, e.cfg, bodyBytes)
	if errRead != nil {
		if httpResp.StatusCode == http.StatusPaymentRequired && ctx.Err() == nil && !errors.Is(errRead, context.Canceled) && !errors.Is(errRead, context.DeadlineExceeded) {
			err402 := e.applyAntigravityUpstreamError(ctx, auth, selection.ID, false, antigravityReasoningReplayScope{}, httpResp.StatusCode, httpResp.Header, antigravityReadErrFallbackBody(bodyBytes, errRead))
			helps.RecordAPIResponseError(ctx, e.cfg, err402)
			return cliproxyexecutor.Response{}, err402
		}
		helps.RecordAPIResponseError(ctx, e.cfg, errRead)
		return cliproxyexecutor.Response{}, errRead
	}

	statusCode := httpResp.StatusCode
	if statusCode >= http.StatusOK && statusCode < http.StatusMultipleChoices {
		if bodyTruncated {
			errOversize := statusErr{code: http.StatusBadGateway, msg: fmt.Sprintf("antigravity count_tokens response exceeded %d bytes", antigravityCountTokensMaxResponseBytes)}
			helps.RecordAPIResponseError(ctx, e.cfg, errOversize)
			return cliproxyexecutor.Response{}, errOversize
		}
		trimmedBody := bytes.TrimSpace(bodyBytes)
		if len(trimmedBody) == 0 || trimmedBody[0] != '{' || !ojson.ValidBytes(bodyBytes) {
			errInvalid := statusErr{code: http.StatusBadGateway, msg: "antigravity count_tokens response is not a valid JSON object"}
			helps.RecordAPIResponseError(ctx, e.cfg, errInvalid)
			return cliproxyexecutor.Response{}, errInvalid
		}
		if errorResult := ojson.GetBytesNoCopy(trimmedBody, "error"); errorResult.Exists() && errorResult.Type != ojson.Null {
			statusCode = antigravityInBandErrorStatusCode(errorResult)
		} else {
			totalTokens := ojson.GetBytesNoCopy(trimmedBody, "totalTokens")
			if !totalTokens.Exists() || totalTokens.Type != ojson.Number {
				errMissing := statusErr{code: http.StatusBadGateway, msg: "antigravity count_tokens response missing numeric totalTokens"}
				helps.RecordAPIResponseError(ctx, e.cfg, errMissing)
				return cliproxyexecutor.Response{}, errMissing
			}
			parsedCount, errParse := strconv.ParseUint(totalTokens.Raw, 10, 63)
			if errParse != nil {
				errInvalidCount := statusErr{code: http.StatusBadGateway, msg: "antigravity count_tokens response has invalid totalTokens"}
				helps.RecordAPIResponseError(ctx, e.cfg, errInvalidCount)
				return cliproxyexecutor.Response{}, errInvalidCount
			}
			translated := sdktranslator.TranslateTokenCount(respCtx, to, responseFormat, int64(parsedCount), bodyBytes)
			return cliproxyexecutor.Response{Payload: translated, Headers: httpResp.Header.Clone()}, nil
		}
	}

	logAntigravityUpstreamDiagnostics(auth, statusCode, httpResp.Header, bodyBytes)
	if statusCode == http.StatusTooManyRequests {
		if err429 := e.applyAntigravity429StateWithEvictAll(ctx, auth, selection.ID, false, httpResp.Header, bodyBytes, true); err429 != nil {
			return cliproxyexecutor.Response{}, err429
		}
	}
	switch statusCode {
	case http.StatusForbidden:
		e.applyAntigravityForbiddenState(e.cfg, auth, bodyBytes)
	case http.StatusPaymentRequired:
		_, policyCredTerm, policyReqTerm := parseAntigravityPolicyErrorForStatus(statusCode, bodyBytes)
		if !(policyReqTerm && !policyCredTerm) {
			if !antigravityCoolingDisabled(auth, e.cfg) {
				markAntigravityCreditsPermanentlyDisabled(auth)
			}
			closeAntigravityAuthIdleTransports(auth)
		}
	case http.StatusUnauthorized:
		closeAntigravityAuthIdleTransports(auth)
	}
	return cliproxyexecutor.Response{}, newAntigravityStatusErrWithHeaders(statusCode, httpResp.Header, bodyBytes)
}

// populateAntigravityCountTokensModelDoc sets request.model when absent or blank
// so v1internal:countTokens receives the target tokenizer model after top-level
// model is removed.
func populateAntigravityCountTokensModelDoc(doc *ojson.Doc, baseModel string) {
	if doc == nil {
		return
	}
	if existing := doc.Get("request.model"); existing.Exists() && existing.Type == ojson.String && strings.TrimSpace(existing.String()) != "" {
		return
	}
	candidate := strings.TrimSpace(baseModel)
	if candidate == "" {
		if topModel := doc.Get("model"); topModel.Exists() && topModel.Type == ojson.String {
			candidate = strings.TrimSpace(thinking.ParseSuffix(topModel.String()).ModelName)
		}
	}
	formatted := formatAntigravityCountTokensModel(candidate)
	if formatted == "" {
		return
	}
	_ = doc.Set("request.model", formatted)
}

func formatAntigravityCountTokensModel(model string) string {
	model = strings.TrimSpace(model)
	if model == "" {
		return ""
	}
	if strings.HasPrefix(model, "models/") ||
		strings.HasPrefix(model, "projects/") ||
		strings.HasPrefix(model, "publishers/") {
		return model
	}
	return "models/" + model
}
