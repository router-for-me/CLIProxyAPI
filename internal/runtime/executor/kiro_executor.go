package executor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	kiroauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/kiro"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
	"golang.org/x/sync/singleflight"
)

var (
	_ cliproxyauth.ProviderExecutor    = (*KiroExecutor)(nil)
	_ cliproxyauth.RequestAuthPreparer = (*KiroExecutor)(nil)
)

var kiroRefreshGroup singleflight.Group

// kiroRefreshTimeout bounds credential acquisition only; inference requests have no timeout.
const kiroRefreshTimeout = 30 * time.Second

// KiroExecutor sends Claude Messages requests to the Kiro runtime
// (GenerateAssistantResponse) and returns Claude-format responses that the
// translator layer converts to the caller's format.
type KiroExecutor struct {
	cfg *config.Config
}

// NewKiroExecutor constructs a Kiro executor.
func NewKiroExecutor(cfg *config.Config) *KiroExecutor { return &KiroExecutor{cfg: cfg} }

// Identifier returns the provider key "kiro".
func (e *KiroExecutor) Identifier() string { return "kiro" }

// RequestToFormat makes the conductor translate every client format to Claude Messages first.
func (e *KiroExecutor) RequestToFormat(cliproxyexecutor.Request, cliproxyexecutor.Options) sdktranslator.Format {
	return sdktranslator.FormatClaude
}

// PrepareRequest injects Kiro credentials and identity headers.
func (e *KiroExecutor) PrepareRequest(req *http.Request, auth *cliproxyauth.Auth) error {
	if req == nil {
		return nil
	}
	tok, err := kiroToken(auth)
	if err != nil {
		return err
	}
	tok.ApplyRequestHeaders(req.Header)
	util.ApplyCustomHeadersFromAttrs(req, auth.Attributes)
	return nil
}

// HttpRequest injects Kiro credentials into req and executes it.
func (e *KiroExecutor) HttpRequest(ctx context.Context, auth *cliproxyauth.Auth, req *http.Request) (*http.Response, error) {
	if req == nil {
		return nil, fmt.Errorf("kiro executor: request is nil")
	}
	if ctx == nil {
		ctx = req.Context()
	}
	httpReq := req.WithContext(ctx)
	if err := e.PrepareRequest(httpReq, auth); err != nil {
		return nil, err
	}
	return helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, 0).Do(httpReq)
}

// Refresh renews the access token (social or IdC) and returns the updated auth candidate.
func (e *KiroExecutor) Refresh(ctx context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	if refreshed, handled, err := helps.RefreshAuthViaHome(ctx, e.cfg, auth); handled {
		return refreshed, err
	}
	tok, err := kiroToken(auth)
	if err != nil {
		return nil, err
	}
	result, err, _ := kiroRefreshGroup.Do(tok.RefreshToken, func() (any, error) {
		// Other callers share this refresh, so one caller's cancellation must not fail it.
		refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), kiroRefreshTimeout)
		defer cancel()
		return kiroauth.Refresh(refreshCtx, helps.NewProxyAwareHTTPClient(refreshCtx, e.cfg, auth, kiroRefreshTimeout), tok)
	})
	if err != nil {
		var rejected *kiroauth.RefreshError
		if errors.As(err, &rejected) && rejected.StatusCode >= 400 && rejected.StatusCode < 500 {
			code := http.StatusUnauthorized
			// Throttled or timed-out refreshes are transient; keep their status so the
			// credential is retried instead of being marked as rejected.
			if rejected.StatusCode == http.StatusTooManyRequests || rejected.StatusCode == http.StatusRequestTimeout {
				code = rejected.StatusCode
			}
			return nil, statusErr{code: code, msg: err.Error(), cause: err}
		}
		return nil, fmt.Errorf("kiro executor: %w", err)
	}
	refreshed := result.(kiroauth.Token)
	updated := auth.Clone()
	if updated.Metadata == nil {
		updated.Metadata = map[string]any{}
	}
	refreshed.ApplyTo(updated.Metadata)
	updated.Metadata[kiroauth.MetaLastRefresh] = time.Now().UTC().Format(time.RFC3339)
	updated.LastRefreshedAt = time.Now()
	return updated, nil
}

