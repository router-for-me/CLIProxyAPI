package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
)

// ErrorCodeRequestScoped identifies failures tied to the current request rather
// than the selected credential.
const ErrorCodeRequestScoped = "request_scoped"

const requestScopedErrorCode = ErrorCodeRequestScoped

// ErrorCodeConnectionLifecycle marks transport/session lifecycle failures that
// must skip credential cooldown without being treated as request-scoped faults.
const ErrorCodeConnectionLifecycle = "connection_lifecycle"

const connectionLifecycleErrorCode = ErrorCodeConnectionLifecycle

// ErrorCodeTransientTransport marks pre-HTTP dial/TLS/DNS/reset failures that
// must skip credential cooldown and remain eligible for request-retry rounds.
const ErrorCodeTransientTransport = "transient_transport"

const transientTransportErrorCode = ErrorCodeTransientTransport

// ErrorCodeForceCooldown marks failures that must enforce credential cooldown.
const ErrorCodeForceCooldown = "force_cooldown"

// ErrorCodeStreamTruncated marks locally synthesized failures for accepted
// upstream streams that ended without a terminal frame. The public status
// stays 502, but the credential must not cool and the generation must not be
// replayed on another credential.
const ErrorCodeStreamTruncated = "stream_truncated"

const streamTruncatedErrorCode = ErrorCodeStreamTruncated

// ErrorCodeTransientRateLimit marks a transient per-model capacity or
// admission 429 (for example a Codex turn_rate_limit_exceeded rejection).
// The public status stays 429, but the credential quota is not exhausted:
// only the reporting model cools until the provider retry hint, without
// quota labelling or quota exponential backoff.
const ErrorCodeTransientRateLimit = "transient_rate_limit"

const transientRateLimitErrorCode = ErrorCodeTransientRateLimit

// ErrorCodeCredentialQuota marks a rate-limit/quota refusal that applies to the
// entire credential across all models rather than only the reporting model.
const ErrorCodeCredentialQuota = "credential_quota"

const credentialQuotaErrorCode = ErrorCodeCredentialQuota

// ErrorCodeHomeExecutorPluginUnavailable identifies a local Home executor selection failure.
const ErrorCodeHomeExecutorPluginUnavailable = "home_executor_plugin_unavailable"

// ErrorCodeAntigravityTOSPoolPaused identifies the local protective 503 error
// emitted while the Antigravity credential pool is paused after a TOS_VIOLATION.
const ErrorCodeAntigravityTOSPoolPaused = "antigravity_tos_pool_paused"

// ErrorCodeImageGenerationDisabled marks a local pre-send 404 refusal when a
// credential disables /v1/images/* generation so the pool can fail over to
// another eligible credential without cooling down the refusing credential.
const ErrorCodeImageGenerationDisabled = "image_generation_disabled"

// ErrorCodeAntigravityAICodeScopeMissing marks a local pre-send 403 refusal
// when a credential explicitly lacks the auth/aicode scope
// (aicode_scope_granted=false) so the pool can fail over to another eligible
// credential without falling back to v1internal on the same credential.
const ErrorCodeAntigravityAICodeScopeMissing = "antigravity_aicode_scope_missing"

// ErrorCodeAlternateTokenUnauthorized identifies a 401 produced by a
// downscoped/alternate bearer token (such as an Antigravity v1alpha aicode
// token) rather than the primary OAuth access_token. MarkResult must not
// condemn Auth.RejectedAccessToken, trigger primary-OAuth refresh, or apply
// account-level credential cooldown for it.
const ErrorCodeAlternateTokenUnauthorized = "alternate_token_unauthorized"

// ErrorCodeUnclassifiedUnauthorized identifies a 401 whose error body could not
// be safely inspected or confirmed as a refreshable auth-token failure (such as
// a truncated >4096B body or malformed JSON). Manager must neither trigger
// OAuth refresh nor cool down / disable the credential for it.
const ErrorCodeUnclassifiedUnauthorized = "unclassified_unauthorized"

// ErrorCodeTerminalUnauthorized marks a non-refreshable account-level 401
// denial (e.g. Antigravity API_KEY_INVALID, BILLING_DISABLED) that must still
// fail over and cool the credential without condemning its OAuth access token
// or triggering synchronous, verification, or background OAuth refreshes.
const ErrorCodeTerminalUnauthorized = "terminal_unauthorized"

func isHomeExecutorPluginUnavailableError(err error) bool {
	authErr, ok := errors.AsType[*Error](err)
	return ok && authErr != nil && authErr.Code == ErrorCodeHomeExecutorPluginUnavailable
}

// Error describes an authentication related failure in a provider agnostic format.
type Error struct {
	// Code is a short machine readable identifier.
	Code string `json:"code,omitempty"`
	// Message is a human readable description of the failure.
	Message string `json:"message"`
	// Retryable indicates whether a retry might fix the issue automatically.
	Retryable bool `json:"retryable"`
	// HTTPStatus optionally records an HTTP-like status code for the error.
	HTTPStatus int `json:"http_status,omitempty"`
	// Metadata carries optional provider-specific detail extracted from the
	// upstream failure (for example an Antigravity TOS appeal URL) so the
	// conductor can persist it on the credential record for operator tooling.
	Metadata map[string]string `json:"metadata,omitempty"`
}

// Clone returns an independent copy of the error, deep-copying the Metadata
// map so snapshots cannot share mutable state with the original.
func (e *Error) Clone() *Error {
	if e == nil {
		return nil
	}
	out := *e
	if e.Metadata != nil {
		out.Metadata = make(map[string]string, len(e.Metadata))
		for key, value := range e.Metadata {
			out.Metadata[key] = value
		}
	}
	return &out
}

