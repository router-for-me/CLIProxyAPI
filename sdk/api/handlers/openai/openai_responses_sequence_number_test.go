package openai

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

type responsesSequenceEvent struct {
	EventType string
	Seq       int64
	HasSeq    bool
	Payload   []byte
}

func parseResponsesSSEEvents(t *testing.T, raw string) []responsesSequenceEvent {
	t.Helper()
	var events []responsesSequenceEvent
	for _, block := range strings.Split(raw, "\n\n") {
		block = strings.TrimSpace(block)
		if block == "" {
			continue
		}
		payload, ok := responsesSSEDataPayload([]byte(block))
		if !ok || len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
			continue
		}
		seqNode := ojson.GetBytesNoCopy(payload, "sequence_number")
		events = append(events, responsesSequenceEvent{
			EventType: ojson.GetBytesNoCopy(payload, "type").String(),
			Seq:       seqNode.Int(),
			HasSeq:    seqNode.Exists() && seqNode.Type == ojson.Number,
			Payload:   bytes.Clone(payload),
		})
	}
	return events
}

func assertEventSequences(t *testing.T, got []responsesSequenceEvent, wantTypes []string, wantSeqs []int64) {
	t.Helper()
	gotTypes := make([]string, len(got))
	gotSeqs := make([]int64, len(got))
	for i, ev := range got {
		gotTypes[i] = ev.EventType
		if !ev.HasSeq {
			t.Fatalf("event %d (%s) missing numeric sequence_number: %s", i, ev.EventType, ev.Payload)
		}
		gotSeqs[i] = ev.Seq
	}
	if !slices.Equal(gotTypes, wantTypes) {
		t.Fatalf("event types = %v, want %v", gotTypes, wantTypes)
	}
	if !slices.Equal(gotSeqs, wantSeqs) {
		t.Fatalf("sequence_numbers = %v, want %v", gotSeqs, wantSeqs)
	}
}

