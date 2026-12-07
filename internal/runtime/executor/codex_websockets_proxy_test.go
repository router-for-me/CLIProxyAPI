package executor

import (
	"context"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// An https:// proxy is reached over TLS. gorilla/websocket v1.5.3 refuses the scheme
// itself ("proxy: unknown scheme: https"), so the dialer tunnels through proxyutil's
// CONNECT dialer, which opens TLS to the proxy before the CONNECT.
func TestNewProxyAwareWebsocketDialerHTTPSProxyOpensTLS(t *testing.T) {
	listener, errListen := net.Listen("tcp", "127.0.0.1:0")
	if errListen != nil {
		t.Fatalf("net.Listen returned error: %v", errListen)
	}
	defer func() {
		if errClose := listener.Close(); errClose != nil {
			t.Errorf("listener.Close returned error: %v", errClose)
		}
	}()

	firstByte := make(chan byte, 1)
	go func() {
		defer close(firstByte)
		conn, errAccept := listener.Accept()
		if errAccept != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		buf := make([]byte, 1)
		if _, errRead := io.ReadFull(conn, buf); errRead == nil {
			firstByte <- buf[0]
		}
	}()

	cfg := &config.Config{}
	cfg.ProxyURL = "https://user:pass@" + listener.Addr().String()
	dialer := newProxyAwareWebsocketDialer(context.Background(), cfg, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, _, errDial := dialer.DialContext(ctx, "wss://chatgpt.example.com/backend-api/codex/responses", nil)
	if errDial == nil {
		t.Fatal("DialContext succeeded through a proxy that closes after the first byte")
	}
	if strings.Contains(errDial.Error(), "unknown scheme") {
		t.Fatalf("DialContext error = %v, want the https proxy to be dialed", errDial)
	}
	if b, ok := <-firstByte; !ok || b != 0x16 {
		t.Fatalf("first byte at the proxy = %#x (received %v), want 0x16 (TLS handshake)", b, ok)
	}
}
