package handlers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/constant"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type modelExecutionCaptureExecutor struct {
	provider string

	mu          sync.Mutex
	lastRequest coreexecutor.Request
	lastOptions coreexecutor.Options
	execute     func(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error)
	stream      func(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (*coreexecutor.StreamResult, error)
	// nativeActionUnsupported lets native-action tests model a chat-only executor.
	nativeActionUnsupported bool
}

type modelExecutionStatusHeaderError struct {
	statusCode int
	message    string
	headers    http.Header
}

type modelExecutionSkipHost struct {
	beforeSkip string
	afterSkip  string
	respSkip   string
	streamSkip []string
}

func (h *modelExecutionSkipHost) InterceptRequestBeforeAuth(context.Context, pluginapi.RequestInterceptRequest) pluginapi.RequestInterceptResponse {
	panic("InterceptRequestBeforeAuth called without skip")
}

func (h *modelExecutionSkipHost) InterceptRequestAfterAuth(context.Context, pluginapi.RequestInterceptRequest) pluginapi.RequestInterceptResponse {
	panic("InterceptRequestAfterAuth called without skip")
}

func (h *modelExecutionSkipHost) InterceptResponse(context.Context, pluginapi.ResponseInterceptRequest) pluginapi.ResponseInterceptResponse {
	panic("InterceptResponse called without skip")
}

func (h *modelExecutionSkipHost) InterceptStreamChunk(context.Context, pluginapi.StreamChunkInterceptRequest) pluginapi.StreamChunkInterceptResponse {
	panic("InterceptStreamChunk called without skip")
}

func (h *modelExecutionSkipHost) InterceptRequestBeforeAuthExcept(ctx context.Context, req pluginapi.RequestInterceptRequest, skipPluginID string) pluginapi.RequestInterceptResponse {
	h.beforeSkip = skipPluginID
	return pluginapi.RequestInterceptResponse{
		Headers: cloneHeader(req.Headers),
		Body:    cloneBytes(req.Body),
	}
}

func (h *modelExecutionSkipHost) InterceptRequestAfterAuthExcept(ctx context.Context, req pluginapi.RequestInterceptRequest, skipPluginID string) pluginapi.RequestInterceptResponse {
	h.afterSkip = skipPluginID
	return pluginapi.RequestInterceptResponse{
		Headers: cloneHeader(req.Headers),
		Body:    cloneBytes(req.Body),
	}
}

func (h *modelExecutionSkipHost) InterceptResponseExcept(ctx context.Context, req pluginapi.ResponseInterceptRequest, skipPluginID string) pluginapi.ResponseInterceptResponse {
	h.respSkip = skipPluginID
	return pluginapi.ResponseInterceptResponse{
		Headers: cloneHeader(req.ResponseHeaders),
		Body:    cloneBytes(req.Body),
	}
}

func (h *modelExecutionSkipHost) InterceptStreamChunkExcept(ctx context.Context, req pluginapi.StreamChunkInterceptRequest, skipPluginID string) pluginapi.StreamChunkInterceptResponse {
	h.streamSkip = append(h.streamSkip, skipPluginID)
	return pluginapi.StreamChunkInterceptResponse{
		Headers: cloneHeader(req.ResponseHeaders),
		Body:    cloneBytes(req.Body),
	}
}

func (e modelExecutionStatusHeaderError) Error() string {
	return e.message
}

func (e modelExecutionStatusHeaderError) StatusCode() int {
	return e.statusCode
}

func (e modelExecutionStatusHeaderError) Headers() http.Header {
	return e.headers
}

// SupportsGeminiNativeAction keeps the capture executor usable as a native Gemini
// action target in tests unless the test explicitly opts out via nativeActionUnsupported.
func (e *modelExecutionCaptureExecutor) SupportsGeminiNativeAction() bool {
	return !e.nativeActionUnsupported
}

func (e *modelExecutionCaptureExecutor) Identifier() string {
	if e.provider != "" {
		return e.provider
	}
	return "codex"
}

func (e *modelExecutionCaptureExecutor) Execute(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (coreexecutor.Response, error) {
	e.capture(req, opts)
	if e.execute != nil {
		return e.execute(ctx, auth, req, opts)
	}
	return coreexecutor.Response{Payload: []byte("model-execution-ok")}, nil
}

func (e *modelExecutionCaptureExecutor) ExecuteStream(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	e.capture(req, opts)
	if e.stream != nil {
		return e.stream(ctx, auth, req, opts)
	}
	chunks := make(chan coreexecutor.StreamChunk)
	close(chunks)
	return &coreexecutor.StreamResult{Chunks: chunks}, nil
}

func (e *modelExecutionCaptureExecutor) Refresh(ctx context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	return auth, nil
}

func (e *modelExecutionCaptureExecutor) CountTokens(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{Payload: []byte("0")}, nil
}

func (e *modelExecutionCaptureExecutor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, &coreauth.Error{Code: "not_implemented", Message: "HttpRequest not implemented", HTTPStatus: http.StatusNotImplemented}
}

func (e *modelExecutionCaptureExecutor) capture(req coreexecutor.Request, opts coreexecutor.Options) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.lastRequest = coreexecutor.Request{
		Model:    req.Model,
		Payload:  cloneBytes(req.Payload),
		Format:   req.Format,
		Metadata: req.Metadata,
	}
	e.lastOptions = coreexecutor.Options{
		Stream:          opts.Stream,
		Alt:             opts.Alt,
		Headers:         cloneHeader(opts.Headers),
		Query:           cloneURLValues(opts.Query),
		OriginalRequest: cloneBytes(opts.OriginalRequest),
		SourceFormat:    opts.SourceFormat,
		ResponseFormat:  opts.ResponseFormat,
		Metadata:        opts.Metadata,
	}
}

func (e *modelExecutionCaptureExecutor) captured() (coreexecutor.Request, coreexecutor.Options) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.lastRequest, e.lastOptions
}

func newModelExecutionHandler(t *testing.T, model string, executor *modelExecutionCaptureExecutor, cfg *sdkconfig.SDKConfig) *BaseAPIHandler {
	t.Helper()
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(executor)
	auth := &coreauth.Auth{
		ID:       "model-execution-" + model,
		Provider: executor.Identifier(),
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{"email": model + "@example.com"},
	}
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("manager.Register(): %v", errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(auth.ID)
	})
	return NewBaseAPIHandlers(cfg, manager)
}

func TestExecuteModelCarriesEntryAndExitProtocols(t *testing.T) {
	model := "model-execution-nonstream-model"
	requestBody := []byte(fmt.Sprintf(`{"model":%q}`, model))
	executor := &modelExecutionCaptureExecutor{
		execute: func(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (coreexecutor.Response, error) {
			return coreexecutor.Response{
				Payload: []byte(`{"ok":true}`),
				Headers: http.Header{
					"X-Upstream": []string{"nonstream"},
				},
			}, nil
		},
	}
	handler := newModelExecutionHandler(t, model, executor, &sdkconfig.SDKConfig{PassthroughHeaders: true})

	resp, errMsg := handler.ExecuteModel(context.Background(), ModelExecutionRequest{
		EntryProtocol: "openai",
		ExitProtocol:  "claude",
		Model:         model,
		Body:          requestBody,
		Headers:       http.Header{"X-Callback": []string{"nonstream"}},
		Query:         url.Values{"q": []string{"callback"}},
	})
	if errMsg != nil {
		t.Fatalf("ExecuteModel() error = %+v", errMsg)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusOK)
	}
	if string(resp.Body) != `{"ok":true}` {
		t.Fatalf("body = %q, want executor response", resp.Body)
	}
	if resp.Headers.Get("X-Upstream") != "nonstream" {
		t.Fatalf("headers = %#v, want upstream header", resp.Headers)
	}

	gotReq, gotOpts := executor.captured()
	if gotReq.Model != model {
		t.Fatalf("executor model = %q, want %q", gotReq.Model, model)
	}
	if string(gotReq.Payload) != string(requestBody) {
		t.Fatalf("executor payload = %q, want %q", gotReq.Payload, requestBody)
	}
	if gotOpts.Stream {
		t.Fatal("executor stream option = true, want false")
	}
	if gotOpts.SourceFormat != sdktranslator.FormatOpenAI {
		t.Fatalf("SourceFormat = %q, want %q", gotOpts.SourceFormat, sdktranslator.FormatOpenAI)
	}
	if gotOpts.ResponseFormat != sdktranslator.FormatClaude {
		t.Fatalf("ResponseFormat = %q, want %q", gotOpts.ResponseFormat, sdktranslator.FormatClaude)
	}
	if gotOpts.Metadata[coreexecutor.RequestedModelMetadataKey] != model {
		t.Fatalf("requested model metadata = %#v, want %q", gotOpts.Metadata[coreexecutor.RequestedModelMetadataKey], model)
	}
	if gotOpts.Metadata[modelExecutionMetadataSourceKey] != modelExecutionInternalSource {
		t.Fatalf("source metadata = %#v, want %q", gotOpts.Metadata[modelExecutionMetadataSourceKey], modelExecutionInternalSource)
	}
	if gotOpts.Headers.Get("X-Callback") != "nonstream" {
		t.Fatalf("executor headers = %#v, want callback header", gotOpts.Headers)
	}
	if gotOpts.Query.Get("q") != "callback" {
		t.Fatalf("executor query = %#v, want callback query", gotOpts.Query)
	}
}

func TestExecuteModelSkipsOriginatingPluginInterceptors(t *testing.T) {
	model := "model-execution-skip-origin-model"
	requestBody := []byte(fmt.Sprintf(`{"model":%q}`, model))
	executor := &modelExecutionCaptureExecutor{}
	handler := newModelExecutionHandler(t, model, executor, &sdkconfig.SDKConfig{})
	skipHost := &modelExecutionSkipHost{}
	handler.SetPluginHost(skipHost)

	resp, errMsg := handler.ExecuteModel(context.Background(), ModelExecutionRequest{
		EntryProtocol:           "openai",
		ExitProtocol:            "openai",
		Model:                   model,
		Body:                    requestBody,
		SkipInterceptorPluginID: "origin-plugin",
	})
	if errMsg != nil {
		t.Fatalf("ExecuteModel() error = %+v", errMsg)
	}
	if string(resp.Body) != "model-execution-ok" {
		t.Fatalf("body = %q, want executor response", resp.Body)
	}
	if skipHost.beforeSkip != "origin-plugin" || skipHost.afterSkip != "origin-plugin" || skipHost.respSkip != "origin-plugin" {
		t.Fatalf("skip ids = before:%q after:%q response:%q, want origin-plugin", skipHost.beforeSkip, skipHost.afterSkip, skipHost.respSkip)
	}
}

