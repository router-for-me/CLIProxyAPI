package executor

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/MoeForge/moego/regexp"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/googleultra"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/constant"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

var _ cliproxyauth.ProviderExecutor = (*GoogleUltraExecutor)(nil)

var (
	googleUltraRefreshesInPattern  = regexp.MustCompile(`(?i)refreshes in ((?:\d+ (?:days?|hours?|minutes?|seconds?)(?:, | and )?)+)`)
	googleUltraDurationUnitPattern = regexp.MustCompile(`(?i)(\d+)\s+(days?|hours?|minutes?|seconds?)`)
)

// GoogleUltraExecutor executes requests against Google AI Ultra per-user quota Interactions endpoint.
type GoogleUltraExecutor struct {
	cfg           *config.Config
	tokenURL      string
	thoughtReplay *helps.GoogleUltraThoughtReplayCache
	usageCache    *helps.GoogleUltraUsageCache
	nowFunc       func() time.Time
}

// NewGoogleUltraExecutor constructs a new Google AI Ultra executor.
func NewGoogleUltraExecutor(cfg *config.Config) *GoogleUltraExecutor {
	return &GoogleUltraExecutor{
		cfg:           cfg,
		thoughtReplay: helps.NewGoogleUltraThoughtReplayCache(),
		usageCache:    helps.NewGoogleUltraUsageCache(),
	}
}

func (e *GoogleUltraExecutor) now() time.Time {
	if e != nil && e.nowFunc != nil {
		return e.nowFunc()
	}
	return time.Now()
}

// Identifier returns the provider identifier "google-ultra".
func (e *GoogleUltraExecutor) Identifier() string {
	return constant.GoogleUltra
}

// RequestToFormat reports the native Interactions format used upstream.
func (e *GoogleUltraExecutor) RequestToFormat(_ cliproxyexecutor.Request, _ cliproxyexecutor.Options) sdktranslator.Format {
	return sdktranslator.FormatInteractions
}

// SupportsApplyPatch reports apply_patch compatibility for the executor.
func (e *GoogleUltraExecutor) SupportsApplyPatch() bool {
	return e != nil
}

// PrepareRequest injects Google AI Ultra Bearer credentials and per-user quota headers.
func (e *GoogleUltraExecutor) PrepareRequest(req *http.Request, auth *cliproxyauth.Auth) error {
	if req == nil {
		return nil
	}
	settings, errCfg := googleultra.ResolveExecutionSettings(e.cfg)
	if errCfg != nil {
		return statusErr{code: http.StatusServiceUnavailable, msg: errCfg.Error()}
	}
	applyGoogleUltraHeaders(req, auth, googleUltraAccessToken(auth), settings.ClientVersion, nil, false)
	return nil
}

// HttpRequest injects Google AI Ultra credentials into the request and executes it.
func (e *GoogleUltraExecutor) HttpRequest(ctx context.Context, auth *cliproxyauth.Auth, req *http.Request) (*http.Response, error) {
	if req == nil {
		return nil, fmt.Errorf("google-ultra executor: request is nil")
	}
	if ctx == nil {
		ctx = req.Context()
	}
	httpReq := req.WithContext(ctx)
	if errPrep := e.PrepareRequest(httpReq, auth); errPrep != nil {
		return nil, errPrep
	}
	httpClient := helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, 0)
	return httpClient.Do(httpReq)
}

// Execute performs a non-streaming request against interactions:createPerUserQuota.
func (e *GoogleUltraExecutor) Execute(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (resp cliproxyexecutor.Response, err error) {
	ctx = helps.EnsureSessionContext(ctx, opts, req.Payload)
	if opts.Alt == "responses/compact" {
		return resp, statusErr{code: http.StatusNotImplemented, msg: "/responses/compact not supported"}
	}
	targetName := thinking.ParseSuffix(req.Model).ModelName
	reporter := helps.NewExecutorUsageReporter(ctx, e, targetName, auth)
	defer reporter.TrackFailure(ctx, &err)

	settings, errCfg := googleultra.ResolveExecutionSettings(e.cfg)
	if errCfg != nil {
		return resp, statusErr{code: http.StatusServiceUnavailable, msg: errCfg.Error()}
	}

	accessToken := googleUltraAccessToken(auth)
	if accessToken == "" {
		return resp, statusErr{code: http.StatusUnauthorized, msg: "google-ultra: missing access token"}
	}

	endpointURL := resolveGoogleUltraInteractionsURL(auth)
	replay := e.prepareThoughtReplay(ctx, auth, req, opts, targetName, endpointURL, accessToken)
	body, errBuild := e.buildInteractionsRequestBody(ctx, req, opts, targetName, false, replay)
	if errBuild != nil {
		return resp, errBuild
	}
	reporter.SetTranslatedRequestMetadata(body, "interactions")

	httpReq, errRequest := http.NewRequestWithContext(ctx, http.MethodPost, endpointURL, bytes.NewReader(body))
	if errRequest != nil {
		return resp, errRequest
	}
	applyGoogleUltraHeaders(httpReq, auth, accessToken, settings.ClientVersion, opts.Headers, false)

	authID, authLabel, authType, authValue := googleUltraAuthLogFields(auth)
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

	httpClient := reporter.TrackHTTPClient(helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, 0))
	httpResp, errDo := httpClient.Do(httpReq)
	if errDo != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, errDo)
		return resp, errDo
	}
	defer func() {
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("google-ultra executor: close interactions response body error: %v", errClose)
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
		err = e.enrichGoogleUltraStatusErr(ctx, auth, accessToken, settings.ClientVersion, newGoogleUltraStatusErrAt(httpResp.StatusCode, httpResp.Header, data, e.now()))
		return resp, err
	}

	responsePayload := data
	if strings.Contains(strings.ToLower(httpResp.Header.Get("Content-Type")), "text/event-stream") {
		extracted, errExtract := extractGoogleUltraFinalInteractionFromSSE(data)
		if errExtract != nil {
			return resp, e.enrichGoogleUltraStatusErr(ctx, auth, accessToken, settings.ClientVersion, errExtract)
		}
		responsePayload = extracted
	} else if statusErrResp := checkGoogleUltraInteractionsResponseStatus(responsePayload); statusErrResp != nil {
		return resp, e.enrichGoogleUltraStatusErr(ctx, auth, accessToken, settings.ClientVersion, statusErrResp)
	}

	reporter.ObserveResponseModel(responsePayload)
	targetFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	var param any
	out := sdktranslator.TranslateNonStream(ctx, sdktranslator.FormatInteractions, targetFormat, req.Model, helps.ApplyPatchOriginalRequest(req, opts), body, responsePayload, &param)
	if helps.ApplyPatchTranslationError(param) != nil || len(out) == 0 {
		return cliproxyexecutor.Response{}, statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage}
	}
	reporter.Publish(ctx, helps.ParseInteractionsUsage(responsePayload))
	if targetFormat == sdktranslator.FormatOpenAIResponse {
		out = helps.EnsureResponsesUsageDetails(out)
	}
	if replay != nil && ctx.Err() == nil {
		replay.ObserveInteractions(responsePayload)
		replay.RecordCompleted(ojson.ParseBytes(out))
	}
	return cliproxyexecutor.Response{Payload: out, Headers: httpResp.Header.Clone()}, nil
}

