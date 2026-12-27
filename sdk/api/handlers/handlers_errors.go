package handlers

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"golang.org/x/net/context"
)

func statusFromError(err error) int {
	return clienterror.HTTPStatusFromError(err)
}

func isAuthSelectionUnavailable(err error) bool {
	if coreauth.IsExplicitSchedulerRejection(err) {
		return false
	}
	type modelCooldownMarker interface {
		IsModelCooldown() bool
	}
	var mcm modelCooldownMarker
	if errors.As(err, &mcm) && mcm != nil && mcm.IsModelCooldown() {
		return false
	}

	var authErr *coreauth.Error
	if !errors.As(err, &authErr) || authErr == nil {
		return false
	}
	code := strings.TrimSpace(authErr.Code)
	return code == "auth_not_found" || code == "auth_unavailable"
}

func enrichAuthSelectionError(err error, providers []string, model string) error {
	if err == nil || coreauth.IsExplicitSchedulerRejection(err) {
		return err
	}

	type modelCooldownMarker interface {
		IsModelCooldown() bool
	}
	var mcm modelCooldownMarker
	if errors.As(err, &mcm) && mcm != nil && mcm.IsModelCooldown() {
		return err
	}

	var authErr *coreauth.Error
	if !errors.As(err, &authErr) || authErr == nil {
		return err
	}

	code := strings.TrimSpace(authErr.Code)
	if code != "auth_not_found" && code != "auth_unavailable" {
		return err
	}

	providerText := strings.Join(providers, ",")
	if providerText == "" {
		providerText = "unknown"
	}
	modelText := strings.TrimSpace(model)
	if modelText == "" {
		modelText = "unknown"
	}

	baseMessage := strings.TrimSpace(authErr.Message)
	if baseMessage == "" {
		baseMessage = "no auth available"
	}

	cause := errors.Unwrap(err)
	for cause != nil {
		var innerAuthErr *coreauth.Error
		if !errors.As(cause, &innerAuthErr) || innerAuthErr != authErr {
			break
		}
		cause = errors.Unwrap(cause)
	}
	var upstreamSummary string
	if cause != nil {
		upstreamSummary = coreauth.ExtractUpstreamErrorSummary(cause.Error())
	}
	blockingSummary := coreauth.AuthUnavailableBlockingSummary(err)
	contextParts := make([]string, 0, 3)
	contextParts = append(contextParts, fmt.Sprintf("providers=%s, model=%s", providerText, modelText))
	if blockingSummary != "" && !strings.Contains(baseMessage, blockingSummary) {
		contextParts = append(contextParts, "blocked: "+blockingSummary)
	}
	if upstreamSummary != "" && !strings.Contains(baseMessage, upstreamSummary) {
		contextParts = append(contextParts, "last upstream error: "+upstreamSummary)
	}
	detail := fmt.Sprintf("%s (%s)", baseMessage, strings.Join(contextParts, "; "))

	// Clarify the most common alias confusion between Anthropic route names and internal provider keys.
	if strings.Contains(","+providerText+",", ",claude,") {
		detail += "; check Claude auth/key session and cooldown state via /v0/management/auth-files"
	}

	status := authErr.HTTPStatus
	if status <= 0 {
		status = http.StatusServiceUnavailable
	}

	enriched := &coreauth.Error{
		Code:       authErr.Code,
		Message:    detail,
		Retryable:  authErr.Retryable,
		HTTPStatus: status,
	}
	var carrier interface{ WithAuthError(*coreauth.Error) error }
	if errors.As(err, &carrier) && carrier != nil {
		return carrier.WithAuthError(enriched)
	}
	if coreauth.IsTerminalAuthError(err) {
		return coreauth.NewTerminalAuthError(enriched, cause)
	}
	if cause != nil {
		return coreauth.WithCause(enriched, cause)
	}
	return enriched
}

