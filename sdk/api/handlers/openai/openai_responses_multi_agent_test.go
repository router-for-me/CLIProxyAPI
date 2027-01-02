package openai

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	multiagentv2 "github.com/router-for-me/CLIProxyAPI/v8/internal/client/codex/optimize-multi-agent-v2"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestPrepareCodexMultiAgentV2ToolsPerAttempt(t *testing.T) {
	t.Parallel()

	base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{Client: sdkconfig.ClientConfig{Codex: sdkconfig.CodexClientConfig{OptimizeMultiAgentV2: true}}}, nil)
	handler := NewOpenAIResponsesAPIHandler(base)
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	request.Header.Set("User-Agent", "codex_cli_rs/0.144.1")
	ginContext, _ := gin.CreateTestContext(httptest.NewRecorder())
	ginContext.Request = request

	payload := []byte(`{
        "tools":[{"type":"namespace","name":"collaboration","tools":[
            {"type":"function","name":"spawn_agent","description":"Spawns an agent.","parameters":{"properties":{"message":{"encrypted":true}}}},
            {"type":"function","name":"send_message","parameters":{"properties":{"message":{"encrypted":true}}}}
        ]}]
    }`)
	ctx := handler.withCodexToolPreparation(context.WithValue(t.Context(), "gin", ginContext))
	got, baseline := multiagentv2.PrepareToolsForAttempt(ctx, payload, payload)

	if namespace := ojson.GetBytesNoCopy(got, "tools.0.name").String(); namespace != "collaboration" {
		t.Fatalf("namespace = %q, want collaboration", namespace)
	}
	for _, path := range []string{"tools.0.tools.0", "tools.0.tools.1"} {
		if encrypted := ojson.GetBytesNoCopy(got, path+".parameters.properties.message.encrypted"); encrypted.Exists() {
			t.Fatalf("%s message.encrypted was not removed: %s", path, encrypted.Raw)
		}
	}
	if !bytes.Equal(got, baseline) || !ojson.GetBytesNoCopy(payload, "tools.0.tools.0.parameters.properties.message.encrypted").Bool() {
		t.Fatal("attempt changed the shared request or left its payload-rule baseline unprepared")
	}
}

func TestPrepareCodexRequestPayloadUnchangedReturnsSameSlice(t *testing.T) {
	t.Parallel()

	base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{Client: sdkconfig.ClientConfig{Codex: sdkconfig.CodexClientConfig{OptimizeMultiAgentV2: true}}}, nil)
	handler := NewOpenAIResponsesAPIHandler(base)
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	request.Header.Set("User-Agent", "codex_cli_rs/0.144.1")
	ginContext, _ := gin.CreateTestContext(httptest.NewRecorder())
	ginContext.Request = request

	payload := []byte(`{"model":"gpt-5.4","input":"hello"}`)
	got := handler.prepareCodexRequestPayload(ginContext, payload)
	if len(got) == 0 || &got[0] != &payload[0] {
		t.Fatal("expected prepareCodexRequestPayload to return original payload slice without reallocating when unchanged")
	}
}

func TestResponsesPreparesCodexMultiAgentV2ToolsForHTTPAndSSE(t *testing.T) {
	t.Parallel()

	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			executor := &responsesMultiAgentCaptureExecutor{}
			handler, modelID := newResponsesMultiAgentTestHandler(t, executor)
			router := gin.New()
			router.POST("/v1/responses", handler.Responses)

			payload := fmt.Sprintf(`{"model":%q,"stream":%t,"tools":[{"type":"namespace","name":"collaboration","tools":[{"type":"function","name":"spawn_agent","description":"Spawns an agent.","parameters":{"properties":{"message":{"encrypted":true}}}}]}]}`, modelID, stream)
			request := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewBufferString(payload))
			request.Header.Set("User-Agent", "codex_cli_rs/0.144.1")
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, request)
			if recorder.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body=%s", recorder.Code, recorder.Body.String())
			}

			payloads := executor.Payloads()
			if len(payloads) != 1 {
				t.Fatalf("captured payload count = %d, want 1", len(payloads))
			}
			captured := payloads[0]
			if encrypted := ojson.GetBytesNoCopy(captured, "tools.0.tools.0.parameters.properties.message.encrypted"); encrypted.Exists() {
				t.Fatalf("message.encrypted was not removed: %s", captured)
			}
			if namespace := ojson.GetBytesNoCopy(captured, "tools.0.name").String(); namespace != "collaboration" {
				t.Fatalf("namespace = %q, want collaboration", namespace)
			}
		})
	}
}

