package helps

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/httptransport"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
	log "github.com/sirupsen/logrus"
)

// MetaTransportLane distinguishes independent upstream HTTP client pools used by
// official Muse Code CLI: model inference (/v1/responses) and auxiliary client
// endpoints (/muse-code/*).
type MetaTransportLane string

const (
	// MetaTransportLaneResponses isolates /v1/responses inference connections.
	MetaTransportLaneResponses MetaTransportLane = "responses"
	// MetaTransportLaneRelay isolates /muse-code/* auxiliary relay connections.
	MetaTransportLaneRelay MetaTransportLane = "relay"
)

const (
	// metaTransportCacheCapacity bounds how many Meta credential-lane pools stay cached.
	metaTransportCacheCapacity = 8192

	// MetaDefaultMaxIdleConnsPerHost retains up to 2 idle HTTP/1.1 sockets per host
	// per credential lane when pooling is enabled, matching Go's default.
	MetaDefaultMaxIdleConnsPerHost = 2

	// MetaMaxAllowedMaxIdleConnsPerHost caps MaxIdleConnsPerHost to prevent unbounded growth.
	MetaMaxAllowedMaxIdleConnsPerHost = 100

	// MetaDefaultIdleConnTimeout defaults to 60 seconds, leaving a 10-second safety
	// margin below Meta edge's observed ~70s TLS close_notify idle disconnect to
	// avoid half-closed EOF races on non-idempotent POST /v1/responses requests.
	MetaDefaultIdleConnTimeout = 60 * time.Second

	// MetaMaxAllowedIdleConnTimeout caps IdleConnTimeout to prevent indefinite socket retention.
	MetaMaxAllowedIdleConnTimeout = 600 * time.Second

	// metaKeepAlivePeriod stamps TCP keepalive probes on idle upstream connections
	// so silently dropped peers surface quickly rather than hanging on retransmits.
	metaKeepAlivePeriod = 30 * time.Second

	// metaAnonymousTransportScope is used when an auth record has no identity or token.
	metaAnonymousTransportScope = "anonymous"
)

// Each Meta credential lane gets its own HTTP/1.1 transport pool so distinct Meta
// identities never share a TCP/TLS connection, mirroring official Muse Code CLI
// (which compiles reqwest without HTTP/2 and advertises ALPN=[http/1.1]).
var (
	metaFallbackBaseTransport = &http.Transport{}
	metaTransports            = NewTransportCache[metaTransportKey](metaTransportCacheCapacity)
)

type metaPoolSettings struct {
	shortMode                   bool
	idleConnTimeout             time.Duration
	maxIdleConnsPerHost         int
	maxIdleConnsPerHostExplicit bool
}

type metaTransportKey struct {
	identity                    string
	credential                  string
	lane                        MetaTransportLane
	proxy                       string
	base                        *http.Transport
	shortMode                   bool
	idleConnTimeout             time.Duration
	maxIdleConnsPerHost         int
	maxIdleConnsPerHostExplicit bool
}

func resolveMetaPoolSettings(cfg *config.Config) metaPoolSettings {
	// Default: short-lived HTTP/1.1 connections (no cross-request idle pooling)
	// while still preserving the official Muse Code ALPN=[http/1.1] wire shape.
	settings := metaPoolSettings{
		shortMode:           true,
		maxIdleConnsPerHost: -1,
		idleConnTimeout:     0,
	}
	if cfg == nil || cfg.Meta.ConnectionPool.Enabled == nil || !*cfg.Meta.ConnectionPool.Enabled {
		return settings
	}

	settings.shortMode = false
	settings.idleConnTimeout = MetaDefaultIdleConnTimeout
	settings.maxIdleConnsPerHost = MetaDefaultMaxIdleConnsPerHost

	if rawTimeout := strings.TrimSpace(cfg.Meta.ConnectionPool.IdleConnTimeout); rawTimeout != "" {
		d, errParse := time.ParseDuration(rawTimeout)
		if errParse != nil {
			log.Warnf("meta transport: invalid idle-conn-timeout %q: %v, using default %v", rawTimeout, errParse, MetaDefaultIdleConnTimeout)
		} else if d <= 0 {
			settings.shortMode = true
			settings.maxIdleConnsPerHost = -1
			settings.idleConnTimeout = 0
			return settings
		} else {
			if d > MetaMaxAllowedIdleConnTimeout {
				d = MetaMaxAllowedIdleConnTimeout
			}
			settings.idleConnTimeout = d
		}
	}

	if cfg.Meta.ConnectionPool.MaxIdleConnsPerHost != nil {
		val := *cfg.Meta.ConnectionPool.MaxIdleConnsPerHost
		if val <= 0 {
			settings.shortMode = true
			settings.maxIdleConnsPerHost = -1
			settings.idleConnTimeout = 0
			return settings
		}
		if val > MetaMaxAllowedMaxIdleConnsPerHost {
			val = MetaMaxAllowedMaxIdleConnsPerHost
		}
		settings.maxIdleConnsPerHost = val
		settings.maxIdleConnsPerHostExplicit = true
	}

	return settings
}

