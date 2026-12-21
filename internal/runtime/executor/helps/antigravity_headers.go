package helps

import (
	"net/http"
	"strings"
)

// AntigravityHeaderValueIgnoreCase returns the first non-empty trimmed header value
// matching name case-insensitively.
func AntigravityHeaderValueIgnoreCase(headers http.Header, name string) string {
	if len(headers) == 0 {
		return ""
	}
	if val := strings.TrimSpace(headers.Get(name)); val != "" {
		return val
	}
	for key, values := range headers {
		if !strings.EqualFold(key, name) {
			continue
		}
		for _, raw := range values {
			if val := strings.TrimSpace(raw); val != "" {
				return val
			}
		}
	}
	return ""
}

// ForwardAntigravityNativeHeaders forwards allow-listed native Antigravity request
// headers from src into dst, ignoring values that contain CR/LF characters.
func ForwardAntigravityNativeHeaders(dst, src http.Header) {
	if dst == nil || len(src) == 0 {
		return
	}
	for _, name := range []string{"X-Goog-Request-Reason", "X-Vertex-AI-LLM-Shared-Request-Type"} {
		val := AntigravityHeaderValueIgnoreCase(src, name)
		if val != "" && !strings.ContainsAny(val, "\r\n") {
			dst.Set(name, val)
		}
	}
}
