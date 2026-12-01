package api

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func startDrainTestServer(t *testing.T) (*Server, string) {
	t.Helper()
	cfg := parseTestServerConfigYAML(t, "config-version: 8\naccess:\n  api-keys:\n    - test-key\nmanagement:\n  secret-key: mgmt-secret\n")
	srv := newTestServerWithConfig(t, cfg)
	srv.engine.GET("/drain-test-stream", func(c *gin.Context) {
		c.Header("Content-Type", "text/event-stream")
		for i := 1; i <= 10; i++ {
			fmt.Fprintf(c.Writer, "data: %d\n\n", i)
			c.Writer.Flush()
			time.Sleep(50 * time.Millisecond)
		}
		fmt.Fprint(c.Writer, "data: [DONE]\n\n")
	})
	listener, errListen := net.Listen("tcp", "127.0.0.1:0")
	if errListen != nil {
		t.Fatal(errListen)
	}
	muxLn := newMuxListener(listener.Addr(), 1024)
	srv.listenerMu.Lock()
	srv.muxBaseListener = listener
	srv.muxHTTPListener = muxLn
	srv.listenerMu.Unlock()
	go func() { _ = srv.acceptMuxConnections(listener, muxLn) }()
	go func() { _ = srv.server.Serve(muxLn) }()
	t.Cleanup(func() {
		_ = listener.Close()
		_ = muxLn.Close()
		_ = srv.server.Close()
	})
	return srv, listener.Addr().String()
}

func TestHealthzReportsDraining(t *testing.T) {
	srv, addr := startDrainTestServer(t)
	client := &http.Client{Timeout: 2 * time.Second}
	for _, want := range []int{http.StatusOK, http.StatusServiceUnavailable} {
		if want == http.StatusServiceUnavailable {
			srv.BeginDrain()
		}
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			req, _ := http.NewRequest(method, "http://"+addr+"/healthz", nil)
			resp, errDo := client.Do(req)
			if errDo != nil {
				t.Fatal(errDo)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != want {
				t.Fatalf("%s /healthz = %d, want %d", method, resp.StatusCode, want)
			}
		}
	}
}

func TestDrainFinishesInFlightStreamAndRejectsNewConnections(t *testing.T) {
	srv, addr := startDrainTestServer(t)

	// An established Redis-protocol connection, as Home keeps for usage collection.
	resp, errDial := net.DialTimeout("tcp", addr, time.Second)
	if errDial != nil {
		t.Fatal(errDial)
	}
	defer resp.Close()
	if _, errWrite := resp.Write([]byte("*")); errWrite != nil {
		t.Fatal(errWrite)
	}

	streamResp, errGet := http.Get("http://" + addr + "/drain-test-stream")
	if errGet != nil {
		t.Fatal(errGet)
	}
	defer streamResp.Body.Close()
	reader := bufio.NewReader(streamResp.Body)
	if line, errRead := reader.ReadString('\n'); errRead != nil || line != "data: 1\n" {
		t.Fatalf("first chunk = %q, %v", line, errRead)
	}

	drained := make(chan error, 1)
	go func() { drained <- srv.Drain(context.Background(), 5*time.Second) }()

	// New connections are refused once draining closes the listener.
	deadline := time.Now().Add(2 * time.Second)
	for {
		conn, errNew := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if errNew != nil {
			break
		}
		_ = conn.Close()
		if time.Now().After(deadline) {
			t.Fatal("listener still accepted connections while draining")
		}
		time.Sleep(10 * time.Millisecond)
	}

	var body strings.Builder
	for {
		line, errRead := reader.ReadString('\n')
		body.WriteString(line)
		if errRead != nil {
			break
		}
	}
	if !strings.Contains(body.String(), "data: 10\n") || !strings.Contains(body.String(), "data: [DONE]\n") {
		t.Fatalf("stream was cut during drain: %q", body.String())
	}
	select {
	case errDrain := <-drained:
		if errDrain != nil {
			t.Fatalf("Drain() = %v", errDrain)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Drain did not return after the stream finished")
	}

	// The Redis-protocol connection survives Drain; only Stop closes it.
	_ = resp.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	if _, errRead := resp.Read(make([]byte, 1)); !errors.Is(errRead, os.ErrDeadlineExceeded) {
		t.Fatalf("established RESP connection closed by Drain: %v", errRead)
	}
}
