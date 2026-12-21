package helps

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type metaProxyTestUpstream struct {
	addr      string
	caPEM     []byte
	caPool    *x509.CertPool
	closeFn   func()
	mu        sync.Mutex
	sniOffers []string
	alpn      [][]string
	protos    []string
	connHdrs  []string
	addrs     []string
}

func (u *metaProxyTestUpstream) reset() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.sniOffers = nil
	u.alpn = nil
	u.protos = nil
	u.connHdrs = nil
	u.addrs = nil
}

func (u *metaProxyTestUpstream) snapshot() (snis []string, alpn [][]string, protos, connHdrs, addrs []string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	snis = append([]string(nil), u.sniOffers...)
	alpn = make([][]string, len(u.alpn))
	for i := range u.alpn {
		alpn[i] = append([]string(nil), u.alpn[i]...)
	}
	protos = append([]string(nil), u.protos...)
	connHdrs = append([]string(nil), u.connHdrs...)
	addrs = append([]string(nil), u.addrs...)
	return
}

func newMetaProxyTestUpstream(t *testing.T) *metaProxyTestUpstream {
	t.Helper()

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey(CA): %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Meta Proxy Test Root CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("CreateCertificate(CA): %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("ParseCertificate(CA): %v", err)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	caPool := x509.NewCertPool()
	caPool.AppendCertsFromPEM(caPEM)

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey(leaf): %v", err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "api.meta.ai"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"api.meta.ai", "localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("CreateCertificate(leaf): %v", err)
	}
	leafPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER})
	keyDER, err := x509.MarshalECPrivateKey(leafKey)
	if err != nil {
		t.Fatalf("MarshalECPrivateKey: %v", err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	cert, err := tls.X509KeyPair(append(leafPEM, caPEM...), keyPEM)
	if err != nil {
		t.Fatalf("X509KeyPair: %v", err)
	}

	u := &metaProxyTestUpstream{caPEM: caPEM, caPool: caPool}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		u.protos = append(u.protos, r.Proto)
		u.connHdrs = append(u.connHdrs, r.Header.Get("Connection"))
		u.addrs = append(u.addrs, r.RemoteAddr)
		u.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "{\"ok\":true}")
	})

	tlsCfg := &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{"h2", "http/1.1"},
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			u.mu.Lock()
			u.sniOffers = append(u.sniOffers, hello.ServerName)
			u.alpn = append(u.alpn, append([]string(nil), hello.SupportedProtos...))
			u.mu.Unlock()
			return nil, nil
		},
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen(upstream): %v", err)
	}
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(tls.NewListener(ln, tlsCfg)) }()
	u.addr = ln.Addr().String()
	u.closeFn = func() { _ = srv.Close() }
	t.Cleanup(u.closeFn)
	return u
}

type recordedHTTPConnect struct {
	Method    string
	Proto     string
	Host      string
	ProxyAuth string
}

func startTestHTTPConnectProxy(t *testing.T, redirectTo string, wantAuth string) (proxyAddr string, reset func(), get func() []recordedHTTPConnect) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen(http proxy): %v", err)
	}
	var (
		mu     sync.Mutex
		recs   []recordedHTTPConnect
		closed atomic.Bool
	)
	t.Cleanup(func() {
		closed.Store(true)
		_ = ln.Close()
	})
	go func() {
		for {
			c, errAccept := ln.Accept()
			if errAccept != nil {
				if closed.Load() {
					return
				}
				continue
			}
			go func(client net.Conn) {
				defer func() { _ = client.Close() }()
				br := bufio.NewReader(client)
				req, errReq := http.ReadRequest(br)
				if errReq != nil {
					return
				}
				authHdr := req.Header.Get("Proxy-Authorization")
				mu.Lock()
				recs = append(recs, recordedHTTPConnect{
					Method:    req.Method,
					Proto:     req.Proto,
					Host:      req.Host,
					ProxyAuth: authHdr,
				})
				mu.Unlock()
				if wantAuth != "" && authHdr != wantAuth {
					_, _ = io.WriteString(client, "HTTP/1.1 407 Proxy Authentication Required\r\n\r\n")
					return
				}
				if req.Method != http.MethodConnect {
					_, _ = io.WriteString(client, "HTTP/1.1 405 Method Not Allowed\r\n\r\n")
					return
				}
				up, errDial := net.DialTimeout("tcp", redirectTo, 5*time.Second)
				if errDial != nil {
					_, _ = io.WriteString(client, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
					return
				}
				defer func() { _ = up.Close() }()
				_, _ = io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n")
				done := make(chan struct{}, 2)
				go func() { _, _ = io.Copy(up, br); done <- struct{}{} }()
				go func() { _, _ = io.Copy(client, up); done <- struct{}{} }()
				<-done
			}(c)
		}
	}()
	reset = func() {
		mu.Lock()
		recs = nil
		mu.Unlock()
	}
	get = func() []recordedHTTPConnect {
		mu.Lock()
		defer mu.Unlock()
		return append([]recordedHTTPConnect(nil), recs...)
	}
	return ln.Addr().String(), reset, get
}

