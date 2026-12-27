package auth

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
)

func responseBodyOrError(err error) string {
	if err == nil {
		return ""
	}
	type responseBodyProvider interface {
		ResponseBody() []byte
	}
	var provider responseBodyProvider
	if errors.As(err, &provider) && provider != nil {
		if body := strings.TrimSpace(string(provider.ResponseBody())); body != "" {
			return body
		}
	}
	return err.Error()
}

func structuredResponseBodyOrError(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	if ojson.Valid(unwrapGoogleRPCErrorObjectString(msg)) {
		return msg
	}
	if body := responseBodyOrError(err); body != "" && body != msg && ojson.Valid(unwrapGoogleRPCErrorObjectString(body)) {
		return body
	}
	return msg
}

// A 429 and even a credential-wide cooldown can describe temporary throttling.
// Only trust explicit provider classifications, never the human-readable summary.
func explicitQuotaExhaustion(err *Error) bool {
	if err == nil || err.Code == ErrorCodeTransientRateLimit || (err.HTTPStatus != 0 && err.HTTPStatus != http.StatusTooManyRequests) {
		return false
	}
	if quotaExhaustionCode(err.Code) {
		return true
	}
	msg := unwrapGoogleRPCErrorObjectString(err.Message)
	if !ojson.Valid(msg) {
		return false
	}
	body := ojson.Parse(msg)
	for _, path := range []string{"error", "body.error", "response.error"} {
		if node := body.Get(path); node.IsObject() {
			return quotaExhaustionObject(node)
		}
	}
	return quotaExhaustionObject(body)
}

func quotaExhaustionObject(node ojson.Result) bool {
	if quotaExhaustionCode(node.Get("code").String()) || quotaExhaustionCode(node.Get("type").String()) {
		return true
	}
	// Google RPC ErrorInfo distinguishes quota exhaustion from capacity
	// rejections sharing the same RESOURCE_EXHAUSTED status.
	for _, detail := range node.Get("details").Array() {
		if strings.TrimSpace(detail.Get("@type").String()) != "type.googleapis.com/google.rpc.ErrorInfo" {
			continue
		}
		switch strings.ToUpper(strings.TrimSpace(detail.Get("reason").String())) {
		case "QUOTA_EXHAUSTED",
			"QUOTA_ENDPOINT_EXHAUSTED",
			"QUOTA_PRODUCT_EXHAUSTED",
			"QUOTA_RECIPE_EXHAUSTED":
			return true
		}
	}
	return false
}

func quotaExhaustionCode(code string) bool {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "usage_limit_reached", "insufficient_quota", "credit_balance_exhausted",
		"organization_usage_limit_exceeded", "subscription_sharing_usage_limit_exceeded",
		"quota_exhausted", "quota_exceeded":
		return true
	}
	return false
}

// Match the active cooldown's scope. LastError on the credential can also
// describe a different model, and propagated sibling states can carry old errors.
func quotaExplicitlyExhausted(q QuotaState, fallbackErr *Error) bool {
	if q.ExplicitExhaustion {
		return true
	}
	if q.cooldownEvaluated {
		return false
	}
	return explicitQuotaExhaustion(fallbackErr)
}

func withinLegacyDeadlineTolerance(actual, expected time.Time) bool {
	diff := expected.Sub(actual)
	if diff < 0 {
		diff = -diff
	}
	return diff <= 2*time.Minute
}