type responsesMultiAgentCaptureExecutor struct {
	websocketDirectCaptureExecutor
}

func (e *responsesMultiAgentCaptureExecutor) Execute(_ context.Context, _ *coreauth.Auth, req coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
	e.mu.Lock()
	e.payloads = append(e.payloads, bytes.Clone(req.Payload))
	e.mu.Unlock()
	return coreexecutor.Response{Payload: []byte(`{"id":"resp-1","output":[]}`)}, nil
}

func (e *responsesMultiAgentCaptureExecutor) ExecuteStream(_ context.Context, _ *coreauth.Auth, req coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	e.mu.Lock()
	e.payloads = append(e.payloads, bytes.Clone(req.Payload))
	e.mu.Unlock()
	chunks := make(chan coreexecutor.StreamChunk, 1)
	chunks <- coreexecutor.StreamChunk{Payload: []byte("data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-1\",\"output\":[]}}\n\n")}
	close(chunks)
	return &coreexecutor.StreamResult{Chunks: chunks}, nil
}

func newResponsesMultiAgentTestHandler(t *testing.T, executor *responsesMultiAgentCaptureExecutor) (*OpenAIResponsesAPIHandler, string) {
	t.Helper()

	modelID := "responses-multi-agent-test-model"
	authID := "responses-multi-agent-test-auth"
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(executor)
	auth := &coreauth.Auth{ID: authID, Provider: "codex", Status: coreauth.StatusActive, ProxyURL: "direct"}
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("Register auth: %v", errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(authID, auth.Provider, []*registry.ModelInfo{{ID: modelID}})
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(authID)
	})

	base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{Client: sdkconfig.ClientConfig{Codex: sdkconfig.CodexClientConfig{OptimizeMultiAgentV2: true}}}, manager)
	return NewOpenAIResponsesAPIHandler(base), modelID
}

func TestResponsesWebsocketPreparesCodexMultiAgentV2Tools(t *testing.T) {
	gin.SetMode(gin.TestMode)
	executor := &websocketDirectCaptureExecutor{provider: "codex"}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(executor)
	auth := &coreauth.Auth{ID: "responses-multi-agent-ws-auth", Provider: "codex", Status: coreauth.StatusActive, ProxyURL: "direct"}
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("Register auth: %v", errRegister)
	}
	modelID := "responses-multi-agent-ws-model"
	registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: modelID}})
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(auth.ID)
	})

	base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{Client: sdkconfig.ClientConfig{Codex: sdkconfig.CodexClientConfig{OptimizeMultiAgentV2: true}}}, manager)
	handler := NewOpenAIResponsesAPIHandler(base)
	router := gin.New()
	router.GET("/v1/responses", handler.ResponsesWebsocket)
	server := httptest.NewServer(router)
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/responses"
	conn, _, errDial := websocket.DefaultDialer.Dial(wsURL, http.Header{"User-Agent": []string{"codex_cli_rs/0.144.1"}})
	if errDial != nil {
		t.Fatalf("dial websocket: %v", errDial)
	}
	defer func() { _ = conn.Close() }()

	request := fmt.Sprintf(`{"type":"response.create","model":%q,"input":[],"tools":[{"type":"namespace","name":"collaboration","tools":[{"type":"function","name":"spawn_agent","description":"Spawns an agent.","parameters":{"properties":{"message":{"encrypted":true}}}}]}]}`, modelID)
	if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(request)); errWrite != nil {
		t.Fatalf("write websocket request: %v", errWrite)
	}
	if _, _, errRead := conn.ReadMessage(); errRead != nil {
		t.Fatalf("read websocket response: %v", errRead)
	}

	payloads := executor.Payloads()
	if len(payloads) != 1 {
		t.Fatalf("captured payload count = %d, want 1", len(payloads))
	}
	captured := payloads[0]
	if encrypted := ojson.GetBytesNoCopy(captured, "tools.0.tools.0.parameters.properties.message.encrypted"); encrypted.Exists() {
		t.Fatalf("message.encrypted was not removed: %s", captured)
	}
	if namespace := ojson.GetBytesNoCopy(captured, "tools.0.name").String(); namespace != "collaboration" {
		t.Fatalf("namespace = %q, want collaboration", namespace)
	}
}