// IsTerminalAuthError checks if err or any error in its chain represents a permanent upstream auth failure.
func IsTerminalAuthError(err error) bool {
	if err == nil {
		return false
	}
	type terminalAuthProvider interface {
		IsTerminalAuth() bool
	}
	var tap terminalAuthProvider
	if errors.As(err, &tap) && tap != nil {
		return tap.IsTerminalAuth()
	}
	return false
}

type terminalAuthError struct {
	*errorWithCause
}

func (e *terminalAuthError) IsTerminalAuth() bool {
	return true
}

// NewTerminalAuthError wraps an *Error and cause as a terminal upstream authentication failure.
func NewTerminalAuthError(err *Error, cause error) error {
	if err == nil {
		return nil
	}
	base := WithCause(err, cause)
	if ewc, ok := base.(*errorWithCause); ok && ewc != nil {
		return &terminalAuthError{errorWithCause: ewc}
	}
	return &terminalAuthError{errorWithCause: &errorWithCause{base: err, cause: cause}}
}

// Error implements the error interface.
func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	if e.Code == "" {
		return e.Message
	}
	return e.Code + ": " + e.Message
}

// ErrorCode returns the machine-readable error code embedded in the Error.
func (e *Error) ErrorCode() string {
	if e == nil {
		return ""
	}
	return e.Code
}

// StatusCode implements optional status accessor for manager decision making.
func (e *Error) StatusCode() int {
	if e == nil {
		return 0
	}
	return e.HTTPStatus
}

// IsRequestScoped reports whether the failure is tied to the current request
// rather than the selected credential.
func (e *Error) IsRequestScoped() bool {
	return e != nil && e.Code == ErrorCodeRequestScoped
}

// MarkRequestScoped marks the error as request-scoped in place and returns it.
func (e *Error) MarkRequestScoped() *Error {
	if e != nil {
		e.Code = ErrorCodeRequestScoped
	}
	return e
}

// NewRequestScopedError creates an Error explicitly flagged as request-scoped so
// that credential cooldown is skipped.
func NewRequestScopedError(message string, httpStatus int) *Error {
	return &Error{
		Code:       ErrorCodeRequestScoped,
		Message:    message,
		HTTPStatus: httpStatus,
	}
}

type errorWithCause struct {
	base  *Error
	cause error
}

func (e *errorWithCause) Error() string {
	if e == nil || e.base == nil {
		return ""
	}
	baseText := e.base.Error()
	if e.cause == nil {
		return baseText
	}
	summary := ExtractUpstreamErrorSummary(e.cause.Error())
	if summary != "" && !strings.Contains(baseText, summary) {
		return fmt.Sprintf("%s (last upstream error: %s)", baseText, summary)
	}
	return baseText
}

func (e *errorWithCause) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func (e *errorWithCause) As(target any) bool {
	if e == nil {
		return false
	}
	if t, ok := target.(**Error); ok {
		*t = e.base
		return true
	}
	return false
}

func (e *errorWithCause) Is(target error) bool {
	if e == nil {
		return target == nil
	}
	if target == e || target == e.base {
		return true
	}
	if other, ok := target.(*errorWithCause); ok && other != nil {
		return e.base == other.base
	}
	if otherErr, ok := target.(*Error); ok && otherErr != nil {
		return e.base == otherErr
	}
	return false
}

func (e *errorWithCause) StatusCode() int {
	if e == nil || e.base == nil {
		return 0
	}
	return e.base.HTTPStatus
}

func (e *errorWithCause) IsRequestScoped() bool {
	if e == nil || e.base == nil {
		return false
	}
	return e.base.IsRequestScoped()
}

func (e *errorWithCause) MarkRequestScoped() *Error {
	if e == nil || e.base == nil {
		return nil
	}
	return e.base.MarkRequestScoped()
}

func (e *errorWithCause) MarshalJSON() ([]byte, error) {
	if e == nil || e.base == nil {
		return []byte("null"), nil
	}
	return json.Marshal(e.base)
}

// CredentialBlockingSummary tracks aggregate, account-agnostic blocking reasons
// across all unavailable candidates when credential selection fails.
type CredentialBlockingSummary struct {
	TemporaryOverload int `json:"temporary_overload,omitempty"`
	QuotaCooldown     int `json:"quota_cooldown,omitempty"`
	Unauthorized      int `json:"unauthorized,omitempty"`
	Other             int `json:"other,omitempty"`
}

// Merge combines disjoint candidate sets without re-evaluating their credentials.
func (c *CredentialBlockingSummary) Merge(other CredentialBlockingSummary) {
	if c == nil {
		return
	}
	c.TemporaryOverload += other.TemporaryOverload
	c.QuotaCooldown += other.QuotaCooldown
	c.Unauthorized += other.Unauthorized
	c.Other += other.Other
}

