// Package executor provides runtime execution capabilities for various AI service providers.
// This file implements the Antigravity executor that proxies requests to the antigravity
// upstream using OAuth credentials.
package executor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	internalsignature "github.com/router-for-me/CLIProxyAPI/v8/internal/signature"
	antigravityclaude "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/antigravity/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/httptransport"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

const (
	antigravityBaseURLDaily                = "https://daily-cloudcode-pa.googleapis.com"
	antigravitySandboxBaseURLDaily         = "https://daily-cloudcode-pa.sandbox.googleapis.com"
	antigravityBaseURLProd                 = "https://cloudcode-pa.googleapis.com"
	antigravityCountTokensPath             = "/v1internal:countTokens"
	antigravityStreamPath                  = "/v1internal:streamGenerateContent"
	antigravityGeneratePath                = "/v1internal:generateContent"
	antigravityClientID                    = "1071006060591-tmhssin2h21lcre235vtolojh4g403ep.apps.googleusercontent.com"
	antigravityClientSecret                = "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"
	antigravityAuthType                    = "antigravity"
	antigravityRequestTokenSafetyWindow    = 5 * time.Minute
	antigravityCreditsHintRefreshInterval  = cliproxyauth.AntigravityCreditsHintRefreshInterval
	antigravityCreditsHintRefreshTimeout   = 5 * time.Second
	antigravityShortQuotaCooldownThreshold = 5 * time.Minute
	antigravityInstantRetryThreshold       = 3 * time.Second
	// systemInstruction              = "You are Antigravity, a powerful agentic AI coding assistant designed by the Google Deepmind team working on Advanced Agentic Coding.You are pair programming with a USER to solve their coding task. The task may require creating a new codebase, modifying or debugging an existing codebase, or simply answering a question.**Absolute paths only****Proactiveness**"
)

// AntigravityExecutor proxies requests to the antigravity upstream.
type AntigravityExecutor struct {
	cfg           *config.Config
	matcherMu     sync.RWMutex
	lastWordsKey  string
	cachedMatcher *helps.SensitiveWordMatcher

	// unaryMaxResponseBytes overrides antigravityUnaryMaxResponseBytes when > 0 (used in tests).
	unaryMaxResponseBytes int64
}

// NewAntigravityExecutor creates a new Antigravity executor instance.
//
// Parameters:
//   - cfg: The application configuration
//
// Returns:
//   - *AntigravityExecutor: A new Antigravity executor instance
func NewAntigravityExecutor(cfg *config.Config) *AntigravityExecutor {
	return &AntigravityExecutor{cfg: cfg}
}

func (e *AntigravityExecutor) getSensitiveWordMatcher() *helps.SensitiveWordMatcher {
	if e == nil || e.cfg == nil {
		return nil
	}
	words := e.cfg.Antigravity.SensitiveWords
	replacements := e.cfg.Antigravity.SensitiveWordsReplace
	patterns := e.cfg.Antigravity.SensitivePatternsReplace
	if len(words) == 0 && len(replacements) == 0 && len(patterns) == 0 {
		return nil
	}
	key := helps.SensitiveWordConfigCacheKeyWithPatterns(words, replacements, patterns)
	e.matcherMu.RLock()
	if e.lastWordsKey == key {
		m := e.cachedMatcher
		e.matcherMu.RUnlock()
		return m
	}
	e.matcherMu.RUnlock()

	e.matcherMu.Lock()
	defer e.matcherMu.Unlock()
	if e.lastWordsKey == key {
		return e.cachedMatcher
	}
	e.lastWordsKey = key
	e.cachedMatcher = helps.BuildAntigravitySensitiveWordMatcherWithPatterns(words, replacements, patterns)
	return e.cachedMatcher
}

func (e *AntigravityExecutor) obfuscateSensitiveWords(payload []byte) []byte {
	matcher := e.getSensitiveWordMatcher()
	if matcher == nil {
		return payload
	}
	return helps.ObfuscateSensitiveWordsInSystemInstruction(payload, matcher)
}

func (e *AntigravityExecutor) obfuscateSensitiveWordsDoc(doc *ojson.Doc) bool {
	if doc == nil {
		return false
	}
	matcher := e.getSensitiveWordMatcher()
	if matcher == nil {
		return false
	}
	return helps.ObfuscateSensitiveWordsInSystemInstructionDoc(doc, matcher)
}

// Each Antigravity credential gets its own HTTP/1.1 connection pool. Sessions routed
// to the same auth reuse that pool, while different OAuth identities never share a
// TCP/TLS connection, matching the native client's one-credential process model.
// The cache is bounded so pools cannot accumulate when keys churn.
var (
	antigravityBaseTransport = defaultAntigravityBaseTransport()
	antigravityTransports    = helps.NewTransportCache[antigravityTransportKey](antigravityTransportCacheCapacity)
)

const (
	// antigravityTransportCacheCapacity caps how many Antigravity connection pools stay
	// alive. The bound exists only to stop entries from accumulating when keys churn, for
	// example when a credential's proxy is rotated through the management API or when an
	// SDK embedder supplies a freshly built base transport per request.
	//
	// It is sized for large deployments on purpose. An unused cache entry costs under 1 KB
	// and no goroutines, so capacity is close to free, whereas evicting a pool that is
	// still in active use forces the next request on that credential to redo the TCP + TLS
	// handshake and defeats the point of caching. Credential counts in the low thousands
	// are expected once Home-managed pools are included.
	//
	// Capacity is therefore NOT the lever for bounding memory: an idle pooled connection
	// costs roughly 38 KB plus three goroutines, and that total is driven by live traffic
	// and reclaimed by IdleConnTimeout. Shrinking this number does not save that memory,
	// it only causes pool thrashing.
	antigravityTransportCacheCapacity = 8192

	// antigravityDefaultMaxIdleConnsPerHost sets the default number of idle connections
	// to retain per host per credential when connection pooling is enabled.
	// Matches Go's DefaultMaxIdleConnsPerHost (2) and the native Antigravity binary.
	antigravityDefaultMaxIdleConnsPerHost = 2

	// antigravityMaxAllowedMaxIdleConnsPerHost is the hard upper bound on MaxIdleConnsPerHost (100).
	// Prevents unbounded connection pool expansion in multi-credential environments.
	antigravityMaxAllowedMaxIdleConnsPerHost = 100

	// antigravityDefaultIdleConnTimeout is the default idle connection timeout (30 seconds).
	// Kept strictly far below Google Frontend (GFE / ESF) 240-second cutoff to prevent
	// client-side reuse of half-closed connections that cause connection resets.
	antigravityDefaultIdleConnTimeout = 30 * time.Second

	// antigravityMaxAllowedIdleConnTimeout is the hard upper bound on IdleConnTimeout (210 seconds).
	// Kept strictly below Google Frontend (GFE / ESF) 240.0-second HTTP/1.1 idle keep-alive cutoff
	// with a 30-second safety margin to eliminate timer race conditions.
	antigravityMaxAllowedIdleConnTimeout = 210 * time.Second

	// antigravityAnonymousTransportScope is the pool scope for auth objects that carry
	// no identity at all. Reaching it means the auth has no ID, no source path and no
	// token of any kind, so there is no credential to keep isolated and a single shared
	// pool is safe. Allocating a private pool per request instead would leak a
	// connection pool, and the goroutines managing it, on every call.
	antigravityAnonymousTransportScope = "anonymous"
)

