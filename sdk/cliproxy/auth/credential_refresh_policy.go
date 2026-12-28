package auth

import (
	"strings"
	"time"

	baseauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// RefreshPolicy holds provider-specific overrides, independent of a host's refresh lease.
type RefreshPolicy struct {
	SkipAntigravityTOS bool
	mode               string
	lead               time.Duration
}

// RefreshPolicyForConfig reads provider refresh settings from the SDK configuration.
func RefreshPolicyForConfig(cfg *config.Config) RefreshPolicy {
	if cfg == nil {
		return RefreshPolicy{}
	}
	lead, _ := time.ParseDuration(cfg.Antigravity.RefreshLead)
	return RefreshPolicy{SkipAntigravityTOS: cfg.Antigravity.SkipRefreshOnTOSViolation, mode: strings.ToLower(strings.TrimSpace(cfg.Antigravity.RefreshMode)), lead: lead}
}

// Background reports whether proactive refresh should be scheduled for the provider.
func (p RefreshPolicy) Background(provider string) bool {
	return !strings.EqualFold(provider, "antigravity") || p.mode != "lazy"
}

// Lead chooses the configured provider override or the registered provider's default.
func (p RefreshPolicy) Lead(provider string, fallback *time.Duration) *time.Duration {
	if p.lead > 0 && strings.EqualFold(provider, "antigravity") {
		lead := p.lead
		return &lead
	}
	return fallback
}

// AntigravityRequestTokenSafetyWindow is the minimum remaining token lifetime
// used at dispatch when no provider-specific lead was configured.
const AntigravityRequestTokenSafetyWindow = 5 * time.Minute

func (p RefreshPolicy) AntigravityRequestWindow() time.Duration {
	if p.lead > 0 {
		return p.lead
	}
	return AntigravityRequestTokenSafetyWindow
}

// AntigravityRequestTokenReady applies the executor's token lifetime check.
func (p RefreshPolicy) AntigravityRequestTokenReady(a *Auth, now time.Time) bool {
	if a == nil || AntigravityAccessToken(a) == "" {
		return false
	}
	expiry, ok := a.ExpirationTime()
	return ok && expiry.After(now.Add(p.AntigravityRequestWindow()))
}

// expiryRefreshDue returns the proactive refresh time for a token expiring at expiry
// with the requested lead window. When the previous refresh at last already left an
// unexpired token inside the lead window (for example, an upstream session cap that
// prevents exp from advancing), it backs off proportionally to the remaining lifetime
// at last instead of treating the token as immediately due again.
func expiryRefreshDue(last, expiry time.Time, lead time.Duration) time.Time {
	due := expiry.Add(-lead)
	if lead <= 0 || last.IsZero() || !expiry.After(last) || due.After(last) {
		return due
	}
	remaining := expiry.Sub(last)
	step := remaining / 2
	minStep := refreshIneffectiveBackoff
	if lead < minStep {
		minStep = lead
	}
	if step < minStep {
		step = minStep
	}
	if step > remaining {
		step = remaining
	}
	return last.Add(step)
}

// NextTokenRefresh returns the next check based on the observed token lifetime.
func NextTokenRefresh(now, last, expiry time.Time, preferred time.Duration, lead *time.Duration) (time.Time, bool) {
	var next time.Time
	switch {
	case preferred > 0:
		if last.IsZero() {
			return now, true
		}
		next = last.Add(preferred)
		if !expiry.IsZero() {
			if due := expiryRefreshDue(last, expiry, preferred); due.Before(next) {
				next = due
			}
		}
	case lead == nil:
		return time.Time{}, false
	case !expiry.IsZero():
		next = expiryRefreshDue(last, expiry, *lead)
	case !last.IsZero():
		next = last.Add(*lead)
	default:
		return now, true
	}
	if !next.After(now) {
		return now, true
	}
	return next, true
}

// TokenRefreshDue reports whether acquisition should start on this check.
func TokenRefreshDue(now, last, expiry time.Time, preferred time.Duration, lead *time.Duration) bool {
	if preferred <= 0 && lead != nil && *lead <= 0 {
		return !expiry.IsZero() && now.After(expiry)
	}
	next, scheduled := NextTokenRefresh(now, last, expiry, preferred, lead)
	return scheduled && !next.After(now)
}

// IsAntigravityTOSPayload recognizes a structured suspension in a provider response.
func IsAntigravityTOSPayload(status int, body string) bool {
	return isStructuredAntigravityTOSPayload(status, body)
}

// PluginRenewalMatcher reports whether a plugin can refresh this credential.
// Implementations must not mutate the credential or initiate a refresh.
type PluginRenewalMatcher interface {
	CanRefreshAuth(*Auth) bool
}

// RefreshCapabilities describes acquisition paths supplied by the host.
// A partial scheduling projection may omit tokens that exist in the full row.
type RefreshCapabilities struct {
	// RemoteRenewal is true on a client that delegates renewal to Home,
	// not on the Home process that owns the full credential.
	RemoteRenewal       bool
	PluginRenewal       PluginRenewalMatcher
	RuntimeEvaluator    bool
	AcquireMissingToken bool
	CheckUnknownExpiry  bool
	QuotaRevalidation   bool
	RetryBlocked        bool
}

// A scheduling index may omit the grant. Only SDK-created in-memory hints
// count; a boolean from a credential file cannot stand in for a refresh token.
type renewalHint bool

const (
	claudeRenewalHintKey = "claude_refresh_available"
	codexRenewalHintKey  = "codex_refresh_available"
)

func (a *Auth) hasRenewalHint(key string) bool {
	baseauth.MetadataMu.RLock()
	defer baseauth.MetadataMu.RUnlock()
	hint, _ := a.Metadata[key].(renewalHint)
	return bool(hint)
}

func (a *Auth) hasCodexRefreshGrant(now time.Time) bool {
	// Unlike Claude, the Codex executor does not accept the refreshToken alias.
	if authMetadataString(a, "refresh_token") != "" {
		return true
	}
	_, hasSIWC, _ := CodexSIWCNeedsRefresh(a, now)
	return hasSIWC
}

func (caps RefreshCapabilities) claudeRefreshUnavailable(a *Auth) bool {
	return a != nil && !caps.RemoteRenewal && !caps.RuntimeEvaluator &&
		strings.EqualFold(strings.TrimSpace(a.Provider), "claude") && authRefreshToken(a) == ""
}

func (caps RefreshCapabilities) codexRefreshUnavailable(a *Auth, now time.Time) bool {
	return a != nil && !caps.RemoteRenewal && !caps.RuntimeEvaluator &&
		strings.EqualFold(strings.TrimSpace(a.Provider), "codex") && !a.hasCodexRefreshGrant(now)
}

// CredentialRefreshCheck separates the next timer from a runtime evaluator,
// which must only run when the caller actually checks whether work is due.
type CredentialRefreshCheck struct {
	Next            time.Time
	EvaluateRuntime bool
}

// CredentialCheck resolves the next refresh from the credential, config and
// runtime override. An empty Next removes the credential from the refresh loop.
func (p RefreshPolicy) CredentialCheck(a *Auth, now time.Time, interval time.Duration, background bool, caps RefreshCapabilities) CredentialRefreshCheck {
	if a == nil || (background && !p.Background(a.Provider) && !caps.RetryBlocked) ||
		(p.SkipAntigravityTOS && hasAntigravityTOSViolation(a)) ||
		hasUnauthorizedAuthFailure(a) || hasDisabledInvalidGrantFailure(a) || hasClaudeAccountOnHoldDisabled(a) ||
		authDisallowsRefresh(a) || a.AuthKind() == AuthKindAPIKey {
		return CredentialRefreshCheck{}
	}
	// Only resolve plugin routes when the native grant and its projection are absent.
	missingGrant := caps.claudeRefreshUnavailable(a) && !a.hasRenewalHint(claudeRenewalHintKey) ||
		caps.codexRefreshUnavailable(a, now) && !a.hasRenewalHint(codexRenewalHintKey)
	if missingGrant && (caps.PluginRenewal == nil || !caps.PluginRenewal.CanRefreshAuth(a)) {
		return CredentialRefreshCheck{}
	}
	if !caps.RuntimeEvaluator && caps.QuotaRevalidation {
		if at, ok := DevinQuotaRevalidateAt(a, now); ok {
			return CredentialRefreshCheck{Next: laterTime(now, laterTime(at, a.NextRefreshAfter))}
		}
	}
	if a.NextRefreshAfter.After(now) {
		return CredentialRefreshCheck{Next: a.NextRefreshAfter}
	}
	if authHasUnchangedRejectedRefreshToken(a) {
		if a.HasValidAccessToken(now) {
			if exp, ok := a.AccessTokenExpirationTime(); ok && exp.After(now) {
				return CredentialRefreshCheck{Next: exp}
			}
			return CredentialRefreshCheck{}
		}
		if a.Disabled || a.Status == StatusDisabled {
			return CredentialRefreshCheck{}
		}
		return CredentialRefreshCheck{Next: now}
	}
	if a.AuthKind() == AuthKindAPIKey {
		return CredentialRefreshCheck{}
	}
	if interval <= 0 {
		interval = refreshCheckInterval
	}
	if caps.RuntimeEvaluator {
		return CredentialRefreshCheck{Next: now.Add(interval), EvaluateRuntime: true}
	}
	if caps.RetryBlocked {
		return CredentialRefreshCheck{Next: now}
	}
	if siwc, ok, _ := CodexSIWCNeedsRefresh(a, now); ok {
		if outer, has, _ := CodexOuterNeedsRefresh(a, now); has && outer.Before(siwc) {
			siwc = outer
		}
		return CredentialRefreshCheck{Next: laterTime(siwc, now)}
	}
	if caps.AcquireMissingToken || codexOuterMissingAccessToken(a) {
		return CredentialRefreshCheck{Next: now}
	}
	last := a.LastRefreshedAt
	if metaLast, ok := authLastRefreshTimestamp(a); ok && metaLast.After(last) {
		last = metaLast
	}
	expiry, _ := a.ExpirationTime()
	preferred := authPreferredInterval(a)
	var lead *time.Duration
	if preferred <= 0 {
		lead = p.Lead(a.Provider, ProviderRefreshLead(a.Provider, a.Runtime))
		if caps.CheckUnknownExpiry && expiry.IsZero() && lead != nil {
			return CredentialRefreshCheck{Next: now.Add(interval)}
		}
	}
	next, _ := NextTokenRefresh(now, last, expiry, preferred, lead)
	return CredentialRefreshCheck{Next: next}
}

func codexOuterMissingAccessToken(a *Auth) bool {
	if a == nil {
		return false
	}
	provider := strings.TrimSpace(a.Provider)
	if provider == "" {
		provider = authMetadataString(a, "type")
	}
	return strings.EqualFold(provider, "codex") && authRefreshToken(a) != "" && authOuterAccessToken(a) == ""
}

func (m *Manager) refreshCapabilities(a *Auth) RefreshCapabilities {
	caps := standaloneRefreshCapabilities(a)
	caps.RemoteRenewal = m.HomeEnabled()
	if m != nil && !caps.RemoteRenewal && !caps.RuntimeEvaluator && strings.EqualFold(authAttribute(a, AttributePluginOwned), "true") {
		m.pluginRefresherMu.RLock()
		caps.PluginRenewal = m.pluginRefresher
		m.pluginRefresherMu.RUnlock()
	}
	return caps
}

func standaloneRefreshCapabilities(a *Auth) RefreshCapabilities {
	if a == nil {
		return RefreshCapabilities{}
	}
	_, custom := a.Runtime.(RefreshEvaluator)
	return RefreshCapabilities{RuntimeEvaluator: custom, QuotaRevalidation: true, RetryBlocked: refreshRetryBlocked(a)}
}

func refreshRetryBlocked(a *Auth) bool {
	return a != nil && !a.Disabled && a.Status != StatusDisabled && a.Unavailable && a.RefreshError != nil &&
		!a.NextRefreshAfter.IsZero() && !a.RequiresSignIn && !isTerminalRefreshError(a, a.RefreshError)
}

// IsTerminalCredentialRefresh reports whether the credential needs fresh authorization.
func IsTerminalCredentialRefresh(a *Auth, err error) bool { return isTerminalRefreshError(a, err) }

// CodexGrantAvailability identifies the partitions a host can acquire. A managed
// execution node can request an acquisition without possessing the grant itself.
type CodexGrantAvailability struct {
	Outer, SIWC                 bool
	RejectedOuter, RejectedSIWC bool
}

// CodexGrantRefreshOptions describes the host and changes observed since its first read.
type CodexGrantRefreshOptions struct {
	ManagedByHome, Force, Explicit bool
	RotatedOuter, RotatedSIWC      bool
}

// CodexGrantRefreshPlan rechecks both partitions after reading authoritative storage.
// Explicit refreshes honor the SIWC server's earliest renewal time.
func CodexGrantRefreshPlan(a *Auth, now time.Time, opts CodexGrantRefreshOptions) CodexGrantAvailability {
	if a == nil {
		return CodexGrantAvailability{}
	}
	_, hasOuter, outer := CodexOuterNeedsRefresh(a, now)
	if opts.ManagedByHome && !hasOuter {
		hasOuter = true
		if exp, ok := a.OuterExpirationTime(); ok && !exp.IsZero() {
			due := expiryRefreshDue(codexOuterLastRefresh(a), exp, CodexOuterRefreshLead)
			outer = !due.After(now)
		}
	}
	_, hasSIWC, siwc := codexSIWCNeedsRefresh(a, now, opts.ManagedByHome)
	if opts.Force || (opts.Explicit && !opts.RotatedOuter) {
		outer = hasOuter
	}
	if opts.Force || (opts.Explicit && !opts.RotatedSIWC) {
		siwc = hasSIWC
	}
	if earliest, ok := a.SIWCEarliestRefreshTime(); ok && now.Before(earliest) {
		siwc = false
	}
	plan := CodexGrantAvailability{Outer: outer, SIWC: siwc}
	if outer && !opts.RotatedOuter && a.RejectedRefreshToken != "" && authRefreshToken(a) == strings.TrimSpace(a.RejectedRefreshToken) {
		plan.RejectedOuter = true
		plan.Outer = false
	}
	nested, _ := a.Metadata["siwc"].(map[string]any)
	token, _ := nested["refresh_token"].(string)
	if siwc && !opts.RotatedSIWC && a.RejectedSIWCRefreshToken != "" && strings.TrimSpace(token) == strings.TrimSpace(a.RejectedSIWCRefreshToken) {
		plan.RejectedSIWC = true
		plan.SIWC = false
	}
	return plan
}