// IsCooldownError reports whether err represents a model-level or pool-level
// credential cooldown rejection.
func IsCooldownError(err error) bool {
	if err == nil {
		return false
	}
	type modelCooldownMarker interface {
		IsModelCooldown() bool
	}
	var mcm modelCooldownMarker
	if errors.As(err, &mcm) && mcm != nil && mcm.IsModelCooldown() {
		return true
	}
	var authErr *coreauth.Error
	if errors.As(err, &authErr) && authErr != nil && strings.EqualFold(strings.TrimSpace(authErr.Code), "model_cooldown") {
		return true
	}
	return false
}

// ResolveCooldownStatusCode maps a 429 cooldown status to the configured
// client-facing cooldown status code (routing.cooldown.status-code). The
// second return value reports whether the status was overridden to a non-429 code.
func (h *BaseAPIHandler) ResolveCooldownStatusCode(status int, err error) (int, bool) {
	if status != http.StatusTooManyRequests || !IsCooldownError(err) {
		return status, false
	}
	resolved := h.CurrentConfig().EffectiveCooldownStatusCode()
	return resolved, resolved != http.StatusTooManyRequests
}

// ApplyQuotaRetryHeaders applies the local pool decision after passthrough
// so no upstream header can reinstate a per-credential retry delay.
func ApplyQuotaRetryHeaders(headers, safe http.Header) {
	if safe.Get("X-Should-Retry") == "false" {
		headers.Del("Retry-After")
		headers.Del("Retry-After-Ms")
		headers.Set("X-Should-Retry", "false")
	}
}

// WriteErrorResponse writes an error message to the response writer using the HTTP status embedded in the message.
func (h *BaseAPIHandler) WriteErrorResponse(c *gin.Context, msg *interfaces.ErrorMessage) {
	status := http.StatusInternalServerError
	var errCause error
	if msg != nil {
		if msg.StatusCode > 0 {
			status = msg.StatusCode
		}
		errCause = msg.Error
	}
	status, statusOverridden := h.ResolveCooldownStatusCode(status, errCause)
	if msg != nil && msg.DirectResponse && !statusOverridden {
		h.writeDirectErrorResponse(c, status, msg)
		return
	}
	safe := coreauth.SafeResponseHeaders(errCause)
	for _, value := range safe.Values("Retry-After") {
		c.Writer.Header().Add("Retry-After", value)
	}
	if msg != nil && PassthroughHeadersEnabled(h.CurrentConfig()) {
		writeHeaders := func(headers http.Header, skipContentType bool) {
			for key, values := range headers {
				if len(values) == 0 || IsCPAReservedResponseHeader(key) {
					continue
				}
				canonicalKey := http.CanonicalHeaderKey(key)
				if skipContentType && canonicalKey == "Content-Type" {
					continue
				}
				// A locally trusted cooldown deadline outranks the raw upstream
				// Retry-After / Retry-After-Ms; keep the value written above.
				if coreauth.HasTrustedRetryDeadline(msg.Error) && (canonicalKey == "Retry-After" || canonicalKey == "Retry-After-Ms") {
					continue
				}
				c.Writer.Header().Del(key)
				for _, value := range values {
					c.Writer.Header().Add(key, value)
				}
			}
		}
		if msg.Addon != nil {
			writeHeaders(msg.Addon, false)
		}
		if msg.DirectResponse && len(msg.Headers) > 0 {
			writeHeaders(FilterUpstreamHeaders(msg.Headers), true)
		}
	}

	ApplyQuotaRetryHeaders(c.Writer.Header(), safe)
	errText := http.StatusText(status)
	if msg != nil && msg.DirectResponse && len(bytes.TrimSpace(msg.Body)) > 0 {
		errText = strings.TrimSpace(string(msg.Body))
	} else if msg != nil && msg.Error != nil {
		if v := strings.TrimSpace(msg.Error.Error()); v != "" {
			errText = v
		}
	}

	body := buildErrorResponseBodyWithError(status, errText, errCause, statusOverridden)
	// Append first to preserve upstream response logs, then drop duplicate payloads if already recorded.
	var previous []byte
	if existing, exists := c.Get("API_RESPONSE"); exists {
		if existingBytes, ok := existing.([]byte); ok && len(existingBytes) > 0 {
			previous = existingBytes
		}
	}
	appendAPIResponse(c, body)
	trimmedErrText := strings.TrimSpace(errText)
	trimmedBody := bytes.TrimSpace(body)
	if len(previous) > 0 {
		if (trimmedErrText != "" && bytes.Contains(previous, []byte(trimmedErrText))) ||
			(len(trimmedBody) > 0 && bytes.Contains(previous, trimmedBody)) {
			c.Set("API_RESPONSE", previous)
		}
	}

	if !c.Writer.Written() {
		c.Writer.Header().Set("Content-Type", "application/json")
	}
	c.Status(status)
	_, _ = c.Writer.Write(body)
}