func TestResponsesSSEFramer_RenumbersSequenceNumbersAfterFilteredPrivateEvents(t *testing.T) {
	t.Run("standard client shifts sequence_number after filtered response.metadata", func(t *testing.T) {
		var output bytes.Buffer
		framer := &responsesSSEFramer{failureEvent: "error"}

		frames := []string{
			"event: response.created\ndata: {\"type\":\"response.created\",\"sequence_number\":0,\"response\":{\"id\":\"resp-1\",\"status\":\"in_progress\"}}\n\n",
			"event: response.in_progress\ndata: {\"type\":\"response.in_progress\",\"sequence_number\":1,\"response\":{\"id\":\"resp-1\",\"status\":\"in_progress\"}}\n\n",
			"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"sequence_number\":2,\"output_index\":0,\"item\":{\"id\":\"msg-1\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[]}}\n\n",
			"event: response.content_part.added\ndata: {\"type\":\"response.content_part.added\",\"sequence_number\":3,\"output_index\":0,\"content_index\":0,\"part\":{\"type\":\"output_text\",\"text\":\"\"}}\n\n",
			"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":4,\"output_index\":0,\"content_index\":0,\"delta\":\"PING\"}\n\n",
			"event: response.metadata\ndata: {\"type\":\"response.metadata\",\"sequence_number\":5,\"metadata\":{\"openai_chatgpt_moderation_metadata\":{\"prompt\":{}}}}\n\n",
			"event: response.output_text.done\ndata: {\"type\":\"response.output_text.done\",\"sequence_number\":6,\"output_index\":0,\"content_index\":0,\"text\":\"PING\"}\n\n",
			"event: response.content_part.done\ndata: {\"type\":\"response.content_part.done\",\"sequence_number\":7,\"output_index\":0,\"content_index\":0,\"part\":{\"type\":\"output_text\",\"text\":\"PING\"}}\n\n",
			"event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"sequence_number\":8,\"output_index\":0,\"item\":{\"id\":\"msg-1\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"PING\"}]}}\n\n",
			"event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":9,\"response\":{\"id\":\"resp-1\",\"status\":\"completed\",\"output\":[{\"id\":\"msg-1\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"PING\"}]}]}}\n\n",
		}
		for _, frame := range frames {
			framer.WriteChunk(&output, []byte(frame))
		}
		framer.Flush(&output)

		got := parseResponsesSSEEvents(t, output.String())
		assertEventSequences(t, got,
			[]string{
				"response.created",
				"response.in_progress",
				"response.output_item.added",
				"response.content_part.added",
				"response.output_text.delta",
				"response.output_text.done",
				"response.content_part.done",
				"response.output_item.done",
				"response.completed",
			},
			[]int64{0, 1, 2, 3, 4, 5, 6, 7, 8},
		)
	})

	t.Run("multiple sequenced drops and unsequenced telemetry do not over-shift", func(t *testing.T) {
		var output bytes.Buffer
		framer := &responsesSSEFramer{failureEvent: "error"}

		frames := []string{
			"event: codex.rate_limits\ndata: {\"type\":\"codex.rate_limits\",\"rate_limits\":{\"primary\":{\"used_percent\":10}}}\n\n",
			"event: codex.response.metadata\n\n",
			"event: response.created\ndata: {\"type\":\"response.created\",\"sequence_number\":0}\n\n",
			"event: responsesapi.websocket_timing\ndata: {\"type\":\"responsesapi.websocket_timing\",\"timing\":{\"duration_ms\":15}}\n\n",
			"event: response.in_progress\ndata: {\"type\":\"response.in_progress\",\"sequence_number\":1}\n\n",
			"event: response.metadata\ndata: {\"type\":\"response.metadata\",\"sequence_number\":2,\"metadata\":{\"prompt\":{}}}\n\n",
			"event: codex.rate_limits\ndata: not-json-data\n\n",
			"event: response.subscription_usage\ndata: {\"type\":\"response.subscription_usage\",\"subscription\":{\"tier\":\"pro\"}}\n\n",
			"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":3,\"delta\":\"hi\"}\n\n",
			"data: {\"type\":\"response.metadata\",\"sequence_number\":4,\"metadata\":{\"output\":{}}}\n\n",
			"event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":5,\"response\":{\"id\":\"resp-1\",\"status\":\"completed\",\"output\":[]}}\n\n",
		}
		for _, frame := range frames {
			framer.WriteChunk(&output, []byte(frame))
		}
		framer.Flush(&output)

		got := parseResponsesSSEEvents(t, output.String())
		assertEventSequences(t, got,
			[]string{"response.created", "response.in_progress", "response.output_text.delta", "response.completed"},
			[]int64{0, 1, 2, 3},
		)
	})

	t.Run("non-integer sequence_number on dropped private events does not shift", func(t *testing.T) {
		var output bytes.Buffer
		framer := &responsesSSEFramer{failureEvent: "error"}

		frames := []string{
			"event: response.created\ndata: {\"type\":\"response.created\",\"sequence_number\":0}\n\n",
			"event: response.metadata\ndata: {\"type\":\"response.metadata\",\"sequence_number\":\"1\"}\n\n",
			"event: response.metadata\ndata: {\"type\":\"response.metadata\",\"sequence_number\":1.5}\n\n",
			"event: response.metadata\ndata: {\"type\":\"response.metadata\",\"sequence_number\":null}\n\n",
			"event: response.metadata\ndata: {\"type\":\"response.metadata\",\"sequence_number\":-1}\n\n",
			"event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":1,\"response\":{\"id\":\"resp-1\",\"status\":\"completed\",\"output\":[]}}\n\n",
		}
		for _, frame := range frames {
			framer.WriteChunk(&output, []byte(frame))
		}
		framer.Flush(&output)

		got := parseResponsesSSEEvents(t, output.String())
		assertEventSequences(t, got,
			[]string{"response.created", "response.completed"},
			[]int64{0, 1},
		)
	})

	t.Run("codex client preserves response.metadata and shifts only dropped sequenced events", func(t *testing.T) {
		var output bytes.Buffer
		framer := &responsesSSEFramer{failureEvent: "response.failed", isCodexClient: true}

		frames := []string{
			"event: response.created\ndata: {\"type\":\"response.created\",\"sequence_number\":0}\n\n",
			"event: codex.rate_limits\ndata: {\"type\":\"codex.rate_limits\",\"rate_limits\":{}}\n\n",
			"event: response.metadata\ndata: {\"type\":\"response.metadata\",\"sequence_number\":1,\"metadata\":{}}\n\n",
			"event: codex.rate_limits\ndata: {\"type\":\"codex.rate_limits\",\"sequence_number\":2,\"rate_limits\":{}}\n\n",
			"event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":3,\"response\":{\"id\":\"resp-1\",\"status\":\"completed\",\"output\":[]}}\n\n",
		}
		for _, frame := range frames {
			framer.WriteChunk(&output, []byte(frame))
		}
		framer.Flush(&output)

		got := parseResponsesSSEEvents(t, output.String())
		assertEventSequences(t, got,
			[]string{"response.created", "response.metadata", "response.completed"},
			[]int64{0, 1, 2},
		)
	})

	t.Run("repairs empty completed output and shifts sequence_number together", func(t *testing.T) {
		var output bytes.Buffer
		framer := &responsesSSEFramer{failureEvent: "error"}

		frames := []string{
			"event: response.created\ndata: {\"type\":\"response.created\",\"sequence_number\":0}\n\n",
			"event: response.metadata\ndata: {\"type\":\"response.metadata\",\"sequence_number\":1}\n\n",
			"event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"sequence_number\":2,\"output_index\":0,\"item\":{\"id\":\"msg-1\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"ok\"}]}}\n\n",
			"event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":3,\"response\":{\"id\":\"resp-1\",\"status\":\"completed\",\"output\":[]}}\n\n",
		}
		for _, frame := range frames {
			framer.WriteChunk(&output, []byte(frame))
		}
		framer.Flush(&output)

		got := parseResponsesSSEEvents(t, output.String())
		assertEventSequences(t, got,
			[]string{"response.created", "response.output_item.done", "response.completed"},
			[]int64{0, 1, 2},
		)
		if gotText := ojson.GetBytesNoCopy(got[2].Payload, "response.output.0.content.0.text").String(); gotText != "ok" {
			t.Fatalf("repaired response.completed text = %q, want %q; payload=%s", gotText, "ok", got[2].Payload)
		}
	})

	t.Run("sanitizes content filter refusal incomplete event and shifts sequence_number", func(t *testing.T) {
		var output bytes.Buffer
		framer := &responsesSSEFramer{failureEvent: "error"}

		frames := []string{
			"event: response.created\ndata: {\"type\":\"response.created\",\"sequence_number\":0}\n\n",
			"event: response.metadata\ndata: {\"type\":\"response.metadata\",\"sequence_number\":1}\n\n",
			"event: response.incomplete\ndata: {\"type\":\"response.incomplete\",\"sequence_number\":2,\"response\":{\"status\":\"incomplete\",\"incomplete_details\":{\"reason\":\"content_filter\"},\"error\":{\"code\":\"cyber\",\"message\":\"Blocked: Bearer secret-123\"},\"output\":[]}}\n\n",
		}
		for _, frame := range frames {
			framer.WriteChunk(&output, []byte(frame))
		}
		framer.Flush(&output)

		got := parseResponsesSSEEvents(t, output.String())
		assertEventSequences(t, got,
			[]string{"response.created", "response.incomplete"},
			[]int64{0, 1},
		)
		if strings.Contains(string(got[1].Payload), "secret-123") {
			t.Fatalf("expected refusal error message to remain redacted: %s", got[1].Payload)
		}
	})

	t.Run("shifts inline error and clamps sequence_number at zero", func(t *testing.T) {
		var output bytes.Buffer
		framer := &responsesSSEFramer{failureEvent: "error"}

		frames := []string{
			"event: response.created\ndata: {\"type\":\"response.created\",\"sequence_number\":0}\n\n",
			"event: response.metadata\ndata: {\"type\":\"response.metadata\",\"sequence_number\":1}\n\n",
			"event: response.metadata\ndata: {\"type\":\"response.metadata\",\"sequence_number\":2}\n\n",
			"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":1,\"delta\":\"clamped\"}\n\n",
			"event: error\ndata: {\"type\":\"error\",\"sequence_number\":4,\"error\":{\"type\":\"server_error\",\"code\":\"server_error\",\"message\":\"boom\"}}\n\n",
		}
		for _, frame := range frames {
			framer.WriteChunk(&output, []byte(frame))
		}
		framer.Flush(&output)

		got := parseResponsesSSEEvents(t, output.String())
		assertEventSequences(t, got,
			[]string{"response.created", "response.output_text.delta", "error"},
			[]int64{0, 0, 2},
		)
	})
}

