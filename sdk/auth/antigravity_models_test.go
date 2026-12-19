package auth

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestNormalizeAntigravityModelID(t *testing.T) {
	cases := []struct {
		input    string
		expected string
	}{
		{"gemini-3-flash", "gemini-3-flash"},
		{"  GEMINI-3-FLASH  ", "gemini-3-flash"},
		{"", ""},
		{"   ", ""},
		{strings.Repeat("a", 256), strings.Repeat("a", 256)},
		{strings.Repeat("a", 257), ""},
	}
	for _, c := range cases {
		got := NormalizeAntigravityModelID(c.input)
		if got != c.expected {
			t.Errorf("NormalizeAntigravityModelID(%q) = %q, want %q", c.input, got, c.expected)
		}
	}
}

func TestParseAntigravityModelCapabilityHints(t *testing.T) {
	t.Run("valid payload with models and web search", func(t *testing.T) {
		body := []byte(`{"models":{"gemini-3-flash":{"displayName":"Gemini 3 Flash"},"claude-sonnet-5-5-medium":{"displayName":"Claude Sonnet 5.5"}},"webSearchModelIds":["gemini-3-flash"]}`)
		hints, ok := ParseAntigravityModelCapabilityHints(body)
		if !ok {
			t.Fatal("expected ok to be true")
		}
		if hints.ModelIDs == nil {
			t.Fatal("expected non-nil ModelIDs")
		}
		if len(hints.ModelIDs) != 2 {
			t.Errorf("got %d models, want 2", len(hints.ModelIDs))
		}
		if _, exists := hints.ModelIDs["gemini-3-flash"]; !exists {
			t.Errorf("missing gemini-3-flash in ModelIDs")
		}
		if len(hints.WebSearchModelIDs) != 1 {
			t.Errorf("got %d webSearchModelIds, want 1", len(hints.WebSearchModelIDs))
		}
		if _, exists := hints.WebSearchModelIDs["gemini-3-flash"]; !exists {
			t.Errorf("missing gemini-3-flash in WebSearchModelIDs")
		}
	})

	t.Run("empty catalog is authoritative empty", func(t *testing.T) {
		body := []byte(`{"models":{}}`)
		hints, ok := ParseAntigravityModelCapabilityHints(body)
		if !ok {
			t.Fatal("expected ok to be true")
		}
		if hints.ModelIDs == nil {
			t.Fatal("expected non-nil empty ModelIDs")
		}
		if len(hints.ModelIDs) != 0 {
			t.Errorf("expected 0 models, got %d", len(hints.ModelIDs))
		}
	})

	t.Run("missing models field leaves ModelIDs nil", func(t *testing.T) {
		body := []byte(`{"webSearchModelIds":["gemini-3.5-flash-lite"]}`)
		hints, ok := ParseAntigravityModelCapabilityHints(body)
		if !ok {
			t.Fatal("expected ok to be true")
		}
		if hints.ModelIDs != nil {
			t.Fatal("expected nil ModelIDs for unknown catalog")
		}
		if len(hints.WebSearchModelIDs) != 1 {
			t.Errorf("got %d webSearchModelIds, want 1", len(hints.WebSearchModelIDs))
		}
	})

	t.Run("invalid json returns false", func(t *testing.T) {
		_, ok := ParseAntigravityModelCapabilityHints([]byte(`{not valid json`))
		if ok {
			t.Fatal("expected false for invalid JSON")
		}
	})

	t.Run("clones model IDs out of caller buffer", func(t *testing.T) {
		buf := []byte(`{"models":{"gemini-3-flash":{}},"webSearchModelIds":["gemini-3-flash"]}`)
		hints, ok := ParseAntigravityModelCapabilityHints(buf)
		if !ok {
			t.Fatal("expected ok to be true")
		}
		for i := range buf {
			buf[i] = 'x'
		}
		if _, exists := hints.ModelIDs["gemini-3-flash"]; !exists {
			t.Fatal("expected gemini-3-flash in ModelIDs after buffer mutation")
		}
		if _, exists := hints.WebSearchModelIDs["gemini-3-flash"]; !exists {
			t.Fatal("expected gemini-3-flash in WebSearchModelIDs after buffer mutation")
		}
	})
}

