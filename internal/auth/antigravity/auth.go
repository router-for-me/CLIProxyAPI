// Package antigravity provides OAuth2 authentication functionality for the Antigravity provider.
package antigravity

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/auth/antigravityhttp"
	log "github.com/sirupsen/logrus"
)

// TokenResponse represents OAuth token response from Google
type TokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
	TokenType    string `json:"token_type"`
	Scope        string `json:"scope"`
	OAuthClient  string `json:"oauth_client,omitempty"`
}

// userInfo uses Google's OAuth2 v2 userinfo fields, not the OIDC sub/email_verified fields.
type userInfo struct {
	Email         string `json:"email"`
	ID            string `json:"id"`
	VerifiedEmail *bool  `json:"verified_email"`
}

const (
	maxAntigravityAuthResponseBytes     = 1 << 20  // 1 MiB cap for 2xx JSON responses
	maxAntigravityAuthErrorBodyBytes    = 64 << 10 // 64 KiB cap for non-2xx raw error bodies
	maxAntigravityAuthErrorMessageBytes = 8 << 10  // 8 KiB cap for formatted HTTPStatusError messages

	// OAuthLoginTimeout bounds post-callback credential acquisition only.
	OAuthLoginTimeout = 60 * time.Second

	// LoadCodeAssistModeFullEligibilityCheck requests full account eligibility metadata on loadCodeAssist.
	LoadCodeAssistModeFullEligibilityCheck = "FULL_ELIGIBILITY_CHECK"

	defaultOnboardPollInterval    = 1 * time.Second
	defaultOnboardMaxPollAttempts = 30
	onboardUserOperationTimeout   = 30 * time.Second
)

// readBoundedResponseBody reads up to maxBytes from body and returns an error
// if the upstream response exceeds the limit.
func readBoundedResponseBody(body io.Reader, maxBytes int64) ([]byte, error) {
	data, errRead := io.ReadAll(io.LimitReader(body, maxBytes+1))
	if errRead != nil {
		return nil, errRead
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("response body exceeds %d bytes", maxBytes)
	}
	return data, nil
}

// truncateUTF8Bytes caps s to at most maxBytes without splitting a multi-byte
// UTF-8 rune, and strips any trailing incomplete UTF-8 sequence.
func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) > maxBytes {
		s = s[:maxBytes]
	}
	return trimIncompleteTrailingUTF8(s)
}

func trimIncompleteTrailingUTF8(s string) string {
	if len(s) == 0 {
		return s
	}
	i := len(s) - 1
	for i >= 0 && len(s)-1-i < utf8.UTFMax-1 && !utf8.RuneStart(s[i]) {
		i--
	}
	if i < 0 || !utf8.RuneStart(s[i]) {
		return s
	}
	if utf8.FullRuneInString(s[i:]) {
		return s
	}
	return s[:i]
}

// ErrProjectIDNotFound indicates that project discovery completed without
// yielding a usable project_id for the credential.
var ErrProjectIDNotFound = errors.New("antigravity: project id not found")

// HTTPStatusError represents an HTTP error response with status code.
type HTTPStatusError struct {
	StatusCodeValue int
	Message         string
	RetryAfterValue *time.Duration
	Body            []byte
}

func (e *HTTPStatusError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

func (e *HTTPStatusError) StatusCode() int {
	if e == nil {
		return 0
	}
	return e.StatusCodeValue
}

// RetryAfter exposes the upstream Retry-After hint so the conductor can record
// the provider-supplied recovery deadline on the result.
func (e *HTTPStatusError) RetryAfter() *time.Duration {
	if e == nil {
		return nil
	}
	return e.RetryAfterValue
}

// ResponseBody exposes the raw upstream HTTP response body when captured so
// callers can inspect structured error details without preview truncation.
func (e *HTTPStatusError) ResponseBody() []byte {
	if e == nil || len(e.Body) == 0 {
		return nil
	}
	return e.Body
}

// AntigravityAuth handles Antigravity OAuth authentication
type AntigravityAuth struct {
	platform               string
	httpClient             *http.Client
	endpointMu             sync.RWMutex
	endpointURL            string
	authMode               string
	accountTrack           string
	onboardPollIntervalSet bool
	onboardPollInterval    time.Duration
	onboardMaxPollAttempts int
}

// SetAuthMode records the effective Antigravity auth_mode (for example
// business_agent_platform_paygo or business_licensed_enterprise) used for
// X-Goog-User-Project header omission checks on outbound calls.
func (o *AntigravityAuth) SetAuthMode(mode string) {
	if o == nil {
		return
	}
	o.endpointMu.Lock()
	o.authMode = strings.TrimSpace(mode)
	o.endpointMu.Unlock()
}

// AuthMode returns the configured Antigravity auth_mode, if any.
func (o *AntigravityAuth) AuthMode() string {
	if o == nil {
		return ""
	}
	o.endpointMu.RLock()
	mode := o.authMode
	o.endpointMu.RUnlock()
	return mode
}

// SetAccountTrack records the X-Aicode-Account-Track header value (for example
// "consumer" for Unified OAuth credentials) applied to outbound Cloud Code v1internal calls.
func (o *AntigravityAuth) SetAccountTrack(track string) {
	if o == nil {
		return
	}
	o.endpointMu.Lock()
	o.accountTrack = strings.TrimSpace(track)
	o.endpointMu.Unlock()
}

// AccountTrack returns the configured X-Aicode-Account-Track value, if any.
func (o *AntigravityAuth) AccountTrack() string {
	if o == nil {
		return ""
	}
	o.endpointMu.RLock()
	track := o.accountTrack
	o.endpointMu.RUnlock()
	return track
}

// ValidateAntigravityDynamicEndpointURL validates and normalizes a dynamic
// Google API endpoint URL returned by onboarding responses.
func ValidateAntigravityDynamicEndpointURL(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.ContainsAny(trimmed, " \t\r\n?#") {
		return "", false
	}
	trimmed = strings.TrimRight(trimmed, "/")
	parsed, errParse := url.Parse(trimmed)
	if errParse != nil || parsed == nil {
		return "", false
	}
	if !strings.EqualFold(parsed.Scheme, "https") {
		return "", false
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" || parsed.RawFragment != "" {
		return "", false
	}
	if parsed.Path != "" || parsed.RawPath != "" || parsed.Opaque != "" {
		return "", false
	}
	if parsed.Host == "" {
		return "", false
	}
	if strings.Contains(parsed.Host, ":") {
		splitHost, port, errSplit := net.SplitHostPort(parsed.Host)
		if errSplit != nil || splitHost == "" || port != "443" {
			return "", false
		}
	}
	host := strings.ToLower(strings.TrimSpace(parsed.Hostname()))
	if host == "" {
		return "", false
	}
	if _, errIP := netip.ParseAddr(host); errIP == nil {
		return "", false
	}
	if !isValidTrustedGoogleAPIsHost(host) {
		return "", false
	}
	return "https://" + host, true
}

func isValidTrustedGoogleAPIsHost(host string) bool {
	if len(host) == 0 || len(host) > 253 {
		return false
	}
	if strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") || strings.Contains(host, "..") {
		return false
	}
	if host != "googleapis.com" && !strings.HasSuffix(host, ".googleapis.com") {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 {
			return false
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			ch := label[i]
			isLower := ch >= 'a' && ch <= 'z'
			isDigit := ch >= '0' && ch <= '9'
			if !isLower && !isDigit && ch != '-' {
				return false
			}
		}
	}
	return true
}

func isTrustedAntigravityAICodeHost(host string) bool {
	switch host {
	case "aicode.googleapis.com",
		"businessaicode.googleapis.com",
		"preprod-aicode.sandbox.googleapis.com":
		return true
	}
	return strings.HasSuffix(host, "-aicode.sandbox.googleapis.com") ||
		strings.HasSuffix(host, ".aicode.googleapis.com") ||
		strings.HasSuffix(host, "-businessaicode.sandbox.googleapis.com") ||
		strings.HasSuffix(host, ".businessaicode.googleapis.com")
}

// ValidateAntigravityCustomAICodeBaseURL validates and reconstructs a
// credential-supplied AICode base URL, strictly requiring HTTPS on a trusted
// Google AICode host without control characters, userinfo, path, query,
// fragment, or non-443 port.
func ValidateAntigravityCustomAICodeBaseURL(raw string) (string, bool) {
	if strings.IndexFunc(raw, unicode.IsControl) >= 0 {
		return "", false
	}
	trimmed := strings.Trim(raw, " ")
	if trimmed == "" || strings.IndexFunc(trimmed, unicode.IsSpace) >= 0 {
		return "", false
	}
	normalized, ok := ValidateAntigravityDynamicEndpointURL(trimmed)
	if !ok {
		return "", false
	}
	host := strings.TrimPrefix(normalized, "https://")
	if !isTrustedAntigravityAICodeHost(host) {
		return "", false
	}
	return normalized, true
}

// EndpointURL returns the active validated dynamic endpoint URL if set,
// or an empty string otherwise.
func (o *AntigravityAuth) EndpointURL() string {
	if o == nil {
		return ""
	}
	o.endpointMu.RLock()
	defer o.endpointMu.RUnlock()
	return o.endpointURL
}

// UpdateEndpointURL validates raw and stores the normalized Google API endpoint
// URL on o when valid.
func (o *AntigravityAuth) UpdateEndpointURL(raw string) bool {
	if o == nil {
		return false
	}
	normalized, ok := ValidateAntigravityDynamicEndpointURL(raw)
	if !ok {
		return false
	}
	o.endpointMu.Lock()
	o.endpointURL = normalized
	o.endpointMu.Unlock()
	return true
}

func (o *AntigravityAuth) setOnboardPollingForTest(interval time.Duration, maxAttempts int) {
	if o == nil {
		return
	}
	o.endpointMu.Lock()
	o.onboardPollIntervalSet = true
	o.onboardPollInterval = interval
	o.onboardMaxPollAttempts = maxAttempts
	o.endpointMu.Unlock()
}

func (o *AntigravityAuth) onboardPollingConfig() (time.Duration, int) {
	interval := defaultOnboardPollInterval
	maxAttempts := defaultOnboardMaxPollAttempts
	if o == nil {
		return interval, maxAttempts
	}
	o.endpointMu.RLock()
	if o.onboardPollIntervalSet {
		interval = o.onboardPollInterval
	}
	if o.onboardMaxPollAttempts > 0 {
		maxAttempts = o.onboardMaxPollAttempts
	}
	o.endpointMu.RUnlock()
	return interval, maxAttempts
}

