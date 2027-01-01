package proxyutil

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/gorilla/websocket"
)

// A WSS dial through an HTTPS proxy needs two independent TLS handshakes.
// The tunnel must outlive the dial context and keep proxy credentials off the upgrade.
func TestBuildDialerWebSocketThroughHTTPSProxy(t *testing.T) {
	t.Parallel()

	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Proxy-Authorization") != "" {
			t.Error("received proxy credentials at the WebSocket origin")
		}
		var upgrader websocket.Upgrader
		ws, errUpgrade := upgrader.Upgrade(w, r, nil)
		if errUpgrade != nil {
			t.Errorf("upgrade: %v", errUpgrade)
			return
		}
		defer func() { _ = ws.Close() }()
		kind, msg, errRead := ws.ReadMessage()
		if errRead != nil {
			t.Errorf("read at origin: %v", errRead)
			return
		}
		if errWrite := ws.WriteMessage(kind, msg); errWrite != nil {
			t.Errorf("echo: %v", errWrite)
		}
	}))
	defer origin.Close()
	target := origin.Listener.Addr().String()

	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("user:pass"))
	var connected atomic.Bool
	proxy := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Host != target || r.Header.Get("Proxy-Authorization") != wantAuth {
			http.Error(w, "expected authenticated CONNECT to origin", http.StatusProxyAuthRequired)
			return
		}
		upstream, errDial := (&net.Dialer{}).DialContext(r.Context(), "tcp", target)
		if errDial != nil {
			t.Errorf("connect to origin: %v", errDial)
			return
		}
		client, buffered, errHijack := http.NewResponseController(w).Hijack()
		if errHijack != nil {
			_ = upstream.Close()
			t.Errorf("hijack: %v", errHijack)
			return
		}
		connected.Store(true)
		if _, errWrite := io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); errWrite != nil {
			_ = client.Close()
			_ = upstream.Close()
			t.Errorf("CONNECT response: %v", errWrite)
			return
		}
		// Close both halves when either side exits, including a failed inner TLS handshake.
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = io.Copy(upstream, buffered.Reader)
			_ = upstream.Close()
		}()
		_, _ = io.Copy(client, upstream)
		_ = client.Close()
		<-done
	}))
	proxy.TLS = &tls.Config{Certificates: []tls.Certificate{newTestCertificate(t)}}
	proxy.StartTLS()
	defer proxy.Close()

	proxyURL := url.URL{Scheme: "https", Host: proxy.Listener.Addr().String(), User: url.UserPassword("user", "pass")}
	dialer, _, errBuild := BuildDialer(proxyURL.String())
	if errBuild != nil {
		t.Fatalf("BuildDialer: %v", errBuild)
	}
	tunnel, ok := dialer.(*httpConnectDialer)
	if !ok {
		t.Fatalf("dialer type = %T, want *httpConnectDialer", dialer)
	}
	roots := x509.NewCertPool()
	roots.AddCert(proxy.Certificate())
	tunnel.tlsConfig = &tls.Config{RootCAs: roots}
	originRoots := x509.NewCertPool()
	originRoots.AddCert(origin.Certificate())
	wsDialer := websocket.Dialer{
		NetDialContext:  tunnel.DialContext,
		TLSClientConfig: &tls.Config{RootCAs: originRoots},
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	ws, _, errDial := wsDialer.DialContext(ctx, "wss://"+target+"/echo", nil)
	cancel()
	if errDial != nil {
		t.Fatalf("dial WebSocket: %v", errDial)
	}
	defer func() { _ = ws.Close() }()
	// Only the echo is bounded here; the dial context has already been canceled.
	if errDeadline := ws.SetReadDeadline(time.Now().Add(5 * time.Second)); errDeadline != nil {
		t.Fatalf("set echo read deadline: %v", errDeadline)
	}
	if !connected.Load() {
		t.Fatal("WebSocket bypassed the HTTPS proxy")
	}
	if errWrite := ws.WriteMessage(websocket.TextMessage, []byte("ping")); errWrite != nil {
		t.Fatalf("write after dial context cancellation: %v", errWrite)
	}
	kind, msg, errRead := ws.ReadMessage()
	if errRead != nil || kind != websocket.TextMessage || string(msg) != "ping" {
		t.Fatalf("echo = (%d, %q, %v), want text ping", kind, msg, errRead)
	}
}
