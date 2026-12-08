package gemini

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestParseInteractionsRequestTarget(t *testing.T) {
	tests := []struct {
		name      string
		body      string
		wantModel string
		wantAgent string
		wantErr   bool
	}{
		{name: "model", body: `{"model":"gemini-3.5-flash","input":"hi"}`, wantModel: "gemini-3.5-flash"},
		{name: "model resource name", body: `{"model":"models/gemini-3.5-flash","input":"hi"}`, wantModel: "models/gemini-3.5-flash"},
		{name: "agent", body: `{"agent":"agents/test-agent","input":"hi"}`, wantAgent: "agents/test-agent"},
		{name: "missing", body: `{"input":"hi"}`, wantErr: true},
		{name: "both", body: `{"model":"gemini-3.5-flash","agent":"agents/test-agent","input":"hi"}`, wantErr: true},
		{name: "stream string", body: `{"model":"gemini-3.5-flash","stream":"true","input":"hi"}`, wantErr: true},
		{name: "stream true", body: `{"model":"gemini-3.5-flash","stream":true,"input":"hi"}`, wantModel: "gemini-3.5-flash"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			target, errParse := parseInteractionsRequestTarget([]byte(tt.body))
			if tt.wantErr {
				if errParse == nil {
					t.Fatal("parseInteractionsRequestTarget() error = nil, want error")
				}
				return
			}
			if errParse != nil {
				t.Fatalf("parseInteractionsRequestTarget() error = %v", errParse)
			}
			if target.Model != tt.wantModel || target.Agent != tt.wantAgent {
				t.Fatalf("target = %#v, want model %q agent %q", target, tt.wantModel, tt.wantAgent)
			}
		})
	}
}

func TestPrepareInteractionsExecutionTargetNormalizesModelResourceName(t *testing.T) {
	target, errParse := parseInteractionsRequestTarget([]byte(`{"model":"models/gemini-3.5-flash","input":"hi"}`))
	if errParse != nil {
		t.Fatalf("parseInteractionsRequestTarget() error = %v", errParse)
	}
	model, body := prepareInteractionsExecutionTarget([]byte(`{"model":"models/gemini-3.5-flash","input":"hi"}`), target)
	if model != "gemini-3.5-flash" {
		t.Fatalf("model = %q, want gemini-3.5-flash", model)
	}
	if got := ojson.GetBytesNoCopy(body, "model").String(); got != "gemini-3.5-flash" {
		t.Fatalf("body model = %q, want gemini-3.5-flash. Body: %s", got, string(body))
	}
}

func TestPrepareInteractionsExecutionTargetPreservesBareModel(t *testing.T) {
	target, errParse := parseInteractionsRequestTarget([]byte(`{"model":"gemini-3.5-flash","input":"hi"}`))
	if errParse != nil {
		t.Fatalf("parseInteractionsRequestTarget() error = %v", errParse)
	}
	model, body := prepareInteractionsExecutionTarget([]byte(`{"model":"gemini-3.5-flash","input":"hi"}`), target)
	if model != "gemini-3.5-flash" {
		t.Fatalf("model = %q, want gemini-3.5-flash", model)
	}
	if got := ojson.GetBytesNoCopy(body, "model").String(); got != "gemini-3.5-flash" {
		t.Fatalf("body model = %q, want gemini-3.5-flash. Body: %s", got, string(body))
	}
}

func TestBuildInteractionsExecutionRequestUsesAgentAuthSelectionModel(t *testing.T) {
	target, errParse := parseInteractionsRequestTarget([]byte(`{"agent":"agents/test-agent","input":"hi"}`))
	if errParse != nil {
		t.Fatalf("parseInteractionsRequestTarget() error = %v", errParse)
	}
	req := buildInteractionsExecutionRequest(target, "agents/test-agent", []byte(`{"agent":"agents/test-agent","input":"hi"}`), "")
	if req.ForcedProvider != "gemini-interactions" {
		t.Fatalf("ForcedProvider = %q, want gemini-interactions", req.ForcedProvider)
	}
	if req.AuthSelectionModel != interactionsAgentAuthSelectionModel {
		t.Fatalf("AuthSelectionModel = %q, want %q", req.AuthSelectionModel, interactionsAgentAuthSelectionModel)
	}
	if req.Model != "agents/test-agent" {
		t.Fatalf("Model = %q, want agents/test-agent", req.Model)
	}
	if got := ojson.GetBytesNoCopy(req.Body, "agent").String(); got != "agents/test-agent" {
		t.Fatalf("body agent = %q, want agents/test-agent", got)
	}
}