// ExecuteStream performs a streaming SSE request against interactions:createPerUserQuota.
func (e *GoogleUltraExecutor) ExecuteStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (_ *cliproxyexecutor.StreamResult, err error) {
	ctx = helps.EnsureSessionContext(ctx, opts, req.Payload)
	if opts.Alt == "responses/compact" {
		return nil, statusErr{code: http.StatusNotImplemented, msg: "/responses/compact not supported"}
	}
	targetName := thinking.ParseSuffix(req.Model).ModelName
	reporter := helps.NewExecutorUsageReporter(ctx, e, targetName, auth)
	defer reporter.TrackFailure(ctx, &err)

	settings, errCfg := googleultra.ResolveExecutionSettings(e.cfg)
	if errCfg != nil {
		return nil, statusErr{code: http.StatusServiceUnavailable, msg: errCfg.Error()}
	}

	accessToken := googleUltraAccessToken(auth)
	if accessToken == "" {
		return nil, statusErr{code: http.StatusUnauthorized, msg: "google-ultra: missing access token"}
	}

	endpointURL := resolveGoogleUltraInteractionsURL(auth)
	replay := e.prepareThoughtReplay(ctx, auth, req, opts, targetName, endpointURL, accessToken)
	body, errBuild := e.buildInteractionsRequestBody(ctx, req, opts, targetName, true, replay)
	if errBuild != nil {
		return nil, errBuild
	}
	reporter.SetTranslatedRequestMetadata(body, "interactions")

	httpReq, errRequest := http.NewRequestWithContext(ctx, http.MethodPost, endpointURL, bytes.NewReader(body))
	if errRequest != nil {
		return nil, errRequest
	}
	applyGoogleUltraHeaders(httpReq, auth, accessToken, settings.ClientVersion, opts.Headers, true)

	authID, authLabel, authType, authValue := googleUltraAuthLogFields(auth)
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
			log.Errorf("google-ultra executor: close interactions error response body error: %v", errClose)
		}
		helps.AppendAPIResponseChunk(ctx, e.cfg, data)
		if errRead != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, errRead)
		}
		helps.LogWithRequestID(ctx).Debugf("request error, error status: %d, error message: %s", httpResp.StatusCode, helps.SummarizeErrorBody(httpResp.Header.Get("Content-Type"), data))
		err = e.enrichGoogleUltraStatusErr(ctx, auth, accessToken, settings.ClientVersion, newGoogleUltraStatusErrAt(httpResp.StatusCode, httpResp.Header, data, e.now()))
		return nil, err
	}

	out := make(chan cliproxyexecutor.StreamChunk)
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	go func() {
		defer close(out)
		defer reporter.EnsurePublished(ctx)
		defer func() {
			if errClose := httpResp.Body.Close(); errClose != nil {
				log.Errorf("google-ultra executor: close interactions stream body error: %v", errClose)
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
		sawTerminal := false
		emitFrame := func() bool {
			rawFrame := bytes.Clone(frame)
			trimmed := bytes.TrimSpace(rawFrame)
			frame = frame[:0]
			if len(trimmed) == 0 {
				return true
			}
			payload := helps.GeminiInteractionsSSEPayload(rawFrame)
			if len(payload) == 0 && helps.GeminiInteractionsSSEDone(rawFrame) {
				payload = []byte("[DONE]")
			}
			if len(payload) == 0 && len(trimmed) > 0 && trimmed[0] == '{' {
				payload = trimmed
			}
			if len(payload) > 0 {
				reporter.ObserveResponseModel(payload)
				if detail, ok := helps.ParseInteractionsStreamUsage(payload); ok {
					streamUsage.Observe(detail, true)
				}
				if streamErr := checkGoogleUltraInteractionsStreamError(payload); streamErr != nil {
					streamErr = e.enrichGoogleUltraStatusErr(ctx, auth, accessToken, settings.ClientVersion, streamErr)
					reporter.PublishFailure(ctx, streamErr)
					select {
					case out <- cliproxyexecutor.StreamChunk{Err: streamErr}:
					case <-ctx.Done():
					}
					return false
				}
				if isGoogleUltraInteractionsTerminalEvent(payload) {
					sawTerminal = true
				}
				replay.ObserveInteractions(payload)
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
			translatedInput := normalizeGoogleUltraInteractionsEventPayload(payload)
			lines := helps.TranslateStreamWithClaudeInputTokens(ctx, sdktranslator.FormatInteractions, responseFormat, req.Model, helps.ApplyPatchOriginalRequest(req, opts), body, translatedInput, &param, claudeInputTokens)
			helps.RecordApplyPatchStreamFailure(ctx, param, reporter, statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage})
			if replay != nil && isGoogleUltraInteractionsTerminalEvent(payload) && helps.ApplyPatchTranslationError(param) == nil && ctx.Err() == nil {
				// Publish before forwarding response.completed: a client may reconnect immediately.
				for _, line := range lines {
					completed := ojson.ParseBytes(helps.GeminiInteractionsSSEPayload(line))
					if completed.Get("type").String() == "response.completed" {
						replay.RecordCompleted(completed.Get("response"))
					}
				}
			}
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
			return
		}
		if ctx.Err() == nil && !sawTerminal {
			truncErr := statusErr{code: http.StatusBadGateway, msg: "Google Interactions stream ended before a terminal event", streamTruncated: true}
			helps.RecordAPIResponseError(ctx, e.cfg, truncErr)
			if !streamUsage.PublishFailure(ctx, reporter, truncErr) {
				reporter.PublishFailure(ctx, truncErr)
			}
			select {
			case out <- cliproxyexecutor.StreamChunk{Err: truncErr}:
			case <-ctx.Done():
			}
		}
	}()
	return &cliproxyexecutor.StreamResult{Headers: httpResp.Header.Clone(), Chunks: out}, nil
}

// CountTokens returns 501 because Google AI Ultra per-user quota tokens only support the Interactions endpoint.
func (e *GoogleUltraExecutor) CountTokens(_ context.Context, _ *cliproxyauth.Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, statusErr{code: http.StatusNotImplemented, msg: "countTokens is not supported for google-ultra"}
}

// Refresh renews the Google AI Ultra OAuth access token using the credential device-bound DPoP key
// and persists any rotated DPoP nonce.
func (e *GoogleUltraExecutor) Refresh(ctx context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	if _, errCfg := googleultra.ResolveExecutionSettings(e.cfg); errCfg != nil {
		return nil, statusErr{code: http.StatusServiceUnavailable, msg: errCfg.Error()}
	}
	if refreshed, handled, errHome := helps.RefreshAuthViaHome(ctx, e.cfg, auth); handled {
		return refreshed, errHome
	}
	if auth == nil {
		return nil, statusErr{code: http.StatusInternalServerError, msg: "google-ultra executor: auth is nil"}
	}

	client := helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, googleultra.TokenTimeout)
	return sdkauth.RefreshGoogleUltra(ctx, e.cfg, auth, client, e.tokenURL)
}

