package helps

import (
	"crypto/tls"
	"net/http"

	log "github.com/sirupsen/logrus"
	"golang.org/x/net/http2"
)

const maxRoundTripperUnwrapDepth = 16

// RoundTripperCloner is implemented by custom RoundTrippers that can safely
// clone themselves around a configured inner RoundTripper. It lets insecure TLS
// configuration reach wrapped transports without copying arbitrary wrapper state.
type RoundTripperCloner interface {
	UnwrapRoundTripper() http.RoundTripper
	CloneWithRoundTripper(http.RoundTripper) http.RoundTripper
}

var insecureTransportCache = NewTransportCache[*http.Transport](DefaultTransportCacheCapacity)

// insecureTLSConfig returns a cloned TLS config with certificate verification disabled.
func insecureTLSConfig(base *tls.Config) *tls.Config {
	var out *tls.Config
	if base != nil {
		out = base.Clone()
	} else {
		out = &tls.Config{}
	}
	out.InsecureSkipVerify = true
	return out
}

// ApplyInsecureTLS configures a freshly built transport to skip certificate
// verification while preserving its existing TLS settings.
func ApplyInsecureTLS(transport *http.Transport) {
	if transport == nil {
		return
	}
	transport.TLSClientConfig = insecureTLSConfig(transport.TLSClientConfig)
}

// WithInsecureTLS returns a RoundTripper that skips TLS certificate verification
// without mutating shared transports. Standard *http.Transport values are cloned
// and reused per source transport and TLS policy; explicit RoundTripperCloner
// wrappers are cloned recursively. If a custom RoundTripper cannot be configured,
// the setting is surfaced in the log instead of being silently ignored.
func WithInsecureTLS(rt http.RoundTripper) http.RoundTripper {
	if rt == nil {
		if base, ok := http.DefaultTransport.(*http.Transport); ok && base != nil {
			return insecureTransportFor(base)
		}
		rt = http.DefaultTransport
	}
	if transport, ok := rt.(*http.Transport); ok {
		if transport == nil {
			return rt
		}
		return insecureTransportFor(transport)
	}
	if configured, ok := configureRoundTripperWithInsecureTLS(rt, 0); ok {
		return configured
	}
	log.Warnf("insecure TLS: custom RoundTripper %T cannot be configured; preserving it unchanged (implement helps.RoundTripperCloner to support it)", rt)
	return rt
}

func insecureTransportFor(base *http.Transport) *http.Transport {
	if base == nil {
		return nil
	}
	transport, errGet := insecureTransportCache.Get(base, func() (*http.Transport, error) {
		return cloneTransportForInsecureTLS(base), nil
	})
	if errGet != nil || transport == nil {
		return cloneTransportForInsecureTLS(base)
	}
	return transport
}

// cloneTransportForInsecureTLS clones base without sharing another TLS
// policy's HTTP/2 connection pool. Transport.Clone copies TLSNextProto callbacks
// whose closures can retain the source transport's HTTP/2 pool, so an explicit
// HTTP/2 configuration is recreated on the clone.
func cloneTransportForInsecureTLS(base *http.Transport) *http.Transport {
	cloned := base.Clone()
	ApplyInsecureTLS(cloned)
	if cloned.TLSNextProto == nil || cloned.TLSNextProto["h2"] == nil {
		return cloned
	}
	delete(cloned.TLSNextProto, "h2")
	delete(cloned.TLSNextProto, "unencrypted_http2")
	if errConfigure := http2.ConfigureTransport(cloned); errConfigure != nil {
		log.Warnf("insecure TLS: failed to recreate HTTP/2 transport on clone: %v", errConfigure)
	}
	return cloned
}

func configureRoundTripperWithInsecureTLS(rt http.RoundTripper, depth int) (http.RoundTripper, bool) {
	if rt == nil || depth > maxRoundTripperUnwrapDepth {
		return rt, false
	}
	if transport, ok := rt.(*http.Transport); ok {
		if transport == nil {
			return rt, false
		}
		return insecureTransportFor(transport), true
	}
	cloner, ok := rt.(RoundTripperCloner)
	if !ok {
		return rt, false
	}
	inner := cloner.UnwrapRoundTripper()
	if inner == nil {
		return rt, false
	}
	configuredInner, okInner := configureRoundTripperWithInsecureTLS(inner, depth+1)
	if !okInner {
		return rt, false
	}
	cloned := cloner.CloneWithRoundTripper(configuredInner)
	if cloned == nil {
		return rt, false
	}
	return cloned, true
}
