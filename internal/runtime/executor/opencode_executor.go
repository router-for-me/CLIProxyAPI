package executor

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	opencodeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/opencode"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

const openCodeAttemptRouteKey = "opencode_attempt_route"

var _ cliproxyauth.ProviderExecutor = (*OpenCodeExecutor)(nil)
var _ cliproxyauth.RequestAuthPreparer = (*OpenCodeExecutor)(nil)

// OpenCodeExecutor executes inference requests across the four OpenCode wire formats.
type OpenCodeExecutor struct {
	cfg *config.Config
	now func() time.Time
}

// NewOpenCodeExecutor constructs a new OpenCode executor.
func NewOpenCodeExecutor(cfg *config.Config) *OpenCodeExecutor {
	return &OpenCodeExecutor{cfg: cfg, now: time.Now}
}

// WithClock changes the clock used for catalog and token freshness checks.
func (e *OpenCodeExecutor) WithClock(now func() time.Time) *OpenCodeExecutor {
	if e == nil {
		e = &OpenCodeExecutor{}
	}
	if now != nil {
		e.now = now
	}
	return e
}

// WithConfig returns a copy using the supplied configuration.
func (e *OpenCodeExecutor) WithConfig(cfg *config.Config) *OpenCodeExecutor {
	if e == nil {
		return NewOpenCodeExecutor(cfg)
	}
	return &OpenCodeExecutor{cfg: cfg, now: e.now}
}

// Identifier returns the provider key handled by this executor.
func (e *OpenCodeExecutor) Identifier() string {
	return opencodeauth.ProviderID
}

type openCodeAttemptRoute struct {
	catalog *opencodeauth.Catalog
	route   opencodeauth.Route
}

// PlanRequestRoute resolves the upstream wire route before request translation.
func (e *OpenCodeExecutor) PlanRequestRoute(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, countOnly bool) (cliproxyexecutor.Options, error) {
	plan, err := e.resolveRoute(auth, req)
	if err != nil {
		return opts, err
	}
	opts.Metadata = maps.Clone(opts.Metadata)
	if opts.Metadata == nil {
		opts.Metadata = make(map[string]any, 1)
	}
	opts.Metadata[openCodeAttemptRouteKey] = plan
	return opts, nil
}

// RequestToFormat reports the upstream wire format selected after auth selection.
func (e *OpenCodeExecutor) RequestToFormat(_ cliproxyexecutor.Request, opts cliproxyexecutor.Options) sdktranslator.Format {
	if plan, ok := opts.Metadata[openCodeAttemptRouteKey].(openCodeAttemptRoute); ok && plan.route.Format != "" {
		return plan.route.Format
	}
	return sdktranslator.FormatOpenAI
}

func (e *OpenCodeExecutor) resolveRoute(auth *cliproxyauth.Auth, req cliproxyexecutor.Request) (openCodeAttemptRoute, error) {
	if auth == nil {
		return openCodeAttemptRoute{}, statusErr{code: http.StatusUnauthorized, msg: "opencode: missing auth record"}
	}
	now := e.now()
	catalog := helps.ActiveOpenCodeCatalog(auth, now)
	if catalog == nil {
		if !auth.HasValidAccessToken(now) || strings.TrimSpace(sdkauth.OpenCodeAccessToken(auth)) == "" {
			return openCodeAttemptRoute{}, statusErr{code: http.StatusUnauthorized, msg: "opencode: missing or expired credentials"}
		}
		return openCodeAttemptRoute{}, statusErr{code: http.StatusNotFound, msg: "opencode: model catalog is unavailable for this account"}
	}
	model := strings.TrimSpace(thinking.ParseSuffix(req.Model).ModelName)
	route, ok := catalog.Route(model)
	if !ok {
		return openCodeAttemptRoute{}, statusErr{code: http.StatusNotFound, msg: "opencode: no supported route for this model and account"}
	}
	if _, errBase := opencodeauth.ValidateEndpointURL(route.BaseURL); errBase != nil {
		return openCodeAttemptRoute{}, statusErr{code: http.StatusBadGateway, msg: "opencode: model route has an untrusted endpoint"}
	}
	return openCodeAttemptRoute{catalog: catalog, route: route}, nil
}