func TestPersistedAntigravityCapabilityHintsRoundTrip(t *testing.T) {
	updatedAt := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	expiresAt := updatedAt.Add(3 * time.Hour)
	userAgent := "antigravity/hub/2.34.0 (aidev_client; os_type=darwin; arch=arm64; cl=1026637980)"
	proxyWithCreds := "http://proxy-user:proxy-secret@proxy.example.com:8080"
	routeFingerprint := AntigravityCapabilityRouteFingerprint(proxyWithCreds, userAgent)
	if routeFingerprint == "" {
		t.Fatal("expected non-empty route fingerprint")
	}
	if strings.Contains(routeFingerprint, "proxy-user") || strings.Contains(routeFingerprint, "proxy-secret") || strings.Contains(routeFingerprint, "proxy.example.com") {
		t.Fatalf("route fingerprint leaked proxy details: %q", routeFingerprint)
	}
	if AntigravityCapabilityRouteFingerprint("", userAgent) == routeFingerprint {
		t.Fatal("expected different route fingerprints for direct vs proxy routes")
	}
	if AntigravityCapabilityRouteFingerprint("http://other-proxy:8080", userAgent) == routeFingerprint {
		t.Fatal("expected different route fingerprints for distinct proxy URLs")
	}
	if AntigravityCapabilityRouteFingerprint(proxyWithCreds, "antigravity/hub/2.35.0") == routeFingerprint {
		t.Fatal("expected different route fingerprints for distinct user agents")
	}
	if gotEmpty := AntigravityCapabilityRouteFingerprint(proxyWithCreds, "   "); gotEmpty != "" {
		t.Fatalf("expected empty fingerprint for empty user agent, got %q", gotEmpty)
	}

	hints := AntigravityModelCapabilityHints{
		ModelIDs: map[string]struct{}{
			"gemini-3-flash": {},
			"gemini-4-argon": {},
		},
		WebSearchModelIDs: map[string]struct{}{
			"gemini-3-flash": {},
		},
		UpdatedAt:        updatedAt,
		ExpiresAt:        expiresAt,
		RouteFingerprint: routeFingerprint,
	}
	cloned := hints.Clone()
	if !cloned.UpdatedAt.Equal(updatedAt) || !cloned.ExpiresAt.Equal(expiresAt) || cloned.RouteFingerprint != routeFingerprint {
		t.Fatalf("Clone() did not preserve freshness metadata: %+v", cloned)
	}

	project := "aicode-consumers"
	endpointWithUser := "https://user:password@cloudcode-pa.googleapis.com"
	expectedEndpoint := "https://cloudcode-pa.googleapis.com"

	serialized := BuildPersistedAntigravityCapabilityHints(project, endpointWithUser, hints)
	if ep, ok := serialized["endpoint"].(string); !ok || ep != expectedEndpoint {
		t.Errorf("expected endpoint %q, got %q", expectedEndpoint, ep)
	}
	if gotFP, ok := serialized["route_fingerprint"].(string); !ok || gotFP != routeFingerprint {
		t.Errorf("expected route_fingerprint %q, got %q", routeFingerprint, gotFP)
	}
	if gotUpdated, ok := serialized["updated_at"].(string); !ok || gotUpdated != updatedAt.Format(time.RFC3339) {
		t.Errorf("expected updated_at %q, got %q", updatedAt.Format(time.RFC3339), gotUpdated)
	}
	if gotExpires, ok := serialized["expires_at"].(string); !ok || gotExpires != expiresAt.Format(time.RFC3339) {
		t.Errorf("expected expires_at %q, got %q", expiresAt.Format(time.RFC3339), gotExpires)
	}

	metadata := map[string]any{
		AntigravityPersistedHintsMetaKey: serialized,
	}

	parsed, ok := ParsePersistedAntigravityCapabilityHints(metadata, project, expectedEndpoint)
	if !ok {
		t.Fatal("expected parse to succeed")
	}
	if len(parsed.ModelIDs) != 2 {
		t.Errorf("got %d models, want 2", len(parsed.ModelIDs))
	}
	if len(parsed.WebSearchModelIDs) != 1 {
		t.Errorf("got %d web search models, want 1", len(parsed.WebSearchModelIDs))
	}
	if !parsed.UpdatedAt.Equal(updatedAt) {
		t.Errorf("parsed.UpdatedAt = %v, want %v", parsed.UpdatedAt, updatedAt)
	}
	if !parsed.ExpiresAt.Equal(expiresAt) {
		t.Errorf("parsed.ExpiresAt = %v, want %v", parsed.ExpiresAt, expiresAt)
	}
	if parsed.RouteFingerprint != routeFingerprint {
		t.Errorf("parsed.RouteFingerprint = %q, want %q", parsed.RouteFingerprint, routeFingerprint)
	}

	// Legacy persisted entries without freshness fields remain valid as stale fallback.
	legacyMetadata := map[string]any{
		AntigravityPersistedHintsMetaKey: map[string]any{
			"project_id": project,
			"endpoint":   expectedEndpoint,
			"model_ids":  []any{"gemini-3-flash"},
		},
	}
	legacyParsed, okLegacy := ParsePersistedAntigravityCapabilityHints(legacyMetadata, project, expectedEndpoint)
	if !okLegacy {
		t.Fatal("expected legacy persisted metadata without timestamps to parse")
	}
	if !legacyParsed.UpdatedAt.IsZero() || !legacyParsed.ExpiresAt.IsZero() || legacyParsed.RouteFingerprint != "" {
		t.Errorf("expected zero freshness fields for legacy metadata, got %+v", legacyParsed)
	}

	// Malformed timestamp fields degrade to zero time without discarding valid model_ids.
	malformedMetadata := map[string]any{
		AntigravityPersistedHintsMetaKey: map[string]any{
			"project_id": project,
			"endpoint":   expectedEndpoint,
			"model_ids":  []any{"gemini-3-flash"},
			"updated_at": "not-a-timestamp",
			"expires_at": 12345,
		},
	}
	malformedParsed, okMalformed := ParsePersistedAntigravityCapabilityHints(malformedMetadata, project, expectedEndpoint)
	if !okMalformed {
		t.Fatal("expected persisted metadata with malformed timestamps to keep model catalog")
	}
	if !malformedParsed.UpdatedAt.IsZero() || !malformedParsed.ExpiresAt.IsZero() {
		t.Errorf("expected malformed timestamps to parse as zero time, got %+v", malformedParsed)
	}

	// Mismatched project
	if _, okMismatch := ParsePersistedAntigravityCapabilityHints(metadata, "other-project", expectedEndpoint); okMismatch {
		t.Error("expected mismatch for different project")
	}

	// Mismatched endpoint
	if _, okMismatch := ParsePersistedAntigravityCapabilityHints(metadata, project, "https://other.com"); okMismatch {
		t.Error("expected mismatch for different endpoint")
	}

	// Nil ModelIDs (unknown catalog) must not serialize as authoritative empty catalog
	if gotNil := BuildPersistedAntigravityCapabilityHints(project, expectedEndpoint, AntigravityModelCapabilityHints{}); gotNil != nil {
		t.Errorf("expected nil persisted hints for unknown catalog, got %v", gotNil)
	}

	// GrantFingerprint hashes refresh/access grants with domain separation, without storing plaintext secret.
	grantSecret := "secret-refresh-token-account-a"
	grantFP := AntigravityCapabilityGrantFingerprint(grantSecret, "")
	if grantFP == "" || strings.Contains(grantFP, grantSecret) {
		t.Fatalf("invalid grant fingerprint: %q", grantFP)
	}
	if AntigravityCapabilityGrantFingerprint("   ", "   ") != "" {
		t.Fatal("expected empty grant fingerprint for blank refresh and access tokens")
	}
	if AntigravityCapabilityGrantFingerprint("secret-refresh-token-account-b", "") == grantFP {
		t.Fatal("distinct refresh grants must produce distinct grant fingerprints")
	}
	// Access-token fallback hashes cleanly and never collides with an identical refresh_token string.
	accessFP := AntigravityCapabilityGrantFingerprint("", grantSecret)
	if accessFP == "" || strings.Contains(accessFP, grantSecret) {
		t.Fatalf("invalid access-token grant fingerprint: %q", accessFP)
	}
	if accessFP == grantFP {
		t.Fatal("refresh_token and access_token with identical string must not collide")
	}
	if AntigravityCapabilityGrantFingerprint(grantSecret, "different-access-token") != grantFP {
		t.Fatal("refresh_token must take precedence over access_token so access rotation preserves fingerprint")
	}
	hintsWithGrant := hints.Clone()
	hintsWithGrant.GrantFingerprint = grantFP
	serializedGrant := BuildPersistedAntigravityCapabilityHints(project, expectedEndpoint, hintsWithGrant)
	if gotGrant, okGrant := serializedGrant["grant_fingerprint"].(string); !okGrant || gotGrant != grantFP {
		t.Fatalf("serialized grant_fingerprint = %q (%v), want %q", gotGrant, okGrant, grantFP)
	}
	parsedGrant, okParsedGrant := ParsePersistedAntigravityCapabilityHints(
		map[string]any{AntigravityPersistedHintsMetaKey: serializedGrant},
		project,
		expectedEndpoint,
	)
	if !okParsedGrant || parsedGrant.GrantFingerprint != grantFP {
		t.Fatalf("parsed GrantFingerprint = %q (ok=%v), want %q", parsedGrant.GrantFingerprint, okParsedGrant, grantFP)
	}
}