func (e *GoogleUltraExecutor) prepareThoughtReplay(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, targetName, endpointURL, accessToken string) *helps.GoogleUltraThoughtReplay {
	if auth == nil {
		return nil
	}
	credential := sdkauth.GoogleUltraRefreshToken(auth)
	if credential == "" {
		credential = accessToken
	}
	return e.thoughtReplay.Prepare(ctx, e.cfg, req, opts, auth.ID, credential, endpointURL, targetName)
}

func (e *GoogleUltraExecutor) buildInteractionsRequestBody(ctx context.Context, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, targetName string, stream bool, replay *helps.GoogleUltraThoughtReplay) ([]byte, error) {
	isCompat := helps.APIKeyModelIsCompat(req)
	if len(opts.OriginalRequest) == 0 {
		opts.OriginalRequest = req.Payload
	}
	payload := replay.Restore(req.Payload)
	originalTranslated, body, errTranslate := helps.TranslateGeminiInteractionsRequestPair(ctx, e.cfg, targetName, payload, opts, stream, isCompat)
	if errTranslate != nil {
		return nil, errTranslate
	}
	doc := ojson.NewDoc(body)
	if targetName != "" {
		helps.SetStringIfDifferentDoc(doc, "model", targetName)
	}
	fromFormat := opts.SourceFormat.String()
	if strings.TrimSpace(fromFormat) == "" {
		fromFormat = sdktranslator.FormatInteractions.String()
	}
	if errThinking := helps.ApplyRequestThinkingDocContext(ctx, doc, req, opts, fromFormat, sdktranslator.FormatInteractions.String(), constant.GoogleUltra); errThinking != nil {
		return nil, errThinking
	}
	helps.SanitizeGeminiInteractionsUnsupportedInputIDsDoc(doc, false)
	helps.SanitizeGeminiInteractionsToolSchemasDoc(doc)

	// Google AI Ultra per-user quota requests accept only documented fields; drop service_tier.
	_ = util.DeleteJSONDocIfExists(doc, "service_tier")
	helps.SetBoolIfDifferentDoc(doc, "store", false)
	helps.SetBoolIfDifferentDoc(doc, "stream", stream)

	requestedModel := helps.PayloadRequestedModel(opts, req.Model)
	requestPath := helps.PayloadRequestPath(opts)
	// Payload configuration is the final semantic barrier before serialization.
	helps.ApplyPayloadConfigWithRequestDoc(e.cfg, targetName, "interactions", opts.SourceFormat.String(), "", doc, originalTranslated, requestedModel, requestPath, opts.Headers)
	if replay != nil && doc.Get("model").String() != targetName {
		replay.Disable()
		if !bytes.Equal(payload, req.Payload) {
			return nil, statusErr{code: http.StatusBadRequest, msg: "Google Ultra payload changed the model after thought replay"}
		}
	}
	return doc.Bytes(), nil
}

func resolveGoogleUltraBaseURL(auth *cliproxyauth.Auth) string {
	baseURL := ""
	if auth != nil {
		if auth.Attributes != nil {
			baseURL = strings.TrimSpace(auth.Attributes["base_url"])
		}
		if baseURL == "" && auth.Metadata != nil {
			if raw, ok := auth.Metadata["base_url"].(string); ok {
				baseURL = strings.TrimSpace(raw)
			}
		}
	}
	if baseURL == "" {
		baseURL = googleultra.DefaultAPIBaseURL
	}
	return strings.TrimRight(baseURL, "/")
}

func resolveGoogleUltraInteractionsURL(auth *cliproxyauth.Auth) string {
	baseURL := resolveGoogleUltraBaseURL(auth)
	if strings.HasSuffix(strings.ToLower(baseURL), "/"+googleultra.DefaultAPIVersion) {
		return baseURL + "/interactions:createPerUserQuota"
	}
	return fmt.Sprintf("%s/%s/interactions:createPerUserQuota", baseURL, googleultra.DefaultAPIVersion)
}

func resolveGoogleUltraUsageURL(auth *cliproxyauth.Auth) string {
	baseURL := resolveGoogleUltraBaseURL(auth)
	lower := strings.ToLower(baseURL)
	interactionsVersion := "/" + googleultra.DefaultAPIVersion
	usageVersion := "/" + googleultra.UsageAPIVersion
	if strings.HasSuffix(lower, interactionsVersion) {
		baseURL = baseURL[:len(baseURL)-len(interactionsVersion)]
	} else if strings.HasSuffix(lower, usageVersion) {
		return baseURL + ":getUsagePerUserQuota"
	}
	return fmt.Sprintf("%s%s:getUsagePerUserQuota", baseURL, usageVersion)
}

func applyGoogleUltraHeaders(req *http.Request, auth *cliproxyauth.Auth, accessToken, clientVersion string, clientHeaders http.Header, stream bool) {
	if req == nil {
		return
	}
	clientVersion = strings.TrimSpace(clientVersion)
	req.Header.Set("Content-Type", "application/json")
	if clientVersion != "" {
		req.Header.Set("x-goog-api-client", clientVersion)
		req.Header.Set("User-Agent", clientVersion)
	}
	if stream {
		req.Header.Set("Accept", "text/event-stream")
	}

	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	util.ApplyCustomHeadersFromAttrs(req, attrs, clientHeaders)

	// Per-user quota requests enforce required attribution/revision headers and strip billing or DPoP headers.
	req.Header.Del("x-goog-api-key")
	req.Header.Del("x-goog-user-project")
	req.Header.Del("DPoP")
	if strings.TrimSpace(accessToken) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(accessToken))
	} else {
		req.Header.Del("Authorization")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Api-Revision", helps.GeminiInteractionsAPIRevision)
	if clientVersion != "" {
		req.Header.Set("x-goog-api-client", clientVersion)
		req.Header.Set("User-Agent", clientVersion)
	}
}

