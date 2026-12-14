package httpwire

import (
	"net/http"
	"strings"

	"github.com/google/uuid"
)

const proxyHopHeader = "X-CPA-Proxy-Hop"

// Use an ephemeral pseudonym, never a configured server ID or credential.
var localProxyHop = uuid.NewString()

// MarkProxyHop replaces any caller-supplied marker on a custom upstream request.
func MarkProxyHop(headers http.Header) {
	headers.Set(proxyHopHeader, localProxyHop)
}

// IsProxyLoop recognizes our own request even if a reverse proxy rewrote the URL.
func IsProxyLoop(headers http.Header) bool {
	for _, value := range headers.Values(proxyHopHeader) {
		for hop := range strings.SplitSeq(value, ",") {
			if strings.TrimSpace(hop) == localProxyHop {
				return true
			}
		}
	}
	return false
}
