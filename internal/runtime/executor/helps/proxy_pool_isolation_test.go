package helps

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// These tests share the process-wide pool and must not run in parallel.

func enabledPoolConfig() *config.Config { return testConfig() }

// TestProxyPoolIsolatesCredentials pins requirement 2: two keys must never share a
// pool, because a shared TCP/TLS connection would correlate distinct identities
// upstream and would let a rotated key keep using an old socket.
func TestProxyPoolIsolatesCredentials(t *testing.T) {
	ResetProxyTransports()
	t.Cleanup(ResetProxyTransports)
	cfg := enabledPoolConfig()

	first := poolOptInAuth("key-a")
	second := poolOptInAuth("key-b")
	for _, proxyURL := range []string{
		"",
		"direct",
		"http://127.0.0.1:8080",
		"socks5://127.0.0.1:1080",
		"http://user:pass@127.0.0.1:8080",
		"socks5://user:pass@127.0.0.1:1080",
	} {
		firstTransport := pooledProxyTransport(proxyURL, cfg, first)
		secondTransport := pooledProxyTransport(proxyURL, cfg, second)
		if firstTransport == nil || secondTransport == nil {
			t.Fatalf("proxy %q: pooled transports missing", proxyURL)
		}
		if firstTransport == secondTransport {
			t.Fatalf("proxy %q: different credentials shared one pool", proxyURL)
		}
		if pooledProxyTransport(proxyURL, cfg, first) != firstTransport {
			t.Fatalf("proxy %q: the same credential must reuse its pool", proxyURL)
		}
	}
	// Two unauthenticated proxies on the same key must also keep separate pools.
	if pooledProxyTransport("http://127.0.0.1:8080", cfg, first) == pooledProxyTransport("http://127.0.0.1:8081", cfg, first) {
		t.Fatal("different unauthenticated proxies shared one pool")
	}

	// API-key credentials without an ID fall back to a digested key scope.
	keyOne := poolAuth("", poolEnabled())
	keyOne.Attributes = map[string]string{cliproxyauth.AttributeAPIKey: "sk-one"}
	keyTwo := poolAuth("", poolEnabled())
	keyTwo.Attributes = map[string]string{cliproxyauth.AttributeAPIKey: "sk-two"}
	if pooledProxyTransport("direct", cfg, keyOne) == pooledProxyTransport("direct", cfg, keyTwo) {
		t.Fatal("different API keys share one pool")
	}
	if scope := proxyPoolScope(keyOne); strings.Contains(scope, "sk-one") {
		t.Fatalf("pool scope leaks credential material: %q", scope)
	}
	if proxyPoolScope(keyOne) != proxyPoolScope(&cliproxyauth.Auth{Attributes: map[string]string{cliproxyauth.AttributeAPIKey: "sk-one"}}) {
		t.Fatal("identical credentials must map to one scope")
	}
	// A human readable label is not an identity.
	if proxyPoolScope(&cliproxyauth.Auth{Label: "same"}) != proxyPoolScope(&cliproxyauth.Auth{Label: "same"}) {
		t.Fatal("label-only auths must share the anonymous scope")
	}
	if got := proxyPoolScope(&cliproxyauth.Auth{Label: "shared"}); got != proxyPoolAnonymousScope {
		t.Fatalf("label must not become a scope, got %q", got)
	}

	// Rotating an API key in-place under a stable Auth.ID must switch pools.
	rotatedBefore := poolAuth("stable-id", poolEnabled())
	rotatedBefore.Attributes = map[string]string{cliproxyauth.AttributeAPIKey: "sk-old"}
	rotatedAfter := poolAuth("stable-id", poolEnabled())
	rotatedAfter.Attributes = map[string]string{cliproxyauth.AttributeAPIKey: "sk-new"}
	if pooledProxyTransport("direct", cfg, rotatedBefore) == pooledProxyTransport("direct", cfg, rotatedAfter) {
		t.Fatal("rotating API key under the same Auth.ID must not reuse the old key's pool")
	}
}

