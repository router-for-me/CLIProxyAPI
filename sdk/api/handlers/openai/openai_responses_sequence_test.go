package openai

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
)

// The first filtered event has no sequence_number, so only the second one leaves a gap.
var filteredSequenceEvents = []string{
	`{"type":"response.created","sequence_number":0,"response":{"id":"resp-1"}}`,
	`{"type":"response.subscription_usage","subscription":{"tier":"private"}}`,
	`{"type":"response.output_text.delta","sequence_number":1,"delta":"PING"}`,
	`{"type":"response.metadata","sequence_number":2,"metadata":{}}`,
	`{"type":"response.output_text.done","sequence_number":3,"text":"PING"}`,
	`{"type":"response.completed","sequence_number":4,"response":{"id":"resp-1","output":[]}}`,
}

func TestResponsesSSEFramerRenumbersAfterFilteredEvents(t *testing.T) {
	for _, tc := range []struct {
		name          string
		isCodexClient bool
		want          []int64
	}{
		{name: "standard client", want: []int64{0, 1, 2, 3}},
		{name: "codex client", isCodexClient: true, want: []int64{0, 1, 2, 3, 4}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var output bytes.Buffer
			framer := &responsesSSEFramer{isCodexClient: tc.isCodexClient}
			for _, payload := range filteredSequenceEvents {
				eventType := ojson.Get(payload, "type").String()
				framer.WriteChunk(&output, []byte("event: "+eventType+"\ndata: "+payload+"\n\n"))
			}
			var got []int64
			for _, line := range strings.Split(output.String(), "\n") {
				if payload, ok := strings.CutPrefix(line, "data: "); ok {
					got = append(got, ojson.Get(payload, "sequence_number").Int())
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("sequence numbers = %v, want %v; stream: %q", got, tc.want, output.String())
			}
		})
	}
}

func TestForwardResponsesWebsocketRenumbersAfterFilteredEvents(t *testing.T) {
	gin.SetMode(gin.TestMode)
	// Two responses on one socket: the second starts over at 0.
	events := append(slices.Clone(filteredSequenceEvents), filteredSequenceEvents...)
	router := gin.New()
	router.GET("/ws", func(c *gin.Context) {
		conn, errUpgrade := responsesWebsocketUpgrader.Upgrade(c.Writer, c.Request, nil)
		if errUpgrade != nil {
			t.Errorf("upgrade websocket: %v", errUpgrade)
			return
		}
		defer func() { _ = conn.Close() }()
		data := make(chan []byte, len(events))
		for _, payload := range events {
			data <- []byte("data: " + payload + "\n\n")
		}
		close(data)
		errs := make(chan *interfaces.ErrorMessage)
		close(errs)
		_, _, _, _, errForward := (*OpenAIResponsesAPIHandler)(nil).forwardResponsesWebsocket(
			c, newResponsesWebsocketWriter(conn), func(...interface{}) {}, data, errs, newInMemoryWebsocketTimelineLog(), "session-1")
		if errForward != nil {
			t.Errorf("forward websocket: %v", errForward)
		}
	})
	server := httptest.NewServer(router)
	defer server.Close()
	conn, _, errDial := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/ws", http.Header{"User-Agent": []string{"standard-client/1.0"}})
	if errDial != nil {
		t.Fatalf("dial websocket: %v", errDial)
	}
	defer func() { _ = conn.Close() }()
	want := []int64{0, 1, 2, 3, 0, 1, 2, 3}
	var got []int64
	for range want {
		_, payload, errRead := conn.ReadMessage()
		if errRead != nil {
			t.Fatalf("read websocket: %v; got %v", errRead, got)
		}
		got = append(got, ojson.GetBytes(payload, "sequence_number").Int())
	}
	if !slices.Equal(got, want) {
		t.Fatalf("sequence numbers = %v, want %v", got, want)
	}
}
