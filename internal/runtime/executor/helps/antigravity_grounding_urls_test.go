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
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/httptransport"
)

type groundingURLRoundTripper func(*http.Request) (*http.Response, error)

func (f groundingURLRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestResolveAntigravityGroundingURLsResolvesVertexRedirects(t *testing.T) {
	t.Parallel()

	const redirectURL = "https://vertexaisearch.cloud.google.com/grounding-api-redirect/example-token"
	const resolvedURL = "https://example.com/weather"
	cacheKey := antigravityGroundingURLCacheKey{baseURL: antigravityGroundingHeadCacheKey, originalURI: redirectURL}
	antigravityGroundingURLCache.Delete(cacheKey)
	t.Cleanup(func() {
		antigravityGroundingURLCache.Delete(cacheKey)
	})

	var sawRedirectRequest bool
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", groundingURLRoundTripper(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodHead {
			t.Fatalf("method = %s, want HEAD", req.Method)
		}
		if req.URL.String() != redirectURL {
			t.Fatalf("url = %s, want %s", req.URL.String(), redirectURL)
		}
		sawRedirectRequest = true
		return &http.Response{
			StatusCode: http.StatusFound,
			Header: http.Header{
				"Location": []string{resolvedURL},
			},
			Body: io.NopCloser(strings.NewReader("")),
		}, nil
	}))

	input := []byte(`{
		"response": {
			"candidates": [{
				"groundingMetadata": {
					"groundingChunks": [
						{"web": {"uri": "` + redirectURL + `", "title": "Weather"}},
						{"web": {"uri": "https://already.example/source", "title": "Existing"}}
					]
				}
			}]
		}
	}`)

	output := ResolveAntigravityGroundingURLs(ctx, nil, nil, input)
	if !sawRedirectRequest {
		t.Fatal("expected resolver to request the vertex redirect")
	}
	if got := ojson.GetBytes(output, "response.candidates.0.groundingMetadata.groundingChunks.0.web.uri").String(); got != resolvedURL {
		t.Fatalf("resolved uri = %q, want %q; output=%s", got, resolvedURL, output)
	}
	if got := ojson.GetBytes(output, "response.candidates.0.groundingMetadata.groundingChunks.1.web.uri").String(); got != "https://already.example/source" {
		t.Fatalf("non-vertex uri = %q", got)
	}
}