func googleUltraAccessToken(auth *cliproxyauth.Auth) string {
	if auth == nil {
		return ""
	}
	if auth.Metadata != nil {
		if token, ok := auth.Metadata["access_token"].(string); ok && strings.TrimSpace(token) != "" {
			return strings.TrimSpace(token)
		}
	}
	if ts, ok := auth.Storage.(*googleultra.GoogleUltraTokenStorage); ok && ts != nil {
		return strings.TrimSpace(ts.AccessToken)
	}
	return ""
}

// buildGoogleUltraUsageHeaders snapshots immutable static headers for the
// auxiliary usage probe without reading caller or Gin request context state.
func buildGoogleUltraUsageHeaders(auth *cliproxyauth.Auth, accessToken, clientVersion string) http.Header {
	tmpReq := &http.Request{Header: make(http.Header)}
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	util.ApplyCustomHeadersFromAttrs(tmpReq, attrs, http.Header{})

	tmpReq.Header.Del("x-goog-api-key")
	tmpReq.Header.Del("x-goog-user-project")
	tmpReq.Header.Del("DPoP")
	if trimmedToken := strings.TrimSpace(accessToken); trimmedToken != "" {
		tmpReq.Header.Set("Authorization", "Bearer "+trimmedToken)
	} else {
		tmpReq.Header.Del("Authorization")
	}
	tmpReq.Header.Set("Accept", "application/json")
	if trimmedVersion := strings.TrimSpace(clientVersion); trimmedVersion != "" {
		tmpReq.Header.Set("User-Agent", trimmedVersion)
	}
	return tmpReq.Header
}

func googleUltraAuthLogFields(auth *cliproxyauth.Auth) (string, string, string, string) {
	if auth == nil {
		return "", "", "", ""
	}
	authType, authValue := auth.AccountInfo()
	return auth.ID, auth.Label, authType, authValue
}

func newGoogleUltraStatusErr(statusCode int, headers http.Header, body []byte) statusErr {
	return newGoogleUltraStatusErrAt(statusCode, headers, body, time.Now())
}

func newGoogleUltraStatusErrAt(statusCode int, headers http.Header, body []byte, now time.Time) statusErr {
	retryAfter := helps.ParseGoogleRetryAfter(statusCode, headers, body, now)
	if retryAfter == nil && statusCode == http.StatusTooManyRequests {
		retryAfter = parseGoogleUltraRefreshesIn(body)
	}
	return statusErr{
		code:             statusCode,
		msg:              string(body),
		retryAfter:       retryAfter,
		credentialScoped: helps.IsGoogleUltraMonthlyAllowanceError(statusCode, body),
	}
}

func (e *GoogleUltraExecutor) enrichGoogleUltraStatusErr(ctx context.Context, auth *cliproxyauth.Auth, accessToken, clientVersion string, err error) error {
	if e == nil || err == nil {
		return err
	}
	var se statusErr
	if !errors.As(err, &se) {
		return err
	}
	if se.code != http.StatusTooManyRequests || !se.credentialScoped || se.retryAfter != nil {
		return err
	}
	if retryAfter := e.resolveGoogleUltraMonthlyRetryAfter(ctx, auth, accessToken, clientVersion); retryAfter != nil {
		se.retryAfter = retryAfter
		return se
	}
	return err
}

func (e *GoogleUltraExecutor) resolveGoogleUltraMonthlyRetryAfter(ctx context.Context, auth *cliproxyauth.Auth, accessToken, clientVersion string) *time.Duration {
	if trimmedToken := strings.TrimSpace(accessToken); trimmedToken != "" {
		usageURL := resolveGoogleUltraUsageURL(auth)
		authID := ""
		if auth != nil {
			authID = auth.ID
		}
		credential := sdkauth.GoogleUltraRefreshToken(auth)
		if credential == "" {
			credential = trimmedToken
		}
		// Snapshot headers and proxy-aware HTTP client synchronously before any
		// shared async flight so the background goroutine never touches caller
		// request state (such as a pooled *gin.Context).
		usageHeaders := buildGoogleUltraUsageHeaders(auth, trimmedToken, clientVersion)
		httpClient := helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, 0)
		cacheKey := helps.GoogleUltraUsageCacheKey(authID, usageURL, credential)
		fetch := func(flightCtx context.Context) (helps.GoogleUltraUsageQuota, bool, bool) {
			return e.fetchGoogleUltraUsageQuota(flightCtx, httpClient, usageURL, usageHeaders)
		}
		var (
			quota helps.GoogleUltraUsageQuota
			ok    bool
		)
		if e.usageCache != nil {
			quota, ok = e.usageCache.Lookup(ctx, cacheKey, fetch)
		} else {
			quota, ok, _ = fetch(ctx)
		}
		if ok {
			if !quota.Exhausted() {
				return nil
			}
			if quota.HasResetTime {
				return helps.GoogleUltraQuotaRetryAfter(quota.ResetAt, e.now())
			}
		}
	}
	if auth != nil && len(auth.Quota.Signals) > 0 {
		return helps.GoogleUltraQuotaSignalRetryAfter(auth.Quota.Signals, e.now())
	}
	return nil
}

func (e *GoogleUltraExecutor) fetchGoogleUltraUsageQuota(ctx context.Context, httpClient *http.Client, usageURL string, headers http.Header) (helps.GoogleUltraUsageQuota, bool, bool) {
	if httpClient == nil {
		return helps.GoogleUltraUsageQuota{}, false, false
	}
	httpReq, errReq := http.NewRequestWithContext(ctx, http.MethodGet, usageURL, nil)
	if errReq != nil {
		return helps.GoogleUltraUsageQuota{}, false, false
	}
	httpReq.Header = headers.Clone()

	httpResp, errDo := httpClient.Do(httpReq)
	if errDo != nil {
		log.Debugf("google-ultra executor: usage quota lookup failed: %v", errDo)
		return helps.GoogleUltraUsageQuota{}, false, false
	}
	defer func() {
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("google-ultra executor: close usage quota response body error: %v", errClose)
		}
	}()

	data, errRead := io.ReadAll(io.LimitReader(httpResp.Body, googleultra.MaxTokenResponseBytes+1))
	if errRead != nil {
		log.Debugf("google-ultra executor: read usage quota response failed: %v", errRead)
		return helps.GoogleUltraUsageQuota{}, false, false
	}
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		log.Debugf("google-ultra executor: usage quota lookup returned status %d", httpResp.StatusCode)
		cacheNegative := httpResp.StatusCode == http.StatusBadRequest ||
			httpResp.StatusCode == http.StatusForbidden ||
			httpResp.StatusCode == http.StatusNotFound
		return helps.GoogleUltraUsageQuota{}, false, cacheNegative
	}
	if len(data) > googleultra.MaxTokenResponseBytes {
		log.Debugf("google-ultra executor: usage quota response exceeded max size")
		return helps.GoogleUltraUsageQuota{}, false, false
	}
	quota, ok := helps.ParseGoogleUltraUsageQuota(data)
	if !ok {
		log.Debugf("google-ultra executor: usage quota response contained no usable quota fields")
		return helps.GoogleUltraUsageQuota{}, false, true
	}
	return quota, true, false
}