type recordedSOCKS5Tunnel struct {
	User   string
	Pass   string
	ATyp   byte
	Target string
}

func startTestSOCKS5Proxy(t *testing.T, redirectTo, wantUser, wantPass string) (proxyAddr string, reset func(), get func() []recordedSOCKS5Tunnel) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen(socks5 proxy): %v", err)
	}
	var (
		mu     sync.Mutex
		recs   []recordedSOCKS5Tunnel
		closed atomic.Bool
	)
	t.Cleanup(func() {
		closed.Store(true)
		_ = ln.Close()
	})
	go func() {
		for {
			c, errAccept := ln.Accept()
			if errAccept != nil {
				if closed.Load() {
					return
				}
				continue
			}
			go func(client net.Conn) {
				defer func() { _ = client.Close() }()
				buf := make([]byte, 260)
				if _, err := io.ReadFull(client, buf[:2]); err != nil {
					return
				}
				nMethods := int(buf[1])
				if _, err := io.ReadFull(client, buf[:nMethods]); err != nil {
					return
				}
				var gotUser, gotPass string
				if wantUser != "" {
					_, _ = client.Write([]byte{0x05, 0x02}) // RFC 1929 username/password
					if _, err := io.ReadFull(client, buf[:2]); err != nil {
						return
					}
					uLen := int(buf[1])
					if _, err := io.ReadFull(client, buf[:uLen]); err != nil {
						return
					}
					gotUser = string(buf[:uLen])
					if _, err := io.ReadFull(client, buf[:1]); err != nil {
						return
					}
					pLen := int(buf[0])
					if _, err := io.ReadFull(client, buf[:pLen]); err != nil {
						return
					}
					gotPass = string(buf[:pLen])
					if gotUser != wantUser || gotPass != wantPass {
						_, _ = client.Write([]byte{0x01, 0x01})
						return
					}
					_, _ = client.Write([]byte{0x01, 0x00})
				} else {
					_, _ = client.Write([]byte{0x05, 0x00})
				}
				if _, err := io.ReadFull(client, buf[:4]); err != nil {
					return
				}
				atyp := buf[3]
				var host string
				switch atyp {
				case 1:
					if _, err := io.ReadFull(client, buf[:4]); err != nil {
						return
					}
					host = net.IP(buf[:4]).String()
				case 3:
					if _, err := io.ReadFull(client, buf[:1]); err != nil {
						return
					}
					l := int(buf[0])
					if _, err := io.ReadFull(client, buf[:l]); err != nil {
						return
					}
					host = string(buf[:l])
				case 4:
					if _, err := io.ReadFull(client, buf[:16]); err != nil {
						return
					}
					host = net.IP(buf[:16]).String()
				default:
					return
				}
				if _, err := io.ReadFull(client, buf[:2]); err != nil {
					return
				}
				port := binary.BigEndian.Uint16(buf[:2])
				target := fmt.Sprintf("%s:%d", host, port)
				mu.Lock()
				recs = append(recs, recordedSOCKS5Tunnel{
					User:   gotUser,
					Pass:   gotPass,
					ATyp:   atyp,
					Target: target,
				})
				mu.Unlock()
				up, errDial := net.DialTimeout("tcp", redirectTo, 5*time.Second)
				if errDial != nil {
					_, _ = client.Write([]byte{0x05, 0x04, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
					return
				}
				defer func() { _ = up.Close() }()
				_, _ = client.Write([]byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0, 0})
				done := make(chan struct{}, 2)
				go func() { _, _ = io.Copy(up, client); done <- struct{}{} }()
				go func() { _, _ = io.Copy(client, up); done <- struct{}{} }()
				<-done
			}(c)
		}
	}()
	reset = func() {
		mu.Lock()
		recs = nil
		mu.Unlock()
	}
	get = func() []recordedSOCKS5Tunnel {
		mu.Lock()
		defer mu.Unlock()
		return append([]recordedSOCKS5Tunnel(nil), recs...)
	}
	return ln.Addr().String(), reset, get
}