// RecordCandidate classifies one blocked credential using the server's model
// and account state. Callers must filter out ineligible candidates first.
func (c *CredentialBlockingSummary) RecordCandidate(ctx context.Context, candidate *Auth, model string, now time.Time, clientHeaders ...http.Header) {
	if c == nil || candidate == nil {
		return
	}
	if UsesPublishedCredentialModels(candidate.Provider) {
		model = resolveAuthModelKeys(candidate, model, candidate.ModelStates, identityModelState).Current
	}
	if candidate.Disabled || candidate.Status == StatusDisabled {
		return
	}
	if codexRefreshMissingAccessForRequest(ctx, candidate, clientHeaders...) {
		c.Other++
		return
	}
	if hasUnauthorizedAuthFailure(candidate) {
		c.Unauthorized++
		return
	}
	if exp, ok := candidate.AccessTokenExpirationTimeForRequest(ctx, clientHeaders...); ok && !exp.IsZero() && !exp.After(now) {
		c.Other++
		return
	}

	if authForce := effectiveAuthForceUntil(candidate); authForce.After(now) && candidate.NextRetryAfter.After(now) {
		if isActiveAuthForceQuotaCooldown(candidate, model, now) {
			c.QuotaCooldown++
			return
		}
		if isTemporaryOverloadError(authBlockingError(candidate)) {
			c.TemporaryOverload++
			return
		}
		c.Other++
		return
	}

	if candidate.Quota.Exceeded && candidate.Quota.Reason == "credential_quota" && candidate.Quota.NextRecoverAt.After(now) {
		if candidate.NextRetryAfter.After(candidate.Quota.NextRecoverAt) && candidate.LastError != nil && !isQuotaCooldownLastError(candidate.LastError) {
			if isTemporaryOverloadError(authBlockingError(candidate)) {
				c.TemporaryOverload++
				return
			}
			c.Other++
			return
		}
		c.QuotaCooldown++
		return
	}

	if !candidate.credentialRetryAfter.IsZero() && candidate.credentialRetryAfter.After(now) {
		if isTemporaryOverloadError(authBlockingError(candidate)) {
			c.TemporaryOverload++
			return
		}
		c.Other++
		return
	}

	unavailable := codexRefreshUnavailableForRequest(ctx, candidate, now, clientHeaders...)
	if unavailable && isOrphanedAuthUnavailable(candidate, now) {
		unavailable = false
	}

	if model != "" && len(candidate.ModelStates) > 0 {
		modelKey := canonicalModelLookupKey(model)
		var winningState *ModelState
		var winningReason blockReason
		var winningNext time.Time
		matched := false
		for stateModel, state := range candidate.ModelStates {
			if state == nil || modelStateLookupKey(candidate, stateModel) != modelKey {
				continue
			}
			matched = true
			if state.Status == StatusDisabled {
				return
			}
			stateBlocked, reason, next := availabilityBlock(state.Unavailable, state.Quota.Exceeded, state.NextRetryAfter, state.Quota.NextRecoverAt, now)
			if !stateBlocked {
				continue
			}
			if next.IsZero() {
				winningState = state
				winningReason = reason
				winningNext = time.Time{}
				break
			}
			if winningState == nil || next.After(winningNext) || (next.Equal(winningNext) && reason == blockReasonCooldown && winningReason != blockReasonCooldown) {
				winningState = state
				winningReason = reason
				winningNext = next
			}
		}
		if matched {
			if winningState == nil {
				return
			}
			if isActiveModelStateQuotaCooldown(winningState, now) {
				c.QuotaCooldown++
				return
			}
			if !winningNext.IsZero() && winningNext.After(now) && isTemporaryOverloadError(modelStateBlockingError(winningState, candidate)) {
				c.TemporaryOverload++
				return
			}
			c.Other++
			return
		}
	}

	quotaExceeded := candidate.Quota.Exceeded
	if model == "" && len(candidate.ModelStates) > 0 && candidate.Quota.Reason != "credential_quota" && !unavailable {
		quotaExceeded = false
	}
	authBlocked, _, authNext := availabilityBlock(unavailable, quotaExceeded, candidate.NextRetryAfter, candidate.Quota.NextRecoverAt, now)
	if !authBlocked {
		return
	}
	if isActiveAuthQuotaCooldown(candidate, quotaExceeded, now) {
		c.QuotaCooldown++
		return
	}
	if !authNext.IsZero() && authNext.After(now) && isTemporaryOverloadError(authBlockingError(candidate)) {
		c.TemporaryOverload++
		return
	}
	c.Other++
}

// BlockingSummary returns an account-independent diagnostic only for mixed causes.
func (c CredentialBlockingSummary) BlockingSummary() string {
	if c.MixedReasons() == nil {
		return ""
	}
	parts := make([]string, 0, 4)
	if c.TemporaryOverload > 0 {
		parts = append(parts, fmt.Sprintf("temporary overload (%d)", c.TemporaryOverload))
	}
	if c.QuotaCooldown > 0 {
		parts = append(parts, fmt.Sprintf("quota cooldown (%d)", c.QuotaCooldown))
	}
	if c.Unauthorized > 0 {
		parts = append(parts, fmt.Sprintf("unauthorized (%d)", c.Unauthorized))
	}
	if c.Other > 0 {
		parts = append(parts, fmt.Sprintf("other (%d)", c.Other))
	}
	return strings.Join(parts, ", ")
}

// MixedReasons supplies a structured, optional transport field. Single-cause
// failures retain the legacy wire representation.
func (c CredentialBlockingSummary) MixedReasons() *CredentialBlockingSummary {
	found := false
	for _, count := range [...]int{c.TemporaryOverload, c.QuotaCooldown, c.Unauthorized, c.Other} {
		if count > 0 {
			if found {
				return &c
			}
			found = true
		}
	}
	return nil
}

// Describe appends a mixed-pool diagnostic without changing a host's error code.
func (c CredentialBlockingSummary) Describe(message string) string {
	if summary := c.BlockingSummary(); summary != "" && !strings.Contains(message, summary) {
		return message + " (blocked: " + summary + ")"
	}
	return message
}

func isActiveAuthForceQuotaCooldown(candidate *Auth, model string, now time.Time) bool {
	if candidate == nil {
		return false
	}
	if !isQuotaCooldownBlock(candidate, model, now) {
		return false
	}
	if candidate.quotaForceCooldownUntil.After(now) {
		return true
	}
	if candidate.Quota.Exceeded && !isNonQuotaChallengeReason(candidate.Quota.Reason) && candidate.Quota.NextRecoverAt.After(now) {
		return true
	}
	return false
}

func isActiveModelStateQuotaCooldown(state *ModelState, now time.Time) bool {
	if state == nil || state.Status == StatusDisabled {
		return false
	}
	if !isModelStateQuotaCooldown(state, now) {
		return false
	}
	if state.quotaForceCooldownUntil.After(now) {
		return true
	}
	if !state.Quota.Exceeded || isNonQuotaChallengeReason(state.Quota.Reason) {
		return false
	}
	if !state.Quota.NextRecoverAt.IsZero() {
		return state.Quota.NextRecoverAt.After(now)
	}
	return state.NextRetryAfter.After(now)
}