// ResetMetaTransports purges all cached Meta connection pools and closes their idle connections.
// Called on configuration hot-reload when meta.connection-pool changes.
func ResetMetaTransports() {
	metaTransports.Purge()
}

// MetaTransportsLen reports the current number of cached Meta transports.
func MetaTransportsLen() int {
	return metaTransports.Len()
}

// CloseMetaAuthIdleTransports closes and evicts all cached transports for the given auth.
func CloseMetaAuthIdleTransports(auth *cliproxyauth.Auth, secret string) {
	if auth == nil {
		return
	}
	identity, scope := metaTransportScope(auth, secret)
	if scope == "" || scope == metaAnonymousTransportScope {
		return
	}
	metaTransports.CloseMatching(func(key metaTransportKey) bool {
		if identity != "" && key.identity == identity {
			return true
		}
		return key.credential == scope
	})
}

func metaTransportScope(auth *cliproxyauth.Auth, secret string) (identity, scope string) {
	if auth == nil {
		return "", metaAnonymousTransportScope
	}
	if id := strings.TrimSpace(auth.ID); id != "" {
		identity = "id:" + id
	} else if auth.Attributes != nil {
		if path := strings.TrimSpace(auth.Attributes[cliproxyauth.AttributePath]); path != "" {
			identity = "path:" + path
		} else if source := strings.TrimSpace(auth.Attributes[cliproxyauth.AttributeSource]); source != "" {
			identity = "source:" + source
		}
	}

	secretScope := ""
	if trimmedSecret := strings.TrimSpace(secret); trimmedSecret != "" {
		secretScope = metaShortDigest("secret:", trimmedSecret)
	} else if fallbackSecret := metaFallbackCredentialSecret(auth); fallbackSecret != "" {
		secretScope = metaShortDigest("secret:", fallbackSecret)
	}

	if identity != "" {
		if secretScope != "" {
			return identity, identity + "|" + secretScope
		}
		if auth.RegistrationEpoch > 0 {
			return identity, fmt.Sprintf("%s|epoch:%d", identity, auth.RegistrationEpoch)
		}
		return identity, identity
	}
	if secretScope != "" {
		return "", secretScope
	}
	return "", metaAnonymousTransportScope
}

func metaFallbackCredentialSecret(auth *cliproxyauth.Auth) string {
	if auth == nil {
		return ""
	}
	if auth.Attributes != nil {
		if k := strings.TrimSpace(auth.Attributes[cliproxyauth.AttributeAPIKey]); k != "" && !strings.HasPrefix(k, "dca:") {
			return k
		}
		if t := strings.TrimSpace(auth.Attributes["access_token"]); t != "" && !strings.HasPrefix(t, "dca:") {
			return t
		}
	}
	if access := AuthMetadataAccessToken(auth.Metadata); access != "" && !strings.HasPrefix(access, "dca:") {
		return access
	}
	if auth.Metadata != nil {
		if k := authMetadataString(auth.Metadata, "api_key"); k != "" && !strings.HasPrefix(k, "dca:") {
			return k
		}
		if d := authMetadataString(auth.Metadata, "dca_token"); d != "" {
			return d
		}
	}
	return ""
}

func metaShortDigest(prefix, secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return prefix + hex.EncodeToString(sum[:8])
}

func metaProxyCacheKey(setting proxyutil.Setting) string {
	switch setting.Mode {
	case proxyutil.ModeDirect:
		return "direct"
	case proxyutil.ModeInherit:
		return "inherit"
	default:
		redacted := proxyutil.Redact(setting.Raw)
		if setting.URL != nil && setting.URL.User != nil {
			return redacted + "#" + metaShortDigest("proxyauth:", setting.URL.User.String())
		}
		return setting.Raw
	}
}