func parseGoogleUltraRefreshesIn(body []byte) *time.Duration {
	if len(body) == 0 {
		return nil
	}
	match := googleUltraRefreshesInPattern.FindSubmatch(body)
	if len(match) < 2 {
		return nil
	}
	unitMatches := googleUltraDurationUnitPattern.FindAllSubmatch(match[1], -1)
	if len(unitMatches) == 0 {
		return nil
	}
	var total time.Duration
	for _, m := range unitMatches {
		if len(m) < 3 {
			continue
		}
		n, errAtoi := strconv.Atoi(string(m[1]))
		if errAtoi != nil || n <= 0 {
			continue
		}
		unit := strings.ToLower(string(m[2]))
		switch {
		case strings.HasPrefix(unit, "day"):
			total += time.Duration(n) * 24 * time.Hour
		case strings.HasPrefix(unit, "hour"):
			total += time.Duration(n) * time.Hour
		case strings.HasPrefix(unit, "minute"):
			total += time.Duration(n) * time.Minute
		case strings.HasPrefix(unit, "second"):
			total += time.Duration(n) * time.Second
		}
	}
	if total <= 0 {
		return nil
	}
	return &total
}

func googleUltraInteractionsEventType(payload []byte) string {
	if len(payload) == 0 || payload[0] != '{' {
		return ""
	}
	eventType := strings.TrimSpace(ojson.GetBytesNoCopy(payload, "event_type").String())
	if eventType == "" {
		eventType = strings.TrimSpace(ojson.GetBytesNoCopy(payload, "type").String())
	}
	return eventType
}

func isGoogleUltraInteractionsTerminalEvent(payload []byte) bool {
	if bytes.Equal(bytes.TrimSpace(payload), []byte("[DONE]")) {
		return true
	}
	switch googleUltraInteractionsEventType(payload) {
	case "interaction.completed", "interaction.complete", "interaction.done",
		"interaction.incomplete", "interaction.failed", "interaction.cancelled", "interaction.canceled":
		return true
	}
	return false
}

func normalizeGoogleUltraInteractionsEventPayload(payload []byte) []byte {
	if len(payload) == 0 || payload[0] != '{' {
		return payload
	}
	eventType := strings.TrimSpace(ojson.GetBytesNoCopy(payload, "event_type").String())
	typeField := strings.TrimSpace(ojson.GetBytesNoCopy(payload, "type").String())
	// Translators only recognize interaction.completed/finish as terminal events.
	// Map the other terminal aliases onto interaction.completed so translated
	// streams still emit a finish chunk instead of ending silently.
	incomplete := eventType == "interaction.incomplete" || typeField == "interaction.incomplete"
	rewriteEvent := eventType == "interaction.complete" || eventType == "interaction.done" || eventType == "interaction.incomplete"
	rewriteType := typeField == "interaction.complete" || typeField == "interaction.done" || typeField == "interaction.incomplete"
	if !rewriteEvent && !rewriteType {
		return payload
	}
	doc := ojson.NewDoc(payload)
	if rewriteEvent {
		_ = doc.Set("event_type", "interaction.completed")
	}
	if rewriteType {
		_ = doc.Set("type", "interaction.completed")
	}
	if incomplete {
		// Translators derive the incomplete finish reason from the interaction
		// status; preserve it even when the event omits the status field.
		if interaction := doc.Get("interaction"); interaction.Exists() && interaction.IsObject() {
			_ = doc.Set("interaction.status", "incomplete")
		} else {
			_ = doc.Set("status", "incomplete")
		}
	}
	return doc.Bytes()
}

func googleUltraStreamErrorHTTPStatus(code string) int {
	code = strings.TrimSpace(code)
	// The Interactions API reports numeric codes as strings (e.g. "429").
	if status, errParse := strconv.Atoi(code); errParse == nil && status >= 400 && status <= 599 {
		return status
	}
	switch strings.ToUpper(code) {
	case "UNAVAILABLE":
		return http.StatusServiceUnavailable
	case "DEADLINE_EXCEEDED":
		return http.StatusGatewayTimeout
	case "RESOURCE_EXHAUSTED":
		return http.StatusTooManyRequests
	case "PERMISSION_DENIED":
		return http.StatusForbidden
	case "UNAUTHENTICATED":
		return http.StatusUnauthorized
	default:
		return http.StatusBadGateway
	}
}

func newGoogleUltraInteractionsError(code, msg string, payload []byte) statusErr {
	statusCode := googleUltraStreamErrorHTTPStatus(code)
	se := statusErr{code: statusCode, msg: msg}
	if statusCode == http.StatusTooManyRequests {
		se.retryAfter = helps.ParseGoogleRetryAfter(statusCode, nil, payload, time.Now())
		if se.retryAfter == nil {
			se.retryAfter = parseGoogleUltraRefreshesIn(payload)
		}
		se.credentialScoped = helps.IsGoogleUltraMonthlyAllowanceError(statusCode, payload)
	}
	return se
}

func checkGoogleUltraInteractionsResponseStatus(payload []byte) error {
	if len(payload) == 0 || payload[0] != '{' {
		return nil
	}
	// Upstream failures arrive either nested under interaction.error (the shape used by the
	// Interactions translators) or as a top-level error object.
	for _, path := range [...]string{"interaction.error", "error"} {
		errObj := ojson.GetBytesNoCopy(payload, path)
		if !errObj.Exists() || !errObj.IsObject() {
			continue
		}
		code := strings.TrimSpace(errObj.Get("code").String())
		if code == "" {
			code = strings.TrimSpace(errObj.Get("status").String())
		}
		msg := strings.TrimSpace(errObj.Get("message").String())
		if msg == "" {
			msg = "Google Interactions request failed"
		}
		if code != "" && !strings.Contains(msg, code) {
			msg = fmt.Sprintf("%s (%s)", msg, code)
		}
		return newGoogleUltraInteractionsError(code, msg, payload)
	}
	status := strings.TrimSpace(ojson.GetBytesNoCopy(payload, "interaction.status").String())
	if status == "" {
		status = strings.TrimSpace(ojson.GetBytesNoCopy(payload, "status").String())
	}
	if status != "" && status != "completed" && status != "requires_action" && status != "incomplete" {
		return statusErr{code: http.StatusBadGateway, msg: fmt.Sprintf("Google Interactions API terminated with status: %s", status)}
	}
	return nil
}

