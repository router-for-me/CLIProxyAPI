package executor

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
)

// pongBackpressureConn stalls a real frame write while Gorilla holds its write lock.
type pongBackpressureConn struct {
	net.Conn
	blocked   atomic.Bool
	entered   chan struct{}
	release   chan struct{}
	closed    chan struct{}
	enterOnce sync.Once
	closeOnce sync.Once
}

func (c *pongBackpressureConn) Write(p []byte) (int, error) {
	if c.blocked.Load() {
		c.enterOnce.Do(func() { close(c.entered) })
		select {
		case <-c.release:
		case <-c.closed:
			return 0, net.ErrClosed
		}
	}
	return c.Conn.Write(p)
}

func (c *pongBackpressureConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

func TestCodexWebsockets_PongSurvivesWriteBackpressure(t *testing.T) {
	for _, persistent := range []bool{true, false} {
		for _, disconnect := range []bool{false, true} {
			name := "persistent"
			if !persistent {
				name = "raw"
			}
			if disconnect {
				name += "/close"
			} else {
				name += "/resume"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				pongReceived := make(chan string, 1)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
					if err != nil {
						t.Errorf("upgrade: %v", err)
						return
					}
					defer func() { _ = conn.Close() }()
					conn.SetPongHandler(func(data string) error {
						pongReceived <- data
						return nil
					})
					for {
						if _, _, errRead := conn.ReadMessage(); errRead != nil {
							return
						}
					}
				}))
				defer server.Close()
				var transport *pongBackpressureConn
				dialer := websocket.Dialer{NetDialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
					conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
					if err != nil {
						return nil, err
					}
					transport = &pongBackpressureConn{Conn: conn, entered: make(chan struct{}), release: make(chan struct{}), closed: make(chan struct{})}
					return transport, nil
				}}
				conn, _, err := dialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = conn.Close() }()
				sess := &codexWebsocketSession{sessionID: "pong-backpressure"}
				if persistent {
					sess.configureConn(conn)
				} else {
					configureRawCodexWebsocketConn(conn, "test", server.URL)
				}
				transport.blocked.Store(true)
				writeDone := make(chan error, 1)
				go func() {
					writeDone <- sess.writeMessage(conn, websocket.TextMessage, []byte(strings.Repeat("x", 128*1024)))
				}()
				select {
				case <-transport.entered:
				case <-time.After(5 * time.Second):
					t.Fatal("data frame did not reach the blocked network write")
				}
				pongDone := make(chan error, 1)
				go func() { pongDone <- conn.PingHandler()("backpressure-ping") }()
				if disconnect {
					if errClose := conn.Close(); errClose != nil {
						t.Fatal(errClose)
					}
				} else {
					// Exercise the former real ten-second deadline, not a pause between frames.
					select {
					case errPong := <-pongDone:
						t.Fatalf("pong returned while the data frame held the lock: %v", errPong)
					case <-time.After(11 * time.Second):
					}
					close(transport.release)
				}
				for _, result := range []<-chan error{writeDone, pongDone} {
					select {
					case errResult := <-result:
						if (errResult != nil) != disconnect {
							t.Fatalf("disconnect=%v, unexpected write result: %v", disconnect, errResult)
						}
					case <-time.After(5 * time.Second):
						t.Fatal("write did not exit after transport resumed or closed")
					}
				}
				if !disconnect {
					select {
					case got := <-pongReceived:
						if got != "backpressure-ping" {
							t.Fatalf("unexpected pong: %q", got)
						}
					case <-time.After(5 * time.Second):
						t.Fatal("server did not receive pong after backpressure cleared")
					}
				}
			})
		}
	}
}

func TestCodexWebsockets_ActivityPingDoesNotBlockReads(t *testing.T) {
	for _, persistent := range []bool{true, false} {
		name := "raw"
		if persistent {
			name = "persistent"
		}
		t.Run(name, func(t *testing.T) {
			serverConn := make(chan *websocket.Conn, 1)
			pongReceived := make(chan struct{}, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer func() { _ = conn.Close() }()
				conn.SetPongHandler(func(string) error { pongReceived <- struct{}{}; return nil })
				serverConn <- conn
				for {
					if _, _, errRead := conn.ReadMessage(); errRead != nil {
						return
					}
				}
			}))
			defer server.Close()
			var transport *pongBackpressureConn
			var activity *helps.WebsocketActivityConn
			dialer := websocket.Dialer{NetDialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				raw, err := (&net.Dialer{}).DialContext(ctx, network, address)
				if err != nil {
					return nil, err
				}
				transport = &pongBackpressureConn{Conn: raw, entered: make(chan struct{}), release: make(chan struct{}), closed: make(chan struct{})}
				activity = helps.NewWebsocketActivityConn(transport)
				return activity, nil
			}}
			conn, _, err := dialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close() }()
			activity.Start(time.Minute, 10*time.Second)
			sess := &codexWebsocketSession{sessionID: "read-during-pong"}
			if persistent {
				sess.configureConn(conn)
			} else {
				configureRawCodexWebsocketConn(conn, "test", server.URL)
			}
			transport.blocked.Store(true)
			writeDone := make(chan error, 1)
			go func() { writeDone <- sess.writeMessage(conn, websocket.TextMessage, []byte("upload")) }()
			select {
			case <-transport.entered:
			case <-time.After(5 * time.Second):
				t.Fatal("write not blocked")
			}
			upstream := <-serverConn
			if err := upstream.WriteControl(websocket.PingMessage, []byte("ping"), time.Now().Add(time.Second)); err != nil {
				t.Fatal(err)
			}
			if err := upstream.WriteMessage(websocket.TextMessage, []byte("incoming activity")); err != nil {
				t.Fatal(err)
			}
			readDone := make(chan error, 1)
			go func() {
				_, payload, err := conn.ReadMessage()
				if err == nil && string(payload) != "incoming activity" {
					t.Errorf("unexpected payload %q", payload)
				}
				readDone <- err
			}()
			select {
			case err := <-readDone:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("pending pong blocked incoming data")
			}
			close(transport.release)
			select {
			case err := <-writeDone:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("upload remained blocked")
			}
			select {
			case <-pongReceived:
			case <-time.After(5 * time.Second):
				t.Fatal("pong was not delivered")
			}
		})
	}
}