func (e *OpenCodeExecutor) resolvePlannedRoute(auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (openCodeAttemptRoute, error) {
	resolved, err := e.resolveRoute(auth, req)
	if err != nil {
		return openCodeAttemptRoute{}, err
	}
	if planned, ok := opts.Metadata[openCodeAttemptRouteKey].(openCodeAttemptRoute); ok && planned.route.QualifiedID != "" {
		if planned.route.QualifiedID != resolved.route.QualifiedID || planned.route.Format != resolved.route.Format {
			return openCodeAttemptRoute{}, statusErr{code: http.StatusNotFound, msg: "opencode: model route changed after refresh"}
		}
	}
	return resolved, nil
}

type openCodePreparedRequest struct {
	route               opencodeauth.Route
	body                []byte
	originalRequest     []byte
	translatedOriginal  []byte
	requestTranslators  *sdktranslator.Registry
	responseTranslators *sdktranslator.Registry
	upstreamURL         string
	token               string
	orgID               string
	reporterModel       string
	fullModel           string
	from                sdktranslator.Format
	to                  sdktranslator.Format
	responseFormat      sdktranslator.Format
	headers             http.Header
}

func (e *OpenCodeExecutor) prepareRequest(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
	stream bool,
) (openCodePreparedRequest, error) {
	if auth == nil {
		return openCodePreparedRequest{}, statusErr{code: http.StatusUnauthorized, msg: "opencode: missing auth record"}
	}
	if opts.Alt == "responses/compact" {
		return openCodePreparedRequest{}, statusErr{code: http.StatusNotImplemented, msg: "opencode: /responses/compact not supported"}
	}
	if opts.SourceFormat == sdktranslator.FormatOpenAIDecisions {
		return openCodePreparedRequest{}, statusErr{code: http.StatusNotFound, msg: "opencode: Decisions protocol is not supported"}
	}
	plan, errPlan := e.resolvePlannedRoute(auth, req, opts)
	if errPlan != nil {
		return openCodePreparedRequest{}, errPlan
	}
	route := plan.route
	token := sdkauth.OpenCodeAccessToken(auth)
	if token == "" {
		return openCodePreparedRequest{}, statusErr{code: http.StatusUnauthorized, msg: "opencode: missing access token"}
	}
	orgID := sdkauth.OpenCodeOrgID(auth)
	from := opts.SourceFormat
	to := route.Format
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	requestTranslators := helps.OpenCodeTranslationRegistry(from, to)
	responseTranslators := helps.OpenCodeTranslationRegistry(responseFormat, to)
	if from != to && !requestTranslators.HasRequestTransformer(from, to) {
		return openCodePreparedRequest{}, statusErr{code: http.StatusBadRequest, msg: "opencode: unsupported request protocol for this model"}
	}
	if to != responseFormat {
		if stream {
			if !responseTranslators.HasStreamResponseTransformer(responseFormat, to) {
				return openCodePreparedRequest{}, statusErr{code: http.StatusBadRequest, msg: "opencode: unsupported response protocol for this model"}
			}
		} else if !responseTranslators.HasNonStreamResponseTransformer(responseFormat, to) {
			return openCodePreparedRequest{}, statusErr{code: http.StatusBadRequest, msg: "opencode: unsupported response protocol for this model"}
		}
	}
	originalSource := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalSource = opts.OriginalRequest
	}
	originalRequest := bytes.Clone(originalSource)
	translatedOriginal, body, _, errTranslate := helps.TranslateOpenCodeRequestPair(
		ctx,
		requestTranslators,
		from,
		to,
		route.ModelID,
		originalRequest,
		req.Payload,
		stream,
	)
	if errTranslate != nil {
		return openCodePreparedRequest{}, statusErr{code: http.StatusBadRequest, msg: errTranslate.Error()}
	}
	doc := ojson.NewDoc(body)
	if to != sdktranslator.FormatGemini {
		helps.SetStringIfDifferentDoc(doc, "model", route.ModelID)
	}
	switch to {
	case sdktranslator.FormatOpenAI:
		helps.SetBoolIfDifferentDoc(doc, "stream", stream)
		if stream {
			helps.SetBoolIfDifferentDoc(doc, "stream_options.include_usage", true)
		}
	case sdktranslator.FormatOpenAIResponse:
		helps.SetBoolIfDifferentDoc(doc, "stream", stream)
	case sdktranslator.FormatClaude:
		helps.SetBoolIfDifferentDoc(doc, "stream", stream)
		if !doc.Get("max_tokens").Exists() || doc.Get("max_tokens").Int() <= 0 {
			limit := route.Model.MaxOutputTokens
			if limit <= 0 {
				limit = 4096
			}
			_ = doc.Set("max_tokens", limit)
		}
	}
	requestedModel := helps.PayloadRequestedModel(opts, req.Model)
	requestPath := helps.PayloadRequestPath(opts)
	if errThinking := helps.ApplyRequestThinkingDoc(doc, req, opts, from.String(), to.String(), e.Identifier()); errThinking != nil {
		return openCodePreparedRequest{}, errThinking
	}
	helps.ApplyPayloadConfigWithRequestForExecutorDoc(
		e.cfg,
		e.Identifier(),
		route.ModelID,
		to.String(),
		from.String(),
		"",
		doc,
		translatedOriginal,
		requestedModel,
		requestPath,
		opts.Headers,
		route.QualifiedID,
	)
	body = doc.Bytes()
	if stream && to == sdktranslator.FormatOpenAI && responseFormat == sdktranslator.FormatClaude && ojson.GetBytesNoCopy(originalRequest, "stream").Type != ojson.True {
		translationDoc := ojson.NewDoc(originalRequest)
		if errSet := translationDoc.Set("stream", true); errSet == nil {
			originalRequest = translationDoc.Bytes()
		}
	}
	upstreamURL, errURL := helps.OpenCodeRouteURL(route, stream)
	if errURL != nil {
		return openCodePreparedRequest{}, statusErr{code: http.StatusBadGateway, msg: "opencode: unsupported wire format"}
	}
	fullModel := strings.TrimSpace(thinking.ParseSuffix(req.Model).ModelName)
	if fullModel == "" {
		fullModel = route.QualifiedID
	}
	return openCodePreparedRequest{
		route:               route,
		body:                body,
		originalRequest:     originalRequest,
		translatedOriginal:  translatedOriginal,
		requestTranslators:  requestTranslators,
		responseTranslators: responseTranslators,
		upstreamURL:         upstreamURL,
		token:               token,
		orgID:               orgID,
		reporterModel:       fullModel,
		fullModel:           fullModel,
		from:                from,
		to:                  to,
		responseFormat:      responseFormat,
		headers:             opts.Headers,
	}, nil
}

