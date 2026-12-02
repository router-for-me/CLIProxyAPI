package wsrelay

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestManager_NonStreamReturnsPartialResponseOnRelayFailure(t *testing.T) {
	const (
		part1 = `{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]}}],`
		part2 = `"usageMetadata":{"promptTokenCount":7,"candidatesTokenCount":3,"totalTokenCount":10}}`
	)

	tests := []struct {
		name           string
		mode           string
		wantBody       string
		wantStreamBody string
		wantStatus     int
		wantErrContain string
	}{
		{
			name:           "relay error after chunks",
			mode:           "error_after_chunks",
			wantBody:       part1 + part2,
			wantStatus:     http.StatusCreated,
			wantErrContain: "relay lost the upstream connection",
		},
		{
			name:           "socket close after chunks",
			mode:           "close_after_chunks",
			wantBody:       part1 + part2,
			wantStatus:     http.StatusCreated,
			wantErrContain: "unexpected EOF",
		},
		{
			name:           "relay error before any chunks",
			mode:           "error_before_chunks",
			wantBody:       "",
			wantStatus:     0,
			wantErrContain: "upstream unreachable",
		},
		{
			name:           "context canceled after chunks",
			mode:           "cancel_after_chunks",
			wantBody:       part1 + part2,
			wantStatus:     http.StatusCreated,
			wantErrContain: context.Canceled.Error(),
		},
		{
			name:           "non-2xx http_resp after chunks preserves stream body",
			mode:           "http_resp_error_after_chunks",
			wantBody:       `{"error":{"message":"upstream failed"}}`,
			wantStreamBody: part1 + part2,
			wantStatus:     http.StatusBadGateway,
			wantErrContain: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			const provider = "aistudio-nonstream-partial"
			connected := make(chan struct{})
			var connectedOnce sync.Once
			relay := NewManager(Options{
				ProviderFactory: func(*http.Request) (string, error) { return provider, nil },
				OnConnected: func(p string) {
					if p == provider {
						connectedOnce.Do(func() { close(connected) })
					}
				},
			})
			server := httptest.NewServer(relay.Handler())
			defer server.Close()
			defer func() {
				if errStop := relay.Stop(context.Background()); errStop != nil {
					t.Errorf("relay stop error = %v", errStop)
				}
			}()

			wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + relay.Path()
			conn, _, errDial := websocket.DefaultDialer.Dial(wsURL, nil)
			if errDial != nil {
				t.Fatalf("dial websocket: %v", errDial)
			}
			var closedConn atomic.Bool
			closeClientConn := func() {
				if closedConn.CompareAndSwap(false, true) {
					_ = conn.Close()
				}
			}
			defer closeClientConn()

			select {
			case <-connected:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for relay connection")
			}

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			chunksDispatched := make(chan struct{})
			var chunksDispatchedOnce sync.Once
			signalDispatched := func() { chunksDispatchedOnce.Do(func() { close(chunksDispatched) }) }
			clientDone := make(chan error, 1)
			go func() {
				var clientErr error
				defer func() {
					signalDispatched()
					if clientErr != nil {
						closeClientConn()
						cancel()
					}
					clientDone <- clientErr
				}()
				deadline := time.Now().Add(5 * time.Second)
				if errDeadline := conn.SetReadDeadline(deadline); errDeadline != nil {
					clientErr = errDeadline
					return
				}
				if errDeadline := conn.SetWriteDeadline(deadline); errDeadline != nil {
					clientErr = errDeadline
					return
				}
				var msg Message
				if errRead := conn.ReadJSON(&msg); errRead != nil {
					clientErr = errRead
					return
				}
				write := func(msgType string, payload map[string]any) error {
					return conn.WriteJSON(Message{ID: msg.ID, Type: msgType, Payload: payload})
				}
				if tc.mode == "error_before_chunks" {
					clientErr = write(MessageTypeError, map[string]any{
						"error":  "upstream unreachable",
						"status": float64(http.StatusBadGateway),
					})
					return
				}
				if errWrite := write(MessageTypeStreamStart, map[string]any{
					"status":  float64(http.StatusCreated),
					"headers": map[string]any{"Content-Type": "application/json"},
				}); errWrite != nil {
					clientErr = errWrite
					return
				}
				if errWrite := write(MessageTypeStreamChunk, map[string]any{"data": part1}); errWrite != nil {
					clientErr = errWrite
					return
				}
				if errWrite := write(MessageTypeStreamChunk, map[string]any{"data": part2}); errWrite != nil {
					clientErr = errWrite
					return
				}
				switch tc.mode {
				case "error_after_chunks":
					clientErr = write(MessageTypeError, map[string]any{
						"error":  "relay lost the upstream connection",
						"status": float64(http.StatusBadGateway),
					})
				case "close_after_chunks":
					closedConn.Store(true)
					clientErr = conn.UnderlyingConn().Close()
				case "http_resp_error_after_chunks":
					clientErr = write(MessageTypeHTTPResp, map[string]any{
						"status":  float64(http.StatusBadGateway),
						"headers": map[string]any{"Content-Type": "application/json"},
						"body":    `{"error":{"message":"upstream failed"}}`,
					})
				case "cancel_after_chunks":
					// Use a ping/pong barrier so chunks are dispatched into respCh before cancel.
					if errPing := conn.WriteJSON(Message{ID: "sync-ping", Type: MessageTypePing}); errPing != nil {
						clientErr = errPing
						return
					}
					var pong Message
					if errPong := conn.ReadJSON(&pong); errPong != nil {
						clientErr = errPong
						return
					}
					signalDispatched()
				}
			}()

			var cancelWG sync.WaitGroup
			if tc.mode == "cancel_after_chunks" {
				cancelWG.Add(1)
				go func() {
					defer cancelWG.Done()
					select {
					case <-chunksDispatched:
					case <-t.Context().Done():
						return
					}
					// Cancel immediately once chunks are dispatched into respCh (without waiting
					// for NonStream to drain) to exercise cancellation racing with queued data.
					cancel()
				}()
			}

			resp, errNonStream := relay.NonStream(ctx, provider, &HTTPRequest{
				Method: http.MethodPost,
				URL:    "https://example.com/v1beta/models/gemini-2.5-flash:generateContent",
				Body:   []byte("{}"),
			})
			select {
			case errClient := <-clientDone:
				if errClient != nil {
					closeClientConn()
					cancelWG.Wait()
					t.Fatalf("relay client error = %v", errClient)
				}
			case <-time.After(5 * time.Second):
				closeClientConn()
				cancelWG.Wait()
				t.Fatal("timed out waiting for relay client goroutine")
			}
			cancelWG.Wait()

			if tc.wantErrContain != "" {
				if errNonStream == nil {
					t.Fatal("NonStream() error = nil, want non-nil error")
				}
				if !strings.Contains(errNonStream.Error(), tc.wantErrContain) {
					t.Fatalf("NonStream() error = %q, want substring %q", errNonStream.Error(), tc.wantErrContain)
				}
			} else if errNonStream != nil {
				t.Fatalf("NonStream() error = %v, want nil", errNonStream)
			}
			if tc.wantBody == "" {
				if resp != nil {
					t.Fatalf("NonStream() resp = %+v, want nil when no chunks were received", resp)
				}
				return
			}
			if resp == nil {
				t.Fatalf("NonStream() resp = nil on error %v, want response with body %q", errNonStream, tc.wantBody)
			}
			if resp.Status != tc.wantStatus {
				t.Fatalf("NonStream() resp.Status = %d, want %d", resp.Status, tc.wantStatus)
			}
			if string(resp.Body) != tc.wantBody {
				t.Fatalf("NonStream() resp.Body = %q, want %q", string(resp.Body), tc.wantBody)
			}
			if string(resp.StreamBody) != tc.wantStreamBody {
				t.Fatalf("NonStream() resp.StreamBody = %q, want %q", string(resp.StreamBody), tc.wantStreamBody)
			}
		})
	}
}

