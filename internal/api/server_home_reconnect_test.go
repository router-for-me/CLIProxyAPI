package api

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/home"
)

func TestHomeHeartbeatWaitsForReconnect(t *testing.T) {
	previous := home.Current()
	t.Cleanup(func() { home.SetCurrent(previous) })
	client, _, _ := newReadyHomeCatalogClient(t, "{}")
	engine := newHomeHeartbeatTestEngine()

	synctest.Test(t, func(t *testing.T) {
		stop := make(chan struct{})
		defer close(stop)
		home.PublishCurrent(client, stop)
		defer home.ClearCurrent()
		home.ClearCurrentIf(client)
		const limit = 256
		result := make(chan int, limit)
		for range limit {
			go func() {
				rec := httptest.NewRecorder()
				engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
				result <- rec.Code
			}()
		}
		synctest.Wait()
		if len(result) != 0 {
			t.Fatalf("%d requests returned before Home reconnected", len(result))
		}
		start := time.Now()
		overflow := httptest.NewRecorder()
		engine.ServeHTTP(overflow, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
		if overflow.Code != http.StatusServiceUnavailable || overflow.Body.Len() != 0 || time.Since(start) != 0 {
			t.Fatal("overflow request did not return an immediate empty 503")
		}

		home.PublishCurrent(client, stop)
		for range limit {
			if code := <-result; code != http.StatusNoContent {
				t.Fatalf("status after reconnect = %d, want 204", code)
			}
		}
	})
}

func TestHomeHeartbeatWaitExit(t *testing.T) {
	previous := home.Current()
	t.Cleanup(func() { home.SetCurrent(previous) })
	client, _, _ := newReadyHomeCatalogClient(t, "{}")
	for _, tc := range []struct {
		name string
		want int
		wait time.Duration
	}{
		{"deadline", http.StatusServiceUnavailable, 30 * time.Second},
		{"cancel", http.StatusServiceUnavailable, 0},
		{"subscriber stopped", http.StatusServiceUnavailable, 0},
		{"cleared", http.StatusServiceUnavailable, 0},
		{"never connected", http.StatusServiceUnavailable, 0},
		{"connected", http.StatusNoContent, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				stop, stopSubscriber := context.WithCancel(t.Context())
				defer stopSubscriber()
				defer home.ClearCurrent()
				if tc.name != "never connected" {
					home.PublishCurrent(client, stop.Done())
					if tc.name != "connected" {
						home.ClearCurrentIf(client)
					}
				}
				engine := newHomeHeartbeatTestEngine()
				start := time.Now()
				done := make(chan struct{})
				rec := httptest.NewRecorder()
				go func() {
					defer close(done)
					engine.ServeHTTP(rec, httptest.NewRequestWithContext(ctx, http.MethodGet, "/v1/models", nil))
				}()
				synctest.Wait()
				if tc.name == "cancel" || tc.name == "subscriber stopped" || tc.name == "cleared" {
					select {
					case <-done:
						t.Fatal("request stopped before cancellation")
					default:
					}
					if tc.name == "cancel" {
						cancel()
					} else if tc.name == "cleared" {
						home.ClearCurrent()
					} else {
						stopSubscriber()
					}
				}
				<-done
				if rec.Code != tc.want || rec.Body.Len() != 0 || time.Since(start) != tc.wait {
					t.Fatalf("status=%d body=%q delay=%s; want %d, empty, %s", rec.Code, rec.Body.String(), time.Since(start), tc.want, tc.wait)
				}
			})
		})
	}
}

