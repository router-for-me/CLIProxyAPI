package opencode

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"errors"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	log "github.com/sirupsen/logrus"
)

// ErrUnsupportedWireFormat reports an unknown catalog wire format.
var ErrUnsupportedWireFormat = errors.New("opencode: unsupported wire format")

const (
	// ProviderID is the credential provider identifier for OpenCode.
	ProviderID = "opencode"
	// ClientID is the public OAuth client identifier used by the OpenCode CLI.
	ClientID = "opencode-cli"
	// DefaultConsoleServer is the default OpenCode console origin.
	DefaultConsoleServer = "https://opencode.ai/console"
	// DefaultZenBaseURL is the default OpenCode Zen inference base URL.
	DefaultZenBaseURL = "https://opencode.ai/zen/v1"
	// DefaultGoBaseURL is the default OpenCode Go inference base URL.
	DefaultGoBaseURL = "https://opencode.ai/inference/go/v1"
	// UserAgent identifies requests made through this integration.
	UserAgent = "opencode/cli/2.6.6/opencode"

	deviceCodeGrantType = "urn:ietf:params:oauth:grant-type:device_code"
	httpTimeout         = 30 * time.Second
	maxResponseBytes    = 8 << 20
)

// NormalizeServer validates and canonicalizes an OpenCode console server URL.
func NormalizeServer(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		trimmed = DefaultConsoleServer
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed == nil {
		return "", fmt.Errorf("opencode: invalid server URL")
	}
	scheme := strings.ToLower(strings.TrimSpace(parsed.Scheme))
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("opencode: server URL must use http or https")
	}
	if parsed.Host == "" || parsed.Hostname() == "" {
		return "", fmt.Errorf("opencode: server URL is missing a host")
	}
	if parsed.User != nil {
		return "", fmt.Errorf("opencode: server URL must not contain user information")
	}
	if parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" {
		return "", fmt.Errorf("opencode: server URL must not contain a query or fragment")
	}
	escapedPath := strings.ToLower(parsed.EscapedPath())
	if strings.ContainsAny(escapedPath, "\\\x00") || strings.Contains(escapedPath, "%2f") || strings.Contains(escapedPath, "%5c") || strings.Contains(escapedPath, "%00") {
		return "", fmt.Errorf("opencode: server URL contains a malformed path")
	}
	path, errPath := normalizeServerPath(parsed.Path)
	if errPath != nil {
		return "", errPath
	}
	hostname := strings.ToLower(strings.TrimSpace(parsed.Hostname()))
	if hostname == "console.opencode.ai" {
		hostname = "opencode.ai"
		if path == "" {
			path = "/console"
		} else if path != "/console" && !strings.HasPrefix(path, "/console/") {
			path = "/console" + path
		}
	}
	port := parsed.Port()
	host := hostname
	if strings.Contains(hostname, ":") {
		host = "[" + hostname + "]"
	}
	if port != "" && !((scheme == "https" && port == "443") || (scheme == "http" && port == "80")) {
		host = net.JoinHostPort(hostname, port)
	}
	parsed.Scheme = scheme
	parsed.Host = host
	parsed.Path = path
	parsed.RawPath = ""
	parsed.RawQuery = ""
	parsed.Fragment = ""
	normalized := strings.TrimRight(parsed.String(), "/")
	if normalized == "" {
		return "", fmt.Errorf("opencode: invalid server URL")
	}
	return normalized, nil
}

func normalizeServerPath(decoded string) (string, error) {
	if decoded == "" || decoded == "/" {
		return "", nil
	}
	if strings.ContainsAny(decoded, "\\\r\n\t\x00") {
		return "", fmt.Errorf("opencode: server URL contains a malformed path")
	}
	if !strings.HasPrefix(decoded, "/") {
		return "", fmt.Errorf("opencode: server URL contains a malformed path")
	}
	trimmed := strings.TrimRight(decoded, "/")
	if trimmed == "" {
		return "", nil
	}
	if strings.Contains(trimmed, "//") {
		return "", fmt.Errorf("opencode: server URL contains a malformed path")
	}
	for _, segment := range strings.Split(strings.TrimPrefix(trimmed, "/"), "/") {
		if segment == "" || segment == "." || segment == ".." {
			return "", fmt.Errorf("opencode: server URL contains a malformed path")
		}
	}
	return trimmed, nil
}