func isActiveAuthQuotaCooldown(candidate *Auth, quotaExceeded bool, now time.Time) bool {
	if candidate == nil || !quotaExceeded || isNonQuotaChallengeReason(candidate.Quota.Reason) {
		return false
	}
	if candidate.nonQuotaCooldownUntil.After(now) {
		return false
	}
	if !candidate.Quota.NextRecoverAt.IsZero() {
		if !candidate.Quota.NextRecoverAt.After(now) {
			return false
		}
		if candidate.NextRetryAfter.After(candidate.Quota.NextRecoverAt) && candidate.LastError != nil && !isQuotaCooldownLastError(candidate.LastError) {
			return false
		}
		return true
	}
	return candidate.NextRetryAfter.After(now)
}

func modelStateBlockingError(state *ModelState, candidate *Auth) error {
	if state != nil {
		if state.LastError != nil {
			return state.LastError
		}
		if msg := strings.TrimSpace(state.StatusMessage); msg != "" {
			return errors.New(msg)
		}
	}
	return authBlockingError(candidate)
}

func authBlockingError(candidate *Auth) error {
	if candidate == nil {
		return nil
	}
	if candidate.LastError != nil {
		return candidate.LastError
	}
	if msg := strings.TrimSpace(candidate.StatusMessage); msg != "" {
		return errors.New(msg)
	}
	return nil
}

func isTemporaryOverloadError(err error) bool {
	if err == nil {
		return false
	}
	code := strings.ToLower(strings.TrimSpace(errorCodeFromError(err)))
	switch code {
	case "server_is_overloaded", "overloaded_error", "service_unavailable_error", transientRateLimitErrorCode:
		return true
	case ErrorCodeAntigravityTOSPoolPaused:
		return false
	}
	status := statusCodeFromError(err)
	if status == 529 {
		return true
	}
	if status != 0 &&
		status != http.StatusTooManyRequests &&
		status != http.StatusInternalServerError &&
		status != http.StatusBadGateway &&
		status != http.StatusServiceUnavailable &&
		status != http.StatusGatewayTimeout {
		return false
	}
	lower := strings.ToLower(err.Error())
	for _, signal := range []string{
		"server_is_overloaded",
		"overloaded_error",
		"service_unavailable_error",
		"model_capacity_exhausted",
		"overloaded",
		"at capacity",
		"no capacity available",
	} {
		if strings.Contains(lower, signal) {
			return true
		}
	}
	return false
}

// Keep Error's public four-field layout unchanged for downstream unkeyed literals.
type authUnavailableError struct {
	cause           error
	base            *Error
	retryAfter      time.Duration
	blockingSummary string
}

func newAuthUnavailableError(next, now time.Time) error {
	return newAuthUnavailableErrorWithCauseAndSummary(next, now, nil, "")
}

func newAuthUnavailableErrorWithCause(next, now time.Time, cause error) error {
	return newAuthUnavailableErrorWithCauseAndSummary(next, now, cause, "")
}

func newAuthUnavailableErrorWithCauseAndSummary(next, now time.Time, cause error, blockingSummary string) error {
	err := &Error{Code: "auth_unavailable", Message: "no auth available"}
	blockingSummary = strings.TrimSpace(blockingSummary)
	if next.After(now) {
		err.HTTPStatus = http.StatusServiceUnavailable
		err.Retryable = true
		return &authUnavailableError{
			cause:           cause,
			base:            err,
			retryAfter:      next.Sub(now),
			blockingSummary: blockingSummary,
		}
	}
	if blockingSummary != "" {
		return &authUnavailableError{
			cause:           cause,
			base:            err,
			blockingSummary: blockingSummary,
		}
	}
	if cause != nil {
		return WithCause(err, cause)
	}
	return err
}

// AuthUnavailableBlockingSummary returns the mixed blocking reasons attached
// to a local or Home credential selection error.
func AuthUnavailableBlockingSummary(err error) string {
	if err == nil {
		return ""
	}
	var unavailable *authUnavailableError
	if errors.As(err, &unavailable) && unavailable != nil {
		return strings.TrimSpace(unavailable.blockingSummary)
	}
	var summarized interface{ BlockingSummary() string }
	if errors.As(err, &summarized) {
		return summarized.BlockingSummary()
	}
	return ""
}

func (e *authUnavailableError) Error() string {
	if e == nil || e.base == nil {
		return ""
	}
	baseText := e.base.Error()
	var parts []string
	if e.blockingSummary != "" && !strings.Contains(baseText, e.blockingSummary) {
		parts = append(parts, "blocked: "+e.blockingSummary)
	}
	if e.cause != nil {
		summary := ExtractUpstreamErrorSummary(e.cause.Error())
		if summary != "" && !strings.Contains(baseText, summary) {
			parts = append(parts, "last upstream error: "+summary)
		}
	}
	if len(parts) > 0 {
		return fmt.Sprintf("%s (%s)", baseText, strings.Join(parts, "; "))
	}
	return baseText
}