func TestFetchAntigravityAvailableModels(t *testing.T) {
	t.Run("successful probe", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				t.Errorf("expected POST, got %s", r.Method)
			}
			if r.Header.Get("Authorization") != "Bearer test-token" {
				t.Errorf("unexpected authorization header: %s", r.Header.Get("Authorization"))
			}
			if r.Header.Get("Content-Type") != "application/json" {
				t.Errorf("unexpected content-type: %s", r.Header.Get("Content-Type"))
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"models":{"gemini-3-flash":{}},"webSearchModelIds":["gemini-3-flash"]}`))
		}))
		defer server.Close()

		hints, status := FetchAntigravityAvailableModels(context.Background(), AntigravityModelProbeRequest{
			BaseURLs:    []string{server.URL},
			AccessToken: "test-token",
			ProjectID:   "aicode-consumers",
		})
		if status != AntigravityProbeStatusSuccess {
			t.Fatalf("expected success, got %v", status)
		}
		if len(hints.ModelIDs) != 1 {
			t.Errorf("got %d models, want 1", len(hints.ModelIDs))
		}
	})

	t.Run("auth error 401", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
		}))
		defer server.Close()

		_, status := FetchAntigravityAvailableModels(context.Background(), AntigravityModelProbeRequest{
			BaseURLs:    []string{server.URL},
			AccessToken: "bad-token",
		})
		if status != AntigravityProbeStatusAuthError {
			t.Fatalf("expected auth error, got %v", status)
		}
	})

	t.Run("forbidden 403 distinct from 401 auth error", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusForbidden)
		}))
		defer server.Close()

		_, status := FetchAntigravityAvailableModels(context.Background(), AntigravityModelProbeRequest{
			BaseURLs:    []string{server.URL},
			AccessToken: "forbidden-token",
		})
		if status != AntigravityProbeStatusForbidden {
			t.Fatalf("expected forbidden status, got %v", status)
		}
	})

	t.Run("empty base urls returns transient error", func(t *testing.T) {
		_, status := FetchAntigravityAvailableModels(context.Background(), AntigravityModelProbeRequest{
			BaseURLs:    nil,
			AccessToken: "token",
		})
		if status != AntigravityProbeStatusTransientError {
			t.Fatalf("expected transient error, got %v", status)
		}
	})

	t.Run("empty access token returns auth error", func(t *testing.T) {
		_, status := FetchAntigravityAvailableModels(context.Background(), AntigravityModelProbeRequest{
			BaseURLs:    []string{"https://example.com"},
			AccessToken: "",
		})
		if status != AntigravityProbeStatusAuthError {
			t.Fatalf("expected auth error, got %v", status)
		}
	})

	t.Run("redirect is not followed", func(t *testing.T) {
		redirectTargetVisited := false
		targetServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			redirectTargetVisited = true
			w.WriteHeader(http.StatusOK)
		}))
		defer targetServer.Close()

		sourceServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, targetServer.URL, http.StatusFound)
		}))
		defer sourceServer.Close()

		_, status := FetchAntigravityAvailableModels(context.Background(), AntigravityModelProbeRequest{
			BaseURLs:    []string{sourceServer.URL},
			AccessToken: "token",
		})
		if redirectTargetVisited {
			t.Fatal("redirect target should not have been visited")
		}
		if status != AntigravityProbeStatusTransientError {
			t.Fatalf("expected transient error for 302 without redirect, got %v", status)
		}
	})
}

func TestFetchAntigravityAvailableModels_EnforcesHTTP11WithoutALPN(t *testing.T) {
	var mu sync.Mutex
	var clientHelloProtos []string
	var requestProto string
	var tlsVersion uint16
	var negotiatedProtocol string

	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requestProto = r.Proto
		if r.TLS != nil {
			tlsVersion = r.TLS.Version
			negotiatedProtocol = r.TLS.NegotiatedProtocol
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"models":{"gemini-3-flash":{}}}`))
	}))
	server.EnableHTTP2 = true
	server.TLS = &tls.Config{
		MinVersion: tls.VersionTLS13,
		MaxVersion: tls.VersionTLS13,
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			mu.Lock()
			clientHelloProtos = append([]string(nil), hello.SupportedProtos...)
			mu.Unlock()
			return nil, nil
		},
	}
	server.StartTLS()
	defer server.Close()

	var proxyConnCount int
	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "expected CONNECT", http.StatusMethodNotAllowed)
			return
		}
		targetConn, errDial := net.Dial("tcp", r.Host)
		if errDial != nil {
			http.Error(w, errDial.Error(), http.StatusBadGateway)
			return
		}
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			if errClose := targetConn.Close(); errClose != nil {
				t.Logf("close target conn error: %v", errClose)
			}
			http.Error(w, "hijack unsupported", http.StatusInternalServerError)
			return
		}
		clientConn, bufRW, errHijack := hijacker.Hijack()
		if errHijack != nil {
			if errClose := targetConn.Close(); errClose != nil {
				t.Logf("close target conn error: %v", errClose)
			}
			return
		}
		mu.Lock()
		proxyConnCount++
		mu.Unlock()
		if _, errWrite := io.WriteString(clientConn, "HTTP/1.1 200 Connection Established\r\n\r\n"); errWrite != nil {
			if errClose := clientConn.Close(); errClose != nil {
				t.Logf("close client conn error: %v", errClose)
			}
			if errClose := targetConn.Close(); errClose != nil {
				t.Logf("close target conn error: %v", errClose)
			}
			return
		}
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = io.Copy(targetConn, bufRW)
			if tcpConn, okTCP := targetConn.(*net.TCPConn); okTCP {
				_ = tcpConn.CloseWrite()
			}
		}()
		go func() {
			defer wg.Done()
			_, _ = io.Copy(clientConn, targetConn)
			if tcpConn, okTCP := clientConn.(*net.TCPConn); okTCP {
				_ = tcpConn.CloseWrite()
			}
		}()
		wg.Wait()
		if errClose := targetConn.Close(); errClose != nil {
			t.Logf("close target conn error: %v", errClose)
		}
		if errClose := clientConn.Close(); errClose != nil {
			t.Logf("close client conn error: %v", errClose)
		}
	}))
	defer proxyServer.Close()

	certPool := x509.NewCertPool()
	certPool.AddCert(server.Certificate())

	origDefault := http.DefaultTransport
	t.Cleanup(func() {
		http.DefaultTransport = origDefault
	})

	baseDefault, ok := origDefault.(*http.Transport)
	if !ok || baseDefault == nil {
		t.Fatal("expected http.DefaultTransport to be *http.Transport")
	}
	baseTransport := baseDefault.Clone()
	baseTransport.TLSClientConfig = &tls.Config{
		RootCAs:    certPool,
		NextProtos: []string{"h2", "http/1.1"},
	}
	http.DefaultTransport = baseTransport

	cases := []struct {
		name      string
		proxyURL  string
		wantProxy int
	}{
		{name: "empty proxy inherits default transport", proxyURL: "", wantProxy: 0},
		{name: "direct proxy", proxyURL: "direct", wantProxy: 0},
		{name: "http connect proxy", proxyURL: proxyServer.URL, wantProxy: 1},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			clientHelloProtos = nil
			requestProto = ""
			tlsVersion = 0
			negotiatedProtocol = ""
			proxyConnCount = 0
			mu.Unlock()

			hints, status := FetchAntigravityAvailableModels(context.Background(), AntigravityModelProbeRequest{
				BaseURLs:    []string{server.URL},
				ProxyURL:    tc.proxyURL,
				AccessToken: "test-token",
				ProjectID:   "aicode-consumers",
			})
			if status != AntigravityProbeStatusSuccess {
				t.Fatalf("status = %v, want %v", status, AntigravityProbeStatusSuccess)
			}
			if _, exists := hints.ModelIDs["gemini-3-flash"]; !exists {
				t.Fatalf("missing gemini-3-flash in hints: %+v", hints)
			}

			mu.Lock()
			gotHelloProtos := slices.Clone(clientHelloProtos)
			gotProto := requestProto
			gotTLSVersion := tlsVersion
			gotNegotiated := negotiatedProtocol
			gotProxyCount := proxyConnCount
			mu.Unlock()

			if len(gotHelloProtos) != 0 {
				t.Fatalf("ClientHello ALPN = %v, want no ALPN extension", gotHelloProtos)
			}
			if gotProto != "HTTP/1.1" {
				t.Fatalf("request protocol = %q, want HTTP/1.1", gotProto)
			}
			if gotTLSVersion != tls.VersionTLS13 {
				t.Fatalf("TLS version = %#x, want TLS 1.3", gotTLSVersion)
			}
			if gotNegotiated != "" {
				t.Fatalf("negotiated ALPN = %q, want empty", gotNegotiated)
			}
			if gotProxyCount != tc.wantProxy {
				t.Fatalf("proxy CONNECT count = %d, want %d", gotProxyCount, tc.wantProxy)
			}
			if !slices.Equal(baseTransport.TLSClientConfig.NextProtos, []string{"h2", "http/1.1"}) {
				t.Fatalf("default transport TLSClientConfig.NextProtos mutated: %v", baseTransport.TLSClientConfig.NextProtos)
			}
		})
	}
}

