// Package antigravityhttp provides the Cloud Code transport rules shared by
// Antigravity executors, management requests and credential probes.
package antigravityhttp

import (
	"errors"
	"net/http"
	"net/url"
	"path"
	"strings"
)

const (
	AccountTrackHeader   = "X-Aicode-Account-Track"
	AccountTrackConsumer = "consumer"
	AccountTrackBusiness = "business"
)

// IsTrustedCloudCodeTarget checks both the connection target and any Host
// override. Only Cloud Code v1internal RPCs and operation paths receive the track.
func IsTrustedCloudCodeTarget(target *url.URL, hostOverride string) bool {
	if target == nil || !strings.EqualFold(target.Scheme, "https") || target.Opaque != "" ||
		!trustedAuthority(target.Host) || (hostOverride != "" && hostOverride != target.Host && !trustedAuthority(hostOverride)) {
		return false
	}
	p := target.EscapedPath()
	return (p == "/v1internal" || strings.HasPrefix(p, "/v1internal:") || strings.HasPrefix(p, "/v1internal/")) &&
		path.Clean(target.Path) == strings.TrimSuffix(target.Path, "/")
}

func trustedAuthority(authority string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSuffix(authority, ":443"), "."))
	for _, c := range h {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '.') {
			return false
		}
	}
	if h == "cloudcode-pa.googleapis.com" {
		return true
	}
	return strings.HasSuffix(h, "-cloudcode-pa.googleapis.com") ||
		strings.HasSuffix(h, ".cloudcode-pa.googleapis.com") ||
		strings.HasSuffix(h, "-cloudcode-pa.sandbox.googleapis.com") ||
		strings.HasSuffix(h, ".cloudcode-pa.sandbox.googleapis.com")
}

// ApplyAccountTrack sets a resolved account track after Host and custom headers
// are finalized. It reports whether the header was automatically added. Callers
// following redirects should install AccountTrackRedirectPolicy in that case.
func ApplyAccountTrack(req *http.Request, track string) bool {
	track = strings.TrimSpace(track)
	if (track != AccountTrackConsumer && track != AccountTrackBusiness) || req == nil ||
		!IsTrustedCloudCodeTarget(req.URL, req.Host) || req.Header.Get(AccountTrackHeader) != "" {
		return false
	}
	if req.Header == nil {
		req.Header = make(http.Header)
	}
	req.Header.Set(AccountTrackHeader, track)
	return true
}

// AccountTrackRedirectPolicy strips Account-Track outside trusted Cloud Code
// targets. It preserves the existing redirect policy or net/http's default limit.
func AccountTrackRedirectPolicy(previous func(*http.Request, []*http.Request) error) func(*http.Request, []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		stripUntrustedTrack(req)
		if previous != nil {
			if errRedirect := previous(req, via); errRedirect != nil {
				return errRedirect
			}
			// A caller's redirect policy may rewrite the URL or Host.
			stripUntrustedTrack(req)
		} else if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
}

func stripUntrustedTrack(req *http.Request) {
	if req != nil && !IsTrustedCloudCodeTarget(req.URL, req.Host) {
		req.Header.Del(AccountTrackHeader)
	}
}
