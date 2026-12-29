package openai

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
)

func TestGeminiWebsocketR2ForeignReplayRetainsHistory(t *testing.T) {
	for _, observed := range []bool{false, true} {
		for _, mixed := range []bool{false, true} {
			t.Run(fmt.Sprintf("observed=%t/mixed=%t", observed, mixed), func(t *testing.T) {
				gin.SetMode(gin.TestMode)
				seen := make(chan []byte, 8)
				upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					body, errRead := io.ReadAll(r.Body)
					if errRead != nil {
						t.Error(errRead)
						return
					}
					seen <- body
					reply := `{"candidates":[{"content":{"role":"model","parts":[{"text":"SUMMARY-333"}]},"finishReason":"STOP"}]}`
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
							t.Fatal("unexpected websocket error")
						}
						if typ == "response.completed" {
							return ojson.GetBytes(data, "response")
						}
					}
				}
				first := send(`{"type":"response.create","model":"gemini-review-websocket","input":[{"role":"user","content":"OLD-111"}]}`)
				<-seen
				capsule, errSeal := helps.SealAntigravityCompaction("CPA-444", "gemini-review-websocket")
				if errSeal != nil {
					t.Fatal(errSeal)
				}
				wantHistory := "OLD-111"
				if observed {
					compacted := send(fmt.Sprintf(`{"type":"response.create","model":"gemini-review-websocket","previous_response_id":%q,"input":[{"type":"compaction_trigger"}]}`, first.Get("id").String()))
					<-seen
					send(fmt.Sprintf(`{"type":"response.create","model":"gemini-review-websocket","previous_response_id":%q,"input":[{"role":"user","content":"MID-222"}]}`, compacted.Get("id").String()))
					<-seen
					wantHistory = "MID-222"
				}
				prefix := ""
				if mixed {
					prefix = fmt.Sprintf(`{"type":"compaction","encrypted_content":%q},`, capsule)
				}
				send(`{"type":"response.create","model":"gemini-review-websocket","input":[` + prefix + `{"type":"compaction","encrypted_content":"foreign-native-fixture"},{"role":"user","content":"NEW-555"}]}`)
				body := <-seen
				if !bytes.Contains(body, []byte(wantHistory)) || !bytes.Contains(body, []byte("NEW-555")) {
					t.Error("foreign replay discarded cached history or new input")
				}
				if bytes.Contains(body, []byte("foreign-native-fixture")) {
					t.Error("foreign capsule reached Gemini")
				}
			})
		}
	}
}