func (e *OpenCodeExecutor) send(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	prepared openCodePreparedRequest,
	stream bool,
	reporter *helps.UsageReporter,
) (*http.Response, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, prepared.upstreamURL, bytes.NewReader(prepared.body))
	if err != nil {
		return nil, statusErr{code: http.StatusBadGateway, msg: "opencode: failed to build upstream request"}
	}
	helps.SetOpenCodeInferenceHeaders(httpReq.Header, prepared.token, prepared.orgID, prepared.route, prepared.headers, stream)
	reporter.SetUpstreamModel(prepared.route.QualifiedID)
	reporter.SetTranslatedRequestMetadata(prepared.body, prepared.to.String())
	authID, authLabel, authType, authValue := "", "", "", ""
	if auth != nil {
		authID, authLabel = auth.ID, auth.Label
		authType, authValue = auth.AccountInfo()
	}
	helps.RecordAPIRequest(ctx, e.cfg, helps.UpstreamRequestLog{
		URL:       prepared.upstreamURL,
		Method:    http.MethodPost,
		Headers:   httpReq.Header.Clone(),
		Body:      prepared.body,
		Provider:  e.Identifier(),
		AuthID:    authID,
		AuthLabel: authLabel,
		AuthType:  authType,
		AuthValue: authValue,
	})
	client := *helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, 0)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if reporter != nil {
		client = *reporter.TrackHTTPClient(&client)
	}
	resp, errDo := client.Do(httpReq.WithContext(ctx))
	if errDo != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, errDo)
		return nil, errDo
	}
	helps.RecordAPIResponseMetadata(ctx, e.cfg, resp.StatusCode, resp.Header.Clone())
	decoded, errDecode := helps.DecodeResponseBody(resp.Body, resp.Header)
	if errDecode != nil {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("opencode executor: close response body: %v", errClose)
		}
		helps.RecordAPIResponseError(ctx, e.cfg, errDecode)
		return nil, statusErr{code: http.StatusBadGateway, msg: "opencode: invalid upstream content encoding"}
	}
	resp.Body = decoded
	resp.Header.Del("Content-Encoding")
	resp.Header.Del("Content-Length")
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		payload, errRead := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("opencode executor: close error response body: %v", errClose)
		}
		if errRead != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, errRead)
		}
		helps.AppendAPIResponseChunk(ctx, e.cfg, payload)
		return nil, newOpenAICompatStatusError(resp.StatusCode, resp.Header, payload)
	}
	return resp, nil
}