func TestResolveAntigravityGroundingURLsWithTokenUsesAuthenticatedRewriteURI(t *testing.T) {
	const (
		redirectURL = "https://vertexaisearch.cloud.google.com/grounding-api-redirect/auth-token-123"
		resolvedURL = "https://docs.example.com/antigravity-spec"
		accessToken = "ya29.test-rewrite-uri-token"
	)

	t.Run("authenticated_http11_no_alpn_post_rewriteUri_and_preserves_rawThought", func(t *testing.T) {
		var reqCount atomic.Int32
		var sawMethod, sawPath, sawAuth, sawContentType, sawUA, sawProto, sawOriginalURI string
		var sawClientALPN []string

		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reqCount.Add(1)
			body, _ := io.ReadAll(r.Body)
			sawMethod = r.Method
			sawPath = r.URL.Path
			sawAuth = r.Header.Get("Authorization")
			sawContentType = r.Header.Get("Content-Type")
			sawUA = r.Header.Get("User-Agent")
			sawProto = r.Proto
			sawOriginalURI = ojson.GetBytesNoCopy(body, "originalUri").String()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"redirectUri":"`+resolvedURL+`"}`)
		}))
		srv.EnableHTTP2 = true
		srv.TLS = &tls.Config{
			GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
				sawClientALPN = append([]string(nil), hello.SupportedProtos...)
				return nil, nil
			},
		}
		srv.StartTLS()
		defer srv.Close()

		rootCAs := x509.NewCertPool()
		rootCAs.AddCert(srv.Certificate())
		baseTransport := &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: rootCAs, NextProtos: []string{"h2", "http/1.1"}},
			DialContext:     (&net.Dialer{}).DialContext,
		}
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", baseTransport)

		auth := &cliproxyauth.Auth{
			ID:       "rewrite-uri-auth",
			Provider: "antigravity",
		}
		input := []byte(`{
			"response": {
				"candidates": [{
					"content": {
						"role": "model",
						"parts": [
							{"thought": true, "rawThought": true, "text": "raw chain of thought"},
							{"thought": true, "rawThought": false, "text": "summary"},
							{"text": "Answer with citation."}
						]
					},
					"groundingMetadata": {
						"groundingChunks": [
							{"web": {"uri": "` + redirectURL + `", "title": "Spec 1"}},
							{"web": {"uri": "` + redirectURL + `", "title": "Spec Duplicate"}},
							{"web": {"uri": "https://direct.example/keep", "title": "Direct"}}
						]
					}
				}]
			}
		}`)

		doc := ojson.NewDoc(input)
		modified := ResolveAntigravityGroundingURLsWithTokenDoc(ctx, nil, auth, srv.URL, accessToken, doc)
		if !modified {
			t.Fatal("ResolveAntigravityGroundingURLsWithTokenDoc() = false, want true")
		}
		if got := reqCount.Load(); got != 1 {
			t.Fatalf("rewriteUri request count = %d, want 1 (deduplicated)", got)
		}
		if sawMethod != http.MethodPost {
			t.Fatalf("method = %q, want POST", sawMethod)
		}
		if sawPath != AntigravityRewriteURIPath {
			t.Fatalf("path = %q, want %q", sawPath, AntigravityRewriteURIPath)
		}
		if sawAuth != "Bearer "+accessToken {
			t.Fatalf("Authorization = %q, want Bearer %s", sawAuth, accessToken)
		}
		if sawContentType != "application/json" {
			t.Fatalf("Content-Type = %q, want application/json", sawContentType)
		}
		if !strings.HasPrefix(sawUA, "antigravity/") || strings.Contains(sawUA, "Go-http-client") {
			t.Fatalf("User-Agent = %q, want antigravity/... without Go-http-client", sawUA)
		}
		if sawProto != "HTTP/1.1" {
			t.Fatalf("protocol = %q, want HTTP/1.1", sawProto)
		}
		if len(sawClientALPN) != 0 {
			t.Fatalf("TLS ALPN SupportedProtos = %v, want empty (no ALPN)", sawClientALPN)
		}
		if sawOriginalURI != redirectURL {
			t.Fatalf("originalUri = %q, want %q", sawOriginalURI, redirectURL)
		}
		if got := doc.Get("response.candidates.0.groundingMetadata.groundingChunks.0.web.uri").String(); got != resolvedURL {
			t.Fatalf("chunk 0 uri = %q, want %q", got, resolvedURL)
		}
		if got := doc.Get("response.candidates.0.groundingMetadata.groundingChunks.1.web.uri").String(); got != resolvedURL {
			t.Fatalf("chunk 1 uri = %q, want %q", got, resolvedURL)
		}
		if got := doc.Get("response.candidates.0.groundingMetadata.groundingChunks.2.web.uri").String(); got != "https://direct.example/keep" {
			t.Fatalf("chunk 2 uri = %q, want direct URL unchanged", got)
		}
		rawTrue := doc.Get("response.candidates.0.content.parts.0.rawThought")
		if !rawTrue.Exists() || rawTrue.Type != ojson.True {
			t.Fatalf("parts.0.rawThought = exists:%v type:%v raw:%q, want boolean true", rawTrue.Exists(), rawTrue.Type, rawTrue.Raw)
		}
		rawFalse := doc.Get("response.candidates.0.content.parts.1.rawThought")
		if !rawFalse.Exists() || rawFalse.Type != ojson.False {
			t.Fatalf("parts.1.rawThought = exists:%v type:%v raw:%q, want explicit boolean false", rawFalse.Exists(), rawFalse.Type, rawFalse.Raw)
		}
	})

	t.Run("passthrough_transport_decorator_preserves_http11_no_alpn", func(t *testing.T) {
		var decoratorCalls atomic.Int32
		var sawProto string
		var sawClientALPN []string

		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sawProto = r.Proto
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"redirectUri":"`+resolvedURL+`"}`)
		}))
		srv.EnableHTTP2 = true
		srv.TLS = &tls.Config{
			GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
				sawClientALPN = append([]string(nil), hello.SupportedProtos...)
				return nil, nil
			},
		}
		srv.StartTLS()
		defer srv.Close()

		rootCAs := x509.NewCertPool()
		rootCAs.AddCert(srv.Certificate())
		baseTransport := &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: rootCAs, NextProtos: []string{"h2", "http/1.1"}},
			DialContext:     (&net.Dialer{}).DialContext,
		}
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", baseTransport)
		ctx = httptransport.WithDecorator(ctx, func(next http.RoundTripper) http.RoundTripper {
			return groundingURLRoundTripper(func(req *http.Request) (*http.Response, error) {
				decoratorCalls.Add(1)
				return next.RoundTrip(req)
			})
		})

		auth := &cliproxyauth.Auth{ID: "rewrite-uri-decorated-auth", Provider: "antigravity"}
		input := []byte(`{"candidates":[{"groundingMetadata":{"groundingChunks":[{"web":{"uri":"` + redirectURL + `"}}]}}]}`)
		out := ResolveAntigravityGroundingURLsWithToken(ctx, nil, auth, srv.URL, accessToken, input)
		if got := ojson.GetBytes(out, "candidates.0.groundingMetadata.groundingChunks.0.web.uri").String(); got != resolvedURL {
			t.Fatalf("resolved uri = %q, want %q", got, resolvedURL)
		}
		if got := decoratorCalls.Load(); got != 1 {
			t.Fatalf("decorator calls = %d, want 1", got)
		}
		if sawProto != "HTTP/1.1" {
			t.Fatalf("protocol = %q, want HTTP/1.1 even with active decorator", sawProto)
		}
		if len(sawClientALPN) != 0 {
			t.Fatalf("TLS ALPN SupportedProtos = %v, want empty (no ALPN) even with active decorator", sawClientALPN)
		}
	})

	t.Run("rejects_non_https_redirectUri_and_never_falls_back_to_unauthenticated_head", func(t *testing.T) {
		var sawHead atomic.Bool
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", groundingURLRoundTripper(func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodHead {
				sawHead.Store(true)
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"redirectUri":"http://insecure.example/x"}`)),
			}, nil
		}))
		input := []byte(`{"candidates":[{"groundingMetadata":{"groundingChunks":[{"web":{"uri":"` + redirectURL + `"}}]}}]}`)
		out := ResolveAntigravityGroundingURLsWithToken(ctx, nil, nil, "https://daily-cloudcode-pa.googleapis.com", accessToken, input)
		if sawHead.Load() {
			t.Fatal("unexpected fallback to unauthenticated HEAD request")
		}
		if got := ojson.GetBytes(out, "candidates.0.groundingMetadata.groundingChunks.0.web.uri").String(); got != redirectURL {
			t.Fatalf("insecure redirectUri should be rejected; got %q, want %q", got, redirectURL)
		}
	})
}

func TestAntigravityNewV1InternalSchemaFieldsPreserved(t *testing.T) {
	doc := ojson.NewDocString(`{
		"project": "proj-schema",
		"model": "gemini-4-carbon-high",
		"userAgent": "antigravity",
		"requestType": "agent",
		"request": {
			"contents": [{
				"role": "model",
				"parts": [{
					"thought": true,
					"rawThought": true,
					"text": "unfiltered reasoning trace"
				}, {
					"thought": true,
					"rawThought": false,
					"text": "summary"
				}]
			}],
			"generationConfig": {
				"thinkingConfig": {
					"includeThoughts": true,
					"includeRawThoughts": true,
					"enableThinking": true,
					"thinkingLevel": "HIGH"
				}
			},
			"implicitCacheConfig": {"enabled": true, "minTokens": 4096},
			"preambleConfig": {"mode": "SHARED"}
		}
	}`)
	out := SerializeAntigravityPayload(doc, true)
	if !ojson.GetBytes(out, "request.generationConfig.thinkingConfig.includeRawThoughts").Bool() {
		t.Fatalf("includeRawThoughts lost after SerializeAntigravityPayload: %s", out)
	}
	if !ojson.GetBytes(out, "request.generationConfig.thinkingConfig.enableThinking").Bool() {
		t.Fatalf("enableThinking lost after SerializeAntigravityPayload: %s", out)
	}
	rawTrue := ojson.GetBytes(out, "request.contents.0.parts.0.rawThought")
	if !rawTrue.Exists() || rawTrue.Type != ojson.True {
		t.Fatalf("Part[0].rawThought = exists:%v type:%v raw:%q, want boolean true", rawTrue.Exists(), rawTrue.Type, rawTrue.Raw)
	}
	rawFalse := ojson.GetBytes(out, "request.contents.0.parts.1.rawThought")
	if !rawFalse.Exists() || rawFalse.Type != ojson.False {
		t.Fatalf("Part[1].rawThought = exists:%v type:%v raw:%q, want explicit boolean false", rawFalse.Exists(), rawFalse.Type, rawFalse.Raw)
	}
	if !ojson.GetBytes(out, "request.implicitCacheConfig.enabled").Bool() || ojson.GetBytes(out, "request.implicitCacheConfig.minTokens").Int() != 4096 {
		t.Fatalf("implicitCacheConfig lost: %s", out)
	}
	if got := ojson.GetBytes(out, "request.preambleConfig.mode").String(); got != "SHARED" {
		t.Fatalf("preambleConfig lost: %s", out)
	}
}

func TestResolveAntigravityGroundingURLsPooledConcurrencyDrainAndCache(t *testing.T) {
	resetAntigravityGroundingURLCache()
	t.Cleanup(resetAntigravityGroundingURLCache)

	reqCtx, cancelReq := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelReq()

	const accessToken = "ya29.test-pooled-grounding-token"
	var (
		reqCount       atomic.Int32
		newConns       atomic.Int32
		active         atomic.Int32
		maxInFlight    atomic.Int32
		barrierEntered atomic.Int32
		barrierOnce    sync.Once
		barrierRelease = make(chan struct{})
		failIdx5       atomic.Bool
	)
	failIdx5.Store(true)

	redirectPrefix := "https://vertexaisearch.cloud.google.com/grounding-api-redirect/pooled-batch-"
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqCount.Add(1)
		cur := active.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer active.Add(-1)

		// Synchronize the first two concurrent workers without wall-clock sleeps
		// to deterministically prove concurrent execution under the 4-worker cap.
		// Selecting on reqCtx ensures a serial regression fails cleanly instead of hanging.
		if barrierEntered.Add(1) >= 2 {
			barrierOnce.Do(func() { close(barrierRelease) })
		} else {
			select {
			case <-barrierRelease:
			case <-r.Context().Done():
			case <-reqCtx.Done():
			}
		}

		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		origURI := ojson.GetBytesNoCopy(body, "originalUri").String()
		suffix := strings.TrimPrefix(origURI, redirectPrefix)
		if suffix == "5" && failIdx5.Load() {
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusServiceUnavailable)
			// Write a 2 KiB non-2xx body so connection reuse depends on draining.
			_, _ = io.WriteString(w, strings.Repeat("e", 2048))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, `{"redirectUri":"https://resolved.example/page-%s"}`, suffix)
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			newConns.Add(1)
		}
	}
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	rootCAs := x509.NewCertPool()
	rootCAs.AddCert(srv.Certificate())
	baseTransport := &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: rootCAs, NextProtos: []string{"h2", "http/1.1"}},
		DialContext:     (&net.Dialer{}).DialContext,
	}
	ctx := context.WithValue(reqCtx, "cliproxy.roundtripper", baseTransport)
	auth := &cliproxyauth.Auth{ID: "pooled-grounding-auth", Provider: "antigravity"}

	buildDoc := func() *ojson.Doc {
		var sb strings.Builder
		sb.WriteString(`{"response":{"candidates":[{"groundingMetadata":{"groundingChunks":[`)
		for i := 0; i < 6; i++ {
			if i > 0 {
				sb.WriteByte(',')
			}
			fmt.Fprintf(&sb, `{"web":{"uri":"%s%d","title":"Result %d"}}`, redirectPrefix, i, i)
		}
		// Add a duplicate redirect URL and a direct non-redirect URL.
		fmt.Fprintf(&sb, `,{"web":{"uri":"%s0","title":"Dup 0"}},{"web":{"uri":"https://direct.example/keep","title":"Direct"}}]}}]}}`, redirectPrefix)
		raw := sb.String()
		if !ojson.ValidBytes([]byte(raw)) {
			t.Fatalf("buildDoc produced invalid JSON: %s", raw)
		}
		return ojson.NewDocString(raw)
	}

	// Call 1: 6 unique URLs resolve concurrently via ONE pooled HTTP/1.1 client.
	doc1 := buildDoc()
	if !ResolveAntigravityGroundingURLsWithTokenDoc(ctx, nil, auth, srv.URL, accessToken, doc1) {
		t.Fatal("first ResolveAntigravityGroundingURLsWithTokenDoc() = false, want true")
	}
	if got := reqCount.Load(); got != 6 {
		t.Fatalf("first call rewriteUri requests = %d, want 6 (deduplicated)", got)
	}
	if got := maxInFlight.Load(); got < 2 || got > antigravityGroundingMaxConcurrency {
		t.Fatalf("maxInFlight = %d, want in [2, %d]", got, antigravityGroundingMaxConcurrency)
	}
	if got := newConns.Load(); got < 1 || got >= 6 || got > antigravityGroundingMaxConcurrency {
		t.Fatalf("newConns = %d, want pooled connection reuse (< 6 and <= %d)", got, antigravityGroundingMaxConcurrency)
	}
	for i := 0; i < 5; i++ {
		want := fmt.Sprintf("https://resolved.example/page-%d", i)
		if got := doc1.Get(fmt.Sprintf("response.candidates.0.groundingMetadata.groundingChunks.%d.web.uri", i)).String(); got != want {
			t.Fatalf("doc1 chunk[%d] uri = %q, want %q", i, got, want)
		}
	}
	if got := doc1.Get("response.candidates.0.groundingMetadata.groundingChunks.5.web.uri").String(); got != redirectPrefix+"5" {
		t.Fatalf("doc1 failed chunk[5] uri = %q, want original %q", got, redirectPrefix+"5")
	}
	if got := doc1.Get("response.candidates.0.groundingMetadata.groundingChunks.6.web.uri").String(); got != "https://resolved.example/page-0" {
		t.Fatalf("doc1 duplicate chunk[6] uri = %q, want https://resolved.example/page-0", got)
	}
	if got := doc1.Get("response.candidates.0.groundingMetadata.groundingChunks.7.web.uri").String(); got != "https://direct.example/keep" {
		t.Fatalf("doc1 direct chunk[7] uri = %q, want https://direct.example/keep", got)
	}

	// Call 2: Cached URLs (0..4) hit LRU cache with ZERO rewriteUri requests.
	doc2 := ojson.NewDocString(fmt.Sprintf(
		`{"candidates":[{"groundingMetadata":{"groundingChunks":[{"web":{"uri":"%s0"}},{"web":{"uri":"%s4"}}]}}]}`,
		redirectPrefix, redirectPrefix,
	))
	if !ResolveAntigravityGroundingURLsWithTokenDoc(ctx, nil, auth, srv.URL, accessToken, doc2) {
		t.Fatal("cached ResolveAntigravityGroundingURLsWithTokenDoc() = false, want true")
	}
	if got := reqCount.Load(); got != 6 {
		t.Fatalf("rewriteUri requests after cache hit = %d, want 6 (0 new requests)", got)
	}
	if got := doc2.Get("candidates.0.groundingMetadata.groundingChunks.0.web.uri").String(); got != "https://resolved.example/page-0" {
		t.Fatalf("doc2 chunk[0] uri = %q, want cached page-0", got)
	}
	if got := doc2.Get("candidates.0.groundingMetadata.groundingChunks.1.web.uri").String(); got != "https://resolved.example/page-4" {
		t.Fatalf("doc2 chunk[1] uri = %q, want cached page-4", got)
	}

	// Call 3: Previously failed URL (503) was NOT cached and resolves once upstream recovers.
	failIdx5.Store(false)
	doc3 := ojson.NewDocString(fmt.Sprintf(
		`{"candidates":[{"groundingMetadata":{"groundingChunks":[{"web":{"uri":"%s5"}}]}}]}`,
		redirectPrefix,
	))
	if !ResolveAntigravityGroundingURLsWithTokenDoc(ctx, nil, auth, srv.URL, accessToken, doc3) {
		t.Fatal("recovery ResolveAntigravityGroundingURLsWithTokenDoc() = false, want true")
	}
	if got := reqCount.Load(); got != 7 {
		t.Fatalf("rewriteUri requests after 503 recovery = %d, want 7", got)
	}
	if got := doc3.Get("candidates.0.groundingMetadata.groundingChunks.0.web.uri").String(); got != "https://resolved.example/page-5" {
		t.Fatalf("doc3 chunk[0] uri = %q, want https://resolved.example/page-5", got)
	}

	// Bounded 1024-entry LRU capacity eviction check.
	resetAntigravityGroundingURLCache()
	for i := 0; i <= antigravityGroundingURLCacheCapacity; i++ {
		antigravityGroundingURLCache.Set(antigravityGroundingURLCacheKey{
			baseURL:     srv.URL,
			originalURI: fmt.Sprintf("%scap-%d", redirectPrefix, i),
		}, fmt.Sprintf("https://resolved.example/cap-%d", i))
	}
	if _, ok := antigravityGroundingURLCache.Get(antigravityGroundingURLCacheKey{
		baseURL:     srv.URL,
		originalURI: redirectPrefix + "cap-0",
	}); ok {
		t.Fatal("oldest grounding LRU entry was not evicted after exceeding 1024-entry capacity")
	}
	if got, ok := antigravityGroundingURLCache.Get(antigravityGroundingURLCacheKey{
		baseURL:     srv.URL,
		originalURI: fmt.Sprintf("%scap-%d", redirectPrefix, antigravityGroundingURLCacheCapacity),
	}); !ok || got != fmt.Sprintf("https://resolved.example/cap-%d", antigravityGroundingURLCacheCapacity) {
		t.Fatalf("newest grounding LRU entry = (%q, %v), want cached", got, ok)
	}
}

func TestResolveAntigravityGroundingURLsWithTokenSkipsRewriteURIForAICodeHosts(t *testing.T) {
	resetAntigravityGroundingURLCache()
	t.Cleanup(resetAntigravityGroundingURLCache)

	const accessToken = "ya29.test-aicode-grounding-token"
	cfg := &config.Config{
		Antigravity: config.AntigravityConfig{
			UserAgentPlatform: "linux/amd64",
		},
	}
	wantUA := antigravityGroundingUserAgent(nil, cfg)

	aicodeHosts := []string{
		"https://aicode.googleapis.com",
		"https://businessaicode.googleapis.com",
		"https://preprod-aicode.sandbox.googleapis.com",
		"https://AICODE.GOOGLEAPIS.COM.:443/",
	}
	for idx, baseURL := range aicodeHosts {
		redirectURL := fmt.Sprintf("https://vertexaisearch.cloud.google.com/grounding-api-redirect/aicode-skip-%d", idx)
		resolvedURL := fmt.Sprintf("https://resolved.example/aicode-head-%d", idx)

		var sawRewriteURI atomic.Bool
		var headCalls atomic.Int32
		var sawUA, sawAuth string
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", groundingURLRoundTripper(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == AntigravityRewriteURIPath || req.Method == http.MethodPost {
				sawRewriteURI.Store(true)
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Header:     http.Header{},
					Body:       io.NopCloser(strings.NewReader("")),
				}, nil
			}
			if req.Method != http.MethodHead || req.URL.String() != redirectURL {
				t.Fatalf("unexpected request for %s: %s %s", baseURL, req.Method, req.URL.String())
			}
			headCalls.Add(1)
			sawUA = req.Header.Get("User-Agent")
			sawAuth = req.Header.Get("Authorization")
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{resolvedURL}},
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		}))

		doc := ojson.NewDocString(fmt.Sprintf(
			`{"candidates":[{"groundingMetadata":{"groundingChunks":[{"web":{"uri":%q}}]}}]}`,
			redirectURL,
		))
		if !ResolveAntigravityGroundingURLsWithTokenDoc(ctx, cfg, nil, baseURL, accessToken, doc) {
			t.Fatalf("ResolveAntigravityGroundingURLsWithTokenDoc(%s) = false, want true", baseURL)
		}
		if sawRewriteURI.Load() {
			t.Fatalf("unexpected POST %s sent to AICode host %s", AntigravityRewriteURIPath, baseURL)
		}
		if got := headCalls.Load(); got != 1 {
			t.Fatalf("HEAD calls for %s = %d, want 1", baseURL, got)
		}
		if sawAuth != "" {
			t.Fatalf("HEAD request for %s leaked Authorization header %q", baseURL, sawAuth)
		}
		if sawUA != wantUA || strings.Contains(sawUA, "Go-http-client") {
			t.Fatalf("HEAD User-Agent for %s = %q, want %q", baseURL, sawUA, wantUA)
		}
		if got := doc.Get("candidates.0.groundingMetadata.groundingChunks.0.web.uri").String(); got != resolvedURL {
			t.Fatalf("resolved uri for %s = %q, want %q", baseURL, got, resolvedURL)
		}
	}

	// Direct rewriteUri helper must also refuse AICode hosts without issuing HTTP calls.
	var directCalls atomic.Int32
	directCtx := context.WithValue(context.Background(), "cliproxy.roundtripper", groundingURLRoundTripper(func(req *http.Request) (*http.Response, error) {
		directCalls.Add(1)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"redirectUri":"https://should-not-resolve.example"}`)),
		}, nil
	}))
	const directRedirect = "https://vertexaisearch.cloud.google.com/grounding-api-redirect/direct-aicode"
	if got := resolveAntigravityGroundingURLViaRewriteURI(directCtx, cfg, nil, "https://aicode.googleapis.com", accessToken, directRedirect); got != directRedirect {
		t.Fatalf("resolveAntigravityGroundingURLViaRewriteURI(aicode) = %q, want unchanged %q", got, directRedirect)
	}
	directClient := NewProxyAwareHTTPClient(directCtx, cfg, nil, 0)
	if got := resolveAntigravityGroundingURLViaRewriteURIWithClient(directCtx, directClient, "https://businessaicode.googleapis.com", accessToken, wantUA, directRedirect); got != directRedirect {
		t.Fatalf("resolveAntigravityGroundingURLViaRewriteURIWithClient(businessaicode) = %q, want unchanged %q", got, directRedirect)
	}
	if got := directCalls.Load(); got != 0 {
		t.Fatalf("direct rewriteUri helpers on AICode hosts HTTP calls = %d, want 0", got)
	}

	// Contrast: daily-cloudcode-pa.googleapis.com is a CCPA v1internal host and must still use :rewriteUri.
	const ccpaRedirect = "https://vertexaisearch.cloud.google.com/grounding-api-redirect/ccpa-rewrite"
	const ccpaResolved = "https://resolved.example/ccpa-rewrite"
	var sawCCPARewrite atomic.Bool
	ccpaCtx := context.WithValue(context.Background(), "cliproxy.roundtripper", groundingURLRoundTripper(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodPost || req.URL.String() != "https://daily-cloudcode-pa.googleapis.com"+AntigravityRewriteURIPath {
			t.Fatalf("unexpected CCPA request: %s %s", req.Method, req.URL.String())
		}
		sawCCPARewrite.Store(true)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"redirectUri":"` + ccpaResolved + `"}`)),
		}, nil
	}))
	ccpaDoc := ojson.NewDocString(fmt.Sprintf(
		`{"candidates":[{"groundingMetadata":{"groundingChunks":[{"web":{"uri":%q}}]}}]}`,
		ccpaRedirect,
	))
	if !ResolveAntigravityGroundingURLsWithTokenDoc(ccpaCtx, cfg, nil, "https://daily-cloudcode-pa.googleapis.com", accessToken, ccpaDoc) {
		t.Fatal("ResolveAntigravityGroundingURLsWithTokenDoc(daily-cloudcode-pa) = false, want true")
	}
	if !sawCCPARewrite.Load() {
		t.Fatal("expected daily-cloudcode-pa.googleapis.com to use authenticated :rewriteUri")
	}
	if got := ccpaDoc.Get("candidates.0.groundingMetadata.groundingChunks.0.web.uri").String(); got != ccpaResolved {
		t.Fatalf("ccpa resolved uri = %q, want %q", got, ccpaResolved)
	}
}

func TestResolveAntigravityGroundingURLsHeadFallbackSetsUserAgentAndUsesCache(t *testing.T) {
	resetAntigravityGroundingURLCache()
	t.Cleanup(resetAntigravityGroundingURLCache)

	const (
		redirectOK   = "https://vertexaisearch.cloud.google.com/grounding-api-redirect/head-cache-ok"
		resolvedOK   = "https://resolved.example/head-cache-ok"
		redirectFail = "https://vertexaisearch.cloud.google.com/grounding-api-redirect/head-cache-fail"
		resolvedFail = "https://resolved.example/head-cache-recovered"
		redirectOne  = "https://vertexaisearch.cloud.google.com/grounding-api-redirect/head-single-ok"
		resolvedOne  = "https://resolved.example/head-single-ok"
	)

	auth := &cliproxyauth.Auth{
		ID:         "head-ua-auth",
		Provider:   "antigravity",
		Attributes: map[string]string{"user_agent": "antigravity/2.36.0 linux/amd64"},
	}
	wantUA := antigravityGroundingUserAgent(auth, nil)

	var (
		headCalls atomic.Int32
		failOnce  atomic.Bool
		mu        sync.Mutex
		seenUAs   []string
		rtErrs    []string
	)
	failOnce.Store(true)
	recordRTErr := func(msg string) (*http.Response, error) {
		mu.Lock()
		rtErrs = append(rtErrs, msg)
		mu.Unlock()
		return nil, fmt.Errorf("%s", msg)
	}

	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", groundingURLRoundTripper(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodHead {
			return recordRTErr(fmt.Sprintf("method = %s, want HEAD", req.Method))
		}
		if _, hasDeadline := req.Context().Deadline(); hasDeadline {
			return recordRTErr("HEAD fallback unexpectedly attached a request deadline; timeout must remain 0 per AGENTS.md")
		}
		headCalls.Add(1)
		mu.Lock()
		seenUAs = append(seenUAs, req.Header.Get("User-Agent"))
		mu.Unlock()

		switch req.URL.String() {
		case redirectOK:
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{resolvedOK}},
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		case redirectFail:
			if failOnce.Load() {
				return &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Header:     http.Header{},
					Body:       io.NopCloser(strings.NewReader("try later")),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{resolvedFail}},
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		case redirectOne:
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{resolvedOne}},
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		default:
			return recordRTErr(fmt.Sprintf("unexpected HEAD URL: %s", req.URL.String()))
		}
	}))

	// First batch call: resolves redirectOK and fails redirectFail.
	doc1 := ojson.NewDocString(fmt.Sprintf(
		`{"candidates":[{"groundingMetadata":{"groundingChunks":[{"web":{"uri":%q}},{"web":{"uri":%q}}]}}]}`,
		redirectOK, redirectFail,
	))
	if !ResolveAntigravityGroundingURLsDoc(ctx, nil, auth, doc1) {
		t.Fatal("first ResolveAntigravityGroundingURLsDoc() = false, want true")
	}
	if got := headCalls.Load(); got != 2 {
		t.Fatalf("HEAD calls after first batch = %d, want 2", got)
	}
	if got := doc1.Get("candidates.0.groundingMetadata.groundingChunks.0.web.uri").String(); got != resolvedOK {
		t.Fatalf("doc1 chunk[0] uri = %q, want %q", got, resolvedOK)
	}
	if got := doc1.Get("candidates.0.groundingMetadata.groundingChunks.1.web.uri").String(); got != redirectFail {
		t.Fatalf("doc1 failed chunk[1] uri = %q, want original %q", got, redirectFail)
	}
	if cached, ok := antigravityGroundingURLCache.Get(antigravityGroundingURLCacheKey{baseURL: "head", originalURI: redirectOK}); !ok || cached != resolvedOK {
		t.Fatalf("head cache entry for redirectOK = (%q, %v), want (%q, true)", cached, ok, resolvedOK)
	}
	if _, ok := antigravityGroundingURLCache.Get(antigravityGroundingURLCacheKey{baseURL: "head", originalURI: redirectFail}); ok {
		t.Fatal("failed HEAD resolution must not be cached")
	}

	// Second call for redirectOK must hit cache with 0 additional HEAD requests.
	doc2 := ojson.NewDocString(fmt.Sprintf(
		`{"candidates":[{"groundingMetadata":{"groundingChunks":[{"web":{"uri":%q}}]}}]}`,
		redirectOK,
	))
	if !ResolveAntigravityGroundingURLsDoc(ctx, nil, auth, doc2) {
		t.Fatal("cached ResolveAntigravityGroundingURLsDoc() = false, want true")
	}
	if got := headCalls.Load(); got != 2 {
		t.Fatalf("HEAD calls after cache hit = %d, want 2 (0 new requests)", got)
	}
	if got := doc2.Get("candidates.0.groundingMetadata.groundingChunks.0.web.uri").String(); got != resolvedOK {
		t.Fatalf("doc2 chunk[0] uri = %q, want cached %q", got, resolvedOK)
	}

	// Third call for previously failed redirectFail recovers and caches.
	failOnce.Store(false)
	doc3 := ojson.NewDocString(fmt.Sprintf(
		`{"candidates":[{"groundingMetadata":{"groundingChunks":[{"web":{"uri":%q}}]}}]}`,
		redirectFail,
	))
	if !ResolveAntigravityGroundingURLsDoc(ctx, nil, auth, doc3) {
		t.Fatal("recovery ResolveAntigravityGroundingURLsDoc() = false, want true")
	}
	if got := headCalls.Load(); got != 3 {
		t.Fatalf("HEAD calls after 503 recovery = %d, want 3", got)
	}
	if got := doc3.Get("candidates.0.groundingMetadata.groundingChunks.0.web.uri").String(); got != resolvedFail {
		t.Fatalf("doc3 chunk[0] uri = %q, want %q", got, resolvedFail)
	}

	// Direct single-URL helper resolveAntigravityGroundingURL also sets UA and uses cache.
	if got := resolveAntigravityGroundingURL(ctx, nil, auth, redirectOne); got != resolvedOne {
		t.Fatalf("first resolveAntigravityGroundingURL() = %q, want %q", got, resolvedOne)
	}
	if got := headCalls.Load(); got != 4 {
		t.Fatalf("HEAD calls after direct resolve = %d, want 4", got)
	}
	if got := resolveAntigravityGroundingURL(ctx, nil, auth, redirectOne); got != resolvedOne {
		t.Fatalf("cached resolveAntigravityGroundingURL() = %q, want %q", got, resolvedOne)
	}
	if got := headCalls.Load(); got != 4 {
		t.Fatalf("HEAD calls after direct cache hit = %d, want 4 (0 new requests)", got)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(rtErrs) > 0 {
		t.Fatalf("roundtripper errors: %s", strings.Join(rtErrs, "; "))
	}
	if len(seenUAs) != 4 {
		t.Fatalf("recorded User-Agent count = %d, want 4", len(seenUAs))
	}
	for i, ua := range seenUAs {
		if ua != wantUA || strings.Contains(ua, "Go-http-client") {
			t.Fatalf("HEAD request %d User-Agent = %q, want %q", i, ua, wantUA)
		}
	}
}

func TestAntigravityGroundingClientALPNFollowsSuppliedConfig(t *testing.T) {
	misc.SetAntigravityDefaultPlatform("")
	t.Cleanup(func() { misc.SetAntigravityDefaultPlatform("") })

	cfg := &config.Config{}
	cfg.Antigravity.UserAgentPlatform = "linux/amd64"
	client, cleanup := newAntigravityGroundingHTTP11Client(context.Background(), cfg, nil)
	defer cleanup()
	transport, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport = %T, want *http.Transport", client.Transport)
	}
	if got := transport.TLSClientConfig.NextProtos; len(got) != 1 || got[0] != "http/1.1" {
		t.Fatalf("grounding ALPN = %v, want [http/1.1]", got)
	}
}

func TestAntigravityGroundingClientALPNFollowsCredentialUserAgentOverride(t *testing.T) {
	misc.SetAntigravityDefaultPlatform("")
	cfg := &config.Config{}
	cfg.Antigravity.UserAgentPlatform = "linux/amd64"
	auth := &cliproxyauth.Auth{ID: "grounding-ua-override", Attributes: map[string]string{
		"user_agent": "antigravity/hub/2.39.0 (aidev_client; os_type=darwin; arch=arm64; cl=1038497264)",
	}}
	client, cleanup := newAntigravityGroundingHTTP11Client(context.Background(), cfg, auth)
	defer cleanup()
	if got := client.Transport.(*http.Transport).TLSClientConfig.NextProtos; got != nil {
		t.Fatalf("grounding ALPN with a macOS UA override = %v, want none", got)
	}
}

// The grounding client is paired with the User-Agent its rewriteUri requests send (antigravityGroundingUserAgent,
// with no custom headers), so its ALPN names the same platform.
func TestAntigravityGroundingClientALPNFollowsTheUserAgentSent(t *testing.T) {
	const linux = "antigravity/hub/2.39.0 (aidev_client; os_type=linux; arch=amd64; cl=1038497264)"
	const mac = "antigravity/2.36.0 darwin/arm64"
	for _, platform := range []string{"", "linux/amd64"} {
		for name, attrs := range map[string]map[string]string{
			"no-override":                 nil,
			"linux-user-agent":            {"user_agent": linux},
			"mac-user-agent":              {"user_agent": mac},
			"linux-header-mac-user-agent": {"header:User-Agent": linux, "user_agent": mac},
		} {
			t.Run(name+"/platform="+platform, func(t *testing.T) {
				misc.SetAntigravityDefaultPlatform(platform)
				t.Cleanup(func() { misc.SetAntigravityDefaultPlatform("") })
				cfg := &config.Config{}
				cfg.Antigravity.UserAgentPlatform = platform
				auth := &cliproxyauth.Auth{ID: "grounding-alpn", Provider: "antigravity", Attributes: attrs}
				client, cleanup := newAntigravityGroundingHTTP11Client(context.Background(), cfg, auth)
				defer cleanup()
				transport, ok := client.Transport.(*http.Transport)
				if !ok || transport.TLSClientConfig == nil {
					t.Fatalf("transport = %T, want *http.Transport with a TLS config", client.Transport)
				}
				sent := antigravityGroundingUserAgent(auth, cfg)
				if got, want := transport.TLSClientConfig.NextProtos, misc.AntigravityALPNProtocolsForUserAgent(sent); !slices.Equal(got, want) {
					t.Fatalf("ALPN = %v, want %v for the User-Agent sent (%q)", got, want, sent)
				}
			})
		}
	}
}
