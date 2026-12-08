package auth

import (
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// RefreshPolicy holds provider-specific overrides, independent of a host's refresh lease.
type RefreshPolicy struct {
	mode string
	lead time.Duration
}

// RefreshPolicyForConfig reads provider refresh settings from the SDK configuration.
func RefreshPolicyForConfig(cfg *config.Config) RefreshPolicy {
	if cfg == nil {
		return RefreshPolicy{}
	}
	lead, _ := time.ParseDuration(cfg.Antigravity.RefreshLead)
	return RefreshPolicy{mode: strings.ToLower(strings.TrimSpace(cfg.Antigravity.RefreshMode)), lead: lead}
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

// NextTokenRefresh returns the next check based on the observed token lifetime.
func NextTokenRefresh(now, last, expiry time.Time, preferred time.Duration, lead *time.Duration) (time.Time, bool) {
	var next time.Time
	switch {
	case preferred > 0:
		if last.IsZero() {
			return now, true
		}
		next = last.Add(preferred)
		if !expiry.IsZero() && expiry.Add(-preferred).Before(next) {
			next = expiry.Add(-preferred)
		}
	case lead == nil:
		return time.Time{}, false
	case !expiry.IsZero():
		next = expiry.Add(-*lead)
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