func TestForwardResponsesStream_RenumbersTerminalErrorAfterFilteredMetadata(t *testing.T) {
	h, recorder, c, flusher := newResponsesStreamTestHandler(t)

	data := make(chan []byte)
	errs := make(chan *interfaces.ErrorMessage, 1)
	go func() {
		data <- []byte("event: response.created\ndata: {\"type\":\"response.created\",\"sequence_number\":0}\n\n")
		data <- []byte("event: response.in_progress\ndata: {\"type\":\"response.in_progress\",\"sequence_number\":1}\n\n")
		data <- []byte("event: response.metadata\ndata: {\"type\":\"response.metadata\",\"sequence_number\":2,\"metadata\":{}}\n\n")
		// Unbuffered send guarantees the consumer processed the preceding metadata frame before reading errs.
		data <- []byte{}
		errs <- &interfaces.ErrorMessage{
			StatusCode: http.StatusBadGateway,
			Error:      errors.New(`{"error":{"type":"server_error","code":"server_error","message":"upstream failed"},"sequence_number":3}`),
		}
		close(errs)
		close(data)
	}()

	h.forwardResponsesStream(c, flusher, func(error) {}, data, errs, nil)

	got := parseResponsesSSEEvents(t, recorder.Body.String())
	assertEventSequences(t, got,
		[]string{"response.created", "response.in_progress", "error"},
		[]int64{0, 1, 2},
	)
}

