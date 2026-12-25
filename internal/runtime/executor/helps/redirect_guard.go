package helps

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
)

const maxSameOriginRedirects = 10

// SameOriginCheckRedirect rejects redirect chains that exceed 10 hops or leave
// the origin (case-insensitive scheme, case-insensitive host without trailing
// dot, and normalized port) of either the initial request or the previous hop.
func SameOriginCheckRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= maxSameOriginRedirects {
		return errors.New("stopped after 10 redirects")
	}
	if req == nil || len(via) == 0 {
		return nil
	}
	first := via[0]
	last := via[len(via)-1]
	if first == nil || first.URL == nil || last == nil || last.URL == nil || req.URL == nil {
		stripRedirectCredentialHeaders(req)
		return fmt.Errorf("refusing cross-origin redirect from %s to %s", formatRedirectOrigin(requestURL(first)), formatRedirectOrigin(requestURL(req)))
	}
	if !sameRedirectOrigin(first.URL, req.URL) {
		stripRedirectCredentialHeaders(req)
		return fmt.Errorf("refusing cross-origin redirect from %s to %s", formatRedirectOrigin(first.URL), formatRedirectOrigin(req.URL))
	}
	if !sameRedirectOrigin(last.URL, req.URL) {
		stripRedirectCredentialHeaders(req)
		return fmt.Errorf("refusing cross-origin redirect from %s to %s", formatRedirectOrigin(last.URL), formatRedirectOrigin(req.URL))
	}
	return nil
}

// InstallSameOriginRedirectPolicy enforces SameOriginCheckRedirect on client
// while preserving any previously installed CheckRedirect hook for same-origin
// hops that pass the origin and hop-count checks.
func InstallSameOriginRedirectPolicy(client *http.Client) {
	if client == nil {
		return
	}
	previous := client.CheckRedirect
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if errRedirect := SameOriginCheckRedirect(req, via); errRedirect != nil {
			return errRedirect
		}
		if previous != nil {
			return previous(req, via)
		}
		return nil
	}
}

func requestURL(req *http.Request) *url.URL {
	if req == nil {
		return nil
	}
	return req.URL
}

func sameRedirectOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	schemeA := strings.ToLower(strings.TrimSpace(a.Scheme))
	schemeB := strings.ToLower(strings.TrimSpace(b.Scheme))
	hostA := normalizeRedirectHost(a.Hostname())
	hostB := normalizeRedirectHost(b.Hostname())
	if schemeA == "" || schemeB == "" || hostA == "" || hostB == "" {
		return false
	}
	return schemeA == schemeB && hostA == hostB && normalizedRedirectPort(a) == normalizedRedirectPort(b)
}

func normalizeRedirectHost(host string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
}

func normalizedRedirectPort(u *url.URL) string {
	if u == nil {
		return ""
	}
	if port := strings.TrimSpace(u.Port()); port != "" {
		return port
	}
	switch strings.ToLower(strings.TrimSpace(u.Scheme)) {
	case "http":
		return "80"
	case "https":
		return "443"
	default:
		return ""
	}
}

func formatRedirectOrigin(u *url.URL) string {
	if u == nil {
		return "<unknown>"
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	host := normalizeRedirectHost(u.Hostname())
	if scheme == "" || host == "" {
		return "<invalid>"
	}
	if port := normalizedRedirectPort(u); port != "" {
		return scheme + "://" + net.JoinHostPort(host, port)
	}
	if strings.Contains(host, ":") {
		return scheme + "://[" + host + "]"
	}
	return scheme + "://" + host
}

func stripRedirectCredentialHeaders(req *http.Request) {
	if req == nil || req.Header == nil {
		return
	}
	for name := range req.Header {
		switch strings.ToLower(strings.TrimSpace(name)) {
		case "authorization", "proxy-authorization", "x-api-key", "x-goog-api-key", "cookie", "cookie2":
			// Delete the exact map key to also catch non-canonical casing.
			delete(req.Header, name)
		}
	}
}
