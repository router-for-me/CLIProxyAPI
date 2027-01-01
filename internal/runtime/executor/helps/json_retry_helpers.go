package helps

import (
	"bytes"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/MoeForge/moego/regexp"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

var (
	reGoogleMessageRetryDuration = regexp.MustCompile(`(?i)\b(?:after|retry\s+in|resets?\s+in)\s+(\d+(?:\.\d+)?(?:h|ms|m|s)(?:\d+(?:\.\d+)?(?:ms|m|s))*)\b`)
	rePartialJSONRetryDelayField = regexp.MustCompile(`"(?:retryDelay|retry_delay|quotaResetDelay|quota_reset_delay)"\s*:\s*"([^"\\]+)"`)
)

// DeleteJSONField removes a top-level or nested JSON field from a payload.
func DeleteJSONField(body []byte, key string) []byte {
	if key == "" || len(body) == 0 {
		return body
	}
	updated, err := util.DeleteJSONBytesIfExists(body, key)
	if err != nil {
		return body
	}
	return updated
}

// DeleteJSONFieldDoc removes a top-level or nested JSON field from doc in place.
func DeleteJSONFieldDoc(doc *ojson.Doc, key string) bool {
	if key == "" || doc == nil || doc.Len() == 0 {
		return false
	}
	return util.DeleteJSONDocIfExists(doc, key) == nil
}

// ParseGoogleRetryAfter extracts a positive retry delay for HTTP 429 responses
// from structured Google RPC error details, standard HTTP Retry-After headers,
// or human-readable error messages.
func ParseGoogleRetryAfter(statusCode int, headers http.Header, errorBody []byte, now time.Time) *time.Duration {
	if statusCode != http.StatusTooManyRequests {
		return nil
	}
	if delay := parseGoogleStructuredRetryDelay(errorBody, false); delay != nil {
		return delay
	}
	if delay := parseRetryAfterHeaderDuration(headers, now, false); delay != nil {
		return delay
	}
	return parseGoogleMessageRetryDelay(errorBody, false)
}

// ParseRetryDelay extracts the retry delay from a Google API 429 error response,
// preserving explicit zero-delay hints used by callers such as Antigravity.
func ParseRetryDelay(errorBody []byte) (*time.Duration, error) {
	if delay := parseGoogleStructuredRetryDelay(errorBody, true); delay != nil {
		return delay, nil
	}
	if delay := parseGoogleMessageRetryDelay(errorBody, true); delay != nil {
		return delay, nil
	}
	return nil, fmt.Errorf("no RetryInfo found")
}

// ParseRetryDelayWithHeaders extracts the retry delay from a Google API 429
// error response body (preserving explicit zero-delay hints used by
// Antigravity), falling back to an HTTP Retry-After header (preserving
// explicit 0-second hints) when the body carries no retry delay hint.
func ParseRetryDelayWithHeaders(headers http.Header, errorBody []byte, now time.Time) (*time.Duration, error) {
	if delay, errParse := ParseRetryDelay(errorBody); errParse == nil && delay != nil {
		return delay, nil
	}
	if delay := parseRetryAfterHeaderDuration(headers, now, true); delay != nil {
		return delay, nil
	}
	return nil, fmt.Errorf("no RetryInfo found")
}

// ParseLastRetryInfoDelayWithHeaders extracts the retry delay using the LAST
// google.rpc.RetryInfo entry in errorBody (matching Hub 2.36.0 non-429 floor
// semantics), falling back to ErrorInfo quotaResetDelay, message duration, or
// HTTP Retry-After header when no RetryInfo entry is present.
func ParseLastRetryInfoDelayWithHeaders(headers http.Header, errorBody []byte, now time.Time) (*time.Duration, error) {
	if delay := parseLastGoogleStructuredRetryDelay(errorBody, true); delay != nil {
		return delay, nil
	}
	if delay := parseGoogleMessageRetryDelay(errorBody, true); delay != nil {
		return delay, nil
	}
	if delay := parseRetryAfterHeaderDuration(headers, now, true); delay != nil {
		return delay, nil
	}
	return nil, fmt.Errorf("no RetryInfo found")
}

// MaxRetryDelayWithHeaders evaluates every applicable retry-delay signal
// across error.*, 0.error.*, and response.error.* payloads (RetryInfo
// retryDelay, ErrorInfo metadata.quotaResetDelay, LocalizedMessage messages,
// and error message durations) plus the HTTP Retry-After header when
// headers != nil, returning the largest valid duration observed without
// short-circuiting on earlier shorter hints.
func MaxRetryDelayWithHeaders(headers http.Header, errorBody []byte, now time.Time) *time.Duration {
	var maxDelay *time.Duration
	observe := func(d time.Duration) {
		if d < 0 {
			return
		}
		if maxDelay == nil || d > *maxDelay {
			val := d
			maxDelay = &val
		}
	}

	observeMessageDurations := func(message string) {
		observeGoogleMessageRetryDurations(message, observe)
	}

	observePartialRaw := func(raw string) {
		for _, idx := range rePartialJSONRetryDelayField.FindAllStringSubmatchIndex(raw, -1) {
			if len(idx) < 4 || idx[2] < 0 || idx[3] < 0 {
				continue
			}
			if idx[0] > 0 && raw[idx[0]-1] == '\\' {
				continue
			}
			delayStr := strings.TrimSpace(raw[idx[2]:idx[3]])
			if delayStr == "" {
				continue
			}
			if duration, errParse := time.ParseDuration(strings.ToLower(delayStr)); errParse == nil {
				observe(duration)
			}
		}
		observeMessageDurations(raw)
	}

	unwrapped := UnwrapGoogleRPCErrorObjectBytes(errorBody)
	if len(unwrapped) > 0 {
		if ojson.ValidBytes(unwrapped) {
			for _, detailsPath := range []string{"error.details", "response.error.details"} {
				details := ojson.GetBytesNoCopy(unwrapped, detailsPath)
				if !details.Exists() || !details.IsArray() {
					continue
				}
				for _, detail := range details.Array() {
					switch strings.TrimSpace(detail.Get("@type").String()) {
					case "type.googleapis.com/google.rpc.RetryInfo":
						if duration, ok := parseStructuredRetryDelayField(detail, true, "retryDelay", "retry_delay"); ok {
							observe(duration)
						}
					case "type.googleapis.com/google.rpc.ErrorInfo":
						if duration, ok := parseStructuredRetryDelayField(detail, true, "metadata.quotaResetDelay", "metadata.quota_reset_delay"); ok {
							observe(duration)
						}
					case "type.googleapis.com/google.rpc.LocalizedMessage":
						if msgRes := detail.Get("message"); msgRes.Type == ojson.String {
							observeMessageDurations(strings.TrimSpace(msgRes.String()))
						}
					}
				}
			}
			for _, msgPath := range []string{"error.message", "response.error.message"} {
				if msgRes := ojson.GetBytesNoCopy(unwrapped, msgPath); msgRes.Type == ojson.String {
					observeMessageDurations(strings.TrimSpace(msgRes.String()))
				}
			}
			if trimmedBody := bytes.TrimSpace(errorBody); len(trimmedBody) > 0 && !ojson.ValidBytes(trimmedBody) {
				observePartialRaw(string(trimmedBody))
			}
		} else {
			observePartialRaw(string(unwrapped))
		}
	}

	if delay := parseRetryAfterHeaderDuration(headers, now, true); delay != nil {
		observe(*delay)
	}
	return maxDelay
}

// MaxAntigravityNotFoundRetryDelayWithHeaders returns the largest valid retry
// delay observed across headers and every element of an Antigravity 404 error
// envelope (including sibling array details), without changing non-404
// error-object precedence in MaxRetryDelayWithHeaders.
func MaxAntigravityNotFoundRetryDelayWithHeaders(headers http.Header, errorBody []byte, now time.Time) *time.Duration {
	maxDelay := MaxRetryDelayWithHeaders(headers, errorBody, now)
	observe := func(d time.Duration) {
		if d < 0 {
			return
		}
		if maxDelay == nil || d > *maxDelay {
			val := d
			maxDelay = &val
		}
	}
	for _, detail := range collectGoogleErrorDetailItems(errorBody) {
		switch strings.TrimSpace(detail.Get("@type").String()) {
		case "type.googleapis.com/google.rpc.RetryInfo":
			if duration, ok := parseStructuredRetryDelayField(detail, true, "retryDelay", "retry_delay"); ok {
				observe(duration)
			}
		case "type.googleapis.com/google.rpc.ErrorInfo":
			if duration, ok := parseStructuredRetryDelayField(detail, true, "metadata.quotaResetDelay", "metadata.quota_reset_delay"); ok {
				observe(duration)
			}
		case "type.googleapis.com/google.rpc.LocalizedMessage":
			if msgRes := detail.Get("message"); msgRes.Type == ojson.String {
				observeGoogleMessageRetryDurations(strings.TrimSpace(msgRes.String()), observe)
			}
		}
	}
	return maxDelay
}

func observeGoogleMessageRetryDurations(message string, observe func(time.Duration)) {
	if message == "" {
		return
	}
	for _, matches := range reGoogleMessageRetryDuration.FindAllStringSubmatch(message, -1) {
		if len(matches) < 2 || matches[1] == "" {
			continue
		}
		if duration, errParse := time.ParseDuration(strings.ToLower(matches[1])); errParse == nil {
			observe(duration)
		}
	}
}

func isJSONWhitespace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n'
}