func TestExecuteModelStream(t *testing.T) {
	model := "model-execution-stream-model"
	requestBody := []byte(fmt.Sprintf(`{"model":%q,"stream":true}`, model))
	executor := &modelExecutionCaptureExecutor{
		stream: func(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (*coreexecutor.StreamResult, error) {
			chunks := make(chan coreexecutor.StreamChunk, 1)
			chunks <- coreexecutor.StreamChunk{Payload: []byte("stream-one")}
			close(chunks)
			return &coreexecutor.StreamResult{
				Headers: http.Header{"X-Upstream": []string{"stream"}},
				Chunks:  chunks,
			}, nil
		},
	}
	handler := newModelExecutionHandler(t, model, executor, &sdkconfig.SDKConfig{PassthroughHeaders: true})

	stream, errMsg := handler.ExecuteModelStream(context.Background(), ModelExecutionRequest{
		EntryProtocol: "openai",
		ExitProtocol:  "claude",
		Model:         model,
		Stream:        true,
		Body:          requestBody,
		Headers:       http.Header{"X-Callback": []string{"stream"}},
	})
	if errMsg != nil {
		t.Fatalf("ExecuteModelStream() error = %+v", errMsg)
	}
	if stream.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want %d", stream.StatusCode, http.StatusOK)
	}
	if stream.Headers.Get("X-Upstream") != "stream" {
		t.Fatalf("headers = %#v, want upstream header", stream.Headers)
	}
	chunk, ok := <-stream.Chunks
	if !ok {
		t.Fatal("stream chunks closed before payload")
	}
	if chunk.Err != nil {
		t.Fatalf("stream chunk error = %+v", chunk.Err)
	}
	if string(chunk.Payload) != "stream-one" {
		t.Fatalf("stream chunk payload = %q, want stream-one", chunk.Payload)
	}
	if chunk, ok = <-stream.Chunks; ok {
		t.Fatalf("unexpected extra stream chunk: %+v", chunk)
	}

	gotReq, gotOpts := executor.captured()
	if gotReq.Model != model {
		t.Fatalf("executor model = %q, want %q", gotReq.Model, model)
	}
	if string(gotReq.Payload) != string(requestBody) {
		t.Fatalf("executor payload = %q, want %q", gotReq.Payload, requestBody)
	}
	if !gotOpts.Stream {
		t.Fatal("executor stream option = false, want true")
	}
	if gotOpts.SourceFormat != sdktranslator.FormatOpenAI {
		t.Fatalf("SourceFormat = %q, want %q", gotOpts.SourceFormat, sdktranslator.FormatOpenAI)
	}
	if gotOpts.ResponseFormat != sdktranslator.FormatClaude {
		t.Fatalf("ResponseFormat = %q, want %q", gotOpts.ResponseFormat, sdktranslator.FormatClaude)
	}
	if gotOpts.Metadata[coreexecutor.RequestedModelMetadataKey] != model {
		t.Fatalf("requested model metadata = %#v, want %q", gotOpts.Metadata[coreexecutor.RequestedModelMetadataKey], model)
	}
	if gotOpts.Metadata[modelExecutionMetadataSourceKey] != modelExecutionInternalSource {
		t.Fatalf("source metadata = %#v, want %q", gotOpts.Metadata[modelExecutionMetadataSourceKey], modelExecutionInternalSource)
	}
	if gotOpts.Headers.Get("X-Callback") != "stream" {
		t.Fatalf("executor headers = %#v, want callback header", gotOpts.Headers)
	}
}

func TestExecuteModelStreamSkipsOriginatingPluginInterceptors(t *testing.T) {
	model := "model-execution-stream-skip-origin-model"
	requestBody := []byte(fmt.Sprintf(`{"model":%q,"stream":true}`, model))
	executor := &modelExecutionCaptureExecutor{
		stream: func(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (*coreexecutor.StreamResult, error) {
			chunks := make(chan coreexecutor.StreamChunk, 1)
			chunks <- coreexecutor.StreamChunk{Payload: []byte("stream-one")}
			close(chunks)
			return &coreexecutor.StreamResult{Chunks: chunks}, nil
		},
	}
	handler := newModelExecutionHandler(t, model, executor, &sdkconfig.SDKConfig{})
	skipHost := &modelExecutionSkipHost{}
	handler.SetPluginHost(skipHost)

	stream, errMsg := handler.ExecuteModelStream(context.Background(), ModelExecutionRequest{
		EntryProtocol:           "openai",
		ExitProtocol:            "openai",
		Model:                   model,
		Stream:                  true,
		Body:                    requestBody,
		SkipInterceptorPluginID: "origin-plugin",
	})
	if errMsg != nil {
		t.Fatalf("ExecuteModelStream() error = %+v", errMsg)
	}
	chunk, ok := <-stream.Chunks
	if !ok {
		t.Fatal("stream chunks closed before payload")
	}
	if string(chunk.Payload) != "stream-one" {
		t.Fatalf("stream chunk payload = %q, want stream-one", chunk.Payload)
	}
	if skipHost.beforeSkip != "origin-plugin" || skipHost.afterSkip != "origin-plugin" {
		t.Fatalf("request skip ids = before:%q after:%q, want origin-plugin", skipHost.beforeSkip, skipHost.afterSkip)
	}
	if len(skipHost.streamSkip) == 0 {
		t.Fatal("stream interceptor was not called with skip")
	}
	for _, skipID := range skipHost.streamSkip {
		if skipID != "origin-plugin" {
			t.Fatalf("stream skip id = %q, want origin-plugin", skipID)
		}
	}
}

func TestExecuteModelStreamStartupError(t *testing.T) {
	model := "model-execution-stream-startup-error-model"
	requestBody := []byte(fmt.Sprintf(`{"model":%q,"stream":true}`, model))
	executor := &modelExecutionCaptureExecutor{
		stream: func(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (*coreexecutor.StreamResult, error) {
			chunks := make(chan coreexecutor.StreamChunk, 1)
			chunks <- coreexecutor.StreamChunk{Err: fmt.Errorf("startup failed")}
			close(chunks)
			return &coreexecutor.StreamResult{Chunks: chunks}, nil
		},
	}
	handler := newModelExecutionHandler(t, model, executor, &sdkconfig.SDKConfig{})

	stream, errMsg := handler.ExecuteModelStream(context.Background(), ModelExecutionRequest{
		EntryProtocol: "openai",
		ExitProtocol:  "claude",
		Model:         model,
		Stream:        true,
		Body:          requestBody,
	})
	if errMsg == nil {
		t.Fatal("ExecuteModelStream() error = nil, want startup error")
	}
	if errMsg.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status = %d, want %d", errMsg.StatusCode, http.StatusInternalServerError)
	}
	if errMsg.Error == nil || errMsg.Error.Error() != "startup failed" {
		t.Fatalf("error = %v, want startup failed", errMsg.Error)
	}
	if stream.Chunks != nil {
		t.Fatal("stream chunks created for startup error")
	}
}

func TestExecuteModelStreamTerminalError(t *testing.T) {
	model := "model-execution-stream-terminal-error-model"
	requestBody := []byte(fmt.Sprintf(`{"model":%q,"stream":true}`, model))
	errorHeaders := http.Header{"X-Stream-Error": []string{"terminal"}}
	executor := &modelExecutionCaptureExecutor{
		stream: func(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (*coreexecutor.StreamResult, error) {
			chunks := make(chan coreexecutor.StreamChunk, 2)
			chunks <- coreexecutor.StreamChunk{Payload: []byte("stream-before-error")}
			chunks <- coreexecutor.StreamChunk{Err: modelExecutionStatusHeaderError{
				statusCode: http.StatusTooManyRequests,
				message:    "rate limited",
				headers:    errorHeaders,
			}}
			close(chunks)
			return &coreexecutor.StreamResult{Chunks: chunks}, nil
		},
	}
	handler := newModelExecutionHandler(t, model, executor, &sdkconfig.SDKConfig{})

	stream, errMsg := handler.ExecuteModelStream(context.Background(), ModelExecutionRequest{
		EntryProtocol: "openai",
		ExitProtocol:  "claude",
		Model:         model,
		Stream:        true,
		Body:          requestBody,
	})
	if errMsg != nil {
		t.Fatalf("ExecuteModelStream() error = %+v", errMsg)
	}

	chunk, ok := <-stream.Chunks
	if !ok {
		t.Fatal("stream chunks closed before payload")
	}
	if chunk.Err != nil {
		t.Fatalf("first stream chunk error = %+v", chunk.Err)
	}
	if string(chunk.Payload) != "stream-before-error" {
		t.Fatalf("first stream chunk payload = %q, want stream-before-error", chunk.Payload)
	}

	chunk, ok = <-stream.Chunks
	if !ok {
		t.Fatal("stream chunks closed before terminal error")
	}
	if len(chunk.Payload) != 0 {
		t.Fatalf("terminal stream chunk payload = %q, want empty", chunk.Payload)
	}
	if chunk.Err == nil {
		t.Fatal("terminal stream chunk error = nil")
	}
	if chunk.Err.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("terminal status = %d, want %d", chunk.Err.StatusCode, http.StatusTooManyRequests)
	}
	if chunk.Err.Message != "rate limited" {
		t.Fatalf("terminal message = %q, want rate limited", chunk.Err.Message)
	}
	if chunk.Err.Error() != "rate limited" {
		t.Fatalf("terminal Error() = %q, want rate limited", chunk.Err.Error())
	}
	if chunk.Err.Headers.Get("X-Stream-Error") != "terminal" {
		t.Fatalf("terminal headers = %#v, want stream error header", chunk.Err.Headers)
	}
	if chunk, ok = <-stream.Chunks; ok {
		t.Fatalf("unexpected extra stream chunk: %+v", chunk)
	}
}

func TestExecuteModelStreamContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	dataChan := make(chan []byte)
	errChan := make(chan *interfaces.ErrorMessage)
	chunks := wrapModelExecutionChunks(ctx, dataChan, errChan, nil)

	cancel()

	timeout := time.NewTimer(time.Second)
	defer timeout.Stop()
	select {
	case chunk, ok := <-chunks:
		if ok {
			t.Fatalf("stream chunks yielded after cancel: %+v", chunk)
		}
	case <-timeout.C:
		t.Fatal("stream chunks did not close after context cancellation")
	}
}