// TestProxyPoolBoundsIdleSocketsPerCredential covers requirement 4: one credential
// must not be able to hoard idle sockets, no matter how many hosts it talks to.
func TestProxyPoolBoundsIdleSocketsPerCredential(t *testing.T) {
	ResetProxyTransports()
	t.Cleanup(ResetProxyTransports)
	tr := pooledProxyTransport("direct", enabledPoolConfig(), poolOptInAuth("bounded"))
	if tr == nil {
		t.Fatal("pooled transport missing")
	}
	if tr.MaxIdleConns != proxyPoolDefaultMaxIdleConnsPerHost {
		t.Fatalf("MaxIdleConns = %d, want %d", tr.MaxIdleConns, proxyPoolDefaultMaxIdleConnsPerHost)
	}
	if tr.MaxIdleConnsPerHost != proxyPoolDefaultMaxIdleConnsPerHost {
		t.Fatalf("MaxIdleConnsPerHost = %d, want %d", tr.MaxIdleConnsPerHost, proxyPoolDefaultMaxIdleConnsPerHost)
	}
	if tr.IdleConnTimeout != proxyPoolDefaultIdleConnTimeout {
		t.Fatalf("IdleConnTimeout = %s, want %s", tr.IdleConnTimeout, proxyPoolDefaultIdleConnTimeout)
	}
}

// TestProxyPoolCapacityBoundsManyCredentials covers requirement 4 for the large
// deployment: 100000 keys must not mean 100000 pools. The cache stays at its
// capacity and every credential still gets a usable transport.
func TestProxyPoolCapacityBoundsManyCredentials(t *testing.T) {
	ResetProxyTransports()
	t.Cleanup(ResetProxyTransports)
	cfg := enabledPoolConfig()
	total := proxyPoolCapacity + 120
	for i := 0; i < total; i++ {
		auth := poolOptInAuth("key-" + strconv.Itoa(i))
		if tr := pooledProxyTransport("direct", cfg, auth); tr == nil {
			t.Fatalf("credential %d got no transport", i)
		}
	}
	if got := proxyTransportCache.Len(); got != proxyPoolCapacity {
		t.Fatalf("cache holds %d pools, want %d", got, proxyPoolCapacity)
	}
	// A hot credential keeps its pool while cold ones churn through it.
	hot := poolOptInAuth("hot")
	hotTransport := pooledProxyTransport("direct", cfg, hot)
	for i := 0; i < 16; i++ {
		pooledProxyTransport("direct", cfg, poolOptInAuth("cold-"+strconv.Itoa(i)))
	}
	if pooledProxyTransport("direct", cfg, hot) != hotTransport {
		t.Fatal("recently used credential lost its pool")
	}
	if got := proxyTransportCache.Len(); got > proxyPoolCapacity {
		t.Fatalf("cache grew past capacity: %d", got)
	}
}

// TestEvictedTransportDoesNotRebuildIdlePool verifies that if a caller obtains a
// pooled transport and is descheduled until after that entry is evicted from the
// LRU cache, a subsequent RoundTrip on the stale transport still completes but
// closes the socket immediately instead of parking an untracked idle connection.
func TestEvictedTransportDoesNotRebuildIdlePool(t *testing.T) {
	ResetProxyTransports()
	t.Cleanup(ResetProxyTransports)
	cfg := enabledPoolConfig()

	closedCh := make(chan struct{}, 1)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			select {
			case closedCh <- struct{}{}:
			default:
			}
		}
	}
	server.Start()
	defer server.Close()

	staleAuth := poolOptInAuth("evicted-victim")
	staleAuth.ProxyURL = "direct"
	staleClient := NewProxyAwareHTTPClient(context.Background(), cfg, staleAuth, 0)

	// Evict staleAuth's transport before staleClient performs its first RoundTrip.
	for i := 0; i < proxyPoolCapacity+8; i++ {
		other := poolOptInAuth("evict-filler-" + strconv.Itoa(i))
		if tr := pooledProxyTransport("direct", cfg, other); tr == nil {
			t.Fatalf("filler %d got no transport", i)
		}
	}

	resp, err := staleClient.Get(server.URL)
	if err != nil {
		t.Fatalf("request on evicted transport failed: %v", err)
	}
	if _, errCopy := io.Copy(io.Discard, resp.Body); errCopy != nil {
		t.Fatalf("read body: %v", errCopy)
	}
	if errClose := resp.Body.Close(); errClose != nil {
		t.Fatalf("close body: %v", errClose)
	}

	// Because the transport was already evicted, tryPutIdleConn must reject parking
	// the socket and close it immediately when the response finishes.
	<-closedCh
}