func installTestDefaultTransportWithCA(t *testing.T, pool *x509.CertPool) {
	t.Helper()
	oldDefault := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = oldDefault })
	cloned := oldDefault.(*http.Transport).Clone()
	cloned.TLSClientConfig = &tls.Config{RootCAs: pool}
	http.DefaultTransport = cloned
}

func doMetaProxyReq(t *testing.T, client *http.Client, rawURL string) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, rawURL, strings.NewReader("{\"input\":\"hi\"}"))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("client.Do(%s): %v", rawURL, err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
}

func TestNewMetaHTTPClient_HTTPConnectProxy_ALPNPoolIsolationAndEviction(t *testing.T) {
	ResetMetaTransports()
	t.Cleanup(ResetMetaTransports)

	up := newMetaProxyTestUpstream(t)
	installTestDefaultTransportWithCA(t, up.caPool)

	// Basic base64("metauser:metapass") == "bWV0YXVzZXI6bWV0YXBhc3M="
	wantAuth := "Basic bWV0YXVzZXI6bWV0YXBhc3M="
	proxyAddr, resetProxy, getConnects := startTestHTTPConnectProxy(t, up.addr, wantAuth)
	proxyURL := "http://metauser:metapass@" + proxyAddr

	t.Run("disabled_short_lived_no_connection_close_alpn_http11", func(t *testing.T) {
		ResetMetaTransports()
		up.reset()
		resetProxy()

		auth := &cliproxyauth.Auth{ID: "meta-hp-off", Provider: "meta", ProxyURL: proxyURL}
		cfg := &config.Config{}

		doMetaProxyReq(t, NewMetaHTTPClient(context.Background(), cfg, auth, "LLM|hp-off", MetaTransportLaneResponses, 0), "https://api.meta.ai/v1/responses")
		doMetaProxyReq(t, NewMetaHTTPClient(context.Background(), cfg, auth, "LLM|hp-off", MetaTransportLaneResponses, 0), "https://api.meta.ai/v1/responses")

		connects := getConnects()
		if len(connects) != 2 {
			t.Fatalf("CONNECT count = %d, want 2 (disabled pool must not reuse)", len(connects))
		}
		for i, c := range connects {
			if c.Method != http.MethodConnect || c.Proto != "HTTP/1.1" || c.Host != "api.meta.ai:443" || c.ProxyAuth != wantAuth {
				t.Fatalf("CONNECT[%d] = %+v, unexpected", i, c)
			}
		}

		snis, alpn, protos, connHdrs, addrs := up.snapshot()
		if len(alpn) != 2 || len(protos) != 2 {
			t.Fatalf("upstream handshakes=%d reqs=%d, want 2/2", len(alpn), len(protos))
		}
		if addrs[0] == addrs[1] {
			t.Fatalf("disabled pool reused upstream socket %s", addrs[0])
		}
		for i := range alpn {
			if snis[i] != "api.meta.ai" {
				t.Fatalf("SNI[%d] = %q, want api.meta.ai", i, snis[i])
			}
			if !reflect.DeepEqual(alpn[i], []string{"http/1.1"}) {
				t.Fatalf("ALPN[%d] = %v, want [http/1.1]", i, alpn[i])
			}
			if protos[i] != "HTTP/1.1" {
				t.Fatalf("Proto[%d] = %q, want HTTP/1.1", i, protos[i])
			}
			if strings.EqualFold(connHdrs[i], "close") {
				t.Fatalf("Connection[%d] = %q, must omit Connection: close", i, connHdrs[i])
			}
		}
	})

	t.Run("enabled_reuses_within_cred_lane_isolates_across_creds_lanes_and_evicts", func(t *testing.T) {
		ResetMetaTransports()
		up.reset()
		resetProxy()

		enabled := true
		cfg := &config.Config{
			Meta: config.MetaConfig{
				ConnectionPool: config.MetaConnectionPoolConfig{Enabled: &enabled},
			},
		}
		authA := &cliproxyauth.Auth{ID: "meta-hp-a", Provider: "meta", ProxyURL: proxyURL}
		authB := &cliproxyauth.Auth{ID: "meta-hp-b", Provider: "meta", ProxyURL: proxyURL}

		// 1 & 2: authA responses lane -> reuse 1 CONNECT tunnel
		doMetaProxyReq(t, NewMetaHTTPClient(context.Background(), cfg, authA, "LLM|a", MetaTransportLaneResponses, 0), "https://api.meta.ai/v1/responses")
		doMetaProxyReq(t, NewMetaHTTPClient(context.Background(), cfg, authA, "LLM|a", MetaTransportLaneResponses, 0), "https://api.meta.ai/v1/responses")
		// 3 & 4: authB responses lane -> separate 2nd CONNECT tunnel, reused once
		doMetaProxyReq(t, NewMetaHTTPClient(context.Background(), cfg, authB, "LLM|b", MetaTransportLaneResponses, 0), "https://api.meta.ai/v1/responses")
		doMetaProxyReq(t, NewMetaHTTPClient(context.Background(), cfg, authB, "LLM|b", MetaTransportLaneResponses, 0), "https://api.meta.ai/v1/responses")
		// 5 & 6: authA relay lane -> separate 3rd CONNECT tunnel, reused once
		doMetaProxyReq(t, NewMetaHTTPClient(context.Background(), cfg, authA, "LLM|a", MetaTransportLaneRelay, 0), "https://api.meta.ai/muse-code/models")
		doMetaProxyReq(t, NewMetaHTTPClient(context.Background(), cfg, authA, "LLM|a", MetaTransportLaneRelay, 0), "https://api.meta.ai/muse-code/models")
		// Evict authA (simulating 401/403) -> 7th request must open a fresh 4th CONNECT tunnel
		CloseMetaAuthIdleTransports(authA, "LLM|a")
		doMetaProxyReq(t, NewMetaHTTPClient(context.Background(), cfg, authA, "LLM|a", MetaTransportLaneResponses, 0), "https://api.meta.ai/v1/responses")

		connects := getConnects()
		if len(connects) != 4 {
			t.Fatalf("CONNECT count = %d, want 4 (authA-resp, authB-resp, authA-relay, authA-resp-post-evict)", len(connects))
		}
		_, alpn, protos, _, addrs := up.snapshot()
		if len(alpn) != 4 || len(addrs) != 7 {
			t.Fatalf("TLS handshakes=%d reqs=%d, want 4/7", len(alpn), len(addrs))
		}
		for i, a := range alpn {
			if !reflect.DeepEqual(a, []string{"http/1.1"}) {
				t.Fatalf("ALPN[%d] = %v, want [http/1.1]", i, a)
			}
		}
		for i, p := range protos {
			if p != "HTTP/1.1" {
				t.Fatalf("Proto[%d] = %q, want HTTP/1.1", i, p)
			}
		}
		if addrs[0] != addrs[1] {
			t.Fatalf("authA responses did not reuse HTTP CONNECT tunnel: %s vs %s", addrs[0], addrs[1])
		}
		if addrs[2] != addrs[3] {
			t.Fatalf("authB responses did not reuse HTTP CONNECT tunnel: %s vs %s", addrs[2], addrs[3])
		}
		if addrs[0] == addrs[2] {
			t.Fatalf("authA and authB shared HTTP CONNECT tunnel %s", addrs[0])
		}
		if addrs[4] != addrs[5] || addrs[4] == addrs[0] {
			t.Fatalf("authA relay tunnel isolation failed: resp=%s relay=%s/%s", addrs[0], addrs[4], addrs[5])
		}
		if addrs[6] == addrs[0] {
			t.Fatalf("post-evict authA reused old HTTP CONNECT tunnel %s", addrs[0])
		}
	})
}

