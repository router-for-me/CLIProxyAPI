package auth

import (
	"bytes"
	"net/http"
	"strings"
)

// IsCloudflareEdgeChallenge reports whether an HTTP 403 or 503 response matches
// a Cloudflare edge challenge (cf-mitigated: challenge header, challenge HTML
// interstitial, or Error 1010 browser signature block). Callers use this to
// classify edge blocks as transient channel backoff rather than permanent
// credential authentication revocation.
func IsCloudflareEdgeChallenge(statusCode int, headers http.Header, body []byte) bool {
	if statusCode != http.StatusForbidden && statusCode != http.StatusServiceUnavailable {
		return false
	}
	if hasCloudflareMitigatedChallengeHeader(headers) {
		return true
	}
	if len(body) == 0 {
		return false
	}
	lower := strings.ToLower(string(bytes.TrimSpace(body)))
	return strings.Contains(lower, "challenge-platform") ||
		strings.Contains(lower, "cf-mitigated") ||
		strings.Contains(lower, "cloudflare challenge") ||
		strings.Contains(lower, "browser_signature_banned") ||
		strings.EqualFold(lower, "error code: 1010") ||
		containsCloudflareError1010(lower) ||
		strings.Contains(lower, "just a moment...") ||
		(strings.Contains(lower, "just a moment") && strings.Contains(lower, "cloudflare"))
}

func hasCloudflareMitigatedChallengeHeader(headers http.Header) bool {
	if len(headers) == 0 {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(headers.Get("cf-mitigated")), "challenge") {
		return true
	}
	for k, values := range headers {
		if !strings.EqualFold(k, "cf-mitigated") {
			continue
		}
		for _, v := range values {
			if strings.EqualFold(strings.TrimSpace(v), "challenge") {
				return true
			}
		}
	}
	return false
}

func containsCloudflareError1010(lower string) bool {
	const needle = "error 1010"
	idx := 0
	for {
		pos := strings.Index(lower[idx:], needle)
		if pos < 0 {
			return false
		}
		end := idx + pos + len(needle)
		if end == len(lower) || lower[end] < '0' || lower[end] > '9' {
			return true
		}
		idx = end
	}
}