type antigravityPoolSettings struct {
	shortMode                   bool
	idleConnTimeout             time.Duration
	maxIdleConnsPerHost         int
	maxIdleConnsPerHostExplicit bool
}

func resolveAntigravityPoolSettings(cfg *config.Config) antigravityPoolSettings {
	// By default, upstream connection pooling is disabled (shortMode = true, maxIdleConnsPerHost = -1)
	// to prevent socket buildup and stale connection errors across rotating credentials.
	settings := antigravityPoolSettings{
		shortMode:           true,
		maxIdleConnsPerHost: -1,
		idleConnTimeout:     0,
	}
	if cfg == nil {
		return settings
	}

	// Pooling is active ONLY when explicitly enabled: true
	if cfg.Antigravity.ConnectionPool.Enabled == nil || !*cfg.Antigravity.ConnectionPool.Enabled {
		return settings
	}

	// Enabled is true: initialize default pool settings
	settings.shortMode = false
	settings.idleConnTimeout = antigravityDefaultIdleConnTimeout
	settings.maxIdleConnsPerHost = antigravityDefaultMaxIdleConnsPerHost

	rawTimeout := strings.TrimSpace(cfg.Antigravity.ConnectionPool.IdleConnTimeout)
	if rawTimeout != "" {
		d, err := time.ParseDuration(rawTimeout)
		if err != nil {
			log.Warnf("antigravity executor: invalid idle-conn-timeout %q: %v, using default %v", rawTimeout, err, antigravityDefaultIdleConnTimeout)
		} else {
			if d <= 0 {
				settings.shortMode = true
				settings.maxIdleConnsPerHost = -1
				settings.idleConnTimeout = 0
				return settings
			}
			if d > antigravityMaxAllowedIdleConnTimeout {
				d = antigravityMaxAllowedIdleConnTimeout
			}
			settings.idleConnTimeout = d
		}
	}

	if cfg.Antigravity.ConnectionPool.MaxIdleConnsPerHost != nil {
		val := *cfg.Antigravity.ConnectionPool.MaxIdleConnsPerHost
		if val <= 0 {
			settings.shortMode = true
			settings.maxIdleConnsPerHost = -1
			settings.idleConnTimeout = 0
			return settings
		}
		if val > antigravityMaxAllowedMaxIdleConnsPerHost {
			val = antigravityMaxAllowedMaxIdleConnsPerHost
		}
		settings.maxIdleConnsPerHost = val
		settings.maxIdleConnsPerHostExplicit = true
	}

	if settings.maxIdleConnsPerHost < 0 {
		settings.shortMode = true
	}

	return settings
}

// ResetAntigravityTransports purges all cached Antigravity connection pools and closes their idle connections.
// Used during configuration hot-reloads to ensure updated pool parameters apply immediately.
func ResetAntigravityTransports() {
	antigravityTransports.Purge()
}

// AntigravityTransportsLen reports the current number of cached Antigravity transports.
func AntigravityTransportsLen() int {
	return antigravityTransports.Len()
}

// closeAntigravityAuthIdleTransports closes and removes all idle connections for the given auth.
func closeAntigravityAuthIdleTransports(auth *cliproxyauth.Auth) {
	if auth == nil {
		return
	}
	scope := antigravityTransportScope(auth)
	if scope == "" || scope == antigravityAnonymousTransportScope {
		return
	}
	antigravityTransports.CloseMatching(func(key antigravityTransportKey) bool {
		return key.credential == scope
	})
}

// antigravityTransportKey identifies one connection pool. At most one of proxy and
// base is set: proxy for a credential-scoped proxy pool, base for a transport handed
// in through the request context, and neither for a direct pool.
// Resolved pool settings (shortMode, idleConnTimeout, maxIdleConnsPerHost,
// maxIdleConnsPerHostExplicit) are included in the key to prevent stale transport
// reuse across configuration hot-reloads under load, and so is the ALPN profile of
// the configured platform (alpn), so a user-agent-platform reload gets new pools.
type antigravityTransportKey struct {
	credential                  string
	proxy                       string
	base                        *http.Transport
	shortMode                   bool
	idleConnTimeout             time.Duration
	maxIdleConnsPerHost         int
	maxIdleConnsPerHostExplicit bool
	alpn                        string
}

// antigravityALPNProtocols returns the ALPN protocols for the platform named by
// resolveUserAgent, the User-Agent of this credential's requests that apply no
// custom headers (OAuth refresh, token minting, the quota probe).
func antigravityALPNProtocols(auth *cliproxyauth.Auth, cfg *config.Config) []string {
	return misc.AntigravityALPNProtocolsForUserAgent(resolveUserAgent(auth, cfg))
}

// antigravityInferenceALPNProtocols returns the ALPN protocols of the inference
// pool, whose requests apply custom headers last (util.ApplyCustomHeadersFromAttrs):
// those of a static header:User-Agent, else antigravityALPNProtocols.
func antigravityInferenceALPNProtocols(auth *cliproxyauth.Auth, cfg *config.Config) []string {
	return antigravityInferenceALPNProtocolsForContext(context.Background(), auth, cfg)
}

// antigravityInferenceALPNProtocolsForContext is antigravityInferenceALPNProtocols
// for a turn: without a static header:User-Agent it follows the turn's User-Agent
// snapshot (antigravityTurnUserAgent).
func antigravityInferenceALPNProtocolsForContext(ctx context.Context, auth *cliproxyauth.Auth, cfg *config.Config) []string {
	if auth != nil {
		if userAgent := misc.AntigravityStaticCustomUserAgent(auth.Attributes); userAgent != "" {
			return misc.AntigravityALPNProtocolsForUserAgent(userAgent)
		}
	}
	return misc.AntigravityALPNProtocolsForUserAgent(antigravityTurnUserAgent(ctx, auth, cfg))
}

type antigravityTurnUserAgentKey struct{}

// withAntigravityTurnUserAgent snapshots the User-Agent when a turn starts, so every
// leg of it (first request, continuation, fallback) and its client's ALPN name the
// same platform even if the configuration is reloaded during the turn.
func withAntigravityTurnUserAgent(ctx context.Context, auth *cliproxyauth.Auth, cfg *config.Config) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, antigravityTurnUserAgentKey{}, resolveUserAgent(auth, cfg))
}

// antigravityTurnUserAgent returns the turn's User-Agent snapshot, or resolveUserAgent
// outside a turn.
func antigravityTurnUserAgent(ctx context.Context, auth *cliproxyauth.Auth, cfg *config.Config) string {
	if ctx != nil {
		if userAgent, ok := ctx.Value(antigravityTurnUserAgentKey{}).(string); ok && userAgent != "" {
			return userAgent
		}
	}
	return resolveUserAgent(auth, cfg)
}

func defaultAntigravityBaseTransport() *http.Transport {
	if transport, ok := http.DefaultTransport.(*http.Transport); ok && transport != nil {
		return transport
	}
	return &http.Transport{}
}