func TestPrepareCodexMultiAgentV2ToolsSkipsOtherClients(t *testing.T) {
	t.Parallel()

	base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{Client: sdkconfig.ClientConfig{Codex: sdkconfig.CodexClientConfig{OptimizeMultiAgentV2: true}}}, nil)
	handler := NewOpenAIResponsesAPIHandler(base)
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	request.Header.Set("User-Agent", "curl/8.7.1")
	ginContext, _ := gin.CreateTestContext(httptest.NewRecorder())
	ginContext.Request = request

	payload := []byte(`{"tools":[{"type":"function","name":"send_message","parameters":{"properties":{"message":{"encrypted":true}}}}]}`)
	ctx := handler.withCodexToolPreparation(context.WithValue(t.Context(), "gin", ginContext))
	got, baseline := multiagentv2.PrepareToolsForAttempt(ctx, payload, payload)

	if string(got) != string(payload) {
		t.Fatalf("other client payload changed: %s", got)
	}
	if !bytes.Equal(baseline, payload) {
		t.Fatal("other client baseline changed")
	}
}

func TestClientMultiAgentPreparationDefersOnlyToolChanges(t *testing.T) {
	base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{
		Client:                             sdkconfig.ClientConfig{Codex: sdkconfig.CodexClientConfig{OptimizeMultiAgentV2: true}},
		CodexOrphanDelegationCompatibility: true,
		OAuthOnlyFields:                    map[string]bool{"codex.orphan-delegation-compatibility": true},
	}, nil)
	handler := NewOpenAIResponsesAPIHandler(base)
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	request.Header.Set("User-Agent", "codex_cli_rs/0.144.1")
	request.Header.Set("X-Openai-Subagent", "collab_spawn")
	ginContext, _ := gin.CreateTestContext(httptest.NewRecorder())
	ginContext.Request = request
	payload := []byte(`{"input":[{"type":"function_call_output","name":"create_thread","namespace":"codex_app","output":"<codex_delegation>task</codex_delegation>"}],"tools":[{"type":"function","name":"send_message","parameters":{"properties":{"message":{"encrypted":true}}}}]}`)
	shared := handler.prepareCodexRequestPayload(ginContext, payload)
	if !ojson.GetBytesNoCopy(shared, "tools.0.parameters.properties.message.encrypted").Bool() {
		t.Fatal("shared request lost message.encrypted before routing")
	}
	ctx := handler.withCodexToolPreparation(context.WithValue(t.Context(), "gin", ginContext))
	got, _ := multiagentv2.PrepareToolsForAttempt(ctx, shared, nil)
	if ojson.GetBytesNoCopy(got, "tools.0.parameters.properties.message.encrypted").Exists() {
		t.Fatalf("client preparation did not remove encryption: %s", got)
	}
	if ojson.GetBytesNoCopy(shared, "input.0.type").String() != "message" {
		t.Fatal("orphan delegation was not prepared at the boundary")
	}
}

func newResponsesOrphanDelegationTestHandler(t *testing.T, executor *responsesMultiAgentCaptureExecutor) (*OpenAIResponsesAPIHandler, string) {
	t.Helper()

	modelID := "responses-orphan-test-model"
	authID := "responses-orphan-test-auth"
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(executor)
	auth := &coreauth.Auth{ID: authID, Provider: "codex", Status: coreauth.StatusActive, ProxyURL: "direct"}
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("Register auth: %v", errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(authID, auth.Provider, []*registry.ModelInfo{{ID: modelID}})
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(authID)
	})

	base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{CodexOrphanDelegationCompatibility: true}, manager)
	return NewOpenAIResponsesAPIHandler(base), modelID
}

