package usage

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"

	"github.com/MoeForge/moego/regexp"
)

// UpstreamTarget describes a single observed inference destination. Its zero
// value means no safe target was observed, not the configured credential URL.
type UpstreamTarget struct {
	UpstreamEndpoint  string `json:"upstream_endpoint,omitempty"`
	UpstreamOrigin    string `json:"upstream_origin,omitempty"`
	UpstreamTransport string `json:"upstream_transport,omitempty"`
}

// UpstreamObserver belongs to one usage reporter. Bridge callbacks may run
// concurrently; publish a complete snapshot, never a mix of different hops.
type UpstreamObserver struct {
	last atomic.Pointer[UpstreamTarget]
}

type upstreamObserverKey struct{}

// WithContext passes the observer only to the transport serving this attempt.
func (o *UpstreamObserver) WithContext(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, upstreamObserverKey{}, o)
}

// UpstreamObserverFromContext returns the current bridge observer, if any.
func UpstreamObserverFromContext(ctx context.Context) *UpstreamObserver {
	if ctx == nil {
		return nil
	}
	o, _ := ctx.Value(upstreamObserverKey{}).(*UpstreamObserver)
	return o
}

// Snapshot returns a detached value for asynchronous usage delivery.
func (o *UpstreamObserver) Snapshot() UpstreamTarget {
	if o != nil {
		if target := o.last.Load(); target != nil {
			return *target
		}
	}
	return UpstreamTarget{}
}

// ObserveHTTP records each HTTP round trip, including redirects and SSE.
func (o *UpstreamObserver) ObserveHTTP(req *http.Request) {
	if o == nil || req == nil {
		return
	}
	method := req.Method
	if method == "" {
		method = http.MethodGet
	}
	o.observe(method, req.URL, "http")
}

// ObserveWebsocket records the connection path, not an invented HTTP upgrade.
func (o *UpstreamObserver) ObserveWebsocket(rawURL string) {
	u, _ := url.Parse(rawURL)
	o.observe("", u, "websocket")
}

// ObserveRelay records the HTTP destination in the outgoing relay envelope.
// The relay's eventual remote connection is not visible to the host.
func (o *UpstreamObserver) ObserveRelay(method, rawURL string) {
	u, _ := url.Parse(rawURL)
	o.observe(method, u, "websocket_relay")
}

func (o *UpstreamObserver) observe(method string, u *url.URL, transport string) {
	if o != nil {
		// An unsafe final hop must not leave a previous destination in the record.
		o.last.Store(observedTarget(method, u, transport))
	}
}

// Omit suspicious paths rather than truncating or retaining part of a secret.
// Inspect decoded segments as well as bounding the escaped wire representation.
var sensitiveTarget = regexp.MustCompile(`(?i)[\x00-\x1f\x7f]|[a-z0-9_+\-]{80,}|` +
	`dca:|devin-session-token\$|` +
	`(?:^|[^a-z0-9])(?:sk-|xai-[a-z0-9_-]{16,}|ya29\.|AIza|gh[pousr]_|github_pat_|xox[baprs]-|eyJ[a-z0-9_-]+\.|1//|` +
	`(?:(?:api[_-]?)?keys?|(?:access[_-]?|refresh[_-]?)?token|password|secret|authorization|bearer|credentials?)(?:[/:= _-]|$))`)

func observedTarget(method string, u *url.URL, transport string) *UpstreamTarget {
	if u == nil || u.Opaque != "" || len(u.Host) > 320 || u.Hostname() == "" || len(u.Path) > 1024 || len(u.RawPath) > 1024 {
		return nil
	}
	if transport == "websocket" {
		if u.Scheme != "ws" && u.Scheme != "wss" {
			return nil
		}
	} else {
		if (u.Scheme != "http" && u.Scheme != "https") || method == "" || len(method) > 16 || sensitiveTarget.MatchString(method) {
			return nil
		}
		for _, c := range method {
			if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c == '-') {
				return nil
			}
		}
	}
	if strings.ContainsAny(u.Host, "/@?#%\\ ") || strings.ContainsAny(u.Path, "?#%\\=;") || strings.Contains(u.Path, "://") ||
		sensitiveTarget.MatchString(u.Host) || sensitiveTarget.MatchString(u.Path) {
		return nil
	}
	path := u.EscapedPath()
	if path == "" {
		path = "/"
	}
	if len(path) > 1024 || path[0] != '/' {
		return nil
	}
	var endpoint string
	if method == "" {
		endpoint = strings.Clone(path)
	} else {
		endpoint = method + " " + path
	}
	return &UpstreamTarget{
		UpstreamEndpoint:  endpoint,
		UpstreamOrigin:    u.Scheme + "://" + u.Host,
		UpstreamTransport: transport,
	}
}