func onboardingBaseURLsForEndpoint(endpoint string) []string {
	if normalized, ok := ValidateAntigravityDynamicEndpointURL(endpoint); ok && normalized != DailyAPIEndpoint {
		return []string{normalized, DailyAPIEndpoint}
	}
	return []string{DailyAPIEndpoint}
}

// noRedirectHTTPClient returns a shallow copy of client with automatic HTTP
// redirect following disabled so the shared client is never mutated.
func noRedirectHTTPClient(client *http.Client) *http.Client {
	if client == nil {
		return &http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	copied := *client
	copied.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &copied
}

// NormalizeQuotaProjectID extracts the bare Google Cloud project ID from raw,
// stripping at most one leading case-insensitive "projects/" prefix and
// rejecting local placeholders, control characters, whitespace, or path separators.
func NormalizeQuotaProjectID(raw string) string {
	if strings.IndexFunc(raw, unicode.IsControl) >= 0 {
		return ""
	}
	trimmed := strings.Trim(raw, " ")
	if trimmed == "" {
		return ""
	}
	const prefix = "projects/"
	if len(trimmed) >= len(prefix) && strings.EqualFold(trimmed[:len(prefix)], prefix) {
		trimmed = trimmed[len(prefix):]
	}
	if trimmed == "" || IsLocalAntigravityProjectID(trimmed) {
		return ""
	}
	for _, r := range trimmed {
		if r == '/' || unicode.IsSpace(r) || unicode.IsControl(r) {
			return ""
		}
	}
	return trimmed
}

// IsLocalAntigravityProjectID identifies workspace placeholders that are not upstream project IDs.
func IsLocalAntigravityProjectID(raw string) bool {
	switch strings.TrimPrefix(strings.ToLower(strings.TrimSpace(raw)), "projects/") {
	case "outside-of-project", "default-cli-project", "agy-sobi-project":
		return true
	default:
		return false
	}
}

// StripLocalAntigravityProjectHeader prevents a local workspace ID from becoming a quota project.
func StripLocalAntigravityProjectHeader(headers http.Header) {
	const header = "X-Goog-User-Project"
	for _, value := range headers.Values(header) {
		if IsLocalAntigravityProjectID(value) {
			headers.Del(header)
			return
		}
	}
}

const (
	maxGoogleRPCErrorMessageSnippetBytes = 256
	maxGoogleRPCErrorStatusSnippetBytes  = 64
	maxOAuthErrorCodeSnippetBytes        = 128
	maxOAuthErrorDescriptionSnippetBytes = 512
	maxOAuthErrorFallbackSnippetBytes    = 256
)

type googleRPCScopeMatchKind uint8

const (
	googleRPCScopeMatchNone googleRPCScopeMatchKind = iota
	googleRPCScopeMatchErrorInfo
	googleRPCScopeMatchOAuthInvalidScope
	googleRPCScopeMatchUnstructuredText
)

// GoogleInBandRPCError represents a Google RPC error envelope extracted from
// an HTTP response body (either {"error":{...}} or [{"error":{...}}]).
type GoogleInBandRPCError struct {
	HasUntypedDenial      bool
	PolicyApprovalID      string
	Code                  int
	Status                string
	RawStatus             string
	Message               string
	IsScopeInsufficient   bool
	IsLocationNotEligible bool
	DetectedLocation      string
	HasErrorInfo          bool
	HasStrictDenial       bool
	StrictDenialReason    string
	ErrorInfoReasons      []string
	scopeMatchKind        googleRPCScopeMatchKind
	statusIsNumeric       bool
}

// IsScopeInsufficientForHTTPStatus reports whether e represents an insufficient
// OAuth/aicode scope error under the given HTTP status code:
//   - Strict structured denials always return false.
//   - Structured google.rpc.ErrorInfo scope reasons match on status 0, 400, or 403.
//   - OAuth "invalid_scope" string errors match only on status 0 or 400.
//   - Unstructured message/status "ACCESS_TOKEN_SCOPE_INSUFFICIENT" text matches
//     only on status 0 or 403.
func (e GoogleInBandRPCError) IsScopeInsufficientForHTTPStatus(statusCode int) bool {
	if !e.IsScopeInsufficient || e.HasStrictDenial {
		return false
	}
	switch e.scopeMatchKind {
	case googleRPCScopeMatchErrorInfo:
		return statusCode == 0 || statusCode == http.StatusBadRequest || statusCode == http.StatusForbidden
	case googleRPCScopeMatchOAuthInvalidScope:
		return statusCode == 0 || statusCode == http.StatusBadRequest
	case googleRPCScopeMatchUnstructuredText:
		return statusCode == 0 || statusCode == http.StatusForbidden
	default:
		if e.HasErrorInfo {
			return statusCode == 0 || statusCode == http.StatusBadRequest || statusCode == http.StatusForbidden
		}
		if strings.EqualFold(strings.TrimSpace(e.Status), "INVALID_SCOPE") ||
			strings.EqualFold(strings.TrimSpace(e.Message), "invalid_scope") {
			return statusCode == 0 || statusCode == http.StatusBadRequest
		}
		return statusCode == 0 || statusCode == http.StatusForbidden
	}
}

// IsTOSViolationReason reports whether a google.rpc.ErrorInfo reason (or
// persisted disabled_reason marker) represents a terminal Antigravity
// Terms-of-Service violation.
func IsTOSViolationReason(raw string) bool {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "TOS_VIOLATION",
		"TOS_VIOLATION_CONTACT_SUPPORT",
		"WORKSPACE_TOS_VIOLATION_CONTACT_SUPPORT":
		return true
	default:
		return false
	}
}

// IsStrictAICodeDenialReason reports whether a google.rpc.ErrorInfo reason is a
// strict terminal/account/policy denial that must stop immediately and never
// fall back from AICode v1alpha to v1internal or trigger scope cooldown.
func IsStrictAICodeDenialReason(raw string) bool {
	if IsTOSViolationReason(raw) {
		return true
	}
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "ACCOUNT_SUSPENDED",
		"SERVICE_SUSPENDED",
		"USER_SUSPENDED",
		"ACCOUNT_DISABLED",
		"USER_DISABLED",
		"AI_POLICY_REQUIRED",
		"AI_POLICY_SOFT_BLOCK_BANNER",
		"AI_POLICY_SOFT_BLOCK_CLI",
		"VALIDATION_REQUIRED",
		"UNSUPPORTED_CLIENT",
		"MONETIZATION_DENIED",
		"GEMINI_ENTERPRISE_LICENSE_NOT_VALID",
		"GEMINI_ENTERPRISE_LICENSE_REQUIRED",
		"INELIGIBLE_ACCOUNT",
		"INELIGIBLE_BYOM_DOWNGRADE",
		"ACCOUNT_NOT_ELIGIBLE_FOR_FREE_TIER",
		"BILLING_DISABLED",
		"CONSUMER_INVALID",
		"SERVICE_DISABLED",
		"API_KEY_INVALID",
		"INVALID_API_KEY",
		"ACCESS_TOKEN_EXPIRED",
		"AUTH_FAILED",
		"UNAUTHENTICATED",
		"PREPAID_BALANCE_EXCEEDED",
		"PREPAID_BALANCE_EXHAUSTED",
		"INSUFFICIENT_CREDITS",
		"CREDITS_EXHAUSTED",
		"INSUFFICIENT_G1_CREDITS_BALANCE",
		"FREE_TIER_LIMIT_EXCEEDED",
		"FREE_TIER_LIMIT_EXHAUSTED",
		"GEMINI_ENTERPRISE_USER_QUOTA_EXCEEDED",
		"GEMINI_ENTERPRISE_USER_QUOTA_EXHAUSTED",
		"PROJECT_DISABLED",
		"USER_SPEND_CAP_EXCEEDED",
		"USER_SPEND_CAP_EXHAUSTED",
		"PROJECT_SPEND_CAP_EXCEEDED",
		"PROJECT_SPEND_CAP_EXHAUSTED",
		"BILLING_ACCOUNT_SPEND_CAP_EXCEEDED",
		"BILLING_ACCOUNT_SPEND_CAP_EXHAUSTED",
		"BILLING_ACCOUNT_SPEND_LIMIT_EXCEEDED",
		"BILLING_ACCOUNT_SPEND_LIMIT_EXHAUSTED",
		"SECURITY_POLICY_VIOLATED",
		"ACCOUNT_STATE_INVALID",
		"USER_PROJECT_DENIED":
		return true
	default:
		return false
	}
}

// Summary returns a concise, bounded summary containing code, status, and
// truncated upstream error message without embedding the raw response body.
// All free-form outbound fields (status and message) are redacted before
// truncation while leaving the raw struct fields untouched for classification.
func (e GoogleInBandRPCError) Summary() string {
	parts := make([]string, 0, 3)
	if e.Code != 0 {
		parts = append(parts, fmt.Sprintf("code=%d", e.Code))
	}
	status := ""
	if !e.statusIsNumeric {
		status = strings.TrimSpace(util.RedactCredentialSecrets(e.Status))
		if len(status) > maxGoogleRPCErrorStatusSnippetBytes {
			status = truncateUTF8Bytes(status, maxGoogleRPCErrorStatusSnippetBytes)
		}
		if status != "" {
			parts = append(parts, fmt.Sprintf("status=%s", status))
		}
	}
	msg := strings.TrimSpace(util.RedactCredentialSecrets(e.Message))
	if msg != "" && !strings.EqualFold(msg, status) {
		if len(msg) > maxGoogleRPCErrorMessageSnippetBytes {
			msg = truncateUTF8Bytes(msg, maxGoogleRPCErrorMessageSnippetBytes-3) + "..."
		}
		parts = append(parts, msg)
	}
	if len(parts) == 0 {
		if e.IsScopeInsufficient {
			return "reason=ACCESS_TOKEN_SCOPE_INSUFFICIENT"
		}
		return "unknown RPC error"
	}
	return strings.Join(parts, ", ")
}