// Execute performs a non-streaming OpenCode inference request.
func (e *OpenCodeExecutor) Execute(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (resp cliproxyexecutor.Response, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx = helps.EnsureSessionContext(ctx, opts, req.Payload)
	reporter := helps.NewExecutorUsageReporter(ctx, e, strings.TrimSpace(thinking.ParseSuffix(req.Model).ModelName), auth)
	defer reporter.TrackFailure(ctx, &err)
	prepared, errPrepare := e.prepareRequest(ctx, auth, req, opts, false)
	if errPrepare != nil {
		return resp, errPrepare
	}
	reporter.SetAttemptModel(prepared.reporterModel)
	upstreamResp, errSend := e.send(ctx, auth, prepared, false, reporter)
	if errSend != nil {
		return resp, errSend
	}
	defer func() {
		if errClose := upstreamResp.Body.Close(); errClose != nil {
			log.Errorf("opencode executor: close response body: %v", errClose)
		}
	}()
	const maxResponse = 64 << 20
	body, errRead := io.ReadAll(io.LimitReader(upstreamResp.Body, maxResponse+1))
	if errRead != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, errRead)
		return resp, errRead
	}
	if len(body) > maxResponse {
		errLarge := statusErr{code: http.StatusBadGateway, msg: "opencode: upstream response is too large"}
		helps.RecordAPIResponseError(ctx, e.cfg, errLarge)
		return resp, errLarge
	}
	helps.AppendAPIResponseChunk(ctx, e.cfg, body)
	if !ojson.ValidBytes(body) {
		errInvalid := statusErr{code: http.StatusBadGateway, msg: "opencode: invalid upstream JSON response"}
		helps.RecordAPIResponseError(ctx, e.cfg, errInvalid)
		return resp, errInvalid
	}
	if failure := openCodeResponseError(body, ""); failure != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, failure)
		return resp, failure
	}
	var state any
	out := prepared.responseTranslators.TranslateNonStream(
		ctx,
		prepared.to,
		prepared.responseFormat,
		prepared.fullModel,
		prepared.originalRequest,
		prepared.body,
		body,
		&state,
	)
	if helps.ApplyPatchTranslationError(state) != nil || len(out) == 0 {
		errTranslate := statusErr{code: http.StatusBadGateway, msg: "opencode: unable to translate upstream response"}
		helps.RecordAPIResponseError(ctx, e.cfg, errTranslate)
		return resp, errTranslate
	}
	if prepared.responseFormat == sdktranslator.FormatOpenAIResponse {
		out = helps.EnsureResponsesUsageDetails(out)
	}
	reporter.ObserveResponseModel(body)
	switch prepared.to {
	case sdktranslator.FormatClaude:
		reporter.Publish(ctx, helps.ParseClaudeUsage(body))
	case sdktranslator.FormatGemini:
		reporter.Publish(ctx, helps.ParseGeminiUsage(body))
	case sdktranslator.FormatOpenAIResponse:
		if detail, ok := helps.ParseCodexUsage(body); ok {
			reporter.Publish(ctx, detail)
		} else {
			reporter.Publish(ctx, helps.ParseOpenAIUsage(body))
		}
	default:
		reporter.Publish(ctx, helps.ParseOpenAIUsage(body))
	}
	incomplete := ojson.GetBytesNoCopy(body, "status").String() == "incomplete" || ojson.GetBytesNoCopy(body, "response.status").String() == "incomplete"
	return cliproxyexecutor.Response{Payload: out, Headers: upstreamResp.Header.Clone(), Incomplete: incomplete}, nil
}

// ExecuteStream performs a streaming OpenCode inference request.
func (e *OpenCodeExecutor) ExecuteStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (_ *cliproxyexecutor.StreamResult, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx = helps.EnsureSessionContext(ctx, opts, req.Payload)
	reporter := helps.NewExecutorUsageReporter(ctx, e, strings.TrimSpace(thinking.ParseSuffix(req.Model).ModelName), auth)
	defer reporter.TrackFailure(ctx, &err)
	prepared, errPrepare := e.prepareRequest(ctx, auth, req, opts, true)
	if errPrepare != nil {
		return nil, errPrepare
	}
	reporter.SetAttemptModel(prepared.reporterModel)
	upstreamResp, errSend := e.send(ctx, auth, prepared, true, reporter)
	if errSend != nil {
		return nil, errSend
	}
	out := make(chan cliproxyexecutor.StreamChunk)
	go e.openCodeStream(ctx, prepared, upstreamResp.Body, reporter, out)
	return &cliproxyexecutor.StreamResult{Headers: upstreamResp.Header.Clone(), Chunks: out}, nil
}

