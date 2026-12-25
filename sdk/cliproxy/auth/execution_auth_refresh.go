package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"time"

	baseauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	log "github.com/sirupsen/logrus"
)

type executionAuthRefreshHandler func(ctx context.Context, auth *Auth, refresh func(context.Context, *Auth) (*Auth, error)) (*Auth, error)

type executionAuthRefreshContextKey struct{}

type executionAuthRefreshMeta struct {
	manager   *Manager
	ephemeral bool
}

type executionAuthRefreshMetaContextKey struct{}

type rejectedAccessTokenContextKey struct{}

// WithRejectedAccessToken annotates ctx with the bearer token rejected by an
// upstream 401 so RefreshExecutionAuth can persist terminal refresh failures
// accurately when the executor performs in-session 401 token renewal.
func WithRejectedAccessToken(ctx context.Context, token string) context.Context {
	token = strings.TrimSpace(token)
	if token == "" {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, rejectedAccessTokenContextKey{}, token)
}

func rejectedAccessTokenFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	token, _ := ctx.Value(rejectedAccessTokenContextKey{}).(string)
	return strings.TrimSpace(token)
}

// cachedAntigravityRevokedGrantError re-attaches the trusted TerminalOAuthGrantError
// sentinel when returning a previously verified revoked-grant failure from auth state.
type cachedAntigravityRevokedGrantError struct {
	err error
}

func (e cachedAntigravityRevokedGrantError) Error() string {
	if e.err != nil {
		return e.err.Error()
	}
	return string(antigravity.TerminalOAuthGrantError("invalid_grant"))
}

func (e cachedAntigravityRevokedGrantError) Unwrap() []error {
	if e.err != nil {
		return []error{e.err, antigravity.TerminalOAuthGrantError("invalid_grant")}
	}
	return []error{antigravity.TerminalOAuthGrantError("invalid_grant")}
}

func (e cachedAntigravityRevokedGrantError) StatusCode() int {
	if code := statusCodeFromError(e.err); code > 0 {
		return code
	}
	return http.StatusUnauthorized
}

func (e cachedAntigravityRevokedGrantError) IsTerminalUnauthorized() bool { return true }
func (e cachedAntigravityRevokedGrantError) IsCredentialScoped() bool     { return true }

type executionAuthRefreshOptions struct {
	holdRefreshLock bool
	ephemeral       bool
	expectedEpoch   uint64
	expectedVersion *uint64
	onAuthUpdated   func(*Auth)
}

// DetachExecutionAuthRefresh returns a context whose execution-time auth refresh
// coordinator is detached from request-scoped lock ownership, version pointers,
// and attempt callbacks while preserving Manager-coordinated serialization and
// persistence for asynchronous background work.
func DetachExecutionAuthRefresh(ctx context.Context) context.Context {
	if ctx == nil {
		return nil
	}
	handler, ok := ctx.Value(executionAuthRefreshContextKey{}).(executionAuthRefreshHandler)
	if !ok || handler == nil {
		return ctx
	}
	meta, okMeta := ctx.Value(executionAuthRefreshMetaContextKey{}).(executionAuthRefreshMeta)
	if !okMeta || meta.manager == nil {
		return context.WithValue(ctx, executionAuthRefreshContextKey{}, nil)
	}
	return meta.manager.withExecutionAuthRefresh(ctx, executionAuthRefreshOptions{
		ephemeral: meta.ephemeral,
	})
}

// RefreshExecutionAuth runs an executor's in-flight credential refresh through
// the Manager refresh coordinator attached to ctx, if present.
//
// When managed by Manager:
//   - Refresh calls serialize under the per-credential refresh lock (unless the
//     caller already holds it during PrepareRequestAuth) and re-read the latest
//     registered credential snapshot before invoking refresh.
//   - If refresh returns (nil, nil), no refresh was needed (for example because
//     another request already refreshed the credential); the coordinator syncs
//     the caller's active auth state to the latest snapshot and returns it.
//   - If refresh returns a refreshed auth with err == nil, the coordinator
//     commits and persists it using context.WithoutCancel so client
//     cancellation never discards a rotated refresh token while preserving
//     RegistrationEpoch and CredentialVersion checks, and notifies the active
//     execution attempt so subsequent MarkResult / metadata records reflect the
//     refreshed snapshot.
//
// When no coordinator is attached to ctx (for example in direct unit tests or
// unmanaged calls), RefreshExecutionAuth invokes refresh(ctx, auth) directly.
func RefreshExecutionAuth(ctx context.Context, auth *Auth, refresh func(context.Context, *Auth) (*Auth, error)) (*Auth, error) {
	if auth == nil || refresh == nil {
		return nil, nil
	}
	if ctx != nil {
		if handler, ok := ctx.Value(executionAuthRefreshContextKey{}).(executionAuthRefreshHandler); ok && handler != nil {
			return handler(ctx, auth, refresh)
		}
	}
	return refresh(ctx, auth)
}

