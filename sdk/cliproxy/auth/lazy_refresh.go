package auth

import (
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// RefreshPolicy is the host-managed refresh policy attached to a credential.
// It is provided by native plugin auth providers through pluginapi.AuthData.
type RefreshPolicy = pluginapi.AuthRefreshPolicy

// UsesLazyRefresh reports whether the credential opted into host-managed lazy refresh.
func (a *Auth) UsesLazyRefresh() bool {
	return a != nil && a.RefreshPolicy != nil && a.RefreshPolicy.Mode == pluginapi.AuthRefreshPolicyLazy
}

// LazyRefreshEligible reports whether an expired credential may enter the managed
// pre-execution freshness step instead of being rejected during selection.
// The policy itself asserts that the credential can be refreshed: a plugin may
// keep its refresh grant in provider-owned storage that the host never reads as
// a metadata token. Disabled, signed-out, and terminally rejected credentials
// stay blocked.
func (a *Auth) LazyRefreshEligible() bool {
	if !a.UsesLazyRefresh() || !a.RefreshPolicy.Valid() {
		return false
	}
	if a.Disabled || a.Status == StatusDisabled || a.RequiresSignIn {
		return false
	}
	if hasUnauthorizedAuthFailure(a) || authHasUnchangedRejectedRefreshToken(a) {
		return false
	}
	return true
}

// LazyRefreshDue reports whether the credential needs the pre-execution refresh
// step: its access token is missing, expired, or expires within the policy margin.
// A provider-declared NextRefreshAfter defers an early rotation while the current
// token is still valid; an expired token is refreshed regardless.
func (a *Auth) LazyRefreshDue(now time.Time) bool {
	if !a.LazyRefreshEligible() {
		return false
	}
	if authAccessToken(a) == "" {
		return true
	}
	expiry, known := a.AccessTokenExpirationTime()
	if !known || expiry.IsZero() {
		return false
	}
	if !expiry.After(now) {
		return true
	}
	if !a.NextRefreshAfter.IsZero() && now.Before(a.NextRefreshAfter) {
		return false
	}
	return !expiry.After(now.Add(a.RefreshPolicy.ExpiryMargin()))
}

// skipsScheduledRefresh reports whether proactive background rotation is
// disabled because the credential refreshes on demand instead.
func skipsScheduledRefresh(a *Auth) bool {
	return a != nil && a.UsesLazyRefresh()
}