// ShouldPrepareRequestAuth reports whether the access token is missing or expired.
func (e *KiroExecutor) ShouldPrepareRequestAuth(auth *cliproxyauth.Auth) bool {
	tok, err := kiroToken(auth)
	if err != nil {
		return false
	}
	return tok.RefreshToken != "" && (tok.AccessToken == "" || time.Until(tok.ExpiresAt) < time.Minute)
}

// PrepareRequestAuth refreshes an expired token before the request so the manager persists it.
func (e *KiroExecutor) PrepareRequestAuth(ctx context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	if !e.ShouldPrepareRequestAuth(auth) {
		return auth, nil
	}
	return e.Refresh(ctx, auth)
}

// CountTokens estimates Claude input tokens locally; Kiro has no count endpoint.
func (e *KiroExecutor) CountTokens(ctx context.Context, _ *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	claudeBody, err := helps.TranslateRequestReturningError(ctx, opts.Headers, e.cfg, opts.SourceFormat, sdktranslator.FormatClaude, baseModel, bytes.Clone(req.Payload), false, helps.APIKeyModelIsCompat(req))
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	count, err := helps.CountClaudeInputTokens(claudeBody)
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	usageJSON := []byte(`{"input_tokens":` + strconv.FormatInt(count, 10) + `}`)
	out := sdktranslator.TranslateTokenCount(ctx, sdktranslator.FormatClaude, cliproxyexecutor.ResponseFormatOrSource(opts), count, usageJSON)
	return cliproxyexecutor.Response{Payload: out}, nil
}

// kiroPrepared is one fully built upstream request plus what response translation needs.
type kiroPrepared struct {
	baseModel       string
	responseFormat  sdktranslator.Format
	originalPayload []byte
	claudeBody      []byte
	body            []byte
	inputTokens     int64
}

func (e *KiroExecutor) prepare(ctx context.Context, tok kiroauth.Token, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, stream, stripReasoning bool) (*kiroPrepared, error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	from := opts.SourceFormat
	to := sdktranslator.FormatClaude
	originalPayload := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalPayload = opts.OriginalRequest
	}
	_, claudeBody, err := helps.TranslateRequestPairReturningError(ctx, opts.Headers, e.cfg, from, to, baseModel, originalPayload, req.Payload, stream, helps.APIKeyModelIsCompat(req))
	if err != nil {
		return nil, err
	}
	claudeDoc := ojson.NewDoc(claudeBody)
	helps.SetStringIfDifferentDoc(claudeDoc, "model", baseModel)
	if err = helps.ApplyRequestThinkingDoc(claudeDoc, req, opts, from.String(), to.String(), e.Identifier()); err != nil {
		return nil, err
	}
	claudeBody = claudeDoc.Bytes()

	kiroBody, err := helps.BuildKiroPayload(claudeBody, helps.KiroRequestOptions{
		ModelID:        baseModel,
		ProfileArn:     tok.ProfileArn,
		ConversationID: uuid.NewString(),
		StripReasoning: stripReasoning,
	})
	if err != nil {
		var invalid *helps.KiroRequestError
		if errors.As(err, &invalid) {
			return nil, statusErr{code: http.StatusBadRequest, msg: err.Error()}
		}
		return nil, err
	}
	// Payload config is the final semantic barrier: nothing below may change the body.
	doc := ojson.NewDoc(kiroBody)
	helps.ApplyPayloadConfigWithRequestDoc(e.cfg, baseModel, e.Identifier(), from.String(), "", doc, bytes.Clone(kiroBody), helps.PayloadRequestedModel(opts, req.Model), helps.PayloadRequestPath(opts), opts.Headers)

	inputTokens, errCount := helps.CountClaudeInputTokens(claudeBody)
	if errCount != nil {
		log.Debugf("kiro executor: estimate input tokens: %v", errCount)
	}
	return &kiroPrepared{
		baseModel:       baseModel,
		responseFormat:  cliproxyexecutor.ResponseFormatOrSource(opts),
		originalPayload: originalPayload,
		claudeBody:      claudeBody,
		body:            doc.Bytes(),
		inputTokens:     inputTokens,
	}, nil
}

func kiroToken(auth *cliproxyauth.Auth) (kiroauth.Token, error) {
	if auth == nil {
		return kiroauth.Token{}, statusErr{code: http.StatusUnauthorized, msg: "kiro executor: missing auth"}
	}
	tok, err := kiroauth.TokenFromMetadata(auth.Metadata)
	if err != nil {
		return kiroauth.Token{}, statusErr{code: http.StatusUnauthorized, msg: err.Error(), cause: err}
	}
	return tok, nil
}

