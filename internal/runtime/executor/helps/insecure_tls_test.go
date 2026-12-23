package helps

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"golang.org/x/net/http2"
)

func insecureTestAuth(id string, insecure bool) *cliproxyauth.Auth {
	attrs := map[string]string{"api_key": "test-key"}
	if insecure {
		attrs[cliproxyauth.AttributeInsecureTLS] = "true"
	}
	return &cliproxyauth.Auth{ID: id, Attributes: attrs}
}

func requestTLS(t *testing.T, client *http.Client, url string) error {
	t.Helper()
	resp, errGet := client.Get(url)
	if errGet != nil {
		return errGet
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			t.Errorf("close response body: %v", errClose)
		}
	}()
	_, errRead := io.Copy(io.Discard, resp.Body)
	return errRead
}

func TestNewProxyAwareHTTPClientInsecureTLSSelfSigned(t *testing.T) {
	t.Parallel()

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer server.Close()

	if err := requestTLS(t, NewProxyAwareHTTPClient(context.Background(), &config.Config{}, insecureTestAuth("tls-strict", false), 0), server.URL); err == nil {
		t.Fatal("insecure=false unexpectedly trusted a self-signed certificate")
	}
	if err := requestTLS(t, NewProxyAwareHTTPClient(context.Background(), &config.Config{}, insecureTestAuth("tls-insecure", true), 0), server.URL); err != nil {
		t.Fatalf("insecure=true failed against self-signed certificate: %v", err)
	}
	proxyAuth := insecureTestAuth("tls-direct-proxy", true)
	proxyAuth.ProxyURL = "direct"
	if err := requestTLS(t, NewProxyAwareHTTPClient(context.Background(), &config.Config{}, proxyAuth, 0), server.URL); err != nil {
		t.Fatalf("insecure=true with proxy-url failed: %v", err)
	}
}

func TestNewProxyAwareHTTPClientInsecureTLSPreservesTrustedCA(t *testing.T) {
	t.Parallel()

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer server.Close()

	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(base))

	if err := requestTLS(t, NewProxyAwareHTTPClient(ctx, &config.Config{}, insecureTestAuth("tls-ca-strict", false), 0), server.URL); err != nil {
		t.Fatalf("trusted CA request failed with insecure=false: %v", err)
	}
	client := NewProxyAwareHTTPClient(ctx, &config.Config{}, insecureTestAuth("tls-ca-insecure", true), 0)
	configured, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport type = %T, want *http.Transport", client.Transport)
	}
	if configured == base {
		t.Fatal("insecure TLS reused the shared transport")
	}
	if configured.TLSClientConfig == nil || !configured.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("InsecureSkipVerify = false, want true")
	}
	if configured.TLSClientConfig.MinVersion != tls.VersionTLS12 {
		t.Fatalf("MinVersion = %d, want %d", configured.TLSClientConfig.MinVersion, tls.VersionTLS12)
	}
	if configured.TLSClientConfig.RootCAs == nil {
		t.Fatal("RootCAs was dropped")
	}
	if base.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("shared TLS config was mutated")
	}
	if err := requestTLS(t, client, server.URL); err != nil {
		t.Fatalf("trusted CA request failed with insecure=true: %v", err)
	}
}

func TestInsecureTLSDoesNotShareHTTP2PoolWithClonedTransport(t *testing.T) {
	ResetProxyTransports()
	t.Cleanup(ResetProxyTransports)

	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()

	base := http.DefaultTransport.(*http.Transport).Clone()
	if errConfigure := http2.ConfigureTransport(base); errConfigure != nil {
		t.Fatalf("http2.ConfigureTransport() error = %v", errConfigure)
	}
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(base))
	strict := NewProxyAwareHTTPClient(ctx, &config.Config{}, insecureTestAuth("h2-strict-before", false), 0)
	if err := requestTLS(t, strict, server.URL); err == nil {
		t.Fatal("strict HTTP/2 client unexpectedly trusted self-signed certificate before insecure request")
	}
	insecure := NewProxyAwareHTTPClient(ctx, &config.Config{}, insecureTestAuth("h2-insecure", true), 0)
	if err := requestTLS(t, insecure, server.URL); err != nil {
		t.Fatalf("insecure HTTP/2 client failed: %v", err)
	}
	strictAfter := NewProxyAwareHTTPClient(ctx, &config.Config{}, insecureTestAuth("h2-strict-after", false), 0)
	if err := requestTLS(t, strictAfter, server.URL); err == nil {
		t.Fatal("strict HTTP/2 client reused connection from insecure clone pool")
	}
}