// TestProxyPoolDropsUnexpectedlyClosedConnection covers requirement 3: when the
// peer disappears mid-life, the pooled connection must be discarded instead of
// being reused, and the following request must succeed on a fresh connection.
func TestProxyPoolDropsUnexpectedlyClosedConnection(t *testing.T) {
	ResetProxyTransports()
	t.Cleanup(ResetProxyTransports)
	var opened atomic.Int32
	var mu sync.Mutex
	var live []net.Conn
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	server.Config.ConnState = func(conn net.Conn, state http.ConnState) {
		if state != http.StateNew {
			return
		}
		opened.Add(1)
		mu.Lock()
		live = append(live, conn)
		mu.Unlock()
	}
	server.Start()
	defer server.Close()

	cfg := enabledPoolConfig()
	auth := poolAuth("dead-peer", poolEnabled())
	auth.ProxyURL = "direct"
	request := func() {
		client := NewProxyAwareHTTPClient(context.Background(), cfg, auth, 0)
		resp, err := client.Get(server.URL)
		if err != nil {
			t.Fatalf("request failed: %v", err)
		}
		if _, errCopy := io.Copy(io.Discard, resp.Body); errCopy != nil {
			t.Fatalf("read body: %v", errCopy)
		}
		if errClose := resp.Body.Close(); errClose != nil {
			t.Fatalf("close body: %v", errClose)
		}
	}

	request()
	if got := opened.Load(); got != 1 {
		t.Fatalf("connections after first request = %d, want 1", got)
	}
	// Kill the pooled socket from the server side, the way a crashed upstream or a
	// NAT timeout would surface.
	mu.Lock()
	for _, conn := range live {
		_ = conn.Close()
	}
	mu.Unlock()
	request()
	if got := opened.Load(); got < 2 {
		t.Fatalf("connections = %d, want a fresh dial after the peer closed", got)
	}
}

