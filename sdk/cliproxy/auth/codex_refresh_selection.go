package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	codex "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
)

// ResolveStoreRefreshJournal resolves the authoritative refresh journal for auth from store. When store implements RefreshJournalFor, resolver errors fail closed as a pre-send error so refreshes never fall back to an uncoordinated journal.
func ResolveStoreRefreshJournal(store Store, auth *Auth) (codex.RefreshJournal, error) {
	if store == nil {
		return nil, nil
	}
	if resolver, okResolver := store.(interface {
		RefreshJournalFor(*Auth) (codex.RefreshJournal, error)
	}); okResolver {
		journal, errJournal := resolver.RefreshJournalFor(auth)
		if errJournal != nil {
			return nil, fmt.Errorf("resolve credential refresh journal: %w", &codex.RefreshPreSendError{Stage: "journal-resolve", Cause: errJournal})
		}
		return journal, nil
	}
	if journal, okJournal := store.(codex.RefreshJournal); okJournal {
		return journal, nil
	}
	return nil, nil
}

// isPendingRefreshOutcomeError reports whether err comes from a refresh journal stage where the grant remains eligible for recovery without replaying a claimed upstream OAuth exchange (a peer holds the claim with a pending or unreadable receipt, claiming or releasing a pre-send claim failed transiently, or persisting a receipt acknowledgement failed with no upstream exchange error joined alongside it).
func isPendingRefreshOutcomeError(err error) bool {
	var outcome *codex.RefreshOutcomeUnknownError
	if errors.As(err, &outcome) && outcome != nil {
		switch outcome.Stage {
		case "pending", "receipt-read", "claim", "claim-release":
			return true
		case "receipt-write":
			return !hasJoinedSiblingError(err, outcome)
		}
	}
	var authErr *Error
	return errors.As(err, &authErr) && authErr != nil && authErr.Code == "refresh_outcome_unknown" && authErr.Retryable
}

func hasJoinedSiblingError(err error, target *codex.RefreshOutcomeUnknownError) bool {
	if err == nil || target == nil {
		return false
	}
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		subs := multi.Unwrap()
		hasTarget := false
		nonNil := 0
		for _, sub := range subs {
			if sub == nil {
				continue
			}
			nonNil++
			if errors.Is(sub, target) {
				hasTarget = true
			}
		}
		if hasTarget && nonNil > 1 {
			return true
		}
		for _, sub := range subs {
			if hasJoinedSiblingError(sub, target) {
				return true
			}
		}
		return false
	}
	if single, ok := err.(interface{ Unwrap() error }); ok {
		return hasJoinedSiblingError(single.Unwrap(), target)
	}
	return false
}

// refreshAccessError keeps an expired access token blocked without turning an
// uncertain refresh exchange into evidence of an upstream access-token rejection.
// wasTerminalUnauthorized describes the state before applying this refresh result.
func refreshAccessError(auth *Auth, message string, accessTokenRejected, wasTerminalUnauthorized bool) *Error {
	if auth != nil && refreshAccessErrorKeepsOutcome(auth.Provider) &&
		!accessTokenRejected && !wasTerminalUnauthorized &&
		(auth.RejectedAccessToken == "" || auth.RejectedAccessToken != authAccessToken(auth)) &&
		auth.RefreshError != nil && auth.RefreshError.Code == "refresh_outcome_unknown" {
		outcome := cloneError(auth.RefreshError)
		if outcome.HTTPStatus == http.StatusUnauthorized {
			// A diagnostic 401 must not turn this recovery state into access rejection.
			outcome.HTTPStatus = http.StatusServiceUnavailable
		}
		return outcome
	}
	return &Error{Code: "unauthorized", Message: message, HTTPStatus: http.StatusUnauthorized}
}

// refreshAccessErrorKeepsOutcome reports whether the provider journals refresh
// grants, so an unknown refresh outcome needs recovery rather than sign-in.
func refreshAccessErrorKeepsOutcome(provider string) bool {
	provider = strings.TrimSpace(provider)
	return strings.EqualFold(provider, "codex") || strings.EqualFold(provider, "claude")
}

// codexRefreshMissingAccessForRequest keeps model-level availability from
// admitting a missing token while its grant still requires recovery.
func codexRefreshMissingAccessForRequest(ctx context.Context, auth *Auth, headers ...http.Header) bool {
	if !strings.EqualFold(strings.TrimSpace(auth.Provider), "codex") || !auth.RequiresSignIn ||
		auth.RefreshError == nil || auth.RefreshError.Code != "refresh_outcome_unknown" {
		return false
	}
	return authAccessTokenForRequest(ctx, auth, headers...) == ""
}

// codexRefreshUnavailableForRequest lets a request use a healthy outer token
// while SIWC requires recovery. Ordinary cooldowns and model failures still apply.
func codexRefreshUnavailableForRequest(ctx context.Context, auth *Auth, now time.Time, headers ...http.Header) bool {
	if !auth.Unavailable || !strings.EqualFold(strings.TrimSpace(auth.Provider), "codex") ||
		auth.LastError == nil || auth.LastError.Code != "refresh_outcome_unknown" || !auth.RequiresSignIn ||
		!IsCodexUseSIWC(auth) || IsCodexUseSIWCForRequest(ctx, auth, headers...) || auth.NextRetryAfter.After(now) ||
		auth.RejectedSIWCRefreshToken == "" || auth.RejectedSIWCRefreshToken != authSIWCTokenField(auth, "refresh_token") {
		return auth.Unavailable
	}
	if authOuterAccessToken(auth) == "" {
		return true
	}
	expiry, hasExpiry := auth.OuterExpirationTime()
	return hasExpiry && !expiry.After(now)
}