func TestNewProxyAwareHTTPClientReusesInsecureInjectedTransport(t *testing.T) {
	ResetProxyTransports()
	t.Cleanup(ResetProxyTransports)

	var newConnections atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			newConnections.Add(1)
		}
	}
	server.StartTLS()
	defer server.Close()

	base := http.DefaultTransport.(*http.Transport).Clone()
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(base))
	firstClient := NewProxyAwareHTTPClient(ctx, &config.Config{}, insecureTestAuth("injected-insecure-1", true), 0)
	secondClient := NewProxyAwareHTTPClient(ctx, &config.Config{}, insecureTestAuth("injected-insecure-2", true), 0)
	if firstClient.Transport != secondClient.Transport {
		t.Fatalf("injected insecure transport was cloned per request: %T %p != %T %p", firstClient.Transport, firstClient.Transport, secondClient.Transport, secondClient.Transport)
	}
	for range 3 {
		if err := requestTLS(t, NewProxyAwareHTTPClient(ctx, &config.Config{}, insecureTestAuth("injected-insecure-request", true), 0), server.URL); err != nil {
			t.Fatalf("insecure injected transport request failed: %v", err)
		}
	}
	if got := newConnections.Load(); got != 1 {
		t.Fatalf("new TLS connections = %d, want 1 (connection pool not reused)", got)
	}
	if base.TLSClientConfig != nil && base.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("source injected transport was mutated")
	}
}

func TestNewProxyAwareHTTPClientReusesInsecureDefaultTransport(t *testing.T) {
	ResetProxyTransports()
	t.Cleanup(ResetProxyTransports)

	first := NewProxyAwareHTTPClient(context.Background(), &config.Config{}, insecureTestAuth("default-insecure-1", true), 0)
	second := NewProxyAwareHTTPClient(context.Background(), &config.Config{}, insecureTestAuth("default-insecure-2", true), 0)
	if first.Transport == nil || second.Transport == nil {
		t.Fatal("insecure default transport is nil")
	}
	if first.Transport != second.Transport {
		t.Fatal("insecure providers without proxy or pool did not reuse the fallback transport")
	}
	if first.Transport == http.DefaultTransport {
		t.Fatal("insecure providers mutated and reused strict http.DefaultTransport")
	}
	transport, ok := first.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport type = %T, want *http.Transport", first.Transport)
	}
	if transport.TLSClientConfig == nil || !transport.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("shared insecure fallback does not skip verification")
	}
	if base, ok := http.DefaultTransport.(*http.Transport); ok && base.TLSClientConfig != nil && base.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("shared default transport was mutated")
	}
	strict := NewProxyAwareHTTPClient(context.Background(), &config.Config{}, insecureTestAuth("default-strict", false), 0)
	if strict.Transport != nil {
		t.Fatalf("strict default transport = %T, want nil to use http.DefaultTransport", strict.Transport)
	}
}

func TestNewProxyAwareHTTPClientInsecureTLSIsolation(t *testing.T) {
	t.Parallel()

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer server.Close()

	base := http.DefaultTransport.(*http.Transport).Clone()
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(base))

	strict := NewProxyAwareHTTPClient(ctx, &config.Config{}, insecureTestAuth("provider-a", false), 0)
	insecure := NewProxyAwareHTTPClient(ctx, &config.Config{}, insecureTestAuth("provider-b", true), 0)
	if err := requestTLS(t, strict, server.URL); err == nil {
		t.Fatal("strict provider unexpectedly accepted self-signed certificate")
	}
	if err := requestTLS(t, insecure, server.URL); err != nil {
		t.Fatalf("insecure provider failed: %v", err)
	}
	if err := requestTLS(t, strict, server.URL); err == nil {
		t.Fatal("strict provider was affected by another provider's insecure setting")
	}
	if base.TLSClientConfig != nil && base.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("shared default transport was mutated")
	}
}