func hasHeaderIgnoreCase(headers http.Header, target string) bool {
	for key, values := range headers {
		if strings.EqualFold(key, target) && len(values) > 0 {
			return true
		}
	}
	return false
}

func (h *BaseAPIHandler) writeDirectErrorResponse(c *gin.Context, status int, msg *interfaces.ErrorMessage) {
	var safe http.Header
	if msg != nil && msg.Error != nil {
		safe = coreauth.SafeResponseHeaders(msg.Error)
		if !hasHeaderIgnoreCase(msg.Headers, "Retry-After") {
			for _, value := range safe.Values("Retry-After") {
				c.Writer.Header().Add("Retry-After", value)
			}
		}
	}
	if msg != nil && msg.Addon != nil && PassthroughHeadersEnabled(h.CurrentConfig()) {
		for key, values := range FilterUpstreamHeaders(msg.Addon) {
			if len(values) == 0 || IsCPAReservedResponseHeader(key) || hasHeaderIgnoreCase(msg.Headers, key) {
				continue
			}
			canonicalKey := http.CanonicalHeaderKey(key)
			if coreauth.HasTrustedRetryDeadline(msg.Error) && (canonicalKey == "Retry-After" || canonicalKey == "Retry-After-Ms") {
				continue
			}
			c.Writer.Header().Del(key)
			for _, value := range values {
				c.Writer.Header().Add(key, value)
			}
		}
	}
	for key, values := range FilterUpstreamHeaders(msg.Headers) {
		if len(values) == 0 || IsCPAReservedResponseHeader(key) {
			continue
		}
		c.Writer.Header().Del(key)
		for _, value := range values {
			c.Writer.Header().Add(key, value)
		}
	}
	ApplyQuotaRetryHeaders(c.Writer.Header(), safe)
	body := bytes.Clone(msg.Body)
	appendAPIResponse(c, body)
	if !c.Writer.Written() && c.Writer.Header().Get("Content-Type") == "" {
		c.Writer.Header().Set("Content-Type", "application/json")
	}
	c.Status(status)
	_, _ = c.Writer.Write(body)
}

func (h *BaseAPIHandler) LoggingAPIResponseError(ctx context.Context, err *interfaces.ErrorMessage) {
	if h == nil || err == nil || ctx == nil {
		return
	}
	ginContext, ok := ctx.(*gin.Context)
	if !ok || ginContext == nil {
		ginContext, ok = ctx.Value("gin").(*gin.Context)
	}
	if ok && ginContext != nil {
		if apiResponseErrors, isExist := ginContext.Get("API_RESPONSE_ERROR"); isExist {
			if slicesAPIResponseError, isOk := apiResponseErrors.([]*interfaces.ErrorMessage); isOk {
				slicesAPIResponseError = append(slicesAPIResponseError, err)
				ginContext.Set("API_RESPONSE_ERROR", slicesAPIResponseError)
			}
		} else {
			// Create new response data entry
			ginContext.Set("API_RESPONSE_ERROR", []*interfaces.ErrorMessage{err})
		}
	}
}