// ServerEndpoint joins a normalized server with an absolute API path.
func ServerEndpoint(server, apiPath string) string {
	base := strings.TrimRight(strings.TrimSpace(server), "/")
	if apiPath == "" {
		return base
	}
	if !strings.HasPrefix(apiPath, "/") {
		apiPath = "/" + apiPath
	}
	return base + apiPath
}

// ResolveVerificationURL resolves a possibly relative device verification URL against the server.
// Unsafe or unsupported URLs resolve to an empty string.
func ResolveVerificationURL(server, raw string) string {
	resolved, err := ResolveAndValidateVerificationURL(server, raw)
	if err != nil {
		return ""
	}
	return resolved
}

// ResolveAndValidateVerificationURL resolves a device verification URL and restricts it to
// https, or http for loopback hosts and the configured console server origin.
func ResolveAndValidateVerificationURL(server, raw string) (string, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return "", nil
	}
	if strings.ContainsAny(value, "\r\n\t\x00") {
		return "", fmt.Errorf("opencode: invalid verification URL")
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed == nil {
		return "", fmt.Errorf("opencode: invalid verification URL")
	}
	resolved := parsed
	if !parsed.IsAbs() {
		base, errBase := url.Parse(strings.TrimRight(strings.TrimSpace(server), "/") + "/")
		if errBase != nil || base == nil {
			return "", fmt.Errorf("opencode: invalid console server URL")
		}
		baseScheme := strings.ToLower(strings.TrimSpace(base.Scheme))
		if (baseScheme != "http" && baseScheme != "https") || base.Host == "" || base.Hostname() == "" {
			return "", fmt.Errorf("opencode: invalid console server URL")
		}
		resolved = base.ResolveReference(parsed)
	}
	if errValidate := ValidateVerificationURL(server, resolved.String()); errValidate != nil {
		return "", errValidate
	}
	return resolved.String(), nil
}

// ValidateVerificationURL rejects unsafe verification URL schemes and origins.
func ValidateVerificationURL(server, raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return fmt.Errorf("opencode: missing verification URL")
	}
	if strings.ContainsAny(trimmed, "\r\n\t\x00") {
		return fmt.Errorf("opencode: invalid verification URL")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed == nil || parsed.Opaque != "" || parsed.Host == "" || parsed.Hostname() == "" {
		return fmt.Errorf("opencode: invalid verification URL")
	}
	if parsed.User != nil {
		return fmt.Errorf("opencode: verification URL must not contain user information")
	}
	switch strings.ToLower(strings.TrimSpace(parsed.Scheme)) {
	case "https":
		return nil
	case "http":
		if isLoopbackHostname(parsed.Hostname()) || SameOrigin(trimmed, server) {
			return nil
		}
		return fmt.Errorf("opencode: verification URL must use https")
	default:
		return fmt.Errorf("opencode: verification URL must use http or https")
	}
}

func isLoopbackHostname(host string) bool {
	trimmed := strings.ToLower(strings.TrimSpace(host))
	if trimmed == "localhost" {
		return true
	}
	ip := net.ParseIP(strings.Trim(trimmed, "[]"))
	return ip != nil && ip.IsLoopback()
}

// ValidateEndpointURL validates an inference destination URL.
func ValidateEndpointURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("opencode: empty endpoint URL")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed == nil {
		return "", fmt.Errorf("opencode: invalid endpoint URL")
	}
	if strings.ToLower(parsed.Scheme) != "https" {
		return "", fmt.Errorf("opencode: endpoint URL must use https")
	}
	if parsed.Host == "" || parsed.Hostname() == "" {
		return "", fmt.Errorf("opencode: endpoint URL is missing a host")
	}
	if parsed.User != nil {
		return "", fmt.Errorf("opencode: endpoint URL must not contain user information")
	}
	if parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" {
		return "", fmt.Errorf("opencode: endpoint URL must not contain a query or fragment")
	}
	return strings.TrimRight(trimmed, "/"), nil
}