func TestManager_NonStreamCancelDrainsAlreadyQueuedChunksDeterministically(t *testing.T) {
	// Repeat across iterations to verify that select scheduling cannot drop already-queued chunks
	// when ctx.Done() is closed concurrently with respCh holding buffered chunks.
	const (
		part1 = `{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]}}],`
		part2 = `"usageMetadata":{"promptTokenCount":7,"candidatesTokenCount":3,"totalTokenCount":10}}`
	)
	for iter := 0; iter < 50; iter++ {
		respCh := make(chan Message, 4)
		respCh <- Message{Type: MessageTypeStreamStart, Payload: map[string]any{"status": float64(http.StatusCreated)}}
		respCh <- Message{Type: MessageTypeStreamChunk, Payload: map[string]any{"data": part1}}
		respCh <- Message{Type: MessageTypeStreamChunk, Payload: map[string]any{"data": part2}}

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		resp, errConsume := consumeNonStreamChannel(ctx, respCh)
		if !errors.Is(errConsume, context.Canceled) {
			t.Fatalf("iter %d: error = %v, want context.Canceled", iter, errConsume)
		}
		if resp == nil || string(resp.Body) != part1+part2 || resp.Status != http.StatusCreated {
			t.Fatalf("iter %d: resp = %+v, want status=201 body=%q", iter, resp, part1+part2)
		}
	}
}
