package helps

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/auth/antigravityhttp"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/httptransport"
	log "github.com/sirupsen/logrus"
)

const (
	// AntigravityRewriteURIPath is the authenticated v1internal endpoint for resolving
	// Vertex AI Search grounding redirect URLs.
	AntigravityRewriteURIPath = "/v1internal:rewriteUri"

	maxAntigravityRewriteURIResponseBytes = 1 << 20
	antigravityGroundingURLCacheCapacity  = 1024
	antigravityGroundingMaxConcurrency    = 4
	antigravityGroundingDrainMaxBytes     = 4096
	antigravityGroundingHeadCacheKey      = "head"
)

type antigravityGroundingURLCacheKey struct {
	baseURL     string
	originalURI string
}

var antigravityGroundingURLCache = NewBoundedLRU[antigravityGroundingURLCacheKey, string](antigravityGroundingURLCacheCapacity)

func resetAntigravityGroundingURLCache() {
	antigravityGroundingURLCache.Purge()
}

func isAntigravityVertexSearchRedirect(rawURL string) bool {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	return parsed.Scheme == "https" &&
		parsed.Host == "vertexaisearch.cloud.google.com" &&
		strings.HasPrefix(parsed.Path, "/grounding-api-redirect/")
}

func antigravityGroundingUserAgent(auth *cliproxyauth.Auth, cfgs ...*config.Config) string {
	var configured string
	if auth != nil {
		if auth.Attributes != nil {
			configured = strings.TrimSpace(auth.Attributes["user_agent"])
		}
		if configured == "" && auth.Metadata != nil {
			if rawUA, ok := auth.Metadata["user_agent"].(string); ok {
				configured = strings.TrimSpace(rawUA)
			}
		}
	}
	if configured == "" && len(cfgs) > 0 && cfgs[0] != nil {
		return misc.AntigravityUserAgentForPlatform(cfgs[0].Antigravity.UserAgentPlatform)
	}
	return misc.AntigravityRequestUserAgent(configured)
}

func newAntigravityGroundingHTTP11Client(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth) (*http.Client, func()) {
	client := NewProxyAwareHTTPClient(httptransport.WithoutDecorator(ctx), cfg, auth, 0)
	client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}
	if client.Transport == nil {
		if defaultTr, ok := http.DefaultTransport.(*http.Transport); ok && defaultTr != nil {
			client.Transport = defaultTr.Clone()
		} else {
			client.Transport = &http.Transport{}
		}
	}
	cleanup := func() {}
	if tr, ok := client.Transport.(*http.Transport); ok && tr != nil {
		cloned := tr.Clone()
		cloned.Protocols = nil
		cloned.ForceAttemptHTTP2 = false
		cloned.TLSNextProto = make(map[string]func(authority string, c *tls.Conn) http.RoundTripper)
		if cloned.TLSClientConfig == nil {
			cloned.TLSClientConfig = &tls.Config{}
		} else {
			cloned.TLSClientConfig = cloned.TLSClientConfig.Clone()
		}
		cloned.TLSClientConfig.NextProtos = nil
		if cloned.MaxIdleConnsPerHost >= 0 && cloned.MaxIdleConnsPerHost < antigravityGroundingMaxConcurrency {
			cloned.MaxIdleConnsPerHost = antigravityGroundingMaxConcurrency
		}
		if cloned.MaxConnsPerHost <= 0 || cloned.MaxConnsPerHost > antigravityGroundingMaxConcurrency {
			cloned.MaxConnsPerHost = antigravityGroundingMaxConcurrency
		}
		client.Transport = cloned
		cleanup = cloned.CloseIdleConnections
	}
	client = httptransport.Decorate(ctx, client)
	return client, cleanup
}