func isRetryDelayJSONKey(key string) bool {
	return key == "retryDelay" || key == "retry_delay" || key == "quotaResetDelay" || key == "quota_reset_delay"
}

// hasTruncatedRetryDelayKey reports whether a truncated/invalid JSON payload
// contains a retryDelay/retry_delay or quotaResetDelay/quota_reset_delay object
// key whose value cannot be fully parsed before EOF (or an unclosed key at EOF).
// It scans trimmed in a single O(n) pass tracking string/escape state and the
// {/[ container stack.
func hasTruncatedRetryDelayKey(raw string) bool {
	trimmed := strings.TrimRight(raw, " \t\r\n")
	var stack []byte
	var lastNonWS byte
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		switch c {
		case ' ', '\t', '\r', '\n':
			continue
		case '{', '[':
			stack = append(stack, c)
			lastNonWS = c
		case '}':
			if len(stack) == 0 || stack[len(stack)-1] != '{' {
				return false
			}
			stack = stack[:len(stack)-1]
			lastNonWS = c
		case ']':
			if len(stack) == 0 || stack[len(stack)-1] != '[' {
				return false
			}
			stack = stack[:len(stack)-1]
			lastNonWS = c
		case '"':
			isKeyPos := len(stack) > 0 && stack[len(stack)-1] == '{' && (lastNonWS == '{' || lastNonWS == ',')
			strStart := i + 1
			escaped := false
			closed := false
			for i++; i < len(trimmed); i++ {
				if escaped {
					escaped = false
					continue
				}
				if trimmed[i] == '\\' {
					escaped = true
					continue
				}
				if trimmed[i] == '"' {
					closed = true
					break
				}
			}
			if !closed {
				if isKeyPos {
					key := trimmed[strStart:]
					return isRetryDelayJSONKey(key)
				}
				return false
			}
			key := trimmed[strStart:i]
			lastNonWS = '"'
			if !isKeyPos || !isRetryDelayJSONKey(key) {
				continue
			}

			j := i + 1
			for j < len(trimmed) && isJSONWhitespace(trimmed[j]) {
				j++
			}
			if j >= len(trimmed) {
				return true
			}
			if trimmed[j] != ':' {
				i = j - 1
				continue
			}
			j++
			for j < len(trimmed) && isJSONWhitespace(trimmed[j]) {
				j++
			}
			if j >= len(trimmed) {
				return true
			}
			if trimmed[j] == '"' {
				valStart := j + 1
				valEscaped := false
				valClosed := false
				for j++; j < len(trimmed); j++ {
					if valEscaped {
						valEscaped = false
						continue
					}
					if trimmed[j] == '\\' {
						valEscaped = true
						continue
					}
					if trimmed[j] == '"' {
						valClosed = true
						break
					}
				}
				if !valClosed {
					return true
				}
				content := strings.TrimSpace(trimmed[valStart:j])
				if content != "" {
					if _, errParse := time.ParseDuration(strings.ToLower(content)); errParse != nil {
						return true
					}
				}
				i = j
				lastNonWS = '"'
				continue
			}
			if strings.HasPrefix(trimmed[j:], "null") {
				end := j + 4
				if end == len(trimmed) || trimmed[end] == ',' || trimmed[end] == '}' || trimmed[end] == ']' || isJSONWhitespace(trimmed[end]) {
					i = end - 1
					lastNonWS = 'l'
					continue
				}
			}
			return true
		default:
			lastNonWS = c
		}
	}
	return false
}