// FormatOAuthErrorBody formats an OAuth2 /token or /userinfo error response
// body safely for outbound error messages. When body is valid JSON, only
// allowlisted string-typed error fields (OAuth2 error and error_description,
// or standard Google RPC error.code/error.status/error.message) are extracted
// so arbitrary extra fields (such as unprefixed refresh_token) and nested
// non-string values are never leaked. Malformed or truncated JSON payloads
// starting with '{' or '[' never fall through to raw plaintext formatting.
func FormatOAuthErrorBody(body []byte) string {
	trimmed := bytes.TrimSpace(body)
	trimmed = bytes.TrimSpace(bytes.TrimPrefix(trimmed, []byte("\xef\xbb\xbf")))
	if len(trimmed) == 0 {
		return ""
	}
	if ojson.ValidBytes(trimmed) {
		top := ojson.ParseBytes(trimmed)
		if top.IsObject() {
			if errNode := top.Get("error"); errNode.Exists() && errNode.Type == ojson.String {
				errCode := strings.TrimSpace(util.RedactCredentialSecrets(errNode.Str))
				if len(errCode) > maxOAuthErrorCodeSnippetBytes {
					errCode = truncateUTF8Bytes(errCode, maxOAuthErrorCodeSnippetBytes-3) + "..."
				}
				errDesc := ""
				if descNode := top.Get("error_description"); descNode.Exists() && descNode.Type == ojson.String {
					errDesc = strings.TrimSpace(util.RedactCredentialSecrets(descNode.Str))
					if len(errDesc) > maxOAuthErrorDescriptionSnippetBytes {
						errDesc = truncateUTF8Bytes(errDesc, maxOAuthErrorDescriptionSnippetBytes-3) + "..."
					}
				}
				switch {
				case errCode != "" && errDesc != "" && !strings.EqualFold(errCode, errDesc):
					return errCode + ": " + errDesc
				case errCode != "":
					return errCode
				case errDesc != "":
					return errDesc
				default:
					return ""
				}
			}
		}
		if rpcErr, hasRPC := ParseGoogleInBandRPCError(trimmed); hasRPC {
			if rpcErr.statusIsNumeric {
				rpcErr.Status = ""
			}
			if rpcErr.Code != 0 || rpcErr.Status != "" || rpcErr.Message != "" || rpcErr.IsScopeInsufficient {
				return rpcErr.Summary()
			}
		}
		if top.IsObject() {
			if descNode := top.Get("error_description"); descNode.Exists() && descNode.Type == ojson.String {
				errDesc := strings.TrimSpace(util.RedactCredentialSecrets(descNode.Str))
				if len(errDesc) > maxOAuthErrorDescriptionSnippetBytes {
					errDesc = truncateUTF8Bytes(errDesc, maxOAuthErrorDescriptionSnippetBytes-3) + "..."
				}
				return errDesc
			}
		}
		return ""
	}
	if trimmed[0] == '{' || trimmed[0] == '[' {
		return ""
	}

	fallback := strings.Join(strings.Fields(util.RedactCredentialSecrets(string(trimmed))), " ")
	if len(fallback) > maxOAuthErrorFallbackSnippetBytes {
		fallback = truncateUTF8Bytes(fallback, maxOAuthErrorFallbackSnippetBytes-3) + "..."
	}
	return fallback
}

// ParseExactJSONInt64 parses an exact int64 value from a JSON number or a string
// strictly matching RFC 8259 JSON number grammar (including exact decimal and
// scientific notation such as 1.5e2/"1.5e2" and 100.0/"100.0", with no surrounding
// whitespace or leading zeros). Fractional values and values outside
// [math.MinInt64, math.MaxInt64] return (0, false).
func ParseExactJSONInt64(res ojson.Result) (int64, bool) {
	return util.ParseExactJSONInt64(res)
}

func isNonEmptyNonObjectRPCError(errNode ojson.Result) bool {
	switch errNode.Type {
	case ojson.String:
		return strings.TrimSpace(errNode.Str) != ""
	case ojson.True:
		return true
	case ojson.Number:
		n, okNum := ParseExactJSONInt64(errNode)
		return !(okNum && n == 0)
	case ojson.JSON:
		return errNode.IsArray() && len(errNode.Array()) > 0
	default:
		return false
	}
}

func parseGoogleInBandRPCErrorObject(obj ojson.Result, info GoogleRPCErrorInfoSummary, singleObject bool) (GoogleInBandRPCError, bool) {
	errNode := obj.Get("error")
	if !errNode.Exists() || errNode.Type == ojson.Null {
		if respNode := obj.Get("response"); respNode.Exists() && respNode.IsObject() {
			errNode = respNode.Get("error")
		}
	}
	if !errNode.Exists() || errNode.Type == ojson.Null {
		if !obj.Get("details").IsArray() && (!singleObject || info.StrictDenialReason == "") {
			return GoogleInBandRPCError{}, false
		}
		errNode = obj
	}
	// A structured denial also takes precedence over an OAuth string envelope.
	if !errNode.IsObject() && info.StrictDenialReason != "" {
		if !singleObject && !isNonEmptyNonObjectRPCError(errNode) {
			return GoogleInBandRPCError{}, false
		}
		return GoogleInBandRPCError{HasUntypedDenial: info.HasUntypedDenial, PolicyApprovalID: info.PolicyApprovalID, HasErrorInfo: info.HasErrorInfo, HasStrictDenial: true, StrictDenialReason: info.StrictDenialReason, ErrorInfoReasons: info.Reasons}, true
	}
	switch errNode.Type {
	case ojson.String:
		errStr := strings.TrimSpace(errNode.Str)
		if errStr == "" {
			return GoogleInBandRPCError{}, false
		}
		if strings.EqualFold(errStr, "invalid_scope") {
			return GoogleInBandRPCError{
				Code:                http.StatusBadRequest,
				Status:              "INVALID_SCOPE",
				Message:             errStr,
				IsScopeInsufficient: true,
				scopeMatchKind:      googleRPCScopeMatchOAuthInvalidScope,
			}, true
		}
		isUnstructuredScope := strings.Contains(strings.ToUpper(errStr), "ACCESS_TOKEN_SCOPE_INSUFFICIENT")
		matchKind := googleRPCScopeMatchNone
		if isUnstructuredScope {
			matchKind = googleRPCScopeMatchUnstructuredText
		}
		return GoogleInBandRPCError{
			Status:              errStr,
			Message:             errStr,
			IsScopeInsufficient: isUnstructuredScope,
			scopeMatchKind:      matchKind,
		}, true
	case ojson.True:
		return GoogleInBandRPCError{}, true
	case ojson.Number:
		if n, okNum := ParseExactJSONInt64(errNode); okNum && n == 0 {
			return GoogleInBandRPCError{}, false
		}
		return GoogleInBandRPCError{}, true
	case ojson.JSON:
		if errNode.IsArray() {
			if len(errNode.Array()) > 0 {
				return GoogleInBandRPCError{}, true
			}
			return GoogleInBandRPCError{}, false
		}
		if !errNode.IsObject() {
			return GoogleInBandRPCError{}, false
		}
	default:
		return GoogleInBandRPCError{}, false
	}

	var out GoogleInBandRPCError
	if parsedCode, okCode := ParseExactJSONInt64(errNode.Get("code")); okCode && parsedCode >= 0 && parsedCode <= math.MaxInt {
		out.Code = int(parsedCode)
	}
	statusNode := errNode.Get("status")
	switch statusNode.Type {
	case ojson.String:
		out.RawStatus = strings.Clone(statusNode.Str)
		out.Status = strings.TrimSpace(statusNode.Str)
	case ojson.Number:
		out.Status = strings.TrimSpace(statusNode.Raw)
		out.statusIsNumeric = true
	}
	if msgNode := errNode.Get("message"); msgNode.Exists() && msgNode.Type == ojson.String {
		out.Message = strings.TrimSpace(msgNode.Str)
	}
	details := errNode.Get("details")
	hasDetails := details.IsArray() && len(details.Array()) > 0
	if out.Code == 0 && out.Status == "" && out.Message == "" && !hasDetails && !HasNonEmptyGoogleRPCErrorFields(errNode) {
		hasOwnErrorInfo := info.HasErrorInfo && (singleObject || SummarizeGoogleRPCErrorInfo([]byte(obj.Raw)).HasErrorInfo)
		if !hasOwnErrorInfo {
			return GoogleInBandRPCError{}, false
		}
	}
	out.HasUntypedDenial = info.HasUntypedDenial
	out.PolicyApprovalID = info.PolicyApprovalID
	out.HasErrorInfo = info.HasErrorInfo
	out.ErrorInfoReasons = info.Reasons
	out.HasStrictDenial = info.StrictDenialReason != ""
	out.StrictDenialReason = info.StrictDenialReason
	out.IsScopeInsufficient = info.ScopeInsufficient
	out.IsLocationNotEligible = info.LocationNotEligible
	out.DetectedLocation = info.DetectedLocation
	if info.ScopeInsufficient {
		out.scopeMatchKind = googleRPCScopeMatchErrorInfo
	} else if !out.HasStrictDenial && !out.HasErrorInfo && (strings.Contains(strings.ToUpper(out.Message), "ACCESS_TOKEN_SCOPE_INSUFFICIENT") ||
		strings.Contains(strings.ToUpper(out.Status), "ACCESS_TOKEN_SCOPE_INSUFFICIENT")) {
		out.IsScopeInsufficient = true
		out.scopeMatchKind = googleRPCScopeMatchUnstructuredText
	}
	return out, true
}

// ParseGoogleInBandRPCError inspects an HTTP response payload for an object
// ({"error":{...}}), response-wrapped ({"response":{"error":{...}}}), or
// array-wrapped ([{"error":{...}}] or [{"candidates":[]},{"error":{...}}])
// Google RPC error envelope.
func ParseGoogleInBandRPCError(body []byte) (GoogleInBandRPCError, bool) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || !ojson.ValidBytes(trimmed) {
		return GoogleInBandRPCError{}, false
	}
	top := ojson.ParseBytes(trimmed)
	info := SummarizeGoogleRPCErrorInfo(trimmed)
	switch {
	case top.IsObject():
		return parseGoogleInBandRPCErrorObject(top, info, true)
	case top.IsArray():
		var (
			matched   GoogleInBandRPCError
			okMatched bool
			hasObject bool
		)
		top.ForEach(func(_, item ojson.Result) bool {
			if !item.IsObject() {
				return true
			}
			hasObject = true
			if parsed, okParsed := parseGoogleInBandRPCErrorObject(item, info, false); okParsed {
				matched = parsed
				okMatched = true
				return false
			}
			return true
		})
		if okMatched {
			return matched, true
		}
		if hasObject && info.StrictDenialReason != "" {
			return GoogleInBandRPCError{
				HasUntypedDenial:   info.HasUntypedDenial,
				PolicyApprovalID:   info.PolicyApprovalID,
				HasErrorInfo:       info.HasErrorInfo,
				HasStrictDenial:    true,
				StrictDenialReason: info.StrictDenialReason,
				ErrorInfoReasons:   info.Reasons,
			}, true
		}
		return GoogleInBandRPCError{}, false
	default:
		return GoogleInBandRPCError{}, false
	}
}