func TestNewMetaHTTPClient_SOCKS5HProxy_ALPNPoolIsolationAndEviction(t *testing.T) {
	ResetMetaTransports()
	t.Cleanup(ResetMetaTransports)

	up := newMetaProxyTestUpstream(t)
	installTestDefaultTransportWithCA(t, up.caPool)

	proxyAddr, resetProxy, getTunnels := startTestSOCKS5Proxy(t, up.addr, "s5user", "s5pass")
	proxyURL := "socks5h://s5user:s5pass@" + proxyAddr

	t.Run("disabled_short_lived_remote_dns_alpn_http11", func(t *testing.T) {
		ResetMetaTransports()
		up.reset()
		resetProxy()

		auth := &cliproxyauth.Auth{ID: "meta-s5-off", Provider: "meta", ProxyURL: proxyURL}
		cfg := &config.Config{}

		doMetaProxyReq(t, NewMetaHTTPClient(context.Background(), cfg, auth, "LLM|s5-off", MetaTransportLaneResponses, 0), "https://api.meta.ai/v1/responses")
		doMetaProxyReq(t, NewMetaHTTPClient(context.Background(), cfg, auth, "LLM|s5-off", MetaTransportLaneResponses, 0), "https://api.meta.ai/v1/responses")

		tunnels := getTunnels()
		if len(tunnels) != 2 {
			t.Fatalf("SOCKS5 tunnel count = %d, want 2", len(tunnels))
		}
		for i, tn := range tunnels {
			if tn.User != "s5user" || tn.Pass != "s5pass" || tn.ATyp != 3 || tn.Target != "api.meta.ai:443" {
				t.Fatalf("SOCKS5[%d] = %+v, want domain atyp=3 target=api.meta.ai:443 with auth", i, tn)
			}
		}

		snis, alpn, protos, connHdrs, addrs := up.snapshot()
		if len(alpn) != 2 || len(addrs) != 2 || addrs[0] == addrs[1] {
			t.Fatalf("expected 2 distinct upstream tunnels, got handshakes=%d addrs=%v", len(alpn), addrs)
		}
		for i := range alpn {
			if snis[i] != "api.meta.ai" || !reflect.DeepEqual(alpn[i], []string{"http/1.1"}) || protos[i] != "HTTP/1.1" {
				t.Fatalf("req[%d] sni=%q alpn=%v proto=%q", i, snis[i], alpn[i], protos[i])
			}
			if strings.EqualFold(connHdrs[i], "close") {
				t.Fatalf("req[%d] sent Connection: %q", i, connHdrs[i])
			}
		}
	})

	t.Run("enabled_reuses_and_isolates_socks5_tunnels_and_evicts", func(t *testing.T) {
		ResetMetaTransports()
		up.reset()
		resetProxy()

		enabled := true
		cfg := &config.Config{
			Meta: config.MetaConfig{
				ConnectionPool: config.MetaConnectionPoolConfig{Enabled: &enabled},
			},
		}
		authA := &cliproxyauth.Auth{ID: "meta-s5-a", Provider: "meta", ProxyURL: proxyURL}
		authB := &cliproxyauth.Auth{ID: "meta-s5-b", Provider: "meta", ProxyURL: proxyURL}

		doMetaProxyReq(t, NewMetaHTTPClient(context.Background(), cfg, authA, "LLM|s5a", MetaTransportLaneResponses, 0), "https://api.meta.ai/v1/responses")
		doMetaProxyReq(t, NewMetaHTTPClient(context.Background(), cfg, authA, "LLM|s5a", MetaTransportLaneResponses, 0), "https://api.meta.ai/v1/responses")
		doMetaProxyReq(t, NewMetaHTTPClient(context.Background(), cfg, authB, "LLM|s5b", MetaTransportLaneResponses, 0), "https://api.meta.ai/v1/responses")
		doMetaProxyReq(t, NewMetaHTTPClient(context.Background(), cfg, authB, "LLM|s5b", MetaTransportLaneResponses, 0), "https://api.meta.ai/v1/responses")
		doMetaProxyReq(t, NewMetaHTTPClient(context.Background(), cfg, authA, "LLM|s5a", MetaTransportLaneRelay, 0), "https://api.meta.ai/muse-code/models")
		doMetaProxyReq(t, NewMetaHTTPClient(context.Background(), cfg, authA, "LLM|s5a", MetaTransportLaneRelay, 0), "https://api.meta.ai/muse-code/models")
		CloseMetaAuthIdleTransports(authA, "LLM|s5a")
		doMetaProxyReq(t, NewMetaHTTPClient(context.Background(), cfg, authA, "LLM|s5a", MetaTransportLaneResponses, 0), "https://api.meta.ai/v1/responses")

		tunnels := getTunnels()
		if len(tunnels) != 4 {
			t.Fatalf("SOCKS5 tunnel count = %d, want 4", len(tunnels))
		}
		_, alpn, protos, _, addrs := up.snapshot()
		if len(alpn) != 4 || len(addrs) != 7 {
			t.Fatalf("TLS handshakes=%d reqs=%d, want 4/7", len(alpn), len(addrs))
		}
		for i, a := range alpn {
			if !reflect.DeepEqual(a, []string{"http/1.1"}) {
				t.Fatalf("ALPN[%d] = %v, want [http/1.1]", i, a)
			}
		}
		for i, p := range protos {
			if p != "HTTP/1.1" {
				t.Fatalf("Proto[%d] = %q, want HTTP/1.1", i, p)
			}
		}
		if addrs[0] != addrs[1] || addrs[2] != addrs[3] || addrs[0] == addrs[2] || addrs[4] != addrs[5] || addrs[4] == addrs[0] || addrs[6] == addrs[0] {
			t.Fatalf("unexpected SOCKS5 tunnel reuse/isolation pattern: %v", addrs)
		}
	})
}

