package auth

import (
	"context"
	"maps"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// CredentialCooldowns captures independent model and account cooldown layers for persistence.
func CredentialCooldowns(auth *Auth, now time.Time, coolingDisabled bool) []CooldownStateRecord {
	if auth == nil || auth.ID == "" || auth.Disabled || auth.Status == StatusDisabled {
		return nil
	}
	records := make([]CooldownStateRecord, 0, 1+len(auth.ModelStates))
	if record, ok := authCooldownStateRecord(auth, now); ok && (!coolingDisabled || isForceCooldownRecordAt(record, now)) {
		records = append(records, record)
	}
	for model, state := range auth.ModelStates {
		if record, ok := modelCooldownStateRecord(auth, model, state, now); ok && (!coolingDisabled || isForceCooldownRecordAt(record, now)) {
			records = append(records, record)
		}
	}
	sort.Slice(records, func(i, j int) bool {
		return records[i].Model < records[j].Model
	})
	return records
}

// CredentialResultPolicy contains the configuration that affects an execution outcome.
// Hosts resolve credential-specific overrides before entering their storage transaction.
type CredentialResultPolicy struct {
	CodexModelLevelCooling        bool
	DisableCooling                bool
	DevinModelLevelCooling        bool
	TransientErrorCooldownSeconds int
	// TransientProbe is set by hosts that enable the single-credential Codex
	// recovery policy and have verified that the scheduling pool qualifies.
	TransientProbe *CredentialTransientProbeFeedback
}

// CredentialTransientProbeFeedback carries admission facts for this result.
// The host verifies ownership of the one eligible recovery attempt.
type CredentialTransientProbeFeedback struct {
	// InferenceAttempt reports that the result came from a dispatched inference.
	InferenceAttempt bool
	// AdmittedProbe reports that this result owns the current probe admission.
	AdmittedProbe bool
	// HasRetryAfterHeader preserves opt-out even for an unparseable header.
	HasRetryAfterHeader bool
}

// CredentialScopedFailure resolves the reported scope against provider policy.
// Hosts can use it to order observations before applying a result.
func (p CredentialResultPolicy) CredentialScopedFailure(provider string, err *Error, reported bool) bool {
	return reported && !(p.DevinModelLevelCooling && strings.EqualFold(strings.TrimSpace(provider), "devin") &&
		statusCodeFromResult(err) == http.StatusTooManyRequests && !isForceCooldownError(err) && isDevinQuotaExhaustionMessage(err.Message))
}

// UsageFailure returns the classified execution failure for a usage record.
func (r Result) UsageFailure() coreusage.Failure {
	if r.Error == nil {
		return coreusage.Failure{}
	}
	return coreusage.Failure{
		StatusCode:      r.Error.HTTPStatus,
		Body:            r.Error.Message,
		Code:            r.Error.Code,
		CredentialScope: r.CredentialScope,
		RetryAfter:      r.RetryAfter,
		StateOnly:       r.stateOnly,
	}
}

// UsageFailureFromError applies the conductor's classification and configured rules
// while the provider's typed error and original response body are still available.
func UsageFailureFromError(provider string, err error, rules []config.RequestScopedErrorRule) coreusage.Failure {
	if err == nil {
		return coreusage.Failure{}
	}
	result := Result{
		Provider:        provider,
		Error:           resultErrorFromError(err),
		CredentialScope: isCredentialScopedError(err),
		RetryAfter:      retryAfterFromError(err),
	}
	// A locally detected truncation is not an upstream HTTP refusal. Keep its
	// diagnostic code in usage feedback even when a rule matches the public 502.
	if !isStreamTruncatedResultError(result.Error) {
		action, matched := MatchRequestScopedErrorRules(rules, err)
		applyRequestScopedActionToResult(err, action, matched, &result)
	}
	failure := result.UsageFailure()
	failure.Body = extractErrorBody(err)
	if failure.StatusCode == 0 {
		failure.StatusCode = clienterror.HTTPStatusFromError(err)
	}
	return failure
}

// TransientProbeDeadline reports the model's pending single-credential recovery
// probe. Hosts must also check model availability and serialize probe admission.
func TransientProbeDeadline(auth *Auth, model string) (time.Time, bool) {
	state := existingModelState(auth, model)
	if state == nil || state.transientProbeDelay == 0 {
		return time.Time{}, false
	}
	return state.NextRetryAfter, true
}

// ApplyCredentialResult applies the standalone availability rules to an exclusively
// owned credential. The caller owns identity/version fencing, counters, storage,
// and publication. Model is the host's already-resolved upstream state key.
// It returns the effective credential scope after provider overrides are applied.
// No hooks, network requests, registry changes or background jobs are triggered.
func ApplyCredentialResult(auth *Auth, result Result, now time.Time, policy CredentialResultPolicy) (credentialScope bool) {
	if auth == nil || now.IsZero() {
		return false
	}
	effect := applyCredentialResult(context.Background(), auth, result, result.Model, now, nil, policy, rejectsAccessToken(result), func() uint64 { return 0 })
	return effect.credentialScope
}

// RestoreCredentialCooldowns restores the SDK-private layers onto the host's current
// scheduling projection. Apply model records before the enclosing account record.
func RestoreCredentialCooldowns(auth *Auth, records []CooldownStateRecord, now time.Time, coolingDisabled bool) {
	restoreSelectedCooldowns(auth, records, now, coolingDisabled, false, false, nil)
}

// RestoreRefreshedCredentialCooldowns reinstates only layers that survive a
// successful grant rotation, including independent model and account forces.
func RestoreRefreshedCredentialCooldowns(auth *Auth, records []CooldownStateRecord, now time.Time) {
	restoreSelectedCooldowns(auth, records, now, false, true, true, nil)
}

func restoreSelectedCooldowns(auth *Auth, records []CooldownStateRecord, now time.Time, coolingDisabled, refreshed, projection bool, matches func(string) bool) {
	expiredWrap := projection && auth != nil && auth.Quota.Reason == "credential_quota" && !auth.Quota.NextRecoverAt.After(now)
	for i := range records {
		record := &records[i]
		if record.Model != "" && (matches == nil || matches(record.Model)) {
			if projection {
				restoreProjectedModel(auth, *record, now, refreshed, coolingDisabled)
			} else {
				restoreCredentialCooldown(auth, *record, now, refreshed, coolingDisabled, true)
			}
		}
	}
	for i := range records {
		if records[i].Model == "" {
			restoreCredentialCooldown(auth, records[i], now, refreshed, coolingDisabled, true)
		}
	}
	if expiredWrap {
		releaseCredentialQuota(auth, auth.Clone(), now, false)
	}
}

// ProjectedModelAvailability queries an owned scheduling header populated from
// a host snapshot. project must return an owned SDK state for each selected model.
func ProjectedModelAvailability[T any](base *Auth, states map[string]*T, records []CooldownStateRecord, project func(*T) *ModelState, model string, now time.Time) (bool, string, time.Time) {
	if base == nil {
		return ModelAvailability(nil, model, now)
	}
	if len(states) == 0 && len(records) == 0 {
		return ModelAvailability(base, model, now)
	}
	// Aggregate queries, expired account wraps and incomplete or legacy
	// snapshots must reconcile all siblings. A named lookup in a current
	// projection only needs its aliases and the independent account record.
	all := model == "" || (base.Quota.Reason == "credential_quota" && !base.Quota.NextRecoverAt.After(now)) ||
		(len(records) != 0 && base.LastError != nil && (base.LastError.HTTPStatus == http.StatusUnauthorized || strings.EqualFold(base.LastError.Code, "unauthorized")))
	for i := range records {
		r := &records[i]
		if (r.Model == "" && !r.ForceCooldownEvaluated) || (r.Model != "" && states[r.Model] == nil) {
			all = true
			break
		}
	}
	lookup := canonicalModelLookupKey(model)
	if UsesPublishedCredentialModels(base.Provider) {
		// Resolve against the complete snapshot before filtering out historical keys.
		// Keep the winning state and its cooldown records under the same lookup key.
		lookup = canonicalModelLookupKey(resolveAuthModelKeys(base, model, states, project).Current)
	}
	base.ModelStates = make(map[string]*ModelState)
	matches := func(key string) bool { return modelStateLookupKey(base, key) == lookup }
	var otherKey string
	hasOther := false
	for key, state := range states {
		if state == nil {
			continue
		}
		if !all && !matches(key) {
			otherKey, hasOther = key, true
			continue
		}
		base.ModelStates[key] = project(state)
	}
	if hasOther && (len(base.ModelStates) == 0 || len(records) != 0) {
		// An unknown model and a model-less credential have different fallback
		// rules. One sibling is sufficient for a named model lookup.
		base.ModelStates[otherKey] = &ModelState{Status: StatusActive}
	}
	if all {
		matches = nil
	}
	restoreSelectedCooldowns(base, records, now, false, false, true, matches)
	return ModelAvailability(base, model, now)
}

// EqualCredentialCooldowns compares persisted scheduling state independently of observation time.
func EqualCredentialCooldowns(a, b []CooldownStateRecord) bool {
	if len(a) != len(b) {
		return false
	}
	for i, left := range a {
		right := b[i]
		left.UpdatedAt = right.UpdatedAt
		if left.IndependentState != nil && right.IndependentState != nil {
			c := *left.IndependentState
			c.UpdatedAt = right.IndependentState.UpdatedAt
			left.IndependentState = &c
		}
		if !cooldownStateRecordEqual(left, right) ||
			!left.QuotaForceCooldownUntil.Equal(right.QuotaForceCooldownUntil) ||
			!left.IndependentQuotaForceCooldownUntil.Equal(right.IndependentQuotaForceCooldownUntil) ||
			!left.NonQuotaCooldownUntil.Equal(right.NonQuotaCooldownUntil) ||
			!left.IndependentNonQuotaCooldownUntil.Equal(right.IndependentNonQuotaCooldownUntil) ||
			!left.NonCapacityCooldownUntil.Equal(right.NonCapacityCooldownUntil) ||
			!left.IndependentNonCapacityCooldownUntil.Equal(right.IndependentNonCapacityCooldownUntil) ||
			!left.NonAuthNonQuotaCooldownUntil.Equal(right.NonAuthNonQuotaCooldownUntil) ||
			!left.IndependentNonAuthNonQuotaCooldownUntil.Equal(right.IndependentNonAuthNonQuotaCooldownUntil) ||
			!left.NonAuthNonCapacityCooldownUntil.Equal(right.NonAuthNonCapacityCooldownUntil) ||
			!left.IndependentNonAuthNonCapacityCooldownUntil.Equal(right.IndependentNonAuthNonCapacityCooldownUntil) ||
			!left.TransientNotFoundUntil.Equal(right.TransientNotFoundUntil) ||
			!left.IndependentTransientNotFoundUntil.Equal(right.IndependentTransientNotFoundUntil) ||
			!left.NonTransientNotFoundUntil.Equal(right.NonTransientNotFoundUntil) ||
			!cooldownErrorEqual(left.NonTransientNotFoundError, right.NonTransientNotFoundError) ||
			!left.IndependentNonTransientNotFoundUntil.Equal(right.IndependentNonTransientNotFoundUntil) ||
			!cooldownErrorEqual(left.IndependentNonTransientNotFoundError, right.IndependentNonTransientNotFoundError) {
			return false
		}
	}
	return true
}

// SkipsCredentialCooldown reports outcomes that carry diagnostics only.
func SkipsCredentialCooldown(err *Error) bool { return shouldSkipCredentialCooldown(err) }

// IsRequestScopedFeedback identifies failures hosts can count without changing
// credential state, including reports from clients that omitted the scope code.
func IsRequestScopedFeedback(err *Error) bool {
	if err == nil || isForceCooldownError(err) {
		return false
	}
	return err.IsRequestScoped() || err.HTTPStatus == http.StatusMethodNotAllowed || isRequestScopedNotFoundResultError(err)
}

// IsModelSupportFailure reports errors that suspend a model on this credential.
func IsModelSupportFailure(err *Error) bool { return isModelSupportResultError(err) }

// ResultPolicyForConfig projects the SDK configuration used by a control plane.
func ResultPolicyForConfig(cfg *config.Config) CredentialResultPolicy {
	if cfg == nil {
		return CredentialResultPolicy{}
	}
	return CredentialResultPolicy{
		DisableCooling:                cfg.DisableCooling,
		TransientErrorCooldownSeconds: cfg.TransientErrorCooldownSeconds,
		DevinModelLevelCooling:        cfg.Devin.ModelLevelCooling,
		CodexModelLevelCooling:        cfg.Codex.ModelLevelCooling,
	}
}

// QuotaRecoveryWindow predicts a model 429 deadline without applying an outcome.
// A provider hint leaves the exponential backoff level unchanged. An active
// window may be extended, but concurrent reports cannot shorten or escalate it.
func QuotaRecoveryWindow(q QuotaState, at time.Time, retry *time.Duration) (time.Time, int) {
	if retry == nil {
		return quotaCooldownAfterFailure(q, at)
	}
	next := at.Add(max(*retry, minQuotaCooldownFloor)).Round(0)
	if q.NextRecoverAt.After(next) {
		next = q.NextRecoverAt
	}
	return next, q.BackoffLevel
}

// ClearDisabledCredentialCooldowns applies a cooling-policy change to an owned snapshot.
func ClearDisabledCredentialCooldowns(a *Auth, now time.Time) bool {
	return a != nil && clearDisabledCooldownStateForAuth(a, now)
}

// ReleaseCredentialQuota removes an account-level quota and restores independent model failures.
func ReleaseCredentialQuota(a *Auth, now time.Time) bool {
	if a == nil || a.Quota.Reason != "credential_quota" {
		return false
	}
	releaseCredentialQuota(a, a.Clone(), now, false)
	return true
}

// CloneCredentialCooldowns copies a snapshot, including its nested model states.
func CloneCredentialCooldowns(records []CooldownStateRecord) []CooldownStateRecord {
	if len(records) == 0 {
		return nil
	}
	out := make([]CooldownStateRecord, len(records))
	for i, rec := range records {
		rec.NonQuota = rec.NonQuota.clone()
		rec.LastError = cloneError(rec.LastError)
		rec.NonAuthCredentialLastError = cloneError(rec.NonAuthCredentialLastError)
		rec.NonTransientNotFoundError = cloneError(rec.NonTransientNotFoundError)
		rec.IndependentNonTransientNotFoundError = cloneError(rec.IndependentNonTransientNotFoundError)
		rec.IndependentState = rec.IndependentState.Clone()
		rec.Quota = rec.Quota.Clone()
		rec.CooldownSignals = maps.Clone(rec.CooldownSignals)
		rec.IndependentCooldownSignals = maps.Clone(rec.IndependentCooldownSignals)
		out[i] = rec
	}
	return out
}

// CredentialRetryWindowActive reports a credential-wide retry window, including
// one covering a model with no failure state of its own.
func CredentialRetryWindowActive(quota QuotaState, records []CooldownStateRecord, now time.Time) bool {
	if quota.Exceeded && quota.Reason == "credential_quota" && quota.NextRecoverAt.After(now) {
		return true
	}
	for _, record := range records {
		if record.Model == "" && record.CredentialRetryAfter.After(now) {
			return true
		}
	}
	return false
}

// LegacyRequestCooldown identifies a resettable request-error deadline on
// snapshots predating independent cooldown layers. A quota-owned deadline
// and a forced cooldown must survive an ordinary request-error reset.
func LegacyRequestCooldown(last *Error, quota QuotaState, retry time.Time) bool {
	if retry.IsZero() || (quota.Exceeded && retry.Equal(quota.NextRecoverAt)) || (last != nil && last.Code == ErrorCodeForceCooldown) {
		return false
	}
	if statusCodeFromResult(last) == 0 {
		return !quota.Exceeded
	}
	return LegacyRequestCooldownStatus(statusCodeFromResult(last))
}

// LegacyRequestCooldownStatus distinguishes historical retry failures from
// independent account state when the stored deadline has already been reset.
func LegacyRequestCooldownStatus(status int) bool {
	switch status {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusPaymentRequired,
		http.StatusForbidden, http.StatusNotFound, http.StatusUnprocessableEntity:
		return true
	}
	return isTransientCooldownStatus(status)
}

// Only transient upstream errors honor the reported retry delay on the
// generic failure path. Keep model, account and legacy snapshots aligned.
func isTransientCooldownStatus(status int) bool {
	switch status {
	case http.StatusRequestTimeout, http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout, 520, 521, 522, 523, 524, 525, 526:
		return true
	}
	return false
}

// DevinSessionToken resolves the same session identity for quota and execution.
// Older stored grants can use the OAuth access-token aliases.
func DevinSessionToken(a *Auth) string {
	if a == nil {
		return ""
	}
	for _, field := range []string{"api_key", "session_token", "token"} {
		if token := strings.TrimSpace(a.Attributes[field]); token != "" {
			return token
		}
	}
	for _, field := range []string{"api_key", "session_token", "access_token", "accessToken"} {
		if value, ok := a.Metadata[field].(string); ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// SchedulingMetadata returns an independent allowlist of the common fields
// needed by a scheduling index. Never copy provider secrets into this view.
func (a *Auth) SchedulingMetadata() map[string]any {
	out := make(map[string]any, 4)
	if a == nil {
		return out
	}
	if strings.TrimSpace(a.Attributes[AttributeAuthKind]) == "" {
		if kind := a.AuthKind(); kind != "" {
			out[AttributeAuthKind] = kind
		}
	}
	if requestRetry, ok := a.RequestRetryOverride(); ok {
		out["request_retry"] = requestRetry
	}
	for _, key := range []string{"request_scoped_errors", "request-scoped-errors"} {
		if rules := a.Metadata[key]; rules != nil {
			out["request_scoped_errors"] = cloneMetadataValue(rules)
			break
		}
	}
	if AuthWebsocketsEnabled(a) {
		out["websockets"] = true
	}
	if weight, ok := a.Metadata[AttributeWeight]; ok {
		out[AttributeWeight] = weight
	}
	switch strings.ToLower(strings.TrimSpace(a.Provider)) {
	case "claude":
		if authRefreshToken(a) != "" {
			out[claudeRenewalHintKey] = renewalHint(true)
		}
	case "codex":
		if a.hasCodexRefreshGrant(time.Now()) {
			out[codexRenewalHintKey] = renewalHint(true)
		}
	case "antigravity":
		if hasAntigravityTOSViolation(a) {
			out[antigravityTOSViolationMetaKey] = true
		}
		if scope := AntigravityAICodeScope(a.Metadata); scope != AICodeScopeUnknown {
			out["aicode_scope_granted"] = scope == AICodeScopeGranted
		}
		if project := ResolveAntigravityAICodeQuotaProject(a); project != "" {
			out["quota_project"] = project
		}
		// Preserve the catalog identity verbatim. Trimming control characters
		// could also turn an invalid quota fallback into a valid project.
		for _, key := range []string{"project_id", "projectId", "project"} {
			if value, ok := a.Metadata[key].(string); ok && value != "" {
				out[key] = value
			}
		}
		for _, key := range []string{"base_url", "user_agent", "auth_mode", "authMode"} {
			if value, ok := a.Metadata[key].(string); ok && strings.TrimSpace(value) != "" {
				out[key] = strings.TrimSpace(value)
			}
		}
	}
	return out
}