func (e *OpenCodeExecutor) openCodeStream(ctx context.Context, prepared openCodePreparedRequest, body io.ReadCloser, reporter *helps.UsageReporter, out chan<- cliproxyexecutor.StreamChunk) {
	defer close(out)
	defer func() {
		if errClose := body.Close(); errClose != nil {
			log.Errorf("opencode executor: close stream body: %v", errClose)
		}
	}()
	scanner := bufio.NewScanner(body)
	scanner.Buffer(nil, helps.StreamScannerBuffer)
	var streamUsage helps.StreamUsageBuffer
	streamUsage.SetRequestPayload(prepared.body)
	var state any
	inputTokens := helps.NewClaudeInputTokenState(prepared.from, prepared.to, prepared.responseFormat, prepared.originalRequest)
	terminal := false
	terminalDelivered := false
	streamFailed := false
	sawFinishReason := false
	defer func() {
		if streamFailed {
			return
		}
		if errCtx := ctx.Err(); errCtx != nil && !terminalDelivered {
			if !streamUsage.PublishFailure(ctx, reporter, errCtx) {
				reporter.PublishFailure(ctx, errCtx)
			}
			return
		}
		if !streamUsage.Publish(ctx, reporter) {
			reporter.EnsurePublished(ctx)
		}
	}()
	failStream := func(err error) {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		if !streamUsage.PublishFailure(ctx, reporter, err) {
			reporter.PublishFailure(ctx, err)
		}
		streamFailed = true
		select {
		case out <- cliproxyexecutor.StreamChunk{Err: err}:
		case <-ctx.Done():
		}
	}
	emitChunks := func(chunks [][]byte) bool {
		terminalEvent := false
		for _, chunk := range chunks {
			if len(chunk) == 0 || bytes.Equal(bytes.TrimSpace(chunk), []byte("[DONE]")) {
				continue
			}
			if openCodeChunkIsTerminal(prepared.responseFormat, chunk) {
				terminalEvent = true
			}
			select {
			case out <- cliproxyexecutor.StreamChunk{Payload: chunk}:
			case <-ctx.Done():
				return false
			}
		}
		if terminalEvent {
			terminalDelivered = true
		}
		return true
	}
	var upstreamEvent string
	var frameData [][]byte
	processFrame := func() bool {
		eventName := upstreamEvent
		upstreamEvent = ""
		dataLines := frameData
		frameData = nil
		if len(dataLines) == 0 {
			if strings.EqualFold(strings.TrimSpace(eventName), "error") {
				failStream(statusErr{code: http.StatusBadGateway, msg: "opencode: upstream stream error event ended without data"})
				return true
			}
			return false
		}
		payload := bytes.TrimSpace(bytes.Join(dataLines, []byte("\n")))
		if len(payload) == 0 {
			return false
		}
		isDone := bytes.Equal(payload, []byte("[DONE]"))
		if isDone {
			if prepared.to != sdktranslator.FormatOpenAI {
				return false
			}
			chunks := helps.TranslateOpenCodeResponseStream(
				ctx,
				prepared.responseTranslators,
				prepared.to,
				prepared.responseFormat,
				prepared.fullModel,
				prepared.originalRequest,
				prepared.body,
				"",
				payload,
				&state,
			)
			if helps.ApplyPatchTranslationError(state) != nil {
				failStream(statusErr{code: http.StatusBadGateway, msg: "opencode: unable to translate upstream tool call"})
				return true
			}
			chunks = inputTokens.FinalizeTranslatedUsage(ctx, prepared.responseFormat, chunks, &state)
			if !emitChunks(chunks) {
				return true
			}
			terminal = true
			terminalDelivered = true
			return true
		}
		if !ojson.ValidBytes(payload) {
			failStream(statusErr{code: http.StatusBadGateway, msg: "opencode: invalid SSE data"})
			return true
		}
		if failure := openCodeResponseError(payload, eventName); failure != nil {
			failStream(failure)
			return true
		}
		streamLine := append([]byte("data: "), payload...)
		switch prepared.to {
		case sdktranslator.FormatOpenAI:
			streamUsage.ObserveOpenAIStream(streamLine)
			sawFinishReason = sawFinishReason || ojson.GetBytesNoCopy(payload, "choices.0.finish_reason").String() != ""
		case sdktranslator.FormatClaude:
			streamUsage.ObserveClaudeStream(streamLine)
			typ := ojson.GetBytesNoCopy(payload, "type").String()
			if typ == "message_stop" || strings.EqualFold(eventName, "message_stop") {
				terminal = true
			}
		case sdktranslator.FormatOpenAIResponse:
			streamUsage.ObserveResponsesStream(payload)
			typ := ojson.GetBytesNoCopy(payload, "type").String()
			if typ == "response.completed" || typ == "response.incomplete" {
				terminal = true
			}
		case sdktranslator.FormatGemini:
			streamUsage.ObserveGeminiStream(streamLine)
			for _, candidate := range ojson.GetBytesNoCopy(payload, "candidates").Array() {
				if strings.TrimSpace(candidate.Get("finishReason").String()) != "" {
					sawFinishReason = true
					terminal = true
				}
			}
		}
		reporter.ObserveResponseModel(streamLine)
		chunks := helps.TranslateOpenCodeResponseStream(
			ctx,
			prepared.responseTranslators,
			prepared.to,
			prepared.responseFormat,
			prepared.fullModel,
			prepared.originalRequest,
			prepared.body,
			eventName,
			payload,
			&state,
		)
		if helps.ApplyPatchTranslationError(state) != nil {
			failStream(statusErr{code: http.StatusBadGateway, msg: "opencode: unable to translate upstream tool call"})
			return true
		}
		chunks = inputTokens.FinalizeTranslatedUsage(ctx, prepared.responseFormat, chunks, &state)
		if !emitChunks(chunks) {
			return true
		}
		if terminal && prepared.to != sdktranslator.FormatOpenAI && prepared.to != sdktranslator.FormatGemini {
			return true
		}
		return false
	}
	for scanner.Scan() {
		line := scanner.Bytes()
		helps.AppendAPIResponseChunk(ctx, e.cfg, line)
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			if processFrame() {
				break
			}
			continue
		}
		if bytes.HasPrefix(trimmed, []byte("data:")) {
			frameData = append(frameData, bytes.Clone(bytes.TrimSpace(trimmed[len("data:"):])))
			continue
		}
		if bytes.HasPrefix(trimmed, []byte("event:")) {
			upstreamEvent = strings.TrimSpace(string(trimmed[len("event:"):]))
			continue
		}
		if bytes.HasPrefix(trimmed, []byte(":")) || bytes.HasPrefix(trimmed, []byte("id:")) || bytes.HasPrefix(trimmed, []byte("retry:")) {
			continue
		}
		if bytes.HasPrefix(trimmed, []byte("{")) || bytes.HasPrefix(trimmed, []byte("[")) {
			frameData = append(frameData, bytes.Clone(trimmed))
		}
	}
	if errScan := scanner.Err(); errScan != nil {
		if ctx.Err() == nil {
			failStream(errScan)
		}
		return
	}
	if len(frameData) > 0 || strings.TrimSpace(upstreamEvent) != "" {
		processFrame()
	}
	if streamFailed {
		return
	}
	if ctx.Err() != nil {
		return
	}
	switch prepared.to {
	case sdktranslator.FormatGemini:
		if !sawFinishReason {
			failStream(statusErr{code: http.StatusBadGateway, msg: "opencode: upstream stream ended before a terminal event"})
			return
		}
		chunks := helps.TranslateOpenCodeResponseStream(
			ctx,
			prepared.responseTranslators,
			prepared.to,
			prepared.responseFormat,
			prepared.fullModel,
			prepared.originalRequest,
			prepared.body,
			"",
			[]byte("[DONE]"),
			&state,
		)
		if helps.ApplyPatchTranslationError(state) != nil {
			failStream(statusErr{code: http.StatusBadGateway, msg: "opencode: unable to translate upstream tool call"})
			return
		}
		chunks = inputTokens.FinalizeTranslatedUsage(ctx, prepared.responseFormat, chunks, &state)
		if !emitChunks(chunks) {
			return
		}
		terminal = true
		terminalDelivered = true
	case sdktranslator.FormatOpenAI:
		if !terminal {
			if !sawFinishReason {
				failStream(statusErr{code: http.StatusBadGateway, msg: "opencode: upstream stream ended before a terminal event"})
				return
			}
			chunks := helps.TranslateOpenCodeResponseStream(
				ctx,
				prepared.responseTranslators,
				prepared.to,
				prepared.responseFormat,
				prepared.fullModel,
				prepared.originalRequest,
				prepared.body,
				"",
				[]byte("[DONE]"),
				&state,
			)
			if helps.ApplyPatchTranslationError(state) != nil {
				failStream(statusErr{code: http.StatusBadGateway, msg: "opencode: unable to translate upstream tool call"})
				return
			}
			chunks = inputTokens.FinalizeTranslatedUsage(ctx, prepared.responseFormat, chunks, &state)
			if !emitChunks(chunks) {
				return
			}
			terminal = true
			terminalDelivered = true
		}
	default:
		if !terminal {
			failStream(statusErr{code: http.StatusBadGateway, msg: "opencode: upstream stream ended before a terminal event"})
			return
		}
	}
	if model := streamUsage.ResponseModel(); model != "" {
		reporter.SetUpstreamModel(model)
	}
}