func (e *authUnavailableError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func (e *authUnavailableError) As(target any) bool {
	if e == nil {
		return false
	}
	if t, ok := target.(**Error); ok {
		*t = e.base
		return true
	}
	return false
}

func (e *authUnavailableError) Is(target error) bool {
	if e == nil {
		return target == nil
	}
	if target == e || target == e.base {
		return true
	}
	if other, ok := target.(*authUnavailableError); ok && other != nil {
		return e.base == other.base
	}
	if otherErr, ok := target.(*Error); ok && otherErr != nil {
		return e.base == otherErr
	}
	return false
}

func (e *authUnavailableError) StatusCode() int {
	if e == nil || e.base == nil {
		return 0
	}
	return e.base.HTTPStatus
}

func (e *authUnavailableError) IsRequestScoped() bool {
	if e == nil || e.base == nil {
		return false
	}
	return e.base.IsRequestScoped()
}

func (e *authUnavailableError) MarkRequestScoped() *Error {
	if e == nil || e.base == nil {
		return nil
	}
	return e.base.MarkRequestScoped()
}

func (e *authUnavailableError) MarshalJSON() ([]byte, error) {
	if e == nil || e.base == nil {
		return []byte("null"), nil
	}
	return json.Marshal(e.base)
}

// WithAuthError retains the trusted deadline and aggregate blocking summary when the handler enriches context.
func (e *authUnavailableError) WithAuthError(cause *Error) error {
	if e == nil {
		return cause
	}
	return &authUnavailableError{
		cause:           e.cause,
		base:            cause,
		retryAfter:      e.retryAfter,
		blockingSummary: e.blockingSummary,
	}
}

// Headers exposes only the locally computed recovery hint, never upstream headers.
func (e *authUnavailableError) Headers() http.Header {
	if e == nil {
		return nil
	}
	return safeRetryAfterHeader(e.retryAfter)
}

// poolCooldownTerminalError wraps a terminal upstream 429 when every eligible
// candidate credential for the requested model is blocked and at least one is
// in a timed cooldown. It keeps the upstream error text, body, status, and
// passthrough headers while marking the error as a model cooldown, exposing
// the pool's earliest recovery deadline via Retry-After, and reconciling
// existing numeric JSON reset fields (resets_at / resets_in_seconds) to that
// pool deadline.
type poolCooldownTerminalError struct {
	cause    error
	deadline time.Time
	// claudeCooldown and claudeSignals are set when every candidate is in a
	// Claude unified rate-limit cooldown; see claudeCooldownMetadataForAuths.
	claudeCooldown bool
	claudeSignals  map[string]string
}

func (e *poolCooldownTerminalError) Error() string {
	if e == nil || e.cause == nil {
		return ""
	}
	return rewritePoolCooldownResetBody(e.cause.Error(), e.deadline, time.Now())
}

func poolCooldownDeadlineUnixSeconds(deadline time.Time) int64 {
	unix := deadline.Unix()
	if deadline.Nanosecond() > 0 {
		unix++
	}
	return unix
}

func isPoolCooldownRootQuotaError(doc *ojson.Doc) bool {
	if doc == nil {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(doc.Get("type").String()), "usage_limit_reached") ||
		strings.EqualFold(strings.TrimSpace(doc.Get("error_type").String()), "usage_limit_reached") {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(doc.Get("code").String())) {
	case "usage_limit_reached", "subscription_sharing_usage_limit_exceeded":
		return true
	}
	return false
}

// PoolCooldownResetDeadline returns the authoritative pool cooldown recovery
// deadline carried by err when it represents a pool-wide cooldown terminal
// error (either a Home model_cooldown round exhaustion or a local
// poolCooldownTerminalError). Precedence matches SafeResponseHeaders.
func PoolCooldownResetDeadline(err error) (time.Time, bool) {
	if err == nil {
		return time.Time{}, false
	}
	var homeExhausted *homeRetryRoundExhaustedError
	if errors.As(err, &homeExhausted) && homeExhausted != nil {
		if homeExhausted.IsModelCooldown() && !homeExhausted.cooldownDeadline.IsZero() {
			return homeExhausted.cooldownDeadline, true
		}
		return time.Time{}, false
	}
	var poolCooldown *poolCooldownTerminalError
	if errors.As(err, &poolCooldown) && poolCooldown != nil && !poolCooldown.deadline.IsZero() {
		return poolCooldown.deadline, true
	}
	return time.Time{}, false
}

// ReconcilePoolCooldownResetDoc updates existing numeric resets_at and
// resets_in_seconds fields on doc (inside error, body.error, response.error,
// or a quota-typed root object) to reflect deadline relative to now. When a
// non-zero pool deadline has already elapsed, resets_at preserves that pool
// timestamp and resets_in_seconds is clamped to 0 rather than resurfacing a
// stale per-credential wait.
func ReconcilePoolCooldownResetDoc(doc *ojson.Doc, deadline, now time.Time) (bool, error) {
	if doc == nil || deadline.IsZero() {
		return false, nil
	}

	resetsAt := poolCooldownDeadlineUnixSeconds(deadline)
	resetsInSeconds := ceilRetryAfterSeconds(deadline.Sub(now))
	if resetsInSeconds < 0 {
		resetsInSeconds = 0
	}

	changed := false
	rewriteContainer := func(prefix string) error {
		resetsAtPath := "resets_at"
		resetsInPath := "resets_in_seconds"
		if prefix != "" {
			resetsAtPath = prefix + ".resets_at"
			resetsInPath = prefix + ".resets_in_seconds"
		}
		if node := doc.Get(resetsAtPath); node.Exists() && node.Type == ojson.Number {
			if errSet := doc.Set(resetsAtPath, resetsAt); errSet != nil {
				return errSet
			}
			changed = true
		}
		if node := doc.Get(resetsInPath); node.Exists() && node.Type == ojson.Number {
			if errSet := doc.Set(resetsInPath, resetsInSeconds); errSet != nil {
				return errSet
			}
			changed = true
		}
		return nil
	}

	for _, container := range []string{"error", "body.error", "response.error"} {
		if node := doc.Get(container); node.Exists() && node.IsObject() {
			if errRewrite := rewriteContainer(container); errRewrite != nil {
				return false, errRewrite
			}
		}
	}
	if isPoolCooldownRootQuotaError(doc) {
		if errRewrite := rewriteContainer(""); errRewrite != nil {
			return false, errRewrite
		}
	}

	return changed, nil
}

// rewritePoolCooldownResetBody updates existing numeric resets_at and
// resets_in_seconds fields inside JSON error envelopes to reflect the pool's
// earliest recovery deadline. It never adds missing fields, leaves non-numeric
// values and unrelated payloads untouched, and falls back to raw verbatim on
// any parse or write failure.
func rewritePoolCooldownResetBody(raw string, deadline, now time.Time) string {
	if deadline.IsZero() {
		return raw
	}
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) < 2 || trimmed[0] != '{' {
		return raw
	}
	if !strings.Contains(trimmed, `"resets_at"`) && !strings.Contains(trimmed, `"resets_in_seconds"`) {
		return raw
	}
	if !ojson.Valid(trimmed) {
		return raw
	}

	doc := ojson.NewDocString(trimmed)
	changed, errReconcile := ReconcilePoolCooldownResetDoc(doc, deadline, now)
	if errReconcile != nil || !changed {
		return raw
	}
	return doc.String()
}