func resolveAntigravityGroundingURLViaRewriteURI(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth, baseURL, accessToken, rawURL string) string {
	if !isAntigravityVertexSearchRedirect(rawURL) {
		return rawURL
	}
	trimmedBase := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	trimmedToken := strings.TrimSpace(accessToken)
	if trimmedBase == "" || trimmedToken == "" || cliproxyauth.IsAntigravityAICodeHost(trimmedBase) {
		return rawURL
	}
	cacheKey := antigravityGroundingURLCacheKey{baseURL: trimmedBase, originalURI: rawURL}
	if cached, ok := antigravityGroundingURLCache.Get(cacheKey); ok && cached != "" {
		return cached
	}
	client, cleanup := newAntigravityGroundingHTTP11Client(ctx, cfg, auth)
	defer cleanup()
	var accountTrack string
	if auth != nil {
		accountTrack = antigravity.AccountTrackForMetadata(auth.Metadata)
	}
	resolved := resolveAntigravityGroundingURLViaRewriteURIWithClientTrack(ctx, client, trimmedBase, trimmedToken, antigravityGroundingUserAgent(auth, cfg), accountTrack, rawURL)
	if resolved != "" && resolved != rawURL {
		antigravityGroundingURLCache.Set(cacheKey, resolved)
	}
	return resolved
}

func resolveAntigravityGroundingURLViaRewriteURIWithClient(ctx context.Context, client *http.Client, trimmedBase, trimmedToken, userAgent, rawURL string) string {
	return resolveAntigravityGroundingURLViaRewriteURIWithClientTrack(ctx, client, trimmedBase, trimmedToken, userAgent, "", rawURL)
}

func resolveAntigravityGroundingURLViaRewriteURIWithClientTrack(ctx context.Context, client *http.Client, trimmedBase, trimmedToken, userAgent, accountTrack, rawURL string) string {
	if client == nil || !isAntigravityVertexSearchRedirect(rawURL) || trimmedBase == "" || trimmedToken == "" || cliproxyauth.IsAntigravityAICodeHost(trimmedBase) {
		return rawURL
	}

	reqDoc := ojson.NewDocString("{}")
	if errSet := reqDoc.Set("originalUri", rawURL); errSet != nil {
		log.WithError(errSet).Debug("antigravity grounding url: build rewriteUri payload failed")
		return rawURL
	}

	endpoint := trimmedBase + AntigravityRewriteURIPath
	req, errReq := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(reqDoc.Bytes()))
	if errReq != nil {
		log.WithError(errReq).Debug("antigravity grounding url: create rewriteUri request failed")
		return rawURL
	}
	req.Header.Set("Authorization", "Bearer "+trimmedToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", userAgent)
	antigravityhttp.ApplyAccountTrack(req, accountTrack)

	resp, errDo := client.Do(req)
	if errDo != nil {
		log.WithError(errDo).Debug("antigravity grounding url: execute rewriteUri request failed")
		return rawURL
	}
	defer func() {
		// Drain short non-2xx or trailing bodies so HTTP/1.1 keep-alive connections
		// return cleanly to the pooled transport.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, antigravityGroundingDrainMaxBytes))
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("antigravity grounding url: close rewriteUri response body error: %v", errClose)
		}
	}()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return rawURL
	}
	bodyBytes, errRead := io.ReadAll(io.LimitReader(resp.Body, maxAntigravityRewriteURIResponseBytes))
	if errRead != nil {
		log.WithError(errRead).Debug("antigravity grounding url: read rewriteUri response failed")
		return rawURL
	}
	redirectURI := strings.TrimSpace(ojson.GetBytesNoCopy(bodyBytes, "redirectUri").String())
	if redirectURI == "" {
		redirectURI = strings.TrimSpace(ojson.GetBytesNoCopy(bodyBytes, "redirect_uri").String())
	}
	if redirectURI == "" {
		return rawURL
	}
	parsed, errParse := url.Parse(redirectURI)
	if errParse != nil || parsed.Scheme != "https" || parsed.Host == "" {
		return rawURL
	}
	return strings.Clone(redirectURI)
}