func TestInteractionsRejectsInvalidJSON(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v1beta/interactions", strings.NewReader(`{`))
	h := NewGeminiAPIHandler(&handlers.BaseAPIHandler{})

	h.Interactions(ctx)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d; body=%s", rec.Code, http.StatusBadRequest, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "invalid_request_error") {
		t.Fatalf("body = %s, want invalid_request_error", rec.Body.String())
	}
}

func TestInteractionsRejectsMissingModelAndAgent(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v1beta/interactions", strings.NewReader(`{"input":"hi"}`))
	h := NewGeminiAPIHandler(&handlers.BaseAPIHandler{})

	h.Interactions(ctx)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d; body=%s", rec.Code, http.StatusBadRequest, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "exactly one of model or agent") {
		t.Fatalf("body = %s, want model/agent validation error", rec.Body.String())
	}
}

func TestInteractionsRejectsBothModelAndAgent(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v1beta/interactions", strings.NewReader(`{"model":"gemini-3.5-flash","agent":"agents/test-agent","input":"hi"}`))
	h := NewGeminiAPIHandler(&handlers.BaseAPIHandler{})

	h.Interactions(ctx)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d; body=%s", rec.Code, http.StatusBadRequest, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "exactly one of model or agent") {
		t.Fatalf("body = %s, want model/agent validation error", rec.Body.String())
	}
}

func TestInteractionsRejectsNonBooleanStream(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v1beta/interactions", strings.NewReader(`{"model":"gemini-3.5-flash","stream":"true","input":"hi"}`))
	h := NewGeminiAPIHandler(&handlers.BaseAPIHandler{})

	h.Interactions(ctx)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d; body=%s", rec.Code, http.StatusBadRequest, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "invalid_request_error") {
		t.Fatalf("body = %s, want invalid_request_error", rec.Body.String())
	}
}

func TestInteractionsAgentUsesNativeInteractionsEndpoint(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var gotPath string
	var upstreamBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			http.Error(w, errRead.Error(), http.StatusBadRequest)
			return
		}
		upstreamBody = body
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"interaction_1","object":"interaction","status":"completed","steps":[{"type":"model_output","content":[{"text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`))
	}))
	defer server.Close()

	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(executor.NewGeminiInteractionsExecutor(&config.Config{RequestRetry: 1}))
	auth := &coreauth.Auth{
		ID:       "interactions-agent-native-auth",
		Provider: "gemini-interactions",
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			"api_key":  "test-key",
			"base_url": server.URL,
		},
		Metadata: map[string]any{"email": "interactions-agent@example.com"},
	}
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("manager.Register(): %v", errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: interactionsAgentAuthSelectionModel}})
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(auth.ID)
	})

	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v1beta/interactions", strings.NewReader(`{"agent":"agents/test-agent","input":"hi"}`))
	h := NewGeminiAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager))

	h.Interactions(ctx)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body=%s", rec.Code, http.StatusOK, rec.Body.String())
	}
	if gotPath != "/v1beta/interactions" {
		t.Fatalf("path = %q, want /v1beta/interactions", gotPath)
	}
	if got := ojson.GetBytesNoCopy(upstreamBody, "agent").String(); got != "agents/test-agent" {
		t.Fatalf("upstream agent = %q, want agents/test-agent. Body: %s", got, string(upstreamBody))
	}
	if got := ojson.GetBytesNoCopy(rec.Body.Bytes(), "id").String(); got != "interaction_1" {
		t.Fatalf("response id = %q, want interaction_1. Body: %s", got, rec.Body.String())
	}
}

