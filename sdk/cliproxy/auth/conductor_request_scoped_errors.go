package auth

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/MoeForge/moego/regexp"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type requestScopedErrorConfigContextKey struct{}

// WithRequestScopedErrorConfig stores the runtime config snapshot on ctx so
// usage reporters can evaluate request-scoped error rules when publishing
// attempt failures.
func WithRequestScopedErrorConfig(ctx context.Context, cfg *internalconfig.Config) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if cfg == nil {
		return ctx
	}
	return context.WithValue(ctx, requestScopedErrorConfigContextKey{}, cfg)
}

// RequestScopedErrorConfigFromContext retrieves the runtime config snapshot
// stored by WithRequestScopedErrorConfig.
func RequestScopedErrorConfigFromContext(ctx context.Context) *internalconfig.Config {
	if ctx == nil {
		return nil
	}
	cfg, _ := ctx.Value(requestScopedErrorConfigContextKey{}).(*internalconfig.Config)
	return cfg
}

// Request-scoped error actions.
const (
	RequestScopedActionStop                = "stop"
	RequestScopedActionStopAndCooldown     = "stop-and-cooldown"
	RequestScopedActionContinue            = "continue"
	RequestScopedActionContinueAndCooldown = "continue-and-cooldown"
)

type requestStopError struct {
	error
}

func (e requestStopError) Unwrap() error {
	return e.error
}

func (e requestStopError) IsRequestStop() bool {
	return true
}

// IsRequestStopError reports whether err signals an explicit request-scoped stop.
func IsRequestStopError(err error) bool {
	return isRequestStopError(err)
}

func isRequestStopError(err error) bool {
	if err == nil {
		return false
	}
	type stopChecker interface {
		IsRequestStop() bool
	}
	var sc stopChecker
	return errors.As(err, &sc) && sc != nil && sc.IsRequestStop()
}

func unwrapRequestStopError(err error) error {
	unwrapped, _ := unwrapRequestStopErrorChanged(err)
	return unwrapped
}

func unwrapRequestStopErrorChanged(err error) (error, bool) {
	if err == nil {
		return nil, false
	}
	switch wrapped := err.(type) {
	case requestStopError:
		inner, _ := unwrapRequestStopErrorChanged(wrapped.error)
		return inner, true
	case requestScopedContinueError:
		inner, changed := unwrapRequestStopErrorChanged(wrapped.error)
		if !changed {
			return err, false
		}
		return requestScopedContinueError{error: inner}, true
	case *streamHeaderError:
		if wrapped == nil {
			return nil, false
		}
		inner, changed := unwrapRequestStopErrorChanged(wrapped.cause)
		if !changed {
			return err, false
		}
		return newStreamHeaderError(inner, wrapped.headers), true
	case *streamBootstrapError:
		if wrapped == nil {
			return nil, false
		}
		inner, changed := unwrapRequestStopErrorChanged(wrapped.cause)
		if !changed {
			return err, false
		}
		copied := *wrapped
		copied.cause = inner
		return &copied, true
	case *upstreamExecutionAttemptError:
		if wrapped == nil {
			return nil, false
		}
		inner, changed := unwrapRequestStopErrorChanged(wrapped.cause)
		if !changed {
			return err, false
		}
		return markUpstreamExecutionAttemptWithProviderAndID(inner, wrapped.provider, wrapped.attemptID), true
	case *attemptProviderError:
		if wrapped == nil {
			return nil, false
		}
		inner, changed := unwrapRequestStopErrorChanged(wrapped.cause)
		if !changed {
			return err, false
		}
		return markAttemptProvider(inner, wrapped.provider), true
	default:
		return err, false
	}
}

func wrapRequestStopError(err error) error {
	if err == nil {
		return nil
	}
	return requestStopError{error: unwrapRequestStopError(err)}
}

type schedulerRejectError struct {
	error
}

func (e schedulerRejectError) Unwrap() error {
	return e.error
}

func (e schedulerRejectError) IsSchedulerReject() bool {
	return true
}