func kiroRuntimeURL(auth *cliproxyauth.Auth, tok kiroauth.Token) string {
	base := "https://runtime." + tok.RuntimeRegion() + ".kiro.dev"
	// Builder ID sign-ins carry no Kiro profile; they are served by the
	// CodeWhisperer endpoint in US East instead of the branded runtime.
	if tok.AuthMethod == kiroauth.AuthMethodIdC && tok.ProfileArn == "" {
		base = "https://codewhisperer.us-east-1.amazonaws.com"
	}
	if auth != nil && auth.Attributes != nil {
		if override := strings.TrimSpace(auth.Attributes["base_url"]); override != "" {
			base = override
		}
	}
	return strings.TrimSuffix(base, "/") + "/generateAssistantResponse/"
}

// send posts the prepared body and returns a 2xx response or a status error.
func (e *KiroExecutor) send(ctx context.Context, auth *cliproxyauth.Auth, tok kiroauth.Token, p *kiroPrepared, client *http.Client) (*http.Response, error) {
	url := kiroRuntimeURL(auth, tok)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(p.body))
	if err != nil {
		return nil, err
	}
	tok.ApplyRequestHeaders(httpReq.Header)
	httpReq.Header.Set("Accept", "application/vnd.amazon.eventstream")
	httpReq.Header.Set("Content-Type", "application/x-amz-json-1.0")
	httpReq.Header.Set("x-amz-target", "KiroRuntimeService.GenerateAssistantResponse")
	httpReq.Header.Set("amz-sdk-invocation-id", uuid.NewString())
	httpReq.Header.Set("amz-sdk-request", "attempt=1; max=1")
	util.ApplyCustomHeadersFromAttrs(httpReq, auth.Attributes)

	var authType, authValue string
	authType, authValue = auth.AccountInfo()
	helps.RecordAPIRequest(ctx, e.cfg, helps.UpstreamRequestLog{
		URL: url, Method: http.MethodPost, Headers: httpReq.Header.Clone(), Body: p.body,
		Provider: e.Identifier(), AuthID: auth.ID, AuthLabel: auth.Label, AuthType: authType, AuthValue: authValue,
	})

	resp, err := client.Do(httpReq)
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return nil, err
	}
	helps.RecordAPIResponseMetadata(ctx, e.cfg, resp.StatusCode, resp.Header.Clone())
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp, nil
	}
	body, errRead := io.ReadAll(resp.Body)
	if errClose := resp.Body.Close(); errClose != nil {
		log.Errorf("kiro executor: close response body error: %v", errClose)
	}
	helps.AppendAPIResponseChunk(ctx, e.cfg, body)
	if errRead != nil {
		return nil, errRead
	}
	helps.LogWithRequestID(ctx).Debugf("kiro request error, status: %d, body: %s", resp.StatusCode, helps.SummarizeErrorBody(resp.Header.Get("Content-Type"), body))
	return nil, kiroStatusErr(resp.StatusCode, helps.ParseKiroErrorBody(body), resp.Header.Get("Retry-After"))
}

// sendWithReasoningRetry rebuilds once without replayed thinking when Kiro
// rejects a history signature, as the Kiro IDE does.
func (e *KiroExecutor) sendWithReasoningRetry(ctx context.Context, auth *cliproxyauth.Auth, tok kiroauth.Token, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, stream bool, client *http.Client) (*http.Response, *kiroPrepared, error) {
	p, err := e.prepare(ctx, tok, req, opts, stream, false)
	if err != nil {
		return nil, nil, err
	}
	resp, err := e.send(ctx, auth, tok, p, client)
	var se statusErr
	if err != nil && errors.As(err, &se) && strings.Contains(se.msg, "THINKING_SIGNATURE_INVALID") {
		if p, err = e.prepare(ctx, tok, req, opts, stream, true); err != nil {
			return nil, nil, err
		}
		resp, err = e.send(ctx, auth, tok, p, client)
	}
	return resp, p, err
}