type insecureValueWrapper struct {
	next http.RoundTripper
}

func (w insecureValueWrapper) RoundTrip(req *http.Request) (*http.Response, error) {
	return w.next.RoundTrip(req)
}

func (w insecureValueWrapper) UnwrapRoundTripper() http.RoundTripper {
	return w.next
}

func (w insecureValueWrapper) CloneWithRoundTripper(next http.RoundTripper) http.RoundTripper {
	w.next = next
	return w
}

type insecurePointerWrapper struct {
	next http.RoundTripper
}

func (w *insecurePointerWrapper) RoundTrip(req *http.Request) (*http.Response, error) {
	return w.next.RoundTrip(req)
}

func (w *insecurePointerWrapper) UnwrapRoundTripper() http.RoundTripper {
	if w == nil {
		return nil
	}
	return w.next
}

func (w *insecurePointerWrapper) CloneWithRoundTripper(next http.RoundTripper) http.RoundTripper {
	if w == nil {
		return nil
	}
	cloned := *w
	cloned.next = next
	return &cloned
}

func TestWithInsecureTLSConfiguresWrappedRoundTrippers(t *testing.T) {
	t.Parallel()

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer server.Close()

	for name, wrap := range map[string]func(http.RoundTripper) http.RoundTripper{
		"value": func(base http.RoundTripper) http.RoundTripper {
			return insecureValueWrapper{next: base}
		},
		"pointer": func(base http.RoundTripper) http.RoundTripper {
			return &insecurePointerWrapper{next: base}
		},
	} {
		t.Run(name, func(t *testing.T) {
			base := http.DefaultTransport.(*http.Transport).Clone()
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", wrap(base))
			client := NewProxyAwareHTTPClient(ctx, &config.Config{}, insecureTestAuth("wrapped", true), 0)
			if err := requestTLS(t, client, server.URL); err != nil {
				t.Fatalf("wrapped round tripper failed: %v", err)
			}
			if base.TLSClientConfig != nil && base.TLSClientConfig.InsecureSkipVerify {
				t.Fatal("wrapped round tripper mutated shared base transport")
			}
		})
	}
}

type mutexRoundTripperWrapper struct {
	mu   sync.Mutex
	next http.RoundTripper
}

func (w *mutexRoundTripperWrapper) RoundTrip(req *http.Request) (*http.Response, error) {
	if w == nil {
		return nil, errors.New("nil mutex round tripper wrapper")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.next.RoundTrip(req)
}

func TestWithInsecureTLSDoesNotCopyUnknownWrapperState(t *testing.T) {
	wrapper := &mutexRoundTripperWrapper{next: http.DefaultTransport}
	wrapper.mu.Lock()
	got := WithInsecureTLS(wrapper)
	wrapper.mu.Unlock()
	if got != wrapper {
		t.Fatalf("WithInsecureTLS cloned an unknown wrapper: got %T %p, want original %p", got, got, wrapper)
	}
}

func TestWithInsecureTLSSurfacesUnsupportedCustomRoundTripper(t *testing.T) {
	logger := log.StandardLogger()
	oldLevel := logger.GetLevel()
	oldHooks := logger.ReplaceHooks(make(log.LevelHooks))
	oldOutput := logger.Out
	logger.SetOutput(io.Discard)
	hook := logtest.NewLocal(logger)
	t.Cleanup(func() {
		logger.SetLevel(oldLevel)
		logger.ReplaceHooks(oldHooks)
		logger.SetOutput(oldOutput)
	})
	logger.SetLevel(log.WarnLevel)

	rt := roundTripperFunc(func(_ *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	})
	got := WithInsecureTLS(rt)
	if _, ok := got.(roundTripperFunc); !ok {
		t.Fatalf("round tripper type = %T, want original func wrapper", got)
	}
	if len(hook.AllEntries()) == 0 || !strings.Contains(hook.LastEntry().Message, "custom RoundTripper") {
		t.Fatalf("expected warning about custom RoundTripper, entries=%v", hook.AllEntries())
	}
}

func startConnectProxy(t *testing.T) *httptest.Server {
	t.Helper()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "connect only", http.StatusMethodNotAllowed)
			return
		}
		upstream, errDial := net.Dial("tcp", r.Host)
		if errDial != nil {
			http.Error(w, errDial.Error(), http.StatusBadGateway)
			return
		}
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			_ = upstream.Close()
			http.Error(w, "hijack unsupported", http.StatusInternalServerError)
			return
		}
		clientConn, _, errHijack := hijacker.Hijack()
		if errHijack != nil {
			_ = upstream.Close()
			return
		}
		_, _ = clientConn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
		go func() {
			_, _ = io.Copy(upstream, clientConn)
			_ = upstream.Close()
		}()
		go func() {
			_, _ = io.Copy(clientConn, upstream)
			_ = clientConn.Close()
		}()
	}))
	t.Cleanup(proxy.Close)
	return proxy
}