func resolveAntigravityGroundingURL(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth, rawURL string) string {
	if !isAntigravityVertexSearchRedirect(rawURL) {
		return rawURL
	}
	cacheKey := antigravityGroundingURLCacheKey{
		baseURL:     antigravityGroundingHeadCacheKey,
		originalURI: rawURL,
	}
	if cached, ok := antigravityGroundingURLCache.Get(cacheKey); ok && cached != "" {
		return cached
	}
	client := NewProxyAwareHTTPClient(ctx, cfg, auth, 0)
	client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}
	resolved := resolveAntigravityGroundingURLWithClient(ctx, client, antigravityGroundingUserAgent(auth, cfg), rawURL)
	if resolved != "" && resolved != rawURL {
		antigravityGroundingURLCache.Set(cacheKey, resolved)
	}
	return resolved
}

func resolveAntigravityGroundingURLWithClient(ctx context.Context, client *http.Client, userAgent, rawURL string) string {
	if client == nil || !isAntigravityVertexSearchRedirect(rawURL) {
		return rawURL
	}
	req, errReq := http.NewRequestWithContext(ctx, http.MethodHead, rawURL, nil)
	if errReq != nil {
		log.WithError(errReq).Debug("antigravity grounding url: create redirect request failed")
		return rawURL
	}
	if trimmedUA := strings.TrimSpace(userAgent); trimmedUA != "" {
		req.Header.Set("User-Agent", trimmedUA)
	}
	resp, errDo := client.Do(req)
	if errDo != nil {
		log.WithError(errDo).Debug("antigravity grounding url: resolve redirect failed")
		return rawURL
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, antigravityGroundingDrainMaxBytes))
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("antigravity grounding url: close redirect response body error: %v", errClose)
		}
	}()

	if resp.StatusCode < http.StatusMultipleChoices || resp.StatusCode >= http.StatusBadRequest {
		return rawURL
	}
	location := strings.TrimSpace(resp.Header.Get("Location"))
	if location == "" {
		return rawURL
	}
	parsed, errParse := url.Parse(location)
	if errParse != nil || parsed.Scheme != "https" || parsed.Host == "" {
		return rawURL
	}
	return location
}

// ResolveAntigravityGroundingURLs replaces Vertex Search redirect URLs in grounding chunks with their target URLs.
func ResolveAntigravityGroundingURLs(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth, payload []byte) []byte {
	return ResolveAntigravityGroundingURLsWithToken(ctx, cfg, auth, "", "", payload)
}

// ResolveAntigravityGroundingURLsWithToken replaces Vertex Search redirect URLs in grounding chunks using
// authenticated POST /v1internal:rewriteUri when a non-AICode baseURL and accessToken are provided.
func ResolveAntigravityGroundingURLsWithToken(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth, baseURL, accessToken string, payload []byte) []byte {
	if len(payload) == 0 {
		return payload
	}
	doc := ojson.NewDoc(payload)
	if !ResolveAntigravityGroundingURLsWithTokenDoc(ctx, cfg, auth, baseURL, accessToken, doc) {
		return payload
	}
	return doc.Bytes()
}

// ResolveAntigravityGroundingURLsDoc replaces Vertex Search redirect URLs in grounding chunks in place on doc.
func ResolveAntigravityGroundingURLsDoc(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth, doc *ojson.Doc) bool {
	return ResolveAntigravityGroundingURLsWithTokenDoc(ctx, cfg, auth, "", "", doc)
}

