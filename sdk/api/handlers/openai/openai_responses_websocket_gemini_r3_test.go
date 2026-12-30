package openai

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type r3CompactionHost struct {
	expands        atomic.Int32
	requireSession bool
}

func (*r3CompactionHost) InterceptRequestBeforeAuth(context.Context, pluginapi.RequestInterceptRequest) pluginapi.RequestInterceptResponse {
	return pluginapi.RequestInterceptResponse{}
}
func (*r3CompactionHost) InterceptRequestAfterAuth(context.Context, pluginapi.RequestInterceptRequest) pluginapi.RequestInterceptResponse {
	return pluginapi.RequestInterceptResponse{}
}
func (*r3CompactionHost) InterceptResponse(context.Context, pluginapi.ResponseInterceptRequest) pluginapi.ResponseInterceptResponse {
	return pluginapi.ResponseInterceptResponse{}
}
func (*r3CompactionHost) InterceptStreamChunk(context.Context, pluginapi.StreamChunkInterceptRequest) pluginapi.StreamChunkInterceptResponse {
	return pluginapi.StreamChunkInterceptResponse{}
}
func (*r3CompactionHost) Compact(context.Context, pluginapi.CompactionRequest) (pluginapi.CompactionResponse, bool) {
	return pluginapi.CompactionResponse{Handled: true, Summary: "R3-PLUGIN-SUMMARY"}, true
}
func (*r3CompactionHost) SealCompaction(context.Context, pluginapi.CompactionSealRequest) (pluginapi.CompactionSealResponse, bool) {
	return pluginapi.CompactionSealResponse{Handled: true, EncryptedContent: "r3-plugin:opaque", ItemID: "cmp_plugin_r3", ResponseID: "resp_plugin_r3"}, true
}
func (h *r3CompactionHost) ExpandCompaction(_ context.Context, req pluginapi.CompactionExpandRequest) (pluginapi.CompactionExpandResponse, bool) {
	if req.Provider == "gemini" && req.Model == "gemini-review-websocket" && req.EncryptedContent == "r3-plugin:opaque" {
		if h.requireSession {
			session, _ := req.Metadata[coreexecutor.ExecutionSessionMetadataKey].(string)
			if session == "" {
				return pluginapi.CompactionExpandResponse{}, false
			}
		}
		h.expands.Add(1)
		return pluginapi.CompactionExpandResponse{Handled: true, Summary: "R3-PLUGIN-SUMMARY"}, true
	}
	switch req.EncryptedContent {
	case "r3-plugin:reject":
		return pluginapi.CompactionExpandResponse{Handled: true, Reject: true, RejectStatusCode: 422, RejectMessage: "synthetic replay rejection"}, true
	case "r3-plugin:invalid":
		return pluginapi.CompactionExpandResponse{Handled: true, ReplacementItems: []json.RawMessage{json.RawMessage(`{"type":"compaction"}`)}}, true
	}
	return pluginapi.CompactionExpandResponse{}, false
}