func TestInteractionsAntigravityModelUsesTranslatorBridge(t *testing.T) {
	gin.SetMode(gin.TestMode)
	model := "interactions-antigravity-bridge-model"
	var upstreamBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1internal:generateContent" {
			http.Error(w, "unexpected path: "+r.URL.Path, http.StatusNotFound)
			return
		}
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			http.Error(w, errRead.Error(), http.StatusBadRequest)
			return
		}
		upstreamBody = body
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"response":{"responseId":"resp_1","candidates":[{"content":{"role":"model","parts":[{"text":"translated-ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":2,"totalTokenCount":3}}}`))
	}))
	defer server.Close()

	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(executor.NewAntigravityExecutor(&config.Config{RequestRetry: 1}))
	auth := &coreauth.Auth{
		ID:       "interactions-antigravity-bridge-auth",
		Provider: "antigravity",
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			"base_url": server.URL,
		},
		Metadata: map[string]any{
			"access_token": "token",
			"project_id":   "project-1",
			"expired":      time.Now().Add(time.Hour).Format(time.RFC3339),
		},
	}
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("manager.Register(): %v", errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(auth.ID)
	})

	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v1beta/interactions", strings.NewReader(`{"model":"`+model+`","input":"hi","generation_config":{"top_p":0.8}}`))
	h := NewGeminiAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager))

	h.Interactions(ctx)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body=%s", rec.Code, http.StatusOK, rec.Body.String())
	}
	if ojson.GetBytesNoCopy(upstreamBody, "input").Exists() {
		t.Fatalf("upstream body still contains raw interactions input: %s", string(upstreamBody))
	}
	if got := ojson.GetBytesNoCopy(upstreamBody, "request.contents.0.parts.0.text").String(); got != "hi" {
		t.Fatalf("upstream request text = %q, want hi. Body: %s", got, string(upstreamBody))
	}
	if got := ojson.GetBytesNoCopy(upstreamBody, "request.generationConfig.topP").Float(); got != 0.8 {
		t.Fatalf("upstream topP = %v, want 0.8. Body: %s", got, string(upstreamBody))
	}
	if got := ojson.GetBytesNoCopy(rec.Body.Bytes(), "steps.0.content.0.text").String(); got != "translated-ok" {
		t.Fatalf("response text = %q, want translated-ok. Body: %s", got, rec.Body.String())
	}
	if ojson.GetBytesNoCopy(rec.Body.Bytes(), "response").Exists() {
		t.Fatalf("response still contains raw antigravity response wrapper: %s", rec.Body.String())
	}
}

func TestInteractionsVertexModelUsesNativeInteractionsEndpoint(t *testing.T) {
	gin.SetMode(gin.TestMode)
	model := "gemini-3.8-flash"
	var gotPath string
	var upstreamBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			http.Error(w, errRead.Error(), http.StatusBadRequest)
			return
		}
		upstreamBody = body
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"interaction_v1","object":"interaction","status":"completed","steps":[{"type":"model_output","content":[{"text":"vertex-ok"}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`))
	}))
	defer server.Close()

	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(executor.NewGeminiVertexExecutor(&config.Config{RequestRetry: 1}))
	auth := &coreauth.Auth{
		ID:       "interactions-vertex-auth",
		Provider: "vertex",
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			"api_key":      "test-vertex-key",
			"base_url":     server.URL,
			"interactions": "true",
		},
	}
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("manager.Register(): %v", errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(auth.ID)
	})

	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v1beta/interactions", strings.NewReader(`{"model":"`+model+`","input":"hi vertex"}`))
	h := NewGeminiAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager))

	h.Interactions(ctx)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body=%s", rec.Code, http.StatusOK, rec.Body.String())
	}
	if !strings.HasSuffix(gotPath, "interactions") {
		t.Fatalf("upstream path = %q, want path ending with interactions", gotPath)
	}
	if got := ojson.GetBytesNoCopy(upstreamBody, "input").String(); got != "hi vertex" {
		t.Fatalf("upstream input = %q, want hi vertex. Body: %s", got, string(upstreamBody))
	}
	if got := ojson.GetBytesNoCopy(rec.Body.Bytes(), "steps.0.content.0.text").String(); got != "vertex-ok" {
		t.Fatalf("response text = %q, want vertex-ok. Body: %s", got, rec.Body.String())
	}
}

func TestForwardInteractionsStreamWrapsBareJSONAsSSEData(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v1beta/interactions", strings.NewReader(`{}`))
	data := make(chan []byte, 1)
	errs := make(chan *interfaces.ErrorMessage)
	data <- []byte(`{"type":"interaction.completed"}`)
	close(data)
	close(errs)
	h := NewGeminiAPIHandler(&handlers.BaseAPIHandler{})

	h.forwardInteractionsStream(ctx, rec, func(error) {}, data, errs)

	if got := rec.Body.String(); got != "data: {\"type\":\"interaction.completed\"}\n\n" {
		t.Fatalf("body = %q, want SSE data frame", got)
	}
}

