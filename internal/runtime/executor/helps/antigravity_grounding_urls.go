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

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/httptransport"
	log "github.com/sirupsen/logrus"
)

const (
	// AntigravityRewriteURIPath is the authenticated v1internal endpoint for resolving
	// Vertex AI Search grounding redirect URLs.
	AntigravityRewriteURIPath = "/v1internal:rewriteUri"

	maxAntigravityRewriteURIResponseBytes = 1 << 20
)

func isAntigravityVertexSearchRedirect(rawURL string) bool {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	return parsed.Scheme == "https" &&
		parsed.Host == "vertexaisearch.cloud.google.com" &&
		strings.HasPrefix(parsed.Path, "/grounding-api-redirect/")
}

func antigravityGroundingUserAgent(cfg *config.Config, auth *cliproxyauth.Auth) string {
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
	if configured != "" {
		return misc.AntigravityRequestUserAgent(configured)
	}
	// Present the same device platform as the generation request for this
	// credential; otherwise the authenticated rewriteUri call would expose a
	// second (default darwin/arm64) platform for the same account.
	if platform := AntigravityFingerprintPlatform(cfg, auth); platform != "" {
		return misc.AntigravityRequestUserAgent(misc.AntigravityUserAgentForPlatform(platform))
	}
	return misc.AntigravityRequestUserAgent("")
}

// AntigravityFingerprintPlatform resolves the User-Agent platform fragment for
// a credential from its fingerprint profile: the credential's own
// "fingerprint_profile" override (validated; an unrecognized value falls back)
// or the provider-wide antigravity.fingerprint-profile default, seeded by the
// stable credential ID. Every outbound Antigravity path for a credential must
// use this so the credential never presents two platforms. Empty means "use
// the built-in default platform".
func AntigravityFingerprintPlatform(cfg *config.Config, auth *cliproxyauth.Auth) string {
	global := ""
	if cfg != nil {
		global = cfg.Antigravity.FingerprintProfile
	}
	seed := ""
	if auth != nil {
		seed = auth.ID
	}
	return config.ResolveAntigravityCredentialFingerprintPlatform(antigravityCredentialFingerprintProfileRaw(auth), global, seed)
}

// antigravityCredentialFingerprintProfileRaw returns the credential's own
// "fingerprint_profile" override (attribute first, then metadata), unvalidated.
func antigravityCredentialFingerprintProfileRaw(auth *cliproxyauth.Auth) string {
	if auth == nil {
		return ""
	}
	if auth.Attributes != nil {
		if v := strings.TrimSpace(auth.Attributes["fingerprint_profile"]); v != "" {
			return v
		}
	}
	if auth.Metadata != nil {
		if v, ok := auth.Metadata["fingerprint_profile"].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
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
	if trimmedBase == "" || trimmedToken == "" {
		return rawURL
	}

	reqDoc := ojson.NewDocString("{}")
	if errSet := reqDoc.Set("originalUri", rawURL); errSet != nil {
		log.WithError(errSet).Debug("antigravity grounding url: build rewriteUri payload failed")
		return rawURL
	}

	client, cleanup := newAntigravityGroundingHTTP11Client(ctx, cfg, auth)
	defer cleanup()

	endpoint := trimmedBase + AntigravityRewriteURIPath
	req, errReq := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(reqDoc.Bytes()))
	if errReq != nil {
		log.WithError(errReq).Debug("antigravity grounding url: create rewriteUri request failed")
		return rawURL
	}
	req.Header.Set("Authorization", "Bearer "+trimmedToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", antigravityGroundingUserAgent(cfg, auth))

	resp, errDo := client.Do(req)
	if errDo != nil {
		log.WithError(errDo).Debug("antigravity grounding url: execute rewriteUri request failed")
		return rawURL
	}
	defer func() {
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
	return redirectURI
}

func resolveAntigravityGroundingURL(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth, rawURL string) string {
	if !isAntigravityVertexSearchRedirect(rawURL) {
		return rawURL
	}
	client := NewProxyAwareHTTPClient(ctx, cfg, auth, 0)
	client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}
	req, errReq := http.NewRequestWithContext(ctx, http.MethodHead, rawURL, nil)
	if errReq != nil {
		log.WithError(errReq).Debug("antigravity grounding url: create redirect request failed")
		return rawURL
	}
	resp, errDo := client.Do(req)
	if errDo != nil {
		log.WithError(errDo).Debug("antigravity grounding url: resolve redirect failed")
		return rawURL
	}
	defer func() {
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
// authenticated POST /v1internal:rewriteUri when baseURL and accessToken are provided.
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
// in place on doc using authenticated POST /v1internal:rewriteUri when baseURL and accessToken are set.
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

	useRewriteURI := strings.TrimSpace(baseURL) != "" && strings.TrimSpace(accessToken) != ""
	modified := false
	resolved := map[string]string{}
	for i, chunk := range chunks.Array() {
		uri := strings.TrimSpace(chunk.Get("web.uri").String())
		if uri == "" {
			continue
		}
		resolvedURI, ok := resolved[uri]
		if !ok {
			if useRewriteURI {
				resolvedURI = resolveAntigravityGroundingURLViaRewriteURI(ctx, cfg, auth, baseURL, accessToken, uri)
			} else {
				resolvedURI = resolveAntigravityGroundingURL(ctx, cfg, auth, uri)
			}
			resolved[uri] = resolvedURI
		}
		if resolvedURI == uri {
			continue
		}
		if errSet := doc.Set(fmt.Sprintf("%s.%d.web.uri", basePath, i), resolvedURI); errSet != nil {
			log.WithError(errSet).Debug("antigravity grounding url: set resolved url failed")
			continue
		}
		modified = true
	}
	return modified
}
