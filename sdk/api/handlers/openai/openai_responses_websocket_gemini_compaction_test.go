package openai

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	runtimeexecutor "github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func reviewGeminiWebsocketHandler(t *testing.T, upstream string) *OpenAIResponsesAPIHandler {
	t.Helper()
	const model = "gemini-review-websocket"
	id := t.Name()
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(runtimeexecutor.NewGeminiExecutor(&config.Config{}))
	if _, err := manager.Register(context.Background(), &coreauth.Auth{ID: id, Provider: "gemini", Status: coreauth.StatusActive, Attributes: map[string]string{"base_url": upstream, "api_key": "fixture-key"}}); err != nil {
		t.Fatal(err)
	}
	registry.GetGlobalRegistry().RegisterClient(id, "gemini", []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
	return NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager))
}

func TestGeminiWebsocketReviewHTTPReplayGate(t *testing.T) {
	h := reviewGeminiWebsocketHandler(t, "https://gemini.example")
	allowed := h.websocketUpstreamSupportsCompactionReplayForModel("gemini-review-websocket", coreauth.ResponsesCompactionReplayCPA)
	if !allowed {
		t.Error("Gemini's executor replay capability is hidden from the websocket gate")
	}
	raw := []byte(`{"type":"response.create","model":"gemini-review-websocket","input":[{"type":"compaction","encrypted_content":"cpa-ag-compact-v1:fixture"},{"role":"user","content":"new question"}]}`)
	old := []byte(`{"model":"gemini-review-websocket","input":[{"role":"user","content":"stale original context"}]}`)
	prepared, _, errMsg := normalizeResponsesWebsocketRequestWithMode(raw, old, []byte("[]"), false, allowed)
	if errMsg != nil {
		t.Fatal(errMsg.Error)
	}
	input := ojson.GetBytes(prepared, "input").Array()
	if len(input) != 2 || input[0].Get("type").String() != "compaction" || bytes.Contains(prepared, []byte("stale original context")) {
		t.Fatal("HTTP capsule was stripped or merged with stale websocket history")
	}
}

func TestGeminiWebsocketReviewIncrementalAfterCompaction(t *testing.T) {
	for _, overHTTP := range []bool{false, true} {
		t.Run(fmt.Sprintf("HTTP_capsule=%t", overHTTP), func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			seen := make(chan []byte, 8)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, errRead := io.ReadAll(r.Body)
				if errRead != nil {
					t.Error(errRead)
					return
				}
				seen <- body
				text := "old assistant output"
				if strings.HasSuffix(r.URL.Path, ":generateContent") {
					text = "compact summary marker"
				}
				reply := fmt.Sprintf(`{"candidates":[{"content":{"role":"model","parts":[{"text":%q}]},"finishReason":"STOP"}]}`, text)
				if strings.HasSuffix(r.URL.Path, ":streamGenerateContent") {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = fmt.Fprintf(w, "data: %s\n\n", reply)
				} else {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, reply)
				}
			}))
			defer upstream.Close()
			h := reviewGeminiWebsocketHandler(t, upstream.URL)
			engine := gin.New()
			engine.GET("/v1/responses", h.ResponsesWebsocket)
			engine.POST("/v1/responses", h.Responses)
			server := httptest.NewServer(engine)
			defer server.Close()
			conn, _, errDial := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/responses", nil)
			if errDial != nil {
				t.Fatal(errDial)
			}
			defer conn.Close()
			readCompleted := func() ojson.Result {
				t.Helper()
				for {
					_, data, errRead := conn.ReadMessage()
					if errRead != nil {
						t.Fatal(errRead)
					}
					if ojson.GetBytes(data, "type").String() == "error" {
						t.Fatalf("websocket error: %s", data)
					}
					if ojson.GetBytes(data, "type").String() == "response.completed" {
						return ojson.GetBytes(data, "response")
					}
				}
			}
			if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gemini-review-websocket","input":[{"role":"user","content":"stale original context"}]}`)); errWrite != nil {
				t.Fatal(errWrite)
			}
			first := readCompleted()
			<-seen
			var compacted ojson.Result
			if overHTTP {
				body := strings.NewReader(`{"model":"gemini-review-websocket","input":[{"role":"user","content":"new HTTP context"},{"type":"compaction_trigger"}],"stream":false}`)
				response, errHTTP := server.Client().Post(server.URL+"/v1/responses", "application/json", body)
				if errHTTP != nil {
					t.Fatal(errHTTP)
				}
				data, errRead := io.ReadAll(response.Body)
				if errClose := response.Body.Close(); errClose != nil {
					t.Error(errClose)
				}
				if errRead != nil || response.StatusCode != 200 {
					t.Fatalf("HTTP compact failed: %s", data)
				}
				compacted = ojson.ParseBytes(data)
			} else {
				if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`{"type":"response.create","model":"gemini-review-websocket","previous_response_id":%q,"input":[{"type":"compaction_trigger"}]}`, first.Get("id").String()))); errWrite != nil {
					t.Fatal(errWrite)
				}
				compacted = readCompleted()
			}
			<-seen
			if compacted.Get("output.0.type").String() != "compaction" {
				t.Fatal("compaction response missing")
			}
			followup := fmt.Sprintf(`{"type":"response.create","model":"gemini-review-websocket","previous_response_id":%q,"input":[{"role":"user","content":"new question"}]}`, compacted.Get("id").String())
			if overHTTP {
				followup = `{"type":"response.create","model":"gemini-review-websocket","input":[` + compacted.Get("output.0").Raw + `,{"role":"user","content":"new question"}]}`
			}
			if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(followup)); errWrite != nil {
				t.Fatal(errWrite)
			}
			readCompleted()
			body := <-seen
			if bytes.Contains(body, []byte("stale original context")) || bytes.Contains(body, []byte("old assistant output")) {
				t.Error("incremental replay retained pre-compaction history")
			}
			if !bytes.Contains(body, []byte("compact summary marker")) || !bytes.Contains(body, []byte("new question")) {
				t.Error("incremental replay lost the summary or new input")
			}
		})
	}
}