func stampMetaKeepAlive(conn net.Conn) net.Conn {
	tcp, ok := conn.(*net.TCPConn)
	if !ok {
		return conn
	}
	_ = tcp.SetKeepAlive(true)
	_ = tcp.SetKeepAlivePeriod(metaKeepAlivePeriod)
	return conn
}

func hasCustomTLSDialer(tr *http.Transport) bool {
	return tr != nil && (tr.DialTLSContext != nil || tr.DialTLS != nil)
}

func cloneMetaTransportWithHTTP11(base *http.Transport, settings metaPoolSettings, enforceHTTP11 bool) *http.Transport {
	if base == nil {
		return nil
	}
	clone := base.Clone()

	if enforceHTTP11 {
		// Enforce HTTP/1.1-only transport and explicitly advertise ALPN=["http/1.1"]
		// in TLS ClientHello, matching the official Muse Code CLI (reqwest without http2).
		var protocols http.Protocols
		protocols.SetHTTP1(true)
		clone.Protocols = &protocols
		clone.ForceAttemptHTTP2 = false
		clone.TLSNextProto = make(map[string]func(authority string, c *tls.Conn) http.RoundTripper)
		if clone.TLSClientConfig == nil {
			clone.TLSClientConfig = &tls.Config{}
		} else {
			clone.TLSClientConfig = clone.TLSClientConfig.Clone()
		}
		clone.TLSClientConfig.NextProtos = []string{"http/1.1"}
	}

	if settings.shortMode {
		// Short-lived connections: close idle sockets immediately after completion
		// while keeping DisableKeepAlives false so the wire omits "Connection: close".
		clone.MaxIdleConnsPerHost = -1
		clone.DisableKeepAlives = false
		clone.IdleConnTimeout = 0
		return clone
	}

	clone.DisableKeepAlives = false
	clone.MaxIdleConnsPerHost = settings.maxIdleConnsPerHost
	clone.MaxIdleConns = settings.maxIdleConnsPerHost
	clone.IdleConnTimeout = settings.idleConnTimeout
	if dial := clone.DialContext; dial != nil {
		clone.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, errDial := dial(ctx, network, addr)
			if errDial != nil {
				return nil, errDial
			}
			return stampMetaKeepAlive(conn), nil
		}
	}
	return clone
}

func metaHTTP11Transport(auth *cliproxyauth.Auth, secret string, lane MetaTransportLane, base *http.Transport, cfg *config.Config) *http.Transport {
	if base == nil {
		return nil
	}
	settings := resolveMetaPoolSettings(cfg)
	identity, scope := metaTransportScope(auth, secret)
	key := metaTransportKey{
		identity:                    identity,
		credential:                  scope,
		lane:                        lane,
		base:                        base,
		shortMode:                   settings.shortMode,
		idleConnTimeout:             settings.idleConnTimeout,
		maxIdleConnsPerHost:         settings.maxIdleConnsPerHost,
		maxIdleConnsPerHostExplicit: settings.maxIdleConnsPerHostExplicit,
	}
	enforceHTTP11 := !hasCustomTLSDialer(base)
	transport, errGet := metaTransports.Get(key, func() (*http.Transport, error) {
		return cloneMetaTransportWithHTTP11(base, settings, enforceHTTP11), nil
	})
	if errGet != nil {
		log.Debugf("meta transport: cache HTTP/1.1 transport failed: %v", errGet)
		return cloneMetaTransportWithHTTP11(base, settings, enforceHTTP11)
	}
	return transport
}