func cloneTransportWithHTTP11(base *http.Transport, alpn []string, cfgs ...*config.Config) *http.Transport {
	if base == nil {
		return nil
	}

	clone := base.Clone()
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	clone.Protocols = &protocols
	clone.ForceAttemptHTTP2 = false
	// Wipe TLSNextProto to prevent implicit HTTP/2 upgrade.
	clone.TLSNextProto = make(map[string]func(authority string, c *tls.Conn) http.RoundTripper)
	if clone.TLSClientConfig == nil {
		clone.TLSClientConfig = &tls.Config{}
	} else {
		clone.TLSClientConfig = clone.TLSClientConfig.Clone()
	}
	// HTTP/2 is disabled above; offer the ALPN protocols of the official client
	// for the request's platform (none, or http/1.1 for Linux x64).
	clone.TLSClientConfig.NextProtos = alpn
	applyAntigravityPoolLimits(clone, cfgs...)
	return clone
}

// applyAntigravityPoolLimits configures connection pool parameters for Antigravity.
// Default: IdleConnTimeout=30s, MaxIdleConnsPerHost=2.
// IdleConnTimeout is strictly capped at 210s (antigravityMaxAllowedIdleConnTimeout),
// keeping a 30s safety margin below the Google Frontend (GFE / ESF) 240s HTTP/1.1 idle cutoff.
// If short-lived connection mode is configured, MaxIdleConnsPerHost is set to -1
// so idle connections are closed immediately upon request completion.
func applyAntigravityPoolLimits(transport *http.Transport, cfgs ...*config.Config) {
	if transport == nil {
		return
	}
	var cfg *config.Config
	if len(cfgs) > 0 {
		cfg = cfgs[0]
	}
	settings := resolveAntigravityPoolSettings(cfg)
	if settings.shortMode {
		transport.MaxIdleConnsPerHost = -1
		transport.DisableKeepAlives = false
		transport.IdleConnTimeout = 0
		return
	}

	// If the operator base transport already disabled pooling (< 0), honor it.
	if transport.MaxIdleConnsPerHost < 0 {
		return
	}

	// Apply MaxIdleConnsPerHost:
	// If explicitly configured, honor the configured limit even when lower than the base transport.
	// Otherwise, ensure at least the default limit (Go treats 0 as DefaultMaxIdleConnsPerHost = 2)
	// while preserving larger operator-configured base transport limits.
	if settings.maxIdleConnsPerHostExplicit {
		transport.MaxIdleConnsPerHost = settings.maxIdleConnsPerHost
	} else if transport.MaxIdleConnsPerHost < settings.maxIdleConnsPerHost {
		transport.MaxIdleConnsPerHost = settings.maxIdleConnsPerHost
	}

	// MaxIdleConns caps the pool across all hosts.
	if transport.MaxIdleConns > 0 && transport.MaxIdleConns < transport.MaxIdleConnsPerHost {
		transport.MaxIdleConns = transport.MaxIdleConnsPerHost
	}

	// Apply IdleConnTimeout:
	// If the config explicitly specified a timeout, apply settings.idleConnTimeout.
	// If config did not specify a timeout:
	// - if base transport already has a timeout > 0, preserve it (capped at 210s).
	// - otherwise, apply default 30s.
	rawTimeout := ""
	if cfg != nil {
		rawTimeout = strings.TrimSpace(cfg.Antigravity.ConnectionPool.IdleConnTimeout)
	}
	if rawTimeout != "" {
		transport.IdleConnTimeout = settings.idleConnTimeout
	} else if transport.IdleConnTimeout == 0 || transport.IdleConnTimeout == 90*time.Second {
		transport.IdleConnTimeout = settings.idleConnTimeout
	} else if transport.IdleConnTimeout > antigravityMaxAllowedIdleConnTimeout {
		transport.IdleConnTimeout = antigravityMaxAllowedIdleConnTimeout
	}
}

// antigravityHTTP11Transport returns the HTTP/1.1 pool shared by every request that
// uses the same credential and the same base transport. The base is either the
// process default or a transport provided through the request context.
func antigravityHTTP11Transport(auth *cliproxyauth.Auth, base *http.Transport, cfgs ...*config.Config) *http.Transport {
	return antigravityHTTP11TransportForContext(context.Background(), auth, base, cfgs...)
}

func antigravityHTTP11TransportForContext(ctx context.Context, auth *cliproxyauth.Auth, base *http.Transport, cfgs ...*config.Config) *http.Transport {
	if base == nil {
		return nil
	}
	var cfg *config.Config
	if len(cfgs) > 0 {
		cfg = cfgs[0]
	}
	settings := resolveAntigravityPoolSettings(cfg)
	alpn := antigravityInferenceALPNProtocolsForContext(ctx, auth, cfg)
	key := antigravityTransportKey{
		credential:                  antigravityTransportScope(auth),
		base:                        base,
		shortMode:                   settings.shortMode,
		idleConnTimeout:             settings.idleConnTimeout,
		maxIdleConnsPerHost:         settings.maxIdleConnsPerHost,
		maxIdleConnsPerHostExplicit: settings.maxIdleConnsPerHostExplicit,
		alpn:                        strings.Join(alpn, ","),
	}
	transport, errGet := antigravityTransports.Get(key, func() (*http.Transport, error) {
		return cloneTransportWithHTTP11(base, alpn, cfgs...), nil
	})
	if errGet != nil {
		// Defensive only: the builder above cannot fail. Never return nil here, because a
		// nil Transport makes http.Client fall back to http.DefaultTransport, which
		// advertises h2 over ALPN and would break the Antigravity wire fingerprint.
		log.Debugf("antigravity executor: cache HTTP/1.1 transport failed: %v", errGet)
		return cloneTransportWithHTTP11(base, alpn, cfgs...)
	}
	return transport
}

// antigravityProxiedHTTP11Transport returns the credential-scoped HTTP/1.1 pool for
// one proxy setting, or nil when the proxy setting cannot be turned into a
// transport. Keying on the normalized proxy string rather than on a prebuilt
// transport keeps one pool per credential and proxy instead of one per request.
func antigravityProxiedHTTP11Transport(auth *cliproxyauth.Auth, proxyURL string, cfgs ...*config.Config) *http.Transport {
	return antigravityProxiedHTTP11TransportForContext(context.Background(), auth, proxyURL, cfgs...)
}

func antigravityProxiedHTTP11TransportForContext(ctx context.Context, auth *cliproxyauth.Auth, proxyURL string, cfgs ...*config.Config) *http.Transport {
	proxyURL = strings.TrimSpace(proxyURL)
	if proxyURL == "" {
		return nil
	}
	var cfg *config.Config
	if len(cfgs) > 0 {
		cfg = cfgs[0]
	}
	settings := resolveAntigravityPoolSettings(cfg)
	alpn := antigravityInferenceALPNProtocolsForContext(ctx, auth, cfg)
	key := antigravityTransportKey{
		credential:                  antigravityTransportScope(auth),
		proxy:                       proxyURL,
		shortMode:                   settings.shortMode,
		idleConnTimeout:             settings.idleConnTimeout,
		maxIdleConnsPerHost:         settings.maxIdleConnsPerHost,
		maxIdleConnsPerHostExplicit: settings.maxIdleConnsPerHostExplicit,
		alpn:                        strings.Join(alpn, ","),
	}
	transport, errGet := antigravityTransports.Get(key, func() (*http.Transport, error) {
		base, _, errBuild := proxyutil.BuildHTTPTransport(proxyURL)
		if errBuild != nil {
			return nil, errBuild
		}
		if base == nil {
			return nil, fmt.Errorf("antigravity executor: proxy setting produced no transport")
		}
		return cloneTransportWithHTTP11(base, alpn, cfgs...), nil
	})
	if errGet != nil {
		// The caller falls back to NewProxyAwareHTTPClient, which reports the failure
		// and applies the context transport fallback.
		return nil
	}
	return transport
}

