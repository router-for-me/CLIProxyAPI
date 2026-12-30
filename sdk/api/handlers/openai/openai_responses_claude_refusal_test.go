package openai

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func newClaudeRefusalTestHandler(t *testing.T, details string) *OpenAIResponsesAPIHandler {
	t.Helper()
	gin.SetMode(gin.TestMode)
	const model = "claude-refusal-9264"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, `event: message_start
data: {"type":"message_start","message":{"id":"msg_refusal","type":"message","role":"assistant","model":"claude-refusal-9264","content":[],"usage":{"input_tokens":7,"output_tokens":0}}}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"refusal","stop_details":%s},"usage":{"output_tokens":2}}

event: message_stop
data: {"type":"message_stop"}

`, details)
	}))
	t.Cleanup(upstream.Close)

	cfg := &config.Config{SDKConfig: config.SDKConfig{RequestLog: true}}
	manager := auth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(executor.NewClaudeExecutor(cfg))
	credential := &auth.Auth{
		ID: model, Provider: "claude", Status: auth.StatusActive,
		Attributes: map[string]string{"base_url": upstream.URL, "api_key": "test-key"},
	}
	if _, errRegister := manager.Register(t.Context(), credential); errRegister != nil {
		t.Fatal(errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(credential.ID, credential.Provider, []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(credential.ID) })
	return NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager))
}

func TestResponsesStreamClaudeRefusalDetails(t *testing.T) {
	for _, tc := range []struct {
		name, userAgent, details, code, message string
	}{
		{"standard", "openai-python/1.0", `{"type":"refusal","category":"frontier_llm","explanation":"Blocked by safety classifiers."}`, "frontier_llm", "Blocked by safety classifiers."},
		{"codex", "Codex Desktop/26.803.41515", `{"type":"refusal","category":"cyber","explanation":"Blocked by policy."}`, "cyber", "Blocked by policy."},
		{"authorization", "openai-python/1.0", `{"type":"refusal","category":"cyber","explanation":"Blocked: Authorization: Bearer test-secret"}`, "cyber", "Blocked: Authorization: Bearer [REDACTED]"},
		{"no details", "openai-python/1.0", `null`, "", ""},
		{"empty details", "openai-python/1.0", `{"type":"refusal"}`, "", ""},
		{"no category", "openai-python/1.0", `{"type":"refusal","category":null,"explanation":"Blocked by policy."}`, "refusal", "Blocked by policy."},
		{"no explanation", "openai-python/1.0", `{"type":"refusal","category":"bio"}`, "bio", "Claude refused the request."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newClaudeRefusalTestHandler(t, tc.details)
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"claude-refusal-9264","input":"hello","stream":true}`))
			c.Request.Header.Set("Content-Type", "application/json")
			c.Request.Header.Set("User-Agent", tc.userAgent)
			h.Responses(c)

			body := recorder.Body.String()
			if recorder.Code != http.StatusOK || strings.Count(body, "event: response.incomplete") != 1 ||
				strings.Contains(body, "event: error") || strings.Contains(body, "event: response.failed") || strings.Contains(body, "event: response.completed") {
				t.Fatalf("want one incomplete terminal event, got HTTP %d: %s", recorder.Code, body)
			}
			frames := bytes.Split(bytes.TrimSpace(recorder.Body.Bytes()), []byte("\n\n"))
			payload, ok := responsesSSEDataPayload(frames[len(frames)-1])
			if !ok || ojson.GetBytesNoCopy(payload, "type").String() != "response.incomplete" {
				t.Fatalf("unexpected terminal frame: %s", body)
			}
			response := ojson.GetBytesNoCopy(payload, "response")
			if response.Get("status").String() != "incomplete" || response.Get("incomplete_details.reason").String() != "content_filter" ||
				response.Get("id").String() != "msg_refusal" || response.Get("usage.total_tokens").Int() != 9 {
				t.Fatalf("lost refusal envelope: %s", payload)
			}
			if tc.code == "" && response.Get("error").Raw != "null" {
				t.Fatalf("unexpected error for refusal without details: %s", payload)
			}
			if response.Get("error.code").String() != tc.code || response.Get("error.message").String() != tc.message {
				t.Fatalf("response.error = %s, want code %q and message %q", response.Get("error").Raw, tc.code, tc.message)
			}
		})
	}
}

func TestResponsesSSEFramerSanitizesRefusalWithoutLosingOutput(t *testing.T) {
	var output bytes.Buffer
	framer := &responsesSSEFramer{}
	framer.WriteChunk(&output, []byte(`data: {"type":"response.incomplete","sequence_number":7,"response":{"status":"incomplete","incomplete_details":{"reason":"content_filter"},"error":{"code":"cyber","message":"Blocked: Bearer test-secret"},"output":[{"type":"message","content":[{"type":"output_text","text":"partial"}]}]}}`+"\n\n"))
	payload, ok := responsesSSEDataPayload(output.Bytes())
	if !ok || ojson.GetBytesNoCopy(payload, "type").String() != "response.incomplete" || ojson.GetBytesNoCopy(payload, "sequence_number").Int() != 7 {
		t.Fatalf("unexpected terminal frame: %s", output.String())
	}
	response := ojson.GetBytesNoCopy(payload, "response")
	if response.Get("error.message").String() != "Blocked: Bearer [REDACTED]" || response.Get("output.0.content.0.text").String() != "partial" {
		t.Fatalf("expected a sanitized refusal and preserved output: %s", payload)
	}
}

func TestResponsesWebsocketClaudeRefusalRedactsDetails(t *testing.T) {
	h := newClaudeRefusalTestHandler(t, `{"type":"refusal","category":"cyber","explanation":"Blocked: Bearer test-secret"}`)
	timeline := make(chan []byte, 1)
	router := gin.New()
	router.GET("/v1/responses", func(c *gin.Context) {
		h.ResponsesWebsocket(c)
		value, _ := c.Get(wsTimelineBodyKey)
		body, _ := value.([]byte)
		timeline <- body
	})
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	conn, _, errDial := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/responses", nil)
	if errDial != nil {
		t.Fatal(errDial)
	}
	t.Cleanup(func() {
		closeTestCloser(t, "refusal websocket", conn)
		if body := <-timeline; !bytes.Contains(body, []byte("response.incomplete")) || bytes.Contains(body, []byte("test-secret")) {
			t.Errorf("expected a sanitized refusal in the websocket timeline: %s", body)
		}
	})
	if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"claude-refusal-9264","input":[{"role":"user","content":"hello"}]}`)); errWrite != nil {
		t.Fatal(errWrite)
	}
	for {
		_, payload, errRead := conn.ReadMessage()
		if errRead != nil {
			t.Fatal(errRead)
		}
		switch ojson.GetBytesNoCopy(payload, "type").String() {
		case "response.created", "response.in_progress":
			continue
		case "response.incomplete":
			response := ojson.GetBytesNoCopy(payload, "response")
			if response.Get("error.code").String() != "cyber" || response.Get("error.message").String() != "Blocked: Bearer [REDACTED]" {
				t.Fatalf("expected a sanitized websocket refusal: %s", payload)
			}
			return
		default:
			t.Fatalf("unexpected websocket frame: %s", payload)
		}
	}
}