// HasNonEmptyGoogleRPCErrorFields reports whether a JSON error object contains
// at least one non-null, non-empty field (ignoring proto3 OK code=0) so in-band
// error envelopes with only non-string or nested fields are still detected as
// upstream failures without serializing their contents into public summaries.
func HasNonEmptyGoogleRPCErrorFields(errNode ojson.Result) bool {
	hasField := false
	errNode.ForEach(func(k, v ojson.Result) bool {
		if !v.Exists() || v.Type == ojson.Null {
			return true
		}
		if k.Str == "code" {
			if n, okNum := ParseExactJSONInt64(v); okNum && n == 0 {
				return true
			}
		}
		switch v.Type {
		case ojson.String:
			if strings.TrimSpace(v.Str) != "" {
				hasField = true
				return false
			}
		case ojson.Number:
			if strings.TrimSpace(v.Raw) != "" {
				hasField = true
				return false
			}
		case ojson.True, ojson.False:
			hasField = true
			return false
		case ojson.JSON:
			if v.IsArray() {
				if len(v.Array()) > 0 {
					hasField = true
					return false
				}
			} else if v.IsObject() {
				hasField = true
				return false
			}
		}
		return true
	})
	return hasField
}

// MapGoogleRPCErrorToHTTPCode preserves explicit HTTP 4xx/5xx error codes and
// maps standard Google canonical RPC codes (1-16) and status names to HTTP status codes.
// Only when neither yields a mapped HTTP code and isScopeInsufficient is true does it
// fall back to 403 Forbidden instead of 502 Bad Gateway.
func MapGoogleRPCErrorToHTTPCode(rpcCode int, rpcStatus string, isScopeInsufficient bool) int {
	if rpcCode >= http.StatusBadRequest && rpcCode <= 599 {
		return rpcCode
	}
	switch rpcCode {
	case 1:
		return 499
	case 2:
		return http.StatusInternalServerError
	case 3:
		return http.StatusBadRequest
	case 4:
		return http.StatusGatewayTimeout
	case 5:
		return http.StatusNotFound
	case 6:
		return http.StatusConflict
	case 7:
		return http.StatusForbidden
	case 8:
		return http.StatusTooManyRequests
	case 9:
		return http.StatusBadRequest
	case 10:
		return http.StatusConflict
	case 11:
		return http.StatusBadRequest
	case 12:
		return http.StatusNotImplemented
	case 13:
		return http.StatusInternalServerError
	case 14:
		return http.StatusServiceUnavailable
	case 15:
		return http.StatusInternalServerError
	case 16:
		return http.StatusUnauthorized
	}
	switch strings.ToUpper(strings.TrimSpace(rpcStatus)) {
	case "CANCELLED":
		return 499
	case "UNKNOWN":
		return http.StatusInternalServerError
	case "INVALID_ARGUMENT":
		return http.StatusBadRequest
	case "DEADLINE_EXCEEDED":
		return http.StatusGatewayTimeout
	case "NOT_FOUND":
		return http.StatusNotFound
	case "ALREADY_EXISTS":
		return http.StatusConflict
	case "PERMISSION_DENIED":
		return http.StatusForbidden
	case "RESOURCE_EXHAUSTED":
		return http.StatusTooManyRequests
	case "FAILED_PRECONDITION":
		return http.StatusBadRequest
	case "ABORTED":
		return http.StatusConflict
	case "OUT_OF_RANGE":
		return http.StatusBadRequest
	case "UNIMPLEMENTED":
		return http.StatusNotImplemented
	case "INTERNAL":
		return http.StatusInternalServerError
	case "UNAVAILABLE":
		return http.StatusServiceUnavailable
	case "DATA_LOSS":
		return http.StatusInternalServerError
	case "UNAUTHENTICATED":
		return http.StatusUnauthorized
	default:
		if isScopeInsufficient {
			return http.StatusForbidden
		}
		return http.StatusBadGateway
	}
}

// AICodeGoogAPIClientHeader returns the Go runtime X-Goog-Api-Client header value
// used by AICode v1alpha control-plane calls.
func AICodeGoogAPIClientHeader() string {
	ver := strings.TrimPrefix(strings.TrimSpace(runtime.Version()), "go")
	if ver == "" {
		return "gl-go/unknown"
	}
	return "gl-go/" + ver
}

// NewAntigravityAuth creates a new Antigravity auth service.
func NewAntigravityAuth(cfg *config.Config, httpClient *http.Client) *AntigravityAuth {
	if cfg == nil {
		cfg = &config.Config{}
	}
	if httpClient != nil {
		return &AntigravityAuth{httpClient: httpClient, platform: cfg.Antigravity.UserAgentPlatform}
	}
	return &AntigravityAuth{
		httpClient: newAntigravityAuthHTTPClient(cfg), platform: cfg.Antigravity.UserAgentPlatform,
	}
}

// newAntigravityAuthHTTPClient returns an isolated HTTP/1.1 no-ALPN client for
// OAuth login and onboarding requests, matching native Antigravity Hub 2.35.2.
func newAntigravityAuthHTTPClient(cfg *config.Config) *http.Client {
	client := util.SetProxy(&cfg.SDKConfig, &http.Client{})
	if client == nil {
		client = &http.Client{}
	}
	var base *http.Transport
	switch transport := client.Transport.(type) {
	case nil:
		if defaultTransport, okDefault := http.DefaultTransport.(*http.Transport); okDefault && defaultTransport != nil {
			base = defaultTransport
		} else if http.DefaultTransport != nil {
			return client
		}
	case *http.Transport:
		base = transport
	default:
		return client
	}
	var owned *http.Transport
	if base != nil {
		owned = base.Clone()
	} else {
		owned = &http.Transport{}
	}
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	owned.Protocols = &protocols
	owned.ForceAttemptHTTP2 = false
	owned.TLSNextProto = make(map[string]func(authority string, c *tls.Conn) http.RoundTripper)
	if owned.TLSClientConfig != nil {
		owned.TLSClientConfig = owned.TLSClientConfig.Clone()
	} else {
		owned.TLSClientConfig = &tls.Config{}
	}
	owned.TLSClientConfig.NextProtos = nil
	owned.MaxIdleConnsPerHost = -1
	client.Transport = owned
	return client
}

func (o *AntigravityAuth) shortUserAgent() string {
	return misc.AntigravityUserAgentForPlatform(o.platform)
}

func (o *AntigravityAuth) onboardUserAgent() string {
	return misc.AntigravityOnboardUserUserAgent(o.shortUserAgent())
}

func extractCloudaicompanionProject(data map[string]any) string {
	if data == nil {
		return ""
	}
	for _, key := range []string{"cloudaicompanionProject", "cloudaicompanion_project", "projectId", "project"} {
		switch value := data[key].(type) {
		case string:
			if id := NormalizeQuotaProjectID(value); id != "" {
				return id
			}
		case map[string]any:
			if rawID, ok := value["id"].(string); ok {
				if id := NormalizeQuotaProjectID(rawID); id != "" {
					return id
				}
			}
		}
	}
	return ""
}

func defaultAntigravityTierID(loadResp map[string]any) string {
	if tiers, okTiers := loadResp["allowedTiers"].([]any); okTiers {
		for _, rawTier := range tiers {
			tier, okTier := rawTier.(map[string]any)
			if !okTier {
				continue
			}
			if isDefault, okDefault := tier["isDefault"].(bool); !okDefault || !isDefault {
				continue
			}
			if id, okID := tier["id"].(string); okID {
				if trimmed := strings.TrimSpace(id); trimmed != "" {
					return trimmed
				}
			}
		}
	}
	if currentTier, okTier := loadResp["currentTier"].(map[string]any); okTier {
		if id, okID := currentTier["id"].(string); okID {
			if trimmed := strings.TrimSpace(id); trimmed != "" {
				return trimmed
			}
		}
	}
	return "free-tier"
}

// PKCECodes holds a PKCE code verifier and its S256 challenge.
type PKCECodes struct {
	CodeVerifier  string
	CodeChallenge string
}

// GeneratePKCECodes generates a cryptographically random RFC 7636 PKCE verifier
// and its base64url-encoded SHA-256 challenge.
func GeneratePKCECodes() (*PKCECodes, error) {
	raw := make([]byte, 96)
	if _, errRand := rand.Read(raw); errRand != nil {
		return nil, fmt.Errorf("antigravity pkce: generate random bytes: %w", errRand)
	}
	verifier := base64.RawURLEncoding.EncodeToString(raw)
	digest := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(digest[:])
	return &PKCECodes{
		CodeVerifier:  verifier,
		CodeChallenge: challenge,
	}, nil
}

// BuildAuthURL generates the OAuth authorization URL without PKCE parameters.
func (o *AntigravityAuth) BuildAuthURL(state, redirectURI string) string {
	return o.BuildAuthURLWithPKCE(state, redirectURI, "")
}

// BuildAuthURLWithPKCE generates the OAuth authorization URL. When codeChallenge
// is non-empty, it attaches PKCE S256 parameters (code_challenge and code_challenge_method=S256).
func (o *AntigravityAuth) BuildAuthURLWithPKCE(state, redirectURI, codeChallenge string) string {
	if strings.TrimSpace(redirectURI) == "" {
		redirectURI = fmt.Sprintf("http://localhost:%d/oauth-callback", CallbackPort)
	}
	return buildAntigravityAuthURL(ClientID, strings.Join(Scopes, " "), state, redirectURI, codeChallenge)
}

// BuildUnifiedAuthURLWithPKCE generates the Unified OAuth authorization URL using
// UnifiedClientID, FlexibleAPIScope, PKCE S256, and the default loopback callback URI
// when redirectURI is empty.
func (o *AntigravityAuth) BuildUnifiedAuthURLWithPKCE(state, redirectURI, codeChallenge string) string {
	if strings.TrimSpace(redirectURI) == "" {
		redirectURI = fmt.Sprintf("http://localhost:%d/oauth-callback", CallbackPort)
	}
	return buildAntigravityAuthURL(UnifiedClientID, FlexibleAPIScope, state, redirectURI, codeChallenge)
}

func buildAntigravityAuthURL(clientID, scope, state, redirectURI, codeChallenge string) string {
	params := url.Values{}
	params.Set("access_type", "offline")
	params.Set("client_id", clientID)
	params.Set("prompt", "consent")
	params.Set("redirect_uri", redirectURI)
	params.Set("response_type", "code")
	params.Set("scope", scope)
	params.Set("state", state)
	if trimmedChallenge := strings.TrimSpace(codeChallenge); trimmedChallenge != "" {
		params.Set("code_challenge", trimmedChallenge)
		params.Set("code_challenge_method", "S256")
	}
	return AuthEndpoint + "?" + params.Encode()
}

// ExchangeCodeForTokens exchanges an authorization code for access and refresh tokens.
func (o *AntigravityAuth) ExchangeCodeForTokens(ctx context.Context, code, redirectURI string) (*TokenResponse, error) {
	return o.ExchangeCodeForTokensWithPKCE(ctx, code, redirectURI, "")
}

