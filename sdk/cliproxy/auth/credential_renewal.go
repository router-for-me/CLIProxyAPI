package auth

import (
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
)

// CodexRefreshPatch is an immutable partition result shared by snapshots until commit.
type CodexRefreshPatch = codex.CredentialRefreshPatch

// RenewalSnapshot stores rejection identities without storing a second copy of
// the grant. A replacement token never inherits a previous token's rejection.
type RenewalSnapshot struct {
	RejectedOuter string `json:"rejected_outer,omitempty"`
	RejectedSIWC  string `json:"rejected_siwc,omitempty"`
	Failures      int    `json:"failures,omitempty"`
}

// RenewalSnapshot captures the state required by the next acquisition.
func (a *Auth) RenewalSnapshot() RenewalSnapshot {
	if a == nil {
		return RenewalSnapshot{}
	}
	return RenewalSnapshot{
		RejectedOuter: OAuthGrantFingerprint("", a.RejectedRefreshToken, "", ""),
		RejectedSIWC:  OAuthGrantFingerprint("", a.RejectedSIWCRefreshToken, "", ""),
		Failures:      a.RefreshFailures,
	}
}

// Restore binds persisted rejections to matching partitions on a fresh projection.
func (r RenewalSnapshot) Restore(a *Auth) {
	if a == nil {
		return
	}
	a.RefreshFailures = r.Failures
	a.RejectedRefreshToken, a.RejectedSIWCRefreshToken = "", ""
	if token := authRefreshToken(a); r.RejectedOuter != "" && r.RejectedOuter == OAuthGrantFingerprint("", token, "", "") {
		a.RejectedRefreshToken = token
	}
	if token := authSIWCTokenField(a, "refresh_token"); r.RejectedSIWC != "" && r.RejectedSIWC == OAuthGrantFingerprint("", token, "", "") {
		a.RejectedSIWCRefreshToken = token
	}
	a.RequiresSignIn = authHasAnyRejectedRefreshPartition(a)
	if !a.RequiresSignIn && (r.RejectedOuter != "" || r.RejectedSIWC != "") {
		// The old access-token expiry was a check for a rejected grant.
		// A replacement must be scheduled against its own lifetime.
		a.RefreshFailures = 0
		a.NextRefreshAfter = time.Time{}
		a.RefreshError = nil
	}
}

// AllRefreshGrantsRejected reports whether a fresh sign-in is required before
// another provider call can succeed. A healthy sibling may still rotate.
func (a *Auth) AllRefreshGrantsRejected() bool {
	return authHasUnchangedRejectedRefreshToken(a)
}

// ReconcileRenewal carries rejection state across a successful or partial
// rotation after merging the result with the authoritative credential.
func (a *Auth) ReconcileRenewal(previous *Auth, now time.Time) {
	if a == nil {
		return
	}
	a.RefreshFailures = 0
	applyPreservedRenewalState(previous, a, updateModeRefresh, now)
}

// codexRefreshErrors discards failures for grants replaced before commit.
func (a *Auth) codexRefreshErrors(previous *Auth) (outer, siwc error) {
	patch := a.CodexRefreshPatch
	if patch == nil {
		return nil, nil
	}
	outerApplied, siwcApplied := patch.AppliedPartitions(a.Metadata)
	if token := patch.FailedOuterRefreshToken(); token == "" ||
		(token == authRefreshToken(a) && (previous == nil || outerApplied || token == authRefreshToken(previous))) {
		outer = patch.OuterError()
	}
	if token := patch.FailedSIWCRefreshToken(); token == "" ||
		(token == authSIWCTokenField(a, "refresh_token") && (previous == nil || siwcApplied || token == authSIWCTokenField(previous, "refresh_token"))) {
		siwc = patch.SIWCError()
	}
	return outer, siwc
}

// CodexRefreshOutcome reports the active partition's outcome after a scoped
// merge. A sibling rotation alone cannot repair a rejected access token.
func (a *Auth) CodexRefreshOutcome() (refreshed bool, failure error) {
	if a == nil || a.CodexRefreshPatch == nil {
		return false, nil
	}
	outer, siwc := a.CodexRefreshPatch.AppliedPartitions(a.Metadata)
	outerErr, siwcErr := a.codexRefreshErrors(nil)
	if IsCodexUseSIWC(a) {
		return siwc, siwcErr
	}
	return outer, outerErr
}