func isSchedulerRejectError(err error) bool {
	if err == nil {
		return false
	}
	type rejectChecker interface {
		IsSchedulerReject() bool
	}
	var rc rejectChecker
	return errors.As(err, &rc) && rc != nil && rc.IsSchedulerReject()
}

func unwrapSchedulerRejectError(err error) error {
	var rejectErr schedulerRejectError
	if errors.As(err, &rejectErr) {
		return rejectErr.error
	}
	return err
}

func wrapSchedulerRejectError(err error) error {
	if err == nil {
		return nil
	}
	return schedulerRejectError{error: unwrapSchedulerRejectError(err)}
}

type schedulerRejectionError struct {
	base               *Error
	explicitHTTPStatus bool
	retryAfterSeconds  int
	body               []byte
}

func newSchedulerRejectionError(code, message string, httpStatus, retryAfterSeconds int, rawBody json.RawMessage) error {
	if httpStatus < http.StatusBadRequest || httpStatus > 599 {
		httpStatus = 0
	}
	if retryAfterSeconds < 0 {
		retryAfterSeconds = 0
	}
	body := normalizeSchedulerRejectionBody(rawBody)
	explicitHTTPStatus := httpStatus > 0
	if !explicitHTTPStatus && retryAfterSeconds == 0 && len(body) == 0 {
		return &Error{
			Code:    code,
			Message: message,
		}
	}
	effectiveStatus := httpStatus
	if !explicitHTTPStatus && (code == "auth_unavailable" || code == "auth_not_found") {
		effectiveStatus = http.StatusServiceUnavailable
	}
	return &schedulerRejectionError{
		base: &Error{
			Code:       code,
			Message:    message,
			HTTPStatus: effectiveStatus,
		},
		explicitHTTPStatus: explicitHTTPStatus,
		retryAfterSeconds:  retryAfterSeconds,
		body:               body,
	}
}

func normalizeSchedulerRejectionBody(raw json.RawMessage) []byte {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || !ojson.ValidBytes(trimmed) {
		return nil
	}
	parsed := ojson.ParseBytes(trimmed)
	if !parsed.IsObject() {
		return nil
	}
	var compact bytes.Buffer
	if errCompact := json.Compact(&compact, trimmed); errCompact == nil {
		return compact.Bytes()
	}
	return bytes.Clone(trimmed)
}

func (e *schedulerRejectionError) Error() string {
	if e == nil {
		return ""
	}
	if len(e.body) > 0 {
		return string(e.body)
	}
	if e.base == nil {
		return ""
	}
	return e.base.Error()
}

func (e *schedulerRejectionError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.base
}

func (e *schedulerRejectionError) StatusCode() int {
	if e == nil || e.base == nil {
		return 0
	}
	return e.base.HTTPStatus
}

func (e *schedulerRejectionError) ErrorCode() string {
	if e == nil || e.base == nil {
		return ""
	}
	return e.base.Code
}

func (e *schedulerRejectionError) ResponseBody() []byte {
	if e == nil || len(e.body) == 0 {
		return nil
	}
	return bytes.Clone(e.body)
}

func (e *schedulerRejectionError) RetryAfter() *time.Duration {
	if e == nil || e.retryAfterSeconds <= 0 {
		return nil
	}
	seconds := int64(e.retryAfterSeconds)
	maxSeconds := int64(1<<63-1) / int64(time.Second)
	if seconds > maxSeconds {
		seconds = maxSeconds
	}
	retryAfter := time.Duration(seconds) * time.Second
	return &retryAfter
}

func (e *schedulerRejectionError) SafeResponseHeaders() http.Header {
	retryAfter := e.RetryAfter()
	if retryAfter == nil {
		return nil
	}
	return safeRetryAfterHeader(*retryAfter)
}

func (e *schedulerRejectionError) IsExplicitSchedulerRejection() bool {
	return e != nil
}

func (e *schedulerRejectionError) HasExplicitSchedulerHTTPStatus() bool {
	return e != nil && e.explicitHTTPStatus
}