// ExchangeCodeForTokensWithPKCE exchanges an authorization code for access and refresh tokens,
// attaching code_verifier when non-empty.
func (o *AntigravityAuth) ExchangeCodeForTokensWithPKCE(ctx context.Context, code, redirectURI, codeVerifier string) (*TokenResponse, error) {
	token, err := o.exchangeCodeForTokensWithClient(ctx, ClientID, ClientSecret, code, redirectURI, codeVerifier)
	if err != nil {
		return nil, err
	}
	o.SetAccountTrack("")
	return token, nil
}

// ExchangeUnifiedCodeForTokensWithPKCE exchanges an authorization code using UnifiedClientID
// and UnifiedClientSecret. If the initial token response omits or only carries narrow scopes
// (for example flexible-api or openid/email), it automatically performs a broad refresh so
// the returned access token carries the full Antigravity scope set required for discovery.
func (o *AntigravityAuth) ExchangeUnifiedCodeForTokensWithPKCE(ctx context.Context, code, redirectURI, codeVerifier string) (*TokenResponse, error) {
	if strings.TrimSpace(redirectURI) == "" {
		redirectURI = fmt.Sprintf("http://localhost:%d/oauth-callback", CallbackPort)
	}
	token, errExchange := o.exchangeCodeForTokensWithClient(ctx, UnifiedClientID, UnifiedClientSecret, code, redirectURI, codeVerifier)
	if errExchange != nil {
		return nil, errExchange
	}
	if token == nil {
		return nil, nil
	}
	token.OAuthClient = OAuthClientUnified
	if refreshToken := strings.TrimSpace(token.RefreshToken); refreshToken != "" &&
		!HasRequiredAntigravityScopes(token.Scope) {
		requestedScope := strings.Join(Scopes, " ")
		refreshed, errRefresh := o.refreshUnifiedTokenWithScope(ctx, refreshToken, requestedScope)
		if errRefresh != nil {
			var httpErr *HTTPStatusError
			if errors.As(errRefresh, &httpErr) && IsUnifiedOAuthScopeRefusal(httpErr.StatusCodeValue, httpErr.Body) {
				log.Warnf("antigravity unified token refresh: consumer scopes refused (status=%d), retrying with business scopes without auth/aicode", httpErr.StatusCodeValue)
				requestedScope = strings.Join(UnifiedBusinessScopes, " ")
				refreshed, errRefresh = o.refreshUnifiedTokenWithScope(ctx, refreshToken, requestedScope)
			}
			if errRefresh != nil {
				return nil, errRefresh
			}
		}
		if refreshed == nil || strings.TrimSpace(refreshed.AccessToken) == "" {
			return nil, fmt.Errorf("antigravity unified token refresh: returned empty access token")
		}
		token.AccessToken = refreshed.AccessToken
		if strings.TrimSpace(refreshed.RefreshToken) != "" {
			token.RefreshToken = refreshed.RefreshToken
		}
		if refreshed.ExpiresIn > 0 {
			token.ExpiresIn = refreshed.ExpiresIn
		}
		if strings.TrimSpace(refreshed.TokenType) != "" {
			token.TokenType = refreshed.TokenType
		}
		// Per RFC 6749 section 5.1 and agy CLI refreshNamingScopes semantics:
		// when an explicit scope list was requested and accepted with HTTP 200,
		// an omitted response scope equals the requested scope set.
		if grantedScope := strings.TrimSpace(refreshed.Scope); grantedScope != "" {
			token.Scope = grantedScope
		} else {
			token.Scope = requestedScope
		}
		if !HasRequiredAntigravityScopes(token.Scope) {
			log.Warnf("antigravity unified token refresh: response did not return full required scopes (scope=%q)", token.Scope)
		}
	}
	o.SetAccountTrack(AccountTrackConsumer)
	return token, nil
}

func (o *AntigravityAuth) exchangeCodeForTokensWithClient(ctx context.Context, clientID, clientSecret, code, redirectURI, codeVerifier string) (*TokenResponse, error) {
	data := url.Values{}
	data.Set("code", code)
	data.Set("client_id", clientID)
	data.Set("client_secret", clientSecret)
	data.Set("redirect_uri", redirectURI)
	data.Set("grant_type", "authorization_code")
	if trimmedVerifier := strings.TrimSpace(codeVerifier); trimmedVerifier != "" {
		data.Set("code_verifier", trimmedVerifier)
	}
	return o.postOAuthTokenForm(ctx, data, "antigravity token exchange")
}

func (o *AntigravityAuth) refreshUnifiedTokenWithScope(ctx context.Context, refreshToken, scope string) (*TokenResponse, error) {
	data := url.Values{}
	data.Set("grant_type", "refresh_token")
	data.Set("refresh_token", refreshToken)
	data.Set("client_id", UnifiedClientID)
	data.Set("client_secret", UnifiedClientSecret)
	if trimmedScope := strings.TrimSpace(scope); trimmedScope != "" {
		data.Set("scope", trimmedScope)
	}
	return o.postOAuthTokenForm(ctx, data, "antigravity unified token refresh")
}

func (o *AntigravityAuth) postOAuthTokenForm(ctx context.Context, data url.Values, opName string) (*TokenResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, TokenEndpoint, strings.NewReader(data.Encode()))
	if err != nil {
		return nil, fmt.Errorf("%s: create request: %w", opName, err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, errDo := noRedirectHTTPClient(o.httpClient).Do(req)
	if errDo != nil {
		return nil, fmt.Errorf("%s: execute request: %w", opName, errDo)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("%s: close body error: %v", opName, errClose)
		}
	}()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		bodyBytes, errRead := io.ReadAll(io.LimitReader(resp.Body, maxAntigravityAuthErrorMessageBytes+1))
		if errRead != nil {
			return nil, fmt.Errorf("%s: read response: %w", opName, errRead)
		}
		detail := ""
		if len(bodyBytes) > maxAntigravityAuthErrorMessageBytes {
			detail = "truncated response body"
		} else {
			detail = FormatOAuthErrorBody(bodyBytes)
		}
		msg := fmt.Sprintf("%s: request failed: status %d", opName, resp.StatusCode)
		if detail != "" {
			msg = fmt.Sprintf("%s: request failed: status %d: %s", opName, resp.StatusCode, detail)
		}
		var errBody []byte
		if len(bodyBytes) <= maxAntigravityAuthErrorMessageBytes {
			errBody = append([]byte(nil), bodyBytes...)
		}
		return nil, &HTTPStatusError{StatusCodeValue: resp.StatusCode, Message: msg, RetryAfterValue: retryAfterFromHeaders(resp.Header), Body: errBody}
	}

	body, errRead := readBoundedResponseBody(resp.Body, maxAntigravityAuthResponseBytes)
	if errRead != nil {
		return nil, fmt.Errorf("%s: read response: %w", opName, errRead)
	}
	var token TokenResponse
	if errDecode := json.Unmarshal(body, &token); errDecode != nil {
		return nil, fmt.Errorf("%s: invalid token response", opName)
	}
	return &token, nil
}

// FetchUserInfo retrieves the account email without returning raw profile data.
func (o *AntigravityAuth) FetchUserInfo(ctx context.Context, accessToken string) (string, error) {
	info, errInfo := o.fetchUserInfo(ctx, accessToken, true)
	return info.Email, errInfo
}

// FetchLoginIdentity retrieves a stable account subject and a verified email for login.
func (o *AntigravityAuth) FetchLoginIdentity(ctx context.Context, accessToken string) (email, subject string, err error) {
	info, errInfo := o.fetchUserInfo(ctx, accessToken, false)
	if errInfo != nil {
		return "", "", errInfo
	}
	if info.VerifiedEmail == nil || !*info.VerifiedEmail || !validLoginSubject(info.ID) {
		return "", "", fmt.Errorf("antigravity userinfo: response lacks a verified account identity")
	}
	return info.Email, info.ID, nil
}

func (o *AntigravityAuth) fetchUserInfo(ctx context.Context, accessToken string, includeDiagnostic bool) (userInfo, error) {
	accessToken = strings.TrimSpace(accessToken)
	if accessToken == "" {
		return userInfo{}, fmt.Errorf("antigravity userinfo: missing access token")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, UserInfoEndpoint, nil)
	if err != nil {
		return userInfo{}, fmt.Errorf("antigravity userinfo: create request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("User-Agent", o.shortUserAgent())

	resp, errDo := noRedirectHTTPClient(o.httpClient).Do(req)
	if errDo != nil {
		return userInfo{}, fmt.Errorf("antigravity userinfo: execute request: %w", errDo)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("antigravity userinfo: close body error: %v", errClose)
		}
	}()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		msg := fmt.Sprintf("antigravity userinfo: request failed: status %d", resp.StatusCode)
		if includeDiagnostic {
			body, errRead := io.ReadAll(io.LimitReader(resp.Body, maxAntigravityAuthErrorMessageBytes+1))
			if errRead != nil {
				return userInfo{}, fmt.Errorf("antigravity userinfo: read response: %w", errRead)
			}
			if len(body) > maxAntigravityAuthErrorMessageBytes {
				msg += ": truncated response body"
			} else if detail := FormatOAuthErrorBody(body); detail != "" {
				msg += ": " + detail
			}
		}
		return userInfo{}, &HTTPStatusError{
			StatusCodeValue: resp.StatusCode,
			Message:         msg,
			RetryAfterValue: retryAfterFromHeaders(resp.Header),
		}
	}
	body, errRead := readBoundedResponseBody(resp.Body, maxAntigravityAuthResponseBytes)
	if errRead != nil {
		return userInfo{}, fmt.Errorf("antigravity userinfo: read response: %w", errRead)
	}
	var info userInfo
	if errDecode := json.Unmarshal(body, &info); errDecode != nil {
		return userInfo{}, fmt.Errorf("antigravity userinfo: invalid response")
	}
	info.Email = NormalizeCredentialEmail(info.Email)
	if info.Email == "" {
		return userInfo{}, fmt.Errorf("antigravity userinfo: missing or invalid email")
	}
	return info, nil
}

// retryAfterFromHeaders uses the current clock for an HTTP-date retry hint.
func retryAfterFromHeaders(header http.Header) *time.Duration {
	return ParseRetryAfterHeaders(header, time.Now())
}