func openCodeChunkIsTerminal(format sdktranslator.Format, chunk []byte) bool {
	trimmed := bytes.TrimSpace(chunk)
	if len(trimmed) == 0 {
		return false
	}
	switch format {
	case sdktranslator.FormatClaude:
		return bytes.Contains(chunk, []byte(`"type":"message_stop"`)) || bytes.Contains(chunk, []byte(`"type": "message_stop"`)) || bytes.Contains(chunk, []byte("event: message_stop"))
	case sdktranslator.FormatOpenAIResponse:
		return bytes.Contains(chunk, []byte(`"type":"response.completed"`)) || bytes.Contains(chunk, []byte(`"type": "response.completed"`)) ||
			bytes.Contains(chunk, []byte(`"type":"response.incomplete"`)) || bytes.Contains(chunk, []byte(`"type": "response.incomplete"`))
	case sdktranslator.FormatOpenAI:
		if bytes.Equal(trimmed, []byte("[DONE]")) {
			return true
		}
		payload := trimmed
		if bytes.HasPrefix(payload, []byte("data:")) {
			payload = bytes.TrimSpace(payload[len("data:"):])
		}
		if bytes.Equal(payload, []byte("[DONE]")) {
			return true
		}
		if !ojson.ValidBytes(payload) {
			return false
		}
		for _, choice := range ojson.GetBytesNoCopy(payload, "choices").Array() {
			finishReason := choice.Get("finish_reason")
			if finishReason.Exists() && finishReason.Type != ojson.Null && strings.TrimSpace(finishReason.String()) != "" {
				return true
			}
		}
		return false
	case sdktranslator.FormatGemini:
		payload := trimmed
		if bytes.HasPrefix(payload, []byte("data:")) {
			payload = bytes.TrimSpace(payload[len("data:"):])
		}
		if !ojson.ValidBytes(payload) {
			return false
		}
		for _, candidate := range ojson.GetBytesNoCopy(payload, "candidates").Array() {
			finishReason := candidate.Get("finishReason")
			if !finishReason.Exists() {
				finishReason = candidate.Get("finish_reason")
			}
			if finishReason.Exists() && finishReason.Type != ojson.Null && strings.TrimSpace(finishReason.String()) != "" {
				return true
			}
		}
		return false
	}
	return false
}

