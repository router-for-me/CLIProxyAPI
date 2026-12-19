package auth

import (
	"context"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
)

func TestBindCodexSIWCReconcilesRenewalRecovery(t *testing.T) {
	for _, tc := range []struct {
		name          string
		outerRejected bool
		siwcRejected  bool
		disabled      bool
		quotaBlocked  bool
	}{
		{name: "stale SIWC rejection", siwcRejected: true},
		{name: "unchanged outer rejection", outerRejected: true},
		{name: "both partitions rejected", outerRejected: true, siwcRejected: true},
		{name: "disabled remains disabled", siwcRejected: true, disabled: true},
		{name: "quota remains blocked", siwcRejected: true, quotaBlocked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, base, path, _ := setupSIWCBinding(t, "recovery.json")
			future := time.Now().Add(24 * time.Hour)
			if tc.disabled {
				disk := readBindingDisk(t, path)
				disk["disabled"] = true
				if err := codex.WriteJSONFileAtomic(path, disk); err != nil {
					t.Fatal(err)
				}
			}
			m.mu.Lock()
			a := m.auths[base.ID]
			a.RequiresSignIn = true
			a.RefreshError = &Error{Code: "refresh_token_reused", Message: "synthetic rejected grant"}
			a.RenewalEventAt = time.Now().Add(-time.Hour)
			if tc.outerRejected {
				a.RejectedRefreshToken = "outer-refresh"
			}
			if tc.siwcRejected {
				a.RejectedSIWCRefreshToken = "old-siwc-refresh"
			}
			if tc.disabled {
				a.Disabled = true
				a.Status = StatusDisabled
			}
			if tc.quotaBlocked {
				a.Quota = QuotaState{Exceeded: true, Reason: "credential_quota", NextRecoverAt: future}
				a.Unavailable = true
				a.NextRetryAfter = future
			}
			m.mu.Unlock()
			got, err := m.BindCodexSIWC(context.Background(), base.ID, base.RegistrationEpoch, "account", bindingTokens("new-grant"))
			if err != nil {
				t.Fatal(err)
			}
			if !IsCodexUseSIWC(got) || authSIWCTokenField(got, "refresh_token") != "new-grant-refresh" {
				t.Fatal("fresh binding was not adopted")
			}
			if got.RequiresSignIn != tc.outerRejected {
				t.Fatalf("RequiresSignIn=%v, want %v", got.RequiresSignIn, tc.outerRejected)
			}
			if got.RejectedSIWCRefreshToken != "" {
				t.Fatal("replaced SIWC grant retained its rejection")
			}
			if tc.outerRejected {
				if got.RejectedRefreshToken != "outer-refresh" || got.RefreshError == nil {
					t.Fatal("unrepaired outer grant lost its rejection")
				}
			} else if got.RefreshError != nil || !got.RenewalEventAt.IsZero() {
				t.Fatal("stale renewal error survived successful binding")
			}
			if got.Disabled != tc.disabled || (tc.disabled && got.Status != StatusDisabled) {
				t.Fatal("binding changed disabled state")
			}
			if tc.quotaBlocked && (!got.Quota.Exceeded || !got.Quota.NextRecoverAt.Equal(future) || !got.Unavailable) {
				t.Fatal("binding cleared quota state")
			}
			if got.RenewalVerified {
				t.Fatal("login must not claim subsequent renewal was verified")
			}
		})
	}
}