// antigravityTransportScope returns the connection-pool scope for one credential.
// Runtime auths always carry an ID. The credential marker is included when available
// so replacing the account behind a stable ID cannot reuse the previous account's
// keep-alive TCP/TLS connections. Incomplete auth objects, such as those built by
// tests, plugins or SDK embedders, fall back to another stable marker so they neither
// share a pool with an unrelated OAuth identity nor allocate a fresh pool on every
// request.
func antigravityTransportScope(auth *cliproxyauth.Auth) string {
	if auth == nil {
		return antigravityAnonymousTransportScope
	}

	credentialScope := antigravityTransportCredentialScope(auth)
	identity := ""
	if id := strings.TrimSpace(auth.ID); id != "" {
		identity = "id:" + id
	} else if auth.Attributes != nil {
		if path := strings.TrimSpace(auth.Attributes[cliproxyauth.AttributePath]); path != "" {
			identity = "path:" + path
		} else if source := strings.TrimSpace(auth.Attributes[cliproxyauth.AttributeSource]); source != "" {
			identity = "source:" + source
		}
	}
	if identity != "" {
		if credentialScope != "" {
			return identity + "|" + credentialScope
		}
		if auth.RegistrationEpoch > 0 {
			return fmt.Sprintf("%s|epoch:%d", identity, auth.RegistrationEpoch)
		}
		return identity
	}
	if credentialScope != "" {
		return credentialScope
	}
	return antigravityAnonymousTransportScope
}

func antigravityTransportCredentialScope(auth *cliproxyauth.Auth) string {
	if auth == nil {
		return ""
	}
	// The refresh token is preferred over the access token because it stays stable
	// across access-token rotation. Refresh requests also run before any access token
	// exists, so this keeps their connection in the same credential pool.
	if refresh := helps.AuthMetadataRefreshToken(auth.Metadata); refresh != "" {
		return antigravityCredentialScope("refresh:", refresh)
	}
	if access := helps.AuthMetadataAccessToken(auth.Metadata); access != "" {
		return antigravityCredentialScope("token:", access)
	}
	return ""
}

// antigravityCredentialScope derives a pool scope from secret credential material.
// Only a short digest is retained, and it is never logged, so a pool key cannot be
// used to recover the credential it came from.
func antigravityCredentialScope(prefix, secret string) string {
	digest := sha256.Sum256([]byte(secret))
	return prefix + hex.EncodeToString(digest[:8])
}

// NewAntigravityProbeClientForUserAgent is NewAntigravityProbeClient for a probe that
// sends userAgent. When that User-Agent names a platform with another ALPN than the
// credential's inference connections, it returns nil, so the probe keeps its own
// transport, whose ALPN follows what it sends.
func NewAntigravityProbeClientForUserAgent(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth, userAgent string) *http.Client {
	if !slices.Equal(misc.AntigravityALPNProtocolsForUserAgent(userAgent), antigravityInferenceALPNProtocols(auth, cfg)) {
		return nil
	}
	return NewAntigravityProbeClient(ctx, cfg, auth)
}

// NewAntigravityProbeClient returns a borrowed, credential-scoped discovery client.
// A nil result leaves discovery on its original isolated transport.
func NewAntigravityProbeClient(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth) *http.Client {
	if cfg == nil || auth == nil || strings.TrimSpace(auth.ID) == "" || !cfg.Antigravity.ConnectionPool.ShareWithProbes || resolveAntigravityPoolSettings(cfg).shortMode {
		return nil
	}
	// Preserve the inference transport provider, but never an execution-scoped proxy override.
	ctx = cliproxyexecutor.WithoutRequestProxyURL(ctx)
	if proxyURL := antigravityProxyURL(ctx, cfg, auth); proxyURL != "" && antigravityProxiedHTTP11Transport(auth, proxyURL, cfg) == nil {
		return nil
	}
	return newAntigravityHTTPClient(httptransport.WithoutDecorator(ctx), cfg, auth, 0)
}

// newAntigravityTurnClient owns only the optional turn-local pool. Borrowed pools
// and caller-provided custom round trippers are never closed by this request.
func newAntigravityTurnClient(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth) (*http.Client, func()) {
	client := newAntigravityHTTPClient(httptransport.WithoutDecorator(ctx), cfg, auth, 0)
	cleanup := func() {}
	if cfg != nil && cfg.Antigravity.ConnectionPool.ReuseWithinTurn && resolveAntigravityPoolSettings(cfg).shortMode {
		if base, ok := client.Transport.(*http.Transport); ok && base != nil && !base.DisableKeepAlives {
			tr := base.Clone()
			tr.MaxIdleConnsPerHost = 1
			client.Transport = tr
			cleanup = tr.CloseIdleConnections
		}
	}
	if cfg != nil && cfg.Antigravity.GzipRequestMinBytes != nil && *cfg.Antigravity.GzipRequestMinBytes >= 0 {
		client.Transport = helps.AntigravityGzipTransport{Base: client.Transport, MinBytes: *cfg.Antigravity.GzipRequestMinBytes}
	}
	return httptransport.Decorate(ctx, client), cleanup
}

// newAntigravityHTTPClient creates an HTTP client specifically for Antigravity,
// enforcing HTTP/1.1 by disabling HTTP/2 to match the native Antigravity client, which
// never uses h2 and offers the ALPN of its platform (none, or http/1.1 on Linux x64).
// The underlying Transport is always shared so keep-alive connections survive across
// requests instead of forcing a fresh TCP + TLS handshake every time.
func newAntigravityHTTPClient(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth, timeout time.Duration) (clientOut *http.Client) {
	defer func() { clientOut = httptransport.Decorate(ctx, clientOut) }()
	// Native Antigravity reuses one transport across requests. Opt into a
	// credential-scoped proxy transport only here so other providers keep their
	// existing lifecycle and different OAuth identities remain isolated.
	if proxyURL := antigravityProxyURL(ctx, cfg, auth); proxyURL != "" {
		if transport := antigravityProxiedHTTP11TransportForContext(ctx, auth, proxyURL, cfg); transport != nil {
			return &http.Client{Transport: transport, Timeout: timeout}
		}
		// Fall through so NewProxyAwareHTTPClient reports the failure and applies the
		// context transport fallback, preserving the previous behavior.
	}

	client := helps.NewProxyAwareHTTPClient(httptransport.WithoutDecorator(ctx), cfg, auth, timeout)
	// Direct requests share an HTTP/1.1 pool only within the selected credential.
	if client.Transport == nil {
		client.Transport = antigravityHTTP11TransportForContext(ctx, auth, antigravityBaseTransport, cfg)
		return client
	}

	// Preserve a context-provided transport while forcing HTTP/1.1. The cache key
	// includes credential identity, so sharing the base does not share TLS pools.
	transport, ok := client.Transport.(*http.Transport)
	if !ok {
		// A RoundTripper that is not an *http.Transport owns its own protocol behavior.
		return client
	}
	if transport == nil {
		// A typed-nil *http.Transport still satisfies the interface nil check in
		// NewProxyAwareHTTPClient. Leaving it in place would make http.Client fall back
		// to http.DefaultTransport, which advertises h2 over ALPN and breaks the
		// Antigravity fingerprint, so substitute the process base transport.
		transport = antigravityBaseTransport
	}
	client.Transport = antigravityHTTP11TransportForContext(ctx, auth, transport, cfg)
	return client
}