func TestNewMetaHTTPClient_ProxyPrecedenceAndEnvProxyAndDirectBypass(t *testing.T) {
	ResetMetaTransports()
	t.Cleanup(ResetMetaTransports)

	up := newMetaProxyTestUpstream(t)
	installTestDefaultTransportWithCA(t, up.caPool)

	globalProxyAddr, resetGlobal, getGlobal := startTestHTTPConnectProxy(t, up.addr, "")
	authProxyAddr, resetAuth, getAuth := startTestHTTPConnectProxy(t, up.addr, "")
	reqProxyAddr, resetReq, getReq := startTestHTTPConnectProxy(t, up.addr, "")

	enabled := true
	cfg := &config.Config{
		Meta: config.MetaConfig{
			ConnectionPool: config.MetaConnectionPoolConfig{Enabled: &enabled},
		},
	}
	cfg.ProxyURL = "http://" + globalProxyAddr

	// 1. Global proxy used when auth & request proxies are empty.
	authGlobal := &cliproxyauth.Auth{ID: "meta-prec", Provider: "meta"}
	doMetaProxyReq(t, NewMetaHTTPClient(context.Background(), cfg, authGlobal, "LLM|prec", MetaTransportLaneResponses, 0), "https://api.meta.ai/v1/responses")
	if len(getGlobal()) != 1 || len(getAuth()) != 0 || len(getReq()) != 0 {
		t.Fatalf("global precedence failed: global=%d auth=%d req=%d", len(getGlobal()), len(getAuth()), len(getReq()))
	}

	// 2. Auth proxy overrides global proxy.
	resetGlobal()
	authOverride := &cliproxyauth.Auth{ID: "meta-prec", Provider: "meta", ProxyURL: "http://" + authProxyAddr}
	doMetaProxyReq(t, NewMetaHTTPClient(context.Background(), cfg, authOverride, "LLM|prec", MetaTransportLaneResponses, 0), "https://api.meta.ai/v1/responses")
	if len(getGlobal()) != 0 || len(getAuth()) != 1 || len(getReq()) != 0 {
		t.Fatalf("auth precedence failed: global=%d auth=%d req=%d", len(getGlobal()), len(getAuth()), len(getReq()))
	}

	// 3. Request proxy overrides auth & global proxy.
	resetAuth()
	reqCtx := cliproxyexecutor.WithRequestProxyURL(context.Background(), "http://"+reqProxyAddr)
	doMetaProxyReq(t, NewMetaHTTPClient(reqCtx, cfg, authOverride, "LLM|prec", MetaTransportLaneResponses, 0), "https://api.meta.ai/v1/responses")
	if len(getGlobal()) != 0 || len(getAuth()) != 0 || len(getReq()) != 1 {
		t.Fatalf("request precedence failed: global=%d auth=%d req=%d", len(getGlobal()), len(getAuth()), len(getReq()))
	}

	// 4. ModeInherit respects HTTPS_PROXY env var, while explicit "direct" bypasses it.
	// Run in a fresh subprocess so net/http's package-global http.ProxyFromEnvironment
	// sync.Once cache is initialized cleanly and never leaks across repeated/shuffled runs.
	resetGlobal()
	resetReq()
	up.reset()
	caFile := filepath.Join(t.TempDir(), "ca.pem")
	if errWrite := os.WriteFile(caFile, up.caPEM, 0o600); errWrite != nil {
		t.Fatalf("WriteFile(ca.pem): %v", errWrite)
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestMetaHTTPClientEnvProxyHelper$")
	var childEnv []string
	for _, kv := range os.Environ() {
		upper := strings.ToUpper(kv)
		if strings.HasPrefix(upper, "HTTP_PROXY=") ||
			strings.HasPrefix(upper, "HTTPS_PROXY=") ||
			strings.HasPrefix(upper, "ALL_PROXY=") ||
			strings.HasPrefix(upper, "NO_PROXY=") {
			continue
		}
		childEnv = append(childEnv, kv)
	}
	childEnv = append(childEnv,
		"META_ENV_PROXY_HELPER=1",
		"META_ENV_PROXY_CA="+caFile,
		"META_ENV_PROXY_UPSTREAM="+up.addr,
		"HTTPS_PROXY=http://"+globalProxyAddr,
		"https_proxy=http://"+globalProxyAddr,
		"NO_PROXY=",
		"no_proxy=",
	)
	cmd.Env = childEnv
	if output, errRun := cmd.CombinedOutput(); errRun != nil {
		t.Fatalf("env proxy subprocess failed: %v\n%s", errRun, string(output))
	}

	if len(getGlobal()) != 1 {
		t.Fatalf("env HTTPS_PROXY CONNECT count = %d, want 1 (2 inherited requests reused + direct bypassed)", len(getGlobal()))
	}
	_, alpn, protos, _, addrs := up.snapshot()
	if len(alpn) != 2 || len(protos) != 3 || len(addrs) != 3 {
		t.Fatalf("env+direct unexpected counts: handshakes=%d protos=%v addrs=%v", len(alpn), protos, addrs)
	}
	for i, a := range alpn {
		if !reflect.DeepEqual(a, []string{"http/1.1"}) {
			t.Fatalf("ALPN[%d] = %v, want [http/1.1]", i, a)
		}
	}
	for i, p := range protos {
		if p != "HTTP/1.1" {
			t.Fatalf("Proto[%d] = %q, want HTTP/1.1", i, p)
		}
	}
	if addrs[0] != addrs[1] {
		t.Fatalf("env HTTPS_PROXY did not reuse CONNECT tunnel: %s vs %s", addrs[0], addrs[1])
	}
	if addrs[2] == addrs[0] {
		t.Fatalf("direct bypass unexpectedly reused proxied socket %s", addrs[0])
	}
}

func TestMetaHTTPClientEnvProxyHelper(t *testing.T) {
	if os.Getenv("META_ENV_PROXY_HELPER") != "1" {
		return
	}
	ResetMetaTransports()
	t.Cleanup(ResetMetaTransports)

	caPEM, errRead := os.ReadFile(os.Getenv("META_ENV_PROXY_CA"))
	if errRead != nil {
		t.Fatalf("ReadFile(CA): %v", errRead)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		t.Fatal("AppendCertsFromPEM failed")
	}
	installTestDefaultTransportWithCA(t, pool)

	enabled := true
	cfgInherit := &config.Config{
		Meta: config.MetaConfig{
			ConnectionPool: config.MetaConnectionPoolConfig{Enabled: &enabled},
		},
	}

	// Two requests with ModeInherit should route through HTTPS_PROXY and reuse 1 CONNECT tunnel.
	authInherit := &cliproxyauth.Auth{ID: "meta-env-proxy", Provider: "meta"}
	doMetaProxyReq(t, NewMetaHTTPClient(context.Background(), cfgInherit, authInherit, "LLM|env", MetaTransportLaneResponses, 0), "https://api.meta.ai/v1/responses")
	doMetaProxyReq(t, NewMetaHTTPClient(context.Background(), cfgInherit, authInherit, "LLM|env", MetaTransportLaneResponses, 0), "https://api.meta.ai/v1/responses")

	// Direct mode bypasses HTTPS_PROXY and hits the local TLS upstream directly.
	authDirect := &cliproxyauth.Auth{ID: "meta-direct-bypass", Provider: "meta", ProxyURL: "direct"}
	doMetaProxyReq(t, NewMetaHTTPClient(context.Background(), cfgInherit, authDirect, "LLM|dir", MetaTransportLaneResponses, 0), "https://"+os.Getenv("META_ENV_PROXY_UPSTREAM")+"/v1/responses")
}