type stubRoundTripper func(*http.Request) (*http.Response, error)

func (f stubRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestFetchAntigravityAvailableModels_PreservesCustomDefaultRoundTripper(t *testing.T) {
	origDefault := http.DefaultTransport
	t.Cleanup(func() {
		http.DefaultTransport = origDefault
	})

	called := false
	http.DefaultTransport = stubRoundTripper(func(r *http.Request) (*http.Response, error) {
		called = true
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"models":{"gemini-3-flash":{}}}`)),
			Request:    r,
		}, nil
	})

	hints, status := FetchAntigravityAvailableModels(context.Background(), AntigravityModelProbeRequest{
		BaseURLs:    []string{"https://custom-roundtripper.invalid"},
		AccessToken: "test-token",
	})
	if !called {
		t.Fatal("expected custom http.DefaultTransport RoundTripper to be called")
	}
	if status != AntigravityProbeStatusSuccess {
		t.Fatalf("status = %v, want %v", status, AntigravityProbeStatusSuccess)
	}
	if _, exists := hints.ModelIDs["gemini-3-flash"]; !exists {
		t.Fatalf("missing gemini-3-flash in hints: %+v", hints)
	}
}

func TestNewAntigravityProbeTransport_HTTP11AndNoALPN(t *testing.T) {
	origDefault := http.DefaultTransport
	t.Cleanup(func() {
		http.DefaultTransport = origDefault
	})

	t.Run("handles typed-nil DefaultTransport", func(t *testing.T) {
		var typedNil *http.Transport
		http.DefaultTransport = typedNil

		tr, errTr := newAntigravityProbeTransport("")
		if errTr != nil {
			t.Fatalf("unexpected error: %v", errTr)
		}
		if tr == nil {
			t.Fatal("expected non-nil fallback *http.Transport")
		}
		if tr.ForceAttemptHTTP2 {
			t.Fatal("ForceAttemptHTTP2 = true, want false")
		}
		if tr.TLSNextProto == nil || len(tr.TLSNextProto) != 0 {
			t.Fatalf("TLSNextProto = %#v, want non-nil empty map", tr.TLSNextProto)
		}
		if tr.TLSClientConfig == nil || len(tr.TLSClientConfig.NextProtos) != 0 {
			t.Fatalf("TLSClientConfig = %#v, want non-nil config with empty NextProtos", tr.TLSClientConfig)
		}
	})

	t.Run("configures all proxy modes", func(t *testing.T) {
		http.DefaultTransport = origDefault
		for _, proxyURL := range []string{
			"",
			"direct",
			"http://127.0.0.1:8080",
			"https://127.0.0.1:8443",
			"socks5://127.0.0.1:1080",
			"socks5h://127.0.0.1:1080",
		} {
			tr, errTr := newAntigravityProbeTransport(proxyURL)
			if errTr != nil {
				t.Fatalf("proxy %q unexpected error: %v", proxyURL, errTr)
			}
			if tr == nil {
				t.Fatalf("proxy %q returned nil transport", proxyURL)
			}
			if tr.Protocols != nil {
				t.Fatalf("proxy %q Protocols = %v, want nil", proxyURL, tr.Protocols)
			}
			if tr.ForceAttemptHTTP2 {
				t.Fatalf("proxy %q ForceAttemptHTTP2 = true, want false", proxyURL)
			}
			if tr.TLSNextProto == nil || len(tr.TLSNextProto) != 0 {
				t.Fatalf("proxy %q TLSNextProto = %#v, want non-nil empty map", proxyURL, tr.TLSNextProto)
			}
			if tr.TLSClientConfig == nil || len(tr.TLSClientConfig.NextProtos) != 0 {
				t.Fatalf("proxy %q TLSClientConfig = %#v, want non-nil config with empty NextProtos", proxyURL, tr.TLSClientConfig)
			}
			tr.CloseIdleConnections()
		}
	})

	t.Run("strips explicit DefaultTransport Protocols HTTP/2 over real TLS", func(t *testing.T) {
		var mu sync.Mutex
		var clientHelloProtos []string
		var requestProto string
		var negotiatedProtocol string

		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			requestProto = r.Proto
			if r.TLS != nil {
				negotiatedProtocol = r.TLS.NegotiatedProtocol
			}
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"models":{"gemini-3-flash":{}}}`))
		}))
		server.EnableHTTP2 = true
		server.TLS = &tls.Config{
			MinVersion: tls.VersionTLS13,
			MaxVersion: tls.VersionTLS13,
			GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
				mu.Lock()
				clientHelloProtos = append([]string(nil), hello.SupportedProtos...)
				mu.Unlock()
				return nil, nil
			},
		}
		server.StartTLS()
		defer server.Close()

		certPool := x509.NewCertPool()
		certPool.AddCert(server.Certificate())

		baseDefault, ok := origDefault.(*http.Transport)
		if !ok || baseDefault == nil {
			t.Fatal("expected http.DefaultTransport to be *http.Transport")
		}
		explicitProtocols := &http.Protocols{}
		explicitProtocols.SetHTTP1(true)
		explicitProtocols.SetHTTP2(true)

		baseTransport := baseDefault.Clone()
		baseTransport.Protocols = explicitProtocols
		baseTransport.TLSClientConfig = &tls.Config{
			RootCAs: certPool,
		}
		http.DefaultTransport = baseTransport

		hints, status := FetchAntigravityAvailableModels(context.Background(), AntigravityModelProbeRequest{
			BaseURLs:    []string{server.URL},
			AccessToken: "test-token",
			ProjectID:   "aicode-consumers",
		})
		if status != AntigravityProbeStatusSuccess {
			t.Fatalf("status = %v, want %v", status, AntigravityProbeStatusSuccess)
		}
		if _, exists := hints.ModelIDs["gemini-3-flash"]; !exists {
			t.Fatalf("missing gemini-3-flash in hints: %+v", hints)
		}

		mu.Lock()
		gotHelloProtos := slices.Clone(clientHelloProtos)
		gotProto := requestProto
		gotNegotiated := negotiatedProtocol
		mu.Unlock()

		if len(gotHelloProtos) != 0 {
			t.Fatalf("ClientHello ALPN = %v, want no ALPN extension", gotHelloProtos)
		}
		if gotProto != "HTTP/1.1" {
			t.Fatalf("request protocol = %q, want HTTP/1.1", gotProto)
		}
		if gotNegotiated != "" {
			t.Fatalf("negotiated ALPN = %q, want empty", gotNegotiated)
		}
		if baseTransport.Protocols == nil || !baseTransport.Protocols.HTTP2() {
			t.Fatalf("default transport Protocols mutated: %v", baseTransport.Protocols)
		}
	})
}