func TestProxyConnectionPoolInsecureTLSIsolation(t *testing.T) {
	ResetProxyTransports()
	t.Cleanup(ResetProxyTransports)

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer server.Close()
	proxy := startConnectProxy(t)

	strict := &cliproxyauth.Auth{
		ID:                  "shared-scope",
		ProxyURL:            proxy.URL,
		Attributes:          map[string]string{"api_key": "same-key"},
		ProxyConnectionPool: poolEnabled(),
	}
	insecure := &cliproxyauth.Auth{
		ID:                  "shared-scope",
		ProxyURL:            proxy.URL,
		Attributes:          map[string]string{"api_key": "same-key", cliproxyauth.AttributeInsecureTLS: "true"},
		ProxyConnectionPool: poolEnabled(),
	}

	strictTransport := pooledProxyTransport(proxy.URL, testConfig(), strict)
	insecureTransport := pooledProxyTransport(proxy.URL, testConfig(), insecure)
	if strictTransport == nil || insecureTransport == nil {
		t.Fatal("pooled transports missing")
	}
	if strictTransport == insecureTransport {
		t.Fatal("providers with different TLS verification settings shared a pool")
	}
	if insecureTransport.TLSClientConfig == nil || !insecureTransport.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("insecure pooled transport does not skip verification")
	}
	if strictTransport.TLSClientConfig != nil && strictTransport.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("strict pooled transport skips verification")
	}
	if pooledProxyTransport(proxy.URL, testConfig(), insecure) != insecureTransport {
		t.Fatal("insecure pool was not reused")
	}

	strictClient := NewProxyAwareHTTPClient(context.Background(), testConfig(), strict, 0)
	if err := requestTLS(t, strictClient, server.URL); err == nil {
		t.Fatal("strict provider through proxy accepted self-signed certificate")
	}
	insecureClient := NewProxyAwareHTTPClient(context.Background(), testConfig(), insecure, 0)
	if err := requestTLS(t, insecureClient, server.URL); err != nil {
		t.Fatalf("insecure provider through proxy failed: %v", err)
	}

	unpooledAuth := poolAuth("unpooled-insecure", &cliproxyauth.ProxyConnectionPoolOverride{IdleConnTimeout: "0s"})
	unpooledAuth.ProxyURL = "direct"
	unpooledAuth.Attributes = map[string]string{cliproxyauth.AttributeInsecureTLS: "true"}
	unpooled := pooledProxyTransport("direct", testConfig(), unpooledAuth)
	if unpooled == nil || !unpooled.DisableKeepAlives {
		t.Fatalf("unpooled transport = %#v, want DisableKeepAlives", unpooled)
	}
	if unpooled.TLSClientConfig == nil || !unpooled.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("unpooled transport lost insecure TLS setting")
	}
}