func antigravityProxyURL(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth) string {
	if proxyURL := cliproxyexecutor.RequestProxyURL(ctx); proxyURL != "" {
		return proxyURL
	}
	if auth != nil {
		if proxyURL := strings.TrimSpace(auth.ProxyURL); proxyURL != "" {
			return proxyURL
		}
	}
	if cfg != nil {
		return strings.TrimSpace(cfg.ProxyURL)
	}
	return ""
}

func sanitizeAntigravityGeminiRequestSignatures(modelName string, rawJSON []byte) []byte {
	if !antigravityUsesReasoningReplayCache(modelName) {
		return rawJSON
	}
	rawJSON = internalsignature.SanitizeNonVertexGeminiRequestThoughtSignatures(rawJSON, "request.contents")
	return normalizeAntigravityGeminiFunctionResponseRoles(rawJSON)
}

func isAntigravityCrossAccountFailover(opts cliproxyexecutor.Options, req cliproxyexecutor.Request) bool {
	if opts.Metadata != nil {
		if flag, ok := opts.Metadata[cliproxyexecutor.CrossAccountFailoverMetadataKey].(bool); ok && flag {
			return true
		}
	}
	if req.Metadata != nil {
		if flag, ok := req.Metadata[cliproxyexecutor.CrossAccountFailoverMetadataKey].(bool); ok && flag {
			return true
		}
	}
	return false
}

func antigravitySignatureOwnershipScope(auth *cliproxyauth.Auth) string {
	return antigravitySignatureCacheScope(auth)
}

func recordAntigravityResponseThoughtSignatures(ctx context.Context, auth *cliproxyauth.Auth, payload []byte) {
	helps.RecordAntigravityResponseThoughtSignaturesForScope(ctx, antigravitySignatureOwnershipScope(auth), payload)
}

func validateAntigravityRequestSignatureOwnership(ctx context.Context, doc *ojson.Doc) error {
	return validateAntigravityRequestSignatureOwnershipForModel(ctx, doc, "")
}

func validateAntigravityRequestSignatureOwnershipForModel(ctx context.Context, doc *ojson.Doc, modelName string) error {
	if scope, bound := cache.SignatureCacheScope(ctx); bound && !helps.AntigravityRequestSignaturesOwnedForModel(ctx, doc, scope, modelName) {
		if errContext := ctx.Err(); errContext != nil {
			return errContext
		}
		return statusErr{code: http.StatusBadRequest, msg: "Antigravity thought signature ownership could not be verified", requestScoped: true, requestStop: true}
	}
	return nil
}

func scrubAntigravityThoughtSignaturesDoc(ctx context.Context, doc *ojson.Doc, auth *cliproxyauth.Auth, modelName string, opts cliproxyexecutor.Options, req cliproxyexecutor.Request) {
	helps.ScrubForeignAntigravityThoughtSignaturesForScopeDoc(
		ctx,
		doc,
		antigravitySignatureOwnershipScope(auth),
		modelName,
		isAntigravityCrossAccountFailover(opts, req),
	)
}

func sanitizeAntigravityGeminiRequestSignaturesDoc(modelName string, doc *ojson.Doc) {
	if doc == nil || !antigravityUsesReasoningReplayCache(modelName) {
		return
	}
	internalsignature.SanitizeNonVertexGeminiRequestThoughtSignaturesDoc(doc, "request.contents")
	normalizeAntigravityGeminiFunctionResponseRolesDoc(doc)
}

// ensureAntigravityGeminiLeadingUserContent prepends a synthetic empty user turn
// after every contents rewrite, including reasoning replay. Claude targets are
// left unchanged because the adapter rejects empty text parts.
func ensureAntigravityGeminiLeadingUserContent(modelName string, payload []byte) []byte {
	if helps.IsAntigravityAnthropicModel(modelName) {
		return payload
	}
	return helps.EnsureGeminiLeadingUserContent(payload, "request.contents")
}

func ensureAntigravityGeminiLeadingUserContentDoc(modelName string, doc *ojson.Doc) bool {
	if doc == nil || helps.IsAntigravityAnthropicModel(modelName) {
		return false
	}
	return helps.EnsureGeminiLeadingUserContentDoc(doc, "request.contents")
}

// ensureAntigravityGeminiTrailingUserContent appends a synthetic empty user turn
// if the final turn is a model turn. Claude targets are left unchanged because
// the adapter rejects empty text parts.
func ensureAntigravityGeminiTrailingUserContent(modelName string, payload []byte) []byte {
	if helps.IsAntigravityAnthropicModel(modelName) {
		return payload
	}
	return helps.EnsureGeminiTrailingUserContent(payload, "request.contents")
}

func ensureAntigravityGeminiTrailingUserContentDoc(modelName string, doc *ojson.Doc) bool {
	if doc == nil || helps.IsAntigravityAnthropicModel(modelName) {
		return false
	}
	return helps.EnsureGeminiTrailingUserContentDoc(doc, "request.contents")
}

// ensureAntigravityGeminiBoundaryUserContent normalizes both leading and trailing
// turns for Gemini targets. A trailing reasoning-only model turn is dropped first
// so the request does not rely only on a synthetic empty user turn (#6530).
// Claude targets are left unchanged.
func ensureAntigravityGeminiBoundaryUserContent(modelName string, payload []byte) []byte {
	if helps.IsAntigravityAnthropicModel(modelName) || helps.HasAntigravityContinuationTokenBytes(payload) {
		return payload
	}
	payload = helps.DropGeminiTrailingThoughtOnlyContent(payload, "request.contents")
	return helps.EnsureGeminiBoundaryUserContent(payload, "request.contents")
}

func ensureAntigravityGeminiBoundaryUserContentDoc(modelName string, doc *ojson.Doc) bool {
	if doc == nil || helps.IsAntigravityAnthropicModel(modelName) || helps.HasAntigravityContinuationTokenDoc(doc) {
		return false
	}
	changed := helps.DropGeminiTrailingThoughtOnlyContentDoc(doc, "request.contents")
	if helps.EnsureGeminiBoundaryUserContentDoc(doc, "request.contents") {
		changed = true
	}
	return changed
}

type antigravityContentEdit struct {
	index       int64
	path        string
	start       int
	end         int
	replacement []byte
}