func metaProxiedHTTP11Transport(auth *cliproxyauth.Auth, secret string, lane MetaTransportLane, proxyURL string, cfg *config.Config) *http.Transport {
	proxyURL = strings.TrimSpace(proxyURL)
	if proxyURL == "" {
		return nil
	}
	setting, errParse := proxyutil.Parse(proxyURL)
	if errParse != nil {
		log.Errorf("meta transport: %v", errParse)
		return nil
	}
	if setting.Mode == proxyutil.ModeInherit {
		return nil
	}

	var defaultBase *http.Transport
	if tr, ok := http.DefaultTransport.(*http.Transport); ok && tr != nil {
		defaultBase = tr
	}

	settings := resolveMetaPoolSettings(cfg)
	identity, scope := metaTransportScope(auth, secret)
	key := metaTransportKey{
		identity:                    identity,
		credential:                  scope,
		lane:                        lane,
		proxy:                       metaProxyCacheKey(setting),
		base:                        defaultBase,
		shortMode:                   settings.shortMode,
		idleConnTimeout:             settings.idleConnTimeout,
		maxIdleConnsPerHost:         settings.maxIdleConnsPerHost,
		maxIdleConnsPerHostExplicit: settings.maxIdleConnsPerHostExplicit,
	}
	transport, errGet := metaTransports.Get(key, func() (*http.Transport, error) {
		base, _, errBuild := proxyutil.BuildHTTPTransport(proxyURL)
		if errBuild != nil {
			return nil, errBuild
		}
		if base == nil {
			return nil, fmt.Errorf("meta transport: proxy setting produced no transport")
		}
		// For http/https proxies Go negotiates target TLS via TLSClientConfig (and proxyutil's
		// https-proxy DialTLSContext already forces http/1.1). For direct/socks5 modes, an
		// external DialTLSContext/DialTLS inherited from http.DefaultTransport bypasses
		// TLSClientConfig; avoid stripping HTTP/2 in that case to prevent protocol mismatch.
		isHTTPConnectProxy := setting.Mode == proxyutil.ModeProxy && setting.URL != nil &&
			(setting.URL.Scheme == "http" || setting.URL.Scheme == "https")
		enforceHTTP11 := isHTTPConnectProxy || !hasCustomTLSDialer(base)
		return cloneMetaTransportWithHTTP11(base, settings, enforceHTTP11), nil
	})
	if errGet != nil {
		log.Debugf("meta transport: proxy HTTP/1.1 transport setup failed for %s: %v", proxyutil.Redact(proxyURL), errGet)
		return nil
	}
	return transport
}

func metaProxyURL(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth) string {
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

// NewMetaHTTPClient builds an HTTP client for Meta upstream requests.
// It always enforces official Muse Code HTTP/1.1 wire semantics (ALPN=[http/1.1])
// when using standard *http.Transport, reads the current http.DefaultTransport dynamically
// so SDK embedders' custom CA/mTLS or custom RoundTripper installations are respected,
// and honors only the provider-wide meta.connection-pool YAML switch across both
// Meta OAuth and meta-api-key credentials.
func NewMetaHTTPClient(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth, secret string, lane MetaTransportLane, timeout time.Duration) (clientOut *http.Client) {
	defer func() { clientOut = httptransport.Decorate(ctx, clientOut) }()

	client := &http.Client{}
	InstallSameOriginRedirectPolicy(client)
	if timeout > 0 {
		client.Timeout = timeout
	}

	// Priority 1 & 2: Explicit proxy URL (request > auth > global) takes precedence over context RoundTripper.
	if proxyURL := metaProxyURL(ctx, cfg, auth); proxyURL != "" {
		if transport := metaProxiedHTTP11Transport(auth, secret, lane, proxyURL, cfg); transport != nil {
			client.Transport = transport
			return client
		}
	}

	// Priority 3: Context-injected RoundTripper (e.g. tests or SDK embedders).
	// Transports with a custom DialTLSContext/DialTLS bypass TLSClientConfig in net/http,
	// so preserve them untouched instead of stripping HTTP/2.
	if ctx != nil {
		if rt, ok := ctx.Value("cliproxy.roundtripper").(http.RoundTripper); ok && rt != nil {
			tr, isStdTransport := rt.(*http.Transport)
			if !isStdTransport || hasCustomTLSDialer(tr) {
				client.Transport = rt
				return client
			}
			if tr != nil {
				client.Transport = metaHTTP11Transport(auth, secret, lane, tr, cfg)
				return client
			}
		}
	}

	// Priority 4: Read the current http.DefaultTransport dynamically so host-installed
	// enterprise CA / mTLS *http.Transport configurations are preserved (cloned with
	// HTTP/1.1 + ALPN=["http/1.1"]), while non-*http.Transport defaults or transports
	// with custom DialTLSContext/DialTLS are left untouched for http.Client to use directly.
	defaultRT := http.DefaultTransport
	if defaultRT != nil {
		tr, isStdTransport := defaultRT.(*http.Transport)
		if !isStdTransport || hasCustomTLSDialer(tr) {
			return client
		}
		if tr != nil {
			client.Transport = metaHTTP11Transport(auth, secret, lane, tr, cfg)
			return client
		}
	}

	client.Transport = metaHTTP11Transport(auth, secret, lane, metaFallbackBaseTransport, cfg)
	return client
}