// errorMatchesLegacyQuotaDeadline requires explicit deadline metadata in a
// pre-upgrade LastError that agrees with the restored quota deadline. Records
// with missing or mismatched reset metadata are ambiguous (a shorter failure
// may have overwritten LastError inside a longer ordinary cooldown) and stay retryable.
func errorMatchesLegacyQuotaDeadline(err *Error, updatedAt, deadline time.Time) bool {
	if err == nil || deadline.IsZero() {
		return false
	}
	msg := unwrapGoogleRPCErrorObjectString(err.Message)
	if !ojson.Valid(msg) {
		return false
	}
	body := ojson.Parse(msg)
	node := body
	for _, path := range []string{"error", "body.error", "response.error"} {
		if candidate := body.Get(path); candidate.IsObject() {
			node = candidate
			break
		}
	}
	matched := false
	if resetsAt := node.Get("resets_at"); resetsAt.Exists() {
		var ts time.Time
		switch resetsAt.Type {
		case ojson.Number:
			if v := resetsAt.Int(); v > 0 {
				ts = time.Unix(v, 0)
			}
		case ojson.String:
			raw := strings.TrimSpace(resetsAt.String())
			if parsed, parseErr := time.Parse(time.RFC3339Nano, raw); parseErr == nil {
				ts = parsed
			} else if parsed, parseErr := time.Parse(time.RFC3339, raw); parseErr == nil {
				ts = parsed
			} else if v, parseErr := strconv.ParseInt(raw, 10, 64); parseErr == nil && v > 0 {
				ts = time.Unix(v, 0)
			}
		}
		if ts.IsZero() || !withinLegacyDeadlineTolerance(ts, deadline) {
			return false
		}
		matched = true
	}
	if resetsIn := node.Get("resets_in_seconds"); resetsIn.Exists() {
		if updatedAt.IsZero() || resetsIn.Type != ojson.Number || resetsIn.Int() <= 0 {
			return false
		}
		ts := updatedAt.Add(time.Duration(resetsIn.Int()) * time.Second)
		if !withinLegacyDeadlineTolerance(ts, deadline) {
			return false
		}
		matched = true
	}
	for _, detail := range node.Get("details").Array() {
		detailType := strings.TrimSpace(detail.Get("@type").String())
		if detailType == "type.googleapis.com/google.rpc.RetryInfo" {
			rawDelay := strings.TrimSpace(detail.Get("retryDelay").String())
			if rawDelay == "" || updatedAt.IsZero() {
				continue
			}
			d, parseErr := time.ParseDuration(rawDelay)
			if parseErr != nil || d <= 0 || !withinLegacyDeadlineTolerance(updatedAt.Add(d), deadline) {
				return false
			}
			matched = true
		} else if detailType == "type.googleapis.com/google.rpc.ErrorInfo" {
			if rawTS := strings.TrimSpace(detail.Get("metadata.quotaResetTimeStamp").String()); rawTS != "" {
				parsed, parseErr := time.Parse(time.RFC3339Nano, rawTS)
				if parseErr != nil {
					parsed, parseErr = time.Parse(time.RFC3339, rawTS)
				}
				if parseErr != nil || !withinLegacyDeadlineTolerance(parsed, deadline) {
					return false
				}
				matched = true
			} else if rawDelay := strings.TrimSpace(detail.Get("metadata.quotaResetDelay").String()); rawDelay != "" && !updatedAt.IsZero() {
				d, parseErr := time.ParseDuration(rawDelay)
				if parseErr != nil || d <= 0 || !withinLegacyDeadlineTolerance(updatedAt.Add(d), deadline) {
					return false
				}
				matched = true
			}
		}
	}
	return matched
}

// legacyExplicitQuotaExhaustion backfills ExplicitExhaustion for pre-upgrade
// cooldown records only when LastError unambiguously matches the restored
// quota's scope and deadline. Ambiguous records remain retryable.
func legacyExplicitQuotaExhaustion(auth *Auth, record CooldownStateRecord, quota QuotaState, now time.Time) bool {
	if !quota.Exceeded || !quota.NextRecoverAt.After(now) || !explicitQuotaExhaustion(record.LastError) {
		return false
	}
	if record.NextRetryAfter.After(quota.NextRecoverAt) {
		return false
	}
	if record.NonQuotaCooldownUntil.After(now) && !record.NonQuotaCooldownUntil.Before(quota.NextRecoverAt) {
		return false
	}
	updatedAt := record.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = now
	}
	if !errorMatchesLegacyQuotaDeadline(record.LastError, updatedAt, quota.NextRecoverAt) {
		return false
	}
	model := strings.TrimSpace(record.Model)
	if model != "" {
		isWrapped := record.CredentialQuotaPropagated || strings.TrimSpace(quota.Reason) == "credential_quota"
		if isWrapped {
			if !record.AccountEventAt.IsZero() && record.ModelExecutedAt.After(record.AccountEventAt) {
				return false
			}
			if record.IndependentState != nil && explicitQuotaExhaustion(record.IndependentState.LastError) &&
				!record.IndependentState.Quota.NextRecoverAt.Equal(quota.NextRecoverAt) {
				return false
			}
		}
		return true
	}
	if auth == nil || len(auth.ModelStates) == 0 {
		return true
	}
	if strings.TrimSpace(quota.Reason) != "credential_quota" || isLegacyAggregatedAuthRecord(record, auth.ModelStates, now) {
		return false
	}
	// Auth-level LastError can be overwritten by an unrelated model-scoped failure.
	// Refuse backfill if any restored model state shows an explicit error at a
	// different deadline or a wrapped sibling at this deadline with a non-explicit error.
	for _, state := range auth.ModelStates {
		if state == nil {
			continue
		}
		if shadow := state.credentialQuotaShadow; shadow != nil &&
			explicitQuotaExhaustion(shadow.LastError) &&
			!shadow.Quota.NextRecoverAt.Equal(quota.NextRecoverAt) {
			return false
		}
		isWrapped := state.credentialQuotaPropagated || strings.TrimSpace(state.Quota.Reason) == "credential_quota"
		if !isWrapped {
			if explicitQuotaExhaustion(state.LastError) && !state.Quota.NextRecoverAt.Equal(quota.NextRecoverAt) {
				return false
			}
			continue
		}
		if state.Quota.Exceeded && state.Quota.NextRecoverAt.Equal(quota.NextRecoverAt) &&
			state.LastError != nil && !explicitQuotaExhaustion(state.LastError) {
			return false
		}
	}
	return true
}