// IsExplicitSchedulerRejection reports whether err represents an explicit
// scheduler rejection carrying HTTP status, Retry-After, or JSON body details.
func IsExplicitSchedulerRejection(err error) bool {
	if err == nil {
		return false
	}
	type explicitRejectionChecker interface {
		IsExplicitSchedulerRejection() bool
	}
	var checker explicitRejectionChecker
	return errors.As(err, &checker) && checker != nil && checker.IsExplicitSchedulerRejection()
}

// HasExplicitSchedulerHTTPStatus reports whether err carries an HTTP status
// code explicitly supplied by a scheduler plugin rejection.
func HasExplicitSchedulerHTTPStatus(err error) bool {
	if err == nil {
		return false
	}
	type explicitStatusChecker interface {
		HasExplicitSchedulerHTTPStatus() bool
	}
	var checker explicitStatusChecker
	return errors.As(err, &checker) && checker != nil && checker.HasExplicitSchedulerHTTPStatus()
}

type roundEndedBySchedulerRejectError struct {
	cause error
}

func (e *roundEndedBySchedulerRejectError) Error() string {
	if e == nil || e.cause == nil {
		return ""
	}
	return e.cause.Error()
}

func (e *roundEndedBySchedulerRejectError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func hasRoundEndedBySchedulerReject(err error) bool {
	var marked *roundEndedBySchedulerRejectError
	return errors.As(err, &marked) && marked != nil
}

func markRoundEndedBySchedulerReject(err error) error {
	if err == nil || hasRoundEndedBySchedulerReject(err) {
		return err
	}
	return &roundEndedBySchedulerRejectError{cause: err}
}

func (m *Manager) runtimeConfigSnapshot() *internalconfig.Config {
	if m == nil {
		return nil
	}
	cfg, _ := m.runtimeConfig.Load().(*internalconfig.Config)
	return cfg
}

func (m *Manager) requestScopedErrorConfig(ctx context.Context) *internalconfig.Config {
	if cfg := RequestScopedErrorConfigFromContext(ctx); cfg != nil {
		return cfg
	}
	return m.runtimeConfigSnapshot()
}

func cloneRequestScopedErrorRules(rules []internalconfig.RequestScopedErrorRule) []internalconfig.RequestScopedErrorRule {
	if len(rules) == 0 {
		return nil
	}
	out := make([]internalconfig.RequestScopedErrorRule, len(rules))
	for i, r := range rules {
		out[i] = internalconfig.RequestScopedErrorRule{
			Status: r.Status,
			Action: r.Action,
		}
		if len(r.Match) > 0 {
			out[i].Match = append([]string(nil), r.Match...)
		}
		if len(r.MatchRegexr) > 0 {
			out[i].MatchRegexr = append([]string(nil), r.MatchRegexr...)
		}
	}
	return out
}

// ResolveRequestScopedErrorRules extracts and deep-copies the effective
// RequestScopedErrorRule list for an auth and config snapshot.
func ResolveRequestScopedErrorRules(auth *Auth, cfg *internalconfig.Config) []internalconfig.RequestScopedErrorRule {
	return cloneRequestScopedErrorRules(extractRequestScopedErrorRules(auth, cfg))
}

// MatchRequestScopedErrorRules evaluates an error against a pre-resolved rule list.
func MatchRequestScopedErrorRules(rules []internalconfig.RequestScopedErrorRule, err error) (string, bool) {
	if err == nil || len(rules) == 0 || cliproxyexecutor.IsUpstreamWebsocketTurnError(err) {
		return "", false
	}

	statusCode := statusCodeFromError(err)
	targets := requestScopedErrorMatchTargets(statusCode, err)

	for _, rule := range rules {
		if rule.Status <= 0 || rule.Status != statusCode {
			continue
		}
		if len(rule.Match) == 0 && len(rule.MatchRegexr) == 0 {
			continue
		}

		matched := false
		for _, substr := range rule.Match {
			if substr == "" {
				continue
			}
			for _, target := range targets {
				if strings.Contains(target, substr) {
					matched = true
					break
				}
			}
			if matched {
				break
			}
		}
		if !matched {
			for _, pattern := range rule.MatchRegexr {
				if pattern == "" {
					continue
				}
				if re, errCompile := regexp.Compile(pattern); errCompile == nil {
					for _, target := range targets {
						if re.MatchString(target) {
							matched = true
							break
						}
					}
				}
				if matched {
					break
				}
			}
		}
		if !matched {
			continue
		}

		action := strings.ToLower(strings.TrimSpace(rule.Action))
		switch action {
		case RequestScopedActionStop,
			RequestScopedActionStopAndCooldown,
			RequestScopedActionContinue,
			RequestScopedActionContinueAndCooldown:
			return action, true
		default:
			continue
		}
	}

	return "", false
}

// requestScopedErrorMatchTargets returns the text candidates evaluated by
// MatchRequestScopedErrorRules. When an OAuth refresh error has been redacted
// by the executor while preserving a trusted validation_required code on HTTP
// 403, the canonical VALIDATION_REQUIRED token is also matched without exposing
// raw upstream OAuth response bodies or secrets.
func requestScopedErrorMatchTargets(statusCode int, err error) []string {
	body := extractErrorBody(err)
	if statusCode == http.StatusForbidden &&
		strings.EqualFold(strings.TrimSpace(errorCodeFromError(err)), "validation_required") &&
		!strings.Contains(body, "VALIDATION_REQUIRED") {
		return []string{body, "VALIDATION_REQUIRED"}
	}
	return []string{body}
}

// extractRequestScopedErrorRules retrieves the configured RequestScopedErrorRule list for an auth.
func extractRequestScopedErrorRules(auth *Auth, cfg *internalconfig.Config) []internalconfig.RequestScopedErrorRule {
	if auth != nil && auth.Metadata != nil {
		raw, ok := auth.Metadata["request_scoped_errors"]
		if !ok {
			raw, ok = auth.Metadata["request-scoped-errors"]
		}
		if ok && raw != nil {
			switch typed := raw.(type) {
			case []internalconfig.RequestScopedErrorRule:
				if len(typed) > 0 {
					return typed
				}
			case []any:
				var rules []internalconfig.RequestScopedErrorRule
				if data, errMarshal := json.Marshal(typed); errMarshal == nil {
					if errUnmarshal := json.Unmarshal(data, &rules); errUnmarshal == nil && len(rules) > 0 {
						return rules
					}
				}
			}
		}
	}
	if cfg == nil || auth == nil {
		return nil
	}

	if auth.AuthKind() == AuthKindOAuth {
		if len(cfg.OAuthRequestScopedErrors) > 0 {
			provider := strings.ToLower(strings.TrimSpace(auth.Provider))
			if rules, ok := cfg.OAuthRequestScopedErrors[provider]; ok && len(rules) > 0 {
				return rules
			}
		}
		return nil
	}

	provider := strings.ToLower(strings.TrimSpace(auth.Provider))
	index := -1
	if auth.Attributes != nil {
		if idxStr, ok := auth.Attributes[AttributeConfigIndex]; ok {
			if parsed, errIndex := strconv.Atoi(strings.TrimSpace(idxStr)); errIndex == nil && parsed >= 0 {
				index = parsed
			}
		}
	}

	providerKey := ""
	compatName := ""
	if auth.Attributes != nil {
		providerKey = auth.Attributes["provider_key"]
		compatName = auth.Attributes["compat_name"]
	}
	if compatName == "" {
		if strings.HasPrefix(provider, "openai-compatible-") {
			compatName = strings.TrimPrefix(provider, "openai-compatible-")
		} else if strings.HasPrefix(provider, "openai-compatibility:") {
			compatName = strings.TrimPrefix(provider, "openai-compatibility:")
		}
	}
	if compatName == "" {
		switch provider {
		case "claude":
			if index >= 0 && index < len(cfg.ClaudeKey) {
				return cfg.ClaudeKey[index].RequestScopedErrors
			}
			return nil
		case "codex":
			if index >= 0 && index < len(cfg.CodexKey) {
				return cfg.CodexKey[index].RequestScopedErrors
			}
			return nil
		case "xai":
			if index >= 0 && index < len(cfg.XAIKey) {
				return cfg.XAIKey[index].RequestScopedErrors
			}
			return nil
		case "meta":
			if index >= 0 && index < len(cfg.MetaKey) {
				return cfg.MetaKey[index].RequestScopedErrors
			}
			return nil
		case "gemini":
			if index >= 0 && index < len(cfg.GeminiKey) {
				return cfg.GeminiKey[index].RequestScopedErrors
			}
			return nil
		case "interactions", "gemini-interactions":
			if index >= 0 && index < len(cfg.InteractionsKey) {
				return cfg.InteractionsKey[index].RequestScopedErrors
			}
			return nil
		case "vertex":
			if index >= 0 && index < len(cfg.VertexCompatAPIKey) {
				return cfg.VertexCompatAPIKey[index].RequestScopedErrors
			}
			return nil
		}
	}

	if compatName != "" || providerKey != "" || provider == "openai-compatibility" || strings.HasPrefix(provider, "openai-compatibility:") || strings.HasPrefix(provider, "openai-compatible") {
		if entry := resolveOpenAICompatConfigForAuth(cfg, auth, providerKey, compatName); entry != nil {
			return entry.RequestScopedErrors
		}
	}

	return nil
}

func extractErrorBody(err error) string {
	if err == nil {
		return ""
	}
	type responseBodyProvider interface {
		ResponseBody() []byte
	}
	var rbp responseBodyProvider
	if errors.As(err, &rbp) && rbp != nil {
		if b := rbp.ResponseBody(); len(b) > 0 {
			return string(b)
		}
	}
	var authErr *Error
	if errors.As(err, &authErr) && authErr != nil && authErr.Message != "" {
		return authErr.Message
	}
	return err.Error()
}

// MatchRequestScopedErrorAction evaluates an error against the auth's RequestScopedErrors rules.
// If a rule matches, it returns (action, true).
// If no rule matches, it returns ("", false).
func MatchRequestScopedErrorAction(auth *Auth, err error, cfg *internalconfig.Config) (string, bool) {
	return matchRequestScopedErrorAction(auth, err, cfg)
}

func matchRequestScopedErrorAction(auth *Auth, err error, cfg *internalconfig.Config) (string, bool) {
	if err == nil || cliproxyexecutor.IsUpstreamWebsocketTurnError(err) {
		return "", false
	}
	if auth != nil && auth.Provider == "codex" && CodexPolicyStopCode(err) != "" {
		// A truncated challenge is also unsafe to replay on another account.
		return RequestScopedActionStop, true
	}
	if _, rejected := errors.AsType[antigravityTargetRejectedError](err); rejected {
		return "", false
	}
	return MatchRequestScopedErrorRules(extractRequestScopedErrorRules(auth, cfg), err)
}

func applyRequestScopedActionToResult(err error, action string, okAction bool, result *Result) {
	if result == nil || result.Error == nil {
		return
	}
	provider := result.Provider
	if strings.TrimSpace(provider) == "" {
		provider = attemptProviderFromError(err)
	}
	if provider == "codex" && isRequestScopedStop(action, okAction) {
		// err is the original provider response. Verification sanitizes the
		// result copy and the scheduling code below replaces its error code.
		result.daybreakHardwareKey = IsDaybreakHardwareKeyError(err)
	}
	// Classify built-in Antigravity policy stops on the original error before
	// message conversion/prefixing so request-only policies stay request-scoped
	// and never cool healthy credentials (including under continue-and-cooldown).
	policyKind := classifyAntigravityPolicyStopForProvider(provider, err)
	if policyKind == antigravityPolicyStopNone && err == nil {
		policyKind = classifyAntigravityPolicyStopForProvider(provider, result.Error)
	}
	switch policyKind {
	case antigravityPolicyStopTOS:
		result.Error.Code = "tos_violation"
		result.CredentialScope = true
		return
	case antigravityPolicyStopRequestOnly:
		if !isRequestScopedStop(action, okAction) {
			result.Error.Code = ErrorCodeRequestScoped
			result.CredentialScope = false
			return
		}
	}
	if isTOSViolationResultError(result.Error) {
		return
	}
	if !okAction {
		return
	}
	if code := RequestScopedActionCode(action); code != "" {
		result.Error.Code = code
	}
}

// RequestScopedActionCode returns the scheduling classification of a matched rule.
func RequestScopedActionCode(action string) string {
	switch action {
	case RequestScopedActionStop, RequestScopedActionContinue:
		return ErrorCodeRequestScoped
	case RequestScopedActionStopAndCooldown, RequestScopedActionContinueAndCooldown:
		return ErrorCodeForceCooldown
	default:
		return ""
	}
}

// ApplyRequestScopedErrorResult evaluates request-scoped error rules for auth
// and applies any matched action code onto result before MarkResult.
func (m *Manager) ApplyRequestScopedErrorResult(ctx context.Context, auth *Auth, err error, result *Result) (string, bool) {
	var cfg *internalconfig.Config
	if m != nil {
		cfg = m.requestScopedErrorConfig(ctx)
	}
	action, okAction := matchRequestScopedErrorAction(auth, err, cfg)
	applyRequestScopedActionToResult(err, action, okAction, result)
	return action, okAction
}

type requestScopedContinueError struct {
	error
}

func (e requestScopedContinueError) Unwrap() error {
	return e.error
}

func (e requestScopedContinueError) IsRequestScopedContinue() bool {
	return true
}

// IsRequestStop shadows an overridable inner stop marker (such as an executor
// 403 VALIDATION_REQUIRED statusErr) once a request-scoped continue rule has
// explicitly opted into failover, while any outer requestStopError still wins.
func (e requestScopedContinueError) IsRequestStop() bool {
	return false
}

// IsRequestScopedContinueError reports whether err matched a request-scoped continue rule.
func IsRequestScopedContinueError(err error) bool {
	if err == nil {
		return false
	}
	type continueChecker interface {
		IsRequestScopedContinue() bool
	}
	var cc continueChecker
	return errors.As(err, &cc) && cc != nil && cc.IsRequestScopedContinue()
}

func wrapRequestScopedContinueError(err error) error {
	if err == nil || IsRequestScopedContinueError(err) {
		return err
	}
	if marked, ok := err.(*upstreamExecutionAttemptError); ok && marked != nil && marked.cause != nil {
		return markUpstreamExecutionAttemptWithProviderAndID(requestScopedContinueError{error: marked.cause}, marked.provider, marked.attemptID)
	}
	if marked, ok := err.(*attemptProviderError); ok && marked != nil && marked.cause != nil {
		return markAttemptProvider(requestScopedContinueError{error: marked.cause}, marked.provider)
	}
	return requestScopedContinueError{error: err}
}

func isRequestScopedStop(action string, okAction bool) bool {
	return okAction && (action == RequestScopedActionStop || action == RequestScopedActionStopAndCooldown)
}

func shouldWrapRequestScopedContinueError(provider string, err error, action string, okAction bool) bool {
	if !okAction || err == nil || isRequestScopedStop(action, okAction) {
		return false
	}
	if canRequestScopedContinueOverrideAntigravityStop(provider, err) {
		return true
	}
	return !isRequestStopError(err) && !isAntigravityTerminalPolicyStopError(provider, err)
}

// isTerminalRequestStopError reports whether err must terminate request retries
// and credential failover immediately (an explicit request-stop error, or a
// preserved terminal response that is neither credential-scoped nor overridden
// by a request-scoped continue rule).
func isTerminalRequestStopError(err error) bool {
	return isTerminalRequestStopErrorForProvider("", err)
}

func isTerminalRequestStopErrorForProvider(provider string, err error) bool {
	if err == nil {
		return false
	}
	if isRequestStopError(err) || isHomeExecutorPluginUnavailableError(err) || isAntigravityTerminalPolicyStopError(provider, err) {
		return true
	}
	return isRequestTerminatedError(err) && !isCredentialScopedError(err) && !IsRequestScopedContinueError(err)
}