func TestExecuteProtocolWithAuthManagerUsesForcedProvider(t *testing.T) {
	model := "interactions-agent-target"
	requestBody := []byte(`{"agent":"agents/test-agent","input":"hi"}`)
	executor := &modelExecutionCaptureExecutor{
		provider: "gemini",
		execute: func(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (coreexecutor.Response, error) {
			return coreexecutor.Response{Payload: []byte(`{"id":"interaction_1"}`)}, nil
		},
	}
	handler := newModelExecutionHandler(t, model, executor, &sdkconfig.SDKConfig{})

	resp, errMsg := handler.ExecuteProtocolWithAuthManager(context.Background(), ProtocolExecutionRequest{
		EntryProtocol:  "interactions",
		ExitProtocol:   "interactions",
		ForcedProvider: "gemini",
		Model:          model,
		Body:           requestBody,
	})
	if errMsg != nil {
		t.Fatalf("ExecuteProtocolWithAuthManager() error = %+v", errMsg)
	}
	if string(resp.Body) != `{"id":"interaction_1"}` {
		t.Fatalf("body = %q, want native interactions response", resp.Body)
	}

	gotReq, gotOpts := executor.captured()
	if gotReq.Model != model {
		t.Fatalf("executor model = %q, want %q", gotReq.Model, model)
	}
	if gotOpts.SourceFormat != sdktranslator.FormatInteractions {
		t.Fatalf("SourceFormat = %q, want %q", gotOpts.SourceFormat, sdktranslator.FormatInteractions)
	}
	if gotOpts.ResponseFormat != sdktranslator.FormatInteractions {
		t.Fatalf("ResponseFormat = %q, want %q", gotOpts.ResponseFormat, sdktranslator.FormatInteractions)
	}
	if gotOpts.Metadata[coreexecutor.RequestedModelMetadataKey] != model {
		t.Fatalf("requested model metadata = %#v, want %q", gotOpts.Metadata[coreexecutor.RequestedModelMetadataKey], model)
	}
}

func TestPreferExecutionProviderMovesPreferredFirst(t *testing.T) {
	providers := preferExecutionProvider([]string{"gemini", "gemini-interactions", "claude"}, "gemini-interactions")
	want := []string{"gemini-interactions", "gemini", "claude"}
	if len(providers) != len(want) {
		t.Fatalf("providers = %#v, want %#v", providers, want)
	}
	for i := range want {
		if providers[i] != want[i] {
			t.Fatalf("providers = %#v, want %#v", providers, want)
		}
	}
}

func TestAdjustExecutionProvidersExcludesInteractionsProviderForUnsupportedEntry(t *testing.T) {
	providers := adjustExecutionProvidersForEntryProtocol("codex", []string{"gemini-interactions", "codex"})
	want := []string{"codex"}
	if len(providers) != len(want) {
		t.Fatalf("providers = %#v, want %#v", providers, want)
	}
	for i := range want {
		if providers[i] != want[i] {
			t.Fatalf("providers = %#v, want %#v", providers, want)
		}
	}
}

func TestAdjustExecutionProvidersKeepsInteractionsProviderForSupportedNativeInteractionsEntries(t *testing.T) {
	for _, entryProtocol := range []string{constant.OpenAI, constant.OpenaiResponse, constant.Claude, constant.Gemini} {
		t.Run(entryProtocol, func(t *testing.T) {
			providers := adjustExecutionProvidersForEntryProtocol(entryProtocol, []string{"gemini-interactions"})
			want := []string{"gemini-interactions"}
			if len(providers) != len(want) {
				t.Fatalf("providers = %#v, want %#v", providers, want)
			}
			for i := range want {
				if providers[i] != want[i] {
					t.Fatalf("providers = %#v, want %#v", providers, want)
				}
			}
		})
	}
}

func TestExecuteModelStreamKeepsInteractionsProviderForOpenAIEntry(t *testing.T) {
	model := "gemini-3.1-flash-lite"
	requestBody := []byte(`{"model":"gemini-3.1-flash-lite","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	executor := &modelExecutionCaptureExecutor{
		provider: constant.GeminiInteractions,
		stream: func(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (*coreexecutor.StreamResult, error) {
			chunks := make(chan coreexecutor.StreamChunk, 1)
			chunks <- coreexecutor.StreamChunk{Payload: []byte(`{"id":"chunk_1","object":"chat.completion.chunk","choices":[]}`)}
			close(chunks)
			return &coreexecutor.StreamResult{Chunks: chunks}, nil
		},
	}
	handler := newModelExecutionHandler(t, model, executor, &sdkconfig.SDKConfig{})

	stream, errMsg := handler.ExecuteModelStream(context.Background(), ModelExecutionRequest{
		EntryProtocol: constant.OpenAI,
		ExitProtocol:  constant.OpenAI,
		Model:         model,
		Stream:        true,
		Body:          requestBody,
	})
	if errMsg != nil {
		t.Fatalf("ExecuteModelStream() error = %+v", errMsg)
	}
	for range stream.Chunks {
	}
	gotReq, gotOpts := executor.captured()
	if gotReq.Model != model {
		t.Fatalf("executor model = %q, want %q", gotReq.Model, model)
	}
	if gotOpts.SourceFormat != sdktranslator.FormatOpenAI {
		t.Fatalf("SourceFormat = %q, want %q", gotOpts.SourceFormat, sdktranslator.FormatOpenAI)
	}
}

func TestExecuteProtocolWithAuthManagerAgentUsesSelectionModelForAuth(t *testing.T) {
	selectionModel := "gemini-2.5-flash"
	agentModel := "agents/test-agent"
	requestBody := []byte(`{"agent":"agents/test-agent","input":"hi"}`)
	executor := &modelExecutionCaptureExecutor{
		provider: constant.GeminiInteractions,
		execute: func(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (coreexecutor.Response, error) {
			return coreexecutor.Response{Payload: []byte(`{"id":"interaction_1"}`)}, nil
		},
	}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(executor)
	auth := &coreauth.Auth{
		ID:       "model-execution-agent-selection",
		Provider: constant.GeminiInteractions,
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{"email": "agent-selection@example.com"},
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: selectionModel}, {ID: agentModel}})
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(auth.ID)
	})
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("manager.Register(): %v", errRegister)
	}
	manager.RefreshSchedulerEntry(auth.ID)
	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager)

	resp, errMsg := handler.ExecuteProtocolWithAuthManager(context.Background(), ProtocolExecutionRequest{
		EntryProtocol:      "interactions",
		ExitProtocol:       "interactions",
		ForcedProvider:     constant.GeminiInteractions,
		AuthSelectionModel: selectionModel,
		Model:              agentModel,
		Body:               requestBody,
	})
	if errMsg != nil {
		t.Fatalf("ExecuteProtocolWithAuthManager() error = %+v", errMsg)
	}
	if string(resp.Body) != `{"id":"interaction_1"}` {
		t.Fatalf("body = %q, want native interactions response", resp.Body)
	}
	gotReq, gotOpts := executor.captured()
	if gotReq.Model != agentModel {
		t.Fatalf("executor model = %q, want %q", gotReq.Model, agentModel)
	}
	if string(gotReq.Payload) != string(requestBody) {
		t.Fatalf("executor payload = %q, want %q", gotReq.Payload, requestBody)
	}
	if gotOpts.Metadata[coreexecutor.AuthSelectionModelMetadataKey] != selectionModel {
		t.Fatalf("auth selection metadata = %#v, want %q", gotOpts.Metadata[coreexecutor.AuthSelectionModelMetadataKey], selectionModel)
	}
}

func TestExecuteProtocolStreamWithAuthManagerAgentUsesSelectionModelForAuth(t *testing.T) {
	selectionModel := "gemini-2.5-flash"
	agentModel := "agents/test-agent"
	requestBody := []byte(`{"agent":"agents/test-agent","input":"hi","stream":true}`)
	executor := &modelExecutionCaptureExecutor{
		provider: constant.GeminiInteractions,
		stream: func(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (*coreexecutor.StreamResult, error) {
			chunks := make(chan coreexecutor.StreamChunk, 1)
			chunks <- coreexecutor.StreamChunk{Payload: []byte(`{"id":"interaction_1"}`)}
			close(chunks)
			return &coreexecutor.StreamResult{Chunks: chunks}, nil
		},
	}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(executor)
	auth := &coreauth.Auth{
		ID:       "model-execution-agent-stream-selection",
		Provider: constant.GeminiInteractions,
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{"email": "agent-stream-selection@example.com"},
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: selectionModel}, {ID: agentModel}})
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(auth.ID)
	})
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("manager.Register(): %v", errRegister)
	}
	manager.RefreshSchedulerEntry(auth.ID)
	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager)

	stream, errMsg := handler.ExecuteProtocolStreamWithAuthManager(context.Background(), ProtocolExecutionRequest{
		EntryProtocol:      "interactions",
		ExitProtocol:       "interactions",
		ForcedProvider:     constant.GeminiInteractions,
		AuthSelectionModel: selectionModel,
		Model:              agentModel,
		Stream:             true,
		Body:               requestBody,
	})
	if errMsg != nil {
		t.Fatalf("ExecuteProtocolStreamWithAuthManager() error = %+v", errMsg)
	}
	chunk, ok := <-stream.Chunks
	if !ok {
		t.Fatal("stream chunks closed before payload")
	}
	if chunk.Err != nil {
		t.Fatalf("stream chunk error = %+v", chunk.Err)
	}
	if string(chunk.Payload) != `{"id":"interaction_1"}` {
		t.Fatalf("stream chunk payload = %q, want native interactions response", chunk.Payload)
	}
	gotReq, gotOpts := executor.captured()
	if gotReq.Model != agentModel {
		t.Fatalf("executor model = %q, want %q", gotReq.Model, agentModel)
	}
	if string(gotReq.Payload) != string(requestBody) {
		t.Fatalf("executor payload = %q, want %q", gotReq.Payload, requestBody)
	}
	if gotOpts.Metadata[coreexecutor.AuthSelectionModelMetadataKey] != selectionModel {
		t.Fatalf("auth selection metadata = %#v, want %q", gotOpts.Metadata[coreexecutor.AuthSelectionModelMetadataKey], selectionModel)
	}
}

func TestProvidersForExecutionForcedGeminiRejectsRouterProvider(t *testing.T) {
	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil)
	decision := modelRouteDecision{Provider: "claude", Model: "claude-sonnet-4"}
	_, _, errMsg := handler.providersForExecution("agents/test-agent", "agents/test-agent", false, decision, modelExecutionOptions{ForcedProvider: "gemini"})
	if errMsg == nil {
		t.Fatal("providersForExecution() error = nil, want native interactions error")
	}
	if errMsg.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", errMsg.StatusCode, http.StatusBadRequest)
	}
	if errMsg.Error == nil || !strings.Contains(errMsg.Error.Error(), "native interactions") {
		t.Fatalf("error = %v, want native interactions message", errMsg.Error)
	}
}

func TestProvidersForExecutionForcedGeminiUsesGeminiProvider(t *testing.T) {
	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil)
	providers, model, errMsg := handler.providersForExecution("agents/test-agent", "agents/test-agent", false, modelRouteDecision{}, modelExecutionOptions{ForcedProvider: "gemini"})
	if errMsg != nil {
		t.Fatalf("providersForExecution() error = %+v", errMsg)
	}
	if len(providers) != 1 || providers[0] != "gemini" {
		t.Fatalf("providers = %#v, want [gemini]", providers)
	}
	if model != "agents/test-agent" {
		t.Fatalf("model = %q, want agents/test-agent", model)
	}
}

func TestExecuteModelPropagatesForcedProviderAndAuthID(t *testing.T) {
	model := "model-execution-pinned-model"
	requestBody := []byte(fmt.Sprintf(`{"model":%q}`, model))
	executor := &modelExecutionCaptureExecutor{
		provider: "custom-provider",
		execute: func(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (coreexecutor.Response, error) {
			return coreexecutor.Response{
				Payload: []byte(`{"ok":true}`),
			}, nil
		},
	}
	handler := newModelExecutionHandler(t, model, executor, &sdkconfig.SDKConfig{})
	authID := "model-execution-" + model

	resp, errMsg := handler.ExecuteModel(context.Background(), ModelExecutionRequest{
		EntryProtocol:  "openai",
		ExitProtocol:   "openai",
		Model:          model,
		Body:           requestBody,
		ForcedProvider: "custom-provider",
		AuthID:         authID,
	})
	if errMsg != nil {
		t.Fatalf("ExecuteModel() error = %+v", errMsg)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusOK)
	}
	_, gotOpts := executor.captured()
	if gotOpts.Metadata[coreexecutor.PinnedAuthMetadataKey] != authID {
		t.Fatalf("pinned auth metadata = %#v, want %q", gotOpts.Metadata[coreexecutor.PinnedAuthMetadataKey], authID)
	}
}

func TestExecuteModelDecisionsHonorsForcedProvider(t *testing.T) {
	const model = "model-execution-shared-decisions"
	manager := coreauth.NewManager(nil, nil, nil)
	reg := registry.GetGlobalRegistry()
	calls := 0
	for _, provider := range []struct {
		name, priority string
		decisions      bool
	}{
		{"decisions-provider-a", "0", true},
		{"decisions-provider-b", "100", true},
		{"decisions-chat-only", "200", false},
	} {
		manager.RegisterExecutor(&modelExecutionCaptureExecutor{
			provider: provider.name,
			execute: func(_ context.Context, auth *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
				calls++
				return coreexecutor.Response{Payload: fmt.Appendf(nil, `{"provider":%q}`, auth.Provider)}, nil
			},
		})
		auth, errRegister := manager.Register(t.Context(), &coreauth.Auth{
			ID: t.Name() + "/" + provider.name, Provider: provider.name, Status: coreauth.StatusActive,
			Attributes: map[string]string{"priority": provider.priority},
		})
		if errRegister != nil {
			t.Fatal(errRegister)
		}
		reg.RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: model, SupportsDecisions: provider.decisions}})
		t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
	}

	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager)
	for _, tc := range []struct {
		name, forcedProvider, wantProvider string
	}{
		{name: "no restriction", wantProvider: "decisions-provider-b"},
		{name: "forced lower priority", forcedProvider: " Decisions-Provider-A ", wantProvider: "decisions-provider-a"},
		{name: "forced provider lacks Decisions", forcedProvider: "decisions-chat-only"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := calls
			resp, errMsg := handler.ExecuteModel(t.Context(), ModelExecutionRequest{
				EntryProtocol: sdktranslator.FormatOpenAIDecisions.String(),
				Model:         model, ForcedProvider: tc.forcedProvider,
				Body: fmt.Appendf(nil, `{"model":%q,"input":"hello","questions":[{"type":"predicate","name":"urgent"}]}`, model),
			})
			if tc.wantProvider == "" {
				if errMsg == nil || errMsg.StatusCode != http.StatusNotFound || calls != before {
					t.Fatalf("expected 404 without execution, got response %+v, error %+v, calls %d", resp, errMsg, calls-before)
				}
				return
			}
			if want := fmt.Sprintf(`{"provider":%q}`, tc.wantProvider); errMsg != nil || resp.StatusCode != http.StatusOK || string(resp.Body) != want {
				t.Fatalf("ExecuteModel() = %+v, %v; want HTTP 200 with %s", resp, errMsg, want)
			}
		})
	}
}

func TestExecuteModelStreamPropagatesForcedProviderAndAuthID(t *testing.T) {
	model := "model-execution-stream-pinned-model"
	requestBody := []byte(fmt.Sprintf(`{"model":%q}`, model))
	executor := &modelExecutionCaptureExecutor{
		provider: "custom-provider",
		stream: func(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (*coreexecutor.StreamResult, error) {
			chunks := make(chan coreexecutor.StreamChunk, 1)
			chunks <- coreexecutor.StreamChunk{Payload: []byte("chunk")}
			close(chunks)
			return &coreexecutor.StreamResult{
				Headers: http.Header{},
				Chunks:  chunks,
			}, nil
		},
	}
	handler := newModelExecutionHandler(t, model, executor, &sdkconfig.SDKConfig{})
	authID := "model-execution-" + model

	stream, errMsg := handler.ExecuteModelStream(context.Background(), ModelExecutionRequest{
		EntryProtocol:  "openai",
		ExitProtocol:   "openai",
		Model:          model,
		Stream:         true,
		Body:           requestBody,
		ForcedProvider: "custom-provider",
		AuthID:         authID,
	})
	if errMsg != nil {
		t.Fatalf("ExecuteModelStream() error = %+v", errMsg)
	}
	_, gotOpts := executor.captured()
	if gotOpts.Metadata[coreexecutor.PinnedAuthMetadataKey] != authID {
		t.Fatalf("pinned auth metadata = %#v, want %q", gotOpts.Metadata[coreexecutor.PinnedAuthMetadataKey], authID)
	}
	for range stream.Chunks {
	}
}

func TestExecuteModelPinsExactAuthAcrossPrioritiesWithoutFallback(t *testing.T) {
	model := "multi-tier-model"
	requestBody := []byte(fmt.Sprintf(`{"model":%q}`, model))

	var executedAuthID string
	var mu sync.Mutex
	executor := &modelExecutionCaptureExecutor{
		provider: "pinned-provider",
		execute: func(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (coreexecutor.Response, error) {
			mu.Lock()
			executedAuthID = auth.ID
			mu.Unlock()
			return coreexecutor.Response{
				Payload: []byte(`{"ok":true}`),
			}, nil
		},
	}

	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(executor)

	highAuth := &coreauth.Auth{
		ID:         "auth-high-priority",
		Provider:   "pinned-provider",
		Status:     coreauth.StatusActive,
		Attributes: map[string]string{"priority": "100"},
	}
	lowAuth := &coreauth.Auth{
		ID:         "auth-low-priority",
		Provider:   "pinned-provider",
		Status:     coreauth.StatusActive,
		Attributes: map[string]string{"priority": "0"},
	}
	disabledAuth := &coreauth.Auth{
		ID:         "auth-disabled",
		Provider:   "pinned-provider",
		Status:     coreauth.StatusActive,
		Disabled:   true,
		Attributes: map[string]string{"priority": "50"},
	}

	for _, a := range []*coreauth.Auth{highAuth, lowAuth, disabledAuth} {
		if _, errRegister := manager.Register(context.Background(), a); errRegister != nil {
			t.Fatalf("manager.Register(): %v", errRegister)
		}
		registry.GetGlobalRegistry().RegisterClient(a.ID, a.Provider, []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() {
			registry.GetGlobalRegistry().UnregisterClient(a.ID)
		})
	}

	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager)

	// 1. Without AuthID pin, normal selection picks high priority auth
	resp, errMsg := handler.ExecuteModel(context.Background(), ModelExecutionRequest{
		EntryProtocol:  "openai",
		ExitProtocol:   "openai",
		Model:          model,
		Body:           requestBody,
		ForcedProvider: "pinned-provider",
	})
	if errMsg != nil {
		t.Fatalf("ExecuteModel() without pin error = %+v", errMsg)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusOK)
	}
	mu.Lock()
	if executedAuthID != "auth-high-priority" {
		t.Fatalf("default routing executed %q, want auth-high-priority", executedAuthID)
	}
	mu.Unlock()

	// 2. With AuthID pin to low priority auth, exact low priority auth is executed
	resp, errMsg = handler.ExecuteModel(context.Background(), ModelExecutionRequest{
		EntryProtocol:  "openai",
		ExitProtocol:   "openai",
		Model:          model,
		Body:           requestBody,
		ForcedProvider: "pinned-provider",
		AuthID:         "auth-low-priority",
	})
	if errMsg != nil {
		t.Fatalf("ExecuteModel() with low pin error = %+v", errMsg)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusOK)
	}
	mu.Lock()
	if executedAuthID != "auth-low-priority" {
		t.Fatalf("pinned routing executed %q, want auth-low-priority", executedAuthID)
	}
	mu.Unlock()

	// 3. Pinning to non-existent auth fails without falling back to high priority auth
	_, errMsg = handler.ExecuteModel(context.Background(), ModelExecutionRequest{
		EntryProtocol:  "openai",
		ExitProtocol:   "openai",
		Model:          model,
		Body:           requestBody,
		ForcedProvider: "pinned-provider",
		AuthID:         "auth-non-existent",
	})
	if errMsg == nil {
		t.Fatal("ExecuteModel() with non-existent AuthID error = nil, want auth_not_found")
	}

	// 4. Pinning to disabled auth fails without falling back
	_, errMsg = handler.ExecuteModel(context.Background(), ModelExecutionRequest{
		EntryProtocol:  "openai",
		ExitProtocol:   "openai",
		Model:          model,
		Body:           requestBody,
		ForcedProvider: "pinned-provider",
		AuthID:         "auth-disabled",
	})
	if errMsg == nil {
		t.Fatal("ExecuteModel() with disabled AuthID error = nil, want auth_not_found")
	}
}

func TestExecuteModelRequestProxyOverridesCredentialProxy(t *testing.T) {
	model := "model-execution-request-proxy"
	requestBody := []byte(fmt.Sprintf(`{"model":%q}`, model))
	const (
		authProxy    = "http://auth-proxy.example:8080"
		requestProxy = "http://request-proxy.example:8081"
	)
	var seenAuthProxy string
	var seenRequestProxy string
	var seenContextProxy string
	executor := &modelExecutionCaptureExecutor{
		execute: func(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (coreexecutor.Response, error) {
			if auth != nil {
				seenAuthProxy = auth.ProxyURL
			}
			seenRequestProxy = opts.ProxyURL
			seenContextProxy = coreexecutor.RequestProxyURL(ctx)
			return coreexecutor.Response{Payload: []byte(`{"ok":true}`)}, nil
		},
	}
	handler := newModelExecutionHandler(t, model, executor, &sdkconfig.SDKConfig{ProxyURL: "http://global-proxy.example:8082"})
	if _, errUpdate := handler.AuthManager.Update(context.Background(), &coreauth.Auth{
		ID:       "model-execution-" + model,
		Provider: executor.Identifier(),
		Status:   coreauth.StatusActive,
		ProxyURL: authProxy,
		Metadata: map[string]any{"email": model + "@example.com"},
	}); errUpdate != nil {
		t.Fatalf("update auth proxy: %v", errUpdate)
	}

	_, errMsg := handler.ExecuteModel(context.Background(), ModelExecutionRequest{
		EntryProtocol: "openai",
		ExitProtocol:  "openai",
		Model:         model,
		Body:          requestBody,
		ProxyURL:      requestProxy,
	})
	if errMsg != nil {
		t.Fatalf("ExecuteModel() error = %+v", errMsg)
	}
	if seenRequestProxy != requestProxy {
		t.Fatalf("options proxy = %q, want %q", seenRequestProxy, requestProxy)
	}
	if seenContextProxy != requestProxy {
		t.Fatalf("context proxy = %q, want %q", seenContextProxy, requestProxy)
	}
	if seenAuthProxy != authProxy {
		t.Fatalf("auth proxy = %q, want credential proxy %q", seenAuthProxy, authProxy)
	}
}

func TestExecuteModelRejectsInvalidProxyURL(t *testing.T) {
	model := "model-execution-invalid-proxy"
	executor := &modelExecutionCaptureExecutor{}
	handler := newModelExecutionHandler(t, model, executor, &sdkconfig.SDKConfig{})
	for _, proxyURL := range []string{"direct", "http://:8080", "http://proxy.example:99999"} {
		_, errMsg := handler.ExecuteModel(context.Background(), ModelExecutionRequest{
			EntryProtocol: "openai",
			ExitProtocol:  "openai",
			Model:         model,
			Body:          []byte(`{}`),
			ProxyURL:      proxyURL,
		})
		if errMsg == nil || errMsg.StatusCode != http.StatusBadRequest {
			t.Fatalf("ExecuteModel proxy %q error = %+v, want HTTP 400", proxyURL, errMsg)
		}
		_, errStream := handler.ExecuteModelStream(context.Background(), ModelExecutionRequest{
			EntryProtocol: "openai",
			ExitProtocol:  "openai",
			Model:         model,
			Stream:        true,
			Body:          []byte(`{}`),
			ProxyURL:      proxyURL,
		})
		if errStream == nil || errStream.StatusCode != http.StatusBadRequest {
			t.Fatalf("ExecuteModelStream proxy %q error = %+v, want HTTP 400", proxyURL, errStream)
		}
	}
}

func TestExecuteModelOmittedProxyDoesNotInheritAmbientProxy(t *testing.T) {
	model := "model-execution-ambient-proxy"
	const ambientProxy = "http://ambient-proxy.example:8081"
	var seenContextProxy string
	var seenRequestProxy string
	record := func(ctx context.Context, opts coreexecutor.Options) {
		seenContextProxy = coreexecutor.RequestProxyURL(ctx)
		seenRequestProxy = opts.ProxyURL
	}
	executor := &modelExecutionCaptureExecutor{
		execute: func(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (coreexecutor.Response, error) {
			record(ctx, opts)
			return coreexecutor.Response{Payload: []byte(`{"ok":true}`)}, nil
		},
		stream: func(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (*coreexecutor.StreamResult, error) {
			record(ctx, opts)
			chunks := make(chan coreexecutor.StreamChunk, 1)
			chunks <- coreexecutor.StreamChunk{Payload: []byte(`{"ok":true}`)}
			close(chunks)
			return &coreexecutor.StreamResult{Chunks: chunks}, nil
		},
	}
	handler := newModelExecutionHandler(t, model, executor, &sdkconfig.SDKConfig{ProxyURL: "http://global-proxy.example:8082"})
	ctx := coreexecutor.WithRequestProxyURL(context.Background(), ambientProxy)
	body := []byte(fmt.Sprintf(`{"model":%q}`, model))
	_, errMsg := handler.ExecuteModel(ctx, ModelExecutionRequest{
		EntryProtocol: "openai",
		ExitProtocol:  "openai",
		Model:         model,
		Body:          body,
	})
	if errMsg != nil {
		t.Fatalf("ExecuteModel() error = %+v", errMsg)
	}
	if seenRequestProxy != "" || seenContextProxy != "" {
		t.Fatalf("omitted proxy inherited options=%q context=%q", seenRequestProxy, seenContextProxy)
	}
	seenContextProxy = ambientProxy
	stream, errStream := handler.ExecuteModelStream(ctx, ModelExecutionRequest{
		EntryProtocol: "openai",
		ExitProtocol:  "openai",
		Model:         model,
		Stream:        true,
		Body:          body,
	})
	if errStream != nil {
		t.Fatalf("ExecuteModelStream() error = %+v", errStream)
	}
	for range stream.Chunks {
	}
	if seenRequestProxy != "" || seenContextProxy != "" {
		t.Fatalf("omitted stream proxy inherited options=%q context=%q", seenRequestProxy, seenContextProxy)
	}
}

func TestExecuteModelReturnsFilteredHeadersWhenPassthroughDisabled(t *testing.T) {
	model := "model-execution-internal-headers"
	requestBody := []byte(fmt.Sprintf(`{"model":%q}`, model))
	executor := &modelExecutionCaptureExecutor{
		execute: func(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (coreexecutor.Response, error) {
			return coreexecutor.Response{
				Payload: []byte(`{"ok":true}`),
				Headers: http.Header{
					"X-Ratelimit-Remaining": []string{"7"},
					"Set-Cookie":            []string{"secret=1"},
				},
			}, nil
		},
	}
	handler := newModelExecutionHandler(t, model, executor, &sdkconfig.SDKConfig{PassthroughHeaders: false})

	resp, errMsg := handler.ExecuteModel(context.Background(), ModelExecutionRequest{
		EntryProtocol: "openai",
		ExitProtocol:  "openai",
		Model:         model,
		Body:          requestBody,
	})
	if errMsg != nil {
		t.Fatalf("ExecuteModel() error = %+v", errMsg)
	}
	if resp.Headers.Get("X-Ratelimit-Remaining") != "7" {
		t.Fatalf("headers = %#v, want filtered upstream quota header", resp.Headers)
	}
	if resp.Headers.Get("Set-Cookie") != "" {
		t.Fatalf("Set-Cookie = %q, want filtered", resp.Headers.Get("Set-Cookie"))
	}

	_, clientHeaders, clientErr := handler.ExecuteWithAuthManager(context.Background(), "openai", model, requestBody, "")
	if clientErr != nil {
		t.Fatalf("ExecuteWithAuthManager() error = %+v", clientErr)
	}
	if clientHeaders.Get("X-Ratelimit-Remaining") != "" {
		t.Fatalf("client headers = %#v, want passthrough disabled", clientHeaders)
	}
}

func TestExecuteModelStreamReturnsFilteredHeadersWhenPassthroughDisabled(t *testing.T) {
	model := "model-execution-internal-stream-headers"
	requestBody := []byte(fmt.Sprintf(`{"model":%q,"stream":true}`, model))
	executor := &modelExecutionCaptureExecutor{
		stream: func(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (*coreexecutor.StreamResult, error) {
			chunks := make(chan coreexecutor.StreamChunk, 1)
			chunks <- coreexecutor.StreamChunk{Payload: []byte("data: ok\n\n")}
			close(chunks)
			return &coreexecutor.StreamResult{
				Headers: http.Header{
					"X-Ratelimit-Remaining": []string{"3"},
					"Set-Cookie":            []string{"secret=1"},
				},
				Chunks: chunks,
			}, nil
		},
	}
	handler := newModelExecutionHandler(t, model, executor, &sdkconfig.SDKConfig{PassthroughHeaders: false})

	stream, errMsg := handler.ExecuteModelStream(context.Background(), ModelExecutionRequest{
		EntryProtocol: "openai",
		ExitProtocol:  "openai",
		Model:         model,
		Stream:        true,
		Body:          requestBody,
	})
	if errMsg != nil {
		t.Fatalf("ExecuteModelStream() error = %+v", errMsg)
	}
	if stream.Headers.Get("X-Ratelimit-Remaining") != "3" {
		t.Fatalf("headers = %#v, want filtered upstream quota header", stream.Headers)
	}
	if stream.Headers.Get("Set-Cookie") != "" {
		t.Fatalf("Set-Cookie = %q, want filtered", stream.Headers.Get("Set-Cookie"))
	}
}

func TestExecuteModelAllowsImageModel_Issue6196(t *testing.T) {
	model := "gpt-image-2.5"
	requestBody := []byte(`{"prompt":"a red apple"}`)
	executor := &modelExecutionCaptureExecutor{
		provider: "openai",
		execute: func(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (coreexecutor.Response, error) {
			return coreexecutor.Response{
				Payload: []byte(`{"data":[{"b64_json":"test"}]}`),
			}, nil
		},
		stream: func(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (*coreexecutor.StreamResult, error) {
			chunks := make(chan coreexecutor.StreamChunk, 1)
			chunks <- coreexecutor.StreamChunk{Payload: []byte(`data: {"data":[{"b64_json":"test"}]}`)}
			close(chunks)
			return &coreexecutor.StreamResult{
				Chunks: chunks,
			}, nil
		},
	}
	handler := newModelExecutionHandler(t, model, executor, &sdkconfig.SDKConfig{})

	resp, errMsg := handler.ExecuteModel(context.Background(), ModelExecutionRequest{
		EntryProtocol: "openai-image",
		ExitProtocol:  "openai-image",
		Model:         model,
		Body:          requestBody,
		Path:          "/v1/images/generations",
	})
	if errMsg != nil {
		t.Fatalf("ExecuteModel() error = %+v, want nil", errMsg)
	}
	if string(resp.Body) != `{"data":[{"b64_json":"test"}]}` {
		t.Fatalf("ExecuteModel() body = %s, want expected body", string(resp.Body))
	}
	_, capturedOpts := executor.captured()
	if gotPath := capturedOpts.Metadata[coreexecutor.RequestPathMetadataKey]; gotPath != "/v1/images/generations" {
		t.Fatalf("captured request path = %v, want /v1/images/generations", gotPath)
	}

	stream, errStream := handler.ExecuteModelStream(context.Background(), ModelExecutionRequest{
		EntryProtocol: "openai-image",
		ExitProtocol:  "openai-image",
		Model:         model,
		Stream:        true,
		Body:          requestBody,
		Path:          "/v1/images/edits",
	})
	if errStream != nil {
		t.Fatalf("ExecuteModelStream() error = %+v, want nil", errStream)
	}
	for range stream.Chunks {
	}
	_, streamOpts := executor.captured()
	if gotPath := streamOpts.Metadata[coreexecutor.RequestPathMetadataKey]; gotPath != "/v1/images/edits" {
		t.Fatalf("captured stream request path = %v, want /v1/images/edits", gotPath)
	}
}

func TestExecuteModelReplaysInterceptedCallerScopeWithoutGinContext(t *testing.T) {
	model := "claude-sonnet-4-5"
	requestBody := []byte(`{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"keep cache warm"}]}`)
	executor := &modelExecutionCaptureExecutor{
		provider: "claude",
		execute: func(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (coreexecutor.Response, error) {
			return coreexecutor.Response{Payload: []byte(`{"id":"msg_1","type":"message"}`)}, nil
		},
		stream: func(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (*coreexecutor.StreamResult, error) {
			chunks := make(chan coreexecutor.StreamChunk, 1)
			chunks <- coreexecutor.StreamChunk{Payload: []byte("data: {\"type\":\"message_stop\"}\n\n")}
			close(chunks)
			return &coreexecutor.StreamResult{Chunks: chunks}, nil
		},
	}
	handler := newModelExecutionHandler(t, model, executor, &sdkconfig.SDKConfig{})

	var beforeInterceptReq, afterInterceptReq pluginapi.RequestInterceptRequest
	handler.SetPluginHost(&handlerInterceptorTestHost{
		interceptRequestBeforeAuth: func(_ context.Context, req pluginapi.RequestInterceptRequest) pluginapi.RequestInterceptResponse {
			beforeInterceptReq = req
			return pluginapi.RequestInterceptResponse{Headers: req.Headers, Body: req.Body}
		},
		interceptRequestAfterAuth: func(_ context.Context, req pluginapi.RequestInterceptRequest) pluginapi.RequestInterceptResponse {
			afterInterceptReq = req
			return pluginapi.RequestInterceptResponse{Headers: req.Headers, Body: req.Body}
		},
	})

	rawAPIKey := "sk-downstream-pi-secret"
	gin.SetMode(gin.TestMode)
	ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ginCtx.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	ginCtx.Set("userApiKey", rawAPIKey)
	httpCtx := context.WithValue(context.Background(), "gin", ginCtx)

	dataChan, _, errChan := handler.ExecuteStreamWithAuthManager(httpCtx, "claude", model, requestBody, "")
	for range dataChan {
	}
	if errMsg := <-errChan; errMsg != nil {
		t.Fatalf("ExecuteStreamWithAuthManager() error = %+v", errMsg)
	}

	_, originalOpts := executor.captured()
	originalCallerScope, _ := originalOpts.Metadata[coreexecutor.CallerScopeMetadataKey].(string)
	originalDerivedSession, _ := originalOpts.Metadata[coreexecutor.DerivedSessionIDMetadataKey].(string)
	if originalCallerScope == "" || originalCallerScope == rawAPIKey {
		t.Fatalf("originalCallerScope = %q, want non-empty hashed scope", originalCallerScope)
	}
	if originalDerivedSession == "" {
		t.Fatal("originalDerivedSession is empty")
	}
	if beforeInterceptReq.CallerScope != originalCallerScope || afterInterceptReq.CallerScope != originalCallerScope {
		t.Fatalf("intercept CallerScope = (%q, %q), want %q", beforeInterceptReq.CallerScope, afterInterceptReq.CallerScope, originalCallerScope)
	}
	if beforeInterceptReq.Metadata[pluginapi.CallerScopeMetadataKey] != originalCallerScope || afterInterceptReq.Metadata[pluginapi.CallerScopeMetadataKey] != originalCallerScope {
		t.Fatalf("intercept Metadata[caller_scope] = (%v, %v), want %q", beforeInterceptReq.Metadata[pluginapi.CallerScopeMetadataKey], afterInterceptReq.Metadata[pluginapi.CallerScopeMetadataKey], originalCallerScope)
	}

	// Replay via ExecuteModelStream on context.Background() (no gin.Context), passing CallerScope from intercept.
	replayStream, errReplayStream := handler.ExecuteModelStream(context.Background(), ModelExecutionRequest{
		EntryProtocol:           "claude",
		ExitProtocol:            "claude",
		Model:                   model,
		Stream:                  true,
		Body:                    requestBody,
		CallerScope:             afterInterceptReq.CallerScope,
		SkipInterceptorPluginID: "replay-plugin",
	})
	if errReplayStream != nil {
		t.Fatalf("ExecuteModelStream(replay) error = %+v", errReplayStream)
	}
	for range replayStream.Chunks {
	}
	_, replayStreamOpts := executor.captured()
	if got := replayStreamOpts.Metadata[coreexecutor.CallerScopeMetadataKey]; got != originalCallerScope {
		t.Fatalf("replay stream CallerScopeMetadataKey = %v, want %q", got, originalCallerScope)
	}
	if got := replayStreamOpts.Metadata[coreexecutor.DerivedSessionIDMetadataKey]; got != originalDerivedSession {
		t.Fatalf("replay stream DerivedSessionIDMetadataKey = %v, want %q", got, originalDerivedSession)
	}

	// Replay via ExecuteModel on context.Background() (no gin.Context), passing CallerScope from intercept.
	if _, errReplayExec := handler.ExecuteModel(context.Background(), ModelExecutionRequest{
		EntryProtocol:           "claude",
		ExitProtocol:            "claude",
		Model:                   model,
		Body:                    requestBody,
		CallerScope:             afterInterceptReq.CallerScope,
		SkipInterceptorPluginID: "replay-plugin",
	}); errReplayExec != nil {
		t.Fatalf("ExecuteModel(replay) error = %+v", errReplayExec)
	}
	_, replayExecOpts := executor.captured()
	if got := replayExecOpts.Metadata[coreexecutor.CallerScopeMetadataKey]; got != originalCallerScope {
		t.Fatalf("replay execute CallerScopeMetadataKey = %v, want %q", got, originalCallerScope)
	}
	if got := replayExecOpts.Metadata[coreexecutor.DerivedSessionIDMetadataKey]; got != originalDerivedSession {
		t.Fatalf("replay execute DerivedSessionIDMetadataKey = %v, want %q", got, originalDerivedSession)
	}
}

type nestedContinuityTestScheduler struct {
	mu           sync.Mutex
	requestIDs   []string
	continuityFn func(context.Context, pluginapi.SchedulerContinuityRequest) (pluginapi.SchedulerContinuityResponse, bool, error)
}

func (s *nestedContinuityTestScheduler) PickAuth(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
	return pluginapi.SchedulerPickResponse{}, false, nil
}

func (s *nestedContinuityTestScheduler) HasSchedulerContinuity() bool { return true }

func (s *nestedContinuityTestScheduler) EvaluateSchedulerContinuity(ctx context.Context, req pluginapi.SchedulerContinuityRequest) (pluginapi.SchedulerContinuityResponse, bool, error) {
	s.mu.Lock()
	s.requestIDs = append(s.requestIDs, req.RequestID)
	s.mu.Unlock()
	if s.continuityFn != nil {
		return s.continuityFn(ctx, req)
	}
	return pluginapi.SchedulerContinuityResponse{Decision: pluginapi.SchedulerContinuityDisabled}, true, nil
}

func TestExecuteModelIsolatesContinuitySessionAcrossSequentialAndConcurrentCalls(t *testing.T) {
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(&modelExecutionCaptureExecutor{
		provider: "codex",
		execute: func(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
			return coreexecutor.Response{Payload: []byte(`{"ok":"codex"}`)}, nil
		},
	})
	manager.RegisterExecutor(&modelExecutionCaptureExecutor{
		provider: "gemini",
		execute: func(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
			return coreexecutor.Response{Payload: []byte(`{"ok":"gemini"}`)}, nil
		},
		stream: func(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (*coreexecutor.StreamResult, error) {
			ch := make(chan coreexecutor.StreamChunk, 1)
			ch <- coreexecutor.StreamChunk{Payload: []byte(`data: {"ok":"gemini-stream"}` + "\n\n")}
			close(ch)
			return &coreexecutor.StreamResult{Chunks: ch}, nil
		},
	})

	recoverAt := time.Now().Add(time.Minute)
	if _, errRegister := manager.Register(context.Background(), &coreauth.Auth{
		ID:             "codex-nested-cool",
		Provider:       "codex",
		Status:         coreauth.StatusActive,
		Quota:          coreauth.QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: recoverAt},
		NextRetryAfter: recoverAt,
	}); errRegister != nil {
		t.Fatalf("register codex: %v", errRegister)
	}
	if _, errRegister := manager.Register(context.Background(), &coreauth.Auth{
		ID:       "gemini-nested-ok",
		Provider: "gemini",
		Status:   coreauth.StatusActive,
	}); errRegister != nil {
		t.Fatalf("register gemini: %v", errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient("codex-nested-cool", "codex", []*registry.ModelInfo{{ID: "gpt-5-codex"}})
	registry.GetGlobalRegistry().RegisterClient("gemini-nested-ok", "gemini", []*registry.ModelInfo{{ID: "gemini-2.5-pro"}})
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient("codex-nested-cool")
		registry.GetGlobalRegistry().UnregisterClient("gemini-nested-ok")
	})

	scheduler := &nestedContinuityTestScheduler{}
	manager.SetPluginScheduler(scheduler)
	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager)

	// Shared parent context simulating a parent request lifecycle that already bound a continuity session.
	parentCtx := coreauth.WithRequestContinuitySession(context.Background())

	// 1. Sequential: first Codex nested call terminates its continuity session;
	// subsequent Gemini and Codex nested calls on the same parentCtx must remain isolated.
	_, errCodex := handler.ExecuteModel(parentCtx, ModelExecutionRequest{
		EntryProtocol: "openai",
		ExitProtocol:  "openai",
		Model:         "gpt-5-codex",
		Body:          []byte(`{"model":"gpt-5-codex","messages":[{"role":"user","content":"hi"}]}`),
	})
	if errCodex == nil {
		t.Fatal("expected first nested Codex ExecuteModel to fail with cooldown when continuity disabled")
	}

	geminiResp, errGemini := handler.ExecuteModel(parentCtx, ModelExecutionRequest{
		EntryProtocol: "gemini",
		ExitProtocol:  "gemini",
		Model:         "gemini-2.5-pro",
		Body:          []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
	})
	if errGemini != nil {
		t.Fatalf("subsequent nested Gemini ExecuteModel() error = %+v, want nil (must not inherit Codex continuity termination)", errGemini)
	}
	if !strings.Contains(string(geminiResp.Body), "gemini") {
		t.Fatalf("geminiResp.Body = %s, want gemini payload", geminiResp.Body)
	}

	_, errCodexStream := handler.ExecuteModelStream(parentCtx, ModelExecutionRequest{
		EntryProtocol: "openai-response",
		ExitProtocol:  "openai-response",
		Model:         "gpt-5-codex",
		Stream:        true,
		Body:          []byte(`{"model":"gpt-5-codex","stream":true,"input":"hi"}`),
	})
	if errCodexStream == nil {
		t.Fatal("expected second nested Codex ExecuteModelStream to fail with cooldown when continuity disabled")
	}

	scheduler.mu.Lock()
	seqIDs := append([]string(nil), scheduler.requestIDs...)
	scheduler.mu.Unlock()
	if len(seqIDs) != 2 || seqIDs[0] == "" || seqIDs[1] == "" || seqIDs[0] == seqIDs[1] {
		t.Fatalf("sequential continuity requestIDs = %v, want 2 distinct non-empty IDs", seqIDs)
	}

	// 2. Concurrent nested ExecuteModel and ExecuteModelStream calls sharing parentCtx under -race.
	const workers = 6
	var wg sync.WaitGroup
	errCh := make(chan error, workers*2)
	for i := 0; i < workers; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			if _, errExec := handler.ExecuteModel(parentCtx, ModelExecutionRequest{
				EntryProtocol: "openai",
				ExitProtocol:  "openai",
				Model:         "gpt-5-codex",
				Body:          []byte(`{"model":"gpt-5-codex","messages":[{"role":"user","content":"hi"}]}`),
			}); errExec == nil {
				errCh <- fmt.Errorf("concurrent nested Codex ExecuteModel succeeded unexpectedly")
			}
		}()
		go func() {
			defer wg.Done()
			stream, errExec := handler.ExecuteModelStream(parentCtx, ModelExecutionRequest{
				EntryProtocol: "gemini",
				ExitProtocol:  "gemini",
				Model:         "gemini-2.5-pro",
				Stream:        true,
				Body:          []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
			})
			if errExec != nil {
				errCh <- fmt.Errorf("concurrent nested Gemini ExecuteModelStream error = %v", errExec.Error)
				return
			}
			for range stream.Chunks {
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for errWorker := range errCh {
		t.Fatal(errWorker)
	}

	scheduler.mu.Lock()
	totalIDs := len(scheduler.requestIDs)
	uniqueIDs := make(map[string]struct{}, totalIDs)
	for _, id := range scheduler.requestIDs {
		uniqueIDs[id] = struct{}{}
	}
	scheduler.mu.Unlock()
	if totalIDs != 2+workers || len(uniqueIDs) != 2+workers {
		t.Fatalf("totalIDs=%d uniqueIDs=%d, want %d distinct continuity RequestIDs", totalIDs, len(uniqueIDs), 2+workers)
	}
}

func TestStreamBootstrapRetriesWithoutContinuityDoNotShareAttemptCount(t *testing.T) {
	model := "bootstrap-compat-model"
	var calls atomic.Int32
	executor := &modelExecutionCaptureExecutor{
		provider: "codex",
		stream: func(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (*coreexecutor.StreamResult, error) {
			switch calls.Add(1) {
			case 1:
				// First ExecuteStream call, attempt 0: transient 503 triggers internal retry.
				return nil, &coreauth.Error{Code: "upstream_503", Message: "busy", Retryable: true, HTTPStatus: http.StatusServiceUnavailable}
			case 2:
				// First ExecuteStream call, attempt 1: returns pre-output 503 stream chunk -> triggers outer bootstrap retry.
				ch := make(chan coreexecutor.StreamChunk, 1)
				ch <- coreexecutor.StreamChunk{Err: &coreauth.Error{Code: "stream_503", Message: "pre-output busy", Retryable: true, HTTPStatus: http.StatusServiceUnavailable}}
				close(ch)
				return &coreexecutor.StreamResult{Chunks: ch}, nil
			case 3:
				// Second ExecuteStream call (bootstrap retry 1) MUST reset attempt back to 0 so RequestRetry=1 applies again.
				return nil, &coreauth.Error{Code: "upstream_503", Message: "busy again", Retryable: true, HTTPStatus: http.StatusServiceUnavailable}
			default:
				ch := make(chan coreexecutor.StreamChunk, 1)
				ch <- coreexecutor.StreamChunk{Payload: []byte(`data: {"type":"response.completed"}`)}
				close(ch)
				return &coreexecutor.StreamResult{Chunks: ch}, nil
			}
		},
	}

	disableCooling := true
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(executor)
	manager.SetRetryConfig(1, 0, 0)
	manager.SetConfigSnapshot(&sdkconfig.Config{
		DisableCooling: disableCooling,
		RequestRetry:   1,
	})
	auth := &coreauth.Auth{
		ID:       "codex-bootstrap-compat",
		Provider: "codex",
		Status:   coreauth.StatusActive,
	}
	if _, errReg := manager.Register(context.Background(), auth); errReg != nil {
		t.Fatalf("Register: %v", errReg)
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, "codex", []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(auth.ID)
	})

	cfg := &sdkconfig.SDKConfig{
		Streaming: sdkconfig.StreamingConfig{BootstrapRetries: 1},
	}
	handler := NewBaseAPIHandlers(cfg, manager)
	stream, errMsg := handler.ExecuteModelStream(context.Background(), ModelExecutionRequest{
		EntryProtocol: "openai",
		ExitProtocol:  "openai",
		Model:         model,
		Stream:        true,
		Body:          []byte(`{"model":"bootstrap-compat-model","stream":true,"messages":[{"role":"user","content":"hi"}]}`),
	})
	if errMsg != nil {
		t.Fatalf("ExecuteModelStream error = %+v", errMsg)
	}
	var got []string
	for chunk := range stream.Chunks {
		if chunk.Err != nil {
			t.Fatalf("stream chunk.Err = %+v", chunk.Err)
		}
		got = append(got, string(chunk.Payload))
	}
	if calls.Load() != 4 {
		t.Fatalf("executor calls = %d, want 4 (2 internal attempts per ExecuteStream call)", calls.Load())
	}
	if len(got) != 1 || !strings.Contains(got[0], "response.completed") {
		t.Fatalf("chunks = %v, want response.completed", got)
	}
}

func TestMixedProviderStreamBootstrapRetriesDoNotShareNonCodexAttemptCount(t *testing.T) {
	model := "mixed-bootstrap-compat-model"
	var claudeCalls atomic.Int32
	claudeExec := &modelExecutionCaptureExecutor{
		provider: "claude",
		stream: func(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (*coreexecutor.StreamResult, error) {
			switch claudeCalls.Add(1) {
			case 1:
				return nil, &coreauth.Error{Code: "upstream_503", Message: "busy", Retryable: true, HTTPStatus: http.StatusServiceUnavailable}
			case 2:
				ch := make(chan coreexecutor.StreamChunk, 1)
				ch <- coreexecutor.StreamChunk{Err: &coreauth.Error{Code: "stream_503", Message: "pre-output busy", Retryable: true, HTTPStatus: http.StatusServiceUnavailable}}
				close(ch)
				return &coreexecutor.StreamResult{Chunks: ch}, nil
			case 3:
				return nil, &coreauth.Error{Code: "upstream_503", Message: "busy again", Retryable: true, HTTPStatus: http.StatusServiceUnavailable}
			default:
				ch := make(chan coreexecutor.StreamChunk, 1)
				ch <- coreexecutor.StreamChunk{Payload: []byte(`data: {"type":"response.completed"}`)}
				close(ch)
				return &coreexecutor.StreamResult{Chunks: ch}, nil
			}
		},
	}
	var codexCalls atomic.Int32
	codexExec := &modelExecutionCaptureExecutor{
		provider: "codex",
		stream: func(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (*coreexecutor.StreamResult, error) {
			codexCalls.Add(1)
			return nil, &coreauth.Error{Code: "unexpected_codex", Message: "unexpected codex execution", HTTPStatus: http.StatusInternalServerError}
		},
	}

	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(claudeExec)
	manager.RegisterExecutor(codexExec)
	manager.SetRetryConfig(1, 0, 0)
	manager.SetConfigSnapshot(&sdkconfig.Config{
		DisableCooling: true,
		RequestRetry:   1,
	})
	manager.SetPluginScheduler(&nestedContinuityTestScheduler{})

	claudeAuth := &coreauth.Auth{
		ID:       "claude-mixed-compat",
		Provider: "claude",
		Status:   coreauth.StatusActive,
	}
	codexAuth := &coreauth.Auth{
		ID:       "codex-mixed-compat",
		Provider: "codex",
		Status:   coreauth.StatusDisabled,
		Disabled: true,
	}
	for _, a := range []*coreauth.Auth{claudeAuth, codexAuth} {
		if _, errReg := manager.Register(context.Background(), a); errReg != nil {
			t.Fatalf("Register %s: %v", a.ID, errReg)
		}
		registry.GetGlobalRegistry().RegisterClient(a.ID, a.Provider, []*registry.ModelInfo{{ID: model}})
		id := a.ID
		t.Cleanup(func() {
			registry.GetGlobalRegistry().UnregisterClient(id)
		})
	}

	cfg := &sdkconfig.SDKConfig{
		Streaming: sdkconfig.StreamingConfig{BootstrapRetries: 1},
	}
	handler := NewBaseAPIHandlers(cfg, manager)
	stream, errMsg := handler.ExecuteModelStream(context.Background(), ModelExecutionRequest{
		EntryProtocol: "openai",
		ExitProtocol:  "openai",
		Model:         model,
		Stream:        true,
		Body:          []byte(`{"model":"mixed-bootstrap-compat-model","stream":true,"messages":[{"role":"user","content":"hi"}]}`),
	})
	if errMsg != nil {
		t.Fatalf("ExecuteModelStream error = %+v", errMsg)
	}
	var got []string
	for chunk := range stream.Chunks {
		if chunk.Err != nil {
			t.Fatalf("stream chunk.Err = %+v", chunk.Err)
		}
		got = append(got, string(chunk.Payload))
	}
	if claudeCalls.Load() != 4 || codexCalls.Load() != 0 {
		t.Fatalf("claudeCalls=%d codexCalls=%d, want 4 and 0", claudeCalls.Load(), codexCalls.Load())
	}
	if len(got) != 1 || !strings.Contains(got[0], "response.completed") {
		t.Fatalf("chunks = %v, want response.completed", got)
	}
}

func TestExecuteGeminiActionWithAuthManagerCarriesActionInRequestMetadata(t *testing.T) {
	const model = "gemini-embedding-001"
	for _, action := range []string{"embedContent", "batchEmbedContents"} {
		t.Run(action, func(t *testing.T) {
			executor := &modelExecutionCaptureExecutor{
				provider: "gemini",
				execute: func(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
					return coreexecutor.Response{Payload: []byte(`{"embedding":{"values":[1]}}`)}, nil
				},
			}
			handler := newModelExecutionHandler(t, model, executor, &sdkconfig.SDKConfig{})

			body, _, errMsg := handler.ExecuteGeminiActionWithAuthManager(context.Background(), "gemini", model, action, []byte(`{"content":{"parts":[{"text":"hi"}]}}`), "")
			if errMsg != nil {
				t.Fatalf("ExecuteGeminiActionWithAuthManager() error = %+v", errMsg)
			}
			if string(body) != `{"embedding":{"values":[1]}}` {
				t.Fatalf("body = %q, want native embedding response", body)
			}

			gotReq, gotOpts := executor.captured()
			if got, _ := gotReq.Metadata[coreexecutor.RequestActionMetadataKey].(string); got != action {
				t.Fatalf("req.Metadata[action] = %#v, want %q", gotReq.Metadata[coreexecutor.RequestActionMetadataKey], action)
			}
			if got, _ := gotOpts.Metadata[coreexecutor.RequestActionMetadataKey].(string); got != action {
				t.Fatalf("opts.Metadata[action] = %#v, want %q", gotOpts.Metadata[coreexecutor.RequestActionMetadataKey], action)
			}
		})
	}
}

// TestExecuteGeminiActionRejectsNonGeminiProvider guards native payload routing: a native
// embedding or Decisions action routed to a built-in provider that lacks native dispatch
// (for example an OpenAI-compatible endpoint) must be rejected before chat translation,
// otherwise the upstream would receive an empty /chat/completions request.
func TestExecuteGeminiActionRejectsNonGeminiProvider(t *testing.T) {
	const model = "gemini-embedding-001"
	for _, tc := range []struct {
		name     string
		provider string
		action   string
	}{
		{name: "embedContent to claude", provider: "claude", action: helps.GeminiEmbedContentAction},
		{name: "batchEmbedContents to codex", provider: "codex", action: helps.GeminiBatchEmbedContentsAction},
		{name: "decisions to claude", provider: "claude", action: helps.GeminiDecisionsAction},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			executor := &modelExecutionCaptureExecutor{
				provider:                tc.provider,
				nativeActionUnsupported: true,
				execute: func(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
					called = true
					return coreexecutor.Response{}, nil
				},
			}
			handler := newModelExecutionHandler(t, model, executor, &sdkconfig.SDKConfig{})
			_, _, errMsg := handler.ExecuteGeminiActionWithAuthManager(t.Context(), "gemini", model, tc.action, []byte(`{"content":{"parts":[{"text":"hi"}]}}`), "")
			if errMsg == nil {
				t.Fatal("ExecuteGeminiActionWithAuthManager() error = nil, want non-Gemini provider rejected")
			}
			if errMsg.StatusCode != http.StatusBadRequest {
				t.Fatalf("status = %d, want %d; error=%v", errMsg.StatusCode, http.StatusBadRequest, errMsg.Error)
			}
			if called {
				t.Fatal("executor executed, want non-Gemini provider rejected before dispatch")
			}
		})
	}
}

// TestExecuteGeminiActionAllowsNativeCapablePluginProvider guards the capability-based
// provider filter: a credential-backed plugin executor that declares Gemini input and
// output formats must pass native action routing, while chat-only executors stay rejected.
func TestExecuteGeminiActionAllowsNativeCapablePluginProvider(t *testing.T) {
	const provider = "plugin-native-embed"
	const model = "gemini-embedding-001"
	called := false
	executor := &modelExecutionCaptureExecutor{
		provider: provider,
		execute: func(_ context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
			called = true
			return coreexecutor.Response{Payload: []byte(`{"embedding":{"values":[1]}}`)}, nil
		},
	}
	handler := newModelExecutionHandler(t, model, executor, &sdkconfig.SDKConfig{})
	body, _, errMsg := handler.ExecuteGeminiActionWithAuthManager(t.Context(), "gemini", model, helps.GeminiEmbedContentAction, []byte(`{"model":"models/gemini-embedding-001","content":{"parts":[{"text":"hi"}]}}`), "")
	if errMsg != nil {
		t.Fatalf("ExecuteGeminiActionWithAuthManager() error = %+v, want native-capable plugin provider to pass", errMsg)
	}
	if string(body) != `{"embedding":{"values":[1]}}` {
		t.Fatalf("body = %q, want native embedding response", body)
	}
	if !called {
		t.Fatal("executor was not called")
	}
}

func TestFilterExecutionProvidersForGeminiActionRequiresCapability(t *testing.T) {
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(&modelExecutionCaptureExecutor{provider: "gemini", execute: func(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
		return coreexecutor.Response{}, nil
	}})
	manager.RegisterExecutor(&modelExecutionCaptureExecutor{provider: "gemini-vertex", nativeActionUnsupported: true})
	manager.RegisterExecutor(&modelExecutionCaptureExecutor{provider: "claude", nativeActionUnsupported: true})
	manager.RegisterExecutor(&modelExecutionCaptureExecutor{provider: "plugin-gemini", execute: func(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
		return coreexecutor.Response{}, nil
	}})
	for _, tc := range []struct {
		name      string
		providers []string
		want      []string
		wantErr   bool
	}{
		{name: "gemini allowed", providers: []string{"gemini"}, want: []string{"gemini"}},
		{name: "home allowed", providers: []string{"home"}, want: []string{"home"}},
		{name: "plugin allowed", providers: []string{"plugin-gemini"}, want: []string{"plugin-gemini"}},
		{name: "mixed keeps capable", providers: []string{"claude", "gemini"}, want: []string{"gemini"}},
		{name: "vertex rejected", providers: []string{"gemini-vertex"}, wantErr: true},
		{name: "chat only rejected", providers: []string{"claude"}, wantErr: true},
		{name: "empty action passes", providers: []string{"claude"}, want: []string{"claude"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			action := helps.GeminiEmbedContentAction
			if tc.name == "empty action passes" {
				action = ""
			}
			got, errMsg := filterExecutionProvidersForGeminiAction(action, tc.providers, manager)
			if tc.wantErr {
				if errMsg == nil || errMsg.StatusCode != http.StatusBadRequest {
					t.Fatalf("filterExecutionProvidersForGeminiAction() error = %+v, want 400", errMsg)
				}
				return
			}
			if errMsg != nil {
				t.Fatalf("filterExecutionProvidersForGeminiAction() error = %+v", errMsg)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("providers = %v, want %v", got, tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Fatalf("providers = %v, want %v", got, tc.want)
				}
			}
		})
	}
}

func TestExecuteGeminiActionForcedNonGeminiProviderIsRejected(t *testing.T) {
	const model = "gemini-embedding-001"
	called := false
	executor := &modelExecutionCaptureExecutor{
		provider: "gemini",
		execute: func(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
			called = true
			return coreexecutor.Response{}, nil
		},
	}
	handler := newModelExecutionHandler(t, model, executor, &sdkconfig.SDKConfig{})
	resp, errMsg := handler.ExecuteProtocolWithAuthManager(t.Context(), ProtocolExecutionRequest{
		EntryProtocol:  "gemini",
		ExitProtocol:   "gemini",
		ForcedProvider: "openai-compatible-other",
		Model:          model,
		Body:           []byte(`{"content":{"parts":[{"text":"hi"}]}}`),
		Action:         helps.GeminiEmbedContentAction,
	})
	if errMsg == nil || errMsg.StatusCode != http.StatusBadRequest {
		t.Fatalf("ExecuteProtocolWithAuthManager() = (%+v, %+v), want 400 for forced non-Gemini provider", resp, errMsg)
	}
	if called {
		t.Fatal("executor executed, want forced non-Gemini provider rejected before dispatch")
	}
}

func TestExecuteWithAuthManagerLeavesRequestMetadataWithoutAction(t *testing.T) {
	const model = "model-execution-no-action-model"
	executor := &modelExecutionCaptureExecutor{provider: "gemini"}
	handler := newModelExecutionHandler(t, model, executor, &sdkconfig.SDKConfig{})

	if _, _, errMsg := handler.ExecuteWithAuthManager(context.Background(), "gemini", model, []byte(`{"contents":[]}`), ""); errMsg != nil {
		t.Fatalf("ExecuteWithAuthManager() error = %+v", errMsg)
	}
	gotReq, gotOpts := executor.captured()
	if _, ok := gotReq.Metadata[coreexecutor.RequestActionMetadataKey]; ok {
		t.Fatalf("req.Metadata[action] = %#v, want absent", gotReq.Metadata[coreexecutor.RequestActionMetadataKey])
	}
	if _, ok := gotOpts.Metadata[coreexecutor.RequestActionMetadataKey]; ok {
		t.Fatalf("opts.Metadata[action] = %#v, want absent", gotOpts.Metadata[coreexecutor.RequestActionMetadataKey])
	}
}

func TestReapplyRequestActionMetadataRestoresDroppedAction(t *testing.T) {
	rebuilt := coreexecutor.Request{Model: "gemini-embedding-001"}
	got := reapplyRequestActionMetadata(rebuilt, "embedContent")
	if v, _ := got.Metadata[coreexecutor.RequestActionMetadataKey].(string); v != "embedContent" {
		t.Fatalf("restored action = %#v, want embedContent", got.Metadata[coreexecutor.RequestActionMetadataKey])
	}

	preserved := coreexecutor.Request{Metadata: map[string]any{"keep": "yes"}}
	merged := reapplyRequestActionMetadata(preserved, "batchEmbedContents")
	if merged.Metadata["keep"] != "yes" {
		t.Fatalf("existing metadata dropped: %#v", merged.Metadata)
	}
	if v, _ := merged.Metadata[coreexecutor.RequestActionMetadataKey].(string); v != "batchEmbedContents" {
		t.Fatalf("merged action = %#v", merged.Metadata[coreexecutor.RequestActionMetadataKey])
	}

	untouched := reapplyRequestActionMetadata(coreexecutor.Request{}, "")
	if untouched.Metadata != nil {
		t.Fatalf("empty action must not add metadata, got %#v", untouched.Metadata)
	}
}

func TestReceiveInitialModelExecutionChunkReturnsErrorOnContextCancellation(t *testing.T) {
	t.Run("canceled_while_waiting", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		dataChan := make(chan []byte)
		errChan := make(chan *interfaces.ErrorMessage)
		done := make(chan struct{})
		var (
			pending []ModelExecutionChunk
			errMsg  *interfaces.ErrorMessage
		)
		go func() {
			defer close(done)
			pending, _, _, errMsg = receiveInitialModelExecutionChunk(ctx, dataChan, errChan)
		}()
		cancel()
		timer := time.NewTimer(time.Second)
		defer timer.Stop()
		select {
		case <-done:
		case <-timer.C:
			t.Fatal("receiveInitialModelExecutionChunk did not return after cancel")
		}
		if len(pending) != 0 {
			t.Fatalf("pending = %+v, want empty", pending)
		}
		if errMsg == nil {
			t.Fatal("errMsg = nil, want 499 cancellation error")
		}
		if errMsg.StatusCode != clienterror.StatusClientClosedRequest {
			t.Fatalf("StatusCode = %d, want %d", errMsg.StatusCode, clienterror.StatusClientClosedRequest)
		}
		if !errors.Is(errMsg.Error, context.Canceled) {
			t.Fatalf("Error = %v, want context.Canceled", errMsg.Error)
		}
	})

	t.Run("deadline_exceeded_while_waiting", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		dataChan := make(chan []byte)
		errChan := make(chan *interfaces.ErrorMessage)
		pending, _, _, errMsg := receiveInitialModelExecutionChunk(ctx, dataChan, errChan)
		if len(pending) != 0 {
			t.Fatalf("pending = %+v, want empty", pending)
		}
		if errMsg == nil {
			t.Fatal("errMsg = nil, want 504 deadline exceeded error")
		}
		if errMsg.StatusCode != http.StatusGatewayTimeout {
			t.Fatalf("StatusCode = %d, want %d", errMsg.StatusCode, http.StatusGatewayTimeout)
		}
		if !errors.Is(errMsg.Error, context.DeadlineExceeded) {
			t.Fatalf("Error = %v, want context.DeadlineExceeded", errMsg.Error)
		}
	})

	t.Run("channels_closed_alongside_cancellation", func(t *testing.T) {
		for round := range 200 {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			dataChan := make(chan []byte)
			errChan := make(chan *interfaces.ErrorMessage)
			close(dataChan)
			close(errChan)
			pending, _, _, errMsg := receiveInitialModelExecutionChunk(ctx, dataChan, errChan)
			if len(pending) != 0 {
				t.Fatalf("round %d: pending = %+v, want empty", round, pending)
			}
			if errMsg == nil {
				t.Fatalf("round %d: errMsg = nil, want 499 cancellation error", round)
			}
			if errMsg.StatusCode != clienterror.StatusClientClosedRequest || !errors.Is(errMsg.Error, context.Canceled) {
				t.Fatalf("round %d: errMsg = %+v, want 499/context.Canceled", round, errMsg)
			}
		}
	})

	t.Run("already_canceled_with_ready_payload", func(t *testing.T) {
		for round := range 200 {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			dataChan := make(chan []byte, 1)
			dataChan <- []byte("data: {\"ok\":true}\n\n")
			errChan := make(chan *interfaces.ErrorMessage)
			pending, _, _, errMsg := receiveInitialModelExecutionChunk(ctx, dataChan, errChan)
			if len(pending) != 0 {
				t.Fatalf("round %d: pending = %+v, want empty", round, pending)
			}
			if errMsg == nil || errMsg.StatusCode != clienterror.StatusClientClosedRequest || !errors.Is(errMsg.Error, context.Canceled) {
				t.Fatalf("round %d: errMsg = %+v, want 499/context.Canceled", round, errMsg)
			}
		}
	})

	t.Run("canceled_with_pending_upstream_error_prefers_cancellation", func(t *testing.T) {
		for round := range 200 {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			dataChan := make(chan []byte)
			errChan := make(chan *interfaces.ErrorMessage, 1)
			errChan <- &interfaces.ErrorMessage{StatusCode: http.StatusBadGateway, Error: errors.New("upstream 502")}
			close(errChan)
			pending, _, _, errMsg := receiveInitialModelExecutionChunk(ctx, dataChan, errChan)
			if len(pending) != 0 {
				t.Fatalf("round %d: pending = %+v, want empty", round, pending)
			}
			if errMsg == nil || errMsg.StatusCode != clienterror.StatusClientClosedRequest || !errors.Is(errMsg.Error, context.Canceled) {
				t.Fatalf("round %d: errMsg = %+v, want 499/context.Canceled", round, errMsg)
			}
		}
	})

	t.Run("clean_empty_stream_without_cancellation", func(t *testing.T) {
		dataChan := make(chan []byte)
		errChan := make(chan *interfaces.ErrorMessage)
		close(dataChan)
		close(errChan)
		pending, _, _, errMsg := receiveInitialModelExecutionChunk(context.Background(), dataChan, errChan)
		if len(pending) != 0 || errMsg != nil {
			t.Fatalf("got pending=%+v errMsg=%+v, want empty/nil", pending, errMsg)
		}
	})
}

func TestExecuteModelStreamCanceledBeforeFirstChunkReturns499AndExitsProducer(t *testing.T) {
	t.Run("plugin_executor_stream", func(t *testing.T) {
		model := "model-execution-plugin-stream-cancel-499-model"
		started := make(chan struct{})
		producerExited := make(chan struct{})
		host := &handlerDirectExecutorRouteHost{}
		host.hasRouters = true
		host.route = func(context.Context, pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, bool) {
			return pluginapi.ModelRouteResponse{Handled: true, TargetKind: pluginapi.ModelRouteTargetExecutor, Target: "cancel-stream-plugin"}, true
		}
		host.stream = func(ctx context.Context, _ string, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
			chunks := make(chan coreexecutor.StreamChunk)
			go func() {
				defer close(producerExited)
				defer close(chunks)
				close(started)
				<-ctx.Done()
			}()
			return &coreexecutor.StreamResult{Chunks: chunks}, nil
		}
		handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil)
		handler.SetModelRouterHost(host)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		go func() {
			<-started
			cancel()
		}()

		stream, errMsg := handler.ExecuteModelStream(ctx, ModelExecutionRequest{
			EntryProtocol: "openai",
			ExitProtocol:  "openai",
			Model:         model,
			Stream:        true,
			Body:          []byte(fmt.Sprintf(`{"model":%q,"stream":true}`, model)),
		})
		if errMsg == nil {
			t.Fatal("ExecuteModelStream() error = nil, want 499 cancellation error")
		}
		if errMsg.StatusCode != clienterror.StatusClientClosedRequest {
			t.Fatalf("StatusCode = %d, want %d", errMsg.StatusCode, clienterror.StatusClientClosedRequest)
		}
		if !errors.Is(errMsg.Error, context.Canceled) {
			t.Fatalf("Error = %v, want context.Canceled", errMsg.Error)
		}
		if stream.Chunks != nil {
			t.Fatal("stream.Chunks != nil on canceled startup")
		}
		timer := time.NewTimer(time.Second)
		defer timer.Stop()
		select {
		case <-producerExited:
		case <-timer.C:
			t.Fatal("plugin stream producer goroutine did not exit after cancellation")
		}
	})

	t.Run("auth_manager_stream_canceled_after_bootstrap", func(t *testing.T) {
		model := "model-execution-auth-stream-cancel-499-model"
		droppedFirst := make(chan struct{})
		producerExited := make(chan struct{})
		executor := &modelExecutionCaptureExecutor{
			stream: func(ctx context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
				chunks := make(chan coreexecutor.StreamChunk, 1)
				chunks <- coreexecutor.StreamChunk{Payload: []byte("data: {\"ignored\":true}\n\n")}
				go func() {
					defer close(producerExited)
					defer close(chunks)
					<-ctx.Done()
				}()
				return &coreexecutor.StreamResult{Chunks: chunks}, nil
			},
		}
		handler := newModelExecutionHandler(t, model, executor, &sdkconfig.SDKConfig{})
		handler.SetPluginHost(&handlerInterceptorTestHost{
			interceptStreamChunk: func(_ context.Context, req pluginapi.StreamChunkInterceptRequest) pluginapi.StreamChunkInterceptResponse {
				if req.ChunkIndex == 0 {
					close(droppedFirst)
					return pluginapi.StreamChunkInterceptResponse{DropChunk: true}
				}
				return pluginapi.StreamChunkInterceptResponse{}
			},
		})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		go func() {
			<-droppedFirst
			cancel()
		}()

		stream, errMsg := handler.ExecuteModelStream(ctx, ModelExecutionRequest{
			EntryProtocol: "openai",
			ExitProtocol:  "openai",
			Model:         model,
			Stream:        true,
			Body:          []byte(fmt.Sprintf(`{"model":%q,"stream":true}`, model)),
		})
		if errMsg == nil {
			t.Fatal("ExecuteModelStream() error = nil, want 499 cancellation error")
		}
		if errMsg.StatusCode != clienterror.StatusClientClosedRequest {
			t.Fatalf("StatusCode = %d, want %d", errMsg.StatusCode, clienterror.StatusClientClosedRequest)
		}
		if !errors.Is(errMsg.Error, context.Canceled) {
			t.Fatalf("Error = %v, want context.Canceled", errMsg.Error)
		}
		if stream.Chunks != nil {
			t.Fatal("stream.Chunks != nil on canceled startup")
		}
		timer := time.NewTimer(time.Second)
		defer timer.Stop()
		select {
		case <-producerExited:
		case <-timer.C:
			t.Fatal("auth manager stream producer goroutine did not exit after cancellation")
		}
	})
}

func TestExecuteModelStreamStartupErrorExitsPluginProducer(t *testing.T) {
	model := "model-execution-plugin-startup-err-model"
	producerExited := make(chan struct{})
	host := &handlerDirectExecutorRouteHost{}
	host.hasRouters = true
	host.route = func(context.Context, pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, bool) {
		return pluginapi.ModelRouteResponse{Handled: true, TargetKind: pluginapi.ModelRouteTargetExecutor, Target: "err-stream-plugin"}, true
	}
	host.stream = func(_ context.Context, _ string, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
		chunks := make(chan coreexecutor.StreamChunk)
		go func() {
			defer close(producerExited)
			defer close(chunks)
			chunks <- coreexecutor.StreamChunk{Err: errors.New("plugin stream startup failed")}
		}()
		return &coreexecutor.StreamResult{Chunks: chunks}, nil
	}
	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil)
	handler.SetModelRouterHost(host)

	stream, errMsg := handler.ExecuteModelStream(context.Background(), ModelExecutionRequest{
		EntryProtocol: "openai",
		ExitProtocol:  "openai",
		Model:         model,
		Stream:        true,
		Body:          []byte(fmt.Sprintf(`{"model":%q,"stream":true}`, model)),
	})
	if errMsg == nil || errMsg.Error == nil || !strings.Contains(errMsg.Error.Error(), "plugin stream startup failed") {
		t.Fatalf("ExecuteModelStream() error = %+v, want plugin stream startup failed", errMsg)
	}
	if stream.Chunks != nil {
		t.Fatal("stream.Chunks != nil on startup error")
	}
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case <-producerExited:
	case <-timer.C:
		t.Fatal("plugin stream producer goroutine did not exit after startup error")
	}
}