func TestInteractionsStreamSendKeepAliveBeforeFTWritesSSEErrorOnFailure(t *testing.T) {
	gin.SetMode(gin.TestMode)

	tickChan := make(chan time.Time)
	restore := handlers.SetStreamingKeepAliveTickerFactoryForTest(func(time.Duration) (<-chan time.Time, func()) {
		return tickChan, func() {}
	})
	defer restore()

	chunks := make(chan coreexecutor.StreamChunk, 1)
	exec := &preFTKeepAliveGeminiExecutor{chunks: chunks}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(exec)
	model := "pre-ft-keepalive-interactions-model"
	auth := &coreauth.Auth{ID: "pre-ft-keepalive-interactions-auth", Provider: exec.Identifier(), Status: coreauth.StatusActive}
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(auth.ID)
	})

	go func() {
		tickChan <- time.Unix(1, 0)
		tickChan <- time.Unix(2, 0)
		chunks <- coreexecutor.StreamChunk{Err: errors.New("interactions upstream failed after keepalive")}
		close(chunks)
	}()

	base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{
		Streaming: sdkconfig.StreamingConfig{
			KeepAliveSeconds:      10,
			SendKeepAliveBeforeFT: true,
		},
	}, manager)
	h := NewGeminiAPIHandler(base)
	router := gin.New()
	router.POST("/v1beta/interactions", h.Interactions)

	request := httptest.NewRequest(http.MethodPost, "/v1beta/interactions", strings.NewReader("{\"model\":\""+model+"\",\"input\":\"hi\",\"stream\":true}"))
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 after keepalive commits SSE; body=%q", recorder.Code, recorder.Body.String())
	}
	body := recorder.Body.String()
	if strings.Contains(body, ": keep-alive") {
		t.Fatalf("unexpected SSE keep-alive comment: %q", body)
	}
	if !strings.HasPrefix(body, "\n\n") {
		t.Fatalf("missing empty SSE keep-alive frame: %q", body)
	}
	if !strings.Contains(body, "event: error\ndata: ") || !strings.Contains(body, "interactions upstream failed after keepalive") {
		t.Fatalf("missing Interactions SSE JSON error event after keepalive: %q", body)
	}
}

type interactionsDropFirstChunkInterceptor struct {
	onDrop func()
}

func (h *interactionsDropFirstChunkInterceptor) InterceptRequestBeforeAuth(context.Context, pluginapi.RequestInterceptRequest) pluginapi.RequestInterceptResponse {
	return pluginapi.RequestInterceptResponse{}
}

func (h *interactionsDropFirstChunkInterceptor) InterceptRequestAfterAuth(context.Context, pluginapi.RequestInterceptRequest) pluginapi.RequestInterceptResponse {
	return pluginapi.RequestInterceptResponse{}
}

func (h *interactionsDropFirstChunkInterceptor) InterceptResponse(context.Context, pluginapi.ResponseInterceptRequest) pluginapi.ResponseInterceptResponse {
	return pluginapi.ResponseInterceptResponse{}
}

func (h *interactionsDropFirstChunkInterceptor) InterceptStreamChunk(_ context.Context, req pluginapi.StreamChunkInterceptRequest) pluginapi.StreamChunkInterceptResponse {
	if req.ChunkIndex == 0 {
		if h.onDrop != nil {
			h.onDrop()
		}
		return pluginapi.StreamChunkInterceptResponse{DropChunk: true}
	}
	return pluginapi.StreamChunkInterceptResponse{}
}