func normalizeAntigravityGeminiFunctionResponseRolesDoc(doc *ojson.Doc) bool {
	if doc == nil {
		return false
	}
	contents := doc.Get("request.contents")
	if !contents.IsArray() {
		return false
	}
	wrapped := []byte(`{"request":{"contents":` + contents.Raw + `}}`)
	normalized := normalizeAntigravityGeminiFunctionResponseRoles(wrapped)
	if bytes.Equal(normalized, wrapped) {
		return false
	}
	updatedContents := util.GetGJSONBytesNoCopy(normalized, "request.contents")
	if !updatedContents.IsArray() || updatedContents.Raw == contents.Raw {
		return false
	}
	return doc.SetRawBytes("request.contents", []byte(updatedContents.Raw)) == nil
}

// normalizeAntigravityGeminiFunctionResponseRoles edits each response turn in
// isolation, then splices all changed turns into the request with one body copy.
// Applying SJSON once per field made large histories scale with history size
// multiplied by the number of tool turns.
func normalizeAntigravityGeminiFunctionResponseRoles(rawJSON []byte) []byte {
	rawJSON = repairAntigravityGeminiFunctionResponseNames(rawJSON)
	contents := util.GetGJSONBytesNoCopy(rawJSON, "request.contents")
	if !contents.IsArray() {
		return rawJSON
	}
	type functionRef struct {
		id   string
		name string
	}

	edits := make([]antigravityContentEdit, 0)
	var pending []functionRef
	validOffsets := true
	contents.ForEach(func(contentIndex, content ojson.Result) bool {
		parts := content.Get("parts")
		if !parts.IsArray() {
			pending = nil
			return true
		}

		var calls, responses []functionRef
		var responseParts, otherParts []json.RawMessage
		partCount := 0
		hasOtherPart := false
		parts.ForEach(func(_, part ojson.Result) bool {
			partCount++
			fc, hasFC := antigravityPartFunctionCall(part)
			fr, _, hasFR := antigravityPartFunctionResponse(part)
			if hasFC {
				calls = append(calls, functionRef{id: fc.Get("id").String(), name: fc.Get("name").String()})
			}
			if hasFR {
				responses = append(responses, functionRef{id: fr.Get("id").String(), name: fr.Get("name").String()})
				responseParts = append(responseParts, json.RawMessage(part.Raw))
			}
			if !hasFC && !hasFR {
				hasOtherPart = true
				otherParts = append(otherParts, json.RawMessage(part.Raw))
			}
			return true
		})
		if partCount == 0 {
			pending = nil
			return true
		}
		if len(calls) > 0 && len(responses) == 0 {
			pending = calls
			return true
		}
		if len(responses) == 0 {
			if hasOtherPart {
				pending = nil
			}
			return true
		}
		if len(calls) > 0 {
			pending = nil
			return true
		}

		var contentDoc *ojson.Doc
		contentChanged := false
		if len(pending) > 0 && len(responses) > 0 {
			ordered := make([]json.RawMessage, 0, partCount)
			used := make([]bool, len(responses))
			for _, call := range pending {
				for responseIndex, response := range responses {
					if used[responseIndex] {
						continue
					}
					if (call.id != "" && response.id == call.id) || (call.id == "" && call.name != "" && response.name == call.name) {
						used[responseIndex] = true
						ordered = append(ordered, responseParts[responseIndex])
						break
					}
				}
			}
			for responseIndex := range responses {
				if !used[responseIndex] {
					ordered = append(ordered, responseParts[responseIndex])
				}
			}
			if len(ordered) == len(responseParts) {
				ordered = append(ordered, otherParts...)
				encoded, errMarshal := json.Marshal(ordered)
				if errMarshal == nil && !bytes.Equal(encoded, []byte(parts.Raw)) {
					contentDoc = ojson.NewDoc([]byte(content.Raw))
					if errSet := contentDoc.SetRawBytes("parts", encoded); errSet == nil {
						contentChanged = true
					}
				}
			}
		}
		pending = nil
		if !hasOtherPart && content.Get("role").String() != "model" {
			if contentDoc == nil {
				contentDoc = ojson.NewDoc([]byte(content.Raw))
			}
			if errSet := contentDoc.Set("role", "model"); errSet == nil {
				contentChanged = true
			}
		}
		if !contentChanged || contentDoc == nil {
			return true
		}
		contentJSON := contentDoc.Bytes()

		start := content.Index
		end := start + len(content.Raw)
		if start < 0 || end < start || end > len(rawJSON) || !bytes.Equal(rawJSON[start:end], []byte(content.Raw)) {
			validOffsets = false
		}
		edits = append(edits, antigravityContentEdit{
			index:       contentIndex.Int(),
			start:       start,
			end:         end,
			replacement: contentJSON,
		})
		return true
	})
	return applyAntigravityIndexedEdits(rawJSON, edits, validOffsets)
}

// applyAntigravityIndexedEdits splices collected JSON fragments into the original
// request with one body copy. Applying SJSON once per field made large histories
// scale with history size multiplied by the number of edits.
func applyAntigravityIndexedEdits(rawJSON []byte, edits []antigravityContentEdit, validOffsets bool) []byte {
	if len(edits) == 0 {
		return rawJSON
	}
	if !validOffsets || !ojson.ValidBytes(rawJSON) {
		return applyAntigravityContentEditsWithSJSON(rawJSON, edits)
	}

	finalSize := len(rawJSON)
	cursor := 0
	for _, edit := range edits {
		if edit.start < cursor {
			return applyAntigravityContentEditsWithSJSON(rawJSON, edits)
		}
		finalSize += len(edit.replacement) - (edit.end - edit.start)
		if finalSize < 0 {
			return applyAntigravityContentEditsWithSJSON(rawJSON, edits)
		}
		cursor = edit.end
	}
	out := make([]byte, 0, finalSize)
	cursor = 0
	for _, edit := range edits {
		out = append(out, rawJSON[cursor:edit.start]...)
		out = append(out, edit.replacement...)
		cursor = edit.end
	}
	return append(out, rawJSON[cursor:]...)
}

// applyAntigravityContentEditsWithSJSON preserves the legacy path semantics if
// a GJSON result cannot be proven to point into the original request bytes.
func applyAntigravityContentEditsWithSJSON(rawJSON []byte, edits []antigravityContentEdit) []byte {
	doc := ojson.NewDoc(rawJSON)
	changed := false
	for _, edit := range edits {
		path := edit.path
		if path == "" {
			path = fmt.Sprintf("request.contents.%d", edit.index)
		}
		if errSet := doc.SetRawBytes(path, edit.replacement); errSet == nil {
			changed = true
		}
	}
	if !changed {
		return rawJSON
	}
	return doc.Bytes()
}