func (e *poolCooldownTerminalError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func (e *poolCooldownTerminalError) As(target any) bool {
	if e == nil {
		return false
	}
	if t, ok := target.(**Error); ok {
		var base *Error
		if errors.As(e.cause, &base) && base != nil {
			*t = base
			return true
		}
	}
	return false
}

func (e *poolCooldownTerminalError) IsModelCooldown() bool {
	return e != nil && !e.deadline.IsZero()
}

func (e *poolCooldownTerminalError) StatusCode() int {
	if e == nil {
		return 0
	}
	return statusCodeFromError(e.cause)
}

func (e *poolCooldownTerminalError) RetryAfter() *time.Duration {
	if e == nil || e.deadline.IsZero() {
		return nil
	}
	remaining := time.Until(e.deadline)
	if remaining <= 0 {
		return nil
	}
	return &remaining
}

func (e *poolCooldownTerminalError) SafeResponseHeaders() http.Header {
	if e == nil || e.deadline.IsZero() {
		return nil
	}
	return safeRetryAfterHeader(time.Until(e.deadline))
}

func (e *poolCooldownTerminalError) Headers() http.Header {
	if e == nil || e.cause == nil {
		return nil
	}
	headers := e.causeHeaders()
	// The pool owns Retry-After, so Anthropic-Ratelimit-Unified-* headers from
	// the last attempt would describe one credential, not the pool. Drop them
	// and, when every candidate is in a Claude unified cooldown, describe the
	// pool the way the cooldown 429s that follow do, with a reset that matches
	// Retry-After.
	pooled := make(http.Header, len(headers))
	for key, values := range headers {
		if strings.HasPrefix(strings.ToLower(key), "anthropic-ratelimit-unified-") {
			continue
		}
		pooled[key] = append([]string(nil), values...)
	}
	if remaining := time.Until(e.deadline); e.claudeCooldown && remaining > 0 {
		newModelCooldownErrorForCandidates("", "claude", remaining, nil, true, e.claudeSignals).appendClaudeUnifiedHeaders(pooled)
	}
	if len(pooled) == 0 {
		return nil
	}
	return pooled
}

// causeHeaders returns the first non-empty headers the wrapped error carries.
func (e *poolCooldownTerminalError) causeHeaders() http.Header {
	if e == nil {
		return nil
	}
	for cur := e.cause; cur != nil; cur = errors.Unwrap(cur) {
		if carrier, ok := cur.(interface{ Headers() http.Header }); ok && carrier != nil {
			if hdr := carrier.Headers(); len(hdr) > 0 {
				return hdr
			}
		}
	}
	return nil
}

// poolRetryAfterError wraps a terminal upstream 502/503 failure whose
// client-visible Retry-After has been reconciled against the credential pool.
// When deadline is non-zero, SafeResponseHeaders advertises the pool's earliest
// recovery time instead of the last failed credential's Retry-After.
// When deadline is zero, HasTrustedRetryDeadline stays true while
// SafeResponseHeaders returns nil so a single failed credential's Retry-After
// is suppressed while healthy sibling credentials can serve retries immediately.
// Unlike poolCooldownTerminalError, it never marks IsModelCooldown().
type poolRetryAfterError struct {
	cause    error
	deadline time.Time
}

func (e *poolRetryAfterError) Error() string {
	if e == nil || e.cause == nil {
		return ""
	}
	return e.cause.Error()
}

func (e *poolRetryAfterError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func (e *poolRetryAfterError) As(target any) bool {
	if e == nil {
		return false
	}
	if t, ok := target.(**Error); ok {
		var base *Error
		if errors.As(e.cause, &base) && base != nil {
			*t = base
			return true
		}
	}
	return false
}

func (e *poolRetryAfterError) StatusCode() int {
	if e == nil {
		return 0
	}
	return statusCodeFromError(e.cause)
}

func (e *poolRetryAfterError) RetryAfter() *time.Duration {
	if e == nil || e.deadline.IsZero() {
		return nil
	}
	remaining := time.Until(e.deadline)
	if remaining <= 0 {
		return nil
	}
	return &remaining
}

func (e *poolRetryAfterError) SafeResponseHeaders() http.Header {
	if e == nil || e.deadline.IsZero() {
		return nil
	}
	return safeRetryAfterHeader(time.Until(e.deadline))
}

func (e *poolRetryAfterError) Headers() http.Header {
	if e == nil || e.cause == nil {
		return nil
	}
	for cur := e.cause; cur != nil; cur = errors.Unwrap(cur) {
		if carrier, ok := cur.(interface{ Headers() http.Header }); ok && carrier != nil {
			if hdr := carrier.Headers(); len(hdr) > 0 {
				return hdr
			}
		}
	}
	return nil
}

func parseRetryAfterHeaderValue(key, raw string, now time.Time) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	canonical := http.CanonicalHeaderKey(strings.TrimSpace(key))
	if canonical == "Retry-After-Ms" {
		if ms, errParse := strconv.ParseInt(raw, 10, 64); errParse == nil && ms > 0 {
			return time.Duration(ms) * time.Millisecond
		}
		if msFloat, errParse := strconv.ParseFloat(raw, 64); errParse == nil && msFloat > 0 {
			return time.Duration(msFloat * float64(time.Millisecond))
		}
		return 0
	}
	if canonical != "Retry-After" {
		return 0
	}
	if secs, errParse := strconv.ParseInt(raw, 10, 64); errParse == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if secsFloat, errParse := strconv.ParseFloat(raw, 64); errParse == nil && secsFloat > 0 {
		return time.Duration(secsFloat * float64(time.Second))
	}
	if when, errParse := http.ParseTime(raw); errParse == nil && when.After(now) {
		return when.Sub(now)
	}
	return 0
}

func extractEmbeddedRetryAfterDuration(body string, now time.Time) (time.Duration, bool) {
	body = strings.TrimSpace(body)
	if body == "" || !ojson.Valid(body) {
		return 0, false
	}
	var found bool
	var parsed time.Duration
	for _, path := range []string{"headers", "error.headers", "response.error.headers"} {
		headersNode := ojson.Get(body, path)
		if !headersNode.Exists() || !headersNode.IsObject() {
			continue
		}
		headersNode.ForEach(func(key, value ojson.Result) bool {
			canonical := http.CanonicalHeaderKey(strings.TrimSpace(key.String()))
			if canonical != "Retry-After" && canonical != "Retry-After-Ms" {
				return true
			}
			var val string
			switch value.Type {
			case ojson.String:
				val = strings.TrimSpace(value.String())
			case ojson.Number:
				val = strings.TrimSpace(value.Raw)
			default:
				return true
			}
			if val == "" {
				return true
			}
			found = true
			if d := parseRetryAfterHeaderValue(canonical, val, now); d > 0 && (parsed == 0 || d < parsed) {
				parsed = d
			}
			return true
		})
	}
	return parsed, found
}

func errorHasRetryAfterSignal(err error) bool {
	if err == nil {
		return false
	}
	if HasTrustedRetryDeadline(err) {
		return true
	}
	if retryAfter := retryAfterFromError(err); retryAfter != nil && *retryAfter > 0 {
		return true
	}
	var headerCarrier interface{ Headers() http.Header }
	if errors.As(err, &headerCarrier) && headerCarrier != nil {
		if hdr := headerCarrier.Headers(); hdr != nil {
			if strings.TrimSpace(hdr.Get("Retry-After")) != "" || strings.TrimSpace(hdr.Get("Retry-After-Ms")) != "" {
				return true
			}
		}
	}
	body := strings.TrimSpace(err.Error())
	var responseBody interface{ ResponseBody() []byte }
	if errors.As(err, &responseBody) && responseBody != nil && len(responseBody.ResponseBody()) > 0 {
		body = strings.TrimSpace(string(responseBody.ResponseBody()))
	}
	_, found := extractEmbeddedRetryAfterDuration(body, time.Now())
	return found
}

func errorRetryAfterHintDuration(err error, now time.Time) time.Duration {
	if err == nil {
		return 0
	}
	if retryAfter := retryAfterFromError(err); retryAfter != nil && *retryAfter > 0 {
		return *retryAfter
	}
	var headerCarrier interface{ Headers() http.Header }
	if errors.As(err, &headerCarrier) && headerCarrier != nil {
		if hdr := headerCarrier.Headers(); hdr != nil {
			if d := parseRetryAfterHeaderValue("Retry-After", hdr.Get("Retry-After"), now); d > 0 {
				return d
			}
			if d := parseRetryAfterHeaderValue("Retry-After-Ms", hdr.Get("Retry-After-Ms"), now); d > 0 {
				return d
			}
		}
	}
	body := strings.TrimSpace(err.Error())
	var responseBody interface{ ResponseBody() []byte }
	if errors.As(err, &responseBody) && responseBody != nil && len(responseBody.ResponseBody()) > 0 {
		body = strings.TrimSpace(string(responseBody.ResponseBody()))
	}
	if d, _ := extractEmbeddedRetryAfterDuration(body, now); d > 0 {
		return d
	}
	return 0
}

// trustedRetryAfterError annotates a terminal upstream rejection whose
// locally recorded cooldown deadline governs the client-visible Retry-After.
// The wrapped error keeps its own status, body, identity and retry hint; the
// hint stored here is the effective deadline computed when the result was
// recorded, so conflicting attempt headers never reach the client directly.
type trustedRetryAfterError struct {
	cause error
	// deadline is the recovery instant captured when the result was
	// recorded, so a terminal error revisited after waiting reports only
	// the remaining time and never re-advertises the full duration.
	deadline time.Time
}

func trustedRetryAfterHint(err error) *time.Duration {
	if trusted := trustedRetryAfterFromError(err); trusted != nil {
		return trusted
	}
	type retryAfterProvider interface {
		RetryAfter() *time.Duration
	}
	var rap retryAfterProvider
	if !errors.As(err, &rap) || rap == nil {
		return nil
	}
	retryAfter := rap.RetryAfter()
	if retryAfter == nil {
		return nil
	}
	value := *retryAfter
	return &value
}

func withTrustedRetryAfter(err error, retryAfter *time.Duration) error {
	if err == nil || retryAfter == nil || *retryAfter <= 0 {
		return err
	}
	if marked, ok := err.(*upstreamExecutionAttemptError); ok && marked != nil {
		return markUpstreamExecutionAttemptWithProviderAndID(withTrustedRetryAfter(unwrapUpstreamExecutionAttempt(err), retryAfter), upstreamAttemptProviderFromError(err), marked.attemptID)
	}
	if marked, ok := err.(*attemptProviderError); ok && marked != nil && marked.cause != nil {
		return markAttemptProvider(withTrustedRetryAfter(marked.cause, retryAfter), marked.provider)
	}
	if bootstrap, ok := err.(*streamBootstrapError); ok && bootstrap != nil {
		wrapped := withTrustedRetryAfter(bootstrap.cause, retryAfter)
		if wrapped == bootstrap.cause {
			return err
		}
		// Keep the same wrapper object so callers that already captured this
		// error (for example as the preferred upstream attempt) observe the
		// annotation instead of a stale pre-recording snapshot.
		copyBootstrap := *bootstrap
		copyBootstrap.cause = wrapped
		*bootstrap = copyBootstrap
		return bootstrap
	}
	if requestStop, ok := err.(requestStopError); ok {
		wrapped := withTrustedRetryAfter(requestStop.error, retryAfter)
		if wrapped == requestStop.error {
			return err
		}
		return requestStopError{error: wrapped}
	}
	var existing *trustedRetryAfterError
	if errors.As(err, &existing) && existing != nil {
		return err
	}
	return &trustedRetryAfterError{cause: err, deadline: time.Now().Add(*retryAfter)}
}

// annotateTrustedRetryAfterByHint trusts a positive hint extracted from the
// same error. Executor hints already carry the effective classification
// precedence (quota body reset, connection-limit zero, then Retry-After
// header); a later concurrent cooldown may only have extended the deadline,
// so a trusted annotation may under-report but never over-report recovery.
func annotateTrustedRetryAfterByHint(err error) error {
	if err == nil {
		return err
	}
	return withTrustedRetryAfter(err, trustedRetryAfterHint(err))
}

func (e *trustedRetryAfterError) Error() string {
	if e == nil || e.cause == nil {
		return ""
	}
	return e.cause.Error()
}

func (e *trustedRetryAfterError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func (e *trustedRetryAfterError) As(target any) bool {
	if e == nil {
		return false
	}
	if t, ok := target.(**Error); ok {
		var base *Error
		if errors.As(e.cause, &base) && base != nil {
			*t = base
			return true
		}
	}
	return false
}

func (e *trustedRetryAfterError) StatusCode() int {
	if e == nil {
		return 0
	}
	return statusCodeFromError(e.cause)
}

func (e *trustedRetryAfterError) RetryAfter() *time.Duration {
	if e == nil || e.deadline.IsZero() {
		return nil
	}
	remaining := time.Until(e.deadline)
	return &remaining
}

// HasTrustedRetryDeadline reports whether err carries a locally trusted
// recovery deadline, even after that deadline has passed. Header writers
// use it to keep a stale raw upstream Retry-After from resurfacing.
func HasTrustedRetryDeadline(err error) bool {
	if err == nil {
		return false
	}
	// An exhausted Home round owns the aggregate decision even when its
	// RetryAfter is nil (immediate / no hint), so raw passthrough stays
	// suppressed for the whole round.
	var exhausted *homeRetryRoundExhaustedError
	if errors.As(err, &exhausted) && exhausted != nil {
		return true
	}
	var unavailable *authUnavailableError
	if errors.As(err, &unavailable) && unavailable != nil && unavailable.retryAfter > 0 {
		return true
	}
	var cooldown *modelCooldownError
	if errors.As(err, &cooldown) && cooldown != nil && cooldown.resetIn > 0 {
		return true
	}
	// Every remaining safe-header carrier (Home busy, Home dispatch
	// cooldown, plugin-provided safe headers) outranks a raw passthrough
	// Retry-After as well.
	if SafeResponseHeaders(err).Get("Retry-After") != "" {
		return true
	}
	var poolCooldown *poolCooldownTerminalError
	if errors.As(err, &poolCooldown) && poolCooldown != nil && !poolCooldown.deadline.IsZero() {
		return true
	}
	var poolRetry *poolRetryAfterError
	if errors.As(err, &poolRetry) && poolRetry != nil {
		return true
	}
	var trusted *trustedRetryAfterError
	return errors.As(err, &trusted) && trusted != nil && !trusted.deadline.IsZero()
}

// trustedRetryAfterFromError reads the locally trusted deadline annotation
// only while it is still live. An expired annotation yields nil so callers
// fall back to the underlying provider hint instead of a stale deadline.
func trustedRetryAfterFromError(err error) *time.Duration {
	if err == nil {
		return nil
	}
	var poolCooldown *poolCooldownTerminalError
	if errors.As(err, &poolCooldown) && poolCooldown != nil {
		if remaining := poolCooldown.RetryAfter(); remaining != nil && *remaining > 0 {
			return remaining
		}
	}
	var poolRetry *poolRetryAfterError
	if errors.As(err, &poolRetry) && poolRetry != nil {
		if poolRetry.deadline.IsZero() {
			return nil
		}
		if remaining := poolRetry.RetryAfter(); remaining != nil && *remaining > 0 {
			return remaining
		}
	}
	var trusted *trustedRetryAfterError
	if errors.As(err, &trusted) && trusted != nil {
		if remaining := trusted.RetryAfter(); remaining != nil && *remaining > 0 {
			return remaining
		}
	}
	return nil
}

// Headers preserves any upstream response headers the wrapped error
// carries (for example a Codex websocket failure) so header passthrough
// keeps working; the trusted deadline still outranks them on write.
func (e *trustedRetryAfterError) Headers() http.Header {
	if e == nil || e.cause == nil {
		return nil
	}
	var carrier interface{ Headers() http.Header }
	if errors.As(e.cause, &carrier) && carrier != nil {
		return carrier.Headers()
	}
	return nil
}

// SafeResponseHeaders exposes only the locally trusted cooldown deadline.
func (e *trustedRetryAfterError) SafeResponseHeaders() http.Header {
	if e == nil || e.deadline.IsZero() {
		return nil
	}
	return safeRetryAfterHeader(time.Until(e.deadline))
}

// WithCause wraps an *Error with an underlying cause without changing the Error struct layout.
func WithCause(err *Error, cause error) error {
	if err == nil {
		return nil
	}
	if cause == nil {
		return err
	}
	return &errorWithCause{
		base:  err,
		cause: cause,
	}
}