func checkGoogleUltraInteractionsStreamError(payload []byte) error {
	if len(payload) == 0 || payload[0] != '{' {
		return nil
	}
	eventType := googleUltraInteractionsEventType(payload)
	if eventType == "error" {
		code := strings.TrimSpace(ojson.GetBytesNoCopy(payload, "error.code").String())
		if code == "" {
			code = strings.TrimSpace(ojson.GetBytesNoCopy(payload, "error.status").String())
		}
		msg := strings.TrimSpace(ojson.GetBytesNoCopy(payload, "error.message").String())
		if msg == "" {
			msg = "Google Interactions stream failed"
		}
		if code != "" && !strings.Contains(msg, code) {
			msg = fmt.Sprintf("%s (%s)", msg, code)
		}
		return newGoogleUltraInteractionsError(code, msg, payload)
	}
	switch eventType {
	case "interaction.completed", "interaction.complete", "interaction.done", "interaction.incomplete":
		return checkGoogleUltraInteractionsResponseStatus(payload)
	case "interaction.failed", "interaction.cancelled", "interaction.canceled":
		if errStatus := checkGoogleUltraInteractionsResponseStatus(payload); errStatus != nil {
			return errStatus
		}
		// A failure event without any error or status field must still be reported,
		// otherwise the attempt is booked as successful.
		return statusErr{code: http.StatusBadGateway, msg: fmt.Sprintf("Google Interactions interaction %s", strings.TrimPrefix(eventType, "interaction."))}
	}
	return nil
}

