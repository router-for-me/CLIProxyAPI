package executor

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
)

// compressionFrameRecorder observes the first WebSocket frame after HTTP hijacking.
type compressionFrameRecorder struct {
	net.Conn
	firstByte chan byte
	once      sync.Once
}

func (c *compressionFrameRecorder) Read(data []byte) (int, error) {
	n, errRead := c.Conn.Read(data)
	if n > 0 {
		c.once.Do(func() { c.firstByte <- data[0] })
	}
	return n, errRead
}

type compressionHijackRecorder struct {
	http.ResponseWriter
	firstByte chan byte
}

func (w *compressionHijackRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, buffered, errHijack := w.ResponseWriter.(http.Hijacker).Hijack()
	if errHijack != nil {
		return nil, nil, errHijack
	}
	recorder := &compressionFrameRecorder{Conn: conn, firstByte: w.firstByte}
	return recorder, bufio.NewReadWriter(bufio.NewReader(recorder), buffered.Writer), nil
}

func TestWebsocketCompressionRoundTrip(t *testing.T) {
	enabled, disabled := true, false
	for _, provider := range []string{"codex", "xai"} {
		for _, tc := range []struct {
			name string
			cfg  *config.Config
			want bool
		}{
			{name: "nil_config", want: true},
			{name: "default", cfg: &config.Config{}, want: true},
			{name: "enabled", cfg: &config.Config{Codex: config.CodexConfig{WebsocketCompression: &enabled}}, want: true},
			{name: "disabled", cfg: &config.Config{Codex: config.CodexConfig{WebsocketCompression: &disabled}}},
		} {
			t.Run(provider+"/"+tc.name, func(t *testing.T) {
				firstByte := make(chan byte, 1)
				serverErr := make(chan error, 1)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					upgrader := websocket.Upgrader{EnableCompression: true, ReadBufferSize: 1024}
					conn, errUpgrade := upgrader.Upgrade(&compressionHijackRecorder{ResponseWriter: w, firstByte: firstByte}, r, nil)
					if errUpgrade != nil {
						serverErr <- errUpgrade
						return
					}
					defer func() {
						if errClose := conn.Close(); errClose != nil {
							log.Errorf("close compression test server websocket: %v", errClose)
						}
					}()
					messageType, payload, errReadMessage := conn.ReadMessage()
					if errReadMessage != nil {
						serverErr <- errReadMessage
						return
					}
					serverErr <- conn.WriteMessage(messageType, payload)
				}))
				defer server.Close()
				wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
				auth := &cliproxyauth.Auth{ProxyURL: "direct"}
				var conn *websocket.Conn
				var closer *websocketConnectionCloser
				var response *http.Response
				var errDial error
				if provider == "codex" {
					conn, closer, response, errDial = NewCodexWebsocketsExecutor(tc.cfg).dialCodexWebsocket(context.Background(), auth, wsURL, nil)
				} else {
					conn, closer, response, errDial = NewXAIWebsocketsExecutor(tc.cfg).dialXAIWebsocket(context.Background(), auth, wsURL, nil)
				}
				if errDial != nil {
					t.Fatal(errDial)
				}
				defer func() {
					if errClose := closer.Close(); errClose != nil {
						log.Errorf("close compression test client websocket: %v", errClose)
					}
				}()
				if !strings.Contains(response.Header.Get("Sec-WebSocket-Extensions"), "permessage-deflate") {
					t.Fatal("compression was not negotiated")
				}
				payload := make([]byte, 96*1024)
				random := rand.New(rand.NewSource(6905))
				for i := range payload {
					payload[i] = byte(' ' + random.Intn(95))
				}
				if errWriteMessage := conn.WriteMessage(websocket.TextMessage, payload); errWriteMessage != nil {
					t.Fatal(errWriteMessage)
				}
				_, echoed, errReadMessage := conn.ReadMessage()
				if errReadMessage != nil {
					t.Fatal(errReadMessage)
				}
				if !bytes.Equal(echoed, payload) {
					t.Fatal("large payload echo differs")
				}
				if errServer := <-serverErr; errServer != nil {
					t.Fatal(errServer)
				}
				if got := (<-firstByte)&0x40 != 0; got != tc.want {
					t.Fatalf("frame RSV1 = %v, want %v", got, tc.want)
				}
			})
		}
	}
}