// ExceedsAntigravityRetryDelayCeiling reports whether any applicable retry
// delay signal in errorBody (error.*, 0.error.*, response.error.*, or partial
// truncated JSON) or headers (Retry-After) exceeds AntigravityRetryDelayCeiling
// (240s), or whether a partial JSON body contains a truncated retryDelay or
// quotaResetDelay key whose value cannot be fully parsed before EOF.
func ExceedsAntigravityRetryDelayCeiling(headers http.Header, errorBody []byte, now time.Time) bool {
	return ExceedsAntigravityRetryDelayLimit(headers, errorBody, now, AntigravityRetryDelayCeiling)
}

// ExceedsAntigravityRetryDelayLimit reports whether any applicable retry delay
// signal in errorBody or headers exceeds limit, or whether a partial JSON body
// contains a truncated retryDelay/quotaResetDelay key before EOF.
func ExceedsAntigravityRetryDelayLimit(headers http.Header, errorBody []byte, now time.Time, limit time.Duration) bool {
	maxDelay := MaxRetryDelayWithHeaders(headers, errorBody, now)
	if maxDelay != nil && *maxDelay > limit {
		return true
	}
	if trimmedBody := bytes.TrimSpace(errorBody); len(trimmedBody) > 0 && !ojson.ValidBytes(trimmedBody) && hasTruncatedRetryDelayKey(string(trimmedBody)) {
		return true
	}
	return false
}

