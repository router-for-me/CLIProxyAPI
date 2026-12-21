package helps

import (
	"crypto/tls"
	"net/http"

	log "github.com/sirupsen/logrus"
)

const maxRoundTripperUnwrapDepth = 16

// RoundTripperCloner is implemented by custom RoundTrippers that can safely
// clone themselves around a configured inner RoundTripper. It lets insecure TLS
// configuration reach wrapped transports without copying arbitrary wrapper state.
type RoundTripperCloner interface {
	UnwrapRoundTripper() http.RoundTripper
	CloneWithRoundTripper(http.RoundTripper) http.RoundTripper
}

var insecureDefaultTransportCache = NewTransportCache[*http.Transport](1)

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
// without mutating shared transports. Standard *http.Transport values are cloned;
// explicit RoundTripperCloner wrappers are cloned recursively; the default
// transport is reused per TLS policy. If a custom RoundTripper cannot be
// configured, the setting is surfaced in the log instead of being silently ignored.
func WithInsecureTLS(rt http.RoundTripper) http.RoundTripper {
	if rt == nil {
		if base, ok := http.DefaultTransport.(*http.Transport); ok && base != nil {
			return defaultInsecureTransport(base)
		}
		rt = http.DefaultTransport
	}
	if transport, ok := rt.(*http.Transport); ok {
		if transport == nil {
			return rt
		}
		if base, defaultOK := http.DefaultTransport.(*http.Transport); defaultOK && base == transport {
			return defaultInsecureTransport(transport)
		}
		cloned := transport.Clone()
		ApplyInsecureTLS(cloned)
		return cloned
	}
	if configured, ok := configureRoundTripperWithInsecureTLS(rt, 0); ok {
		return configured
	}
	log.Warnf("insecure TLS: custom RoundTripper %T cannot be configured; preserving it unchanged (implement helps.RoundTripperCloner to support it)", rt)
	return rt
}

func defaultInsecureTransport(base *http.Transport) *http.Transport {
	if base == nil {
		return nil
	}
	transport, errGet := insecureDefaultTransportCache.Get(base, func() (*http.Transport, error) {
		cloned := base.Clone()
		ApplyInsecureTLS(cloned)
		return cloned, nil
	})
	if errGet != nil || transport == nil {
		cloned := base.Clone()
		ApplyInsecureTLS(cloned)
		return cloned
	}
	return transport
}

func configureRoundTripperWithInsecureTLS(rt http.RoundTripper, depth int) (http.RoundTripper, bool) {
	if rt == nil || depth > maxRoundTripperUnwrapDepth {
		return rt, false
	}
	if transport, ok := rt.(*http.Transport); ok {
		if transport == nil {
			return rt, false
		}
		cloned := transport.Clone()
		ApplyInsecureTLS(cloned)
		return cloned, true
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
