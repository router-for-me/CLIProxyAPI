package helps

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type metaTransportTestRT struct {
	called atomic.Bool
}

func (rt *metaTransportTestRT) RoundTrip(req *http.Request) (*http.Response, error) {
	rt.called.Store(true)
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader("{}")),
		Request:    req,
	}, nil
}

func TestNewMetaHTTPClient_DefaultsClampingAndReset(t *testing.T) {
	ResetMetaTransports()
	t.Cleanup(ResetMetaTransports)

	enabled := true
	cfgDefault := &config.Config{
		Meta: config.MetaConfig{
			ConnectionPool: config.MetaConnectionPoolConfig{Enabled: &enabled},
		},
	}
	auth := &cliproxyauth.Auth{
		ID:       "meta-defaults",
		Provider: "meta",
		Attributes: map[string]string{
			"api_key": "LLM|defaults-key",
		},
	}

	client := NewMetaHTTPClient(context.Background(), cfgDefault, auth, "LLM|defaults-key", MetaTransportLaneResponses, 0)
	tr, ok := client.Transport.(*http.Transport)
	if !ok || tr == nil {
		t.Fatalf("client.Transport = %T, want *http.Transport", client.Transport)
	}
	if tr.IdleConnTimeout != 90*time.Second {
		t.Fatalf("default IdleConnTimeout = %v, want 90s", tr.IdleConnTimeout)
	}
	if tr.MaxIdleConnsPerHost != 2 || tr.MaxIdleConns != 2 {
		t.Fatalf("default MaxIdleConnsPerHost=%d MaxIdleConns=%d, want 2/2", tr.MaxIdleConnsPerHost, tr.MaxIdleConns)
	}
	if tr.ForceAttemptHTTP2 || tr.TLSNextProto == nil || len(tr.TLSNextProto) != 0 {
		t.Fatalf("expected HTTP/1.1-only transport: ForceAttemptHTTP2=%v TLSNextProto=%#v", tr.ForceAttemptHTTP2, tr.TLSNextProto)
	}
	if tr.TLSClientConfig == nil || !reflect.DeepEqual(tr.TLSClientConfig.NextProtos, []string{"http/1.1"}) {
		t.Fatalf("TLSClientConfig.NextProtos = %v, want [http/1.1]", tr.TLSClientConfig)
	}
	if MetaTransportsLen() == 0 {
		t.Fatal("expected MetaTransportsLen() > 0 after building pooled transport")
	}

	hugeMax := 500
	cfgClamped := &config.Config{
		Meta: config.MetaConfig{
			ConnectionPool: config.MetaConnectionPoolConfig{
				Enabled:             &enabled,
				IdleConnTimeout:     "999s",
				MaxIdleConnsPerHost: &hugeMax,
			},
		},
	}
	clampedClient := NewMetaHTTPClient(context.Background(), cfgClamped, auth, "LLM|defaults-key", MetaTransportLaneResponses, 0)
	clampedTR := clampedClient.Transport.(*http.Transport)
	if clampedTR.IdleConnTimeout != MetaMaxAllowedIdleConnTimeout {
		t.Fatalf("clamped IdleConnTimeout = %v, want %v", clampedTR.IdleConnTimeout, MetaMaxAllowedIdleConnTimeout)
	}
	if clampedTR.MaxIdleConnsPerHost != MetaMaxAllowedMaxIdleConnsPerHost {
		t.Fatalf("clamped MaxIdleConnsPerHost = %d, want %d", clampedTR.MaxIdleConnsPerHost, MetaMaxAllowedMaxIdleConnsPerHost)
	}

	zeroMax := 0
	cfgZero := &config.Config{
		Meta: config.MetaConfig{
			ConnectionPool: config.MetaConnectionPoolConfig{
				Enabled:             &enabled,
				MaxIdleConnsPerHost: &zeroMax,
			},
		},
	}
	zeroClient := NewMetaHTTPClient(context.Background(), cfgZero, auth, "LLM|defaults-key", MetaTransportLaneResponses, 0)
	zeroTR := zeroClient.Transport.(*http.Transport)
	if zeroTR.MaxIdleConnsPerHost != -1 {
		t.Fatalf("zero max-idle-conns-per-host MaxIdleConnsPerHost = %d, want -1", zeroTR.MaxIdleConnsPerHost)
	}

	ResetMetaTransports()
	if got := MetaTransportsLen(); got != 0 {
		t.Fatalf("MetaTransportsLen() after ResetMetaTransports() = %d, want 0", got)
	}
}