// kiroStatusErr maps Kiro/AWS errors to statuses the conductor acts on:
// 401 triggers refresh, 429 cooldown, 400 is request-scoped.
func kiroStatusErr(status int, upstream *helps.KiroUpstreamError, retryAfter string) statusErr {
	code := status
	lowerType := strings.ToLower(upstream.Type)
	lowerMsg := strings.ToLower(upstream.Message)
	switch {
	case strings.Contains(lowerType, "throttling"), strings.Contains(lowerType, "servicequotaexceeded"), status == http.StatusTooManyRequests:
		code = http.StatusTooManyRequests
	case strings.Contains(lowerType, "validation"):
		code = http.StatusBadRequest
	case strings.Contains(lowerType, "expiredtoken"), strings.Contains(lowerType, "unrecognizedclient"),
		status == http.StatusForbidden && (strings.Contains(lowerMsg, "token") || strings.Contains(lowerMsg, "expired")):
		code = http.StatusUnauthorized
	case strings.Contains(lowerType, "accessdenied") && code == 0:
		code = http.StatusForbidden
	case strings.Contains(lowerType, "serviceunavailable"):
		code = http.StatusServiceUnavailable
	case code == 0:
		code = http.StatusBadGateway
	}
	out := statusErr{code: code, msg: upstream.Error(), cause: upstream}
	if seconds, err := strconv.Atoi(strings.TrimSpace(retryAfter)); err == nil && seconds > 0 {
		d := time.Duration(seconds) * time.Second
		out.retryAfter = &d
	}
	return out
}

// errKiroToolCutOff is a stream that ended inside a tool call's arguments.
var errKiroToolCutOff = statusErr{code: http.StatusBadGateway, msg: "kiro stream ended inside a tool call", streamTruncated: true}

func kiroStreamErr(err error) error {
	var upstream *helps.KiroUpstreamError
	if errors.As(err, &upstream) {
		return kiroStatusErr(0, upstream, "")
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return statusErr{code: http.StatusBadGateway, msg: "kiro stream ended inside an event frame", cause: err, streamTruncated: true}
	}
	return err
}

func kiroOutputEstimator(model string) func(string) int64 {
	return func(text string) int64 {
		if text == "" {
			return 0
		}
		enc, err := helps.TokenizerForModel(model)
		if err != nil {
			return int64(len(text) / 4)
		}
		n, err := enc.Count(text)
		if err != nil {
			return int64(len(text) / 4)
		}
		return int64(n)
	}
}

func kiroUsageDetail(u helps.KiroUsage) usage.Detail {
	return usage.Detail{
		InputTokens:         u.InputTokens + u.CacheReadTokens + u.CacheWriteTokens,
		OutputTokens:        u.OutputTokens,
		CachedTokens:        u.CacheReadTokens,
		CacheReadTokens:     u.CacheReadTokens,
		CacheCreationTokens: u.CacheWriteTokens,
		TotalTokens:         u.InputTokens + u.CacheReadTokens + u.CacheWriteTokens + u.OutputTokens,
	}
}

// Execute runs a non-streaming request; Kiro always streams, so events are aggregated.
func (e *KiroExecutor) Execute(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (resp cliproxyexecutor.Response, err error) {
	tok, err := kiroToken(auth)
	if err != nil {
		return resp, err
	}
	reporter := helps.NewExecutorUsageReporter(ctx, e, thinking.ParseSuffix(req.Model).ModelName, auth)
	defer reporter.TrackFailure(ctx, &err)
	client := reporter.TrackHTTPClient(helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, 0))
	httpResp, p, err := e.sendWithReasoningRetry(ctx, auth, tok, req, opts, false, client)
	if err != nil {
		return resp, err
	}
	defer func() {
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("kiro executor: close response body error: %v", errClose)
		}
	}()

	conv := helps.NewKiroClaudeConverter(req.Model, p.inputTokens)
	reader := helps.NewKiroEventReader(httpResp.Body)
	for {
		ev, errNext := reader.Next()
		if errors.Is(errNext, io.EOF) {
			break
		}
		if errNext != nil {
			return resp, kiroStreamErr(errNext)
		}
		helps.AppendAPIResponseChunk(ctx, e.cfg, ev.Payload)
		if _, errEvent := conv.Handle(ev); errEvent != nil {
			return resp, kiroStreamErr(errEvent)
		}
	}
	if conv.UnfinishedToolUse() {
		return resp, errKiroToolCutOff
	}
	conv.Finish(kiroOutputEstimator(p.baseModel))
	message, err := conv.Message()
	if err != nil {
		return resp, err
	}
	payload := message
	if p.responseFormat != sdktranslator.FormatClaude {
		var param any
		payload = sdktranslator.TranslateNonStream(ctx, sdktranslator.FormatClaude, p.responseFormat, req.Model, p.originalPayload, p.claudeBody, message, &param)
		if helps.ApplyPatchTranslationError(param) != nil || len(payload) == 0 {
			return resp, statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage}
		}
	}
	reporter.Publish(ctx, kiroUsageDetail(conv.Usage()))
	return cliproxyexecutor.Response{Payload: payload, Headers: httpResp.Header.Clone()}, nil
}