type websocketSequenceExecutor struct {
	websocketCaptureExecutor
	payloads []string
}

func (e *websocketSequenceExecutor) ExecuteStream(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	chunks := make(chan coreexecutor.StreamChunk, len(e.payloads))
	for _, payload := range e.payloads {
		chunks <- coreexecutor.StreamChunk{Payload: []byte(payload)}
	}
	close(chunks)
	return &coreexecutor.StreamResult{Chunks: chunks}, nil
}

func TestResponsesWebsocket_RenumbersSequenceNumbersAfterFilteredPrivateEvents(t *testing.T) {
	gin.SetMode(gin.TestMode)

	standardPayloads := []string{
		`data: {"type":"response.created","sequence_number":0,"response":{"id":"resp-1","status":"in_progress"}}`,
		`data: {"type":"response.in_progress","sequence_number":1,"response":{"id":"resp-1","status":"in_progress"}}`,
		`data: {"type":"response.output_item.added","sequence_number":2,"output_index":0,"item":{"id":"msg-1","type":"message","role":"assistant","content":[]}}`,
		`data: {"type":"response.content_part.added","sequence_number":3,"output_index":0,"content_index":0,"part":{"type":"output_text","text":""}}`,
		`data: {"type":"response.output_text.delta","sequence_number":4,"output_index":0,"content_index":0,"delta":"PING"}`,
		`data: {"type":"response.subscription_usage","subscription":{"tier":"private"}}`,
		`data: {"type":"response.metadata","sequence_number":5,"metadata":{"openai_chatgpt_moderation_metadata":{"prompt":{}}}}`,
		`data: {"type":"response.output_text.done","sequence_number":6,"output_index":0,"content_index":0,"text":"PING"}`,
		`data: {"type":"response.content_part.done","sequence_number":7,"output_index":0,"content_index":0,"part":{"type":"output_text","text":"PING"}}`,
		`data: {"type":"response.output_item.done","sequence_number":8,"output_index":0,"item":{"id":"msg-1","type":"message","role":"assistant","content":[{"type":"output_text","text":"PING"}]}}`,
		`data: {"type":"response.completed","sequence_number":9,"response":{"id":"resp-1","status":"completed","output":[]}}`,
	}

	tests := []struct {
		name      string
		headers   http.Header
		payloads  []string
		wantTypes []string
		wantSeqs  []int64
		checkLast func(t *testing.T, payload []byte)
	}{
		{
			name:     "standard client renumbers contiguous stream and restores completed output",
			headers:  http.Header{"User-Agent": []string{"standard-client/1.0"}},
			payloads: standardPayloads,
			wantTypes: []string{
				"response.created",
				"response.in_progress",
				"response.output_item.added",
				"response.content_part.added",
				"response.output_text.delta",
				"response.output_text.done",
				"response.content_part.done",
				"response.output_item.done",
				"response.completed",
			},
			wantSeqs: []int64{0, 1, 2, 3, 4, 5, 6, 7, 8},
			checkLast: func(t *testing.T, payload []byte) {
				t.Helper()
				if gotText := ojson.GetBytesNoCopy(payload, "response.output.0.content.0.text").String(); gotText != "PING" {
					t.Fatalf("restored completed text = %q, want %q; payload=%s", gotText, "PING", payload)
				}
			},
		},
		{
			name:     "codex client preserves response.metadata without shifting",
			headers:  http.Header{"User-Agent": []string{"codex_cli_rs/1.0"}},
			payloads: standardPayloads,
			wantTypes: []string{
				"response.created",
				"response.in_progress",
				"response.output_item.added",
				"response.content_part.added",
				"response.output_text.delta",
				"response.metadata",
				"response.output_text.done",
				"response.content_part.done",
				"response.output_item.done",
				"response.completed",
			},
			wantSeqs: []int64{0, 1, 2, 3, 4, 5, 6, 7, 8, 9},
		},
		{
			name:    "standard client shifts response.incomplete content_filter refusal",
			headers: http.Header{"User-Agent": []string{"standard-client/1.0"}},
			payloads: []string{
				`data: {"type":"response.created","sequence_number":0,"response":{"id":"resp-2","status":"in_progress"}}`,
				`data: {"type":"response.metadata","sequence_number":1,"metadata":{}}`,
				`data: {"type":"response.incomplete","sequence_number":2,"response":{"id":"resp-2","status":"incomplete","incomplete_details":{"reason":"content_filter"},"error":{"code":"cyber","message":"Blocked Bearer top-secret"},"output":[]}}`,
			},
			wantTypes: []string{"response.created", "response.incomplete"},
			wantSeqs:  []int64{0, 1},
			checkLast: func(t *testing.T, payload []byte) {
				t.Helper()
				if strings.Contains(string(payload), "top-secret") {
					t.Fatalf("expected refusal error to be redacted: %s", payload)
				}
			},
		},
		{
			name:    "standard client shifts non-refusal response.incomplete",
			headers: http.Header{"User-Agent": []string{"standard-client/1.0"}},
			payloads: []string{
				`data: {"type":"response.created","sequence_number":0,"response":{"id":"resp-3","status":"in_progress"}}`,
				`data: {"type":"response.subscription_usage","sequence_number":1,"subscription":{"tier":"private"}}`,
				`data: {"type":"response.incomplete","sequence_number":2,"response":{"id":"resp-3","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[]}}`,
			},
			wantTypes: []string{"response.created", "response.incomplete"},
			wantSeqs:  []int64{0, 1},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			executor := &websocketSequenceExecutor{payloads: tc.payloads}
			manager := coreauth.NewManager(nil, nil, nil)
			manager.RegisterExecutor(executor)
			auth := &coreauth.Auth{ID: "ws-seq-auth-" + tc.name, Provider: executor.Identifier(), Status: coreauth.StatusActive}
			if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
				t.Fatalf("register auth: %v", errRegister)
			}
			modelID := "ws-seq-model"
			registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: modelID}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })

			h := NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager))
			router := gin.New()
			router.GET("/v1/responses", h.ResponsesWebsocket)
			server := httptest.NewServer(router)
			defer server.Close()

			wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/responses"
			conn, resp, errDial := websocket.DefaultDialer.Dial(wsURL, tc.headers)
			if resp != nil && resp.Body != nil {
				defer func() {
					if errClose := resp.Body.Close(); errClose != nil {
						t.Errorf("close handshake body: %v", errClose)
					}
				}()
			}
			if errDial != nil {
				t.Fatalf("dial websocket: %v", errDial)
			}
			defer func() {
				if errClose := conn.Close(); errClose != nil && !isWebsocketConnectionClosedError(errClose) {
					t.Errorf("close websocket: %v", errClose)
				}
			}()

			request := `{"type":"response.create","model":"ws-seq-model","input":[]}`
			if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(request)); errWrite != nil {
				t.Fatalf("write request: %v", errWrite)
			}

			var got []responsesSequenceEvent
			for {
				_, payload, errRead := conn.ReadMessage()
				if errRead != nil {
					t.Fatalf("read websocket: %v; got=%d", errRead, len(got))
				}
				evType := ojson.GetBytesNoCopy(payload, "type").String()
				seqNode := ojson.GetBytesNoCopy(payload, "sequence_number")
				got = append(got, responsesSequenceEvent{
					EventType: evType,
					Seq:       seqNode.Int(),
					HasSeq:    seqNode.Exists() && seqNode.Type == ojson.Number,
					Payload:   bytes.Clone(payload),
				})
				if evType == "response.completed" || evType == "response.incomplete" {
					break
				}
			}

			assertEventSequences(t, got, tc.wantTypes, tc.wantSeqs)
			if tc.checkLast != nil {
				tc.checkLast(t, got[len(got)-1].Payload)
			}
		})
	}
}