func TestResponsesOrphanCodexDelegationCompatibility(t *testing.T) {
	t.Parallel()

	executor := &responsesMultiAgentCaptureExecutor{}
	handler, modelID := newResponsesOrphanDelegationTestHandler(t, executor)

	router := gin.New()
	router.POST("/v1/responses", handler.Responses)

	payload := fmt.Sprintf(`{
		"model": %q,
		"stream": false,
		"input": [
			{
				"type": "function_call_output",
				"name": "create_thread",
				"namespace": "codex_app",
				"output": "<codex_delegation>msg</codex_delegation>"
			},
			{
				"type": "message",
				"role": "user",
				"content": [{"type": "input_text", "text": "continue"}]
			}
		]
	}`, modelID)

	request := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewBufferString(payload))
	request.Header.Set("X-Openai-Subagent", "collab_spawn")
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", recorder.Code, recorder.Body.String())
	}

	payloads := executor.Payloads()
	if len(payloads) != 1 {
		t.Fatalf("captured payload count = %d, want 1", len(payloads))
	}
	captured := payloads[0]
	parsed := ojson.GetBytesNoCopy(captured, "@this")
	if itemType := parsed.Get("input.0.type").String(); itemType != "message" {
		t.Fatalf("input.0.type = %q, want message; captured=%s", itemType, captured)
	}
	if role := parsed.Get("input.0.role").String(); role != "user" {
		t.Fatalf("input.0.role = %q, want user", role)
	}
	wantText := "Tool output from codex_app__create_thread:\n<codex_delegation>msg</codex_delegation>"
	if text := parsed.Get("input.0.content.0.text").String(); text != wantText {
		t.Fatalf("input.0.content.0.text = %q, want %q", text, wantText)
	}

	// Without X-Openai-Subagent header, payload should remain function_call_output
	requestNoHeader := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewBufferString(payload))
	recorderNoHeader := httptest.NewRecorder()
	router.ServeHTTP(recorderNoHeader, requestNoHeader)
	if recorderNoHeader.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", recorderNoHeader.Code, recorderNoHeader.Body.String())
	}
	payloads = executor.Payloads()
	if len(payloads) != 2 {
		t.Fatalf("captured payload count = %d, want 2", len(payloads))
	}
	capturedNoHeader := payloads[1]
	parsedNoHeader := ojson.GetBytesNoCopy(capturedNoHeader, "@this")
	if itemType := parsedNoHeader.Get("input.0.type").String(); itemType != "function_call_output" {
		t.Fatalf("input.0.type = %q, want function_call_output without header; captured=%s", itemType, capturedNoHeader)
	}
}

func TestResponsesSanitizesOrphanToolOutputsThroughHTTPAndCompact(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const modelID = "test-responses-orphan-tool-output-model"
	authID := "test-responses-orphan-tool-output-auth"
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(authID, "codex", []*registry.ModelInfo{{ID: modelID}})
	t.Cleanup(func() {
		reg.UnregisterClient(authID)
	})

	coreManager := coreauth.NewManager(nil, nil, nil)
	executor := &responsesMultiAgentCaptureExecutor{}
	coreManager.RegisterExecutor(executor)
	if _, errRegister := coreManager.Register(context.Background(), &coreauth.Auth{
		ID:       authID,
		Provider: "codex",
		Status:   coreauth.StatusActive,
	}); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}

	baseHandler := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, coreManager)
	responsesHandler := NewOpenAIResponsesAPIHandler(baseHandler)

	router := gin.New()
	router.POST("/v1/responses", responsesHandler.Responses)
	router.POST("/v1/responses/compact", responsesHandler.Compact)

	payload := fmt.Sprintf(`{
		"model": %q,
		"stream": false,
		"input": [
			{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]},
			{"type":"function_call_output","id":"fco_1","name":"codex_apps_open_page","namespace":"agent","output":"{\"page_id\":null}"},
			{"type":"custom_tool_call_output","id":"fco_2","name":"custom_ctx","output":[{"type":"input_text","text":"part one"},{"type":"input_text","text":"part two"},{"type":"input_image","image_url":"https://example.com/page.png"}]},
			{"type":"function_call","call_id":"call_ok","name":"shell","arguments":"{}"},
			{"type":"function_call_output","call_id":"call_ok","output":"ok"},
			{"type":"function_call_output","call_id":" ","output":"blank id"},
			{"type":"function_call_output","id":"fco_3","name":"create_thread","namespace":"codex_app","output":"<codex_delegation>task</codex_delegation>"},
			{"type":"function_call","call_id":"call_pair","name":"shell","arguments":"{}"},
			{"type":"function_call_output","output":"paired without call_id"}
		]
	}`, modelID)

	for idx, path := range []string{"/v1/responses", "/v1/responses/compact"} {
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(payload))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status = %d, want 200; body=%s", path, rec.Code, rec.Body.String())
		}
		payloads := executor.Payloads()
		if len(payloads) != idx+1 {
			t.Fatalf("%s captured payload count = %d, want %d", path, len(payloads), idx+1)
		}
		input := ojson.GetBytesNoCopy(payloads[idx], "input").Array()
		if len(input) != 9 {
			t.Fatalf("%s input len = %d, want 9", path, len(input))
		}
		if got := input[1].Get("type").String(); got != "message" {
			t.Fatalf("%s input[1].type = %q, want message", path, got)
		}
		want1 := "Tool output from codex_apps_open_page:\n{\"page_id\":null}"
		if got := input[1].Get("content.0.text").String(); got != want1 {
			t.Fatalf("%s input[1].content.0.text = %q, want %q", path, got, want1)
		}
		if got := input[2].Get("type").String(); got != "message" {
			t.Fatalf("%s input[2].type = %q, want message", path, got)
		}
		want2 := "Tool output from custom_ctx:\npart one\npart two"
		if got := input[2].Get("content.0.text").String(); got != want2 {
			t.Fatalf("%s input[2].content.0.text = %q, want %q", path, got, want2)
		}
		if got := input[2].Get("content.1.type").String(); got != "input_image" {
			t.Fatalf("%s input[2].content.1.type = %q, want input_image", path, got)
		}
		if got := input[2].Get("content.1.image_url").String(); got != "https://example.com/page.png" {
			t.Fatalf("%s input[2].content.1.image_url = %q, want https://example.com/page.png", path, got)
		}
		if got := input[4].Get("type").String(); got != "function_call_output" {
			t.Fatalf("%s input[4].type = %q, want function_call_output", path, got)
		}
		if got := input[5].Get("type").String(); got != "message" {
			t.Fatalf("%s input[5].type = %q, want message", path, got)
		}
		want5 := "Tool output from tool:\nblank id"
		if got := input[5].Get("content.0.text").String(); got != want5 {
			t.Fatalf("%s input[5].content.0.text = %q, want %q", path, got, want5)
		}
		if got := input[6].Get("type").String(); got != "function_call_output" {
			t.Fatalf("%s input[6].type = %q, want function_call_output", path, got)
		}
		if got := input[8].Get("type").String(); got != "function_call_output" {
			t.Fatalf("%s input[8].type = %q, want function_call_output", path, got)
		}
		if got := input[8].Get("call_id").String(); got != "call_pair" {
			t.Fatalf("%s input[8].call_id = %q, want call_pair", path, got)
		}
	}
}