func TestProxyPoolCredentialSecretScope_CamelCaseAndNestedLayouts(t *testing.T) {
	ResetProxyTransports()
	t.Cleanup(ResetProxyTransports)
	cfg := enabledPoolConfig()

	camelRefreshA := poolAuth("", poolEnabled())
	camelRefreshA.Metadata = map[string]any{"refreshToken": "rt-alpha"}
	camelRefreshB := poolAuth("", poolEnabled())
	camelRefreshB.Metadata = map[string]any{"refreshToken": "rt-beta"}
	snakeRefreshA := poolAuth("", poolEnabled())
	snakeRefreshA.Metadata = map[string]any{"refresh_token": "rt-alpha"}

	if got := proxyPoolCredentialSecretScope(camelRefreshA); got == "" {
		t.Fatal("proxyPoolCredentialSecretScope returned empty for camelCase refreshToken")
	}
	if proxyPoolScope(camelRefreshA) == proxyPoolAnonymousScope {
		t.Fatal("camelCase refreshToken fell back to anonymous scope")
	}
	if proxyPoolScope(camelRefreshA) != proxyPoolScope(snakeRefreshA) {
		t.Fatalf("camelCase refreshToken scope %q != snake_case scope %q", proxyPoolScope(camelRefreshA), proxyPoolScope(snakeRefreshA))
	}
	if pooledProxyTransport("direct", cfg, camelRefreshA) == pooledProxyTransport("direct", cfg, camelRefreshB) {
		t.Fatal("distinct camelCase refreshToken credentials shared one pooled transport")
	}

	camelAccessA := poolAuth("", poolEnabled())
	camelAccessA.Metadata = map[string]any{"accessToken": "at-alpha"}
	camelAccessB := poolAuth("", poolEnabled())
	camelAccessB.Metadata = map[string]any{"accessToken": "at-beta"}
	snakeAccessA := poolAuth("", poolEnabled())
	snakeAccessA.Metadata = map[string]any{"access_token": "at-alpha"}

	if proxyPoolScope(camelAccessA) != proxyPoolScope(snakeAccessA) {
		t.Fatalf("camelCase accessToken scope %q != snake_case scope %q", proxyPoolScope(camelAccessA), proxyPoolScope(snakeAccessA))
	}
	if pooledProxyTransport("direct", cfg, camelAccessA) == pooledProxyTransport("direct", cfg, camelAccessB) {
		t.Fatal("distinct camelCase accessToken credentials shared one pooled transport")
	}

	nestedRefreshAny := poolAuth("", poolEnabled())
	nestedRefreshAny.Metadata = map[string]any{"token": map[string]any{"refreshToken": "rt-alpha", "accessToken": "at-ignored"}}
	if proxyPoolScope(nestedRefreshAny) != proxyPoolScope(snakeRefreshA) {
		t.Fatalf("nested token.refreshToken scope %q != snake_case refresh scope %q", proxyPoolScope(nestedRefreshAny), proxyPoolScope(snakeRefreshA))
	}

	nestedAccessMapStr := poolAuth("", poolEnabled())
	nestedAccessMapStr.Metadata = map[string]any{"token": map[string]string{"access_token": "at-alpha"}}
	if proxyPoolScope(nestedAccessMapStr) != proxyPoolScope(snakeAccessA) {
		t.Fatalf("nested token map[string]string access_token scope %q != snake_case access scope %q", proxyPoolScope(nestedAccessMapStr), proxyPoolScope(snakeAccessA))
	}

	nestedTokenCap := poolAuth("", poolEnabled())
	nestedTokenCap.Metadata = map[string]any{"Token": map[string]any{"accessToken": "at-beta"}}
	if proxyPoolScope(nestedTokenCap) != proxyPoolScope(camelAccessB) {
		t.Fatalf("nested Token.accessToken scope %q != access scope %q", proxyPoolScope(nestedTokenCap), proxyPoolScope(camelAccessB))
	}

	nestedSIWC := poolAuth("", poolEnabled())
	nestedSIWC.Metadata = map[string]any{"siwc": map[string]any{"refresh_token": "rt-siwc"}}
	if proxyPoolScope(nestedSIWC) == proxyPoolAnonymousScope {
		t.Fatal("nested siwc.refresh_token fell back to anonymous scope")
	}

	// Refresh token in nested map still takes precedence over top-level access token.
	mixedPriority := poolAuth("", poolEnabled())
	mixedPriority.Metadata = map[string]any{
		"accessToken": "at-alpha",
		"token":       map[string]any{"refreshToken": "rt-alpha"},
	}
	if proxyPoolScope(mixedPriority) != proxyPoolScope(snakeRefreshA) {
		t.Fatalf("nested refreshToken should win over top-level accessToken: got %q, want %q", proxyPoolScope(mixedPriority), proxyPoolScope(snakeRefreshA))
	}

	// Rotating a camelCase token in-place under a stable Auth.ID switches pools.
	rotatedBefore := poolAuth("stable-camel", poolEnabled())
	rotatedBefore.Metadata = map[string]any{"accessToken": "at-old"}
	rotatedAfter := poolAuth("stable-camel", poolEnabled())
	rotatedAfter.Metadata = map[string]any{"accessToken": "at-new"}
	if pooledProxyTransport("direct", cfg, rotatedBefore) == pooledProxyTransport("direct", cfg, rotatedAfter) {
		t.Fatal("rotating camelCase accessToken under stable Auth.ID reused old pool")
	}
}