// ExecuteStream runs a streaming request and emits Claude SSE translated to the caller's format.
func (e *KiroExecutor) ExecuteStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (_ *cliproxyexecutor.StreamResult, err error) {
	tok, err := kiroToken(auth)
	if err != nil {
		return nil, err
	}
	reporter := helps.NewExecutorUsageReporter(ctx, e, thinking.ParseSuffix(req.Model).ModelName, auth)
	defer reporter.TrackFailure(ctx, &err)
	client := reporter.TrackHTTPClientRoundTripOnly(helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, 0))
	httpResp, p, err := e.sendWithReasoningRetry(ctx, auth, tok, req, opts, true, client)
	if err != nil {
		return nil, err
	}

	out := make(chan cliproxyexecutor.StreamChunk)
	go func() {
		defer close(out)
		defer func() {
			if errClose := httpResp.Body.Close(); errClose != nil {
				log.Errorf("kiro executor: close response body error: %v", errClose)
			}
		}()
		var param any
		emit := func(events [][]byte) bool {
			for _, event := range events {
				chunks := [][]byte{event}
				if p.responseFormat != sdktranslator.FormatClaude {
					chunks = nil
					for _, line := range bytes.Split(bytes.TrimRight(event, "\n"), []byte("\n")) {
						chunks = append(chunks, sdktranslator.TranslateStream(ctx, sdktranslator.FormatClaude, p.responseFormat, req.Model, p.originalPayload, p.claudeBody, line, &param)...)
					}
					chunks = append(chunks, sdktranslator.TranslateStream(ctx, sdktranslator.FormatClaude, p.responseFormat, req.Model, p.originalPayload, p.claudeBody, []byte{}, &param)...)
				}
				for _, chunk := range chunks {
					select {
					case out <- cliproxyexecutor.StreamChunk{Payload: chunk}:
					case <-ctx.Done():
						return false
					}
				}
			}
			return true
		}
		fail := func(errStream error) {
			helps.RecordAPIResponseError(ctx, e.cfg, errStream)
			reporter.PublishFailure(ctx, errStream)
			select {
			case out <- cliproxyexecutor.StreamChunk{Err: errStream}:
			case <-ctx.Done():
			}
		}

		conv := helps.NewKiroClaudeConverter(req.Model, p.inputTokens)
		// message_start waits for the first good upstream frame, so an error sent
		// right after HTTP 200 still reaches the conductor before any payload and
		// can be retried or refreshed.
		started := false
		start := func() bool {
			if started {
				return true
			}
			started = true
			return emit(conv.Start())
		}
		reader := helps.NewKiroEventReader(httpResp.Body)
		for {
			ev, errNext := reader.Next()
			if errors.Is(errNext, io.EOF) {
				break
			}
			if errNext != nil {
				if errCtx := ctx.Err(); errCtx != nil {
					reporter.PublishFailure(ctx, errCtx)
					return
				}
				fail(kiroStreamErr(errNext))
				return
			}
			helps.AppendAPIResponseChunk(ctx, e.cfg, ev.Payload)
			events, errEvent := conv.Handle(ev)
			if errEvent != nil {
				fail(kiroStreamErr(errEvent))
				return
			}
			if !start() || !emit(events) {
				reporter.PublishFailure(ctx, ctx.Err())
				return
			}
		}
		if conv.UnfinishedToolUse() {
			fail(errKiroToolCutOff)
			return
		}
		if !start() || !emit(conv.Finish(kiroOutputEstimator(p.baseModel))) {
			reporter.PublishFailure(ctx, ctx.Err())
			return
		}
		reporter.Publish(ctx, kiroUsageDetail(conv.Usage()))
	}()
	return &cliproxyexecutor.StreamResult{Headers: httpResp.Header.Clone(), Chunks: out}, nil
}