// ResolveAntigravityGroundingURLsWithTokenDoc replaces Vertex Search redirect URLs in grounding chunks
// in place on doc using authenticated POST /v1internal:rewriteUri when a non-AICode baseURL and accessToken are set.
func ResolveAntigravityGroundingURLsWithTokenDoc(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth, baseURL, accessToken string, doc *ojson.Doc) bool {
	if doc == nil || doc.Len() == 0 {
		return false
	}

	basePath := "response.candidates.0.groundingMetadata.groundingChunks"
	chunks := doc.Get(basePath)
	if !chunks.IsArray() {
		basePath = "candidates.0.groundingMetadata.groundingChunks"
		chunks = doc.Get(basePath)
	}
	if !chunks.IsArray() {
		return false
	}

	trimmedBase := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	trimmedToken := strings.TrimSpace(accessToken)
	useRewriteURI := trimmedBase != "" && trimmedToken != "" && !cliproxyauth.IsAntigravityAICodeHost(trimmedBase)
	cacheBaseURL := antigravityGroundingHeadCacheKey
	if useRewriteURI {
		cacheBaseURL = trimmedBase
	}

	type groundingTarget struct {
		index int
		uri   string
	}
	chunkArr := chunks.Array()
	targets := make([]groundingTarget, 0, len(chunkArr))
	resolved := make(map[string]string, len(chunkArr))
	uncached := make([]string, 0, len(chunkArr))
	for i, chunk := range chunkArr {
		uri := strings.TrimSpace(chunk.Get("web.uri").String())
		if uri == "" || !isAntigravityVertexSearchRedirect(uri) {
			continue
		}
		targets = append(targets, groundingTarget{index: i, uri: uri})
		if _, seen := resolved[uri]; seen {
			continue
		}
		if cached, ok := antigravityGroundingURLCache.Get(antigravityGroundingURLCacheKey{
			baseURL:     cacheBaseURL,
			originalURI: uri,
		}); ok && cached != "" {
			resolved[uri] = cached
			continue
		}
		resolved[uri] = uri
		uncached = append(uncached, uri)
	}
	if len(targets) == 0 {
		return false
	}

	if len(uncached) > 0 {
		var (
			client  *http.Client
			cleanup func()
		)
		userAgent := antigravityGroundingUserAgent(auth, cfg)
		if useRewriteURI {
			client, cleanup = newAntigravityGroundingHTTP11Client(ctx, cfg, auth)
		} else {
			client = NewProxyAwareHTTPClient(ctx, cfg, auth, 0)
			client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			}
			cleanup = func() {}
		}
		defer cleanup()

		var accountTrack string
		if auth != nil {
			accountTrack = antigravity.AccountTrackForMetadata(auth.Metadata)
		}
		resolveOne := func(rawURI string) string {
			if useRewriteURI {
				return resolveAntigravityGroundingURLViaRewriteURIWithClientTrack(ctx, client, trimmedBase, trimmedToken, userAgent, accountTrack, rawURI)
			}
			return resolveAntigravityGroundingURLWithClient(ctx, client, userAgent, rawURI)
		}

		results := make([]string, len(uncached))
		if len(uncached) == 1 {
			results[0] = resolveOne(uncached[0])
		} else {
			workers := min(len(uncached), antigravityGroundingMaxConcurrency)
			jobs := make(chan int, len(uncached))
			for idx := range uncached {
				jobs <- idx
			}
			close(jobs)
			var wg sync.WaitGroup
			wg.Add(workers)
			for w := 0; w < workers; w++ {
				go func() {
					defer wg.Done()
					for idx := range jobs {
						results[idx] = resolveOne(uncached[idx])
					}
				}()
			}
			wg.Wait()
		}

		for idx, rawURI := range uncached {
			resolvedURI := results[idx]
			resolved[rawURI] = resolvedURI
			if resolvedURI != "" && resolvedURI != rawURI {
				antigravityGroundingURLCache.Set(antigravityGroundingURLCacheKey{
					baseURL:     cacheBaseURL,
					originalURI: rawURI,
				}, resolvedURI)
			}
		}
	}

	modified := false
	for _, target := range targets {
		resolvedURI := resolved[target.uri]
		if resolvedURI == "" || resolvedURI == target.uri {
			continue
		}
		if errSet := doc.Set(fmt.Sprintf("%s.%d.web.uri", basePath, target.index), resolvedURI); errSet != nil {
			log.WithError(errSet).Debug("antigravity grounding url: set resolved url failed")
			continue
		}
		modified = true
	}
	return modified
}