// ParseRetryAfterHeaders prefers a valid Retry-After-Ms value over the standard
// delta-seconds or HTTP-date value. Zero is a valid explicit delay.
func ParseRetryAfterHeaders(header http.Header, now time.Time) *time.Duration {
	for _, hint := range []struct {
		name string
		unit time.Duration
	}{{"Retry-After-Ms", time.Millisecond}, {"Retry-After", time.Second}} {
		raw := strings.TrimSpace(header.Get(hint.name))
		if n, errParse := strconv.ParseInt(raw, 10, 64); errParse == nil && n >= 0 && n <= math.MaxInt64/int64(hint.unit) {
			return new(time.Duration(n) * hint.unit)
		}
	}
	if when, errParse := http.ParseTime(strings.TrimSpace(header.Get("Retry-After"))); errParse == nil && when.After(now) {
		return new(when.Sub(now))
	}
	return nil
}

// FetchProjectID retrieves the project ID for the authenticated user via loadCodeAssist,
// performing Hub 2.36.0's 2-pass paidTier resolution (0x142da77a0) when pass 1 returns a
// cloudaicompanionProject without paidTier.
func (o *AntigravityAuth) FetchProjectID(ctx context.Context, accessToken string) (string, error) {
	projectID, _, errFetch := o.FetchProjectIDWithTier(ctx, accessToken)
	return projectID, errFetch
}

// FetchProjectIDWithTier retrieves both the project ID and resolved paidTier.id
// (when present) for the authenticated user via loadCodeAssist without storing
// per-account paidTier state on the shared AntigravityAuth instance.
func (o *AntigravityAuth) FetchProjectIDWithTier(ctx context.Context, accessToken string) (string, string, error) {
	result, errFetch := o.fetchProject(ctx, accessToken, false)
	return result.ID, result.PaidTier, errFetch
}

// LoginProject contains only project and eligibility metadata returned by Google.
type LoginProject struct {
	ID                     string
	PaidTier               string
	CurrentTier            string
	CurrentTierUpgradeType string
	PaidTierUpgradeType    string
	Region                 string
	// AuthMode is the auth_mode chosen for the login; empty keeps the stored value.
	AuthMode string
	// LicenseLocation is the location of the verified enterprise licence.
	LicenseLocation string
}

// FetchLoginProject validates the project and eligibility before persisting a new login.
func (o *AntigravityAuth) FetchLoginProject(ctx context.Context, accessToken string) (LoginProject, error) {
	return o.fetchProject(ctx, accessToken, true)
}

func (o *AntigravityAuth) fetchProject(ctx context.Context, accessToken string, login bool) (LoginProject, error) {
	loadResp, errLoad := o.doLoadCodeAssist(ctx, accessToken, "")
	if errLoad != nil {
		return LoginProject{}, errLoad
	}
	project := LoginProject{ID: extractCloudaicompanionProject(loadResp)}
	tierID := defaultAntigravityTierID(loadResp)
	if login {
		tierID = loginTierID(loadResp)
		if errValidate := validateLoginEligibility(loadResp, tierID); errValidate != nil {
			return LoginProject{}, errValidate
		}
		if project.ID != "" && !ValidLoginProjectID(project.ID) {
			return LoginProject{}, ErrProjectIDNotFound
		}
	}
	discoveredEndpoint, paidTierID := o.applyLoadCodeAssistMetadata(loadResp)
	project.PaidTier = paidTierID
	if login {
		project.PaidTier = extractLoginTier(loadResp, "paidTier", "paid_tier")
	}
	project.CurrentTier = extractLoginTier(loadResp, "currentTier", "current_tier")
	project.CurrentTierUpgradeType = loginUpgradeType(loadResp, "currentTier", "current_tier")
	project.PaidTierUpgradeType = loginUpgradeType(loadResp, "paidTier", "paid_tier")
	project.Region = loginRegion(loadResp)

	if project.ID == "" {
		if login && tierID == "" {
			return LoginProject{}, fmt.Errorf("antigravity: no eligible onboarding tier returned")
		}
		var errOnboard error
		project.ID, errOnboard = o.onboardUserWithEndpoint(ctx, accessToken, tierID, discoveredEndpoint)
		if errOnboard != nil {
			return LoginProject{}, errOnboard
		}
		if project.ID == "" || (login && !ValidLoginProjectID(project.ID)) {
			return LoginProject{}, ErrProjectIDNotFound
		}
		return project, nil
	}

	// Ask the API for paid-tier metadata bound to the discovered project.
	if project.PaidTier == "" {
		secondResp, errSecond := o.doLoadCodeAssist(ctx, accessToken, project.ID)
		if errSecond != nil {
			if login || (ctx != nil && ctx.Err() != nil) {
				return LoginProject{}, errSecond
			}
			var httpErr *HTTPStatusError
			if errors.As(errSecond, &httpErr) &&
				(httpErr.StatusCode() == http.StatusUnauthorized || httpErr.StatusCode() == http.StatusForbidden) {
				return LoginProject{}, errSecond
			}
			log.Warnf("antigravity loadCodeAssist: second-pass paidTier lookup failed: %v", errSecond)
		} else {
			secondProject := extractCloudaicompanionProject(secondResp)
			if login {
				secondTier := loginTierID(secondResp)
				if secondTier == "" {
					secondTier = tierID
				}
				if secondTier != tierID {
					if errValidate := validateLoginEligibility(loadResp, secondTier); errValidate != nil {
						return LoginProject{}, errValidate
					}
				}
				if errValidate := validateLoginEligibility(secondResp, secondTier); errValidate != nil {
					return LoginProject{}, errValidate
				}
				if secondProject != "" && secondProject != project.ID {
					return LoginProject{}, fmt.Errorf("antigravity: project discovery returned inconsistent projects")
				}
			}
			_, project.PaidTier = o.applyLoadCodeAssistMetadata(secondResp)
			if login {
				project.PaidTier = extractLoginTier(secondResp, "paidTier", "paid_tier")
			}
			if secondProject != "" {
				project.ID = secondProject
			}
			if current := extractLoginTier(secondResp, "currentTier", "current_tier"); current != "" {
				project.CurrentTier = current
			}
			if current := loginUpgradeType(secondResp, "currentTier", "current_tier"); current != "" {
				project.CurrentTierUpgradeType = current
			}
			if paid := loginUpgradeType(secondResp, "paidTier", "paid_tier"); paid != "" {
				project.PaidTierUpgradeType = paid
			}
			if region := loginRegion(secondResp); region != "" {
				project.Region = region
			}
		}
	}
	return project, nil
}

func (o *AntigravityAuth) applyLoadCodeAssistMetadata(loadResp map[string]any) (string, string) {
	discoveredEndpoint := ""
	for _, key := range []string{"endpointUrl", "endpoint_url"} {
		if rawEndpoint, okEP := loadResp[key].(string); okEP {
			if normalized, okValid := ValidateAntigravityDynamicEndpointURL(rawEndpoint); okValid {
				discoveredEndpoint = normalized
				o.UpdateEndpointURL(normalized)
				break
			}
		}
	}
	return discoveredEndpoint, extractAntigravityPaidTierID(loadResp)
}

func extractAntigravityPaidTierID(loadResp map[string]any) string {
	if loadResp == nil {
		return ""
	}
	for _, key := range []string{"paidTier", "paid_tier"} {
		if tierMap, ok := loadResp[key].(map[string]any); ok {
			if id, okID := tierMap["id"].(string); okID {
				if trimmed := strings.TrimSpace(id); trimmed != "" {
					return trimmed
				}
			}
		}
	}
	return ""
}

func (o *AntigravityAuth) doLoadCodeAssist(ctx context.Context, accessToken, cloudaicompanionProject string) (map[string]any, error) {
	// Keep initial project discovery independent of any dynamically selected endpoint.
	req, errReq := (CloudCodeProbeRequest{
		AccessToken: accessToken, UserAgent: o.shortUserAgent(), ProjectID: cloudaicompanionProject, AccountTrack: o.AccountTrack(),
	}).NewRequest(ctx, LoadCodeAssistPath, "")
	if errReq != nil {
		return nil, fmt.Errorf("create request: %w", errReq)
	}

	resp, errDo := noRedirectHTTPClient(o.httpClient).Do(req)
	if errDo != nil {
		return nil, fmt.Errorf("execute request: %w", errDo)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("antigravity loadCodeAssist: close body error: %v", errClose)
		}
	}()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		bodyBytes, errRead := io.ReadAll(io.LimitReader(resp.Body, maxAntigravityAuthErrorBodyBytes))
		if errRead != nil {
			return nil, fmt.Errorf("read response: %w", errRead)
		}
		responseErr := truncateUTF8Bytes(strings.TrimSpace(util.RedactCredentialSecrets(string(bodyBytes))), maxAntigravityAuthErrorMessageBytes)
		return nil, &HTTPStatusError{
			StatusCodeValue: resp.StatusCode,
			Message:         fmt.Sprintf("request failed with status %d: %s", resp.StatusCode, responseErr),
			RetryAfterValue: retryAfterFromHeaders(resp.Header),
			Body:            append([]byte(nil), bodyBytes...),
		}
	}

	bodyBytes, errRead := readBoundedResponseBody(resp.Body, maxAntigravityAuthResponseBytes)
	if errRead != nil {
		return nil, fmt.Errorf("read response: %w", errRead)
	}
	if rpcErr, hasErr := ParseGoogleInBandRPCError(bodyBytes); hasErr {
		return nil, &HTTPStatusError{
			StatusCodeValue: MapGoogleRPCErrorToHTTPCode(rpcErr.Code, rpcErr.Status, rpcErr.IsScopeInsufficient),
			Message:         fmt.Sprintf("antigravity loadCodeAssist: in-band RPC error (%s)", rpcErr.Summary()),
			RetryAfterValue: retryAfterFromHeaders(resp.Header),
			Body:            append([]byte(nil), bodyBytes...),
		}
	}

	var loadResp map[string]any
	if errDecode := json.Unmarshal(bodyBytes, &loadResp); errDecode != nil {
		return nil, fmt.Errorf("decode response: %w", errDecode)
	}
	return loadResp, nil
}

// ClaimAICodeBankedQuotaReset invokes POST /v1alpha:claimBankedQuotaReset against
// the AICode endpoint to redeem a banked quota reset, using the authMode configured
// on o (if any) when evaluating X-Goog-User-Project omission rules.
func (o *AntigravityAuth) ClaimAICodeBankedQuotaReset(ctx context.Context, accessToken, baseURL, quotaProject, resetID, requestID string) ([]byte, error) {
	return o.ClaimAICodeBankedQuotaResetWithAuthMode(ctx, accessToken, baseURL, quotaProject, o.AuthMode(), resetID, requestID)
}

