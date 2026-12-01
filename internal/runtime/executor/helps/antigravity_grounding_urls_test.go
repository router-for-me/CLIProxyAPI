package helps

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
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

func TestAntigravityGroundingRewriteURIDrawsFromPacingBudget(t *testing.T) {
	const redirectURL = "https://vertexaisearch.cloud.google.com/grounding-api-redirect/pace-token"
	var sends atomic.Int32
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", groundingURLRoundTripper(func(req *http.Request) (*http.Response, error) {
		sends.Add(1)
		return nil, io.EOF
	}))
	cfg := &config.Config{}
	cfg.Antigravity.RateLimit.RPM = 1
	auth := &cliproxyauth.Auth{ID: "grounding-pace-auth", Provider: "antigravity"}

	got := resolveAntigravityGroundingURLViaRewriteURI(ctx, cfg, auth, "https://example.invalid", "token", redirectURL)
	if got != redirectURL {
		t.Fatalf("failed rewrite must return the raw URL, got %q", got)
	}
	if sends.Load() != 1 {
		t.Fatalf("rewriteUri sends = %d, want 1", sends.Load())
	}
	p := antigravityPacers.get(auth.ID, 1)
	p.mu.Lock()
	tokens := p.tokens
	p.mu.Unlock()
	if tokens >= 0.5 {
		t.Fatalf("rewriteUri must consume a pacing token, bucket holds %v", tokens)
	}
}

func TestAntigravityGroundingRewriteURIHonorsPostPaceGuard(t *testing.T) {
	const redirectURL = "https://vertexaisearch.cloud.google.com/grounding-api-redirect/guard-token"
	var sends atomic.Int32
	rt := groundingURLRoundTripper(func(req *http.Request) (*http.Response, error) {
		sends.Add(1)
		return nil, io.EOF
	})
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", rt)
	ctx = WithAntigravityPostPaceGuard(ctx, func() (string, error) { return "", io.ErrClosedPipe })
	cfg := &config.Config{}
	cfg.Antigravity.RateLimit.RPM = 1
	auth := &cliproxyauth.Auth{ID: "grounding-guard-auth", Provider: "antigravity"}

	got := resolveAntigravityGroundingURLViaRewriteURI(ctx, cfg, auth, "https://example.invalid", "token", redirectURL)
	if got != redirectURL {
		t.Fatalf("guarded rewrite must return the raw URL, got %q", got)
	}
	if sends.Load() != 0 {
		t.Fatalf("rewriteUri sends = %d, want 0 when the post-pace guard rejects", sends.Load())
	}
	p := antigravityPacers.get(auth.ID, 1)
	p.mu.Lock()
	tokens := p.tokens
	p.mu.Unlock()
	if tokens < 0.99 {
		t.Fatalf("the permit must be refunded when the guard rejects, bucket holds %v", tokens)
	}
}

func TestAntigravityGroundingRewriteURIUsesTokenRefreshedAfterWait(t *testing.T) {
	const redirectURL = "https://vertexaisearch.cloud.google.com/grounding-api-redirect/fresh-token"
	var sawAuth atomic.Value
	rt := groundingURLRoundTripper(func(req *http.Request) (*http.Response, error) {
		sawAuth.Store(req.Header.Get("Authorization"))
		return nil, io.EOF
	})
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", rt)
	ctx = WithAntigravityPostPaceGuard(ctx, func() (string, error) { return "token-after-wait", nil })
	cfg := &config.Config{}
	cfg.Antigravity.RateLimit.RPM = 60
	auth := &cliproxyauth.Auth{ID: "grounding-fresh-token-auth", Provider: "antigravity"}
	_ = resolveAntigravityGroundingURLViaRewriteURI(ctx, cfg, auth, "https://example.invalid", "stale-token", redirectURL)
	if got, _ := sawAuth.Load().(string); got != "Bearer token-after-wait" {
		t.Fatalf("Authorization = %q, want the token revalidated after the pacing wait", got)
	}
}

func TestWithAntigravityPacedRedirectsChargesEachHop(t *testing.T) {
	const id = "paced-redirect-auth"
	hops := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			hops++
			http.Redirect(w, r, "/final", http.StatusTemporaryRedirect)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	client := WithAntigravityPacedRedirects(srv.Client(), id, 60)
	resp, errDo := client.Post(srv.URL+"/start", "application/json", strings.NewReader("{}"))
	if errDo != nil {
		t.Fatalf("Post() error = %v", errDo)
	}
	_ = resp.Body.Close()
	p := antigravityPacers.get(id, 60)
	p.mu.Lock()
	tokens := p.tokens
	p.mu.Unlock()
	// rpm=60 starts with a burst of 10; the followed hop must consume one permit.
	if hops != 1 || tokens > 9.5 {
		t.Fatalf("hops=%d tokens=%v: the redirect hop must draw a pacing permit", hops, tokens)
	}
}
