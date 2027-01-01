package openai

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type copilotSchemaTransport struct{ handler http.Handler }

func (rt copilotSchemaTransport) RoundTripperFor(*auth.Auth) http.RoundTripper { return rt }

func (rt copilotSchemaTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	rt.handler.ServeHTTP(w, r)
	return w.Result(), nil
}

func newCopilotNativeToolsTestHandler(t *testing.T, cfg *config.Config, upstream http.Handler) *OpenAIResponsesAPIHandler {
	t.Helper()
	const model = "gpt-6.1-sol"
	manager := auth.NewManager(nil, nil, nil)
	manager.SetRoundTripperProvider(copilotSchemaTransport{handler: upstream})
	manager.RegisterExecutor(executor.NewCopilotExecutor(cfg))
	credential := &auth.Auth{
		ID: t.Name(), Provider: copilot.Provider, Status: auth.StatusActive,
		Metadata:       map[string]any{"access_token": "test-credential", "base_url": "https://api.individual.githubcopilot.com"},
		CopilotCatalog: copilot.NewCatalog([]copilot.Model{{ID: model, Endpoints: []string{copilot.Responses}}}, time.Now()),
	}
	if _, errRegister := manager.Register(t.Context(), credential); errRegister != nil {
		t.Fatal(errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(credential.ID, copilot.Provider, []*registry.ModelInfo{{ID: copilot.ModelPrefix + model, SourceModelID: copilot.ModelPrefix + model}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(credential.ID) })
	return NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager))
}

// Exercise the public handler as well as the executor: the schema mutation occurs
// before executor dispatch, so an executor-only request cannot reproduce it.
func TestResponsesCopilotPreservesNativeCollaborationTools(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name          string
		additional    bool
		stream        bool
		filterMessage bool
		websocket     bool
	}{
		{name: "http"},
		{name: "sse", stream: true},
		{name: "additional tools", additional: true},
		{name: "additional tools sse", additional: true, stream: true},
		{name: "explicit payload filter wins", filterMessage: true},
		{name: "websocket", websocket: true, stream: true},
		{name: "additional tools websocket", additional: true, websocket: true, stream: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const model = "gpt-6.1-sol"
			toolsPath := "tools"
			if tc.additional {
				toolsPath = "input.0.tools"
			}
			messagePath := toolsPath + ".0.tools.0.parameters.properties.message.encrypted"
			capturedBodies := make(chan []byte, 1)
			upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				captured, errRead := io.ReadAll(r.Body)
				if errRead != nil {
					t.Errorf("read upstream request: %v", errRead)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				capturedBodies <- captured
				if namespace := ojson.GetBytesNoCopy(captured, toolsPath+".0.name").String(); namespace != "collaboration" {
					t.Errorf("native namespace = %q, want collaboration", namespace)
				}
				flag := ojson.GetBytesNoCopy(captured, messagePath)
				if flag.Exists() == tc.filterMessage || (!tc.filterMessage && flag.Type != ojson.True) {
					// Simulate the native upstream's reserved-schema validation.
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, `{"error":{"message":"reserved collaboration.followup_task schema changed"}}`)
					return
				}
				response := `{"id":"resp_copilot_tools","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"OK"}]}]}`
				if tc.stream {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = fmt.Fprintf(w, "data: {\"type\":\"response.completed\",\"response\":%s}\n\n", response)
				} else {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, response)
				}
			})
			cfg := &config.Config{}
			cfg.Client.Codex.OptimizeMultiAgentV2 = true
			if tc.filterMessage {
				cfg.Payload.Filter = []config.PayloadFilterRule{{
					Models: []config.PayloadModelRule{{Name: copilot.ModelPrefix + model}},
					Params: []string{messagePath},
				}}
			}
			handler := newCopilotNativeToolsTestHandler(t, cfg, upstream)
			payload := ojson.NewDocString(`{"input":[],"tools":[]}`)
			_ = payload.Set("model", copilot.ModelPrefix+model)
			_ = payload.Set("stream", tc.stream)
			if tc.additional {
				_ = payload.Set("input.0.type", "additional_tools")
				_ = payload.Set("input.0.role", "developer")
			}
			_ = payload.SetRaw(toolsPath, `[{"type":"namespace","name":"collaboration","description":"Agent tools.","tools":[{"type":"function","name":"followup_task","description":"Send a follow-up task.","strict":false,"parameters":{"type":"object","properties":{"message":{"type":"string","encrypted":true},"target":{"type":"string"}},"required":["target","message"],"additionalProperties":false}}]}]`)
			if tc.websocket {
				router := gin.New()
				router.GET("/v1/responses", handler.ResponsesWebsocket)
				server := httptest.NewServer(router)
				t.Cleanup(server.Close)
				conn, _, errDial := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/responses", http.Header{"User-Agent": {"Codex Desktop/0.180.0-alpha.5.1"}})
				if errDial != nil {
					t.Fatal(errDial)
				}
				t.Cleanup(func() { _ = conn.Close() })
				_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
				_ = payload.Set("type", "response.create")
				if errWrite := conn.WriteMessage(websocket.TextMessage, payload.Bytes()); errWrite != nil {
					t.Fatal(errWrite)
				}
				for {
					_, frame, errRead := conn.ReadMessage()
					if errRead != nil {
						t.Fatalf("native Copilot WebSocket did not complete: %v", errRead)
					}
					if ojson.GetBytesNoCopy(frame, "type").String() == "response.completed" {
						break
					}
					if ojson.GetBytesNoCopy(frame, "type").String() == "error" {
						t.Fatalf("native Copilot WebSocket rejected tools: %s", frame)
					}
				}
			} else {
				recorder := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(recorder)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(payload.String()))
				c.Request.Header.Set("Content-Type", "application/json")
				c.Request.Header.Set("User-Agent", "Codex Desktop/0.180.0-alpha.5.1")
				handler.Responses(c)
				if recorder.Code != http.StatusOK {
					t.Fatalf("HTTP %d, expected native Copilot schema to pass: %s", recorder.Code, recorder.Body.String())
				}
			}
			select {
			case <-capturedBodies:
			default:
				t.Fatal("request did not reach the native Copilot transport")
			}
		})
	}
}