func TestGeminiWebsocketR3HTTPPluginReplay(t *testing.T) {
	for _, observed := range []bool{false, true} {
		for _, kind := range []string{"plugin", "session_plugin", "CPA_and_plugin", "foreign", "reject", "invalid", "foreign_then_reject"} {
			t.Run(fmt.Sprintf("observed=%t/%s", observed, kind), func(t *testing.T) {
				gin.SetMode(gin.TestMode)
				seen := make(chan []byte, 8)
				upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					body, errRead := io.ReadAll(r.Body)
					if errRead != nil {
						t.Error(errRead)
						return
					}
					seen <- body
					reply := `{"candidates":[{"content":{"role":"model","parts":[{"text":"R3-ANSWER"}]},"finishReason":"STOP"}]}`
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
				host := &r3CompactionHost{requireSession: kind == "session_plugin"}
				h.SetPluginHost(host)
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
				send := func(raw string) ojson.Result {
					t.Helper()
					if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(raw)); errWrite != nil {
						t.Fatal(errWrite)
					}
					for {
						_, data, errRead := conn.ReadMessage()
						if errRead != nil {
							t.Fatal(errRead)
						}
						typ := ojson.GetBytes(data, "type").String()
						if typ == "error" {
							return ojson.ParseBytes(data)
						}
						if typ == "response.completed" {
							return ojson.GetBytes(data, "response")
						}
					}
				}
				first := send(`{"type":"response.create","model":"gemini-review-websocket","input":[{"role":"user","content":"R3-OLD"}]}`)
				<-seen
				// Seal through HTTP while the existing socket has only ordinary history.
				body := `{"model":"gemini-review-websocket","input":[{"role":"user","content":"summarize"},{"type":"compaction_trigger"}]}`
				response, errHTTP := http.Post(server.URL+"/v1/responses", "application/json", strings.NewReader(body))
				if errHTTP != nil {
					t.Fatal(errHTTP)
				}
				capsuleBody, errRead := io.ReadAll(response.Body)
				_ = response.Body.Close()
				if errRead != nil || response.StatusCode != 200 {
					t.Fatalf("HTTP compaction: status=%d, error=%v", response.StatusCode, errRead)
				}
				item := ojson.GetBytes(capsuleBody, "output.0")
				if item.Get("encrypted_content").String() != "r3-plugin:opaque" {
					t.Fatal("HTTP hook did not seal opaque capsule")
				}
				history := "R3-OLD"
				if observed {
					compacted := send(fmt.Sprintf(`{"type":"response.create","model":"gemini-review-websocket","previous_response_id":%q,"input":[{"type":"compaction_trigger"}]}`, first.Get("id").String()))
					send(fmt.Sprintf(`{"type":"response.create","model":"gemini-review-websocket","previous_response_id":%q,"input":[{"role":"user","content":"R3-MID"}]}`, compacted.Get("id").String()))
					<-seen
					history = "R3-MID"
				}
				prefix := ""
				if kind == "CPA_and_plugin" {
					capsule, errSeal := helps.SealAntigravityCompaction("R3-CPA-SUMMARY", "gemini-review-websocket")
					if errSeal != nil {
						t.Fatal(errSeal)
					}
					prefix = fmt.Sprintf(`{"type":"compaction","encrypted_content":%q},`, capsule)
				}
				if kind == "foreign" {
					prefix = `{"type":"compaction","encrypted_content":"r3-foreign"},`
				}
				if kind == "reject" || kind == "invalid" || kind == "foreign_then_reject" {
					content := "r3-plugin:reject"
					if kind == "invalid" {
						content = "r3-plugin:invalid"
					}
					doc := ojson.NewDocString(item.Raw)
					_ = doc.Set("encrypted_content", content)
					item = ojson.ParseBytes(doc.Bytes())
					if kind == "foreign_then_reject" {
						prefix = `{"type":"compaction","encrypted_content":"r3-foreign"},`
					}
				}
				host.expands.Store(0)
				result := send(`{"type":"response.create","model":"gemini-review-websocket","input":[` + prefix + item.Raw + `,{"role":"user","content":"R3-NEW"}]}`)
				if kind == "reject" || kind == "invalid" || kind == "foreign_then_reject" {
					if result.Get("type").String() != "error" {
						t.Fatal("hook rejection or invalid expansion did not produce a websocket error")
					}
					select {
					case <-seen:
						t.Error("rejected replay reached upstream")
					default:
					}
					return
				}
				if result.Get("type").String() == "error" {
					t.Fatal("supported replay returned a websocket error")
				}
				sent := <-seen
				if !bytes.Contains(sent, []byte("R3-NEW")) {
					t.Error("new input lost")
				}
				if kind == "foreign" {
					if !bytes.Contains(sent, []byte(history)) {
						t.Error("foreign capsule bypassed conservative history merge")
					}
				} else {
					if bytes.Contains(sent, []byte(history)) || !bytes.Contains(sent, []byte("R3-PLUGIN-SUMMARY")) {
						t.Error("supported HTTP plugin capsule lost or stale history merged")
					}
					if kind == "CPA_and_plugin" && !bytes.Contains(sent, []byte("R3-CPA-SUMMARY")) {
						t.Error("CPA summary lost")
					}
					if host.expands.Load() != 1 {
						t.Errorf("opaque capsule expansions=%d, want one per replay turn", host.expands.Load())
					}
				}
				if bytes.Contains(sent, []byte("r3-plugin:opaque")) || bytes.Contains(sent, []byte("r3-foreign")) {
					t.Error("opaque capsule reached upstream")
				}
			})
		}
	}
}