func TestFetchAntigravityAvailableModels_OmitsEmptyProject(t *testing.T) {
	cases := []struct {
		name      string
		projectID string
		wantBody  string
	}{
		{name: "empty project id", projectID: "", wantBody: `{}`},
		{name: "whitespace project id", projectID: "  \t\n ", wantBody: `{}`},
		{name: "outside workspace project", projectID: "outside-of-project", wantBody: `{}`},
		{name: "default workspace project", projectID: "Projects/default-cli-project", wantBody: `{}`},
		{name: "local Sobi project", projectID: "  agy-sobi-project  ", wantBody: `{}`},
		{name: "non-empty project id", projectID: "  aicode-consumers  ", wantBody: `{"project":"aicode-consumers"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotBody string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				data, errRead := io.ReadAll(r.Body)
				if errRead != nil {
					t.Errorf("read request body: %v", errRead)
				}
				gotBody = strings.TrimSpace(string(data))
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"models":{"gemini-3-flash":{}}}`))
			}))
			defer server.Close()

			_, status := FetchAntigravityAvailableModels(context.Background(), AntigravityModelProbeRequest{
				BaseURLs:    []string{server.URL},
				AccessToken: "test-token",
				ProjectID:   tc.projectID,
			})
			if status != AntigravityProbeStatusSuccess {
				t.Fatalf("status = %v, want %v", status, AntigravityProbeStatusSuccess)
			}
			if gotBody != tc.wantBody {
				t.Fatalf("request body = %q, want %q", gotBody, tc.wantBody)
			}
		})
	}
}

func TestBuildAndParsePersistedAntigravityCapabilityHintsHashesUserTierEndpoint(t *testing.T) {
	const (
		rawWithCreds = "https://alice:secretpass@gateway.example"
		project      = "proj-tier-hash"
		endpoint     = "https://daily-cloudcode-pa.googleapis.com"
	)
	wantFP := coreauth.AntigravityAICodeEndpointFingerprint(rawWithCreds)
	if !strings.HasPrefix(wantFP, "sha256:") {
		t.Fatalf("wantFP = %q, want sha256: prefix", wantFP)
	}

	persisted := BuildPersistedAntigravityCapabilityHints(project, endpoint, AntigravityModelCapabilityHints{
		ModelIDs:               map[string]struct{}{"gemini-3-flash": {}},
		AICodeUserTier:         "PRO",
		AICodeUserTierEndpoint: rawWithCreds,
		AICodeFlagsLoaded:      true,
	})
	rawJSON, errMarshal := json.Marshal(persisted)
	if errMarshal != nil {
		t.Fatalf("json.Marshal() error = %v", errMarshal)
	}
	encoded := string(rawJSON)
	if strings.Contains(encoded, "alice") || strings.Contains(encoded, "secretpass") || strings.Contains(encoded, "gateway.example") {
		t.Fatalf("persisted hints leaked raw UserTierEndpoint or userinfo: %s", encoded)
	}
	if got, _ := persisted["aicode_user_tier_endpoint"].(string); got != wantFP {
		t.Fatalf("persisted aicode_user_tier_endpoint = %q, want %q", got, wantFP)
	}

	parsed, ok := ParsePersistedAntigravityCapabilityHints(map[string]any{
		"antigravity_capability_hints": persisted,
	}, project, endpoint)
	if !ok || parsed.AICodeUserTier != "PRO" || parsed.AICodeUserTierEndpoint != wantFP {
		t.Fatalf("ParsePersistedAntigravityCapabilityHints() = (%+v, %v), want UserTier=PRO UserTierEndpoint=%q", parsed, ok, wantFP)
	}

	// Legacy persisted metadata with a raw URL normalizes to the same fingerprint on parse.
	persisted["aicode_user_tier_endpoint"] = "https://gateway.example/"
	parsedLegacy, okLegacy := ParsePersistedAntigravityCapabilityHints(map[string]any{
		"antigravity_capability_hints": persisted,
	}, project, endpoint)
	if !okLegacy || parsedLegacy.AICodeUserTierEndpoint != wantFP {
		t.Fatalf("legacy ParsePersistedAntigravityCapabilityHints() = (%+v, %v), want UserTierEndpoint=%q", parsedLegacy, okLegacy, wantFP)
	}
}