func TestNewMetaHTTPClient_ReadsCurrentDefaultTransportDynamically(t *testing.T) {
	ResetMetaTransports()
	t.Cleanup(ResetMetaTransports)

	var (
		mu         sync.Mutex
		alpnOffers [][]string
	)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	}))
	srv.EnableHTTP2 = true
	srv.TLS = &tls.Config{
		NextProtos: []string{"h2", "http/1.1"},
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			mu.Lock()
			alpnOffers = append(alpnOffers, append([]string(nil), hello.SupportedProtos...))
			mu.Unlock()
			return nil, nil
		},
	}
	srv.StartTLS()
	defer srv.Close()

	// Simulate an SDK host installing a custom CA on http.DefaultTransport after init().
	oldDefault := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = oldDefault })

	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	hostTransport := http.DefaultTransport.(*http.Transport).Clone()
	hostTransport.TLSClientConfig = &tls.Config{RootCAs: pool}
	http.DefaultTransport = hostTransport

	auth := &cliproxyauth.Auth{ID: "meta-sdk-host-ca", Provider: "meta"}
	client := NewMetaHTTPClient(context.Background(), &config.Config{}, auth, "LLM|sdk-ca-token", MetaTransportLaneResponses, 0)
	req, errReq := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
	if errReq != nil {
		t.Fatalf("NewRequestWithContext() error = %v", errReq)
	}
	resp, errDo := client.Do(req)
	if errDo != nil {
		t.Fatalf("client.Do() failed to trust host-installed http.DefaultTransport CA: %v", errDo)
	}
	_ = resp.Body.Close()

	mu.Lock()
	gotALPN := append([][]string(nil), alpnOffers...)
	mu.Unlock()
	if len(gotALPN) != 1 || !reflect.DeepEqual(gotALPN[0], []string{"http/1.1"}) {
		t.Fatalf("ClientHello ALPN offered = %v, want [[http/1.1]]", gotALPN)
	}
}

func TestNewMetaHTTPClient_CustomNonStandardDefaultTransportPreserved(t *testing.T) {
	ResetMetaTransports()
	t.Cleanup(ResetMetaTransports)

	oldDefault := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = oldDefault })

	custom := &metaTransportTestRT{}
	http.DefaultTransport = custom

	enabled := true
	cfg := &config.Config{
		Meta: config.MetaConfig{
			ConnectionPool: config.MetaConnectionPoolConfig{Enabled: &enabled},
		},
	}
	client := NewMetaHTTPClient(context.Background(), cfg, &cliproxyauth.Auth{ID: "meta-custom-default"}, "LLM|tok", MetaTransportLaneResponses, 0)
	if client.Transport != nil {
		t.Fatalf("client.Transport = %T, want nil so http.Client delegates to custom http.DefaultTransport", client.Transport)
	}
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://example.invalid/v1/responses", nil)
	resp, errDo := client.Do(req)
	if errDo != nil {
		t.Fatalf("client.Do() error = %v", errDo)
	}
	_ = resp.Body.Close()
	if !custom.called.Load() {
		t.Fatal("expected custom non-*http.Transport http.DefaultTransport to be invoked")
	}
}

func TestNewMetaHTTPClient_PreservesCustomContextRoundTripper(t *testing.T) {
	custom := &metaTransportTestRT{}
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(custom))
	client := NewMetaHTTPClient(ctx, &config.Config{}, &cliproxyauth.Auth{ID: "meta-custom-rt"}, "", MetaTransportLaneRelay, 0)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://example.invalid/muse-code/config", nil)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("client.Do() error = %v", err)
	}
	_ = resp.Body.Close()
	if !custom.called.Load() {
		t.Fatal("expected custom non-*http.Transport RoundTripper from context to be invoked")
	}
}

func TestNewMetaHTTPClient_ExplicitDirectProxyTracksDefaultTransportReplacement(t *testing.T) {
	ResetMetaTransports()
	t.Cleanup(ResetMetaTransports)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	}))
	defer srv.Close()

	oldDefault := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = oldDefault })

	enabled := true
	cfg := &config.Config{
		Meta: config.MetaConfig{
			ConnectionPool: config.MetaConnectionPoolConfig{Enabled: &enabled},
		},
	}
	auth := &cliproxyauth.Auth{
		ID:       "meta-direct-ca-rotate",
		Provider: "meta",
		ProxyURL: "direct",
	}

	// First call caches an explicit direct transport built from the initial http.DefaultTransport.
	firstClient := NewMetaHTTPClient(context.Background(), cfg, auth, "LLM|direct-tok", MetaTransportLaneResponses, 0)
	firstTR, ok := firstClient.Transport.(*http.Transport)
	if !ok || firstTR == nil {
		t.Fatalf("firstClient.Transport = %T, want *http.Transport", firstClient.Transport)
	}

	// Replace http.DefaultTransport with a transport trusting srv's certificate.
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	rotated := oldDefault.(*http.Transport).Clone()
	rotated.TLSClientConfig = &tls.Config{RootCAs: pool}
	http.DefaultTransport = rotated

	secondClient := NewMetaHTTPClient(context.Background(), cfg, auth, "LLM|direct-tok", MetaTransportLaneResponses, 0)
	secondTR, ok := secondClient.Transport.(*http.Transport)
	if !ok || secondTR == nil {
		t.Fatalf("secondClient.Transport = %T, want *http.Transport", secondClient.Transport)
	}
	if secondTR == firstTR {
		t.Fatal("expected explicit direct transport cache to miss after http.DefaultTransport replacement")
	}

	req, errReq := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
	if errReq != nil {
		t.Fatalf("NewRequestWithContext() error = %v", errReq)
	}
	resp, errDo := secondClient.Do(req)
	if errDo != nil {
		t.Fatalf("secondClient.Do() failed after http.DefaultTransport CA rotation: %v", errDo)
	}
	_ = resp.Body.Close()
}