func legacyIndependentExplicitQuotaExhaustion(record CooldownStateRecord, shadow *ModelState, now time.Time) bool {
	if shadow == nil || !shadow.Quota.Exceeded || !shadow.Quota.NextRecoverAt.After(now) {
		return false
	}
	if shadow.NextRetryAfter.After(shadow.Quota.NextRecoverAt) {
		return false
	}
	if record.IndependentNonQuotaCooldownUntil.After(now) && !record.IndependentNonQuotaCooldownUntil.Before(shadow.Quota.NextRecoverAt) {
		return false
	}
	updatedAt := shadow.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = record.UpdatedAt
	}
	if updatedAt.IsZero() {
		updatedAt = now
	}
	if !explicitQuotaExhaustion(shadow.LastError) || !errorMatchesLegacyQuotaDeadline(shadow.LastError, updatedAt, shadow.Quota.NextRecoverAt) {
		return false
	}
	return true
}

func modelQuotaControlsDeadline(state *ModelState, deadline, now time.Time) bool {
	if state == nil {
		return false
	}
	if state.Quota.Exceeded && state.Quota.NextRecoverAt.After(now) && !deadline.After(state.Quota.NextRecoverAt) {
		return quotaExplicitlyExhausted(state.Quota, state.LastError)
	}
	if shadow := state.credentialQuotaShadow; shadow != nil && shadow.Quota.Exceeded && shadow.Quota.NextRecoverAt.After(now) && !deadline.After(shadow.Quota.NextRecoverAt) {
		return quotaExplicitlyExhausted(shadow.Quota, shadow.LastError)
	}
	return false
}

func candidateQuotaExhausted(a *Auth, model string, deadline, now time.Time) bool {
	if a == nil {
		return false
	}
	state := existingModelState(a, model)
	if a.Quota.Reason == "credential_quota" && a.Quota.Exceeded && a.Quota.NextRecoverAt.After(now) {
		effectiveDeadline := laterTime(deadline, a.Quota.NextRecoverAt)
		if a.credentialRetryAfter.After(effectiveDeadline) {
			effectiveDeadline = a.credentialRetryAfter
		}
		if len(a.ModelStates) == 0 && a.NextRetryAfter.After(effectiveDeadline) {
			effectiveDeadline = a.NextRetryAfter
		}
		if state != nil && state.NextRetryAfter.After(effectiveDeadline) {
			effectiveDeadline = state.NextRetryAfter
		}
		if !effectiveDeadline.After(a.Quota.NextRecoverAt) {
			return quotaExplicitlyExhausted(a.Quota, a.LastError)
		}
		return modelQuotaControlsDeadline(state, effectiveDeadline, now)
	}
	if len(a.ModelStates) == 0 {
		effectiveDeadline := laterTime(deadline, laterTime(a.NextRetryAfter, a.credentialRetryAfter))
		return a.Quota.Exceeded && a.Quota.NextRecoverAt.After(now) && !effectiveDeadline.After(a.Quota.NextRecoverAt) && quotaExplicitlyExhausted(a.Quota, a.LastError)
	}
	if state == nil {
		return false
	}
	effectiveDeadline := laterTime(deadline, laterTime(state.NextRetryAfter, a.credentialRetryAfter))
	return modelQuotaControlsDeadline(state, effectiveDeadline, now)
}

// Typed capacity failures are timed blocks, but do not set Quota.Exceeded.
// In a mixed pool they keep the cooldown retryable at the earliest deadline.
type poolQuotaEvidence struct {
	exhausted int
	transient int
}

func (q *poolQuotaEvidence) record(a *Auth, model string, now time.Time, cooldown bool, next time.Time) {
	if a == nil || !next.After(now) {
		return
	}
	if cooldown {
		if candidateQuotaExhausted(a, model, next, now) {
			q.exhausted++
		}
	} else if hasTransientZeroWaitEligibility(a, model) {
		q.transient++
	}
}

func (q poolQuotaEvidence) isCooldown(total, cooldowns int) bool {
	return cooldowns == total || (q.exhausted > 0 && cooldowns+q.transient == total)
}

func resetSecondsForDuration(d time.Duration) int64 {
	if d <= 0 {
		return 0
	}
	seconds := int64(d / time.Second)
	if d%time.Second > 0 {
		seconds++
	}
	return seconds
}

// Keep the upstream reason and any provider-specific metadata on the first
// failed attempt. The pool can recover before the last credential does.
func quotaExhaustionResponse(raw string, deadline, now time.Time) string {
	var doc *ojson.Doc
	unwrapped := unwrapGoogleRPCErrorObjectString(raw)
	if ojson.Valid(unwrapped) && ojson.Get(unwrapped, "error").IsObject() {
		doc = ojson.NewDocString(unwrapped)
	} else {
		doc = ojson.NewDocString(`{"error":{}}`)
		_ = doc.Set("error.message", ExtractUpstreamErrorSummary(raw))
	}
	_ = doc.Set("error.type", "usage_limit_reached")
	_ = doc.Set("error.retryable", false)
	_ = doc.Set("error.resets_at", deadline.Unix())
	if doc.Get("error.resets_in_seconds").Exists() {
		_ = doc.Set("error.resets_in_seconds", resetSecondsForDuration(deadline.Sub(now)))
	}
	return doc.String()
}