func isValidRetryDuration(d time.Duration, allowZero bool) bool {
	if allowZero {
		return d >= 0
	}
	return d > 0
}

func parseStructuredRetryDelayField(detail ojson.Result, allowZero bool, paths ...string) (time.Duration, bool) {
	for _, path := range paths {
		raw := strings.TrimSpace(detail.Get(path).String())
		if raw == "" {
			continue
		}
		duration, errParse := time.ParseDuration(strings.ToLower(raw))
		if errParse == nil && isValidRetryDuration(duration, allowZero) {
			return duration, true
		}
	}
	return 0, false
}

func collectGoogleErrorDetailItems(errorBody []byte) []ojson.Result {
	trimmed := bytes.TrimSpace(errorBody)
	if len(trimmed) == 0 {
		return nil
	}
	collectFromValid := func(raw []byte) []ojson.Result {
		if !ojson.ValidBytes(raw) {
			return nil
		}
		var items []ojson.Result
		appendFromObj := func(obj ojson.Result) {
			if !obj.IsObject() {
				return
			}
			for _, path := range []string{"details", "error.details", "response.details", "response.error.details"} {
				candidate := obj.Get(path)
				if candidate.Exists() && candidate.IsArray() {
					items = append(items, candidate.Array()...)
				}
			}
		}
		root := ojson.ParseBytes(raw)
		if root.IsArray() {
			for _, elem := range root.Array() {
				appendFromObj(elem)
			}
		} else {
			appendFromObj(root)
		}
		return items
	}
	if items := collectFromValid(trimmed); len(items) > 0 {
		return items
	}
	unwrapped := UnwrapGoogleRPCErrorObjectBytes(trimmed)
	if len(unwrapped) == 0 {
		return nil
	}
	return collectFromValid(unwrapped)
}

func parseLastGoogleStructuredRetryDelay(errorBody []byte, allowZero bool) *time.Duration {
	if len(errorBody) == 0 {
		return nil
	}
	unwrapped := UnwrapGoogleRPCErrorObjectBytes(errorBody)
	var details ojson.Result
	for _, path := range []string{"error.details", "response.error.details", "0.error.details", "0.response.error.details"} {
		candidate := ojson.GetBytesNoCopy(unwrapped, path)
		if candidate.Exists() && candidate.IsArray() {
			details = candidate
			break
		}
	}
	if !details.Exists() || !details.IsArray() {
		return nil
	}
	items := details.Array()
	var lastRetryInfo *time.Duration
	for _, detail := range items {
		if detail.Get("@type").String() != "type.googleapis.com/google.rpc.RetryInfo" {
			continue
		}
		if duration, ok := parseStructuredRetryDelayField(detail, allowZero, "retryDelay", "retry_delay"); ok {
			val := duration
			lastRetryInfo = &val
		}
	}
	if lastRetryInfo != nil {
		return lastRetryInfo
	}
	for _, detail := range items {
		if detail.Get("@type").String() != "type.googleapis.com/google.rpc.ErrorInfo" {
			continue
		}
		if duration, ok := parseStructuredRetryDelayField(detail, allowZero, "metadata.quotaResetDelay", "metadata.quota_reset_delay"); ok {
			return &duration
		}
	}
	return nil
}