func TestHomeHeartbeatWaitHTTP1Body(t *testing.T) {
	previous := home.Current()
	t.Cleanup(func() { home.SetCurrent(previous) })
	client, _, _ := newReadyHomeCatalogClient(t, "{}")
	const headers = "POST /v1/messages HTTP/1.1\r\nHost: test\r\nContent-Length: 8\r\n\r\n"
	const body = `{"x": 1}`
	for _, name := range []string{"reconnect", "disconnect during upload", "disconnect after complete upload"} {
		t.Run(name, func(t *testing.T) {
			stop := make(chan struct{})
			defer close(stop)
			home.PublishCurrent(client, stop)
			home.ClearCurrentIf(client)
			enteringWait, done := make(chan struct{}), make(chan struct{})
			dispatched := make(chan struct{}, 1)
			engine := newHomeHeartbeatTestEngine()
			engine.POST("/v1/messages", func(c *gin.Context) {
				body, errRead := io.ReadAll(c.Request.Body)
				if errRead != nil || c.Request.Context().Err() != nil {
					c.Status(http.StatusBadRequest)
					return
				}
				dispatched <- struct{}{}
				c.Data(http.StatusOK, "application/json", body)
			})
			serve := wrapUnconsumedRequestBodyHandler(engine)
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				ctx := &notifyDoneContext{Context: r.Context(), noticed: enteringWait}
				serve.ServeHTTP(w, r.WithContext(ctx))
			}))
			defer server.Close()
			if name == "disconnect after complete upload" {
				// Control when the server notices the socket closed, not when the peer closes it.
				resume := make(chan struct{})
				defer close(resume)
				server.Listener = &pauseAfterRequestListener{Listener: server.Listener, remaining: len(headers + body), resume: resume}
			}
			server.Start()
			conn, errDial := net.DialTimeout("tcp", server.Listener.Addr().String(), 3*time.Second)
			if errDial != nil {
				t.Fatal(errDial)
			}
			defer func() { _ = conn.Close() }()
			if errDeadline := conn.SetDeadline(time.Now().Add(3 * time.Second)); errDeadline != nil {
				t.Fatal(errDeadline)
			}
			request := headers
			if name == "disconnect after complete upload" {
				request += body
			}
			if _, errWrite := io.WriteString(conn, request); errWrite != nil {
				t.Fatal(errWrite)
			}
			select {
			case <-enteringWait:
			case <-done:
				t.Fatal("request returned before waiting")
			case <-time.After(3 * time.Second):
				t.Fatal("request did not start waiting with its body unread")
			}
			if name != "reconnect" {
				if errClose := conn.Close(); errClose != nil {
					t.Fatal(errClose)
				}
				select {
				case <-done:
					t.Fatal("HTTP/1 request finished without reconnecting or reaching the bound")
				default:
				}
				home.PublishCurrent(client, stop)
				if name == "disconnect after complete upload" {
					select {
					case <-dispatched:
					case <-time.After(3 * time.Second):
						t.Fatal("complete upload did not resume before the peer close was observed")
					}
					return
				}
				select {
				case <-done:
				case <-time.After(3 * time.Second):
					t.Fatal("server did not finish after Home reconnected")
				}
				if len(dispatched) != 0 {
					t.Fatal("request dispatched after an incomplete upload")
				}
				return
			}
			home.PublishCurrent(client, stop)
			if _, errWrite := io.WriteString(conn, body); errWrite != nil {
				t.Fatal(errWrite)
			}
			response, errResponse := http.ReadResponse(bufio.NewReader(conn), nil)
			if errResponse != nil {
				t.Fatal(errResponse)
			}
			defer func() { _ = response.Body.Close() }()
			responseBody, errRead := io.ReadAll(response.Body)
			if response.StatusCode != http.StatusOK || errRead != nil || string(responseBody) != body {
				t.Fatalf("status=%d body=%q error=%v; want 200 and original body", response.StatusCode, responseBody, errRead)
			}
		})
	}
}

type pauseAfterRequestListener struct {
	net.Listener
	remaining int
	resume    <-chan struct{}
}

func (l *pauseAfterRequestListener) Accept() (net.Conn, error) {
	conn, errAccept := l.Listener.Accept()
	if errAccept != nil {
		return nil, errAccept
	}
	return &pauseAfterRequestConn{Conn: conn, remaining: l.remaining, resume: l.resume}, nil
}

type pauseAfterRequestConn struct {
	net.Conn
	remaining int
	resume    <-chan struct{}
}

func (c *pauseAfterRequestConn) Read(p []byte) (int, error) {
	if c.remaining == 0 {
		<-c.resume
		return c.Conn.Read(p)
	}
	n, errRead := c.Conn.Read(p[:min(len(p), c.remaining)])
	c.remaining -= n
	return n, errRead
}

type notifyDoneContext struct {
	context.Context
	once    sync.Once
	noticed chan struct{}
}

func (c *notifyDoneContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.noticed) })
	return c.Context.Done()
}

func newHomeHeartbeatTestEngine() *gin.Engine {
	cfg := &config.Config{}
	cfg.Home.Enabled = true
	server := &Server{cfg: cfg}
	engine := gin.New()
	engine.Use(server.homeHeartbeatMiddleware())
	engine.GET("/v1/models", func(c *gin.Context) { c.Status(http.StatusNoContent) })
	return engine
}