// ClaimAICodeBankedQuotaResetWithAuthMode invokes POST /v1alpha:claimBankedQuotaReset
// against the AICode endpoint using an explicit authMode for X-Goog-User-Project
// header omission rules.
func (o *AntigravityAuth) ClaimAICodeBankedQuotaResetWithAuthMode(ctx context.Context, accessToken, baseURL, quotaProject, authMode, resetID, requestID string) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	token := strings.TrimSpace(accessToken)
	if token == "" {
		return nil, fmt.Errorf("antigravity aicode claimBankedQuotaReset: missing access token")
	}
	trimmedResetID := strings.TrimSpace(resetID)
	if trimmedResetID == "" {
		return nil, fmt.Errorf("antigravity aicode claimBankedQuotaReset: missing reset id")
	}
	endpointBase := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if endpointBase == "" {
		endpointBase = AICodeAPIEndpoint
	}
	doc := ojson.NewDocString("{}")
	_ = doc.Set("resetId", trimmedResetID)
	if trimmedReqID := strings.TrimSpace(requestID); trimmedReqID != "" {
		_ = doc.Set("requestId", trimmedReqID)
	}

	endpointURL := endpointBase + AICodeClaimBankedQuotaResetPath
	req, errReq := http.NewRequestWithContext(ctx, http.MethodPost, endpointURL, strings.NewReader(doc.String()))
	if errReq != nil {
		return nil, fmt.Errorf("antigravity aicode claimBankedQuotaReset: create request: %w", errReq)
	}
	userAgent := misc.AntigravityRequestUserAgent("")
	if o != nil {
		userAgent = o.shortUserAgent()
	}
	effectiveAuthMode := strings.TrimSpace(authMode)
	if effectiveAuthMode == "" && o != nil {
		effectiveAuthMode = o.AuthMode()
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("X-Goog-Api-Client", AICodeGoogAPIClientHeader())
	if bareProject := NormalizeQuotaProjectID(quotaProject); bareProject != "" && !ShouldOmitAntigravityUserProjectHeader(effectiveAuthMode, endpointURL) {
		req.Header.Set("X-Goog-User-Project", bareProject)
	}

	var client *http.Client
	if o != nil {
		client = o.httpClient
	}
	if client == nil {
		client = newAntigravityAuthHTTPClient(&config.Config{})
		if tr, okTr := client.Transport.(*http.Transport); okTr && tr != nil {
			defer tr.CloseIdleConnections()
		}
	}

	resp, errDo := noRedirectHTTPClient(client).Do(req)
	if errDo != nil {
		return nil, fmt.Errorf("antigravity aicode claimBankedQuotaReset: execute request: %w", errDo)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("antigravity aicode claimBankedQuotaReset: close body error: %v", errClose)
		}
	}()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		bodyBytes, errRead := io.ReadAll(io.LimitReader(resp.Body, maxAntigravityAuthErrorBodyBytes))
		if errRead != nil {
			return nil, fmt.Errorf("antigravity aicode claimBankedQuotaReset: read response: %w", errRead)
		}
		responseErr := truncateUTF8Bytes(strings.TrimSpace(util.RedactCredentialSecrets(string(bodyBytes))), maxAntigravityAuthErrorMessageBytes)
		return nil, &HTTPStatusError{
			StatusCodeValue: resp.StatusCode,
			Message:         fmt.Sprintf("antigravity aicode claimBankedQuotaReset: request failed with status %d: %s", resp.StatusCode, responseErr),
			RetryAfterValue: retryAfterFromHeaders(resp.Header),
			Body:            append([]byte(nil), bodyBytes...),
		}
	}
	bodyBytes, errRead := readBoundedResponseBody(resp.Body, maxAntigravityAuthResponseBytes)
	if errRead != nil {
		return nil, fmt.Errorf("antigravity aicode claimBankedQuotaReset: read response: %w", errRead)
	}
	if rpcErr, hasErr := ParseGoogleInBandRPCError(bodyBytes); hasErr {
		return nil, &HTTPStatusError{
			StatusCodeValue: MapGoogleRPCErrorToHTTPCode(rpcErr.Code, rpcErr.Status, rpcErr.IsScopeInsufficient),
			Message:         fmt.Sprintf("antigravity aicode claimBankedQuotaReset: in-band RPC error (%s)", rpcErr.Summary()),
			RetryAfterValue: retryAfterFromHeaders(resp.Header),
			Body:            append([]byte(nil), bodyBytes...),
		}
	}
	return bodyBytes, nil
}

// ClaimBankedQuotaReset invokes POST /v1internal:claimBankedQuotaReset to redeem a banked quota reset.
func (o *AntigravityAuth) ClaimBankedQuotaReset(ctx context.Context, accessToken, baseURL, project, resetID, requestID string) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if o == nil || o.httpClient == nil {
		return nil, fmt.Errorf("antigravity claimBankedQuotaReset: missing HTTP client")
	}
	accessToken = strings.TrimSpace(accessToken)
	if accessToken == "" || strings.TrimSpace(resetID) == "" {
		return nil, fmt.Errorf("antigravity claimBankedQuotaReset: missing access token or reset id")
	}
	endpointBase := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if endpointBase == "" {
		endpointBase = DailyAPIEndpoint
	}
	doc := ojson.NewDocString("{}")
	if trimmed := strings.TrimSpace(project); trimmed != "" {
		_ = doc.Set("project", trimmed)
	}
	if trimmed := strings.TrimSpace(resetID); trimmed != "" {
		_ = doc.Set("resetId", trimmed)
	}
	if trimmed := strings.TrimSpace(requestID); trimmed != "" {
		_ = doc.Set("requestId", trimmed)
	}

	endpointURL := fmt.Sprintf("%s/%s:claimBankedQuotaReset", endpointBase, APIVersion)
	req, errReq := http.NewRequestWithContext(ctx, http.MethodPost, endpointURL, strings.NewReader(doc.String()))
	if errReq != nil {
		return nil, fmt.Errorf("create request: %w", errReq)
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", o.shortUserAgent())
	antigravityhttp.ApplyAccountTrack(req, o.AccountTrack())

	resp, errDo := noRedirectHTTPClient(o.httpClient).Do(req)
	if errDo != nil {
		return nil, fmt.Errorf("execute request: %w", errDo)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("antigravity claimBankedQuotaReset: close body error: %v", errClose)
		}
	}()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		bodyBytes, errRead := io.ReadAll(io.LimitReader(resp.Body, maxAntigravityAuthErrorBodyBytes))
		if errRead != nil {
			return nil, fmt.Errorf("read response: %w", errRead)
		}
		responseErr := truncateUTF8Bytes(strings.TrimSpace(util.RedactCredentialSecrets(string(bodyBytes))), maxAntigravityAuthErrorMessageBytes)
		return nil, &HTTPStatusError{
			StatusCodeValue: resp.StatusCode,
			Message:         fmt.Sprintf("request failed with status %d: %s", resp.StatusCode, responseErr),
			RetryAfterValue: retryAfterFromHeaders(resp.Header),
			Body:            append([]byte(nil), bodyBytes...),
		}
	}
	bodyBytes, errRead := readBoundedResponseBody(resp.Body, maxAntigravityAuthResponseBytes)
	if errRead != nil {
		return nil, fmt.Errorf("read response: %w", errRead)
	}
	if rpcErr, hasErr := ParseGoogleInBandRPCError(bodyBytes); hasErr {
		return nil, &HTTPStatusError{
			StatusCodeValue: MapGoogleRPCErrorToHTTPCode(rpcErr.Code, rpcErr.Status, rpcErr.IsScopeInsufficient),
			Message:         fmt.Sprintf("antigravity claimBankedQuotaReset: in-band RPC error (%s)", rpcErr.Summary()),
			RetryAfterValue: retryAfterFromHeaders(resp.Header),
			Body:            bodyBytes,
		}
	}
	return bodyBytes, nil
}

// OnboardUser attempts to fetch the project ID via onboardUser by polling for completion
func (o *AntigravityAuth) OnboardUser(ctx context.Context, accessToken, tierID string) (string, error) {
	return o.onboardUserWithEndpoint(ctx, accessToken, tierID, o.EndpointURL())
}

func (o *AntigravityAuth) onboardUserWithEndpoint(ctx context.Context, accessToken, tierID, dynamicEndpoint string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	log.Infof("Antigravity: onboarding user with tier: %s", tierID)
	userAgent := o.onboardUserAgent()
	doc := ojson.NewDocString("{}")
	_ = doc.Set("tierId", tierID)
	_ = doc.Set("metadata.ideType", "ANTIGRAVITY")
	rawBody := doc.String()

	// Apply ONE shared operation deadline across the initial POST and all
	// subsequent LRO GET polls rather than resetting the timeout per request.
	opCtx, cancelOp := context.WithTimeout(ctx, onboardUserOperationTimeout)
	defer cancelOp()

	baseURLs := onboardingBaseURLsForEndpoint(dynamicEndpoint)
	var lastErr error
	for i, baseURL := range baseURLs {
		projectID, fallbackEligible, errOnboard := o.onboardUserAtBaseURL(opCtx, accessToken, baseURL, userAgent, rawBody)
		if errOnboard == nil {
			return projectID, nil
		}
		lastErr = errOnboard
		if !fallbackEligible || i == len(baseURLs)-1 || opCtx.Err() != nil {
			return "", errOnboard
		}
		log.Warnf("antigravity onboardUser: dynamic endpoint %s unsupported (%v); falling back to %s", baseURL, errOnboard, baseURLs[i+1])
	}
	return "", lastErr
}

func (o *AntigravityAuth) onboardUserAtBaseURL(ctx context.Context, accessToken, baseURL, userAgent, rawBody string) (string, bool, error) {
	// Native Hub 2.36.0 OnboardUser (0x142da8be0): POST /v1internal:onboardUser
	// exactly once, then poll GET /v1internal/<op.Name> until done == true.
	endpointURL := fmt.Sprintf("%s/%s:onboardUser", baseURL, APIVersion)
	data, _, fallback, errPost := o.doOnboardOperationRequest(ctx, http.MethodPost, baseURL, endpointURL, accessToken, userAgent, rawBody)
	if errPost != nil {
		return "", fallback, errPost
	}
	if projectID, done, errDone := parseCompletedOnboardOperation(data); done {
		return projectID, false, errDone
	}

	rawOpName, _ := data["name"].(string)
	pollURL, errPollURL := buildOnboardLROPollURL(baseURL, rawOpName)
	if errPollURL != nil {
		return "", false, fmt.Errorf("onboard user did not complete: %w", errPollURL)
	}

	pollInterval, maxPollAttempts := o.onboardPollingConfig()
	for pollAttempt := 1; pollAttempt <= maxPollAttempts; pollAttempt++ {
		if errCtx := ctx.Err(); errCtx != nil {
			return "", false, errCtx
		}
		if pollInterval > 0 {
			timer := time.NewTimer(pollInterval)
			select {
			case <-ctx.Done():
				timer.Stop()
				return "", false, ctx.Err()
			case <-timer.C:
			}
		}
		log.Debugf("antigravity onboardUser: polling LRO %d/%d", pollAttempt, maxPollAttempts)
		pollData, _, _, errPoll := o.doOnboardOperationRequest(ctx, http.MethodGet, baseURL, pollURL, accessToken, userAgent, "")
		if errPoll != nil {
			return "", false, errPoll
		}
		if projectID, done, errDone := parseCompletedOnboardOperation(pollData); done {
			return projectID, false, errDone
		}
	}

	return "", false, fmt.Errorf("onboard user did not complete after %d poll attempts", maxPollAttempts)
}