func parseGoogleStructuredRetryDelay(errorBody []byte, allowZero bool) *time.Duration {
	if len(errorBody) == 0 {
		return nil
	}
	unwrapped := UnwrapGoogleRPCErrorObjectBytes(errorBody)
	var details ojson.Result
	for _, path := range []string{"error.details", "response.error.details", "0.error.details", "0.response.error.details"} {
		candidate := ojson.GetBytesNoCopy(unwrapped, path)
		if candidate.Exists() && candidate.IsArray() {
			details = candidate
			break
		}
	}
	if !details.Exists() || !details.IsArray() {
		return nil
	}
	items := details.Array()
	for _, detail := range items {
		if detail.Get("@type").String() != "type.googleapis.com/google.rpc.RetryInfo" {
			continue
		}
		if duration, ok := parseStructuredRetryDelayField(detail, allowZero, "retryDelay", "retry_delay"); ok {
			return &duration
		}
	}
	for _, detail := range items {
		if detail.Get("@type").String() != "type.googleapis.com/google.rpc.ErrorInfo" {
			continue
		}
		if duration, ok := parseStructuredRetryDelayField(detail, allowZero, "metadata.quotaResetDelay", "metadata.quota_reset_delay"); ok {
			return &duration
		}
	}
	return nil
}

func getHeaderValueCaseInsensitive(headers http.Header, name string) string {
	if headers == nil {
		return ""
	}
	if raw := strings.TrimSpace(headers.Get(name)); raw != "" {
		return raw
	}
	for key, values := range headers {
		if !strings.EqualFold(key, name) {
			continue
		}
		for _, value := range values {
			if trimmed := strings.TrimSpace(value); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}

func parseRetryAfterHeaderDuration(headers http.Header, now time.Time, allowZeroSeconds bool) *time.Duration {
	if headers == nil {
		return nil
	}
	// Honor retry-after-ms before Retry-After (Hub 2.36.0 header precedence);
	// fall back to Retry-After only when retry-after-ms is absent or invalid.
	if rawMS := getHeaderValueCaseInsensitive(headers, "retry-after-ms"); rawMS != "" {
		if millis, errParse := strconv.ParseInt(rawMS, 10, 64); errParse == nil {
			if millis > 0 || (allowZeroSeconds && millis == 0) {
				if millis > int64(math.MaxInt64)/int64(time.Millisecond) {
					delay := time.Duration(math.MaxInt64)
					return &delay
				}
				delay := time.Duration(millis) * time.Millisecond
				return &delay
			}
		}
	}
	raw := getHeaderValueCaseInsensitive(headers, "Retry-After")
	if raw == "" {
		return nil
	}
	if seconds, errParse := strconv.ParseInt(raw, 10, 64); errParse == nil {
		if seconds < 0 || (!allowZeroSeconds && seconds == 0) {
			return nil
		}
		if seconds > int64(math.MaxInt64)/int64(time.Second) {
			delay := time.Duration(math.MaxInt64)
			return &delay
		}
		delay := time.Duration(seconds) * time.Second
		return &delay
	}
	if deadline, errParse := http.ParseTime(raw); errParse == nil {
		delay := deadline.Sub(now)
		if delay > 0 {
			return &delay
		}
	}
	return nil
}

func parseFirstGoogleMessageRetryDuration(message string, allowZero bool) *time.Duration {
	if message == "" {
		return nil
	}
	for _, matches := range reGoogleMessageRetryDuration.FindAllStringSubmatch(message, -1) {
		if len(matches) < 2 || matches[1] == "" {
			continue
		}
		duration, errParse := time.ParseDuration(strings.ToLower(matches[1]))
		if errParse == nil && isValidRetryDuration(duration, allowZero) {
			return &duration
		}
	}
	return nil
}

func parseGoogleMessageRetryDelay(errorBody []byte, allowZero bool) *time.Duration {
	if len(errorBody) == 0 {
		return nil
	}
	unwrapped := UnwrapGoogleRPCErrorObjectBytes(errorBody)
	for _, path := range []string{"error.message", "response.error.message", "0.error.message", "0.response.error.message"} {
		msgRes := ojson.GetBytesNoCopy(unwrapped, path)
		if msgRes.Type != ojson.String {
			continue
		}
		if duration := parseFirstGoogleMessageRetryDuration(strings.TrimSpace(msgRes.String()), allowZero); duration != nil {
			return duration
		}
	}
	for _, detailsPath := range []string{"error.details", "response.error.details", "0.error.details", "0.response.error.details"} {
		details := ojson.GetBytesNoCopy(unwrapped, detailsPath)
		if !details.Exists() || !details.IsArray() {
			continue
		}
		for _, detail := range details.Array() {
			if strings.TrimSpace(detail.Get("@type").String()) != "type.googleapis.com/google.rpc.LocalizedMessage" {
				continue
			}
			msgRes := detail.Get("message")
			if msgRes.Type != ojson.String {
				continue
			}
			if duration := parseFirstGoogleMessageRetryDuration(strings.TrimSpace(msgRes.String()), allowZero); duration != nil {
				return duration
			}
		}
	}
	return nil
}
