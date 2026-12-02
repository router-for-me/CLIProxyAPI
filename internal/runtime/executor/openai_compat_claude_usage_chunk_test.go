package executor

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	claudehandlers "github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/claude"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestClaudeMessagesRoute_UsageOnlyChunkBeforeFinishDoesNotEndMessage(t *testing.T) {
	const usageChunkModel = "test-model-usage-chunk-8676"

	upstream := strings.Join([]string{
		`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"` + usageChunkModel + `","choices":[{"index":0,"delta":{"role":"assistant","content":"hello"},"finish_reason":null}]}`,
		"",
		`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"` + usageChunkModel + `","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`,
		"",
		`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"` + usageChunkModel + `","choices":[{"index":0,"delta":{"content":" world"},"finish_reason":"stop"}]}`,
		"",
		"data: [DONE]",
		"",
		"",
	}, "\n")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(upstream))
	}))
	defer server.Close()

	gin.SetMode(gin.TestMode)
	exec := NewOpenAICompatExecutor("test-compat-usage-chunk", &config.Config{})
	manager := cliproxyauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(exec)
	auth := &cliproxyauth.Auth{
		ID:         "compat-usage-chunk-8676",
		Provider:   exec.Identifier(),
		Status:     cliproxyauth.StatusActive,
		Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL},
	}
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: usageChunkModel}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })

	router := gin.New()
	base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager)
	router.POST("/v1/messages", claudehandlers.NewClaudeCodeAPIHandler(base).ClaudeMessages)
	request := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"`+usageChunkModel+`","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)

	if recorder.Code != http.StatusOK {
		t.Fatalf("POST /v1/messages status = %d, want 200; body=%s", recorder.Code, recorder.Body.String())
	}

	body := recorder.Body.String()
	stopIndex := strings.Index(body, "event: message_stop")
	worldIndex := strings.Index(body, " world")
	if stopIndex < 0 {
		t.Fatalf("client never received message_stop:\n%s", body)
	}
	if worldIndex < 0 {
		t.Fatalf("client never received remaining text:\n%s", body)
	}
	if worldIndex > stopIndex {
		t.Fatalf("message_stop was sent before the remaining text arrived:\n%s", body)
	}
	if got := strings.Count(body, "event: message_stop"); got != 1 {
		t.Fatalf("expected exactly one message_stop, got %d:\n%s", got, body)
	}
}

func TestOpenAICompatExecutorClaudeEOFAfterMidStreamUsageChunkBeforeFinishReasonFailsStream(t *testing.T) {
	reply := strings.Join([]string{
		`data: {"id":"chatcmpl-truncated-usage","object":"chat.completion.chunk","created":1773896263,"model":"test","choices":[{"index":0,"delta":{"role":"assistant","content":"partial"},"finish_reason":null}]}`,
		"",
		`data: {"id":"chatcmpl-truncated-usage","object":"chat.completion.chunk","created":1773896263,"model":"test","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`,
		"",
		"",
	}, "\n")

	exec, auth, _ := newApplyPatchCompatTestExecutor(t, reply)
	request := []byte(`{"model":"test","max_tokens":64,"messages":[{"role":"user","content":"hello"}],"stream":true}`)

	result, errExecuteStream := exec.ExecuteStream(t.Context(), auth, cliproxyexecutor.Request{Model: "test", Payload: request}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatClaude,
		ResponseFormat:  sdktranslator.FormatClaude,
		OriginalRequest: request,
		Stream:          true,
	})
	if errExecuteStream != nil {
		t.Fatal(errExecuteStream)
	}

	var output bytes.Buffer
	var streamErr error
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			streamErr = chunk.Err
			continue
		}
		output.Write(chunk.Payload)
	}
	if streamErr == nil {
		t.Fatalf("expected truncated stream error after mid-stream usage-only chunk without finish_reason or [DONE], got nil; output=%q", output.String())
	}
	if strings.Contains(output.String(), "message_stop") {
		t.Fatalf("truncated stream after mid-stream usage-only chunk must not emit message_stop: %q", output.String())
	}
}