func openCodeResponseError(body []byte, eventName string) error {
	if len(body) == 0 || !ojson.ValidBytes(body) {
		return nil
	}
	root := ojson.ParseBytes(body)
	typ := strings.TrimSpace(root.Get("type").String())
	isErrorEvent := strings.EqualFold(strings.TrimSpace(eventName), "error") || typ == "error" || typ == "response.failed" || root.Get("status").String() == "failed"
	var failure ojson.Result
	if root.Get("error").Exists() && root.Get("error").Type != ojson.Null && root.Get("error").Type != ojson.False {
		failure = root.Get("error")
	} else if root.Get("response.error").Exists() && root.Get("response.error").Type != ojson.Null {
		failure = root.Get("response.error")
	}
	if !isErrorEvent && !failure.Exists() {
		return nil
	}
	if !isErrorEvent && (root.Get("choices").Exists() || root.Get("candidates").Exists() || root.Get("content").Exists()) {
		return nil
	}
	code := strings.ToLower(strings.TrimSpace(failure.Get("code").String()))
	if code == "" {
		code = strings.ToLower(strings.TrimSpace(root.Get("code").String()))
	}
	errorType := strings.ToLower(strings.TrimSpace(failure.Get("type").String()))
	if code == "rate_limit_exceeded" || strings.Contains(errorType, "rate_limit") {
		return statusErr{code: http.StatusTooManyRequests, msg: "opencode: upstream rate limit"}
	}
	if opencodeauth.IsFreeLimitGoActiveError(http.StatusTooManyRequests, body) {
		return statusErr{code: http.StatusTooManyRequests, msg: "opencode: upstream rate limit"}
	}
	return statusErr{code: http.StatusBadGateway, msg: "opencode: upstream reported a generation error"}
}

// CountTokens estimates the token count for the prepared OpenCode payload.
func (e *OpenCodeExecutor) CountTokens(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	countOpts := opts
	countOpts.Stream = false
	prepared, errPrepare := e.prepareRequest(ctx, auth, req, countOpts, false)
	if errPrepare != nil {
		return cliproxyexecutor.Response{}, errPrepare
	}
	var count int64
	switch prepared.to {
	case sdktranslator.FormatClaude:
		count, errPrepare = helps.CountClaudeInputTokens(prepared.body)
	case sdktranslator.FormatGemini:
		enc, errTokenizer := helps.TokenizerForModel(prepared.route.ModelID)
		if errTokenizer != nil {
			return cliproxyexecutor.Response{}, errTokenizer
		}
		count, errPrepare = helps.CountGeminiContentTokens(enc, prepared.body)
	default:
		enc, errTokenizer := helps.TokenizerForModel(prepared.route.ModelID)
		if errTokenizer != nil {
			return cliproxyexecutor.Response{}, errTokenizer
		}
		if prepared.to == sdktranslator.FormatOpenAIResponse {
			count, errPrepare = countCodexInputTokens(enc, prepared.body)
		} else {
			count, errPrepare = helps.CountOpenAIChatTokens(enc, prepared.body)
		}
	}
	if errPrepare != nil {
		return cliproxyexecutor.Response{}, errPrepare
	}
	var payload []byte
	switch prepared.responseFormat {
	case sdktranslator.FormatGemini:
		payload = common.GeminiTokenCountJSON(count)
	case sdktranslator.FormatClaude, sdktranslator.FormatOpenAIResponse:
		payload = common.ClaudeInputTokensJSON(count)
	default:
		payload = helps.BuildOpenAIUsageJSON(count)
	}
	return cliproxyexecutor.Response{Payload: payload, Headers: http.Header{"X-Cpa-Token-Count": {"estimated"}}}, nil
}