func TestClassifyCodexWebsocketTeardown(t *testing.T) {
	for _, tc := range []struct {
		name     string
		err      error
		teardown bool
	}{
		{"close 1000", &websocket.CloseError{Code: websocket.CloseNormalClosure}, true},
		{"close 1001", &websocket.CloseError{Code: websocket.CloseGoingAway}, true},
		{"close 1012", &websocket.CloseError{Code: websocket.CloseServiceRestart}, true},
		{"close 1008", &websocket.CloseError{Code: websocket.ClosePolicyViolation}, false},
		{"close 1009", &websocket.CloseError{Code: websocket.CloseMessageTooBig}, false},
		{"other", errors.New("boom"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			idle := classifyCodexWebsocketTeardown(tc.err, false)
			inFlight := classifyCodexWebsocketTeardown(tc.err, true)
			if !tc.teardown {
				if idle != tc.err || inFlight != tc.err {
					t.Fatalf("non-teardown error was reclassified: idle=%v in_flight=%v", idle, inFlight)
				}
				return
			}
			if !cliproxyexecutor.IsUpstreamWebsocketIdleClose(idle) || cliproxyexecutor.IsUpstreamWebsocketTurnError(idle) {
				t.Fatalf("idle teardown = %T, want idle close", idle)
			}
			if !cliproxyexecutor.IsUpstreamWebsocketTurnError(inFlight) || cliproxyexecutor.IsUpstreamWebsocketIdleClose(inFlight) {
				t.Fatalf("in-flight teardown = %T, want turn error", inFlight)
			}
			if !errors.Is(idle, tc.err) || !errors.Is(inFlight, tc.err) {
				t.Fatal("classification must keep the cause")
			}
		})
	}
	// A loss already classified as a turn error keeps its classification.
	turnErr := codexWebsocketTurnTransportError(&websocket.CloseError{Code: websocket.CloseAbnormalClosure})
	if got := classifyCodexWebsocketTeardown(turnErr, false); got != turnErr {
		t.Fatalf("turn error reclassified as %T", got)
	}
}

// A follow-up write that fails after the peer's close must keep the peer's close code.
func TestCodexWebsocketPeerCloseKeepsCloseCode(t *testing.T) {
	for _, tc := range []struct {
		code int
		lost bool
	}{
		{websocket.CloseNormalClosure, true},
		{websocket.CloseServiceRestart, true},
		{websocket.ClosePolicyViolation, false},
	} {
		sess, conn := &codexWebsocketSession{}, &websocket.Conn{}
		sess.resetUpstreamDisconnectError(conn)
		sess.setUpstreamDisconnectError(conn, &websocket.CloseError{Code: tc.code})
		got := codexWebsocketPeerClose(sess, conn, websocket.ErrCloseSent)
		if !websocket.IsCloseError(got, tc.code) {
			t.Errorf("close %d became %v", tc.code, got)
		}
		if lost := codexWebsocketPeerTeardown(got); lost != tc.lost {
			t.Errorf("close %d lost=%t, want %t", tc.code, lost, tc.lost)
		}
	}
}

// A turn that starts while the reader records an idle close must always see a lost turn.
func TestCodexWebsocketActivateRacingReadError(t *testing.T) {
	for i := 0; i < 5000; i++ {
		conn := &websocket.Conn{}
		sess := &codexWebsocketSession{conn: conn, recoverTransport: true}
		start, recorded := make(chan struct{}), make(chan error, 1)
		go func() {
			<-start
			recorded <- sess.markReadError(conn, &websocket.CloseError{Code: websocket.CloseNormalClosure})
		}()
		close(start)
		ch := sess.activate(conn)
		errRead := <-recorded
		if active, _ := sess.activeForConn(conn); active == nil {
			errRead = (<-ch).err
		}
		if !cliproxyexecutor.IsUpstreamWebsocketTurnError(errRead) {
			t.Fatalf("iteration %d: turn got %T, want turn error", i, errRead)
		}
	}
}