func TestForwardResponsesWebsocket_MultiTurnResetAndErrorSequenceShift(t *testing.T) {
	gin.SetMode(gin.TestMode)

	serverDone := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, errUpgrade := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if errUpgrade != nil {
			serverDone <- errUpgrade
			return
		}
		defer func() {
			if errClose := conn.Close(); errClose != nil && !isWebsocketConnectionClosedError(errClose) {
				t.Errorf("close server websocket: %v", errClose)
			}
		}()

		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = r
		writer := newResponsesWebsocketWriter(conn)

		dataCh := make(chan []byte, 12)
		errCh := make(chan *interfaces.ErrorMessage)
		// Turn 1: drops response.metadata (seq=1), shifts completed (seq=2 -> 1).
		dataCh <- []byte(`{"type":"response.created","sequence_number":0,"response":{"id":"resp-t1"}}`)
		dataCh <- []byte(`{"type":"response.metadata","sequence_number":1,"metadata":{}}`)
		dataCh <- []byte(`{"type":"response.completed","sequence_number":2,"response":{"id":"resp-t1","status":"completed","output":[]}}`)
		// Turn 2: response.created resets droppedSeq to 0; no filtered events.
		dataCh <- []byte(`{"type":"response.created","sequence_number":0,"response":{"id":"resp-t2"}}`)
		dataCh <- []byte(`{"type":"response.in_progress","sequence_number":1,"response":{"id":"resp-t2"}}`)
		dataCh <- []byte(`{"type":"response.completed","sequence_number":2,"response":{"id":"resp-t2","status":"completed","output":[]}}`)
		// Turn 3: drops two sequenced metadata events, clamps seq=1 to 0, then shifts recoverable error seq=4 -> 2.
		dataCh <- []byte(`{"type":"response.created","sequence_number":0,"response":{"id":"resp-t3"}}`)
		dataCh <- []byte(`{"type":"response.metadata","sequence_number":1,"metadata":{}}`)
		dataCh <- []byte(`{"type":"response.metadata","sequence_number":2,"metadata":{}}`)
		dataCh <- []byte(`{"type":"response.output_text.delta","sequence_number":1,"delta":"clamped"}`)
		dataCh <- []byte(`{"type":"error","sequence_number":4,"error":{"type":"server_error","code":"server_error","message":"recoverable"}}`)
		close(dataCh)
		close(errCh)

		h := NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil))
		_, _, _, _, errFwd := h.forwardResponsesWebsocket(
			c,
			writer,
			func(...any) {},
			dataCh,
			errCh,
			nil,
			"sess-seq-reset",
			responsesWebsocketForwardOptions{
				duplexStream: func() bool { return true },
			},
		)
		if errFwd != nil && !errors.Is(errFwd, websocket.ErrCloseSent) {
			serverDone <- errFwd
			return
		}
		serverDone <- nil
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	conn, resp, errDial := websocket.DefaultDialer.Dial(wsURL, http.Header{"User-Agent": []string{"standard-client/1.0"}})
	if resp != nil && resp.Body != nil {
		defer func() {
			if errClose := resp.Body.Close(); errClose != nil {
				t.Errorf("close handshake body: %v", errClose)
			}
		}()
	}
	if errDial != nil {
		t.Fatalf("dial websocket: %v", errDial)
	}
	defer func() {
		if errClose := conn.Close(); errClose != nil && !isWebsocketConnectionClosedError(errClose) {
			t.Errorf("close client websocket: %v", errClose)
		}
	}()

	var got []responsesSequenceEvent
	for {
		_, payload, errRead := conn.ReadMessage()
		if errRead != nil {
			break
		}
		seqNode := ojson.GetBytesNoCopy(payload, "sequence_number")
		got = append(got, responsesSequenceEvent{
			EventType: ojson.GetBytesNoCopy(payload, "type").String(),
			Seq:       seqNode.Int(),
			HasSeq:    seqNode.Exists() && seqNode.Type == ojson.Number,
			Payload:   bytes.Clone(payload),
		})
	}

	if errSrv := <-serverDone; errSrv != nil {
		t.Fatalf("server forward error: %v", errSrv)
	}

	assertEventSequences(t, got,
		[]string{
			"response.created",
			"response.completed",
			"response.created",
			"response.in_progress",
			"response.completed",
			"response.created",
			"response.output_text.delta",
			"error",
		},
		[]int64{0, 1, 0, 1, 2, 0, 0, 2},
	)
}