// PrepareRequest validates the destination and injects OpenCode credential headers.
func (e *OpenCodeExecutor) PrepareRequest(req *http.Request, auth *cliproxyauth.Auth) error {
	if req == nil || req.URL == nil {
		return fmt.Errorf("opencode executor: request is nil")
	}
	if auth == nil {
		return statusErr{code: http.StatusUnauthorized, msg: "opencode: missing auth record"}
	}
	token := sdkauth.OpenCodeAccessToken(auth)
	if token == "" {
		return statusErr{code: http.StatusUnauthorized, msg: "opencode: missing access token"}
	}
	server, errServer := sdkauth.ResolveOpenCodeServer(auth)
	if errServer != nil {
		return fmt.Errorf("opencode: refusing to send a credential to an invalid server")
	}
	if req.URL.User != nil {
		return fmt.Errorf("opencode: refusing to send a credential to a URL with user information")
	}
	originAllowed := opencodeauth.SameOrigin(req.URL.String(), server)
	if !originAllowed {
		if _, err := opencodeauth.ValidateEndpointURL(req.URL.String()); err != nil {
			return fmt.Errorf("opencode: refusing to send a credential to an untrusted endpoint")
		}
		catalog := helps.ActiveOpenCodeCatalog(auth, e.now())
		if catalog != nil {
			for _, route := range catalog.Routes() {
				if opencodeauth.SameOrigin(req.URL.String(), route.BaseURL) {
					originAllowed = true
					break
				}
			}
		}
	}
	if !originAllowed {
		return fmt.Errorf("opencode: refusing to send a credential to a different origin")
	}
	req.Host = ""
	if req.Header == nil {
		req.Header = make(http.Header)
	}
	req.Header.Set("User-Agent", opencodeauth.UserAgent)
	req.Header.Set("x-opencode-org-id", sdkauth.OpenCodeOrgID(auth))
	path := strings.ToLower(req.URL.Path)
	switch {
	case strings.HasSuffix(path, "/messages"):
		req.Header.Del("Authorization")
		req.Header.Del("x-goog-api-key")
		req.Header.Set("x-api-key", token)
		if req.Header.Get("anthropic-version") == "" {
			req.Header.Set("anthropic-version", "2023-06-01")
		}
	case strings.Contains(path, ":generatecontent"), strings.Contains(path, ":streamgeneratecontent"):
		req.Header.Del("Authorization")
		req.Header.Del("x-api-key")
		req.Header.Set("x-goog-api-key", token)
	default:
		req.Header.Del("x-api-key")
		req.Header.Del("x-goog-api-key")
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return nil
}

// HttpRequest injects OpenCode credentials into the request and executes it without a timeout.
func (e *OpenCodeExecutor) HttpRequest(ctx context.Context, auth *cliproxyauth.Auth, req *http.Request) (*http.Response, error) {
	if req == nil {
		return nil, fmt.Errorf("opencode executor: request is nil")
	}
	if ctx == nil {
		ctx = req.Context()
	}
	httpReq := req.Clone(ctx)
	if errPrepare := e.PrepareRequest(httpReq, auth); errPrepare != nil {
		return nil, errPrepare
	}
	return e.doHTTPRequest(httpReq, auth)
}

func (e *OpenCodeExecutor) doHTTPRequest(req *http.Request, auth *cliproxyauth.Auth) (*http.Response, error) {
	client := *helps.NewProxyAwareHTTPClient(req.Context(), e.cfg, auth, 0)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return client.Do(req)
}

// Refresh rotates the credential grant through the shared OpenCode refresh path.
func (e *OpenCodeExecutor) Refresh(ctx context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	log.Debug("opencode executor: refresh called")
	if refreshed, handled, err := helps.RefreshAuthViaHome(ctx, e.cfg, auth); handled {
		return refreshed, err
	}
	if auth == nil {
		return nil, statusErr{code: http.StatusUnauthorized, msg: "opencode: missing auth record"}
	}
	if strings.TrimSpace(sdkauth.OpenCodeRefreshToken(auth)) == "" {
		return nil, statusErr{code: http.StatusUnauthorized, msg: "opencode: missing refresh token; sign in again"}
	}
	client := helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, 30*time.Second)
	return sdkauth.RefreshOpenCode(ctx, e.cfg, auth, client)
}

// ShouldPrepareRequestAuth reports whether the token is due for proactive refresh.
func (e *OpenCodeExecutor) ShouldPrepareRequestAuth(auth *cliproxyauth.Auth) bool {
	if auth == nil || auth.AuthKind() == cliproxyauth.AuthKindAPIKey {
		return false
	}
	if strings.TrimSpace(sdkauth.OpenCodeRefreshToken(auth)) == "" {
		return false
	}
	if strings.TrimSpace(sdkauth.OpenCodeAccessToken(auth)) == "" {
		return true
	}
	expiry, ok := auth.AccessTokenExpirationTime()
	if !ok || expiry.IsZero() {
		return false
	}
	return !expiry.After(e.now().Add(opencodeauth.RefreshLead))
}

// PrepareRequestAuth refreshes a due OpenCode token before request execution.
func (e *OpenCodeExecutor) PrepareRequestAuth(ctx context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	if auth == nil || !e.ShouldPrepareRequestAuth(auth) {
		return auth, nil
	}
	return e.Refresh(ctx, auth)
}

// SupportsApplyPatch reports the executor contract capability.
func (e *OpenCodeExecutor) SupportsApplyPatch() bool { return e != nil }