func TestNewMetaHTTPClient_PreservesCustomH2DialTLSContext(t *testing.T) {
	ResetMetaTransports()
	t.Cleanup(ResetMetaTransports)

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, r.Proto)
	}))
	srv.EnableHTTP2 = true
	srv.TLS = &tls.Config{NextProtos: []string{"h2", "http/1.1"}}
	srv.StartTLS()
	defer srv.Close()

	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	newH2DialTLSTransport := func() *http.Transport {
		d := &net.Dialer{}
		return &http.Transport{
			ForceAttemptHTTP2: true,
			DialTLSContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				raw, errDial := d.DialContext(ctx, network, addr)
				if errDial != nil {
					return nil, errDial
				}
				tlsConn := tls.Client(raw, &tls.Config{
					ServerName: "127.0.0.1",
					RootCAs:    pool,
					NextProtos: []string{"h2"},
				})
				if errHS := tlsConn.HandshakeContext(ctx); errHS != nil {
					_ = raw.Close()
					return nil, errHS
				}
				return tlsConn, nil
			},
		}
	}

	assertH2OK := func(t *testing.T, client *http.Client) {
		t.Helper()
		req, errReq := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
		if errReq != nil {
			t.Fatalf("NewRequest: %v", errReq)
		}
		resp, errDo := client.Do(req)
		if errDo != nil {
			t.Fatalf("client.Do() with custom h2 DialTLSContext failed: %v", errDo)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || string(body) != "HTTP/2.0" {
			t.Fatalf("got status=%d proto=%q, want 200 HTTP/2.0", resp.StatusCode, string(body))
		}
	}

	for _, enabled := range []bool{false, true} {
		flag := enabled
		cfg := &config.Config{
			Meta: config.MetaConfig{
				ConnectionPool: config.MetaConnectionPoolConfig{Enabled: &flag},
			},
		}

		t.Run(fmt.Sprintf("context_transport_enabled_%v", enabled), func(t *testing.T) {
			ResetMetaTransports()
			customTR := newH2DialTLSTransport()
			defer customTR.CloseIdleConnections()
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(customTR))
			client := NewMetaHTTPClient(ctx, cfg, &cliproxyauth.Auth{ID: "meta-h2-ctx"}, "LLM|tok", MetaTransportLaneResponses, 0)
			if client.Transport != customTR {
				t.Fatalf("expected custom DialTLSContext transport from context to be preserved directly")
			}
			assertH2OK(t, client)
		})

		t.Run(fmt.Sprintf("default_transport_enabled_%v", enabled), func(t *testing.T) {
			ResetMetaTransports()
			oldDefault := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = oldDefault })
			customTR := newH2DialTLSTransport()
			defer customTR.CloseIdleConnections()
			http.DefaultTransport = customTR

			client := NewMetaHTTPClient(context.Background(), cfg, &cliproxyauth.Auth{ID: "meta-h2-default"}, "LLM|tok", MetaTransportLaneResponses, 0)
			if client.Transport != nil {
				t.Fatalf("client.Transport = %T, want nil so http.Client uses custom DialTLSContext http.DefaultTransport", client.Transport)
			}
			assertH2OK(t, client)
		})

		t.Run(fmt.Sprintf("direct_proxy_with_default_h2_dialer_enabled_%v", enabled), func(t *testing.T) {
			ResetMetaTransports()
			oldDefault := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = oldDefault })
			customTR := newH2DialTLSTransport()
			defer customTR.CloseIdleConnections()
			http.DefaultTransport = customTR

			auth := &cliproxyauth.Auth{ID: "meta-h2-direct", ProxyURL: "direct"}
			client := NewMetaHTTPClient(context.Background(), cfg, auth, "LLM|tok", MetaTransportLaneResponses, 0)
			assertH2OK(t, client)
		})
	}
}