func TestParseAntigravityModelDetailsField48AndThinkingLevelMax(t *testing.T) {
	body := []byte(`{
		"models": {
			"claude-opus-5-5-max": {
				"model": "MODEL_PLACEHOLDER_M700",
				"supportsMidConversationDeveloperInstructions": true,
				"thinkingLevel": 6
			},
			"gemini-4-neon-max": {
				"model": "MODEL_PLACEHOLDER_M701",
				"supports_mid_conversation_developer_instructions": true,
				"thinking_level": "THINKING_LEVEL_MAX"
			},
			"gemini-4-neon-xhigh": {
				"model": "MODEL_PLACEHOLDER_M468",
				"thinkingLevel": 7
			},
			"gemini-3-flash": {
				"model": "MODEL_PLACEHOLDER_M18",
				"supportsMidConversationDeveloperInstructions": false,
				"thinkingLevel": "HIGH"
			}
		}
	}`)

	hints, ok := ParseAntigravityModelCapabilityHints(body)
	if !ok {
		t.Fatal("ParseAntigravityModelCapabilityHints() = false, want true")
	}

	if _, exists := hints.MidConversationDeveloperInstructionsModelIDs["claude-opus-5-5-max"]; !exists {
		t.Fatalf("MidConversationDeveloperInstructionsModelIDs missing camelCase model: %+v", hints.MidConversationDeveloperInstructionsModelIDs)
	}
	if _, exists := hints.MidConversationDeveloperInstructionsModelIDs["gemini-4-neon-max"]; !exists {
		t.Fatalf("MidConversationDeveloperInstructionsModelIDs missing snake_case model: %+v", hints.MidConversationDeveloperInstructionsModelIDs)
	}
	if _, exists := hints.MidConversationDeveloperInstructionsModelIDs["gemini-3-flash"]; exists {
		t.Fatalf("MidConversationDeveloperInstructionsModelIDs should not include false model: %+v", hints.MidConversationDeveloperInstructionsModelIDs)
	}

	if got := hints.ModelThinkingLevels["claude-opus-5-5-max"]; got != "max" {
		t.Fatalf("ModelThinkingLevels[claude-opus-5-5-max] = %q, want max (enum 6)", got)
	}
	if got := hints.ModelThinkingLevels["gemini-4-neon-max"]; got != "max" {
		t.Fatalf("ModelThinkingLevels[gemini-4-neon-max] = %q, want max (THINKING_LEVEL_MAX)", got)
	}
	if got := hints.ModelThinkingLevels["gemini-4-neon-xhigh"]; got != "xhigh" {
		t.Fatalf("ModelThinkingLevels[gemini-4-neon-xhigh] = %q, want xhigh (enum 7)", got)
	}
	if got := hints.ModelThinkingLevels["gemini-3-flash"]; got != "high" {
		t.Fatalf("ModelThinkingLevels[gemini-3-flash] = %q, want high", got)
	}

	// Verify Clone deep-copies both new maps.
	cloned := hints.Clone()
	cloned.MidConversationDeveloperInstructionsModelIDs["mutated"] = struct{}{}
	cloned.ModelThinkingLevels["claude-opus-5-5-max"] = "low"
	if _, leaked := hints.MidConversationDeveloperInstructionsModelIDs["mutated"]; leaked {
		t.Fatal("Clone() leaked MidConversationDeveloperInstructionsModelIDs")
	}
	if hints.ModelThinkingLevels["claude-opus-5-5-max"] != "max" {
		t.Fatal("Clone() leaked ModelThinkingLevels")
	}

	// Verify persistence round-trip.
	serialized := BuildPersistedAntigravityCapabilityHints("proj-48", AntigravityModelBaseURLDaily, hints)
	parsed, okParse := ParsePersistedAntigravityCapabilityHints(map[string]any{
		AntigravityPersistedHintsMetaKey: serialized,
	}, "proj-48", AntigravityModelBaseURLDaily)
	if !okParse {
		t.Fatal("ParsePersistedAntigravityCapabilityHints() = false, want true")
	}
	if _, exists := parsed.MidConversationDeveloperInstructionsModelIDs["claude-opus-5-5-max"]; !exists {
		t.Fatalf("persisted MidConversationDeveloperInstructionsModelIDs lost claude-opus-5-5-max: %+v", parsed.MidConversationDeveloperInstructionsModelIDs)
	}
	if got := parsed.ModelThinkingLevels["claude-opus-5-5-max"]; got != "max" {
		t.Fatalf("persisted ModelThinkingLevels[claude-opus-5-5-max] = %q, want max", got)
	}

	// Verify NormalizeAntigravityThinkingLevel handles THINKING_LEVEL_MAX = 6 and strings.
	for _, tc := range []struct {
		in   any
		want string
	}{
		{int64(6), "max"},
		{6, "max"},
		{"THINKING_LEVEL_MAX", "max"},
		{"MAX", "max"},
		{"max", "max"},
		{int64(7), "xhigh"},
		{"THINKING_LEVEL_XHIGH", "xhigh"},
		{int64(0), ""},
		{"THINKING_LEVEL_UNSPECIFIED", ""},
	} {
		if got := NormalizeAntigravityThinkingLevel(tc.in); got != tc.want {
			t.Fatalf("NormalizeAntigravityThinkingLevel(%#v) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// Persisted ModelThinkingLevels must allow model ID equal to level ("max":"max"),
	// normalize valid enum strings ("THINKING_LEVEL_MAX" -> "max"), and drop unknown/empty levels.
	rawPersisted := BuildPersistedAntigravityCapabilityHints("proj-48-levels", AntigravityModelBaseURLDaily, hints)
	rawPersisted["modelThinkingLevels"] = map[string]any{
		"max":     "max",
		"model-a": "THINKING_LEVEL_MAX",
		"model-b": "bogus",
		"model-c": "",
	}
	parsedLevels, okLevels := ParsePersistedAntigravityCapabilityHints(map[string]any{
		AntigravityPersistedHintsMetaKey: rawPersisted,
	}, "proj-48-levels", AntigravityModelBaseURLDaily)
	if !okLevels {
		t.Fatal("ParsePersistedAntigravityCapabilityHints() with custom modelThinkingLevels = false, want true")
	}
	if len(parsedLevels.ModelThinkingLevels) != 2 {
		t.Fatalf("parsed ModelThinkingLevels = %#v, want exactly 2 entries (max and model-a)", parsedLevels.ModelThinkingLevels)
	}
	if got := parsedLevels.ModelThinkingLevels["max"]; got != "max" {
		t.Fatalf("parsed ModelThinkingLevels[max] = %q, want max", got)
	}
	if got := parsedLevels.ModelThinkingLevels["model-a"]; got != "max" {
		t.Fatalf("parsed ModelThinkingLevels[model-a] = %q, want max", got)
	}
	if _, exists := parsedLevels.ModelThinkingLevels["model-b"]; exists {
		t.Fatalf("unknown level for model-b must be dropped, got %#v", parsedLevels.ModelThinkingLevels)
	}
}

func TestParseAntigravityModelThinkingLevel100(t *testing.T) {
	body := []byte(`{
		"models": {
			"gemini-4-neon-low": {
				"model": "MODEL_PLACEHOLDER_M534",
				"thinkingLevel": 1
			},
			"gemini-4-neon-medium": {
				"model": "MODEL_PLACEHOLDER_M533",
				"thinkingLevel": 2
			},
			"gemini-4-neon-high": {
				"model": "MODEL_PLACEHOLDER_M532",
				"thinkingLevel": 3
			},
			"gemini-4-neon-xhigh": {
				"model": "MODEL_PLACEHOLDER_M535",
				"displayName": "Gemini 4 Neon (XHigh)",
				"maxTokens": 1048576,
				"maxOutputTokens": 262144,
				"supportsThinking": true,
				"thinkingLevel": 100
			},
			"gemini-4-hydrogen-xhigh": {
				"model": "MODEL_PLACEHOLDER_M528",
				"thinkingLevel": 100
			},
			"gemini-4-hydrogen-tiered-xhigh": {
				"model": "MODEL_PLACEHOLDER_M531",
				"thinkingLevel": 100
			},
			"gemini-pro-orchestrator-neon": {
				"model": "MODEL_PLACEHOLDER_M537",
				"thinkingLevel": 100
			},
			"gemini-flash-worker-agy": {
				"model": "MODEL_PLACEHOLDER_M669",
				"thinking_level": 100
			}
		}
	}`)

	hints, ok := ParseAntigravityModelCapabilityHints(body)
	if !ok {
		t.Fatal("ParseAntigravityModelCapabilityHints() = false, want true")
	}

	for _, tc := range []struct {
		id   string
		want string
	}{
		{"gemini-4-neon-low", "low"},
		{"gemini-4-neon-medium", "medium"},
		{"gemini-4-neon-high", "high"},
		{"gemini-4-neon-xhigh", "xhigh"},
		{"gemini-4-hydrogen-xhigh", "xhigh"},
		{"gemini-4-hydrogen-tiered-xhigh", "xhigh"},
		{"gemini-pro-orchestrator-neon", "xhigh"},
		{"gemini-flash-worker-agy", "xhigh"},
	} {
		if got := hints.ModelThinkingLevels[tc.id]; got != tc.want {
			t.Fatalf("ModelThinkingLevels[%s] = %q, want %q", tc.id, got, tc.want)
		}
	}

	for _, raw := range []any{int(100), int32(100), int64(100), float64(100)} {
		if got := NormalizeAntigravityThinkingLevel(raw); got != "xhigh" {
			t.Fatalf("NormalizeAntigravityThinkingLevel(%#v) = %q, want xhigh", raw, got)
		}
	}

	serialized := BuildPersistedAntigravityCapabilityHints("proj-level-100", AntigravityModelBaseURLDaily, hints)
	parsed, okParse := ParsePersistedAntigravityCapabilityHints(map[string]any{
		AntigravityPersistedHintsMetaKey: serialized,
	}, "proj-level-100", AntigravityModelBaseURLDaily)
	if !okParse {
		t.Fatal("ParsePersistedAntigravityCapabilityHints() = false, want true")
	}
	if got := parsed.ModelThinkingLevels["gemini-4-neon-xhigh"]; got != "xhigh" {
		t.Fatalf("persisted ModelThinkingLevels[gemini-4-neon-xhigh] = %q, want xhigh", got)
	}
}

func TestParseAntigravityModelCapabilityHints_TieredModelIDsAndDisabledFiltering(t *testing.T) {
	t.Run("tieredModelIds camelCase and snake_case parse clone and persist round-trip", func(t *testing.T) {
		for name, raw := range map[string]string{
			"camelCase": `{
				"models": {"gemini-3-flash": {"model": "MODEL_GEMINI_3_FLASH"}},
				"tieredModelIds": {
					"flashLite": ["Gemini-2.5-Flash-Lite", "gemini-2.5-flash-lite"],
					"flash": ["gemini-3-flash"],
					"pro": ["gemini-3.1-pro-high"]
				}
			}`,
			"snake_case": `{
				"models": {"gemini-3-flash": {"model": "MODEL_GEMINI_3_FLASH"}},
				"tiered_model_ids": {
					"flash_lite": ["gemini-2.5-flash-lite"],
					"flash": ["gemini-3-flash"],
					"pro": ["gemini-3.1-pro-high"]
				}
			}`,
		} {
			t.Run(name, func(t *testing.T) {
				hints, ok := ParseAntigravityModelCapabilityHints([]byte(raw))
				if !ok {
					t.Fatal("ParseAntigravityModelCapabilityHints() = false, want true")
				}
				if hints.TieredModelIDs == nil {
					t.Fatal("TieredModelIDs = nil, want populated")
				}
				if len(hints.TieredModelIDs.FlashLite) != 1 || hints.TieredModelIDs.FlashLite[0] != "gemini-2.5-flash-lite" {
					t.Fatalf("FlashLite = %#v, want [gemini-2.5-flash-lite]", hints.TieredModelIDs.FlashLite)
				}
				if len(hints.TieredModelIDs.Flash) != 1 || hints.TieredModelIDs.Flash[0] != "gemini-3-flash" {
					t.Fatalf("Flash = %#v, want [gemini-3-flash]", hints.TieredModelIDs.Flash)
				}
				if len(hints.TieredModelIDs.Pro) != 1 || hints.TieredModelIDs.Pro[0] != "gemini-3.1-pro-high" {
					t.Fatalf("Pro = %#v, want [gemini-3.1-pro-high]", hints.TieredModelIDs.Pro)
				}

				cloned := hints.Clone()
				cloned.TieredModelIDs.Pro[0] = "mutated"
				if hints.TieredModelIDs.Pro[0] != "gemini-3.1-pro-high" {
					t.Fatal("Clone() aliased TieredModelIDs slice")
				}

				persisted := BuildPersistedAntigravityCapabilityHints("proj-tiered", AntigravityModelBaseURLDaily, hints)
				restored, okRestore := ParsePersistedAntigravityCapabilityHints(map[string]any{
					AntigravityPersistedHintsMetaKey: persisted,
				}, "proj-tiered", AntigravityModelBaseURLDaily)
				if !okRestore || restored.TieredModelIDs == nil || len(restored.TieredModelIDs.FlashLite) != 1 || restored.TieredModelIDs.FlashLite[0] != "gemini-2.5-flash-lite" {
					t.Fatalf("persisted round-trip TieredModelIDs = %#v (ok=%v)", restored.TieredModelIDs, okRestore)
				}
			})
		}

		if _, ok := ParseAntigravityModelCapabilityHints([]byte(`{"models":{},"tieredModelIds":"not-an-object"}`)); ok {
			t.Fatal("invalid tieredModelIds type unexpectedly succeeded")
		}
	})

	t.Run("M-04 disabled true models are skipped from ModelIDs, capabilities, and ThinkingGroups", func(t *testing.T) {
		payload := []byte(`{
			"models": {
				"gemini-enabled-low": {
					"model": "MODEL_ENABLED_LOW",
					"maxOutputTokens": 8192,
					"supportsAdaptiveThinking": true
				},
				"gemini-enabled-high": {
					"model": "MODEL_ENABLED_HIGH",
					"disabled": true,
					"maxOutputTokens": 16384,
					"supportsAdaptiveThinking": true,
					"supportsMidConversationDeveloperInstructions": true,
					"thinkingLevel": 6
				}
			},
			"groupedModels": {
				"gemini-enabled": {
					"supportedThinkingLevels": [
						{"thinkingSuffix": "low"},
						{"thinkingSuffix": "high"}
					]
				}
			}
		}`)
		hints, ok := ParseAntigravityModelCapabilityHints(payload)
		if !ok {
			t.Fatal("ParseAntigravityModelCapabilityHints() = false, want true")
		}
		if _, exists := hints.ModelIDs["gemini-enabled-low"]; !exists {
			t.Fatal("expected enabled model in ModelIDs")
		}
		if _, leaked := hints.ModelIDs["gemini-enabled-high"]; leaked {
			t.Fatal("disabled model leaked into ModelIDs")
		}
		if _, leaked := hints.ModelEnums["gemini-enabled-high"]; leaked {
			t.Fatal("disabled model leaked into ModelEnums")
		}
		if _, leaked := hints.AdaptiveThinkingModelIDs["gemini-enabled-high"]; leaked {
			t.Fatal("disabled model leaked into AdaptiveThinkingModelIDs")
		}
		if _, leaked := hints.MidConversationDeveloperInstructionsModelIDs["gemini-enabled-high"]; leaked {
			t.Fatal("disabled model leaked into MidConversationDeveloperInstructionsModelIDs")
		}
		if _, leaked := hints.ModelThinkingLevels["gemini-enabled-high"]; leaked {
			t.Fatal("disabled model leaked into ModelThinkingLevels")
		}
		if _, leaked := hints.ThinkingGroups["gemini-enabled"]["high"]; leaked {
			t.Fatalf("disabled grouped variant leaked into ThinkingGroups: %#v", hints.ThinkingGroups)
		}
		if got := hints.ThinkingGroups["gemini-enabled"]["low"]; got != 8192 {
			t.Fatalf("enabled grouped variant limit = %d, want 8192", got)
		}

		allDisabled, okAll := ParseAntigravityModelCapabilityHints([]byte(`{"models":{"only-disabled":{"model":"MODEL_X","disabled":true}}}`))
		if !okAll || allDisabled.ModelIDs == nil || len(allDisabled.ModelIDs) != 0 {
			t.Fatalf("all-disabled catalog = %#v (ok=%v), want non-nil empty ModelIDs", allDisabled.ModelIDs, okAll)
		}
	})

	t.Run("M-04 explicitly disabled models are excluded from webSearchModelIds, tieredModelIds, and synthesized orchestrators", func(t *testing.T) {
		payload := []byte(`{
			"webSearchModelIds": [
				"gemini-disabled-search",
				"gemini-4-carbon-high",
				"gemini-pro-orchestrator"
			],
			"tieredModelIds": {
				"flash": ["gemini-disabled-search", "gemini-3-flash"],
				"pro": ["gemini-4-carbon-high", "gemini-pro-orchestrator"]
			},
			"models": {
				"gemini-disabled-search": {
					"model": "MODEL_DISABLED_SEARCH",
					"disabled": true
				},
				"gemini-3-flash": {
					"model": "MODEL_GEMINI_3_FLASH"
				},
				"gemini-4-carbon-high": {
					"model": "MODEL_GEMINI_4_CARBON_HIGH"
				},
				"gemini-pro-orchestrator": {
					"model": "MODEL_GEMINI_PRO_ORCHESTRATOR",
					"disabled": true
				}
			}
		}`)
		hints, ok := ParseAntigravityModelCapabilityHints(payload)
		if !ok {
			t.Fatal("ParseAntigravityModelCapabilityHints() = false, want true")
		}
		// Disabled model listed in webSearchModelIds must be excluded from WebSearchModelIDs and TieredModelIDs.
		if _, leaked := hints.WebSearchModelIDs["gemini-disabled-search"]; leaked {
			t.Fatalf("disabled model leaked into WebSearchModelIDs: %#v", hints.WebSearchModelIDs)
		}
		if _, exists := hints.WebSearchModelIDs["gemini-4-carbon-high"]; !exists {
			t.Fatalf("enabled model missing from WebSearchModelIDs: %#v", hints.WebSearchModelIDs)
		}
		// Explicitly disabled gemini-pro-orchestrator must NOT be re-synthesized even when gemini-4-carbon-high is enabled.
		if _, leaked := hints.ModelIDs[AntigravityOrchestratorProModelID]; leaked {
			t.Fatalf("disabled %s was re-synthesized into ModelIDs: %#v", AntigravityOrchestratorProModelID, hints.ModelIDs)
		}
		if _, leaked := hints.ModelEnums[AntigravityOrchestratorProModelID]; leaked {
			t.Fatalf("disabled %s was re-synthesized into ModelEnums: %#v", AntigravityOrchestratorProModelID, hints.ModelEnums)
		}
		if _, leaked := hints.WebSearchModelIDs[AntigravityOrchestratorProModelID]; leaked {
			t.Fatalf("disabled %s leaked into WebSearchModelIDs: %#v", AntigravityOrchestratorProModelID, hints.WebSearchModelIDs)
		}
		// An unlisted sibling orchestrator must not gain authorization.
		if _, okG1 := hints.ModelIDs[AntigravityOrchestratorProG1ModelID]; okG1 {
			t.Fatalf("unexpected unlisted %s in ModelIDs: %#v", AntigravityOrchestratorProG1ModelID, hints.ModelIDs)
		}
		if hints.TieredModelIDs == nil {
			t.Fatal("TieredModelIDs = nil, want populated")
		}
		if len(hints.TieredModelIDs.Flash) != 1 || hints.TieredModelIDs.Flash[0] != "gemini-3-flash" {
			t.Fatalf("TieredModelIDs.Flash = %#v, want [gemini-3-flash]", hints.TieredModelIDs.Flash)
		}
		if len(hints.TieredModelIDs.Pro) != 1 || hints.TieredModelIDs.Pro[0] != "gemini-4-carbon-high" {
			t.Fatalf("TieredModelIDs.Pro = %#v, want [gemini-4-carbon-high]", hints.TieredModelIDs.Pro)
		}
	})
}

func TestAICodeMendelPreservesIndependentFlags(t *testing.T) {
	for _, tc := range []struct {
		name               string
		specified, enabled bool
	}{
		{name: "absent"},
		{name: "false", specified: true},
		{name: "true", specified: true, enabled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &AICodeConfigResponse{BoolFlags: map[string]bool{
				coreauth.AntigravityAICodeFlagUseJetskiEndpoint:      true,
				coreauth.AntigravityAICodeFlagUseFetchLicenses:       true,
				coreauth.AntigravityAICodeFlagDarkLaunchQuotaStatus:  true,
				coreauth.AntigravityAICodeFlagShadowCallAICodeModels: false,
				"optional-experiment":                                true,
			}}
			if tc.specified {
				cfg.BoolFlags[coreauth.AntigravityAICodeFlagUseAICodeMendel] = tc.enabled
			}
			hints := MergeAICodeConfigIntoCapabilityHints(AntigravityModelCapabilityHints{}, cfg, nil, false)
			if !hints.AICodeFlagsLoaded || len(hints.AICodeExperimentFlags) != len(cfg.BoolFlags) {
				t.Fatalf("unexpected flags: %v", hints.AICodeExperimentFlags)
			}
			for name, want := range cfg.BoolFlags {
				if got, ok := hints.AICodeExperimentFlags[name]; !ok || got != want {
					t.Errorf("%s = (%v, %v), want (%v, true)", name, got, ok, want)
				}
			}
		})
	}
}

func TestPersistedAntigravityCatalogModelsRoundTrip(t *testing.T) {
	hints := AntigravityModelCapabilityHints{
		ModelIDs: map[string]struct{}{
			"gemini-4-neon-medium": {},
			"gemini-4-neon-empty":  {},
		},
		UnavailableModelIDs: map[string]struct{}{
			"gemini-4-legacy-disabled": {},
		},
		CatalogModels: map[string]AntigravityCatalogModel{
			"gemini-4-neon-medium": {
				DisplayName:      "Gemini 4 Neon (Medium)",
				Description:      "Balanced Neon tier",
				InputTokenLimit:  1048576,
				OutputTokenLimit: 65536,
				InputModalities:  []string{"text", "image", "invalid"},
				OutputModalities: []string{"text"},
				ThinkingLevels:   []string{"medium", "HIGH", "not-a-level"},
			},
			"gemini-4-neon-empty": {},
			"unlisted-model": {
				DisplayName: "Must Be Filtered",
			},
			"bad id with spaces": {
				DisplayName: "Must Be Rejected",
			},
		},
	}

	serialized := BuildPersistedAntigravityCapabilityHints("proj-catalog", AntigravityModelBaseURLDaily, hints)
	rawBytes, errMarshal := json.Marshal(serialized)
	if errMarshal != nil {
		t.Fatalf("json.Marshal() error = %v", errMarshal)
	}
	var decoded map[string]any
	if errUnmarshal := json.Unmarshal(rawBytes, &decoded); errUnmarshal != nil {
		t.Fatalf("json.Unmarshal() error = %v", errUnmarshal)
	}

	parsed, ok := ParsePersistedAntigravityCapabilityHints(map[string]any{
		AntigravityPersistedHintsMetaKey: decoded,
	}, "proj-catalog", AntigravityModelBaseURLDaily)
	if !ok {
		t.Fatal("ParsePersistedAntigravityCapabilityHints() = false, want true")
	}
	if len(parsed.CatalogModels) != 2 {
		t.Fatalf("len(CatalogModels) = %d, want 2 (%#v)", len(parsed.CatalogModels), parsed.CatalogModels)
	}
	got, okNeon := parsed.CatalogModels["gemini-4-neon-medium"]
	if !okNeon {
		t.Fatal("missing gemini-4-neon-medium descriptor")
	}
	if got.DisplayName != "Gemini 4 Neon (Medium)" || got.Description != "Balanced Neon tier" {
		t.Fatalf("text fields = (%q, %q)", got.DisplayName, got.Description)
	}
	if got.InputTokenLimit != 1048576 || got.OutputTokenLimit != 65536 {
		t.Fatalf("limits = (%d, %d), want (1048576, 65536)", got.InputTokenLimit, got.OutputTokenLimit)
	}
	if !slices.Equal(got.InputModalities, []string{"image", "text"}) {
		t.Fatalf("InputModalities = %#v, want [image text]", got.InputModalities)
	}
	if !slices.Equal(got.OutputModalities, []string{"text"}) {
		t.Fatalf("OutputModalities = %#v, want [text]", got.OutputModalities)
	}
	if !slices.Equal(got.ThinkingLevels, []string{"medium", "high"}) {
		t.Fatalf("ThinkingLevels = %#v, want [medium high]", got.ThinkingLevels)
	}
	if _, okEmpty := parsed.CatalogModels["gemini-4-neon-empty"]; !okEmpty {
		t.Fatal("empty catalog descriptor should be preserved when present in model_ids")
	}
	if _, leaked := parsed.CatalogModels["unlisted-model"]; leaked {
		t.Fatal("unlisted-model leaked into CatalogModels")
	}
	if _, okUnavailable := parsed.UnavailableModelIDs["gemini-4-legacy-disabled"]; !okUnavailable {
		t.Fatal("UnavailableModelIDs lost gemini-4-legacy-disabled across persistence round-trip")
	}
}