func (m *Manager) withExecutionAuthRefresh(ctx context.Context, opts executionAuthRefreshOptions) context.Context {
	if m == nil {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	handler := func(callCtx context.Context, auth *Auth, refresh func(context.Context, *Auth) (*Auth, error)) (*Auth, error) {
		if auth == nil || refresh == nil {
			return nil, nil
		}
		if callCtx == nil {
			callCtx = context.Background()
		}
		if errCtx := callCtx.Err(); errCtx != nil {
			return nil, errCtx
		}

		if errOwnership := verifyAntigravityRequestCredential(callCtx, auth.Provider, auth, false); errOwnership != nil {
			return nil, errOwnership
		}
		id := strings.TrimSpace(auth.ID)
		if opts.ephemeral || id == "" || (m.HomeEnabled() && auth.RegistrationEpoch == 0) {
			updated, errRefresh := refresh(callCtx, auth)
			if errRefresh != nil {
				return nil, errRefresh
			}
			if errOwnership := verifyPreparedAntigravityCredential(callCtx, auth.Provider, auth, updated); errOwnership != nil {
				return nil, errOwnership
			}
			if updated != nil && opts.onAuthUpdated != nil {
				opts.onAuthUpdated(updated.Clone())
			}
			if errCtx := callCtx.Err(); errCtx != nil {
				return nil, errCtx
			}
			return updated, nil
		}

		if !opts.holdRefreshLock {
			releaseRefresh, errLock := m.lockRefreshContext(callCtx, id)
			if errLock != nil {
				return nil, errLock
			}
			defer releaseRefresh()
		}

		m.mu.RLock()
		current := m.auths[id]
		var latest *Auth
		if current != nil {
			latest = current.Clone()
		}
		pendingJob := m.refreshJobs[id]
		isJobPending := latest != nil && pendingJob != nil && latest.NextRefreshAfter.Equal(pendingJob.pendingUntil)
		m.mu.RUnlock()

		strictVersion := opts.expectedVersion != nil && *opts.expectedVersion != 0
		if latest == nil {
			if strictVersion {
				return nil, errVerifyCredentialRemoved
			}
			if !m.HomeEnabled() && auth.RegistrationEpoch != 0 {
				return nil, fmt.Errorf("refresh %s auth: credential no longer registered", prepareProviderLabel(auth.Provider))
			}
			updated, errRefresh := refresh(callCtx, auth)
			if errRefresh != nil {
				return nil, errRefresh
			}
			if errOwnership := verifyPreparedAntigravityCredential(callCtx, auth.Provider, auth, updated); errOwnership != nil {
				return nil, errOwnership
			}
			if updated != nil && opts.onAuthUpdated != nil {
				opts.onAuthUpdated(updated.Clone())
			}
			if errCtx := callCtx.Err(); errCtx != nil {
				return nil, errCtx
			}
			return updated, nil
		}

		if auth.RegistrationEpoch != 0 && latest.RegistrationEpoch != auth.RegistrationEpoch {
			if strictVersion {
				return nil, errVerifyCredentialSuperseded
			}
			return nil, fmt.Errorf("refresh %s auth: stale registration epoch %d != %d", prepareProviderLabel(auth.Provider), auth.RegistrationEpoch, latest.RegistrationEpoch)
		}
		if opts.expectedEpoch != 0 && latest.RegistrationEpoch != opts.expectedEpoch {
			return nil, errVerifyCredentialSuperseded
		}
		if strictVersion && latest.CredentialVersion != *opts.expectedVersion {
			return nil, errVerifyCredentialSuperseded
		}

		if errOwnership := verifyPreparedAntigravityCredential(callCtx, auth.Provider, auth, latest); errOwnership != nil {
			return nil, errOwnership
		}
		forceRefresh := IsForceRefreshContext(callCtx)
		if !forceRefresh && !m.HomeEnabled() && isAntigravityProvider(latest.Provider) {
			if authHasUnchangedRejectedRefreshToken(latest) {
				var baseErr error
				if latest.RefreshError != nil {
					baseErr = latest.RefreshError
				} else if latest.LastError != nil {
					baseErr = latest.LastError
				} else {
					baseErr = &Error{Code: "unauthorized", Message: "refresh token previously rejected; re-authentication required", HTTPStatus: http.StatusUnauthorized}
				}
				verifiedRevokedGrant := latest.RefreshError != nil && strings.EqualFold(strings.TrimSpace(latest.RefreshError.Code), antigravityTerminalOAuthGrantCode)
				resultErr := baseErr
				if verifiedRevokedGrant {
					resultErr = cachedAntigravityRevokedGrantError{err: baseErr}
				}
				if failedToken := rejectedAccessTokenFromContext(callCtx); failedToken != "" {
					var credVer uint64
					if strictVersion {
						credVer = *opts.expectedVersion
					}
					if errRec := m.recordRefreshFailure(callCtx, id, latest.Clone(), failedToken, credVer, false, time.Now(), resultErr); errors.Is(errRec, errVerifyCredentialSuperseded) {
						return nil, errRec
					}
				}
				if verifiedRevokedGrant {
					allowAntigravityUnboundFailoverOnRevokedGrant(callCtx)
				}
				return nil, resultErr
			}
			if rejectedAccessTokenFromContext(callCtx) == "" {
				if errDeferred := antigravityDeferredRefreshError(latest, isJobPending, time.Now()); errDeferred != nil {
					return nil, errDeferred
				}
			}
		}
		base := latest.Clone()
		updated, errRefresh := refresh(callCtx, base.Clone())
		if errRefresh != nil {
			statusCode := statusCodeFromError(errRefresh)
			terminalOrRevoked := isTerminalRefreshError(base, errRefresh) || isAntigravityRevokedGrantError(errRefresh)
			_, preFlightCtxErr := unwrapPreFlightContextError(errRefresh)
			callerDeadlineExceeded := errors.Is(errRefresh, context.DeadlineExceeded) &&
				callCtx != nil && errors.Is(callCtx.Err(), context.DeadlineExceeded)
			shouldRecordFailure := !m.HomeEnabled() &&
				!preFlightCtxErr &&
				!errors.Is(errRefresh, context.Canceled) &&
				!callerDeadlineExceeded &&
				!errors.Is(errRefresh, baseauth.ErrRefreshDeferred) &&
				!errors.Is(errRefresh, codex.ErrSIWCRefreshDeferred) &&
				!isPureRefreshRequestStopError(base.Provider, errRefresh)
			if shouldRecordFailure {
				failedToken := ""
				if terminalOrRevoked || statusCode == http.StatusUnauthorized {
					failedToken = rejectedAccessTokenFromContext(callCtx)
				}
				var credVer uint64
				if strictVersion {
					credVer = *opts.expectedVersion
				}
				if errRec := m.recordRefreshFailure(callCtx, id, base, failedToken, credVer, false, time.Now(), errRefresh); errors.Is(errRec, errVerifyCredentialSuperseded) {
					return nil, errRec
				}
			}
			if isAntigravityProvider(base.Provider) && isAntigravityRevokedGrantError(errRefresh) {
				allowAntigravityUnboundFailoverOnRevokedGrant(callCtx)
			}
			return nil, errRefresh
		}
		if updated == nil {
			if opts.onAuthUpdated != nil {
				opts.onAuthUpdated(latest.Clone())
			}
			if errCtx := callCtx.Err(); errCtx != nil {
				return nil, errCtx
			}
			return latest, nil
		}

		if errOwnership := verifyPreparedAntigravityCredential(callCtx, auth.Provider, base, updated); errOwnership != nil {
			return nil, errOwnership
		}

		now := time.Now()
		if updated.Runtime == nil {
			updated.Runtime = base.Runtime
		}
		updated.LastRefreshedAt = now
		updated.NextRefreshAfter = time.Time{}
		updated.refreshFailureRetryAfter = time.Time{}
		updated.UpdatedAt = now
		applyPreservedRenewalState(base, updated, updateModeRefresh, now)
		if authHasUnchangedRejectedRefreshToken(updated) {
			if exp, okExp := updated.AccessTokenExpirationTime(); okExp && !exp.IsZero() && exp.After(now) {
				updated.NextRefreshAfter = exp
			}
		}
		applyPreservedRejectedTokens(base, updated, true)
		canServeWithAccessToken := !updated.RequiresSignIn || updated.HasValidAccessToken(now)
		if canServeWithAccessToken && (updated.RejectedAccessToken == "" || authAccessToken(updated) != updated.RejectedAccessToken) {
			updated.RefreshFailures = 0
			cleared := reconcileAuthGrantCooldownAfterRefresh(updated, base, true, now)
			if !cleared && !updated.credentialRetryAfter.After(now) && !effectiveAuthForceUntil(updated).After(now) && !(updated.Quota.Exceeded && updated.Quota.NextRecoverAt.After(now)) {
				updated.LastError = nil
				updated.StatusMessage = ""
				updated.Unavailable = false
				if updated.Status == StatusError || updated.Status == "" {
					updated.Status = StatusActive
				}
			}
			_ = clearUnauthorizedModelStates(updated, now)
			if updated.credentialRetryAfter.After(now) || effectiveAuthForceUntil(updated).After(now) {
				updateAggregatedAvailability(updated, now)
			}
		}
		if m.shouldRefresh(updated, now) {
			updated.NextRefreshAfter = now.Add(refreshIneffectiveBackoff)
			updated.refreshFailureRetryAfter = updated.NextRefreshAfter
		}

		// A successful refresh may have rotated upstream tokens after caller cancellation.
		// Commit with context values intact while preserving epoch and version checks.
		saved, committed, baseSuperseded, errUpdate := m.updateRefreshedAuthWithStatus(context.WithoutCancel(callCtx), base, updated)
		if errUpdate != nil {
			log.WithFields(log.Fields{"auth_id": base.ID, "credential": base.ID, "provider": base.Provider}).Warnf("persist refreshed auth %s (%s) failed: %v", base.Provider, base.ID, errUpdate)
			if strictVersion && strings.Contains(errUpdate.Error(), "stale registration epoch") {
				return nil, errVerifyCredentialSuperseded
			}
			return nil, errUpdate
		}
		if saved == nil {
			if strictVersion {
				return nil, errVerifyCredentialRemoved
			}
			return nil, fmt.Errorf("refresh %s auth: credential removed during refresh", prepareProviderLabel(base.Provider))
		}
		if strictVersion {
			if !committed || baseSuperseded {
				return nil, errVerifyCredentialSuperseded
			}
			*opts.expectedVersion = saved.CredentialVersion
		}
		if committed {
			supportedModels, regEpoch := registry.GetGlobalRegistry().GetModelsAndEpochForClient(id)
			projections := make([]registry.ClientModelProjection, 0, len(supportedModels))
			for _, sm := range supportedModels {
				if sm == nil || strings.TrimSpace(sm.ID) == "" {
					continue
				}
				projections = append(projections, m.clientModelProjectionForAuth(saved, sm.ID, now))
			}
			if len(projections) > 0 {
				registry.GetGlobalRegistry().ApplyClientModelProjections(id, regEpoch, saved.Generation, projections)
			}
		}
		if errOwnership := verifyPreparedAntigravityCredential(callCtx, auth.Provider, auth, saved); errOwnership != nil {
			return nil, errOwnership
		}
		if opts.onAuthUpdated != nil {
			opts.onAuthUpdated(saved.Clone())
		}
		if errCtx := callCtx.Err(); errCtx != nil {
			return nil, errCtx
		}
		return saved.Clone(), nil
	}
	ctx = context.WithValue(ctx, executionAuthRefreshMetaContextKey{}, executionAuthRefreshMeta{
		manager:   m,
		ephemeral: opts.ephemeral,
	})
	return context.WithValue(ctx, executionAuthRefreshContextKey{}, executionAuthRefreshHandler(handler))
}

func preparedAuthMatchesBase(base, updated *Auth) bool {
	if base == nil || updated == nil {
		return false
	}
	return base.ProxyURL == updated.ProxyURL &&
		reflect.DeepEqual(base.Metadata, updated.Metadata) &&
		reflect.DeepEqual(base.Attributes, updated.Attributes)
}