func isOnboardEndpointUnsupportedStatus(statusCode int) bool {
	return statusCode == http.StatusNotFound ||
		statusCode == http.StatusMethodNotAllowed ||
		statusCode == http.StatusNotImplemented
}

func (o *AntigravityAuth) doOnboardOperationRequest(ctx context.Context, method, baseURL, targetURL, accessToken, userAgent, rawBody string) (map[string]any, []byte, bool, error) {
	var bodyReader io.Reader
	if method == http.MethodPost {
		bodyReader = strings.NewReader(rawBody)
	}
	req, errRequest := http.NewRequestWithContext(ctx, method, targetURL, bodyReader)
	if errRequest != nil {
		return nil, nil, false, fmt.Errorf("create request: %w", errRequest)
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("User-Agent", userAgent)
	antigravityhttp.ApplyAccountTrackForEndpoint(req, o.AccountTrack(), baseURL)

	resp, errDo := noRedirectHTTPClient(o.httpClient).Do(req)
	if errDo != nil {
		// Never fire a duplicate POST to the daily endpoint on ambiguous
		// transport/timeout errors where onboarding may already be in flight.
		return nil, nil, false, fmt.Errorf("execute request: %w", errDo)
	}

	var bodyBytes []byte
	var errRead error
	if resp.StatusCode == http.StatusOK {
		bodyBytes, errRead = readBoundedResponseBody(resp.Body, maxAntigravityAuthResponseBytes)
	} else {
		bodyBytes, errRead = io.ReadAll(io.LimitReader(resp.Body, maxAntigravityAuthErrorBodyBytes))
	}
	if errClose := resp.Body.Close(); errClose != nil {
		log.Errorf("close body error: %v", errClose)
	}
	if errRead != nil {
		return nil, nil, false, fmt.Errorf("read response: %w", errRead)
	}

	if resp.StatusCode != http.StatusOK {
		responseErr := truncateUTF8Bytes(strings.TrimSpace(util.RedactCredentialSecrets(string(bodyBytes))), maxAntigravityAuthErrorMessageBytes)
		fallback := isOnboardEndpointUnsupportedStatus(resp.StatusCode)
		return nil, nil, fallback, &HTTPStatusError{
			StatusCodeValue: resp.StatusCode,
			Message:         fmt.Sprintf("http %d: %s", resp.StatusCode, responseErr),
			RetryAfterValue: retryAfterFromHeaders(resp.Header),
			Body:            append([]byte(nil), bodyBytes...),
		}
	}

	if rpcErr, hasErr := ParseGoogleInBandRPCError(bodyBytes); hasErr {
		mappedCode := MapGoogleRPCErrorToHTTPCode(rpcErr.Code, rpcErr.Status, rpcErr.IsScopeInsufficient)
		// A completed operation must never trigger another onboarding POST.
		done := ojson.GetBytesNoCopy(bodyBytes, "done").Type == ojson.True
		fallback := !done && isOnboardEndpointUnsupportedStatus(mappedCode)
		return nil, nil, fallback, &HTTPStatusError{
			StatusCodeValue: mappedCode,
			Message:         fmt.Sprintf("antigravity onboardUser: in-band RPC error (%s)", rpcErr.Summary()),
			RetryAfterValue: retryAfterFromHeaders(resp.Header),
			Body:            bodyBytes,
		}
	}

	var data map[string]any
	if errDecode := json.Unmarshal(bodyBytes, &data); errDecode != nil {
		return nil, nil, false, fmt.Errorf("decode response: %w", errDecode)
	}
	return data, bodyBytes, false, nil
}

func parseCompletedOnboardOperation(data map[string]any) (string, bool, error) {
	done, okDone := data["done"].(bool)
	if !okDone || !done {
		return "", false, nil
	}
	projectID := ""
	if responseData, okResp := data["response"].(map[string]any); okResp {
		projectID = extractCloudaicompanionProject(responseData)
	}
	if projectID != "" {
		log.Infof("Successfully fetched project_id: %s", util.HideAPIKey(projectID))
		return projectID, true, nil
	}
	return "", true, fmt.Errorf("%w: no project_id in response", ErrProjectIDNotFound)
}

func buildOnboardLROPollURL(baseURL, rawOpName string) (string, error) {
	opName := strings.TrimSpace(rawOpName)
	if opName == "" {
		return "", fmt.Errorf("missing operation name")
	}
	if len(opName) > 512 || strings.Contains(opName, "://") || strings.ContainsAny(opName, "?#\\@%") {
		return "", fmt.Errorf("invalid operation name")
	}
	if strings.IndexFunc(opName, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return "", fmt.Errorf("invalid operation name")
	}
	opName = strings.TrimPrefix(opName, "/")
	const apiPrefix = APIVersion + "/"
	if strings.HasPrefix(opName, apiPrefix) {
		opName = strings.TrimPrefix(opName, apiPrefix)
	}
	if opName == "" {
		return "", fmt.Errorf("missing operation name")
	}
	if opName == APIVersion || strings.HasPrefix(opName, apiPrefix) {
		return "", fmt.Errorf("invalid operation name: duplicate %s prefix", APIVersion)
	}
	segments := strings.Split(opName, "/")
	for _, seg := range segments {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("invalid operation name segment")
		}
		for i := 0; i < len(seg); i++ {
			ch := seg[i]
			valid := (ch >= 'a' && ch <= 'z') ||
				(ch >= 'A' && ch <= 'Z') ||
				(ch >= '0' && ch <= '9') ||
				ch == '-' || ch == '_' || ch == '.' || ch == ':' || ch == '~'
			if !valid {
				return "", fmt.Errorf("invalid operation name character")
			}
		}
	}
	baseParsed, errBase := url.Parse(baseURL)
	if errBase != nil || baseParsed == nil || baseParsed.Scheme == "" || baseParsed.Host == "" {
		return "", fmt.Errorf("invalid base URL")
	}
	pollURL := fmt.Sprintf("%s/%s/%s", strings.TrimRight(baseURL, "/"), APIVersion, opName)
	pollParsed, errPoll := url.Parse(pollURL)
	if errPoll != nil || pollParsed == nil ||
		!strings.EqualFold(pollParsed.Scheme, baseParsed.Scheme) ||
		!strings.EqualFold(pollParsed.Host, baseParsed.Host) {
		return "", fmt.Errorf("poll URL escaped base endpoint")
	}
	return pollURL, nil
}

func isGoogleAPIsHost(host string) bool {
	return host == "googleapis.com" || strings.HasSuffix(host, ".googleapis.com")
}

func isConsumerAICodeGoogleHost(host string) bool {
	if !isGoogleAPIsHost(host) {
		return false
	}
	switch host {
	case "aicode.googleapis.com",
		"preprod-aicode.sandbox.googleapis.com":
		return true
	}
	return strings.HasSuffix(host, "-aicode.googleapis.com") ||
		strings.HasSuffix(host, ".aicode.googleapis.com") ||
		strings.HasSuffix(host, "-aicode.sandbox.googleapis.com")
}

func isBusinessAICodeGoogleHost(host string) bool {
	if !isGoogleAPIsHost(host) {
		return false
	}
	if host == "businessaicode.googleapis.com" {
		return true
	}
	return strings.HasSuffix(host, "-businessaicode.googleapis.com") ||
		strings.HasSuffix(host, ".businessaicode.googleapis.com") ||
		strings.HasSuffix(host, "-businessaicode.sandbox.googleapis.com")
}

// IsNonAICodeGoogleHost reports whether rawURL targets a genuine Google APIs
// host (googleapis.com or *.googleapis.com) that is NOT a consumer AICode host
// (matching Hub 2.36.0 isNonAICodeGoogleHost @ 0x142d7dca0, including
// *.rep.googleapis.com, *aiplatform.googleapis.com, businessaicode.googleapis.com,
// and cloudcode-pa.googleapis.com). Non-Google custom proxy hosts return false.
func IsNonAICodeGoogleHost(rawURL string) bool {
	host := extractNormalizedAntigravityHost(rawURL)
	if host == "" {
		return false
	}
	return isGoogleAPIsHost(host) && !isConsumerAICodeGoogleHost(host)
}

// ShouldOmitAntigravityUserProjectHeader reports whether X-Goog-User-Project
// must be omitted for the given authMode and targetURL per Hub 2.36.0 rules
// (SetHTTPHeaders @ 0x142d5e5e0 and isNonAICodeGoogleHost @ 0x142d7dca0):
//   - business_agent_platform_paygo always omits X-Goog-User-Project on all hosts
//   - business_licensed_enterprise keeps X-Goog-User-Project only on
//     businessaicode hosts (or non-Google proxies) and omits it on cloudcode-pa
//     and all other Google hosts
//   - all other auth modes (personal_consumer or unspecified) delegate directly
//     to IsNonAICodeGoogleHost, omitting X-Goog-User-Project on
//     businessaicode.googleapis.com, *.rep.googleapis.com,
//     *aiplatform.googleapis.com, and cloudcode-pa.googleapis.com while keeping
//     it on consumer AICode Google hosts and non-Google proxies.
func ShouldOmitAntigravityUserProjectHeader(authMode, targetURL string) bool {
	mode := strings.ToLower(strings.TrimSpace(authMode))
	if mode == "business_agent_platform_paygo" {
		return true
	}
	host := extractNormalizedAntigravityHost(targetURL)
	if host == "" {
		return false
	}
	if !isGoogleAPIsHost(host) {
		return false
	}
	if mode == "business_licensed_enterprise" {
		return !isBusinessAICodeGoogleHost(host)
	}
	return IsNonAICodeGoogleHost(targetURL)
}

func extractNormalizedAntigravityHost(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return ""
	}
	if !strings.Contains(trimmed, "://") {
		trimmed = "https://" + trimmed
	}
	parsed, errParse := url.Parse(trimmed)
	if errParse != nil || parsed == nil {
		return ""
	}
	host := strings.ToLower(strings.TrimSpace(parsed.Hostname()))
	return strings.TrimRight(host, ".")
}