func TestInteractionsStreamCanceledBeforeFirstByteReturns499(t *testing.T) {
	gin.SetMode(gin.TestMode)

	droppedFirst := make(chan struct{})
	producerExited := make(chan struct{})
	exec := &interactionsLeakTestExecutor{
		id: "interactions-cancel-before-first-byte-executor",
		streamFunc: func(ctx context.Context) (*coreexecutor.StreamResult, error) {
			chunks := make(chan coreexecutor.StreamChunk, 1)
			chunks <- coreexecutor.StreamChunk{Payload: []byte(`{"type":"interaction.ignored"}`)}
			go func() {
				defer close(producerExited)
				defer close(chunks)
				<-ctx.Done()
			}()
			return &coreexecutor.StreamResult{Chunks: chunks}, nil
		},
	}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(exec)
	model := "interactions-cancel-before-first-byte-model"
	auth := &coreauth.Auth{ID: "interactions-cancel-before-first-byte-auth", Provider: exec.Identifier(), Status: coreauth.StatusActive}
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("manager.Register(): %v", errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(auth.ID)
	})

	base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager)
	base.SetPluginHost(&interactionsDropFirstChunkInterceptor{
		onDrop: func() {
			close(droppedFirst)
		},
	})
	h := NewGeminiAPIHandler(base)
	router := gin.New()
	router.POST("/v1beta/interactions", h.Interactions)

	reqCtx, reqCancel := context.WithCancel(context.Background())
	defer reqCancel()
	req := httptest.NewRequest(http.MethodPost, "/v1beta/interactions", strings.NewReader(`{"model":"`+model+`","input":"hi","stream":true}`)).WithContext(reqCtx)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	go func() {
		<-droppedFirst
		reqCancel()
	}()

	router.ServeHTTP(rec, req)

	if rec.Code != clienterror.StatusClientClosedRequest {
		t.Fatalf("status = %d, want %d; content-type=%q body=%q", rec.Code, clienterror.StatusClientClosedRequest, rec.Header().Get("Content-Type"), rec.Body.String())
	}
	if strings.Contains(rec.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatalf("unexpected SSE Content-Type on canceled startup: %q", rec.Header().Get("Content-Type"))
	}
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case <-producerExited:
	case <-timer.C:
		t.Fatal("stream producer goroutine did not exit after client cancellation")
	}
}

func TestInteractionsStreamSendKeepAliveBeforeFTCanceledAfterCommitDoesNotWriteErrorEvent(t *testing.T) {
	gin.SetMode(gin.TestMode)

	tickChan := make(chan time.Time)
	restore := handlers.SetStreamingKeepAliveTickerFactoryForTest(func(time.Duration) (<-chan time.Time, func()) {
		return tickChan, func() {}
	})
	defer restore()

	droppedFirst := make(chan struct{})
	producerExited := make(chan struct{})
	exec := &interactionsLeakTestExecutor{
		id: "interactions-keepalive-cancel-executor",
		streamFunc: func(ctx context.Context) (*coreexecutor.StreamResult, error) {
			chunks := make(chan coreexecutor.StreamChunk, 1)
			chunks <- coreexecutor.StreamChunk{Payload: []byte(`{"type":"interaction.ignored"}`)}
			go func() {
				defer close(producerExited)
				defer close(chunks)
				<-ctx.Done()
			}()
			return &coreexecutor.StreamResult{Chunks: chunks}, nil
		},
	}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(exec)
	model := "interactions-keepalive-cancel-model"
	auth := &coreauth.Auth{ID: "interactions-keepalive-cancel-auth", Provider: exec.Identifier(), Status: coreauth.StatusActive}
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("manager.Register(): %v", errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(auth.ID)
	})

	base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{
		Streaming: sdkconfig.StreamingConfig{
			KeepAliveSeconds:      10,
			SendKeepAliveBeforeFT: true,
		},
	}, manager)
	base.SetPluginHost(&interactionsDropFirstChunkInterceptor{
		onDrop: func() {
			close(droppedFirst)
		},
	})
	h := NewGeminiAPIHandler(base)
	router := gin.New()
	router.POST("/v1beta/interactions", h.Interactions)

	reqCtx, reqCancel := context.WithCancel(context.Background())
	defer reqCancel()
	req := httptest.NewRequest(http.MethodPost, "/v1beta/interactions", strings.NewReader(`{"model":"`+model+`","input":"hi","stream":true}`)).WithContext(reqCtx)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	go func() {
		<-droppedFirst
		tickChan <- time.Unix(1, 0)
		tickChan <- time.Unix(2, 0)
		reqCancel()
	}()

	router.ServeHTTP(rec, req)

	if strings.Contains(rec.Body.String(), "event: error") {
		t.Fatalf("unexpected SSE error event written on client cancellation after keepalive: %q", rec.Body.String())
	}
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case <-producerExited:
	case <-timer.C:
		t.Fatal("stream producer goroutine did not exit after client cancellation")
	}
}

type interactionsStatusError struct {
	status int
	msg    string
}

func (e interactionsStatusError) Error() string   { return e.msg }
func (e interactionsStatusError) StatusCode() int { return e.status }