// repairAntigravityGeminiFunctionResponseNames copies missing or placeholder
// functionResponse names from the matching functionCall. Edits are applied to
// each part in isolation, then spliced into the request with one body copy.
func repairAntigravityGeminiFunctionResponseNames(rawJSON []byte) []byte {
	contents := util.GetGJSONBytesNoCopy(rawJSON, "request.contents")
	if !contents.IsArray() {
		return rawJSON
	}
	callIDToName := make(map[string]string)
	contents.ForEach(func(_, content ojson.Result) bool {
		parts := content.Get("parts")
		if !parts.IsArray() {
			return true
		}
		parts.ForEach(func(_, part ojson.Result) bool {
			if fc, hasFC := antigravityPartFunctionCall(part); hasFC {
				id := strings.TrimSpace(fc.Get("id").String())
				name := strings.TrimSpace(fc.Get("name").String())
				if id != "" && name != "" && name != "unknown" {
					callIDToName[id] = name
				}
			}
			return true
		})
		return true
	})
	if len(callIDToName) == 0 {
		return rawJSON
	}

	edits := make([]antigravityContentEdit, 0)
	validOffsets := true
	contents.ForEach(func(contentIdx, content ojson.Result) bool {
		parts := content.Get("parts")
		if !parts.IsArray() {
			return true
		}
		parts.ForEach(func(partIdx, part ojson.Result) bool {
			fr, frKey, hasFR := antigravityPartFunctionResponse(part)
			if !hasFR {
				return true
			}
			id := strings.TrimSpace(fr.Get("id").String())
			name := strings.TrimSpace(fr.Get("name").String())
			if id == "" || (name != "" && name != "unknown") {
				return true
			}
			realName, ok := callIDToName[id]
			if !ok {
				return true
			}
			partDoc := ojson.NewDoc([]byte(part.Raw))
			if errSet := partDoc.Set(frKey+".name", realName); errSet != nil {
				return true
			}
			updatedPart := partDoc.Bytes()
			start := part.Index
			end := start + len(part.Raw)
			if start < 0 || end < start || end > len(rawJSON) || !bytes.Equal(rawJSON[start:end], []byte(part.Raw)) {
				validOffsets = false
			}
			edits = append(edits, antigravityContentEdit{
				index:       contentIdx.Int(),
				path:        fmt.Sprintf("request.contents.%d.parts.%d", contentIdx.Int(), partIdx.Int()),
				start:       start,
				end:         end,
				replacement: updatedPart,
			})
			return true
		})
		return true
	})
	return applyAntigravityIndexedEdits(rawJSON, edits, validOffsets)
}

func validateAntigravityRequestSignatures(ctx context.Context, modelName string, from sdktranslator.Format, rawJSON []byte) ([]byte, error) {
	if from.String() != "claude" {
		return rawJSON, nil
	}
	before := countClaudeThinkingBlocks(rawJSON)
	if antigravityUsesReasoningReplayCache(modelName) {
		rawJSON = antigravityclaude.StripInvalidGeminiSignatureThinkingBlocks(rawJSON)
		logAntigravitySignatureStrip(before, countClaudeThinkingBlocks(rawJSON), "provider_cleanup", "empty_or_non_gemini_signature")
		return rawJSON, nil
	}
	// Claude models accept only Claude-format thinking signatures. In cache mode,
	// unsigned thinking blocks must survive until the translator recovers a
	// signature for the current credential scope.
	if !cache.SignatureCacheEnabled() {
		rawJSON = antigravityclaude.StripEmptySignatureThinkingBlocks(rawJSON)
	}
	logAntigravitySignatureStrip(before, countClaudeThinkingBlocks(rawJSON), "prefix_cleanup", "empty_or_non_claude_signature")
	if cache.SignatureCacheEnabled() {
		return rawJSON, nil
	}
	if !cache.SignatureBypassStrictMode() {
		// Non-strict bypass: let the translator handle invalid signatures
		// by dropping unsigned thinking blocks silently (no 400).
		return rawJSON, nil
	}
	before = countClaudeThinkingBlocks(rawJSON)
	rawJSON = antigravityclaude.StripInvalidBypassSignatureThinkingBlocks(rawJSON)
	logAntigravitySignatureStrip(before, countClaudeThinkingBlocks(rawJSON), "strict_bypass", "invalid_antigravity_claude_signature")
	return rawJSON, nil
}

func hasAntigravityClaudeTypedWebSearchTool(payload []byte) bool {
	tools := util.GetGJSONBytesNoCopy(payload, "tools")
	if !tools.IsArray() {
		return false
	}
	for _, tool := range tools.Array() {
		switch tool.Get("type").String() {
		case "web_search_20250305", "web_search_20260209":
			return true
		}
	}
	return false
}

func hasAntigravityGoogleSearchTool(payload []byte) bool {
	tools := util.GetGJSONBytesNoCopy(payload, "request.tools")
	if !tools.IsArray() {
		return false
	}
	for _, tool := range tools.Array() {
		if tool.Get("googleSearch").Exists() {
			return true
		}
	}
	return false
}

func hasAntigravityResponsesWebSearchTool(rawJSON []byte) bool {
	tools := util.GetGJSONBytesNoCopy(rawJSON, "tools")
	if !tools.IsArray() {
		return false
	}
	for _, tool := range tools.Array() {
		switch tool.Get("type").String() {
		case "web_search", "web_search_2025_08_26", "web_search_preview", "web_search_preview_2025_03_11":
			return true
		}
	}
	return false
}

func shouldResolveAntigravityWebSearchGroundingURLs(from sdktranslator.Format, originalRequestRawJSON, requestRawJSON []byte) bool {
	if !hasAntigravityGoogleSearchTool(requestRawJSON) {
		return false
	}
	switch from {
	case sdktranslator.FormatClaude:
		return hasAntigravityClaudeTypedWebSearchTool(originalRequestRawJSON)
	case sdktranslator.FormatOpenAIResponse:
		return hasAntigravityResponsesWebSearchTool(originalRequestRawJSON)
	default:
		return false
	}
}

func (e *AntigravityExecutor) resolveWebSearchGroundingURLs(ctx context.Context, auth *cliproxyauth.Auth, baseURL, accessToken string, from sdktranslator.Format, originalRequestRawJSON, requestRawJSON, responseRawJSON []byte) []byte {
	if !shouldResolveAntigravityWebSearchGroundingURLs(from, originalRequestRawJSON, requestRawJSON) {
		return responseRawJSON
	}
	return helps.ResolveAntigravityGroundingURLsWithToken(ctx, e.cfg, auth, baseURL, accessToken, responseRawJSON)
}

func countClaudeThinkingBlocks(rawJSON []byte) int {
	messages := util.GetGJSONBytesNoCopy(rawJSON, "messages")
	if !messages.IsArray() {
		return 0
	}

	count := 0
	messages.ForEach(func(_, message ojson.Result) bool {
		content := message.Get("content")
		if !content.IsArray() {
			return true
		}
		content.ForEach(func(_, part ojson.Result) bool {
			if part.Get("type").String() == "thinking" {
				count++
			}
			return true
		})
		return true
	})
	return count
}

func logAntigravitySignatureStrip(before, after int, stage, reason string) {
	removed := before - after
	if removed <= 0 {
		return
	}
	log.WithFields(log.Fields{
		"component":       "signature_sanitizer",
		"executor":        "antigravity",
		"target_provider": "claude",
		"action":          "drop_thinking_blocks",
		"stage":           stage,
		"reason":          reason,
		"count":           removed,
	}).Debug("antigravity executor: dropped Claude thinking blocks with invalid signatures")
}

// Identifier returns the executor identifier.
func (e *AntigravityExecutor) Identifier() string { return antigravityAuthType }

// SupportsAntigravityCrossAccountSignatureScrubbing reports that AntigravityExecutor
// scrubs foreign thought signatures and enforces post-finalize signature ownership
// before sending requests upstream.
func (*AntigravityExecutor) SupportsAntigravityCrossAccountSignatureScrubbing() bool {
	return true
}