func TestPrepareCodexMultiAgentV2AndContextHonorExtraUserAgents(t *testing.T) {
	base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{
		Client: sdkconfig.ClientConfig{
			Codex: sdkconfig.CodexClientConfig{
				OptimizeMultiAgentV2: true,
				ExtraUserAgents:      []string{"orca_desktop"},
			},
		},
	}, nil)
	handler := NewOpenAIResponsesAPIHandler(base)

	request := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	request.Header.Set("User-Agent", "orca_desktop/0.177.3 (Mac OS 27.2.0; arm64) unknown (orca_desktop; 0.0.0)")
	ginContext, _ := gin.CreateTestContext(httptest.NewRecorder())
	ginContext.Request = request

	payload := []byte(`{"tools":[{"type":"function","name":"send_message","parameters":{"properties":{"message":{"encrypted":true}}}}]}`)
	ctx := handler.withCodexToolPreparation(context.WithValue(t.Context(), "gin", ginContext))
	got, _ := multiagentv2.PrepareToolsForAttempt(ctx, payload, nil)
	if ojson.GetBytesNoCopy(got, "tools.0.parameters.properties.message.encrypted").Exists() {
		t.Fatalf("extra UA did not strip message.encrypted: %s", got)
	}

	cliCtx, cancel := handler.GetContextWithCancel(handler, ginContext, context.Background())
	defer cancel()
	if !coreauth.IsCodexClientRequest(cliCtx) {
		t.Fatal("GetContextWithCancel did not mark configured extra UA as Codex client request")
	}

	// Verify GetContextWithCancel also snapshots an explicit empty ExtraUserAgents list
	// so later retries or hot reloads cannot switch an in-flight request's identity.
	emptyBase := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil)
	emptyHandler := NewOpenAIResponsesAPIHandler(emptyBase)
	emptyCtx, emptyCancel := emptyHandler.GetContextWithCancel(emptyHandler, ginContext, context.Background())
	defer emptyCancel()
	preservedCtx := coreauth.WithCodexExtraUserAgentsIfUnset(emptyCtx, []string{"orca_desktop"})
	if got := coreauth.CodexExtraUserAgentsFromContext(preservedCtx); len(got) != 0 {
		t.Fatalf("GetContextWithCancel did not snapshot empty ExtraUserAgents: got %#v", got)
	}
	if coreauth.IsCodexClientRequest(preservedCtx, request.Header) {
		t.Fatal("request started with empty ExtraUserAgents switched to Codex client after hot reload")
	}
}
