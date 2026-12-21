package proxyutil

import (
	"net/http"
	"time"
)

const (
	// PoolHTTP2SendPingTimeout sends an HTTP/2 PING on a connection that has
	// received no frames for this duration.
	PoolHTTP2SendPingTimeout = 15 * time.Second

	// PoolHTTP2PingTimeout closes an HTTP/2 connection whose peer fails to
	// acknowledge a health-check PING within this duration.
	PoolHTTP2PingTimeout = 10 * time.Second
)

// ConfigureHTTP2Liveness enables transport-layer HTTP/2 PING health checks on
// a pooled *http.Transport without adding application-level read deadlines.
// Existing non-zero timeout settings are preserved.
func ConfigureHTTP2Liveness(tr *http.Transport) {
	if tr == nil {
		return
	}
	h2 := *new(http.HTTP2Config)
	if tr.HTTP2 != nil {
		h2 = *tr.HTTP2
	}
	if h2.SendPingTimeout == 0 {
		h2.SendPingTimeout = PoolHTTP2SendPingTimeout
	}
	if h2.PingTimeout == 0 {
		h2.PingTimeout = PoolHTTP2PingTimeout
	}
	tr.HTTP2 = &h2
}