func TestInteractionsStreamSendKeepAliveBeforeFTCanceledBeforeFirstTickReturns499(t *testing.T) {
	gin.SetMode(gin.TestMode)

	// Ticker channel never fires so committed remains false when the client cancels.
	tickChan := make(chan time.Time)
	restore := handlers.SetStreamingKeepAliveTickerFactoryForTest(func(time.Duration) (<-chan time.Time, func()) {
		return tickChan, func() {}
	})
	defer restore()

	droppedFirst := make(chan struct{})
	producerExited := make(chan struct{})
	exec := &interactionsLeakTestExecutor{
		id: "interactions-keepalive-pretick-cancel-executor",
		streamFunc: func(ctx context.Context) (*coreexecutor.StreamResult, error) {
			chunks := make(chan coreexecutor.StreamChunk, 1)
			chunks <- coreexecutor.StreamChunk{Payload: []byte(`{"type":"interaction.ignored"}`)}
			go func() {
				defer close(producerExited)
				defer close(chunks)
				<-ctx.Done()
			}()
			return &coreexecutor.StreamResult{Chunks: chunks}, nil
		},
	}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(exec)
	model := "interactions-keepalive-pretick-cancel-model"
	auth := &coreauth.Auth{ID: "interactions-keepalive-pretick-cancel-auth", Provider: exec.Identifier(), Status: coreauth.StatusActive}
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("manager.Register(): %v", errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(auth.ID)
	})

	base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{
		Streaming: sdkconfig.StreamingConfig{
			KeepAliveSeconds:      10,
			SendKeepAliveBeforeFT: true,
		},
	}, manager)
	base.SetPluginHost(&interactionsDropFirstChunkInterceptor{
		onDrop: func() {
			close(droppedFirst)
		},
	})
	h := NewGeminiAPIHandler(base)
	router := gin.New()
	router.POST("/v1beta/interactions", h.Interactions)

	reqCtx, reqCancel := context.WithCancel(context.Background())
	defer reqCancel()
	req := httptest.NewRequest(http.MethodPost, "/v1beta/interactions", strings.NewReader(`{"model":"`+model+`","input":"hi","stream":true}`)).WithContext(reqCtx)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	go func() {
		<-droppedFirst
		reqCancel()
	}()

	router.ServeHTTP(rec, req)

	if rec.Code != clienterror.StatusClientClosedRequest {
		t.Fatalf("status = %d, want %d; content-type=%q body=%q", rec.Code, clienterror.StatusClientClosedRequest, rec.Header().Get("Content-Type"), rec.Body.String())
	}
	if strings.Contains(rec.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatalf("unexpected SSE Content-Type on pre-tick cancellation: %q", rec.Header().Get("Content-Type"))
	}
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case <-producerExited:
	case <-timer.C:
		t.Fatal("stream producer goroutine did not exit after client cancellation")
	}
}

func TestInteractionsStreamSendKeepAliveBeforeFTUpstream499StillWritesSSEErrorWhenClientOnline(t *testing.T) {
	gin.SetMode(gin.TestMode)

	tickChan := make(chan time.Time)
	restore := handlers.SetStreamingKeepAliveTickerFactoryForTest(func(time.Duration) (<-chan time.Time, func()) {
		return tickChan, func() {}
	})
	defer restore()

	chunks := make(chan coreexecutor.StreamChunk, 1)
	exec := &preFTKeepAliveGeminiExecutor{chunks: chunks}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(exec)
	model := "pre-ft-keepalive-interactions-upstream-499-model"
	auth := &coreauth.Auth{ID: "pre-ft-keepalive-interactions-upstream-499-auth", Provider: exec.Identifier(), Status: coreauth.StatusActive}
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(auth.ID)
	})

	go func() {
		tickChan <- time.Unix(1, 0)
		tickChan <- time.Unix(2, 0)
		chunks <- coreexecutor.StreamChunk{Err: interactionsStatusError{status: clienterror.StatusClientClosedRequest, msg: "upstream returned 499"}}
		close(chunks)
	}()

	base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{
		Streaming: sdkconfig.StreamingConfig{
			KeepAliveSeconds:      10,
			SendKeepAliveBeforeFT: true,
		},
	}, manager)
	h := NewGeminiAPIHandler(base)
	router := gin.New()
	router.POST("/v1beta/interactions", h.Interactions)

	req := httptest.NewRequest(http.MethodPost, "/v1beta/interactions", strings.NewReader(`{"model":"`+model+`","input":"hi","stream":true}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 after keepalive commits SSE; body=%q", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "event: error\ndata: ") || !strings.Contains(rec.Body.String(), "upstream returned 499") {
		t.Fatalf("missing SSE error event for upstream 499 while client is online: %q", rec.Body.String())
	}
}