func extractGoogleUltraFinalInteractionFromSSE(data []byte) ([]byte, error) {
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(nil, streamScannerBuffer)
	scanner.Split(helps.ScanInteractionsSSELines)

	type synthStep struct {
		stepType  string
		rawStep   []byte
		text      strings.Builder
		thought   strings.Builder
		arguments strings.Builder
		signature string
		stopped   bool
	}
	var frame []byte
	var completed []byte
	stepsByIndex := make(map[int]*synthStep)
	nextFallbackIndex := 0
	activeIndex := -1

	getStep := func(payload []byte, startNew bool, expectedType string) *synthStep {
		var idx int
		if idxNode := ojson.GetBytesNoCopy(payload, "index"); idxNode.Exists() {
			idx = int(idxNode.Int())
		} else if idxNode := ojson.GetBytesNoCopy(payload, "step.index"); idxNode.Exists() {
			idx = int(idxNode.Int())
		} else if !startNew && activeIndex >= 0 {
			if cur := stepsByIndex[activeIndex]; cur != nil {
				reuse := false
				switch {
				case expectedType == "thought_signature":
					reuse = (cur.stepType == "" || cur.stepType == "thought" || cur.stepType == "function_call") && (!cur.stopped || cur.signature == "")
				case expectedType == "":
					reuse = true
				case !cur.stopped && (cur.stepType == "" || cur.stepType == expectedType):
					reuse = true
				}
				if reuse {
					idx = activeIndex
					return cur
				}
			}
			idx = nextFallbackIndex
		} else {
			idx = nextFallbackIndex
		}
		if idx >= nextFallbackIndex {
			nextFallbackIndex = idx + 1
		}
		activeIndex = idx
		st := stepsByIndex[idx]
		if st == nil {
			st = &synthStep{}
			stepsByIndex[idx] = st
		}
		return st
	}

	mergeSnapshotText := func(buf *strings.Builder, snapshot string) {
		if snapshot == "" {
			return
		}
		existing := buf.String()
		if existing == snapshot || strings.HasPrefix(existing, snapshot) {
			return
		}
		if existing == "" {
			buf.WriteString(snapshot)
			return
		}
		if strings.HasPrefix(snapshot, existing) {
			buf.WriteString(snapshot[len(existing):])
			return
		}
		buf.Reset()
		buf.WriteString(snapshot)
	}

	captureThoughtSig := func(st *synthStep, node ojson.Result) {
		for _, field := range []string{"signature", "thought_signature", "thoughtSignature"} {
			if sig := strings.TrimSpace(node.Get(field).String()); sig != "" {
				st.signature = strings.Clone(sig)
				return
			}
		}
	}

	mergeStepObject := func(st *synthStep, step ojson.Result) {
		if !step.Exists() || !step.IsObject() {
			return
		}
		stepType := step.Get("type").String()
		if stepType != "" {
			st.stepType = stepType
		}
		switch st.stepType {
		case "function_call":
			captureThoughtSig(st, step)
			var doc *ojson.Doc
			if len(st.rawStep) == 0 {
				doc = ojson.NewDocString(`{"type":"function_call"}`)
			} else {
				doc = ojson.NewDoc(st.rawStep)
			}
			step.ForEach(func(k, v ojson.Result) bool {
				key := k.String()
				if key == "" || !v.Exists() || v.Type == ojson.Null {
					return true
				}
				if v.Type == ojson.String && v.String() == "" {
					return true
				}
				if key == "arguments" && v.IsObject() && len(v.Map()) == 0 && len(st.rawStep) > 0 && ojson.GetBytesNoCopy(st.rawStep, "arguments").Exists() {
					return true
				}
				_ = doc.SetRaw(key, v.Raw)
				return true
			})
			st.rawStep = doc.Bytes()
		case "model_output":
			var snapshot strings.Builder
			step.Get("content").ForEach(func(_, part ojson.Result) bool {
				snapshot.WriteString(part.Get("text").String())
				return true
			})
			mergeSnapshotText(&st.text, snapshot.String())
		case "thought":
			captureThoughtSig(st, step)
			var snapshot strings.Builder
			summary := step.Get("summary")
			if !summary.Exists() {
				summary = step.Get("content")
			}
			summary.ForEach(func(_, part ojson.Result) bool {
				snapshot.WriteString(part.Get("text").String())
				return true
			})
			mergeSnapshotText(&st.thought, snapshot.String())
		}
	}

	processFrame := func() error {
		rawFrame := bytes.Clone(frame)
		frame = frame[:0]
		payload := helps.GeminiInteractionsSSEPayload(rawFrame)
		if len(payload) == 0 {
			return nil
		}
		if streamErr := checkGoogleUltraInteractionsStreamError(payload); streamErr != nil {
			return streamErr
		}
		eventType := googleUltraInteractionsEventType(payload)
		switch eventType {
		case "step.start":
			step := ojson.GetBytesNoCopy(payload, "step")
			st := getStep(payload, true, step.Get("type").String())
			if step.Exists() && step.IsObject() {
				mergeStepObject(st, step)
			}
		case "step.stop":
			step := ojson.GetBytesNoCopy(payload, "step")
			st := getStep(payload, false, "")
			if step.Exists() && step.IsObject() {
				mergeStepObject(st, step)
			}
			st.stopped = true
		case "step.delta":
			delta := ojson.GetBytesNoCopy(payload, "delta")
			deltaType := delta.Get("type").String()
			switch deltaType {
			case "text":
				st := getStep(payload, false, "model_output")
				if st.stepType == "" {
					st.stepType = "model_output"
				}
				st.text.WriteString(delta.Get("text").String())
			case "thought", "thought_summary", "raw_thought":
				st := getStep(payload, false, "thought")
				if st.stepType == "" {
					st.stepType = "thought"
				}
				if txt := delta.Get("text").String(); txt != "" {
					st.thought.WriteString(txt)
				} else if txt := delta.Get("content.text").String(); txt != "" {
					st.thought.WriteString(txt)
				}
			case "thought_signature":
				st := getStep(payload, false, "thought_signature")
				if st.stepType == "" {
					st.stepType = "thought"
				}
				captureThoughtSig(st, delta)
			case "arguments_delta":
				st := getStep(payload, false, "function_call")
				if st.stepType == "" {
					st.stepType = "function_call"
				}
				st.arguments.WriteString(delta.Get("arguments").String())
			}
		case "interaction.completed", "interaction.complete", "interaction.done", "interaction.incomplete":
			normalized := normalizeGoogleUltraInteractionsEventPayload(payload)
			if interaction := ojson.GetBytesNoCopy(normalized, "interaction"); interaction.Exists() && interaction.IsObject() {
				completed = []byte(interaction.Raw)
			} else {
				completed = normalized
			}
		}
		return nil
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
		if len(bytes.TrimSpace(line)) == 0 {
			if hasNewline {
				if errFrame := processFrame(); errFrame != nil {
					return nil, errFrame
				}
			}
			continue
		}
		if len(frame) > 0 {
			frame = append(frame, '\n')
		}
		frame = append(frame, line...)
	}
	if errScan := scanner.Err(); errScan != nil {
		return nil, errScan
	}
	if len(frame) > 0 {
		if errFrame := processFrame(); errFrame != nil {
			return nil, errFrame
		}
	}
	if len(completed) == 0 {
		return nil, statusErr{code: http.StatusBadGateway, msg: "Google Interactions stream ended before a terminal event"}
	}

	buildSynthThoughtStep := func(st *synthStep) []byte {
		thoughtDoc := ojson.NewDocString(`{"type":"thought"}`)
		if st.signature != "" {
			_ = thoughtDoc.Set("signature", st.signature)
		}
		if st.thought.Len() > 0 {
			summaryDoc := ojson.NewDocString(`{"type":"text","text":""}`)
			_ = summaryDoc.Set("text", st.thought.String())
			_ = thoughtDoc.SetRawBytes("summary", helps.JoinRawJSONArray([][]byte{summaryDoc.Bytes()}))
		}
		return thoughtDoc.Bytes()
	}

	readStepSig := func(node ojson.Result) string {
		for _, field := range []string{"signature", "thought_signature", "thoughtSignature"} {
			if sig := strings.TrimSpace(node.Get(field).String()); sig != "" {
				return sig
			}
		}
		return ""
	}

	readStepCallID := func(node ojson.Result) string {
		if id := strings.TrimSpace(node.Get("call_id").String()); id != "" {
			return id
		}
		return strings.TrimSpace(node.Get("id").String())
	}

	indexes := make([]int, 0, len(stepsByIndex))
	for idx := range stepsByIndex {
		indexes = append(indexes, idx)
	}
	sort.Ints(indexes)

	// If the terminal interaction omitted steps, synthesize them from streamed step state in index order.
	if steps := ojson.GetBytesNoCopy(completed, "steps"); !steps.Exists() || !steps.IsArray() || len(steps.Array()) == 0 {
		var synthSteps [][]byte
		for _, idx := range indexes {
			st := stepsByIndex[idx]
			switch st.stepType {
			case "thought":
				if st.thought.Len() == 0 && st.signature == "" {
					continue
				}
				synthSteps = append(synthSteps, buildSynthThoughtStep(st))
			case "model_output":
				if st.text.Len() == 0 {
					continue
				}
				textDoc := ojson.NewDocString(`{"type":"model_output","content":[{"type":"text","text":""}]}`)
				_ = textDoc.Set("content.0.text", st.text.String())
				synthSteps = append(synthSteps, textDoc.Bytes())
			case "function_call":
				if len(st.rawStep) > 0 {
					callDoc := ojson.NewDoc(st.rawStep)
					if st.signature != "" && strings.TrimSpace(ojson.GetBytesNoCopy(st.rawStep, "signature").String()) == "" {
						_ = callDoc.Set("signature", st.signature)
					}
					if st.arguments.Len() > 0 {
						argNode := ojson.GetBytesNoCopy(st.rawStep, "arguments")
						if !argNode.Exists() || (argNode.IsObject() && len(argNode.Map()) == 0) {
							rawArgs := strings.TrimSpace(st.arguments.String())
							if ojson.Valid(rawArgs) {
								_ = callDoc.SetRaw("arguments", rawArgs)
							}
						}
					}
					synthSteps = append(synthSteps, callDoc.Bytes())
				}
			}
		}
		if len(synthSteps) > 0 {
			doc := ojson.NewDoc(completed)
			_ = doc.SetRawBytes("steps", helps.JoinRawJSONArray(synthSteps))
			completed = doc.Bytes()
		}
		return completed, nil
	}

	// When the terminal snapshot includes steps but omits streamed thought signatures,
	// merge missing signatures back into completed.steps before returning to translators.
	completedSteps := ojson.GetBytesNoCopy(completed, "steps").Array()
	existingSigs := make(map[string]bool)
	type mergedStep struct {
		raw      []byte
		stepType string
		callID   string
		sig      string
	}
	entries := make([]mergedStep, 0, len(completedSteps))
	for _, step := range completedSteps {
		sig := readStepSig(step)
		if sig != "" {
			existingSigs[sig] = true
		}
		entries = append(entries, mergedStep{
			raw:      []byte(step.Raw),
			stepType: step.Get("type").String(),
			callID:   readStepCallID(step),
			sig:      sig,
		})
	}

	hasMissingSig := false
	for _, idx := range indexes {
		if st := stepsByIndex[idx]; st != nil && st.signature != "" && !existingSigs[st.signature] {
			hasMissingSig = true
			break
		}
	}
	if !hasMissingSig {
		return completed, nil
	}

	streamedCallID := func(st *synthStep) string {
		if st == nil || len(st.rawStep) == 0 {
			return ""
		}
		return readStepCallID(ojson.ParseBytes(st.rawStep))
	}

	readThoughtSummary := func(raw []byte) string {
		node := ojson.ParseBytes(raw)
		summary := node.Get("summary")
		if !summary.Exists() {
			summary = node.Get("content")
		}
		var b strings.Builder
		summary.ForEach(func(_, part ojson.Result) bool {
			b.WriteString(part.Get("text").String())
			return true
		})
		return b.String()
	}

	streamedNextCallIDByStep := make(map[int]string)
	for posInIndexes, idx := range indexes {
		if st := stepsByIndex[idx]; st == nil || st.stepType != "thought" {
			continue
		}
		for _, laterIdx := range indexes[posInIndexes+1:] {
			later := stepsByIndex[laterIdx]
			if later == nil {
				continue
			}
			if later.stepType == "thought" {
				break
			}
			if later.stepType == "function_call" {
				streamedNextCallIDByStep[idx] = streamedCallID(later)
				break
			}
		}
	}

	entryNextCallID := func(pos int) string {
		for j := pos + 1; j < len(entries); j++ {
			if entries[j].stepType == "thought" {
				break
			}
			if entries[j].stepType == "function_call" {
				return entries[j].callID
			}
		}
		return ""
	}

	usedStreamed := make(map[int]bool)
	changed := false

	// Pass 1: attach missing streamed signatures to matching existing completed steps.
	for i := range entries {
		if entries[i].sig != "" {
			continue
		}
		switch entries[i].stepType {
		case "function_call":
			matchedIdx := -1
			if entries[i].callID != "" {
				for _, idx := range indexes {
					st := stepsByIndex[idx]
					if usedStreamed[idx] || st == nil || st.stepType != "function_call" || st.signature == "" || existingSigs[st.signature] {
						continue
					}
					if streamedCallID(st) == entries[i].callID {
						matchedIdx = idx
						break
					}
				}
			} else if st := stepsByIndex[i]; !usedStreamed[i] && st != nil && st.stepType == "function_call" && st.signature != "" && !existingSigs[st.signature] {
				matchedIdx = i
			} else {
				for _, idx := range indexes {
					st := stepsByIndex[idx]
					if !usedStreamed[idx] && st != nil && st.stepType == "function_call" && st.signature != "" && !existingSigs[st.signature] {
						matchedIdx = idx
						break
					}
				}
			}
			if matchedIdx >= 0 {
				sig := stepsByIndex[matchedIdx].signature
				stepDoc := ojson.NewDoc(entries[i].raw)
				_ = stepDoc.Set("signature", sig)
				entries[i].raw = stepDoc.Bytes()
				entries[i].sig = sig
				existingSigs[sig] = true
				usedStreamed[matchedIdx] = true
				changed = true
			}
		case "thought":
			matchedIdx := -1
			wantNextCallID := entryNextCallID(i)
			wantSummary := readThoughtSummary(entries[i].raw)
			isUnusedSignedThought := func(idx int) bool {
				st := stepsByIndex[idx]
				return !usedStreamed[idx] && st != nil && st.stepType == "thought" && st.signature != "" && !existingSigs[st.signature]
			}
			compatibleThought := func(idx int) bool {
				if !isUnusedSignedThought(idx) {
					return false
				}
				candSummary := stepsByIndex[idx].thought.String()
				if wantSummary != "" && candSummary != "" && wantSummary != candSummary {
					return false
				}
				candNext := streamedNextCallIDByStep[idx]
				if wantNextCallID != "" && candNext != "" && wantNextCallID != candNext {
					return false
				}
				return true
			}
			// Priority 1: match by exact non-empty summary text (preferring matching following call ID,
			// while still matching exact summary when an intermediate call was omitted from the snapshot).
			if wantSummary != "" {
				fallbackSummaryIdx := -1
				for _, idx := range indexes {
					if !isUnusedSignedThought(idx) || stepsByIndex[idx].thought.String() != wantSummary {
						continue
					}
					if wantNextCallID != "" && streamedNextCallIDByStep[idx] == wantNextCallID {
						matchedIdx = idx
						break
					}
					if fallbackSummaryIdx < 0 {
						fallbackSummaryIdx = idx
					}
				}
				if matchedIdx < 0 {
					matchedIdx = fallbackSummaryIdx
				}
			}
			// Priority 2: match by following function_call ID when summary text does not conflict.
			if matchedIdx < 0 && wantNextCallID != "" {
				for _, idx := range indexes {
					if compatibleThought(idx) && streamedNextCallIDByStep[idx] == wantNextCallID {
						matchedIdx = idx
						break
					}
				}
			}
			// Priority 3: same index if compatible.
			if matchedIdx < 0 && compatibleThought(i) {
				matchedIdx = i
			}
			// Priority 4: first compatible unused streamed thought (never crossing explicit summary or call IDs).
			if matchedIdx < 0 {
				for _, idx := range indexes {
					if compatibleThought(idx) {
						matchedIdx = idx
						break
					}
				}
			}
			if matchedIdx >= 0 {
				sig := stepsByIndex[matchedIdx].signature
				stepDoc := ojson.NewDoc(entries[i].raw)
				_ = stepDoc.Set("signature", sig)
				entries[i].raw = stepDoc.Bytes()
				entries[i].sig = sig
				existingSigs[sig] = true
				usedStreamed[matchedIdx] = true
				changed = true
			}
		}
	}

	// Pass 2: insert any streamed signed thought steps completely omitted from completed.steps.
	for posInIndexes, idx := range indexes {
		st := stepsByIndex[idx]
		if usedStreamed[idx] || st == nil || st.stepType != "thought" || st.signature == "" || existingSigs[st.signature] {
			continue
		}
		insertAt := len(entries)
		var nextCallID string
		for _, laterIdx := range indexes[posInIndexes+1:] {
			if later := stepsByIndex[laterIdx]; later != nil && later.stepType == "function_call" {
				nextCallID = streamedCallID(later)
				break
			}
		}
		if nextCallID != "" {
			for i := range entries {
				if entries[i].stepType == "function_call" && entries[i].callID == nextCallID {
					insertAt = i
					break
				}
			}
		}
		if insertAt == len(entries) {
			for i := range entries {
				if entries[i].stepType == "function_call" && entries[i].sig == "" && (i == 0 || entries[i-1].stepType != "thought" || entries[i-1].sig == "") {
					insertAt = i
					break
				}
			}
		}
		thoughtEntry := mergedStep{
			raw:      buildSynthThoughtStep(st),
			stepType: "thought",
			sig:      st.signature,
		}
		entries = slices.Insert(entries, insertAt, thoughtEntry)
		existingSigs[st.signature] = true
		usedStreamed[idx] = true
		changed = true
	}

	if changed {
		mergedRaw := make([][]byte, 0, len(entries))
		for _, entry := range entries {
			mergedRaw = append(mergedRaw, entry.raw)
		}
		doc := ojson.NewDoc(completed)
		_ = doc.SetRawBytes("steps", helps.JoinRawJSONArray(mergedRaw))
		completed = doc.Bytes()
	}
	return completed, nil
}