// ReportsAntigravityBusinessAttempt reports that AntigravityExecutor explicitly
// records business upstream execution attempts at the HTTP dispatch boundary.
func (*AntigravityExecutor) ReportsAntigravityBusinessAttempt() bool {
	return true
}

// PrepareRequest injects Antigravity credentials into the outgoing HTTP request.
func (e *AntigravityExecutor) PrepareRequest(req *http.Request, auth *cliproxyauth.Auth) error {
	_, errPrepare := e.prepareRequestWithAuth(req, auth)
	return errPrepare
}

func (e *AntigravityExecutor) prepareRequestWithAuth(req *http.Request, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	if req == nil {
		return auth, nil
	}
	token, updatedAuth, errToken := e.ensureAccessToken(req.Context(), auth)
	if errToken != nil {
		return nil, errToken
	}
	if updatedAuth != nil {
		auth = updatedAuth
	}
	if strings.TrimSpace(token) == "" {
		return nil, statusErr{code: http.StatusUnauthorized, msg: "missing access token"}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	return auth, nil
}

// HttpRequest injects Antigravity credentials into the request and executes it.
// It uses a whitelist approach: all incoming headers are stripped and only
// the minimum set required by the Antigravity protocol (plus per-credential
// custom header:* attributes) is explicitly set.
func (e *AntigravityExecutor) HttpRequest(ctx context.Context, auth *cliproxyauth.Auth, req *http.Request) (*http.Response, error) {
	if req == nil {
		return nil, fmt.Errorf("antigravity executor: request is nil")
	}
	if ctx == nil {
		ctx = req.Context()
	}
	if antigravityInTOSPause(e.cfg, auth) {
		return nil, newAntigravityTOSPauseStatusErr()
	}
	httpReq := req.WithContext(ctx)

	// Connection management is a Request field, not a header, so the header
	// whitelist below cannot strip it. An inbound "Connection: close" makes Go's
	// server set Request.Close, and WithContext copies that field verbatim, which
	// would both leak the downstream header upstream and drain the shared pool.
	httpReq.Close = false

	// --- Whitelist: save only the headers we need from the original request ---
	origHeaders := httpReq.Header
	contentType := origHeaders.Get("Content-Type")

	// Wipe ALL incoming headers without mutating the caller's header map or panicking on nil Header.
	httpReq.Header = make(http.Header)

	// --- Set only the headers Antigravity actually sends ---
	if contentType != "" {
		httpReq.Header.Set("Content-Type", contentType)
	}
	helps.ForwardAntigravityNativeHeaders(httpReq.Header, origHeaders)

	// Inject Authorization: Bearer <token> and adopt any refreshed/newer auth snapshot.
	effectiveAuth, errPrepare := e.prepareRequestWithAuth(httpReq, auth)
	if errPrepare != nil {
		return nil, errPrepare
	}
	if effectiveAuth != nil {
		auth = effectiveAuth
	}

	// Content-Length is managed automatically by Go's http.Client from the Body
	httpReq.Header.Set("User-Agent", resolveUserAgent(auth, e.cfg))

	if httpReq.URL != nil {
		if host := strings.TrimSpace(httpReq.URL.Host); host != "" {
			httpReq.Host = host
		}
	}
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	util.ApplyCustomHeadersFromAttrs(httpReq, attrs)
	if httpReq.URL != nil && antigravity.ShouldOmitAntigravityUserProjectHeader(helps.AntigravityAuthMode(auth), httpReq.URL.String()) {
		httpReq.Header.Del("X-Goog-User-Project")
	}
	antigravity.StripLocalAntigravityProjectHeader(httpReq.Header)

	httpClient := newAntigravityHTTPClient(httptransport.WithoutDecorator(ctx), e.cfg, auth, 0)
	if e.cfg != nil && e.cfg.Antigravity.GzipRequestMinBytes != nil && *e.cfg.Antigravity.GzipRequestMinBytes >= 0 {
		httpClient.Transport = helps.AntigravityGzipTransport{Base: httpClient.Transport, MinBytes: *e.cfg.Antigravity.GzipRequestMinBytes}
	}
	httpClient = helps.WithAntigravityHTTPClientTrace(httptransport.Decorate(ctx, httpClient), auth, "http_request")
	installAntigravityHTTPRequestRedirectPolicy(httpClient, attrs)
	httpClient = withAntigravityUserProjectRedirectGuard(httpClient, auth)
	return httpClient.Do(httpReq)
}

func installAntigravityHTTPRequestRedirectPolicy(client *http.Client, attrs map[string]string) {
	if client == nil {
		return
	}
	customNames := antigravityCustomHeaderNames(attrs)
	previous := client.CheckRedirect
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if antigravityCrossOriginRedirect(req, via) {
			stripAntigravityCrossOriginHeaders(req, customNames)
		}
		if previous != nil {
			return previous(req, via)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
}

func antigravityCustomHeaderNames(attrs map[string]string) map[string]struct{} {
	if len(attrs) == 0 {
		return nil
	}
	names := make(map[string]struct{})
	for k := range attrs {
		if !strings.HasPrefix(k, "header:") {
			continue
		}
		name := strings.TrimSpace(strings.TrimPrefix(k, "header:"))
		if name == "" {
			continue
		}
		names[strings.ToLower(name)] = struct{}{}
	}
	if len(names) == 0 {
		return nil
	}
	return names
}

func stripAntigravityCrossOriginHeaders(req *http.Request, customNames map[string]struct{}) {
	if req == nil {
		return
	}
	req.Host = ""
	for name := range req.Header {
		lower := strings.ToLower(name)
		if lower == "authorization" || lower == "host" {
			delete(req.Header, name)
			continue
		}
		if _, ok := customNames[lower]; ok {
			delete(req.Header, name)
		}
	}
}

func antigravityCrossOriginRedirect(req *http.Request, via []*http.Request) bool {
	if req == nil || len(via) == 0 || via[0] == nil {
		return false
	}
	origin := via[0].URL
	if !antigravitySameRedirectOrigin(origin, req.URL) {
		return true
	}
	for _, hop := range via[1:] {
		if hop == nil || !antigravitySameRedirectOrigin(origin, hop.URL) {
			return true
		}
	}
	return false
}

func antigravitySameRedirectOrigin(a, b *url.URL) bool {
	if a == nil || b == nil || a.Hostname() == "" || b.Hostname() == "" {
		return false
	}
	return strings.EqualFold(a.Scheme, b.Scheme) &&
		strings.EqualFold(a.Hostname(), b.Hostname()) &&
		antigravityRedirectOriginPort(a) == antigravityRedirectOriginPort(b)
}

func antigravityRedirectOriginPort(u *url.URL) string {
	if u == nil {
		return ""
	}
	if port := u.Port(); port != "" {
		return port
	}
	switch strings.ToLower(u.Scheme) {
	case "http":
		return "80"
	case "https":
		return "443"
	default:
		return ""
	}
}

// SupportsApplyPatch reports the actual executor contract, independent of its provider name.
func (e *AntigravityExecutor) SupportsApplyPatch() bool { return e != nil }