func TestResponsesCopilotPreservesNativeCollaborationToolsAcrossWebsocketTurns(t *testing.T) {
	gin.SetMode(gin.TestMode)
	capturedBodies := make(chan []byte, 5)
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		captured, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Errorf("read upstream request: %v", errRead)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		capturedBodies <- captured
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_copilot_replay\",\"status\":\"completed\",\"output\":[]}}\n\n")
	})
	cfg := &config.Config{}
	cfg.Client.Codex.OptimizeMultiAgentV2 = true
	handler := newCopilotNativeToolsTestHandler(t, cfg, upstream)
	router := gin.New()
	router.GET("/v1/responses", handler.ResponsesWebsocket)
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	conn, _, errDial := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/responses", http.Header{"User-Agent": {"Codex Desktop/0.180.0-alpha.5.1"}})
	if errDial != nil {
		t.Fatal(errDial)
	}
	t.Cleanup(func() { _ = conn.Close() })
	const initial = `{"type":"response.create","model":"copilot/gpt-6.1-sol","input":[{"type":"additional_tools","role":"developer","tools":[{"type":"namespace","name":"collaboration","tools":[{"type":"function","name":"followup_task","parameters":{"properties":{"message":{"type":"string","encrypted":true}}}}]}]}]}`
	for _, turn := range []struct {
		name, payload string
		hasTools      bool
	}{
		{"initial", initial, true},
		{"inherited create", `{"type":"response.create","previous_response_id":"resp_copilot_replay","input":[{"role":"user","content":"continue"}]}`, true},
		{"inherited append", `{"type":"response.append","previous_response_id":"resp_copilot_replay","input":[{"role":"user","content":"continue again"}]}`, true},
		{"replacement without tools", `{"type":"response.create","input":[{"type":"message","role":"assistant","content":"replacement transcript"}]}`, false},
		{"fresh declarations", initial, true},
	} {
		t.Run(turn.name, func(t *testing.T) {
			_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(turn.payload)); errWrite != nil {
				t.Fatal(errWrite)
			}
			for {
				_, frame, errRead := conn.ReadMessage()
				if errRead != nil {
					t.Fatal(errRead)
				}
				if event := ojson.GetBytesNoCopy(frame, "type").String(); event == "response.completed" {
					break
				} else if event == "error" {
					t.Fatalf("WebSocket turn rejected: %s", frame)
				}
			}
			select {
			case captured := <-capturedBodies:
				var tool ojson.Result
				for _, item := range ojson.GetBytesNoCopy(captured, "input").Array() {
					if item.Get("type").String() == "additional_tools" {
						tool = item.Get("tools.0.tools.0")
					}
				}
				if tool.Exists() != turn.hasTools {
					t.Fatalf("inherited tools = %t, want %t: %s", tool.Exists(), turn.hasTools, captured)
				}
				if turn.hasTools && tool.Get("parameters.properties.message.encrypted").Type != ojson.True {
					t.Fatalf("replayed native schema lost its original encryption marker: %s", captured)
				}
			default:
				t.Fatal("turn did not reach the Copilot executor")
			}
		})
	}
}
