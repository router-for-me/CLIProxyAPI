package usage

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"

	"golang.org/x/net/http/httpguts"
)

// UpstreamTarget identifies the outbound request independently of the inbound endpoint
// and configured base URL. It contains no query string, userinfo, or fragment.
type UpstreamTarget struct {
	Endpoint  string
	Origin    string
	Transport string
}

// UpstreamTargetTracker holds the last observed transport target for one usage reporter.
// The immutable snapshot keeps the three fields consistent across concurrent callbacks.
type UpstreamTargetTracker struct {
	target atomic.Pointer[UpstreamTarget]
}

type upstreamTargetTrackerKey struct{}

// WithUpstreamTargetTracker associates a reporter's tracker with a transport bridge.
func WithUpstreamTargetTracker(ctx context.Context, tracker *UpstreamTargetTracker) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, upstreamTargetTrackerKey{}, tracker)
}

// UpstreamTargetTrackerFromContext returns the associated tracker, if any.
func UpstreamTargetTrackerFromContext(ctx context.Context) *UpstreamTargetTracker {
	if ctx == nil {
		return nil
	}
	tracker, _ := ctx.Value(upstreamTargetTrackerKey{}).(*UpstreamTargetTracker)
	return tracker
}

// Snapshot returns a value copy, suitable for asynchronous usage publication.
func (t *UpstreamTargetTracker) Snapshot() UpstreamTarget {
	if t != nil {
		if target := t.target.Load(); target != nil {
			return *target
		}
	}
	return UpstreamTarget{}
}

// ObserveHTTP captures an actual HTTP round trip, including SSE and redirects.
func (t *UpstreamTargetTracker) ObserveHTTP(req *http.Request) {
	if t != nil && req != nil {
		t.observe(req.Method, req.URL, "http")
	}
}

// ObserveWebsocket captures a websocket dial or inference message on an existing connection.
func (t *UpstreamTargetTracker) ObserveWebsocket(rawURL string) {
	if t != nil {
		target, _ := url.Parse(rawURL)
		t.observe("", target, "websocket")
	}
}

// ObserveWebsocketRelay captures the HTTP destination requested in a websocket
// relay envelope; the remote relay's actual HTTP round trip is not visible to CPA.
func (t *UpstreamTargetTracker) ObserveWebsocketRelay(method, rawURL string) {
	if t != nil {
		target, _ := url.Parse(rawURL)
		t.observe(method, target, "websocket_relay")
	}
}

func (t *UpstreamTargetTracker) observe(method string, target *url.URL, transport string) {
	if target == nil || target.Hostname() == "" || target.Opaque != "" {
		t.target.Store(nil)
		return
	}
	switch target.Scheme {
	case "http", "https":
		if transport == "websocket" {
			t.target.Store(nil)
			return
		}
	case "ws", "wss":
		if transport != "websocket" {
			t.target.Store(nil)
			return
		}
	default:
		t.target.Store(nil)
		return
	}
	origin := (&url.URL{Scheme: target.Scheme, Host: target.Host}).String()
	path := target.EscapedPath()
	if path == "" {
		path = "/"
	}
	// Reject unbounded paths and URL-like or credential-like content embedded in
	// a path. Never emit a partial URL or copy a query, fragment or userinfo.
	if len(origin) > 512 || len(path) > 2048 || strings.ContainsAny(target.Path, "?#@=\\\r\n\x00") {
		t.target.Store(nil)
		return
	}
	for _, segment := range strings.Split(target.Path, "/") {
		lower := strings.ToLower(segment)
		switch lower {
		case "api_key", "api-key", "apikey", "access_token", "access-token", "accesstoken", "token", "key", "password", "secret", "authorization", "bearer", "credentials":
			t.target.Store(nil)
			return
		}
		if strings.HasPrefix(lower, "sk-") || strings.HasPrefix(segment, "AIza") || strings.HasPrefix(segment, "eyJ") {
			t.target.Store(nil)
			return
		}
	}
	endpoint := path
	if transport != "websocket" {
		if method == "" {
			method = http.MethodGet
		}
		if len(method) > 32 || !httpguts.ValidHeaderFieldName(method) {
			t.target.Store(nil)
			return
		}
		endpoint = method + " " + path
	}
	t.target.Store(&UpstreamTarget{Endpoint: endpoint, Origin: origin, Transport: transport})
}

// TrackUpstreamHTTPClient observes round trips from transport bridges without
// modifying the client's timeout, redirect policy, or underlying transport.
func TrackUpstreamHTTPClient(ctx context.Context, client *http.Client) *http.Client {
	tracker := UpstreamTargetTrackerFromContext(ctx)
	if tracker == nil || client == nil {
		return client
	}
	tracked := *client
	base := tracked.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	tracked.Transport = upstreamTargetRoundTripper{base: base, tracker: tracker}
	return &tracked
}

type upstreamTargetRoundTripper struct {
	base    http.RoundTripper
	tracker *UpstreamTargetTracker
}

func (t upstreamTargetRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	t.tracker.ObserveHTTP(req)
	return t.base.RoundTrip(req)
}