func TestForwardResponsesWebsocket_TerminalErrorNormalizationAndSequenceShift(t *testing.T) {
	gin.SetMode(gin.TestMode)

	serverDone := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, errUpgrade := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if errUpgrade != nil {
			serverDone <- errUpgrade
			return
		}
		defer func() {
			if errClose := conn.Close(); errClose != nil && !isWebsocketConnectionClosedError(errClose) {
				t.Errorf("close server websocket: %v", errClose)
			}
		}()

		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = r
		writer := newResponsesWebsocketWriter(conn)

		dataCh := make(chan []byte, 4)
		errCh := make(chan *interfaces.ErrorMessage)
		dataCh <- []byte(`{"type":"response.created","sequence_number":0,"response":{"id":"resp-term"}}`)
		dataCh <- []byte(`{"type":"response.metadata","sequence_number":1,"metadata":{}}`)
		dataCh <- []byte(`{"type":"error","sequence_number":2,"error":{"type":"invalid_request_error","code":400,"message":"bad input"}}`)
		close(dataCh)
		close(errCh)

		h := NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil))
		_, _, _, _, errFwd := h.forwardResponsesWebsocket(c, writer, func(...any) {}, dataCh, errCh, nil, "sess-seq-term-err")
		if errFwd != nil && !errors.Is(errFwd, websocket.ErrCloseSent) {
			serverDone <- errFwd
			return
		}
		serverDone <- nil
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	conn, resp, errDial := websocket.DefaultDialer.Dial(wsURL, http.Header{"User-Agent": []string{"standard-client/1.0"}})
	if resp != nil && resp.Body != nil {
		defer func() {
			if errClose := resp.Body.Close(); errClose != nil {
				t.Errorf("close handshake body: %v", errClose)
			}
		}()
	}
	if errDial != nil {
		t.Fatalf("dial websocket: %v", errDial)
	}
	defer func() {
		if errClose := conn.Close(); errClose != nil && !isWebsocketConnectionClosedError(errClose) {
			t.Errorf("close client websocket: %v", errClose)
		}
	}()

	var got []responsesSequenceEvent
	for {
		_, payload, errRead := conn.ReadMessage()
		if errRead != nil {
			break
		}
		seqNode := ojson.GetBytesNoCopy(payload, "sequence_number")
		got = append(got, responsesSequenceEvent{
			EventType: ojson.GetBytesNoCopy(payload, "type").String(),
			Seq:       seqNode.Int(),
			HasSeq:    seqNode.Exists() && seqNode.Type == ojson.Number,
			Payload:   bytes.Clone(payload),
		})
	}

	if errSrv := <-serverDone; errSrv != nil {
		t.Fatalf("server forward error: %v", errSrv)
	}

	assertEventSequences(t, got,
		[]string{"response.created", "error"},
		[]int64{0, 1},
	)
	if codeNode := ojson.GetBytesNoCopy(got[1].Payload, "error.code"); codeNode.Type != ojson.String || codeNode.String() != "400" {
		t.Fatalf("normalized error.code = (%v, %q), want (String, %q); payload=%s", codeNode.Type, codeNode.String(), "400", got[1].Payload)
	}
}