// OriginKey returns a canonical scheme and host key for origin comparisons.
func OriginKey(rawURL string) (string, bool) {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed == nil || parsed.Host == "" || parsed.Hostname() == "" {
		return "", false
	}
	scheme := strings.ToLower(strings.TrimSpace(parsed.Scheme))
	if scheme != "http" && scheme != "https" {
		return "", false
	}
	host := strings.ToLower(strings.TrimSpace(parsed.Hostname()))
	if ip := net.ParseIP(host); ip != nil {
		host = ip.String()
	}
	port := parsed.Port()
	if port == "" {
		if scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	return scheme + "://" + net.JoinHostPort(host, port), true
}

// SameOrigin reports whether two URLs share the same scheme, host, and effective port.
func SameOrigin(a, b string) bool {
	left, okLeft := OriginKey(a)
	right, okRight := OriginKey(b)
	return okLeft && okRight && left == right
}

var sensitiveHeaders = map[string]struct{}{
	"authorization":       {},
	"proxy-authorization": {},
	"x-api-key":           {},
	"api-key":             {},
	"x-goog-api-key":      {},
	"cookie":              {},
	"set-cookie":          {},
	"host":                {},
	"x-opencode-org-id":   {},
	"x-org-id":            {},
}

// IsSensitiveHeader reports whether a credential-bearing or routing header may not be configured remotely.
func IsSensitiveHeader(name string) bool {
	_, found := sensitiveHeaders[strings.ToLower(strings.TrimSpace(name))]
	return found
}

// ValidateHeaders validates and canonicalizes remotely configured request headers.
func ValidateHeaders(headers map[string]string) (map[string]string, error) {
	if len(headers) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(headers))
	for key, value := range headers {
		name := strings.TrimSpace(key)
		if name == "" || strings.ContainsAny(name, "\r\n:") || strings.ContainsAny(value, "\r\n") {
			return nil, fmt.Errorf("opencode: invalid header %q", key)
		}
		if IsSensitiveHeader(name) {
			return nil, fmt.Errorf("opencode: header %q cannot be overridden by provider configuration", name)
		}
		out[http.CanonicalHeaderKey(name)] = value
	}
	return out, nil
}

// HTTPError describes a non-success upstream HTTP response without exposing credentials.
type HTTPError struct {
	Status int
	Code   string
}

func (e *HTTPError) Error() string {
	if e == nil {
		return "opencode: upstream request failed"
	}
	if e.Code != "" {
		return fmt.Sprintf("opencode: upstream HTTP %d (%s)", e.Status, e.Code)
	}
	return fmt.Sprintf("opencode: upstream HTTP %d", e.Status)
}

// StatusCode implements the status error contract used by credential refresh handling.
func (e *HTTPError) StatusCode() int {
	if e == nil {
		return 0
	}
	return e.Status
}

// ThrottleError reports an upstream rate-limit that should delay further discovery.
type ThrottleError struct {
	Status     int
	RetryAfter time.Duration
	Code       string
}

func (e *ThrottleError) Error() string {
	if e == nil {
		return "opencode: throttled"
	}
	return fmt.Sprintf("opencode: upstream throttled discovery (HTTP %d)", e.Status)
}

// StatusCode exposes the HTTP status of the throttle response.
func (e *ThrottleError) StatusCode() int {
	if e == nil {
		return 0
	}
	return e.Status
}

func doJSONRequest(ctx context.Context, client *http.Client, req *http.Request, out any) ([]byte, int, http.Header, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	req = req.WithContext(ctx)
	safe := *client
	safe.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := safe.Do(req)
	if err != nil {
		return nil, 0, nil, err
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("opencode: close response body: %v", errClose)
		}
	}()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, resp.StatusCode, resp.Header, err
	}
	if len(data) > maxResponseBytes {
		return nil, resp.StatusCode, resp.Header, fmt.Errorf("opencode: upstream response is too large")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		code := ""
		if ojson.ValidBytes(data) {
			root := ojson.ParseBytes(data)
			code = strings.TrimSpace(root.Get("error").String())
			if code == "" {
				code = strings.TrimSpace(root.Get("name").String())
			}
			if code == "" {
				code = strings.TrimSpace(root.Get("code").String())
			}
		}
		return data, resp.StatusCode, resp.Header, &HTTPError{Status: resp.StatusCode, Code: code}
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return nil, resp.StatusCode, resp.Header, fmt.Errorf("opencode: invalid upstream JSON response")
		}
	}
	return data, resp.StatusCode, resp.Header, nil
}
