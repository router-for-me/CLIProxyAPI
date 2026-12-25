package auth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/codexvideo"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

func (m *Manager) newUpstreamAttemptContext(ctx context.Context) context.Context {
	ctx = logging.WithFreshResponseHeadersHolder(ctx)
	if RequestScopedErrorConfigFromContext(ctx) == nil {
		ctx = WithRequestScopedErrorConfig(ctx, m.runtimeConfigSnapshot())
	}
	return cliproxyexecutor.WithUpstreamAttemptTracker(ctx)
}

func newUpstreamAttemptContext(ctx context.Context) context.Context {
	ctx = logging.WithFreshResponseHeadersHolder(ctx)
	return cliproxyexecutor.WithUpstreamAttemptTracker(ctx)
}

func claudeOAuthRequestCancellation(ctx context.Context, auth *Auth, err error) error {
	if auth == nil || !strings.EqualFold(strings.TrimSpace(auth.Provider), "claude") || !strings.EqualFold(strings.TrimSpace(auth.Attributes["auth_kind"]), "oauth") {
		return nil
	}
	if ctx != nil && errors.Is(ctx.Err(), context.Canceled) {
		return ctx.Err()
	}
	if errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

type upstreamAttemptProviderContextKey struct{}

func withUpstreamAttemptProvider(ctx context.Context, provider string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	provider = strings.TrimSpace(provider)
	if provider == "" {
		return ctx
	}
	return context.WithValue(ctx, upstreamAttemptProviderContextKey{}, provider)
}

func upstreamAttemptProviderFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	provider, _ := ctx.Value(upstreamAttemptProviderContextKey{}).(string)
	return strings.TrimSpace(provider)
}

// upstreamAttemptSeq allocates a process-unique identifier for every
// upstream execution attempt marker so error wrappers rebuilt during
// annotation can still be traced back to the same physical attempt.
var upstreamAttemptSeq atomic.Uint64

type upstreamExecutionAttemptError struct {
	cause    error
	provider string
	// attemptID identifies the physical upstream attempt this error was
	// raised for; it is preserved when bookkeeping wrappers are rebuilt.
	attemptID uint64
}

func (e *upstreamExecutionAttemptError) Error() string {
	if e == nil || e.cause == nil {
		return ""
	}
	return e.cause.Error()
}

func (e *upstreamExecutionAttemptError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func (e *upstreamExecutionAttemptError) Headers() http.Header {
	if e == nil || e.cause == nil {
		return nil
	}
	var he interface{ Headers() http.Header }
	if errors.As(e.cause, &he) && he != nil {
		return he.Headers()
	}
	return nil
}

func markUpstreamExecutionAttempt(err error) error {
	return markUpstreamExecutionAttemptWithProvider(err, "")
}

func markUpstreamExecutionAttemptWithProvider(err error, provider string) error {
	if err == nil {
		return nil
	}
	provider = strings.TrimSpace(provider)
	if existingProvider := upstreamAttemptProviderFromError(err); existingProvider != "" || hasUpstreamExecutionAttempt(err) {
		if provider != "" && existingProvider == "" {
			var marked *upstreamExecutionAttemptError
			if errors.As(err, &marked) && marked != nil {
				marked.provider = provider
			}
		}
		return err
	}
	return markUpstreamExecutionAttemptWithProviderAndID(err, provider, upstreamAttemptSeq.Add(1))
}

// markUpstreamExecutionAttemptWithProviderAndID tags err with the caller's
// attempt identity, reusing id when the error already carries a marker.
func markUpstreamExecutionAttemptWithProviderAndID(err error, provider string, id uint64) error {
	if err == nil {
		return nil
	}
	provider = strings.TrimSpace(provider)
	if existingProvider := upstreamAttemptProviderFromError(err); existingProvider != "" || hasUpstreamExecutionAttempt(err) {
		if provider != "" && existingProvider == "" {
			var marked *upstreamExecutionAttemptError
			if errors.As(err, &marked) && marked != nil {
				marked.provider = provider
			}
		}
		return err
	}
	return &upstreamExecutionAttemptError{cause: err, provider: provider, attemptID: id}
}

func markUpstreamExecutionAttemptFromContext(ctx context.Context, err error) error {
	if err == nil || !cliproxyexecutor.UpstreamAttempted(ctx) {
		return err
	}
	return markUpstreamExecutionAttemptWithProvider(err, upstreamAttemptProviderFromContext(ctx))
}

type attemptProviderError struct {
	cause    error
	provider string
}

func (e *attemptProviderError) Error() string {
	if e == nil || e.cause == nil {
		return ""
	}
	return e.cause.Error()
}

func (e *attemptProviderError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func markAttemptProvider(err error, provider string) error {
	if err == nil {
		return nil
	}
	provider = strings.TrimSpace(provider)
	if provider == "" || attemptProviderFromError(err) != "" {
		return err
	}
	return &attemptProviderError{cause: err, provider: provider}
}

func attemptProviderFromError(err error) string {
	if provider := upstreamAttemptProviderFromError(err); provider != "" {
		return provider
	}
	var marked *attemptProviderError
	if errors.As(err, &marked) && marked != nil {
		return strings.TrimSpace(marked.provider)
	}
	var cooldownErr *modelCooldownError
	if errors.As(err, &cooldownErr) && cooldownErr != nil {
		return strings.TrimSpace(cooldownErr.provider)
	}
	return ""
}

func upstreamAttemptProviderFromError(err error) string {
	var marked *upstreamExecutionAttemptError
	if errors.As(err, &marked) && marked != nil {
		return strings.TrimSpace(marked.provider)
	}
	return ""
}

func hasUpstreamExecutionAttempt(err error) bool {
	var marked *upstreamExecutionAttemptError
	return errors.As(err, &marked) && marked != nil
}

func unwrapUpstreamExecutionAttempt(err error) error {
	marked, ok := err.(*upstreamExecutionAttemptError)
	if !ok || marked == nil || marked.cause == nil {
		return err
	}
	return marked.cause
}

func unwrapExecutionBoundaryError(err error) error {
	unwrapped, _ := unwrapExecutionBoundaryErrorChanged(err)
	return unwrapped
}

func unwrapExecutionBoundaryErrorChanged(err error) (error, bool) {
	changed := false
	for err != nil {
		switch wrapped := err.(type) {
		case requestStopError:
			err = wrapped.error
			changed = true
		case antigravityCredentialReplayErr:
			err = wrapped.error
			changed = true
		case schedulerRejectError:
			err = wrapped.error
			changed = true
		case pluginSchedulerCallError:
			err = wrapped.error
			changed = true
		case *roundEndedBySchedulerRejectError:
			if wrapped == nil || wrapped.cause == nil {
				return err, changed
			}
			err = wrapped.cause
			changed = true
		case *upstreamExecutionAttemptError:
			if wrapped == nil || wrapped.cause == nil {
				return err, changed
			}
			err = wrapped.cause
			changed = true
		case *attemptProviderError:
			if wrapped == nil || wrapped.cause == nil {
				return err, changed
			}
			err = wrapped.cause
			changed = true
		case *credentialTerminatedError:
			if wrapped == nil || wrapped.terminal == nil {
				return err, changed
			}
			err = wrapped.terminal
			changed = true
		case requestScopedContinueError:
			inner, innerChanged := unwrapExecutionBoundaryErrorChanged(wrapped.error)
			if !innerChanged {
				return err, changed
			}
			return requestScopedContinueError{error: inner}, true
		case *streamHeaderError:
			if wrapped == nil {
				return nil, changed
			}
			inner, innerChanged := unwrapExecutionBoundaryErrorChanged(wrapped.cause)
			if !innerChanged {
				return err, changed
			}
			return newStreamHeaderError(inner, wrapped.headers), true
		case *streamBootstrapError:
			if wrapped == nil {
				return nil, changed
			}
			inner, innerChanged := unwrapExecutionBoundaryErrorChanged(wrapped.cause)
			if !innerChanged {
				return err, changed
			}
			copied := *wrapped
			copied.cause = inner
			return &copied, true
		default:
			return err, changed
		}
	}
	return nil, changed
}

func unwrapStoppedStreamError(err error) error {
	unwrapped := unwrapExecutionBoundaryError(err)
	if bootstrap, ok := unwrapped.(*streamBootstrapError); ok && bootstrap != nil {
		return newStreamHeaderError(bootstrap.cause, bootstrap.headers)
	}
	return unwrapped
}

func roundPickFailureError(lastErr, upstreamErr, errPick error) error {
	preferred := preferredExecutionAttemptError(lastErr, upstreamErr)
	if isSchedulerRejectError(errPick) {
		return markRoundEndedBySchedulerReject(preferred)
	}
	return preferred
}

func preferredExecutionAttemptError(fallback, upstream error) error {
	if errors.Is(fallback, context.Canceled) || errors.Is(fallback, context.DeadlineExceeded) || isSessionAffinityRetryError(fallback) {
		return fallback
	}
	if upstream == nil {
		return fallback
	}
	var exhausted *homeRetryRoundExhaustedError
	if errors.As(fallback, &exhausted) && exhausted != nil {
		upstreamProvider := upstreamAttemptProviderFromError(upstream)
		upstream = unwrapUpstreamExecutionAttempt(upstream)
		var previousRound *homeRetryRoundExhaustedError
		if errors.As(upstream, &previousRound) && previousRound != nil && previousRound.cause != nil {
			upstream = previousRound.cause
		}
		// Keep the current Home round marker because it owns authoritative retry timing.
		preferred := *exhausted
		preferred.cause = upstream
		return markUpstreamExecutionAttemptWithProvider(&preferred, upstreamProvider)
	}
	return markUpstreamExecutionAttempt(upstream)
}

func (m *Manager) normalizeSessionAffinityNeverTerminalError(err error, providers []string, model string, opts cliproxyexecutor.Options) error {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if isRequestTerminatedError(err) || isCredentialTerminatedError(err) || isRequestStopError(err) || isSchedulerRejectError(err) || isPluginSchedulerCallError(err) || isRequestInvalidError(err) || isSessionAffinityRetryError(err) {
		return err
	}
	var authErr *Error
	if errors.As(err, &authErr) && authErr != nil {
		switch authErr.Code {
		case "session_auth_unavailable", "auth_not_found", "auth_unavailable", "model_cooldown", "provider_not_found", "executor_not_found":
			return err
		}
	}
	var cooldownErr *modelCooldownError
	if errors.As(err, &cooldownErr) && cooldownErr != nil {
		return err
	}
	affinity, ok := m.Selector().(*SessionAffinitySelector)
	if !ok || affinity == nil || !affinity.rebindNeverForModel(model) {
		return err
	}
	if _, okBound := affinity.boundAuthForRequest(providers, model, opts); !okBound {
		return err
	}
	rerr := resultErrorFromError(err)
	if shouldRebindSessionAffinityOnError(rerr) {
		return err
	}
	if shouldSkipCredentialCooldown(rerr) && !isTransientTransportResultError(rerr) && !isConnectionLifecycleResultError(rerr) {
		return err
	}
	return &Error{
		Code:       "session_auth_retry",
		Message:    "bound session credential is transiently unavailable",
		Retryable:  true,
		HTTPStatus: http.StatusServiceUnavailable,
	}
}

// A provider may bind opaque tool or response IDs to their originating
// credential. Resolve that binding before the normal availability checks.
func (m *Manager) withContinuationAuth(ctx context.Context, providers []string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Options, error) {
	if pinnedAuthIDFromMetadata(opts.Metadata) != "" {
		return opts, nil
	}
	homeMode := m.HomeEnabled()
	if homeMode && slices.Contains(providers, "home") && !slices.Contains(providers, copilot.Provider) {
		// Home resolves the provider at dispatch time, after continuation pinning.
		providers = append(slices.Clone(providers), copilot.Provider)
	}
	for _, provider := range providers {
		exec, ok := m.Executor(provider)
		if !ok {
			continue
		}
		lookupOpts := opts
		homeCopilot := homeMode && provider == copilot.Provider
		if homeCopilot {
			setHomeCopilotCallerScope(ctx, &lookupOpts)
		}
		var owner string
		var err error
		switch router := exec.(type) {
		case interface {
			ContinuationAuth(context.Context, cliproxyexecutor.Request, cliproxyexecutor.Options) (string, error)
		}:
			owner, err = router.ContinuationAuth(ctx, req, lookupOpts)
		case interface {
			ContinuationAuth(cliproxyexecutor.Request, cliproxyexecutor.Options) string
		}:
			owner = router.ContinuationAuth(req, lookupOpts)
		default:
			continue
		}
		if err != nil {
			if !homeCopilot || ctx.Err() != nil || copilot.ModelTier(thinking.ParseSuffix(req.Model).ModelName) != "" {
				return opts, err
			}
			// Unknown names may be Home aliases for another provider. Only a
			// resolved Fusion route should fail on this speculative lookup.
			opts.Metadata = cloneRequestMetadata(opts.Metadata)
			opts.Metadata[copilot.ContinuationErrorMetadataKey] = err
			continue
		}
		if owner != "" {
			opts.Metadata = cloneRequestMetadata(opts.Metadata)
			opts.Metadata[cliproxyexecutor.PinnedAuthMetadataKey] = owner
			return opts, nil
		}
	}
	return opts, nil
}

// Execute performs a non-streaming execution using the configured selector and executor.
// It supports multiple providers for the same model and round-robins the starting provider per model.
func isOpenAIImageExecutionOptions(opts cliproxyexecutor.Options) bool {
	return strings.EqualFold(strings.TrimSpace(opts.SourceFormat.String()), "openai-image")
}

func (m *Manager) withCodexClientRequest(ctx context.Context, isImage bool, checkGinOnAttach bool, clientHeaders ...http.Header) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	extra, hasExtraSnapshot := codexExtraUserAgentsSnapshotFromContext(ctx)
	attachedFromManager := false
	if !hasExtraSnapshot {
		if m != nil {
			if cfg := m.runtimeConfigSnapshot(); cfg != nil {
				extra = cfg.Client.Codex.ExtraUserAgents
			}
		}
		ctx = WithCodexExtraUserAgents(ctx, extra)
		extra, _ = codexExtraUserAgentsSnapshotFromContext(ctx)
		attachedFromManager = true
	}
	if isImage {
		return WithCodexClientRequest(ctx, true)
	}
	return WithCodexClientRequest(ctx, isCodexClientRequestWithExtra(ctx, extra, attachedFromManager && checkGinOnAttach, clientHeaders...))
}

func (m *Manager) Execute(ctx context.Context, providers []string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	scope := m.beginInFlight("")
	defer func() { scope.end() }()
	ctx = cliproxyexecutor.WithRequestProxyURL(ctx, opts.ProxyURL)
	req, opts = cliproxysession.Enrich(req, opts)
	ctx = m.withCodexClientRequest(ctx, isOpenAIImageExecutionOptions(opts), true, opts.Headers)
	ctx = coreusage.CaptureIdentity(ctx)
	ctx = contextWithInFlightScope(ctx, scope)
	normalized := m.normalizeProviders(providers)
	if len(normalized) == 0 {
		return cliproxyexecutor.Response{}, &Error{Code: "provider_not_found", Message: "no provider supplied"}
	}
	ctx = withRequestRefusedAuths(ctx)
	ctx = m.withRequestCredentialTrackingForProviders(ctx, normalized, req, opts)
	ctx = withAntigravityAttemptedModels(ctx)
	if slices.Contains(normalized, "antigravity") {
		m.EnsureLazyAntigravityCatalog(ctx, req.Model)
	}
	opts, errOwner := m.withContinuationAuth(ctx, normalized, req, opts)
	if errOwner != nil {
		return cliproxyexecutor.Response{}, errOwner
	}
	opts, pinnedThread, errThread := withClaudeThreadAuth(ctx, normalized, req, opts)
	if errThread != nil {
		return cliproxyexecutor.Response{}, errThread
	}
	ctx, opts, errCont := m.withAntigravityContinuationAuth(ctx, normalized, req, opts)
	if errCont != nil {
		return cliproxyexecutor.Response{}, errCont
	}
	if m.HomeEnabled() {
		resp, errHome := m.executeHome(ctx, normalized, req, opts, false)
		if pinnedThread && errHome != nil && !isRequestStopError(errHome) {
			return resp, claudeThreadReplayError(unwrapExecutionBoundaryError(errHome))
		}
		return resp, unwrapExecutionBoundaryError(errHome)
	}

	defaultRequestRetry, maxRetryCredentials, maxWait := m.retrySettings()

	var lastErr error
	var preferredUpstreamErr error
	var selectionCooldownDeadline time.Time
	attemptedAuths := make(map[string]struct{})
	var terminalRoundRejectedByScheduler bool
	retryModel := authSelectionModelFromOptions(opts, req.Model)
	continuitySession := ensureContinuitySession(ctx, &opts)
	if continuitySession.terminated {
		termErr := continuitySession.terminalErr
		if termErr == nil {
			termErr = &Error{Code: "continuity_terminated", Message: "continuity terminated"}
		}
		return cliproxyexecutor.Response{}, markContinuityTerminatedError(termErr)
	}
	for attempt := 0; ; attempt++ {
		if m.continuityDeadlineExceeded(continuitySession) {
			continuitySession.budgetExhausted = true
			continuitySession.terminated = true
			break
		}
		roundAttempted := make(map[string]struct{})
		roundOpts := withAttemptedAuthTracker(opts, roundAttempted)
		resp, errExec := m.executeMixedOnce(ctx, normalized, req, roundOpts, maxRetryCredentials, attempt, defaultRequestRetry)
		if len(roundAttempted) > 0 {
			continuitySession.priorAttemptSeen = true
			for authID := range roundAttempted {
				attemptedAuths[authID] = struct{}{}
			}
		}
		if errExec == nil {
			continuitySession.priorAttemptSeen = true
			return resp, nil
		}
		if isTerminalRequestStopError(errExec) {
			if isAntigravityCredentialReplayError(errExec) && (lastErr != nil || preferredUpstreamErr != nil) {
				return cliproxyexecutor.Response{}, unwrapExecutionBoundaryError(preferredExecutionAttemptError(lastErr, preferredUpstreamErr))
			}
			return cliproxyexecutor.Response{}, unwrapExecutionBoundaryError(errExec)
		}
		if isCredentialTerminatedError(errExec) {
			if preferredUpstreamErr == nil {
				return cliproxyexecutor.Response{}, unwrapExecutionBoundaryError(errExec)
			}
			break
		}
		upstreamAttempted := hasUpstreamExecutionAttempt(errExec)
		if !continuitySession.priorAttemptSeen && lastErr == nil && preferredUpstreamErr == nil && !upstreamAttempted && isPreAdmissionContinuityError(errExec) {
			outcome, errContinuity := m.runCodexContinuityGate(ctx, continuitySession, "pre_admission", normalized, retryModel, opts, attempt, false, defaultRequestRetry)
			if errContinuity != nil {
				return cliproxyexecutor.Response{}, errContinuity
			}
			if outcome == continuityOutcomeReady {
				if continuitySession.waitedLastGate {
					continuitySession.immediateReadyRetries = 0
					attempt--
					continue
				}
				continuitySession.immediateReadyRetries++
				if continuitySession.immediateReadyRetries <= 1 {
					attempt--
					continue
				}
			}
		}
		if isSchedulerRejectError(errExec) || isPluginSchedulerCallError(errExec) {
			if lastErr == nil && preferredUpstreamErr == nil {
				return cliproxyexecutor.Response{}, unwrapExecutionBoundaryError(errExec)
			}
			terminalRoundRejectedByScheduler = true
			break
		}
		terminalRoundRejectedByScheduler = hasRoundEndedBySchedulerReject(errExec)
		observeSelectionCooldownDeadline(&selectionCooldownDeadline, errExec, time.Now())
		continuitySession.priorAttemptSeen = true
		if upstreamAttempted {
			preferredUpstreamErr = errExec
		}
		lastErr = keepPreferredCandidateError(lastErr, errExec)
		if upstreamAttempted && m.isCodexAttemptFailure(errExec, roundAttempted) {
			eligibility := authSelectionEligibilityForRequest(ctx, opts)
			pinnedAuthID := pinnedAuthIDFromMetadata(opts.Metadata)
			if _, okContinuity := m.canRunCodexContinuity(ctx, normalized); okContinuity &&
				isPositiveQuotaRejectionError(errExec) {
				if !m.retryAllowedForRequest(ctx, attempt, normalized, retryModel, eligibility, pinnedAuthID, defaultRequestRetry, opts.Headers) {
					continuitySession.terminated = true
					break
				}
				outcome, errContinuity := m.runCodexContinuityGate(ctx, continuitySession, "pre_output_429", normalized, retryModel, opts, attempt+1, true, defaultRequestRetry)
				if errContinuity != nil {
					return cliproxyexecutor.Response{}, errContinuity
				}
				if outcome == continuityOutcomeReady {
					continuitySession.immediateReadyRetries = 0
					continue
				}
				break
			}
		}
		if continuitySession.terminated || continuitySession.budgetExhausted {
			break
		}
		wait, shouldRetry := m.shouldRetryAfterErrorWithAttempted(ctx, opts, errExec, attempt, normalized, retryModel, maxWait, -1, defaultRequestRetry, roundAttempted)
		if !shouldRetry {
			break
		}
		exceeded, errWait := m.waitForContinuityBoundedCooldown(ctx, continuitySession, wait, maxWait)
		if errWait != nil {
			return cliproxyexecutor.Response{}, errWait
		}
		if exceeded {
			break
		}
	}
	if lastErr == nil && continuitySession.terminated {
		termErr := continuitySession.terminalErr
		if termErr == nil {
			termErr = &Error{Code: "continuity_terminated", Message: "continuity terminated"}
		}
		return cliproxyexecutor.Response{}, markContinuityTerminatedError(termErr)
	}
	if lastErr != nil {
		if ctx != nil {
			if errCtx := ctx.Err(); errCtx != nil {
				return cliproxyexecutor.Response{}, errCtx
			}
		}
		lastErr = preferredExecutionAttemptError(lastErr, preferredUpstreamErr)
		lastErrProvider := attemptProviderFromError(lastErr)
		lastErr = unwrapExecutionBoundaryError(lastErr)
		lastErr = m.normalizeSessionAffinityNeverTerminalError(lastErr, normalized, retryModel, opts)
		if !terminalRoundRejectedByScheduler && !continuitySession.terminated && hasAntigravityProvider(normalized) && shouldAttemptAntigravityCreditsFallbackForProvider(m, lastErrProvider, lastErr, normalized) {
			if resp, ok, errCredits := m.tryAntigravityCreditsExecute(ctx, req, opts); errCredits != nil {
				if isTerminalRequestStopError(errCredits) {
					return cliproxyexecutor.Response{}, unwrapExecutionBoundaryError(errCredits)
				}
				errCredits = unwrapExecutionBoundaryError(errCredits)
				if pinnedThread {
					errCredits = claudeThreadReplayError(errCredits)
				}
				return cliproxyexecutor.Response{}, errCredits
			} else if ok {
				return resp, nil
			}
		}
		lastErr = m.annotatePoolCooldownTerminalErrorWithAttempted(ctx, normalized, retryModel, opts, lastErr, selectionCooldownDeadline, attemptedAuths)
		if pinnedThread {
			lastErr = claudeThreadReplayError(lastErr)
		}
		if continuitySession.terminated {
			continuitySession.terminalErr = lastErr
			lastErr = markContinuityTerminatedError(lastErr)
		}
		return cliproxyexecutor.Response{}, lastErr
	}
	errFinal := error(&Error{Code: "auth_not_found", Message: "no auth available"})
	if pinnedThread {
		errFinal = claudeThreadReplayError(errFinal)
	}
	return cliproxyexecutor.Response{}, errFinal
}

// It supports multiple providers for the same model and round-robins the starting provider per model.
func (m *Manager) ExecuteCount(ctx context.Context, providers []string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	scope := m.beginInFlight("")
	defer func() { scope.end() }()
	ctx = cliproxyexecutor.WithRequestProxyURL(ctx, opts.ProxyURL)
	ctx = context.WithValue(ctx, countRequestContextKey{}, true)
	req, opts = cliproxysession.Enrich(req, opts)
	ctx = m.withCodexClientRequest(ctx, false, true, opts.Headers)
	ctx = coreusage.CaptureIdentity(ctx)
	ctx = contextWithInFlightScope(ctx, scope)
	normalized := m.normalizeProviders(providers)
	if len(normalized) == 0 {
		return cliproxyexecutor.Response{}, &Error{Code: "provider_not_found", Message: "no provider supplied"}
	}
	ctx = withRequestRefusedAuths(ctx)
	ctx = m.withRequestCredentialTrackingForProviders(ctx, normalized, req, opts)
	ctx = withAntigravityAttemptedModels(ctx)
	if slices.Contains(normalized, "antigravity") {
		m.EnsureLazyAntigravityCatalog(ctx, req.Model)
	}
	opts, errOwner := m.withContinuationAuth(ctx, normalized, req, opts)
	if errOwner != nil {
		return cliproxyexecutor.Response{}, errOwner
	}
	if m.HomeEnabled() {
		resp, errHome := m.executeHome(ctx, normalized, req, opts, true)
		return resp, unwrapExecutionBoundaryError(errHome)
	}

	defaultRequestRetry, maxRetryCredentials, maxWait := m.retrySettings()

	var lastErr error
	var preferredUpstreamErr error
	var selectionCooldownDeadline time.Time
	attemptedAuths := make(map[string]struct{})
	retryModel := authSelectionModelFromOptions(opts, req.Model)
	for attempt := 0; ; attempt++ {
		roundAttempted := make(map[string]struct{})
		roundOpts := withAttemptedAuthTracker(opts, roundAttempted)
		resp, errExec := m.executeCountMixedOnce(ctx, normalized, req, roundOpts, maxRetryCredentials, attempt, defaultRequestRetry)
		for authID := range roundAttempted {
			attemptedAuths[authID] = struct{}{}
		}
		if errExec == nil {
			return resp, nil
		}
		if isTerminalRequestStopError(errExec) {
			if isAntigravityCredentialReplayError(errExec) && (lastErr != nil || preferredUpstreamErr != nil) {
				return cliproxyexecutor.Response{}, unwrapExecutionBoundaryError(preferredExecutionAttemptError(lastErr, preferredUpstreamErr))
			}
			return cliproxyexecutor.Response{}, unwrapExecutionBoundaryError(errExec)
		}
		if isCredentialTerminatedError(errExec) {
			if preferredUpstreamErr == nil {
				return cliproxyexecutor.Response{}, unwrapExecutionBoundaryError(errExec)
			}
			break
		}
		if isSchedulerRejectError(errExec) || isPluginSchedulerCallError(errExec) {
			if lastErr == nil && preferredUpstreamErr == nil {
				return cliproxyexecutor.Response{}, unwrapExecutionBoundaryError(errExec)
			}
			break
		}
		observeSelectionCooldownDeadline(&selectionCooldownDeadline, errExec, time.Now())
		if hasUpstreamExecutionAttempt(errExec) {
			preferredUpstreamErr = errExec
		}
		lastErr = keepPreferredCandidateError(lastErr, errExec)
		wait, shouldRetry := m.shouldRetryAfterErrorWithAttempted(ctx, opts, errExec, attempt, normalized, retryModel, maxWait, -1, defaultRequestRetry, roundAttempted)
		if !shouldRetry {
			break
		}
		if errWait := waitForCooldown(ctx, wait, maxWait); errWait != nil {
			return cliproxyexecutor.Response{}, errWait
		}
	}
	if lastErr != nil {
		if ctx != nil {
			if errCtx := ctx.Err(); errCtx != nil {
				return cliproxyexecutor.Response{}, errCtx
			}
		}
		lastErr = preferredExecutionAttemptError(lastErr, preferredUpstreamErr)
		lastErr = unwrapExecutionBoundaryError(lastErr)
		lastErr = m.normalizeSessionAffinityNeverTerminalError(lastErr, normalized, retryModel, opts)
		lastErr = m.annotatePoolCooldownTerminalErrorWithAttempted(ctx, normalized, retryModel, opts, lastErr, selectionCooldownDeadline, attemptedAuths)
		return cliproxyexecutor.Response{}, lastErr
	}
	return cliproxyexecutor.Response{}, &Error{Code: "auth_not_found", Message: "no auth available"}
}

// ExecuteStream performs a streaming execution using the configured selector and executor.
// It supports multiple providers for the same model and round-robins the starting provider per model.
func (m *Manager) ExecuteStream(ctx context.Context, providers []string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (result *cliproxyexecutor.StreamResult, err error) {
	scope := m.beginInFlight("")
	defer func() {
		if scope != nil {
			result = wrapInFlightStreamResult(result, scope, ctx)
			scope = nil
		}
	}()
	ctx = cliproxyexecutor.WithRequestProxyURL(ctx, opts.ProxyURL)
	req, opts = cliproxysession.Enrich(req, opts)
	ctx = m.withCodexClientRequest(ctx, isOpenAIImageExecutionOptions(opts), true, opts.Headers)
	ctx = coreusage.CaptureIdentity(ctx)
	ctx = contextWithInFlightScope(ctx, scope)
	normalized := m.normalizeProviders(providers)
	if len(normalized) == 0 {
		return nil, &Error{Code: "provider_not_found", Message: "no provider supplied"}
	}
	ctx = withRequestRefusedAuths(ctx)
	ctx = m.withRequestCredentialTrackingForProviders(ctx, normalized, req, opts)
	ctx = withAntigravityAttemptedModels(ctx)
	if m.HomeEnabled() {
		if unlockSession := m.lockHomeWebsocketSession(ctx, opts); unlockSession != nil {
			defer unlockSession()
		}
	}
	if slices.Contains(normalized, "antigravity") {
		m.EnsureLazyAntigravityCatalog(ctx, req.Model)
	}
	opts, errOwner := m.withContinuationAuth(ctx, normalized, req, opts)
	if errOwner != nil {
		return nil, errOwner
	}
	opts, pinnedThread, errThread := withClaudeThreadAuth(ctx, normalized, req, opts)
	if errThread != nil {
		return nil, errThread
	}
	ctx, opts, errCont := m.withAntigravityContinuationAuth(ctx, normalized, req, opts)
	if errCont != nil {
		return nil, errCont
	}

	defaultRequestRetry, maxRetryCredentials, maxWait := m.retrySettings()

	var lastErr error
	var preferredUpstreamErr error
	var selectionCooldownDeadline time.Time
	var terminalRoundRejectedByScheduler bool
	homeRetryLimit := -1
	retryModel := authSelectionModelFromOptions(opts, req.Model)
	continuitySession := ensureContinuitySession(ctx, &opts)
	if continuitySession.terminated {
		termErr := continuitySession.terminalErr
		if termErr == nil {
			termErr = &Error{Code: "continuity_terminated", Message: "continuity terminated"}
		}
		termErr = markContinuityTerminatedError(termErr)
		var bootstrapErr *streamBootstrapError
		if errors.As(termErr, &bootstrapErr) && bootstrapErr != nil {
			return streamErrorResult(bootstrapErr.Headers(), termErr), nil
		}
		return nil, termErr
	}
	_, shareStreamAttempts := m.canRunCodexContinuity(ctx, normalized)
	attempt := 0
	if shareStreamAttempts {
		attempt = continuitySession.codexAttemptsUsed
	}
	attemptedAuths := make(map[string]struct{})
	streamCtx := withRouteProviders(ctx, normalized)
	retryRoundPending := false
	retryRoundWaited := false
	for {
		if m.continuityDeadlineExceeded(continuitySession) {
			continuitySession.budgetExhausted = true
			continuitySession.terminated = true
			break
		}
		roundAttempted := make(map[string]struct{})
		roundOpts := withAttemptedAuthTracker(opts, roundAttempted)
		continuitySession.setLastStreamContext(normalized, req.Model, opts)
		continuitySession.setLastStreamProvider("")
		result, errStream := m.executeStreamMixedOnce(streamCtx, normalized, req, roundOpts, maxRetryCredentials, &homeRetryLimit, attempt, defaultRequestRetry)
		if len(roundAttempted) > 0 {
			continuitySession.priorAttemptSeen = true
			for authID := range roundAttempted {
				attemptedAuths[authID] = struct{}{}
			}
		}
		if errStream == nil {
			continuitySession.priorAttemptSeen = true
			return result, nil
		}
		if isTerminalRequestStopError(errStream) {
			if isAntigravityCredentialReplayError(errStream) && (lastErr != nil || preferredUpstreamErr != nil) {
				preferredErr := unwrapExecutionBoundaryError(preferredExecutionAttemptError(lastErr, preferredUpstreamErr))
				var bootstrapErr *streamBootstrapError
				if errors.As(preferredErr, &bootstrapErr) && bootstrapErr != nil {
					return streamErrorResult(bootstrapErr.Headers(), preferredErr), nil
				}
				return nil, preferredErr
			}
			// Keep stopped/terminated bootstrap failures as direct errors carrying
			// upstream headers via streamHeaderError rather than streamErrorResult so
			// outer bootstrap retries cannot replay an explicitly stopped request.
			return nil, unwrapStoppedStreamError(errStream)
		}
		if !m.HomeEnabled() {
			observeSelectionCooldownDeadline(&selectionCooldownDeadline, errStream, time.Now())
		}
		upstreamAttempted := hasUpstreamExecutionAttempt(errStream)
		if upstreamAttempted {
			if isDirectStreamTerminalError(errStream) {
				preferredUpstreamErr = errStream
			} else {
				syncPreferredUpstreamError(&preferredUpstreamErr, errStream)
			}
		}
		if m.HomeEnabled() && retryRoundPending {
			if wait, okWait := pendingHomeRetryRoundDelay(errStream, maxWait, &homeRetryLimit, pinnedAuthIDFromMetadata(opts.Metadata) == ""); okWait && m.homeRetryAllowed(attempt-1, homeRetryLimit) {
				if retryRoundWaited {
					if priorErr := preferredExecutionAttemptError(lastErr, preferredUpstreamErr); priorErr != nil && (isHomeRetryRoundExhausted(errStream) || (!upstreamAttempted && committedAntigravityCredentialID(ctx) != "")) {
						errStream = preferredExecutionAttemptError(errStream, priorErr)
					}
					errOut := unwrapExecutionBoundaryError(errStream)
					if pinnedThread {
						errOut = claudeThreadReplayError(errOut)
					}
					return nil, errOut
				}
				exceeded, errWait := m.waitForContinuityBoundedCooldown(ctx, continuitySession, wait, maxWait)
				if errWait != nil {
					return nil, errWait
				}
				if exceeded {
					lastErr = errStream
					break
				}
				retryRoundWaited = true
				continue
			}
		}
		retryRoundPending = false
		retryRoundWaited = false
		if isCredentialTerminatedError(errStream) {
			if preferredUpstreamErr == nil {
				return nil, unwrapExecutionBoundaryError(errStream)
			}
			break
		}
		if !continuitySession.priorAttemptSeen && lastErr == nil && preferredUpstreamErr == nil && !upstreamAttempted && isPreAdmissionContinuityError(errStream) {
			outcome, errContinuity := m.runCodexContinuityGate(ctx, continuitySession, "pre_admission", normalized, retryModel, opts, attempt, false, defaultRequestRetry)
			if errContinuity != nil {
				return nil, errContinuity
			}
			if outcome == continuityOutcomeReady {
				if continuitySession.waitedLastGate {
					continuitySession.immediateReadyRetries = 0
					continue
				}
				continuitySession.immediateReadyRetries++
				if continuitySession.immediateReadyRetries <= 1 {
					continue
				}
			}
		}
		if isSchedulerRejectError(errStream) || isPluginSchedulerCallError(errStream) {
			if lastErr == nil && preferredUpstreamErr == nil {
				return nil, unwrapExecutionBoundaryError(errStream)
			}
			terminalRoundRejectedByScheduler = true
			break
		}
		continuitySession.priorAttemptSeen = true
		terminalRoundRejectedByScheduler = hasRoundEndedBySchedulerReject(errStream)
		if !(m.HomeEnabled() && lastErr != nil && !upstreamAttempted && committedAntigravityCredentialID(ctx) != "" && !errors.Is(errStream, context.Canceled) && !errors.Is(errStream, context.DeadlineExceeded)) {
			lastErr = keepPreferredCandidateError(lastErr, errStream)
		}
		if upstreamAttempted && m.isCodexAttemptFailure(errStream, roundAttempted) {
			eligibility := authSelectionEligibilityForRequest(ctx, opts)
			pinnedAuthID := pinnedAuthIDFromMetadata(opts.Metadata)
			if _, okContinuity := m.canRunCodexContinuity(ctx, normalized); okContinuity &&
				isPositiveQuotaRejectionError(errStream) {
				var retryAllowed bool
				if m.HomeEnabled() {
					retryAllowed = m.homeRetryAllowed(attempt, homeRetryLimit)
				} else {
					retryAllowed = m.retryAllowedForRequest(ctx, attempt, normalized, retryModel, eligibility, pinnedAuthID, defaultRequestRetry, opts.Headers)
				}
				if !retryAllowed {
					continuitySession.terminated = true
					break
				}
				outcome, errContinuity := m.runCodexContinuityGate(ctx, continuitySession, "pre_output_429", normalized, retryModel, opts, attempt+1, true, defaultRequestRetry)
				if errContinuity != nil {
					return nil, errContinuity
				}
				if outcome == continuityOutcomeReady {
					continuitySession.immediateReadyRetries = 0
					attempt++
					continuitySession.codexAttemptsUsed++
					continue
				}
				break
			}
		}
		if continuitySession.terminated || continuitySession.budgetExhausted {
			break
		}
		wait, shouldRetry := m.shouldRetryAfterErrorWithAttempted(ctx, opts, errStream, attempt, normalized, retryModel, maxWait, homeRetryLimit, defaultRequestRetry, roundAttempted)
		if !shouldRetry {
			break
		}
		exceeded, errWait := m.waitForContinuityBoundedCooldown(ctx, continuitySession, wait, maxWait)
		if errWait != nil {
			return nil, errWait
		}
		if exceeded {
			break
		}
		attempt++
		if shareStreamAttempts && m.isCodexAttemptFailure(errStream, roundAttempted) {
			continuitySession.codexAttemptsUsed++
		}
		retryRoundPending = m.HomeEnabled()
		retryRoundWaited = false
	}
	if lastErr == nil && continuitySession.terminated {
		termErr := continuitySession.terminalErr
		if termErr == nil {
			termErr = &Error{Code: "continuity_terminated", Message: "continuity terminated"}
		}
		termErr = markContinuityTerminatedError(termErr)
		var bootstrapErr *streamBootstrapError
		if errors.As(termErr, &bootstrapErr) && bootstrapErr != nil {
			return streamErrorResult(bootstrapErr.Headers(), termErr), nil
		}
		return nil, termErr
	}
	if lastErr != nil {
		if ctx != nil {
			if errCtx := ctx.Err(); errCtx != nil {
				return nil, errCtx
			}
		}
		if preferredUpstreamErr != nil && !isDirectStreamTerminalError(lastErr) && (!m.HomeEnabled() || isHomeRetryRoundExhausted(lastErr) || (!hasUpstreamExecutionAttempt(lastErr) && committedAntigravityCredentialID(ctx) != "")) {
			lastErr = preferredExecutionAttemptError(lastErr, preferredUpstreamErr)
		}
		lastErrProvider := attemptProviderFromError(lastErr)
		lastErr = unwrapExecutionBoundaryError(lastErr)
		lastErr = m.normalizeSessionAffinityNeverTerminalError(lastErr, normalized, retryModel, opts)
		if !terminalRoundRejectedByScheduler && !continuitySession.terminated && hasAntigravityProvider(normalized) && shouldAttemptAntigravityCreditsFallbackForProvider(m, lastErrProvider, lastErr, normalized) {
			if result, ok, errCredits := m.tryAntigravityCreditsExecuteStream(ctx, req, opts); errCredits != nil {
				if isTerminalRequestStopErrorForProvider("antigravity", errCredits) ||
					isTOSViolationErrorForProvider("antigravity", errCredits) ||
					(!IsRequestScopedContinueError(errCredits) && isAntigravityValidationRequiredError(errCredits)) {
					return nil, unwrapStoppedStreamError(errCredits)
				}
				errCredits = unwrapExecutionBoundaryError(errCredits)
				if pinnedThread {
					errCredits = claudeThreadReplayError(errCredits)
				}
				var bootstrapErr *streamBootstrapError
				if errors.As(errCredits, &bootstrapErr) && bootstrapErr != nil {
					return streamErrorResult(bootstrapErr.Headers(), errCredits), nil
				}
				return nil, errCredits
			} else if ok {
				return result, nil
			}
		}
		if !m.HomeEnabled() {
			lastErr = m.annotatePoolCooldownTerminalErrorWithAttempted(ctx, normalized, retryModel, opts, lastErr, selectionCooldownDeadline, attemptedAuths)
		}
		if pinnedThread {
			lastErr = claudeThreadReplayError(lastErr)
		}
		var bootstrapErr *streamBootstrapError
		if errors.As(lastErr, &bootstrapErr) && bootstrapErr != nil {
			streamErr := lastErr
			if continuitySession.terminated {
				continuitySession.terminalErr = lastErr
				streamErr = markContinuityTerminatedError(streamErr)
			}
			return streamErrorResult(bootstrapErr.Headers(), streamErr), nil
		}
		if continuitySession.terminated {
			continuitySession.terminalErr = lastErr
			lastErr = markContinuityTerminatedError(lastErr)
		}
		return nil, lastErr
	}
	errFinal := error(&Error{Code: "auth_not_found", Message: "no auth available"})
	if pinnedThread {
		errFinal = claudeThreadReplayError(errFinal)
	}
	return nil, errFinal
}

type requestToFormatResolver interface {
	RequestToFormat(req cliproxyexecutor.Request, opts cliproxyexecutor.Options) sdktranslator.Format
}

type countRequestContextKey struct{}

type credentialTerminatedError struct {
	terminal *cliproxyexecutor.RequestTerminatedError
}

func (e *credentialTerminatedError) Error() string {
	if e == nil || e.terminal == nil {
		return "credential terminated by plugin"
	}
	return e.terminal.Error()
}

func isCredentialTerminatedError(err error) bool {
	var credErr *credentialTerminatedError
	return errors.As(err, &credErr) && credErr != nil
}

const antigravityRetryDelayCeiling = 240 * time.Second

func isAntigravityRetryDelayCeilingExceeded(provider string, retryAfter *time.Duration) bool {
	return canonicalSchedulingProvider(provider) == "antigravity" && retryAfter != nil && *retryAfter > antigravityRetryDelayCeiling
}

type requestRefusedAuthsContextKey struct{}
type requestRetryRefusedAuthsContextKey struct{}

func withRequestRefusedAuths(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Value(requestRefusedAuthsContextKey{}).(map[string]struct{}); !ok {
		ctx = context.WithValue(ctx, requestRefusedAuthsContextKey{}, make(map[string]struct{}))
	}
	if _, ok := ctx.Value(requestRetryRefusedAuthsContextKey{}).(map[string]struct{}); !ok {
		ctx = context.WithValue(ctx, requestRetryRefusedAuthsContextKey{}, make(map[string]struct{}))
	}
	return ctx
}

func requestRefusedAuthsFromContext(ctx context.Context) map[string]struct{} {
	if ctx == nil {
		return nil
	}
	refused, _ := ctx.Value(requestRefusedAuthsContextKey{}).(map[string]struct{})
	return refused
}

func requestRetryRefusedAuthsFromContext(ctx context.Context) map[string]struct{} {
	if ctx == nil {
		return nil
	}
	refused, _ := ctx.Value(requestRetryRefusedAuthsContextKey{}).(map[string]struct{})
	return refused
}

func recordRequestRefusedAuth(ctx context.Context, authID string) {
	if authID == "" {
		return
	}
	if refused := requestRefusedAuthsFromContext(ctx); refused != nil {
		refused[authID] = struct{}{}
	}
}

func recordRequestRetryRefusedAuth(ctx context.Context, authID string) {
	if authID == "" {
		return
	}
	if refused := requestRetryRefusedAuthsFromContext(ctx); refused != nil {
		refused[authID] = struct{}{}
	}
}

func isAuthRefusedForRequestRetry(ctx context.Context, authID string) bool {
	if authID == "" {
		return false
	}
	if refused := requestRefusedAuthsFromContext(ctx); refused != nil {
		if _, ok := refused[authID]; ok {
			return true
		}
	}
	if retryRefused := requestRetryRefusedAuthsFromContext(ctx); retryRefused != nil {
		if _, ok := retryRefused[authID]; ok {
			return true
		}
	}
	return false
}

type requestAttemptedAuthsContextKey struct{}

type dispatchedAuthInfo struct {
	provider  string
	scrubbing bool
}

type requestAuthIDSet struct {
	mu  sync.Mutex
	ids map[string]struct{}

	dispatched              map[string]dispatchedAuthInfo
	verifiedScrubbingIDs    map[string]struct{}
	executedIDs             map[string]struct{}
	creditsEligibleIDs      map[string]struct{}
	provider                string
	credential              *Auth
	antigravityCredentials  map[string]*Auth
	boundRequestMaterial    bool
	signedRequestMaterial   bool
	allowOrdinaryFailover   bool
	skipAntigravityMaterial bool
}

func (s *requestAuthIDSet) add(authID string) {
	if s == nil {
		return
	}
	authID = strings.TrimSpace(authID)
	if authID == "" {
		return
	}
	s.mu.Lock()
	if s.ids == nil {
		s.ids = make(map[string]struct{})
	}
	s.ids[authID] = struct{}{}
	s.mu.Unlock()
}

func (s *requestAuthIDSet) soleID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.ids) == 1 {
		for id := range s.ids {
			return id
		}
	}
	return ""
}

func (s *requestAuthIDSet) addDispatched(provider string, scrubbing bool, authID string) {
	if s == nil {
		return
	}
	authID = strings.TrimSpace(authID)
	if authID == "" {
		return
	}
	info := dispatchedAuthInfo{
		provider:  canonicalSchedulingProvider(provider),
		scrubbing: scrubbing,
	}
	s.mu.Lock()
	if s.dispatched == nil {
		s.dispatched = make(map[string]dispatchedAuthInfo)
	}
	if prev, ok := s.dispatched[authID]; ok {
		// Preserve the most restrictive observed dispatch properties for this authID.
		if prev.provider != "antigravity" {
			info.provider = prev.provider
		}
		info.scrubbing = prev.scrubbing && info.scrubbing
	}
	s.dispatched[authID] = info
	s.mu.Unlock()
}

func (s *requestAuthIDSet) hasDispatchedOtherLocked(authID string) (hasOther bool, hasAntigravity bool, incompatible bool) {
	authID = strings.TrimSpace(authID)
	for id, info := range s.dispatched {
		if id != "" && id != authID {
			hasOther = true
			if info.provider == "antigravity" {
				hasAntigravity = true
			}
			if info.provider != "antigravity" || !info.scrubbing {
				incompatible = true
			}
		}
	}
	return hasOther, hasAntigravity, incompatible
}

func (s *requestAuthIDSet) hasDispatchedOtherThan(authID string) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	hasOther, _, _ := s.hasDispatchedOtherLocked(authID)
	return hasOther
}

func (s *requestAuthIDSet) addExecuted(authID string) {
	if s == nil {
		return
	}
	authID = strings.TrimSpace(authID)
	if authID == "" {
		return
	}
	s.mu.Lock()
	if s.executedIDs == nil {
		s.executedIDs = make(map[string]struct{})
	}
	s.executedIDs[authID] = struct{}{}
	s.mu.Unlock()
}

func (s *requestAuthIDSet) hasExecuted(authID string) bool {
	if s == nil {
		return false
	}
	authID = strings.TrimSpace(authID)
	if authID == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.executedIDs[authID]
	return ok
}

func (s *requestAuthIDSet) hasSignedRequestMaterial() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.signedRequestMaterial
}

func recordRequestDispatchedAuth(ctx context.Context, provider string, executor ProviderExecutor, authID string) {
	requestAttemptedAuthsFromContext(ctx).addDispatched(provider, executorSupportsAntigravitySignatureScrubbing(executor), authID)
}

func recordRequestExecutedAuth(ctx context.Context, authID string) {
	requestAttemptedAuthsFromContext(ctx).addExecuted(authID)
}

func signedAntigravityFailoverRestrictedToAntigravity(ctx context.Context) bool {
	attempts := requestAttemptedAuthsFromContext(ctx)
	if attempts == nil {
		return false
	}
	attempts.mu.Lock()
	defer attempts.mu.Unlock()
	return attempts.signedRequestMaterial && attempts.allowOrdinaryFailover &&
		attempts.credential != nil && canonicalSchedulingProvider(attempts.provider) == "antigravity"
}

func (m *Manager) providerSupportsAntigravitySignatureScrubbing(provider string) bool {
	if m == nil {
		return false
	}
	m.mu.RLock()
	executor, ok := m.executorLocked(provider)
	m.mu.RUnlock()
	return ok && executorSupportsAntigravitySignatureScrubbing(executor)
}

func (m *Manager) filterSignedAntigravityFailoverProviders(ctx context.Context, providers []string) ([]string, bool) {
	if !signedAntigravityFailoverRestrictedToAntigravity(ctx) {
		return providers, false
	}
	filtered := make([]string, 0, len(providers))
	for _, p := range providers {
		if canonicalSchedulingProvider(p) != "antigravity" {
			continue
		}
		if !m.providerSupportsAntigravitySignatureScrubbing(p) {
			continue
		}
		filtered = append(filtered, p)
	}
	return filtered, true
}

func (s *requestAuthIDSet) ordinaryFailoverAllowed() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.allowOrdinaryFailover
}

func committedAntigravityCredentialID(ctx context.Context) string {
	attempts := requestAttemptedAuthsFromContext(ctx)
	if attempts == nil {
		return ""
	}
	attempts.mu.Lock()
	defer attempts.mu.Unlock()
	if attempts.allowOrdinaryFailover || attempts.credential == nil || canonicalSchedulingProvider(attempts.provider) != "antigravity" {
		return ""
	}
	return strings.TrimSpace(attempts.credential.ID)
}

func (s *requestAuthIDSet) addCreditsEligible(authID string) {
	if s == nil {
		return
	}
	authID = strings.TrimSpace(authID)
	if authID == "" {
		return
	}
	s.mu.Lock()
	if s.creditsEligibleIDs == nil {
		s.creditsEligibleIDs = make(map[string]struct{})
	}
	s.creditsEligibleIDs[authID] = struct{}{}
	s.mu.Unlock()
}

func (s *requestAuthIDSet) hasCreditsEligible(authID string) bool {
	if s == nil {
		return false
	}
	authID = strings.TrimSpace(authID)
	if authID == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.creditsEligibleIDs[authID]
	return ok
}

func (s *requestAuthIDSet) hasOtherThan(authID string) bool {
	if s == nil {
		return false
	}
	authID = strings.TrimSpace(authID)
	s.mu.Lock()
	defer s.mu.Unlock()
	for id := range s.ids {
		if id != "" && id != authID {
			return true
		}
	}
	return false
}

func withRequestAttemptedAuths(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Value(requestAttemptedAuthsContextKey{}).(*requestAuthIDSet); ok {
		return ctx
	}
	return context.WithValue(ctx, requestAttemptedAuthsContextKey{}, &requestAuthIDSet{
		ids: make(map[string]struct{}),
	})
}

func requestAttemptedAuthsFromContext(ctx context.Context) *requestAuthIDSet {
	if ctx == nil {
		return nil
	}
	set, _ := ctx.Value(requestAttemptedAuthsContextKey{}).(*requestAuthIDSet)
	return set
}

func recordRequestAttemptedAuth(ctx context.Context, authID string) {
	requestAttemptedAuthsFromContext(ctx).add(authID)
}

func recordRequestCreditsEligibleAuth(ctx context.Context, authID string) {
	requestAttemptedAuthsFromContext(ctx).addCreditsEligible(authID)
}

func isCredentialTerminateScope(scope string) bool {
	return scope == "credential"
}

func keepPreferredCandidateError(current, next error) error {
	if next == nil {
		return current
	}
	if isCredentialTerminatedError(current) && !isCredentialTerminatedError(next) && !hasUpstreamExecutionAttempt(next) {
		return current
	}
	return next
}

func isRequestTerminatedError(err error) bool {
	var terminated *cliproxyexecutor.RequestTerminatedError
	return (errors.As(err, &terminated) && terminated != nil) || cliproxyexecutor.IsUpstreamWebsocketTurnError(err)
}

// requestRouteError translates account-scoped route failures into the normal
// credential failure pipeline, without treating request validation as failover.
type requestRouteError struct{ error }

func (e *requestRouteError) Unwrap() error          { return e.error }
func (*requestRouteError) IsCredentialScoped() bool { return true }

// verifyAntigravityRequestCredential checks continuity before route planning or
// during same-auth refresh where the caller does not carry an executor reference.
func verifyAntigravityRequestCredential(ctx context.Context, provider string, auth *Auth, commit bool) error {
	return verifyAntigravityRequestCredentialInternal(ctx, provider, nil, false, auth, commit)
}

// verifyAntigravityRequestCredentialForExecutor checks credential continuity and
// restricts failover of requests carrying historical thought signatures strictly
// to Antigravity-to-Antigravity attempts whose executor explicitly advertises
// signature scrubbing (passing nil here represents a plugin/non-scrubbing target).
func verifyAntigravityRequestCredentialForExecutor(ctx context.Context, provider string, executor ProviderExecutor, auth *Auth, commit bool) error {
	return verifyAntigravityRequestCredentialInternal(ctx, provider, executor, true, auth, commit)
}

func verifyAntigravityRequestCredentialInternal(ctx context.Context, provider string, executor ProviderExecutor, executorKnown bool, auth *Auth, commit bool) error {
	attempts := requestAttemptedAuthsFromContext(ctx)
	if attempts == nil || auth == nil {
		return nil
	}
	provider = canonicalSchedulingProvider(provider)
	attempts.mu.Lock()
	defer attempts.mu.Unlock()
	var hasPriorOther bool
	var priorDispatchedAntigravity bool
	var priorDispatchedIncompatible bool
	if attempts.credential != nil {
		hasPriorOther = attempts.provider != provider || attempts.credential.ID != auth.ID
	} else if attempts.signedRequestMaterial {
		hasPriorOther, priorDispatchedAntigravity, priorDispatchedIncompatible = attempts.hasDispatchedOtherLocked(auth.ID)
	}
	authID := strings.TrimSpace(auth.ID)
	targetScrubbing := executorSupportsAntigravitySignatureScrubbing(executor)
	if executorKnown && provider == "antigravity" && authID != "" && !targetScrubbing {
		delete(attempts.verifiedScrubbingIDs, authID)
	}
	if !executorKnown && !targetScrubbing {
		if _, ok := attempts.verifiedScrubbingIDs[authID]; ok {
			targetScrubbing = true
		}
	}
	if hasPriorOther && (provider == "antigravity" || attempts.provider == "antigravity" || priorDispatchedAntigravity) {
		if !attempts.allowOrdinaryFailover {
			return antigravityCredentialReplayError()
		}
		if attempts.signedRequestMaterial {
			if (attempts.credential != nil && attempts.provider != "antigravity") ||
				priorDispatchedIncompatible ||
				provider != "antigravity" ||
				!targetScrubbing {
				return antigravityCredentialReplayError()
			}
		}
	}
	if provider == "antigravity" {
		if previous := attempts.antigravityCredentials[auth.ID]; previous != nil && !sameAntigravityRequestCredential(previous, auth, attempts.allowOrdinaryFailover) {
			return antigravityCredentialReplayError()
		}
	}
	if executorKnown && provider == "antigravity" && authID != "" && targetScrubbing {
		if attempts.verifiedScrubbingIDs == nil {
			attempts.verifiedScrubbingIDs = make(map[string]struct{})
		}
		attempts.verifiedScrubbingIDs[authID] = struct{}{}
	}
	if commit {
		if attempts.signedRequestMaterial && provider == "antigravity" && !targetScrubbing {
			attempts.allowOrdinaryFailover = false
		}
		attempts.provider, attempts.credential = provider, auth.Clone()
		if provider == "antigravity" {
			if attempts.antigravityCredentials == nil {
				attempts.antigravityCredentials = make(map[string]*Auth)
			}
			attempts.antigravityCredentials[auth.ID] = attempts.credential
		}
	}
	return nil
}

func verifyPreparedAntigravityCredential(ctx context.Context, provider string, selected, prepared *Auth) error {
	return verifyPreparedAntigravityCredentialInternal(ctx, provider, nil, false, selected, prepared)
}

func verifyPreparedAntigravityCredentialForExecutor(ctx context.Context, provider string, executor ProviderExecutor, selected, prepared *Auth) error {
	return verifyPreparedAntigravityCredentialInternal(ctx, provider, executor, true, selected, prepared)
}

func verifyPreparedAntigravityCredentialInternal(ctx context.Context, provider string, executor ProviderExecutor, executorKnown bool, selected, prepared *Auth) error {
	if selected == nil || prepared == nil {
		return nil
	}
	if canonicalSchedulingProvider(provider) == "antigravity" &&
		((prepared.Provider != "" && canonicalSchedulingProvider(prepared.Provider) != "antigravity") ||
			!sameAntigravityRequestCredential(selected, prepared, true)) {
		return antigravityCredentialReplayError()
	}
	return verifyAntigravityRequestCredentialInternal(ctx, provider, executor, executorKnown, prepared, false)
}

func antigravityScrubbingExecutorForRequest(executor ProviderExecutor, opts cliproxyexecutor.Options) ProviderExecutor {
	if sel, fromHome := opts.ExecutionLifecycle.(*HomeDispatchSelection); fromHome && sel != nil && strings.TrimSpace(sel.ExecutorPlugin) != "" {
		return nil
	}
	return executor
}

// prepareRequestAfterAuth plans the upstream route before passing its format to the optional interceptor.
func prepareRequestAfterAuth(ctx context.Context, executor ProviderExecutor, auth *Auth, provider string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, requestedModel string) (cliproxyexecutor.Request, cliproxyexecutor.Options, error) {
	scrubExec := antigravityScrubbingExecutorForRequest(executor, opts)
	if errOwnership := verifyAntigravityRequestCredentialForExecutor(ctx, provider, scrubExec, auth, false); errOwnership != nil {
		return req, opts, errOwnership
	}
	if _, fromHome := opts.ExecutionLifecycle.(*HomeDispatchSelection); fromHome && provider == copilot.Provider {
		setHomeCopilotCallerScope(ctx, &opts)
	}
	if planner, ok := executor.(interface {
		PlanRequestRoute(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options, bool) (cliproxyexecutor.Options, error)
	}); ok {
		countOnly := ctx != nil && ctx.Value(countRequestContextKey{}) == true
		var err error
		opts, err = planner.PlanRequestRoute(ctx, auth, req, opts, countOnly)
		if err != nil {
			var upstream copilot.HTTPError
			if errors.As(err, &upstream) && copilot.IsCredentialStatus(upstream.StatusCode()) {
				err = markUpstreamExecutionAttemptWithProvider(&requestRouteError{err}, provider)
			}
			return req, opts, err
		}
	} else if planner, ok := executor.(interface {
		PlanRequestRoute(*Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) cliproxyexecutor.Options
	}); ok {
		opts = planner.PlanRequestRoute(auth, req, opts)
	}
	if opts.RequestAfterAuthInterceptor == nil {
		return req, opts, verifyAntigravityRequestCredentialForExecutor(ctx, provider, scrubExec, auth, true)
	}
	toFormat := requestToFormat(provider, executor, req, opts)
	resp := opts.RequestAfterAuthInterceptor(ctx, cliproxyexecutor.RequestAfterAuthInterceptRequest{
		SourceFormat:   opts.SourceFormat,
		ToFormat:       toFormat,
		Model:          req.Model,
		RequestedModel: requestedModel,
		Stream:         opts.Stream,
		Headers:        cloneRequestHeaders(opts.Headers),
		Body:           req.Payload,
		Metadata:       maps.Clone(opts.Metadata),
	})
	prevHeaders := opts.Headers
	opts.Headers = mergeRequestHeaders(opts.Headers, resp.Headers, resp.ClearHeaders)
	if len(resp.Body) > 0 {
		req.Payload = resp.Body
		opts.OriginalRequest = resp.Body
		tightenAntigravityRequestMaterial(ctx, opts.SourceFormat, resp.Body)
	}
	metadataCloned := false
	ensureWritableMetadata := func(allocate bool, hint int) {
		if metadataCloned {
			if opts.Metadata == nil && allocate {
				opts.Metadata = make(map[string]any, hint)
			}
			return
		}
		if opts.Metadata == nil {
			if allocate {
				opts.Metadata = make(map[string]any, hint)
				metadataCloned = true
			}
			return
		}
		opts.Metadata = maps.Clone(opts.Metadata)
		metadataCloned = true
	}
	if path := strings.TrimSpace(resp.Path); path != "" {
		ensureWritableMetadata(true, 1)
		opts.Metadata[cliproxyexecutor.RequestPathMetadataKey] = path
	}
	if resp.Terminate {
		terminated := &cliproxyexecutor.RequestTerminatedError{
			HTTPStatus: resp.StatusCode,
			Header:     cloneRequestHeaders(resp.ResponseHeaders),
			Body:       bytes.Clone(resp.ResponseBody),
		}
		if isCredentialTerminateScope(resp.TerminateScope) {
			return req, opts, &credentialTerminatedError{terminal: terminated}
		}
		return req, opts, terminated
	}
	if len(resp.ClearHeaders) > 0 || len(resp.Body) > 0 {
		evalPayload := opts.OriginalRequest
		if len(evalPayload) == 0 {
			evalPayload = req.Payload
		}
		info, ok := cliproxysession.ExtractSessionInfo(opts.Headers, evalPayload, opts.Metadata)
		if ok && info.SessionID != "" {
			ensureWritableMetadata(true, 2)
			opts.Metadata[cliproxyexecutor.CanonicalSessionIDMetadataKey] = cliproxysession.BoundSessionIdentity(info.SessionID)
			if info.ParentSessionID != "" && info.ParentSessionID != info.SessionID {
				opts.Metadata[cliproxyexecutor.ParentSessionIDMetadataKey] = cliproxysession.BoundSessionIdentity(info.ParentSessionID)
			} else {
				delete(opts.Metadata, cliproxyexecutor.ParentSessionIDMetadataKey)
			}
		} else {
			ensureWritableMetadata(false, 0)
			delete(opts.Metadata, cliproxyexecutor.CanonicalSessionIDMetadataKey)
			delete(opts.Metadata, cliproxyexecutor.ParentSessionIDMetadataKey)
			delete(opts.Metadata, cliproxyexecutor.LCPAffinitySessionIDMetadataKey)
		}
	} else if len(resp.Headers) > 0 {
		prevInfo, prevOK := cliproxysession.ExtractSessionInfo(prevHeaders, nil, nil)
		if info, ok := cliproxysession.ExtractSessionInfo(opts.Headers, nil, nil); ok && info.SessionID != "" {
			if !prevOK || prevInfo.SessionID != info.SessionID || prevInfo.ParentSessionID != info.ParentSessionID {
				ensureWritableMetadata(true, 2)
				opts.Metadata[cliproxyexecutor.CanonicalSessionIDMetadataKey] = cliproxysession.BoundSessionIdentity(info.SessionID)
				if info.ParentSessionID != "" && info.ParentSessionID != info.SessionID {
					opts.Metadata[cliproxyexecutor.ParentSessionIDMetadataKey] = cliproxysession.BoundSessionIdentity(info.ParentSessionID)
				} else {
					delete(opts.Metadata, cliproxyexecutor.ParentSessionIDMetadataKey)
				}
			}
		}
	}
	return req, opts, verifyAntigravityRequestCredentialForExecutor(ctx, provider, scrubExec, auth, true)
}

func requestToFormat(provider string, executor ProviderExecutor, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) sdktranslator.Format {
	resolver, ok := executor.(requestToFormatResolver)
	if ok && resolver != nil {
		formatRequestTo := resolver.RequestToFormat(req, opts)
		if formatRequestTo != "" {
			return formatRequestTo
		}
	}
	source := opts.SourceFormat.String()
	if source == "openai-image" || source == "openai-video" || source == "openai-speech" || opts.SourceFormat == sdktranslator.FormatOpenAIDecisions {
		return opts.SourceFormat
	}
	if opts.Alt == "responses/compact" && !opts.Stream {
		return sdktranslator.FormatOpenAIResponse
	}
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "codex":
		return sdktranslator.FormatCodex
	case "xai":
		return sdktranslator.FormatCodex
	case "claude":
		return sdktranslator.FormatClaude
	case "gemini", "vertex", "aistudio":
		return sdktranslator.FormatGemini
	case "kimi", "kimi-ai", "kimi.ai", "kimi.com":
		return sdktranslator.FormatOpenAI
	case "meta":
		return sdktranslator.FormatCodex
	case "antigravity":
		return sdktranslator.FormatAntigravity
	case "devin", "google-ultra":
		return sdktranslator.FormatInteractions
	default:
		return sdktranslator.FormatOpenAI
	}
}

func cloneRequestHeaders(src http.Header) http.Header {
	if src == nil {
		return nil
	}
	dst := make(http.Header, len(src))
	for key, values := range src {
		dst[key] = append([]string(nil), values...)
	}
	return dst
}

func mergeRequestHeaders(current, updates http.Header, clear []string) http.Header {
	if updates == nil && len(clear) == 0 {
		return current
	}
	out := cloneRequestHeaders(current)
	if out == nil && (len(updates) > 0 || len(clear) > 0) {
		out = make(http.Header)
	}
	for _, key := range clear {
		deleteRequestHeaderFold(out, key)
	}
	for key, values := range updates {
		deleteRequestHeaderFold(out, key)
		for _, value := range values {
			out.Add(key, value)
		}
	}
	return out
}

func deleteRequestHeaderFold(headers http.Header, key string) {
	if len(headers) == 0 {
		return
	}
	headers.Del(key)
	for existingKey := range headers {
		if strings.EqualFold(existingKey, key) {
			delete(headers, existingKey)
		}
	}
}

func executorForAuth(executor ProviderExecutor, auth *Auth) ProviderExecutor {
	if auth.AuthKind() == AuthKindAPIKey {
		if scoped, ok := executor.(APIKeyConfigExecutor); ok {
			return scoped.ForAPIKey()
		}
	}
	return executor
}

// syncPreferredUpstreamError refreshes the error that terminal selection
// will prefer over the last local failure when the attempt error gained a
// trusted retry annotation after its result was recorded.
func syncPreferredUpstreamError(upstreamErr *error, errExec error) {
	if upstreamErr == nil || errExec == nil || !hasUpstreamExecutionAttempt(errExec) {
		return
	}
	// A stream bootstrap wrapper built from an earlier attempt already
	// carries the response headers needed to hand that failure back as an
	// error stream; keep that earlier failure preferred. Only a hint
	// raised for the very same upstream attempt may annotate that wrapper
	// in place; a hint from a different credential attempt must not mutate
	// an earlier bootstrap, even when both attempts surfaced an equal
	// error value.
	var bootstrap *streamBootstrapError
	if errors.As(*upstreamErr, &bootstrap) && bootstrap != nil {
		if upstreamErrorMatchesBootstrap(errExec, bootstrap) {
			if hint := trustedRetryAfterHint(errExec); hint != nil && *hint > 0 {
				bootstrap.cause = withTrustedRetryAfter(bootstrap.cause, hint)
			}
			if IsRequestScopedContinueError(errExec) {
				bootstrap.cause = wrapRequestScopedContinueError(bootstrap.cause)
			}
			return
		}
		// A synthetic empty_stream wrapper must not mask a later real upstream
		// failure, and a headerless bootstrap wrapper can advance to a later
		// real bootstrap failure while still staying preferred over headerless
		// stream-start errors or empty_stream.
		if isEmptyStreamError(bootstrap.cause) && !isEmptyStreamError(errExec) {
			*upstreamErr = errExec
			return
		}
		var execBootstrap *streamBootstrapError
		if len(bootstrap.headers) == 0 && errors.As(errExec, &execBootstrap) && execBootstrap != nil && !isEmptyStreamError(execBootstrap.cause) {
			*upstreamErr = errExec
		}
		return
	}
	*upstreamErr = errExec
}

func isEmptyStreamError(err error) bool {
	var authErr *Error
	return errors.As(err, &authErr) && authErr != nil && authErr.Code == "empty_stream"
}

func isDirectStreamTerminalError(err error) bool {
	if err == nil {
		return false
	}
	var bootstrap *streamBootstrapError
	if errors.As(err, &bootstrap) && bootstrap != nil {
		return false
	}
	var headerErr *streamHeaderError
	if errors.As(err, &headerErr) && headerErr != nil {
		return true
	}
	if isTerminalRequestStopError(err) || isTOSViolationError(err) {
		return true
	}
	return !IsRequestScopedContinueError(err) && isRequestInvalidError(err)
}

// upstreamErrorMatchesBootstrap reports whether err belongs to the same
// upstream attempt that produced bootstrap. Attempt markers carry a
// process-unique id that survives annotation rebuilds, so a hint refreshed
// for the same attempt matches while a different credential attempt is
// rejected even when both surfaced the very same error value. The id is
// read from the innermost source the attempt owns: a nested bootstrap
// wrapper's recorded id first, then the outer attempt marker. Only when
// neither side carries an attempt id (for example tests that bypass the
// marking helpers) does the check fall back to cause identity.
func upstreamErrorMatchesBootstrap(err error, bootstrap *streamBootstrapError) bool {
	if err == nil || bootstrap == nil {
		return false
	}
	execAttemptID := uint64(0)
	var execBootstrap *streamBootstrapError
	if errors.As(err, &execBootstrap) && execBootstrap != nil {
		execAttemptID = execBootstrap.attemptID
	}
	if execAttemptID == 0 {
		var marked *upstreamExecutionAttemptError
		if errors.As(err, &marked) && marked != nil {
			execAttemptID = marked.attemptID
		}
	}
	if execAttemptID != 0 && bootstrap.attemptID != 0 {
		return execAttemptID == bootstrap.attemptID
	}
	return sameInterfaceHeader(unwrapBootstrapSyncError(err), bootstrap.cause)
}

// unwrapBootstrapSyncError peels the wrappers syncPreferredUpstreamError
// deals with so the underlying failure can be compared by identity.
func unwrapBootstrapSyncError(err error) error {
	for err != nil {
		switch wrapped := err.(type) {
		case *upstreamExecutionAttemptError:
			err = wrapped.cause
		case *trustedRetryAfterError:
			err = wrapped.cause
		case *streamBootstrapError:
			err = wrapped.cause
		case requestScopedContinueError:
			err = wrapped.error
		default:
			return err
		}
	}
	return nil
}

func (m *Manager) pickNextMixedWithLazyDiscovery(ctx context.Context, providers []string, routeModel string, pickOpts cliproxyexecutor.Options, tried map[string]struct{}) (*Auth, ProviderExecutor, string, error) {
	if committedID := committedAntigravityCredentialID(ctx); committedID != "" {
		if pinned := pinnedAuthIDFromMetadata(pickOpts.Metadata); pinned != "" && pinned != committedID {
			return nil, nil, "", antigravityCredentialReplayError()
		} else if pinned == "" {
			if pickOpts.Metadata == nil {
				pickOpts.Metadata = make(map[string]any, 1)
			}
			pickOpts.Metadata[cliproxyexecutor.PinnedAuthMetadataKey] = committedID
			defer delete(pickOpts.Metadata, cliproxyexecutor.PinnedAuthMetadataKey)
		}
	}
	if filtered, restricted := m.filterSignedAntigravityFailoverProviders(ctx, providers); restricted {
		if len(filtered) == 0 {
			return nil, nil, "", antigravityCredentialReplayError()
		}
		providers = filtered
	}
	if _, errBoundRefresh := m.refreshBoundExpiredClaudeAuthForRequest(ctx, providers, routeModel, pickOpts, tried, false); errBoundRefresh != nil {
		return nil, nil, "", errBoundRefresh
	}
	expiredBeforeIDs := m.claudeExpiredRequestRefreshIDs(ctx, providers, routeModel, pickOpts, tried)
	expiredBeforePick := len(expiredBeforeIDs) > 0
	ctx, pluginTrace := withPluginSchedulerPickTrace(ctx)
	ctx, pickTrace := withClaudePickCandidateTrace(ctx)
	auth, executor, provider, errPick := m.pickNextMixed(ctx, providers, routeModel, pickOpts, tried)
	expiredBeforeIDs = consumeClaudePickSnapshotRenewals(expiredBeforeIDs, pickTrace)
	if errPick != nil && !isSchedulerRejectError(errPick) && !isPluginSchedulerCallError(errPick) && !isSchedulerContextError(errPick) && !isRequestStopError(errPick) && !isRequestScopedError(errPick) && !isRequestInvalidError(errPick) && ctx != nil && ctx.Err() == nil {
		neverBound := m.claudeSessionRebindNeverBound(providers, routeModel, pickOpts)
		pluginOwnsPick := false
		probeAuthID := ""
		probeCandidate := pluginapi.SchedulerAuthCandidate{}
		keepalivePayload := pickOpts.OriginalRequest
		isAntigravityKeepalive := !isCountTokensOperationMetadata(pickOpts.Metadata) && mayRouteAntigravityKeepalive(providers) && cliproxysession.IsAntigravityPromptCacheKeepalivePayload(keepalivePayload)
		if m.hasPluginScheduler() && !isAntigravityKeepalive {
			if neverBound {
				if pluginTrace != nil && pluginTrace.consulted {
					pluginOwnsPick = pluginTrace.handled
				} else {
					ownsPick, selectedID, approvedCandidate, errProbe := m.pluginSchedulerWouldHandlePick(ctx, providers, routeModel, pickOpts, tried)
					if errProbe != nil {
						return nil, nil, "", errProbe
					}
					pluginOwnsPick = ownsPick
					probeAuthID = selectedID
					probeCandidate = approvedCandidate
				}
			} else if pluginTrace != nil && pluginTrace.consulted {
				pluginOwnsPick = pluginTrace.handled
			}
		}
		if isAntigravityKeepalive {
			return auth, executor, provider, errPick
		}
		if neverBound && !pluginOwnsPick {
			if m.hasPluginScheduler() {
				refreshedBound, errBoundRefresh := m.refreshBoundExpiredClaudeAuthForRequest(ctx, providers, routeModel, pickOpts, tried, true)
				if errBoundRefresh != nil {
					return nil, nil, "", errBoundRefresh
				}
				if refreshedBound {
					pickedAuth, pickedExecutor, pickedProvider, picked, errRefreshPick := m.pickClaudeAfterRequestRefresh(ctx, providers, routeModel, pickOpts, tried)
					if errRefreshPick != nil {
						return nil, nil, "", errRefreshPick
					}
					if picked {
						auth, executor, provider, errPick = pickedAuth, pickedExecutor, pickedProvider, nil
					}
				}
			}
		} else if !neverBound || pluginOwnsPick {
			if probeAuthID != "" {
				if current, ok := m.GetByID(probeAuthID); ok && current != nil && !current.HasValidAccessToken(time.Now()) {
					if _, errRefresh := m.refreshAuthForRequest(withExpiredAccessTokenRefresh(ctx), probeAuthID, authAccessToken(current)); errRefresh != nil && (isRequestStopError(errRefresh) || isRequestScopedError(errRefresh)) {
						return nil, nil, "", errRefresh
					}
				}
				liveProbe, okLiveProbe := m.GetByID(probeAuthID)
				if resolvedAuth, resolvedExecutor, resolvedProvider, ok := m.resolvedAvailableAuth(ctx, probeAuthID, routeModel, pickOpts); ok && okLiveProbe && !schedulerAuthCandidateChanged(probeCandidate, liveProbe) {
					auth, executor, provider, errPick = resolvedAuth, resolvedExecutor, resolvedProvider, nil
				} else {
					skipPick := true
					pickedAuth, pickedExecutor, pickedProvider, picked, poolChanged, errRefreshPick := m.refreshExpiredClaudeAuthsForRequest(ctx, providers, routeModel, pickOpts, tried, errPick, skipPick, expiredBeforePick, pluginOwnsPick, expiredBeforeIDs)
					if errRefreshPick != nil {
						return nil, nil, "", errRefreshPick
					}
					if picked {
						auth, executor, provider, errPick = pickedAuth, pickedExecutor, pickedProvider, nil
					} else if poolChanged {
						pickedAuth, pickedExecutor, pickedProvider, picked, errRefreshPick = m.pickClaudeAfterRequestRefresh(ctx, providers, routeModel, pickOpts, tried)
						if errRefreshPick != nil {
							return nil, nil, "", errRefreshPick
						}
						if picked {
							auth, executor, provider, errPick = pickedAuth, pickedExecutor, pickedProvider, nil
						}
					}
				}
			} else {
				// FillFirst, weighted, and plugin selection need the recovered pool
				// before picking. Round-robin can still stop after the first usable
				// credential.
				skipPick := pluginOwnsPick || m.claudeRequestRefreshNeedsFullPool() || m.claudeBindingAdvisorNeedsAllPriorities(providers, routeModel, pickOpts) || m.claudeBindingRestorerNeedsAllPriorities(providers, routeModel, pickOpts)
				pickedAuth, pickedExecutor, pickedProvider, picked, poolChanged, errRefreshPick := m.refreshExpiredClaudeAuthsForRequest(ctx, providers, routeModel, pickOpts, tried, errPick, skipPick, expiredBeforePick, pluginOwnsPick, expiredBeforeIDs)
				if errRefreshPick != nil {
					return nil, nil, "", errRefreshPick
				}
				if picked {
					auth, executor, provider, errPick = pickedAuth, pickedExecutor, pickedProvider, nil
				} else if skipPick && poolChanged {
					pickedAuth, pickedExecutor, pickedProvider, picked, errRefreshPick = m.pickClaudeAfterRequestRefresh(ctx, providers, routeModel, pickOpts, tried)
					if errRefreshPick != nil {
						return nil, nil, "", errRefreshPick
					}
					if picked {
						auth, executor, provider, errPick = pickedAuth, pickedExecutor, pickedProvider, nil
					}
				}
			}
		}
	}
	if errPick == nil || isSchedulerRejectError(errPick) || isPluginSchedulerCallError(errPick) || isSchedulerContextError(errPick) || isRequestStopError(errPick) || isRequestScopedError(errPick) || ctx == nil || ctx.Err() != nil || !slices.Contains(providers, "antigravity") {
		return auth, executor, provider, errPick
	}
	if pinnedAuthIDFromMetadata(pickOpts.Metadata) != "" || !m.lazyAntigravityCatalogEnabled() {
		return auth, executor, provider, errPick
	}
	discoveryCtx := withLazyAntigravityCatalogExcludedAuths(ctx, tried)
	m.EnsureLazyAntigravityCatalog(discoveryCtx, routeModel)
	return m.pickNextMixed(ctx, providers, routeModel, pickOpts, tried)
}

func (m *Manager) claudeRequestRefreshNeedsFullPool() bool {
	if m == nil {
		return false
	}
	if m.hasPluginScheduler() {
		return true
	}
	selector := m.Selector()
	if affinity, ok := selector.(*SessionAffinitySelector); ok && affinity != nil {
		selector = affinity.fallback
	}
	switch selector.(type) {
	case *FillFirstSelector, *WeightedRoundRobinSelector:
		return true
	default:
		return false
	}
}

func (m *Manager) claudeBindingAdvisorNeedsAllPriorities(providers []string, routeModel string, pickOpts cliproxyexecutor.Options) bool {
	if m == nil || isCountTokensOperationMetadata(pickOpts.Metadata) {
		return false
	}
	if pinnedAuthIDFromMetadata(pickOpts.Metadata) != "" {
		return false
	}
	if snapshotSessionBindingAdvisor(m.snapshotPluginSchedulerRef()) == nil {
		return false
	}
	affinity, ok := m.Selector().(*SessionAffinitySelector)
	if !ok || affinity == nil {
		return false
	}
	primaryID, _ := extractSessionIDs(pickOpts.Headers, pickOpts.OriginalRequest, pickOpts.Metadata)
	if primaryID == "" {
		return false
	}
	// Transient preserve-binding failover skips advisors and uses the preferred
	// fallback tier, so lower-priority recovery cannot affect this request.
	if boundID, bound := affinity.boundAuthForRequest(providers, routeModel, pickOpts); bound {
		if auth, okAuth := m.GetByID(boundID); okAuth && auth != nil {
			// Native pick computes transient IDs from request-eligible affinity
			// candidates. A warm binding that no longer supports the route model
			// is replaced and can still consult the advisor.
			if m.authSupportsRouteModel(registry.GetGlobalRegistry(), auth, routeModel) && affinity.shouldPreserveBindingWhenUnavailable(context.Background(), []*Auth{auth}, routeModel, pickOpts, boundID, affinity.now()) {
				return false
			}
		}
	}
	return true
}

func (m *Manager) claudeBindingRestorerNeedsAllPriorities(providers []string, routeModel string, pickOpts cliproxyexecutor.Options) bool {
	if m == nil || isCountTokensOperationMetadata(pickOpts.Metadata) {
		return false
	}
	if pinnedAuthIDFromMetadata(pickOpts.Metadata) != "" {
		return false
	}
	if snapshotSessionBindingRestorer(m.snapshotPluginSchedulerRef()) == nil {
		return false
	}
	affinity, ok := m.Selector().(*SessionAffinitySelector)
	if !ok || affinity == nil {
		return false
	}
	primaryID, _ := extractExplicitSessionIDs(pickOpts.Headers, pickOpts.OriginalRequest, pickOpts.Metadata)
	if primaryID == "" {
		return false
	}
	// A warm cache hit returns before restore lookup, so restoration cannot
	// consult a recovered lower-priority credential for this request.
	if _, bound := affinity.boundAuthForRequest(providers, routeModel, pickOpts); bound {
		return false
	}
	// Native restore lookup only runs while host uptime is still inside the
	// affinity TTL. After that window, preferred-tier recovery is enough.
	if affinity.cache == nil {
		return false
	}
	ttl := affinity.cache.TTL()
	hostStart := affinity.hostStartedAt()
	now := affinity.now()
	if ttl <= 0 || hostStart.IsZero() || now.Sub(hostStart) >= ttl {
		return false
	}
	sessionIDs := claudeRestoreGuardedSessionIDs(pickOpts)
	callerScope := sessionMetadataString(pickOpts.Metadata, cliproxyexecutor.CallerScopeMetadataKey)
	modelKey := canonicalModelKey(routeModel)
	// An explicit release suppresses restore lookup for the rest of the window.
	return !affinity.cache.isReleasedAfterForModel("", sessionIDs, 0, modelKey, canonicalSchedulingProvider("mixed"), callerScope)
}

func claudeRestoreGuardedSessionIDs(pickOpts cliproxyexecutor.Options) []string {
	primaryID, fallbackID, aliasIDs := extractExplicitSessionIDsWithAliases(pickOpts.Headers, pickOpts.OriginalRequest, pickOpts.Metadata)
	if primaryID == "" {
		return nil
	}
	primaryID = cliproxysession.BoundSessionIdentity(primaryID)
	if fallbackID != "" {
		fallbackID = cliproxysession.BoundSessionIdentity(fallbackID)
	}
	canonicalID := primaryID
	isFork := false
	if pickOpts.Metadata != nil {
		if forkFlag, ok := pickOpts.Metadata[cliproxyexecutor.IsForkMetadataKey].(bool); ok && forkFlag {
			isFork = true
		}
	}
	isSubagent := !isFork && isSubagentSession(primaryID, fallbackID)
	sessionIDs := make([]string, 0, 3+len(aliasIDs))
	sessionIDs = append(sessionIDs, canonicalID)
	if primaryID != canonicalID {
		sessionIDs = append(sessionIDs, primaryID)
	}
	if fallbackID != "" && fallbackID != primaryID && !isSubagent && !isFork {
		sessionIDs = append(sessionIDs, fallbackID)
	}
	for _, rawAlias := range aliasIDs {
		bounded := cliproxysession.BoundSessionIdentity(rawAlias)
		if bounded == "" || bounded == primaryID || bounded == fallbackID {
			continue
		}
		sessionIDs = append(sessionIDs, bounded)
	}
	return sessionIDs
}

func (m *Manager) claudeRequestRefreshNeedsAllPriorities(providers []string, routeModel string, pickOpts cliproxyexecutor.Options, tried map[string]struct{}, pluginOwnsPick bool) bool {
	if m == nil {
		return false
	}
	scheduler := m.snapshotPluginSchedulerRef()
	if pluginSchedulerWantsAcrossPriorities(scheduler) {
		return true
	}
	if pool, ok := scheduler.(pluginSchedulerPriorityPool); ok && pool != nil && pool.SchedulerWantsAllPriorityCandidates() {
		return true
	}
	if pluginOwnsPick {
		return false
	}
	// A declining full scheduler falls back to native affinity, which can still
	// consult a binding advisor or restorer across priority tiers. Scheduler
	// activity alone should not hide those native lookups, but without them the
	// plugin path keeps preferred-tier recovery.
	if isPluginSchedulerActive(scheduler) && !m.claudeBindingAdvisorNeedsAllPriorities(providers, routeModel, pickOpts) && !m.claudeBindingRestorerNeedsAllPriorities(providers, routeModel, pickOpts) {
		return false
	}
	if isCountTokensOperationMetadata(pickOpts.Metadata) {
		return false
	}
	affinity, ok := m.Selector().(*SessionAffinitySelector)
	if !ok || affinity == nil {
		return false
	}
	// Native binding advisors see candidates across priority tiers. Recovering
	// only the preferred tier can leave a lower-priority credential expired, so
	// a new session with a single available candidate never consults the advisor.
	if m.claudeBindingAdvisorNeedsAllPriorities(providers, routeModel, pickOpts) {
		return true
	}
	// Native restore lookup can only revive a saved credential that is already
	// available, and only while the post-restart restore window is open. A
	// returning explicit session therefore needs every priority tier recovered
	// before selection, including a lower-priority saved account.
	if m.claudeBindingRestorerNeedsAllPriorities(providers, routeModel, pickOpts) {
		return true
	}
	boundID, bound := affinity.boundAuthForRequest(providers, routeModel, pickOpts)
	if !bound {
		return false
	}
	if _, skipped := tried[boundID]; skipped {
		return false
	}
	current, ok := m.GetByID(boundID)
	if !ok || current == nil {
		return false
	}
	boundProvider := canonicalSchedulingProvider(executorKeyFromAuth(current))
	inProviderSet := false
	for _, provider := range providers {
		if canonicalSchedulingProvider(provider) == boundProvider {
			inProviderSet = true
			break
		}
	}
	if boundProvider == "" || !inProviderSet {
		return false
	}
	checkModel := routeModel
	if resolved := strings.TrimSpace(m.selectionModelForAuth(current, routeModel)); resolved != "" {
		checkModel = resolved
	}
	now := time.Now()
	if claudeRefreshBackoffActive(current, now) {
		return false
	}
	if !current.HasValidAccessToken(now) && !authHasRefreshCredential(current) {
		return false
	}
	blocked, _, _ := isAuthBlockedForModelWithOptions(nil, current, checkModel, now, true)
	if blocked {
		return false
	}
	if UnwrapWeightedRoundRobinSelector(affinity) != nil && authWeight(current) <= 0 {
		return false
	}
	if !m.authSupportsRouteModel(registry.GetGlobalRegistry(), current, routeModel) {
		return false
	}
	return true
}

func (m *Manager) claudeExpiredRequestRefreshIDs(ctx context.Context, providers []string, routeModel string, pickOpts cliproxyexecutor.Options, tried map[string]struct{}) []string {
	if m == nil || m.HomeEnabled() || ctx == nil || ctx.Err() != nil {
		return nil
	}
	wantsClaude := false
	for _, provider := range providers {
		if strings.EqualFold(strings.TrimSpace(provider), "claude") {
			wantsClaude = true
			break
		}
	}
	if !wantsClaude {
		return nil
	}

	now := time.Now()
	pinned := pinnedAuthIDFromMetadata(pickOpts.Metadata)
	eligibility := authSelectionEligibilityForRequest(ctx, pickOpts)
	registryRef := registry.GetGlobalRegistry()
	selector := m.Selector()
	var ids []string
	m.mu.RLock()
	defer m.mu.RUnlock()
	for id, auth := range m.auths {
		if auth == nil {
			continue
		}
		if _, skipped := tried[id]; skipped {
			continue
		}
		if pinned != "" && auth.ID != pinned {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(auth.Provider), "claude") {
			continue
		}
		if auth.Disabled || auth.Status == StatusDisabled {
			continue
		}
		if hasUnauthorizedAuthFailure(auth) || hasDisabledInvalidGrantFailure(auth) || authHasUnchangedRejectedRefreshToken(auth) {
			continue
		}
		if !authHasRefreshCredential(auth) {
			continue
		}
		if !eligibility.allows(auth, routeModel) {
			continue
		}
		if UnwrapWeightedRoundRobinSelector(selector) != nil && authWeight(auth) <= 0 {
			continue
		}
		if !m.authSupportsRouteModel(registryRef, auth, routeModel) {
			continue
		}
		exp, ok := auth.AccessTokenExpirationTime()
		if !ok || exp.IsZero() || exp.After(now) {
			continue
		}
		checkModel := routeModel
		if resolved := strings.TrimSpace(m.selectionModelForAuth(auth, routeModel)); resolved != "" {
			checkModel = resolved
		}
		if claudeRefreshBackoffActive(auth, now) {
			continue
		}
		blocked, _, _ := isAuthBlockedForModelWithOptions(ctx, auth, checkModel, now, true)
		if blocked && !claudeRefreshUnavailabilityRecoverableForRequest(auth, checkModel, now) {
			continue
		}
		ids = append(ids, auth.ID)
	}
	return ids
}

func (m *Manager) claudeRequestRefreshCandidateEligible(ctx context.Context, auth *Auth, providers []string, routeModel string, pickOpts cliproxyexecutor.Options, tried map[string]struct{}) bool {
	if m == nil || auth == nil {
		return false
	}
	if _, skipped := tried[auth.ID]; skipped {
		return false
	}
	if pinned := pinnedAuthIDFromMetadata(pickOpts.Metadata); pinned != "" && auth.ID != pinned {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(auth.Provider), "claude") {
		return false
	}
	providerOK := false
	authProvider := canonicalSchedulingProvider(executorKeyFromAuth(auth))
	for _, provider := range providers {
		if canonicalSchedulingProvider(provider) == authProvider {
			providerOK = true
			break
		}
	}
	if !providerOK {
		return false
	}
	if auth.Disabled || auth.Status == StatusDisabled {
		return false
	}
	if hasUnauthorizedAuthFailure(auth) || hasDisabledInvalidGrantFailure(auth) || authHasUnchangedRejectedRefreshToken(auth) {
		return false
	}
	if !authHasRefreshCredential(auth) && !auth.HasValidAccessToken(time.Now()) {
		return false
	}
	if !authSelectionEligibilityForRequest(ctx, pickOpts).allows(auth, routeModel) {
		return false
	}
	if UnwrapWeightedRoundRobinSelector(m.Selector()) != nil && authWeight(auth) <= 0 {
		return false
	}
	if !m.authSupportsRouteModel(registry.GetGlobalRegistry(), auth, routeModel) {
		return false
	}
	checkModel := routeModel
	if resolved := strings.TrimSpace(m.selectionModelForAuth(auth, routeModel)); resolved != "" {
		checkModel = resolved
	}
	now := time.Now()
	if !auth.HasValidAccessToken(now) {
		if claudeRefreshBackoffActive(auth, now) {
			return false
		}
		blocked, _, _ := isAuthBlockedForModelWithOptions(ctx, auth, checkModel, now, true)
		if blocked && !claudeRefreshUnavailabilityRecoverableForRequest(auth, checkModel, now) {
			return false
		}
	}
	return true
}

// refreshExpiredClaudeAuthsForRequest renews Claude OAuth credentials whose
// access tokens expired while background refresh was deferred. An inbound
// request is the trigger. Renewal waits until expiry; a still-valid token keeps
// serving, and background refresh stays on the existing standby activity gate.
// Codex on-demand renewal is out of scope.
func (m *Manager) refreshExpiredClaudeAuthsForRequest(ctx context.Context, providers []string, routeModel string, pickOpts cliproxyexecutor.Options, tried map[string]struct{}, pickErr error, skipPick bool, expiredBeforePick bool, pluginOwnsPick bool, expiredBeforeIDs []string) (*Auth, ProviderExecutor, string, bool, bool, error) {
	if m == nil || m.HomeEnabled() || ctx == nil || ctx.Err() != nil {
		return nil, nil, "", false, false, nil
	}
	if claudePickCandidateTraceFromContext(ctx) == nil {
		ctx, _ = withClaudePickCandidateTrace(ctx)
	}
	ids := m.claudeExpiredRequestRefreshIDs(ctx, providers, routeModel, pickOpts, tried)
	sort.SliceStable(ids, func(i, j int) bool {
		left, _ := m.GetByID(ids[i])
		right, _ := m.GetByID(ids[j])
		leftPriority, rightPriority := authPriority(left), authPriority(right)
		if leftPriority != rightPriority {
			return leftPriority > rightPriority
		}
		return ids[i] < ids[j]
	})
	if len(ids) == 0 {
		// Another inbound request may already have renewed the expired token
		// after this request's first pick failed. Retry selection only when a
		// credential that was expired before that pick is now selectable, so a
		// backoff exclusion or selector refusal does not pick twice.
		stillExpiredIDs := ids
		if m.claudeConcurrentRenewalMadeSelectable(ctx, routeModel, pickOpts, tried, expiredBeforeIDs, stillExpiredIDs) && claudePickFailureMayRetryAfterRefresh(pickErr) {
			if skipPick {
				return nil, nil, "", false, true, nil
			}
			if auth, executor, provider, picked, errPick := m.pickClaudeAfterRequestRefresh(ctx, providers, routeModel, pickOpts, tried); errPick != nil || picked {
				return auth, executor, provider, picked, true, errPick
			}
		}
		return nil, nil, "", false, false, nil
	}

	// A preferred credential may already have been renewed after the first pick
	// failed and before this recovery snapshot. Select that credential before
	// spending the request deadline on lower-priority OAuth. Same-tier or
	// still-expired preferred credentials still recover first. Across-priority
	// schedulers still recover the full pool before selection.
	recoveryPicked := false
	if !m.claudeRequestRefreshNeedsAllPriorities(providers, routeModel, pickOpts, tried, pluginOwnsPick) && m.claudeConcurrentRenewalMadePreferredSelectable(ctx, routeModel, pickOpts, tried, expiredBeforeIDs, ids) && claudePickFailureMayRetryAfterRefresh(pickErr) {
		expiredBeforeIDs = m.claudeExpiredRequestRefreshIDs(ctx, providers, routeModel, pickOpts, tried)
		resetClaudePickCandidateTrace(ctx)
		if auth, executor, provider, picked, errPick := m.pickClaudeAfterRequestRefresh(ctx, providers, routeModel, pickOpts, tried); errPick != nil || picked {
			return auth, executor, provider, picked, true, errPick
		}
		expiredBeforeIDs = consumeClaudePickSnapshotRenewals(expiredBeforeIDs, claudePickCandidateTraceFromContext(ctx))
		recoveryPicked = true
	}

	stopAfterPreferredTier := skipPick && !m.claudeRequestRefreshNeedsAllPriorities(providers, routeModel, pickOpts, tried, pluginOwnsPick)
	poolChanged := false
	activePriority := 0
	haveActivePriority := false
	for _, id := range ids {
		if ctx.Err() != nil {
			break
		}
		current, ok := m.GetByID(id)
		if !ok || current == nil {
			continue
		}
		priority := authPriority(current)
		if stopAfterPreferredTier && haveActivePriority && priority != activePriority {
			stillExpiredIDs := m.claudeExpiredRequestRefreshIDs(ctx, providers, routeModel, pickOpts, tried)
			// Compare against the next tier about to be refreshed. A still-expired
			// sibling in the preferred tier must not hide a concurrently renewed
			// preferred credential from this boundary pick.
			concurrentPreferred := m.claudeConcurrentRenewalMadeSelectableAbovePriority(ctx, routeModel, pickOpts, tried, expiredBeforeIDs, stillExpiredIDs, priority)
			if poolChanged || concurrentPreferred {
				expiredBeforeIDs = stillExpiredIDs
				resetClaudePickCandidateTrace(ctx)
				if auth, executor, provider, picked, errPick := m.pickClaudeAfterRequestRefresh(ctx, providers, routeModel, pickOpts, tried); errPick != nil || picked {
					return auth, executor, provider, picked, true, errPick
				}
				expiredBeforeIDs = consumeClaudePickSnapshotRenewals(expiredBeforeIDs, claudePickCandidateTraceFromContext(ctx))
				recoveryPicked = true
				poolChanged = false
			}
		}
		activePriority = priority
		haveActivePriority = true
		alreadySeen := recoveryPicked && !slices.Contains(expiredBeforeIDs, id)
		if !m.claudeRequestRefreshCandidateEligible(ctx, current, providers, routeModel, pickOpts, tried) {
			continue
		}
		if current.HasValidAccessToken(time.Now()) {
			// Before any recovery pick, an already-valid credential is a new
			// pool change. After a completed recovery pick, only a credential
			// that was still expired when that pick started is a later change.
			// A renewal during Pick is not consumed here: the pick cloned
			// candidates before the callback, so a later pick may still need it.
			if alreadySeen {
				continue
			}
			if !m.claudeRecoveredAuthSelectable(ctx, current, routeModel, pickOpts, tried) {
				continue
			}
			if skipPick {
				poolChanged = true
				continue
			}
			poolChanged = true
			expiredBeforeIDs = m.claudeExpiredRequestRefreshIDs(ctx, providers, routeModel, pickOpts, tried)
			resetClaudePickCandidateTrace(ctx)
			if auth, executor, provider, picked, errPick := m.pickClaudeAfterRequestRefresh(ctx, providers, routeModel, pickOpts, tried); errPick != nil || picked {
				return auth, executor, provider, picked, true, errPick
			}
			expiredBeforeIDs = consumeClaudePickSnapshotRenewals(expiredBeforeIDs, claudePickCandidateTraceFromContext(ctx))
			recoveryPicked = true
			continue
		}
		if _, errRefresh := m.refreshAuthForRequest(withExpiredAccessTokenRefresh(ctx), id, authAccessToken(current)); errRefresh == nil {
			refreshed, okRefresh := m.GetByID(id)
			if !okRefresh || refreshed == nil || !refreshed.HasValidAccessToken(time.Now()) {
				continue
			}
			// A concurrent renewal can land after this loop cloned current and
			// before the recovery pick. The refresh then succeeds without OAuth
			// because the token was already replaced. Treat that as a pool change
			// only when this credential was still expired in the pre-pick snapshot.
			if alreadySeen {
				continue
			}
			if !m.claudeRecoveredAuthSelectable(ctx, refreshed, routeModel, pickOpts, tried) {
				continue
			}
			if skipPick {
				poolChanged = true
				continue
			}
			poolChanged = true
			expiredBeforeIDs = m.claudeExpiredRequestRefreshIDs(ctx, providers, routeModel, pickOpts, tried)
			resetClaudePickCandidateTrace(ctx)
			if auth, executor, provider, picked, errPick := m.pickClaudeAfterRequestRefresh(ctx, providers, routeModel, pickOpts, tried); errPick != nil || picked {
				return auth, executor, provider, picked, true, errPick
			}
			expiredBeforeIDs = consumeClaudePickSnapshotRenewals(expiredBeforeIDs, claudePickCandidateTraceFromContext(ctx))
			recoveryPicked = true
		} else if isRequestStopError(errRefresh) || isRequestScopedError(errRefresh) {
			return nil, nil, "", false, poolChanged, errRefresh
		}
	}
	// Another request may have renewed a sibling after the first pick failed
	// while other credentials remain expired. If those remaining renewals fail,
	// still treat the pool as changed so the usable sibling can be selected.
	// Compare against the live expired set: a credential that was still expired
	// in the recovery snapshot may have been renewed by another request while
	// this recovery was in progress.
	stillExpiredIDs := m.claudeExpiredRequestRefreshIDs(ctx, providers, routeModel, pickOpts, tried)
	if m.claudeConcurrentRenewalMadeSelectable(ctx, routeModel, pickOpts, tried, expiredBeforeIDs, stillExpiredIDs) && claudePickFailureMayRetryAfterRefresh(pickErr) {
		if skipPick {
			return nil, nil, "", false, true, nil
		}
		if auth, executor, provider, picked, errPick := m.pickClaudeAfterRequestRefresh(ctx, providers, routeModel, pickOpts, tried); errPick != nil || picked {
			return auth, executor, provider, picked, true, errPick
		}
		poolChanged = true
	}
	return nil, nil, "", false, poolChanged, nil
}

func (m *Manager) claudeConcurrentRenewalMadeSelectable(ctx context.Context, routeModel string, pickOpts cliproxyexecutor.Options, tried map[string]struct{}, expiredBeforeIDs, stillExpiredIDs []string) bool {
	if m == nil || len(expiredBeforeIDs) == 0 {
		return false
	}
	stillExpired := make(map[string]struct{}, len(stillExpiredIDs))
	for _, id := range stillExpiredIDs {
		stillExpired[id] = struct{}{}
	}
	now := time.Now()
	pinned := pinnedAuthIDFromMetadata(pickOpts.Metadata)
	eligibility := authSelectionEligibilityForRequest(ctx, pickOpts)
	registryRef := registry.GetGlobalRegistry()
	selector := m.Selector()
	for _, id := range expiredBeforeIDs {
		if _, remainsExpired := stillExpired[id]; remainsExpired {
			continue
		}
		auth, ok := m.GetByID(id)
		if !ok || auth == nil || !auth.HasValidAccessToken(now) {
			continue
		}
		if _, skipped := tried[id]; skipped {
			continue
		}
		if pinned != "" && auth.ID != pinned {
			continue
		}
		if auth.Disabled || auth.Status == StatusDisabled {
			continue
		}
		if !eligibility.allows(auth, routeModel) {
			continue
		}
		if UnwrapWeightedRoundRobinSelector(selector) != nil && authWeight(auth) <= 0 {
			continue
		}
		if !m.authSupportsRouteModel(registryRef, auth, routeModel) {
			continue
		}
		checkModel := routeModel
		if resolved := strings.TrimSpace(m.selectionModelForAuth(auth, routeModel)); resolved != "" {
			checkModel = resolved
		}
		blocked, _, _ := isAuthBlockedForModelWithOptions(ctx, auth, checkModel, now, false)
		if blocked {
			continue
		}
		return true
	}
	return false
}

func (m *Manager) claudeConcurrentRenewalMadePreferredSelectable(ctx context.Context, routeModel string, pickOpts cliproxyexecutor.Options, tried map[string]struct{}, expiredBeforeIDs, recoveryIDs []string) bool {
	if m == nil || len(recoveryIDs) == 0 {
		return false
	}
	highestRecovery, ok := m.GetByID(recoveryIDs[0])
	if !ok || highestRecovery == nil {
		return false
	}
	recoveryPriority := authPriority(highestRecovery)
	stillExpired := make(map[string]struct{}, len(recoveryIDs))
	for _, id := range recoveryIDs {
		stillExpired[id] = struct{}{}
	}
	now := time.Now()
	pinned := pinnedAuthIDFromMetadata(pickOpts.Metadata)
	eligibility := authSelectionEligibilityForRequest(ctx, pickOpts)
	registryRef := registry.GetGlobalRegistry()
	selector := m.Selector()
	for _, id := range expiredBeforeIDs {
		if _, remainsExpired := stillExpired[id]; remainsExpired {
			continue
		}
		auth, ok := m.GetByID(id)
		if !ok || auth == nil || !auth.HasValidAccessToken(now) {
			continue
		}
		if authPriority(auth) <= recoveryPriority {
			continue
		}
		if _, skipped := tried[id]; skipped {
			continue
		}
		if pinned != "" && auth.ID != pinned {
			continue
		}
		if auth.Disabled || auth.Status == StatusDisabled {
			continue
		}
		if !eligibility.allows(auth, routeModel) {
			continue
		}
		if UnwrapWeightedRoundRobinSelector(selector) != nil && authWeight(auth) <= 0 {
			continue
		}
		if !m.authSupportsRouteModel(registryRef, auth, routeModel) {
			continue
		}
		checkModel := routeModel
		if resolved := strings.TrimSpace(m.selectionModelForAuth(auth, routeModel)); resolved != "" {
			checkModel = resolved
		}
		blocked, _, _ := isAuthBlockedForModelWithOptions(ctx, auth, checkModel, now, false)
		if blocked {
			continue
		}
		return true
	}
	return false
}

func (m *Manager) claudeConcurrentRenewalMadeSelectableAbovePriority(ctx context.Context, routeModel string, pickOpts cliproxyexecutor.Options, tried map[string]struct{}, expiredBeforeIDs, stillExpiredIDs []string, nextPriority int) bool {
	if m == nil || len(expiredBeforeIDs) == 0 {
		return false
	}
	stillExpired := make(map[string]struct{}, len(stillExpiredIDs))
	for _, id := range stillExpiredIDs {
		stillExpired[id] = struct{}{}
	}
	now := time.Now()
	pinned := pinnedAuthIDFromMetadata(pickOpts.Metadata)
	eligibility := authSelectionEligibilityForRequest(ctx, pickOpts)
	registryRef := registry.GetGlobalRegistry()
	selector := m.Selector()
	for _, id := range expiredBeforeIDs {
		if _, remainsExpired := stillExpired[id]; remainsExpired {
			continue
		}
		auth, ok := m.GetByID(id)
		if !ok || auth == nil || !auth.HasValidAccessToken(now) {
			continue
		}
		if authPriority(auth) <= nextPriority {
			continue
		}
		if _, skipped := tried[id]; skipped {
			continue
		}
		if pinned != "" && auth.ID != pinned {
			continue
		}
		if auth.Disabled || auth.Status == StatusDisabled {
			continue
		}
		if !eligibility.allows(auth, routeModel) {
			continue
		}
		if UnwrapWeightedRoundRobinSelector(selector) != nil && authWeight(auth) <= 0 {
			continue
		}
		if !m.authSupportsRouteModel(registryRef, auth, routeModel) {
			continue
		}
		checkModel := routeModel
		if resolved := strings.TrimSpace(m.selectionModelForAuth(auth, routeModel)); resolved != "" {
			checkModel = resolved
		}
		blocked, _, _ := isAuthBlockedForModelWithOptions(ctx, auth, checkModel, now, false)
		if blocked {
			continue
		}
		return true
	}
	return false
}

func (m *Manager) claudeRecoveredAuthSelectable(ctx context.Context, auth *Auth, routeModel string, pickOpts cliproxyexecutor.Options, tried map[string]struct{}) bool {
	if m == nil || auth == nil || !auth.HasValidAccessToken(time.Now()) {
		return false
	}
	if _, skipped := tried[auth.ID]; skipped {
		return false
	}
	if pinned := pinnedAuthIDFromMetadata(pickOpts.Metadata); pinned != "" && auth.ID != pinned {
		return false
	}
	if auth.Disabled || auth.Status == StatusDisabled {
		return false
	}
	if !authSelectionEligibilityForRequest(ctx, pickOpts).allows(auth, routeModel) {
		return false
	}
	if UnwrapWeightedRoundRobinSelector(m.Selector()) != nil && authWeight(auth) <= 0 {
		return false
	}
	if !m.authSupportsRouteModel(registry.GetGlobalRegistry(), auth, routeModel) {
		return false
	}
	checkModel := routeModel
	if resolved := strings.TrimSpace(m.selectionModelForAuth(auth, routeModel)); resolved != "" {
		checkModel = resolved
	}
	blocked, _, _ := isAuthBlockedForModelForRequest(ctx, auth, checkModel, time.Now(), pickOpts.Headers)
	return !blocked
}

func (m *Manager) pickClaudeAfterRequestRefresh(ctx context.Context, providers []string, routeModel string, pickOpts cliproxyexecutor.Options, tried map[string]struct{}) (*Auth, ProviderExecutor, string, bool, error) {
	auth, executor, provider, errPick := m.pickNextMixed(ctx, providers, routeModel, pickOpts, tried)
	if errPick == nil {
		return auth, executor, provider, true, nil
	}
	if isSchedulerRejectError(errPick) || isPluginSchedulerCallError(errPick) || isSchedulerContextError(errPick) || isRequestStopError(errPick) || isRequestScopedError(errPick) || isRequestInvalidError(errPick) {
		return nil, nil, "", false, errPick
	}
	return nil, nil, "", false, nil
}

type pluginSchedulerCallError struct {
	error
}

func (e pluginSchedulerCallError) Unwrap() error {
	return e.error
}

func wrapPluginSchedulerCallError(err error) error {
	if err == nil {
		return nil
	}
	if isPluginSchedulerCallError(err) {
		return err
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return pluginSchedulerCallError{error: err}
}

func isPluginSchedulerCallError(err error) bool {
	if err == nil {
		return false
	}
	var callErr pluginSchedulerCallError
	return errors.As(err, &callErr)
}

func isSchedulerContextError(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func (m *Manager) refreshBoundExpiredClaudeAuthForRequest(ctx context.Context, providers []string, routeModel string, pickOpts cliproxyexecutor.Options, tried map[string]struct{}, allowPluginScheduler bool) (bool, error) {
	if m == nil || m.HomeEnabled() || ctx == nil || ctx.Err() != nil {
		return false, nil
	}
	if isCountTokensOperationMetadata(pickOpts.Metadata) {
		return false, nil
	}
	if !allowPluginScheduler && m.hasPluginScheduler() {
		return false, nil
	}
	affinity, ok := m.Selector().(*SessionAffinitySelector)
	if !ok || affinity == nil {
		return false, nil
	}
	boundID, okBound := affinity.boundAuthForRequest(providers, routeModel, pickOpts)
	if !okBound || strings.TrimSpace(boundID) == "" {
		return false, nil
	}
	if _, skipped := tried[boundID]; skipped {
		return false, nil
	}
	if pinned := pinnedAuthIDFromMetadata(pickOpts.Metadata); pinned != "" && pinned != boundID {
		return false, nil
	}
	current, ok := m.GetByID(boundID)
	if !ok || current == nil || !strings.EqualFold(strings.TrimSpace(current.Provider), "claude") {
		return false, nil
	}
	boundProvider := canonicalSchedulingProvider(executorKeyFromAuth(current))
	inProviderSet := false
	for _, provider := range providers {
		if canonicalSchedulingProvider(provider) == boundProvider {
			inProviderSet = true
			break
		}
	}
	if boundProvider == "" || !inProviderSet {
		return false, nil
	}
	if current.Disabled || current.Status == StatusDisabled {
		return false, nil
	}
	if hasUnauthorizedAuthFailure(current) || hasDisabledInvalidGrantFailure(current) {
		return false, nil
	}
	if current.HasValidAccessToken(time.Now()) || !authHasRefreshCredential(current) {
		return false, nil
	}
	eligibility := authSelectionEligibilityForRequest(ctx, pickOpts)
	if !eligibility.allows(current, routeModel) {
		return false, nil
	}
	selector := m.Selector()
	if UnwrapWeightedRoundRobinSelector(selector) != nil && authWeight(current) <= 0 {
		return false, nil
	}
	if !m.authSupportsRouteModel(registry.GetGlobalRegistry(), current, routeModel) {
		return false, nil
	}
	checkModel := routeModel
	if resolved := strings.TrimSpace(m.selectionModelForAuth(current, routeModel)); resolved != "" {
		checkModel = resolved
	}
	now := time.Now()
	if claudeRefreshBackoffActive(current, now) {
		return false, nil
	}
	blocked, _, _ := isAuthBlockedForModelWithOptions(ctx, current, checkModel, now, true)
	if blocked && !claudeRefreshUnavailabilityRecoverableForRequest(current, checkModel, now) {
		return false, nil
	}
	if _, errRefresh := m.refreshAuthForRequest(withExpiredAccessTokenRefresh(ctx), boundID, authAccessToken(current)); errRefresh != nil {
		if isRequestStopError(errRefresh) || isRequestScopedError(errRefresh) {
			return false, errRefresh
		}
		return false, nil
	}
	refreshed, okRefreshed := m.GetByID(boundID)
	return okRefreshed && refreshed != nil && refreshed.HasValidAccessToken(time.Now()), nil
}

func (m *Manager) claudeSessionRebindNeverBound(providers []string, routeModel string, pickOpts cliproxyexecutor.Options) bool {
	if m == nil {
		return false
	}
	if isCountTokensOperationMetadata(pickOpts.Metadata) {
		return false
	}
	affinity, ok := m.Selector().(*SessionAffinitySelector)
	if !ok || affinity == nil || !affinity.rebindNeverForModel(routeModel) {
		return false
	}
	_, okBound := affinity.boundAuthForRequest(providers, routeModel, pickOpts)
	return okBound
}

func claudePickFailureMayRetryAfterRefresh(err error) bool {
	if err == nil {
		return false
	}
	var authErr *Error
	if !errors.As(err, &authErr) || authErr == nil {
		return false
	}
	switch authErr.Code {
	case "auth_unavailable", "auth_not_found":
		return true
	default:
		return false
	}
}

func claudeRefreshFailureMarked(auth *Auth) bool {
	if auth == nil {
		return false
	}
	// Only transient expired-token failures are inbound-recoverable. Retryable
	// invalid_grant and other refresh errors keep their own scheduler backoff.
	return strings.TrimSpace(auth.StatusMessage) == "token expired"
}

func claudeAccessTokenExpired(auth *Auth, now time.Time) bool {
	exp, ok := auth.AccessTokenExpirationTime()
	return ok && !exp.IsZero() && !exp.After(now)
}

// claudeRefreshBackoffActive reports whether a previous Claude refresh failure
// or ineffective refresh is still inside its retry window. The deadline is
// independent of inference availability summaries and of NextRefreshAfter,
// which standby deferral and pending auto-refresh jobs rewrite.
func claudeRefreshBackoffActive(auth *Auth, now time.Time) bool {
	if auth == nil || !strings.EqualFold(strings.TrimSpace(auth.Provider), "claude") {
		return false
	}
	return !auth.refreshFailureRetryAfter.IsZero() && auth.refreshFailureRetryAfter.After(now)
}

// claudeRefreshFailureBackoffActive reports whether a previous transient refresh
// failure is still inside its retry window.
func claudeRefreshFailureBackoffActive(auth *Auth, now time.Time) bool {
	return claudeRefreshBackoffActive(auth, now)
}

// claudeInvalidGrantBackoffActive reports whether a retryable Claude invalid_grant
// is still inside its refresh backoff.
func claudeInvalidGrantBackoffActive(auth *Auth, now time.Time) bool {
	return claudeRefreshBackoffActive(auth, now)
}

// claudeRefreshUnavailabilityRecoverableForRequest reports whether a Claude
// credential is blocked only because a previous refresh failed after the access
// token expired. Independent cooldowns, quota, and model restrictions stay blocked.
func claudeRefreshUnavailabilityRecoverableForRequest(auth *Auth, model string, now time.Time) bool {
	if auth == nil || !strings.EqualFold(strings.TrimSpace(auth.Provider), "claude") {
		return false
	}
	if auth.Disabled || auth.Status == StatusDisabled {
		return false
	}
	if hasUnauthorizedAuthFailure(auth) || hasDisabledInvalidGrantFailure(auth) {
		return false
	}
	if auth.Quota.Exceeded {
		return false
	}
	if !auth.NextRetryAfter.IsZero() && auth.NextRetryAfter.After(now) {
		return false
	}
	if !auth.credentialRetryAfter.IsZero() && auth.credentialRetryAfter.After(now) {
		return false
	}
	if claudeRefreshBackoffActive(auth, now) {
		return false
	}
	if !auth.Unavailable || !claudeAccessTokenExpired(auth, now) {
		return false
	}
	if !claudeRefreshFailureMarked(auth) && strings.TrimSpace(auth.StatusMessage) != "invalid grant (retrying)" {
		return false
	}
	if model != "" && len(auth.ModelStates) > 0 {
		modelKey := canonicalModelLookupKey(model)
		for stateModel, state := range auth.ModelStates {
			if state == nil || modelStateLookupKey(auth, stateModel) != modelKey {
				continue
			}
			if state.Status == StatusDisabled {
				return false
			}
			blocked, _, _ := availabilityBlock(state.Unavailable, state.Quota.Exceeded, state.NextRetryAfter, state.Quota.NextRecoverAt, now)
			if blocked {
				return false
			}
		}
	}
	return true
}

func (m *Manager) executeMixedOnce(ctx context.Context, providers []string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, maxRetryCredentials int, retryRound int, defaultRequestRetry int) (cliproxyexecutor.Response, error) {
	if len(providers) == 0 {
		return cliproxyexecutor.Response{}, &Error{Code: "provider_not_found", Message: "no provider supplied"}
	}
	routeModel := authSelectionModelFromOptions(opts, req.Model)
	executionModel, restoreExecutionModel := executionModelForAuthSelection(opts, req.Model)
	opts = ensureRequestedModelMetadata(opts, routeModel)
	clearSchedulerSelectionID(opts.Metadata)
	baseMetadata := opts.Metadata
	homeMode := m.HomeEnabled()
	homeAuthCount := 1
	tried := make(map[string]struct{})
	// Exclude incompatible credentials before scheduling. An API key must not
	// consume a retry slot or receive a request containing a video.
	if codexvideo.File(ctx) != nil {
		if homeMode || len(providers) != 1 || providers[0] != "codex" {
			return cliproxyexecutor.Response{}, codexvideo.ErrUnsupported
		}
		m.mu.RLock()
		for id, candidate := range m.auths {
			if candidate.Provider == "codex" && !SupportsCodexVideo(ctx, candidate, opts.Headers) {
				tried[id] = struct{}{}
			}
		}
		m.mu.RUnlock()
	}
	for authID := range requestRefusedAuthsFromContext(ctx) {
		tried[authID] = struct{}{}
	}
	for authID := range requestRetryRefusedAuthsFromContext(ctx) {
		tried[authID] = struct{}{}
	}
	if !homeMode {
		for authID := range m.requestRetryRoundExclusions(retryRound, defaultRequestRetry) {
			tried[authID] = struct{}{}
		}
	}
	attempted := make(map[string]struct{})
	lastAttemptedAuthID := ""
	var lastErr error
	var upstreamErr error
	for {
		if maxRetryCredentials > 0 && len(attempted) >= maxRetryCredentials {
			if lastErr != nil {
				return cliproxyexecutor.Response{}, preferredExecutionAttemptError(lastErr, upstreamErr)
			}
			return cliproxyexecutor.Response{}, &Error{Code: "auth_not_found", Message: "no auth available"}
		}
		opts.Metadata = cloneRequestMetadata(baseMetadata)
		keepalivePayload := opts.OriginalRequest
		if len(keepalivePayload) == 0 {
			keepalivePayload = req.Payload
		}
		isAntigravityKeepalive := mayRouteAntigravityKeepalive(providers) && cliproxysession.IsAntigravityPromptCacheKeepalivePayload(keepalivePayload)
		setAntigravityKeepaliveMetadata(&opts, isAntigravityKeepalive)
		setCountTokensOperationMetadata(&opts, false)
		if !homeMode && lastAttemptedAuthID != "" {
			// Preserve the mid-round selected_auth_id signal for scheduler plugins (#7434)
			// as a one-shot signal after an executed failure without carrying over
			// affinity/LCP, selection_id, or index keys from prior attempts.
			opts.Metadata[cliproxyexecutor.SelectedAuthMetadataKey] = lastAttemptedAuthID
			lastAttemptedAuthID = ""
		}
		pickOpts := opts
		if len(pickOpts.OriginalRequest) == 0 && isAntigravityKeepalive {
			pickOpts.OriginalRequest = req.Payload
		}
		if homeMode {
			pickOpts = withHomeRetryRound(pickOpts, retryRound)
			pickOpts = withHomeAuthCount(pickOpts, homeAuthCount)
			pickOpts = withHomeExcludedAuthIDs(pickOpts, tried)
		}
		auth, executor, provider, errPick := m.pickNextMixedWithLazyDiscovery(ctx, providers, routeModel, pickOpts, tried)
		if errPick == nil {
			updateInFlightScopeProvider(ctx, provider)
		}
		if errPick != nil {
			if shouldReturnLastErrorOnPickFailure(homeMode, lastErr, errPick) {
				return cliproxyexecutor.Response{}, roundPickFailureError(lastErr, upstreamErr, errPick)
			}
			return cliproxyexecutor.Response{}, errPick
		}

		keepaliveForProvider := isAntigravityKeepalive && canonicalSchedulingProvider(provider) == "antigravity"
		setAntigravityKeepaliveMetadata(&opts, keepaliveForProvider)
		if homeMode {
			setAntigravityKeepaliveMetadata(&pickOpts, keepaliveForProvider)
		}
		entry := logEntryWithRequestID(ctx)
		debugLogAuthSelection(entry, auth, provider, routeModel)
		tried[auth.ID] = struct{}{}
		execCtx := ctx
		execCtx = m.WithAuthTransport(execCtx, auth)
		execCtx = m.withAntigravityModelState(execCtx, auth)
		execCtx = contextWithRequestedModelAlias(execCtx, pickOpts, routeModel)
		execCtx = coreusage.WithSelectionID(execCtx, selectionIDFromOptions(pickOpts))
		execCtx = m.newUpstreamAttemptContext(execCtx)

		models, pooled, aliasResult, routing := m.preparedExecutionModelsWithAliasForRequest(execCtx, auth, routeModel, pickOpts.Headers)
		if len(models) == 0 {
			continue
		}
		if isCrossAccountFailoverAttempt(pickOpts.Metadata, attempted, requestRefusedAuthsFromContext(ctx), requestAttemptedAuthsFromContext(ctx), auth.ID) {
			opts.Metadata = setCrossAccountFailoverMetadata(opts.Metadata)
		}
		attempted[auth.ID] = struct{}{}
		recordRequestAttemptedAuth(ctx, auth.ID)
		if authID := strings.TrimSpace(auth.ID); authID != "" {
			lastAttemptedAuthID = authID
		}
		publishSelectedAuthMetadata(opts.Metadata, auth)
		if homeMode {
			syncPublishedSelectedAuthMetadata(pickOpts.Metadata, opts.Metadata)
		}
		prepareSeq := m.nextExecutionSeq()
		preparedAuth, errPrepare := m.prepareRequestAuth(execCtx, executor, auth)
		if errPrepare != nil {
			if preparedAuth != nil {
				auth = preparedAuth
			}
			errPrepare = markUpstreamExecutionAttemptFromContext(execCtx, errPrepare)
			errPrepare = markAttemptProvider(errPrepare, provider)
			if errCtx := execCtx.Err(); errCtx != nil {
				return cliproxyexecutor.Response{}, errCtx
			}
			if isAntigravityCredentialReplayError(errPrepare) {
				if lastErr != nil || upstreamErr != nil {
					return cliproxyexecutor.Response{}, preferredExecutionAttemptError(lastErr, upstreamErr)
				}
				return cliproxyexecutor.Response{}, errPrepare
			}
			if errCancel := claudeOAuthRequestCancellation(execCtx, auth, errPrepare); errCancel != nil {
				return cliproxyexecutor.Response{}, errCancel
			}
			stateModel := m.selectionModelKeyForAuth(auth, routeModel)
			if stateModel == "" {
				stateModel = canonicalModelKey(routeModel)
			}
			result := Result{AuthID: auth.ID, AccountID: auth.ConfiguredAccountID(), accountIDCaptured: true, Provider: provider, Model: stateModel, RouteModel: routeModel, Success: false, Error: resultErrorFromError(errPrepare), Options: pickOpts, AccessToken: authAccessTokenForRequest(execCtx, auth, pickOpts.Headers), RefreshToken: authRefreshToken(auth), CredentialVersion: auth.CredentialVersion, RegistrationEpoch: auth.RegistrationEpoch, ExecutionSeq: prepareSeq}
			if ra := retryAfterFromError(errPrepare); ra != nil {
				result.RetryAfter = ra
			}
			if isCredentialScopedError(errPrepare) {
				result.CredentialScope = true
			}
			action, okAction := matchRequestScopedErrorAction(auth, errPrepare, m.requestScopedErrorConfig(execCtx))
			applyRequestScopedActionToResult(errPrepare, action, okAction, &result)
			m.MarkResult(execCtx, result)
			errPrepare = annotateTrustedRetryAfterByHint(errPrepare)
			if shouldWrapRequestScopedContinueError(provider, errPrepare, action, okAction) {
				errPrepare = wrapRequestScopedContinueError(errPrepare)
			}
			syncPreferredUpstreamError(&upstreamErr, errPrepare)
			if isRequestStopError(errPrepare) {
				return cliproxyexecutor.Response{}, errPrepare
			}
			if isAntigravityTerminalPolicyStopError(provider, errPrepare) {
				return cliproxyexecutor.Response{}, wrapRequestStopError(errPrepare)
			}
			if isRequestScopedStop(action, okAction) {
				return cliproxyexecutor.Response{}, wrapRequestStopError(errPrepare)
			}
			if isTerminalRequestStopErrorForProvider(provider, errPrepare) || (!okAction && !isCredentialScopedError(errPrepare) && isRequestInvalidError(errPrepare)) {
				return cliproxyexecutor.Response{}, errPrepare
			}
			lastErr = keepPreferredCandidateError(lastErr, errPrepare)
			continue
		}
		if preparedAuth != nil {
			auth = preparedAuth
		}
		executor = executorForAuth(executor, auth)
		var authErr error
		didRefreshOnUnauthorized := false
		for _, upstreamModel := range models {
			execCtx = m.newUpstreamAttemptContext(execCtx)
			resultModel := m.stateModelForExecution(auth, routeModel, upstreamModel, pooled)
			execReq := req
			execReq.Model = upstreamModel
			if restoreExecutionModel {
				execReq.Model = executionModel
			}
			execOpts := opts
			if pickOpts.Metadata != nil {
				if canonicalID, ok := pickOpts.Metadata[cliproxyexecutor.CanonicalSessionIDMetadataKey]; ok {
					meta := make(map[string]any, len(execOpts.Metadata)+2)
					for k, v := range execOpts.Metadata {
						meta[k] = v
					}
					meta[cliproxyexecutor.CanonicalSessionIDMetadataKey] = canonicalID
					if parentID, okParent := pickOpts.Metadata[cliproxyexecutor.ParentSessionIDMetadataKey]; okParent && parentID != canonicalID {
						meta[cliproxyexecutor.ParentSessionIDMetadataKey] = parentID
					} else {
						delete(meta, cliproxyexecutor.ParentSessionIDMetadataKey)
					}
					execOpts.Metadata = meta
				}
			}
			payload := execOpts.OriginalRequest
			if len(payload) == 0 {
				payload = execReq.Payload
			}
			execOpts.Metadata = ensureCanonicalSessionMetadata(execOpts.Metadata, execOpts.Headers, payload)
			var errIntercept error
			execReq, execOpts, errIntercept = prepareRequestAfterAuth(execCtx, executor, auth, provider, execReq, execOpts, requestedModelAliasFromOptions(execOpts, routeModel))
			var routeErr *requestRouteError
			if errIntercept != nil && !errors.As(errIntercept, &routeErr) {
				if isCredentialTerminatedError(errIntercept) {
					recordRequestRefusedAuth(ctx, auth.ID)
					authErr = errIntercept
					break
				}
				return cliproxyexecutor.Response{}, errIntercept
			}
			execReq = attachResolvedExecutionModelInfo(routing, execReq, auth, routeModel, upstreamModel, restoreExecutionModel)
			var activeAuth atomic.Pointer[Auth]
			activeAuth.Store(auth)
			syncActiveAuth := func() {
				if currentAuth := activeAuth.Load(); currentAuth != nil && currentAuth != auth {
					auth = currentAuth
				}
			}
			refreshExecCtx := func(base context.Context) context.Context {
				return m.withExecutionAuthRefresh(base, executionAuthRefreshOptions{
					onAuthUpdated: func(updated *Auth) {
						if updated != nil {
							activeAuth.Store(updated.Clone())
						}
					},
				})
			}
			execCtx = refreshExecCtx(withUpstreamAttemptProvider(syncMetadataSessionToContext(execCtx, execOpts.Metadata), provider))
			executionSeq := m.nextExecutionSeq()
			startExec := time.Now()
			attemptStart := startExec
			var preRefreshExecErr error
			var resp cliproxyexecutor.Response
			errExec := errIntercept
			if errExec == nil {
				resp, errExec = executor.Execute(execCtx, auth, execReq, execOpts)
			}
			syncActiveAuth()
			errExec = markUpstreamExecutionAttemptFromContext(execCtx, errExec)
			if errIntercept == nil && !executorReportsAntigravityBusinessAttempt(executor) && (errExec == nil || hasUpstreamExecutionAttempt(errExec)) {
				recordRequestExecutedAuth(ctx, auth.ID)
			}
			errExec = markAttemptProvider(errExec, provider)
			durationExec := time.Since(startExec)
			if errExec != nil {
				if errCtx := execCtx.Err(); errCtx != nil {
					m.recordCanceledUpstreamCooldown(execCtx, auth, provider, resultModel, routeModel, execOpts, errExec, false, executionSeq)
					return cliproxyexecutor.Response{}, errCtx
				}
				refreshCtx := newUpstreamAttemptContext(execCtx)
				if refreshed, okRefresh, errRefresh := m.refreshAfterUnauthorizedForRequest(refreshCtx, auth, errExec, didRefreshOnUnauthorized || errIntercept != nil, execOpts.Headers); errRefresh != nil {
					return cliproxyexecutor.Response{}, errRefresh
				} else if okRefresh {
					preRefreshExecErr = errExec
					auth = refreshed
					activeAuth.Store(auth)
					publishSelectedAuthMetadata(execOpts.Metadata, auth)
					didRefreshOnUnauthorized = true
					execCtx = refreshExecCtx(withUpstreamAttemptProvider(m.newUpstreamAttemptContext(execCtx), provider))
					execCtx = syncMetadataSessionToContext(execCtx, execOpts.Metadata)
					executionSeq = m.nextExecutionSeq()
					startRetry := time.Now()
					attemptStart = startRetry
					resp, errExec = executor.Execute(execCtx, auth, execReq, execOpts)
					syncActiveAuth()
					errExec = markUpstreamExecutionAttemptFromContext(execCtx, errExec)
					if !executorReportsAntigravityBusinessAttempt(executor) && (errExec == nil || hasUpstreamExecutionAttempt(errExec)) {
						recordRequestExecutedAuth(ctx, auth.ID)
					}
					errExec = markAttemptProvider(errExec, provider)
					durationRetry := time.Since(startRetry)
					if errExec != nil {
						warnLogUpstreamFailure(execCtx, entry, provider, upstreamModel, auth, durationRetry, errExec)
						if errCtx := execCtx.Err(); errCtx != nil {
							m.recordCanceledUpstreamCooldown(execCtx, auth, provider, resultModel, routeModel, execOpts, errExec, false, executionSeq)
							return cliproxyexecutor.Response{}, errCtx
						}
					}
				} else {
					warnLogUpstreamFailure(execCtx, entry, provider, upstreamModel, auth, durationExec, errExec)
				}
			}
			if errCancel := claudeOAuthRequestCancellation(execCtx, auth, errExec); errCancel != nil {
				return cliproxyexecutor.Response{}, errCancel
			}
			result := Result{AuthID: auth.ID, AccountID: auth.ConfiguredAccountID(), accountIDCaptured: true, Provider: provider, Model: resultModel, RouteModel: routeModel, Success: errExec == nil, CompletedResponse: errExec == nil && !resp.Incomplete && isCompletedExecutionPayload(resp.Payload), Options: execOpts, startedAt: attemptStart, AccessToken: authAccessTokenForRequest(execCtx, auth, execOpts.Headers), RefreshToken: authRefreshToken(auth), CredentialVersion: auth.CredentialVersion, RegistrationEpoch: auth.RegistrationEpoch, ExecutionSeq: executionSeq}
			if errExec != nil {
				recordAntigravityAttemptedModelFromAttempt(ctx, execCtx, provider, auth.ID, resultModel, errExec)
				result.Error = resultErrorFromError(errExec)
				if ra := retryAfterFromError(errExec); ra != nil {
					result.RetryAfter = ra
				}
				if isCredentialScopedError(errExec) {
					result.CredentialScope = true
				}
				if statusCodeFromError(errExec) == http.StatusPaymentRequired && auth != nil {
					recordRequestRefusedAuth(ctx, auth.ID)
				} else if auth != nil && isAntigravityRetryDelayCeilingExceeded(provider, result.RetryAfter) {
					recordRequestRetryRefusedAuth(ctx, auth.ID)
				}
				if auth != nil && isAntigravityProvider(provider) && isAntigravityCreditsEligibleAttemptError(errExec) &&
					requestAttemptedAuthsFromContext(ctx).hasExecuted(auth.ID) {
					recordRequestCreditsEligibleAuth(ctx, auth.ID)
				}
				action, okAction := matchRequestScopedErrorAction(auth, errExec, m.requestScopedErrorConfig(execCtx))
				applyRequestScopedActionToResult(errExec, action, okAction, &result)
				if shouldWrapRequestScopedContinueError(provider, errExec, action, okAction) {
					errExec = wrapRequestScopedContinueError(errExec)
				}
				if isResponsesCompactAvailabilityNeutralError(execOpts, errExec, result.Error) {
					m.recordAvailabilityNeutralResult(execCtx, result)
				} else {
					m.MarkResult(execCtx, result)
					errExec = annotateTrustedRetryAfterByHint(errExec)
				}
				if hasUpstreamExecutionAttempt(errExec) {
					syncPreferredUpstreamError(&upstreamErr, errExec)
				} else if preRefreshExecErr != nil {
					syncPreferredUpstreamError(&upstreamErr, preRefreshExecErr)
				}
				if isRequestStopError(errExec) {
					return cliproxyexecutor.Response{}, errExec
				}
				if isAntigravityTerminalPolicyStopError(provider, errExec) {
					return cliproxyexecutor.Response{}, wrapRequestStopError(errExec)
				}
				if okAction {
					if isRequestScopedStop(action, okAction) {
						return cliproxyexecutor.Response{}, wrapRequestStopError(errExec)
					}
					authErr = errExec
					if result.CredentialScope || isAntigravityRetryDelayCeilingExceeded(provider, result.RetryAfter) {
						break
					}
					continue
				}
				if isTerminalRequestStopErrorForProvider(provider, errExec) || isResponsesCompactRequestFaultError(execOpts, errExec) || (!isCredentialScopedError(errExec) && isRequestInvalidError(errExec)) {
					return cliproxyexecutor.Response{}, errExec
				}
				authErr = errExec
				if result.CredentialScope || isImageGenerationDisabledError(errExec) || isAntigravityRetryDelayCeilingExceeded(provider, result.RetryAfter) {
					break
				}
				continue
			}
			m.MarkResult(execCtx, result)
			attemptAliasResult := resolveAttemptAliasResult(routing, auth, routeModel, upstreamModel, aliasResult)
			rewriteForceMappedResponse(&resp, attemptAliasResult)
			return resp, nil
		}
		if authErr != nil {
			if isCredentialTerminatedError(authErr) {
				lastErr = authErr
				if homeMode {
					homeAuthCount++
				}
				continue
			}
			action, okAction := matchRequestScopedErrorAction(auth, authErr, m.requestScopedErrorConfig(execCtx))
			if okAction {
				if isRequestScopedStop(action, okAction) {
					return cliproxyexecutor.Response{}, wrapRequestStopError(authErr)
				}
				lastErr = keepPreferredCandidateError(lastErr, authErr)
				if homeMode {
					homeAuthCount++
				}
				continue
			}
			if isTerminalRequestStopErrorForProvider(provider, authErr) || isResponsesCompactRequestFaultError(opts, authErr) || (!isCredentialScopedError(authErr) && isRequestInvalidError(authErr)) {
				return cliproxyexecutor.Response{}, authErr
			}
			lastErr = keepPreferredCandidateError(lastErr, authErr)
			if homeMode {
				homeAuthCount++
			}
			continue
		}
	}
}

func (m *Manager) executeCountMixedOnce(ctx context.Context, providers []string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, maxRetryCredentials int, retryRound int, defaultRequestRetry int) (cliproxyexecutor.Response, error) {
	if len(providers) == 0 {
		return cliproxyexecutor.Response{}, &Error{Code: "provider_not_found", Message: "no provider supplied"}
	}
	routeModel := authSelectionModelFromOptions(opts, req.Model)
	executionModel, restoreExecutionModel := executionModelForAuthSelection(opts, req.Model)
	opts = ensureRequestedModelMetadata(opts, routeModel)
	clearSchedulerSelectionID(opts.Metadata)
	baseMetadata := opts.Metadata
	homeMode := m.HomeEnabled()
	homeAuthCount := 1
	tried := make(map[string]struct{})
	for authID := range requestRefusedAuthsFromContext(ctx) {
		tried[authID] = struct{}{}
	}
	for authID := range requestRetryRefusedAuthsFromContext(ctx) {
		tried[authID] = struct{}{}
	}
	if !homeMode {
		for authID := range m.requestRetryRoundExclusions(retryRound, defaultRequestRetry) {
			tried[authID] = struct{}{}
		}
	}
	attempted := make(map[string]struct{})
	lastAttemptedAuthID := ""
	var lastErr error
	var upstreamErr error
	for {
		if maxRetryCredentials > 0 && len(attempted) >= maxRetryCredentials {
			if lastErr != nil {
				return cliproxyexecutor.Response{}, preferredExecutionAttemptError(lastErr, upstreamErr)
			}
			return cliproxyexecutor.Response{}, &Error{Code: "auth_not_found", Message: "no auth available"}
		}
		opts.Metadata = cloneRequestMetadata(baseMetadata)
		setAntigravityKeepaliveMetadata(&opts, false)
		setCountTokensOperationMetadata(&opts, true)
		if !homeMode && lastAttemptedAuthID != "" {
			// Preserve the mid-round selected_auth_id signal for scheduler plugins (#7434)
			// as a one-shot signal after an executed failure without carrying over
			// affinity/LCP, selection_id, or index keys from prior attempts.
			opts.Metadata[cliproxyexecutor.SelectedAuthMetadataKey] = lastAttemptedAuthID
			lastAttemptedAuthID = ""
		}
		pickOpts := opts
		if len(pickOpts.OriginalRequest) == 0 && cliproxysession.IsAntigravityPromptCacheKeepalivePayload(req.Payload) {
			pickOpts.OriginalRequest = req.Payload
		}
		if homeMode {
			pickOpts = withHomeRetryRound(pickOpts, retryRound)
			pickOpts = withHomeAuthCount(pickOpts, homeAuthCount)
			pickOpts = withHomeExcludedAuthIDs(pickOpts, tried)
		}
		auth, executor, provider, errPick := m.pickNextMixedWithLazyDiscovery(ctx, providers, routeModel, pickOpts, tried)
		if errPick == nil {
			updateInFlightScopeProvider(ctx, provider)
		}
		if errPick != nil {
			if shouldReturnLastErrorOnPickFailure(homeMode, lastErr, errPick) {
				return cliproxyexecutor.Response{}, roundPickFailureError(lastErr, upstreamErr, errPick)
			}
			return cliproxyexecutor.Response{}, errPick
		}

		entry := logEntryWithRequestID(ctx)
		debugLogAuthSelection(entry, auth, provider, routeModel)
		tried[auth.ID] = struct{}{}
		execCtx := ctx
		execCtx = m.WithAuthTransport(execCtx, auth)
		execCtx = m.withAntigravityModelState(execCtx, auth)
		execCtx = contextWithRequestedModelAlias(execCtx, pickOpts, routeModel)
		execCtx = coreusage.WithSelectionID(execCtx, selectionIDFromOptions(pickOpts))
		execCtx = m.newUpstreamAttemptContext(execCtx)

		models, pooled, aliasResult, routing := m.preparedExecutionModelsWithAliasForRequest(execCtx, auth, routeModel, pickOpts.Headers)
		if len(models) == 0 {
			continue
		}
		if isCrossAccountFailoverAttempt(pickOpts.Metadata, attempted, requestRefusedAuthsFromContext(ctx), requestAttemptedAuthsFromContext(ctx), auth.ID) {
			opts.Metadata = setCrossAccountFailoverMetadata(opts.Metadata)
		}
		attempted[auth.ID] = struct{}{}
		recordRequestAttemptedAuth(ctx, auth.ID)
		if authID := strings.TrimSpace(auth.ID); authID != "" {
			lastAttemptedAuthID = authID
		}
		publishSelectedAuthMetadata(opts.Metadata, auth)
		if homeMode {
			syncPublishedSelectedAuthMetadata(pickOpts.Metadata, opts.Metadata)
		}
		prepareSeq := m.nextExecutionSeq()
		preparedAuth, errPrepare := m.prepareRequestAuth(execCtx, executor, auth)
		if errPrepare != nil {
			if preparedAuth != nil {
				auth = preparedAuth
			}
			errPrepare = markUpstreamExecutionAttemptFromContext(execCtx, errPrepare)
			if errCtx := execCtx.Err(); errCtx != nil {
				return cliproxyexecutor.Response{}, errCtx
			}
			if isAntigravityCredentialReplayError(errPrepare) {
				if lastErr != nil || upstreamErr != nil {
					return cliproxyexecutor.Response{}, preferredExecutionAttemptError(lastErr, upstreamErr)
				}
				return cliproxyexecutor.Response{}, errPrepare
			}
			if errCancel := claudeOAuthRequestCancellation(execCtx, auth, errPrepare); errCancel != nil {
				return cliproxyexecutor.Response{}, errCancel
			}
			stateModel := m.selectionModelKeyForAuth(auth, routeModel)
			if stateModel == "" {
				stateModel = canonicalModelKey(routeModel)
			}
			result := Result{AuthID: auth.ID, AccountID: auth.ConfiguredAccountID(), accountIDCaptured: true, Provider: provider, Model: stateModel, RouteModel: routeModel, Success: false, Error: resultErrorFromError(errPrepare), Options: pickOpts, SkipQuotaObservation: true, AccessToken: authAccessTokenForRequest(execCtx, auth, pickOpts.Headers), RefreshToken: authRefreshToken(auth), CredentialVersion: auth.CredentialVersion, RegistrationEpoch: auth.RegistrationEpoch, ExecutionSeq: prepareSeq}
			if ra := retryAfterFromError(errPrepare); ra != nil {
				result.RetryAfter = ra
			}
			if isCredentialScopedError(errPrepare) {
				result.CredentialScope = true
			}
			action, okAction := matchRequestScopedErrorAction(auth, errPrepare, m.requestScopedErrorConfig(execCtx))
			applyRequestScopedActionToResult(errPrepare, action, okAction, &result)
			m.MarkResult(execCtx, result)
			errPrepare = annotateTrustedRetryAfterByHint(errPrepare)
			if shouldWrapRequestScopedContinueError(provider, errPrepare, action, okAction) {
				errPrepare = wrapRequestScopedContinueError(errPrepare)
			}
			syncPreferredUpstreamError(&upstreamErr, errPrepare)
			if isRequestStopError(errPrepare) {
				return cliproxyexecutor.Response{}, errPrepare
			}
			if isAntigravityTerminalPolicyStopError(provider, errPrepare) {
				return cliproxyexecutor.Response{}, wrapRequestStopError(errPrepare)
			}
			if isRequestScopedStop(action, okAction) {
				return cliproxyexecutor.Response{}, wrapRequestStopError(errPrepare)
			}
			if isTerminalRequestStopErrorForProvider(provider, errPrepare) || (!okAction && !isCredentialScopedError(errPrepare) && isRequestInvalidError(errPrepare)) {
				return cliproxyexecutor.Response{}, errPrepare
			}
			lastErr = keepPreferredCandidateError(lastErr, errPrepare)
			continue
		}
		if preparedAuth != nil {
			auth = preparedAuth
		}
		executor = executorForAuth(executor, auth)
		var authErr error
		didRefreshOnUnauthorized := false
		for _, upstreamModel := range models {
			execCtx = m.newUpstreamAttemptContext(execCtx)
			resultModel := m.stateModelForExecution(auth, routeModel, upstreamModel, pooled)
			execReq := req
			execReq.Model = upstreamModel
			if restoreExecutionModel {
				execReq.Model = executionModel
			}
			execOpts := opts
			if pickOpts.Metadata != nil {
				if canonicalID, ok := pickOpts.Metadata[cliproxyexecutor.CanonicalSessionIDMetadataKey]; ok {
					meta := make(map[string]any, len(execOpts.Metadata)+2)
					for k, v := range execOpts.Metadata {
						meta[k] = v
					}
					meta[cliproxyexecutor.CanonicalSessionIDMetadataKey] = canonicalID
					if parentID, okParent := pickOpts.Metadata[cliproxyexecutor.ParentSessionIDMetadataKey]; okParent && parentID != canonicalID {
						meta[cliproxyexecutor.ParentSessionIDMetadataKey] = parentID
					} else {
						delete(meta, cliproxyexecutor.ParentSessionIDMetadataKey)
					}
					execOpts.Metadata = meta
				}
			}
			payload := execOpts.OriginalRequest
			if len(payload) == 0 {
				payload = execReq.Payload
			}
			execOpts.Metadata = ensureCanonicalSessionMetadata(execOpts.Metadata, execOpts.Headers, payload)
			var errIntercept error
			execReq, execOpts, errIntercept = prepareRequestAfterAuth(execCtx, executor, auth, provider, execReq, execOpts, requestedModelAliasFromOptions(execOpts, routeModel))
			var routeErr *requestRouteError
			if errIntercept != nil && !errors.As(errIntercept, &routeErr) {
				if isCredentialTerminatedError(errIntercept) {
					recordRequestRefusedAuth(ctx, auth.ID)
					authErr = errIntercept
					break
				}
				return cliproxyexecutor.Response{}, errIntercept
			}
			execReq = attachResolvedExecutionModelInfo(routing, execReq, auth, routeModel, upstreamModel, restoreExecutionModel)
			var activeAuth atomic.Pointer[Auth]
			activeAuth.Store(auth)
			syncActiveAuth := func() {
				if currentAuth := activeAuth.Load(); currentAuth != nil && currentAuth != auth {
					auth = currentAuth
				}
			}
			refreshExecCtx := func(base context.Context) context.Context {
				return m.withExecutionAuthRefresh(base, executionAuthRefreshOptions{
					onAuthUpdated: func(updated *Auth) {
						if updated != nil {
							activeAuth.Store(updated.Clone())
						}
					},
				})
			}
			execCtx = refreshExecCtx(syncMetadataSessionToContext(execCtx, execOpts.Metadata))
			executionSeq := m.nextExecutionSeq()
			startExec := time.Now()
			attemptStart := startExec
			var preRefreshExecErr error
			var resp cliproxyexecutor.Response
			errExec := errIntercept
			if errExec == nil {
				resp, errExec = executor.CountTokens(execCtx, auth, execReq, execOpts)
			}
			syncActiveAuth()
			errExec = markUpstreamExecutionAttemptFromContext(execCtx, errExec)
			if errIntercept == nil && !executorReportsAntigravityBusinessAttempt(executor) && (errExec == nil || hasUpstreamExecutionAttempt(errExec)) {
				recordRequestExecutedAuth(ctx, auth.ID)
			}
			durationExec := time.Since(startExec)
			if errExec != nil {
				if errCtx := execCtx.Err(); errCtx != nil {
					m.recordCanceledUpstreamCooldown(execCtx, auth, provider, resultModel, routeModel, execOpts, errExec, false, executionSeq)
					return cliproxyexecutor.Response{}, errCtx
				}
				refreshCtx := newUpstreamAttemptContext(execCtx)
				if refreshed, okRefresh, errRefresh := m.refreshAfterUnauthorizedForRequest(refreshCtx, auth, errExec, didRefreshOnUnauthorized || errIntercept != nil, execOpts.Headers); errRefresh != nil {
					return cliproxyexecutor.Response{}, errRefresh
				} else if okRefresh {
					preRefreshExecErr = errExec
					auth = refreshed
					activeAuth.Store(auth)
					publishSelectedAuthMetadata(execOpts.Metadata, auth)
					didRefreshOnUnauthorized = true
					execCtx = refreshExecCtx(m.newUpstreamAttemptContext(execCtx))
					execCtx = syncMetadataSessionToContext(execCtx, execOpts.Metadata)
					executionSeq = m.nextExecutionSeq()
					startRetry := time.Now()
					attemptStart = startRetry
					resp, errExec = executor.CountTokens(execCtx, auth, execReq, execOpts)
					syncActiveAuth()
					errExec = markUpstreamExecutionAttemptFromContext(execCtx, errExec)
					if !executorReportsAntigravityBusinessAttempt(executor) && (errExec == nil || hasUpstreamExecutionAttempt(errExec)) {
						recordRequestExecutedAuth(ctx, auth.ID)
					}
					durationRetry := time.Since(startRetry)
					if errExec != nil {
						warnLogUpstreamFailure(execCtx, entry, provider, upstreamModel, auth, durationRetry, errExec)
						if errCtx := execCtx.Err(); errCtx != nil {
							m.recordCanceledUpstreamCooldown(execCtx, auth, provider, resultModel, routeModel, execOpts, errExec, false, executionSeq)
							return cliproxyexecutor.Response{}, errCtx
						}
					}
				} else {
					warnLogUpstreamFailure(execCtx, entry, provider, upstreamModel, auth, durationExec, errExec)
				}
			}
			if errCancel := claudeOAuthRequestCancellation(execCtx, auth, errExec); errCancel != nil {
				return cliproxyexecutor.Response{}, errCancel
			}
			result := Result{AuthID: auth.ID, AccountID: auth.ConfiguredAccountID(), accountIDCaptured: true, Provider: provider, Model: resultModel, RouteModel: routeModel, Success: errExec == nil, Options: execOpts, SkipQuotaObservation: true, startedAt: attemptStart, AccessToken: authAccessTokenForRequest(execCtx, auth, execOpts.Headers), RefreshToken: authRefreshToken(auth), CredentialVersion: auth.CredentialVersion, RegistrationEpoch: auth.RegistrationEpoch, ExecutionSeq: executionSeq}
			if errExec != nil {
				recordAntigravityAttemptedModelFromAttempt(ctx, execCtx, provider, auth.ID, resultModel, errExec)
				result.Error = resultErrorFromError(errExec)
				if ra := retryAfterFromError(errExec); ra != nil {
					result.RetryAfter = ra
				}
				if statusCodeFromError(errExec) == http.StatusPaymentRequired && auth != nil {
					recordRequestRefusedAuth(ctx, auth.ID)
				} else if auth != nil && isAntigravityRetryDelayCeilingExceeded(provider, result.RetryAfter) {
					recordRequestRetryRefusedAuth(ctx, auth.ID)
				}
				action, okAction := matchRequestScopedErrorAction(auth, errExec, m.requestScopedErrorConfig(execCtx))
				applyRequestScopedActionToResult(errExec, action, okAction, &result)
				// Some Anthropic-compatible upstreams and plugin executors do not
				// implement count_tokens and return a generic endpoint 404 or an
				// explicit 501 / unsupported-capability error. Record the failure
				// for hooks and metrics without suspending a model that remains
				// usable through the messages endpoint.
				if shouldWrapRequestScopedContinueError(provider, errExec, action, okAction) {
					errExec = wrapRequestScopedContinueError(errExec)
				}
				if isCountTokensEndpointNotFoundError(errExec, execReq.Model) && (result.Error == nil || result.Error.Code != ErrorCodeForceCooldown) {
					m.recordAvailabilityNeutralResult(execCtx, result)
				} else {
					if isCredentialScopedError(errExec) && classifyAntigravityPolicyStopForProvider(provider, errExec) != antigravityPolicyStopRequestOnly {
						result.CredentialScope = true
					}
					m.MarkResult(execCtx, result)
					errExec = annotateTrustedRetryAfterByHint(errExec)
				}
				if hasUpstreamExecutionAttempt(errExec) {
					syncPreferredUpstreamError(&upstreamErr, errExec)
				} else if preRefreshExecErr != nil {
					syncPreferredUpstreamError(&upstreamErr, preRefreshExecErr)
				}
				if isRequestStopError(errExec) {
					return cliproxyexecutor.Response{}, errExec
				}
				if isAntigravityTerminalPolicyStopError(provider, errExec) {
					return cliproxyexecutor.Response{}, wrapRequestStopError(errExec)
				}
				if okAction {
					if isRequestScopedStop(action, okAction) {
						return cliproxyexecutor.Response{}, wrapRequestStopError(errExec)
					}
					authErr = errExec
					if result.CredentialScope || isAntigravityRetryDelayCeilingExceeded(provider, result.RetryAfter) {
						break
					}
					continue
				}
				if isTerminalRequestStopErrorForProvider(provider, errExec) || (!isCredentialScopedError(errExec) && isRequestInvalidError(errExec)) {
					return cliproxyexecutor.Response{}, errExec
				}
				authErr = errExec
				if result.CredentialScope || isAntigravityRetryDelayCeilingExceeded(provider, result.RetryAfter) {
					break
				}
				continue
			}
			m.MarkResult(execCtx, result)
			attemptAliasResult := resolveAttemptAliasResult(routing, auth, routeModel, upstreamModel, aliasResult)
			rewriteForceMappedResponse(&resp, attemptAliasResult)
			return resp, nil
		}
		if authErr != nil {
			if isCredentialTerminatedError(authErr) {
				lastErr = authErr
				if homeMode {
					homeAuthCount++
				}
				continue
			}
			action, okAction := matchRequestScopedErrorAction(auth, authErr, m.requestScopedErrorConfig(execCtx))
			if okAction {
				if isRequestScopedStop(action, okAction) {
					return cliproxyexecutor.Response{}, wrapRequestStopError(authErr)
				}
				lastErr = keepPreferredCandidateError(lastErr, authErr)
				if homeMode {
					homeAuthCount++
				}
				continue
			}
			if isTerminalRequestStopErrorForProvider(provider, authErr) || (!isCredentialScopedError(authErr) && isRequestInvalidError(authErr)) {
				return cliproxyexecutor.Response{}, authErr
			}
			lastErr = keepPreferredCandidateError(lastErr, authErr)
			if homeMode {
				homeAuthCount++
			}
			continue
		}
	}
}

func (m *Manager) executeStreamMixedOnce(ctx context.Context, providers []string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, maxRetryCredentials int, homeRetryLimit *int, retryRound int, defaultRequestRetry int) (*cliproxyexecutor.StreamResult, error) {
	if len(providers) == 0 {
		return nil, &Error{Code: "provider_not_found", Message: "no provider supplied"}
	}
	routeModel := authSelectionModelFromOptions(opts, req.Model)
	responseAlias := requestedModelAliasFromOptions(opts, routeModel)
	executionModel, restoreExecutionModel := executionModelForAuthSelection(opts, req.Model)
	opts = ensureRequestedModelMetadata(opts, routeModel)
	clearSchedulerSelectionID(opts.Metadata)
	baseMetadata := opts.Metadata
	homeMode := m.HomeEnabled()
	homeAuthCount := 1
	tried := make(map[string]struct{})
	homeExcludedAuthIDs := make(map[string]struct{})
	for authID := range requestRefusedAuthsFromContext(ctx) {
		tried[authID] = struct{}{}
		homeExcludedAuthIDs[authID] = struct{}{}
	}
	for authID := range requestRetryRefusedAuthsFromContext(ctx) {
		tried[authID] = struct{}{}
		homeExcludedAuthIDs[authID] = struct{}{}
	}
	for _, authID := range homeExcludedAuthIDsFromMetadata(opts.Metadata) {
		tried[authID] = struct{}{}
		homeExcludedAuthIDs[authID] = struct{}{}
	}
	if !homeMode {
		for authID := range m.requestRetryRoundExclusions(retryRound, defaultRequestRetry) {
			tried[authID] = struct{}{}
		}
	}
	homeSameAuthRetries := make(map[string]int)
	lastHomeAuthID := ""
	homeSameAuthRetryPending := false
	attempted := make(map[string]struct{})
	lastAttemptedAuthID := ""
	var lastErr error
	var upstreamErr error
	var roundTiming homeRetryRoundTiming
	for {
		allowSameAuthRetry := homeMode && homeSameAuthRetryPending && lastHomeAuthID != "" && homeSameAuthRetries[lastHomeAuthID] == 0
		if maxRetryCredentials > 0 && len(attempted) >= maxRetryCredentials && !allowSameAuthRetry {
			if lastErr != nil {
				preferredErr := preferredExecutionAttemptError(lastErr, upstreamErr)
				if homeMode && !isCredentialTerminatedError(preferredErr) {
					return nil, markHomeRetryRoundExhausted(preferredErr, roundTiming.RetryAfter(), true)
				}
				return nil, preferredErr
			}
			return nil, &Error{Code: "auth_not_found", Message: "no auth available"}
		}
		opts.Metadata = cloneRequestMetadata(baseMetadata)
		keepalivePayload := opts.OriginalRequest
		if len(keepalivePayload) == 0 {
			keepalivePayload = req.Payload
		}
		isAntigravityKeepalive := mayRouteAntigravityKeepalive(providers) && cliproxysession.IsAntigravityPromptCacheKeepalivePayload(keepalivePayload)
		setAntigravityKeepaliveMetadata(&opts, isAntigravityKeepalive)
		setCountTokensOperationMetadata(&opts, false)
		if !homeMode && lastAttemptedAuthID != "" {
			// Preserve the mid-round selected_auth_id signal for scheduler plugins (#7434)
			// as a one-shot signal after an executed failure without carrying over
			// affinity/LCP, selection_id, or index keys from prior attempts.
			opts.Metadata[cliproxyexecutor.SelectedAuthMetadataKey] = lastAttemptedAuthID
			lastAttemptedAuthID = ""
		}
		pickOpts := opts
		if len(pickOpts.OriginalRequest) == 0 && isAntigravityKeepalive {
			pickOpts.OriginalRequest = req.Payload
		}
		if homeMode {
			pickOpts = withHomeRetryRound(pickOpts, retryRound)
			pickOpts = withHomeAuthCount(pickOpts, homeAuthCount)
			pickOpts = withHomeExcludedAuthIDs(pickOpts, homeExcludedAuthIDs)
		}

		var selection *HomeDispatchSelection
		var auth *Auth
		var executor ProviderExecutor
		var provider string
		var errPick error
		if homeMode {
			pickOpts = withHomeAffinityProvider(pickOpts, providers)
			selection, errPick = m.pickHomeDispatchSelection(ctx, routeModel, pickOpts)
			if selection != nil {
				auth = selection.CloneAuthForRoute(routeModel)
				executor = selection.Executor
				provider = selection.Provider
			}
		} else {
			auth, executor, provider, errPick = m.pickNextMixedWithLazyDiscovery(ctx, providers, routeModel, pickOpts, tried)
			if errPick == nil {
				updateInFlightScopeProvider(ctx, provider)
			}
		}
		if errPick != nil {
			preferredErr := preferredExecutionAttemptError(lastErr, upstreamErr)
			var homeCooldown *homeDispatchRetryAfterError
			if homeMode && lastErr != nil && errors.As(errPick, &homeCooldown) && homeCooldown != nil {
				observeHomeCooldownRetryLimit(homeCooldown, homeRetryLimit, pinnedAuthIDFromMetadata(opts.Metadata) == "")
				if isCredentialTerminatedError(preferredErr) {
					return nil, preferredErr
				}
				return nil, markHomeRetryRoundExhaustedWithCooldown(preferredErr, homeCooldown.RetryAfter(), false, true)
			}
			if shouldReturnLastErrorOnPickFailure(homeMode, lastErr, errPick) {
				if homeMode {
					if isCredentialTerminatedError(preferredErr) {
						return nil, preferredErr
					}
					if isSchedulerRejectError(errPick) {
						preferredErr = roundPickFailureError(lastErr, upstreamErr, errPick)
					}
					return nil, markHomeRetryRoundExhausted(preferredErr, roundTiming.RetryAfter(), isHomeNextRoundImmediatelyAvailable(errPick))
				}
				return nil, roundPickFailureError(lastErr, upstreamErr, errPick)
			}
			return nil, errPick
		}
		if auth == nil || executor == nil {
			if selection != nil {
				selection.End("missing_execution_target")
			}
			return nil, &Error{Code: "executor_not_found", Message: "executor not registered"}
		}
		if homeMode {
			m.observeHomeRetryLimit(auth, selection, homeRetryLimit)
		}
		if selection != nil && allowSameAuthRetry && maxRetryCredentials > 0 && len(attempted) >= maxRetryCredentials && auth.ID != lastHomeAuthID {
			if errEnd := m.endHomeSelectionBeforeRedispatch(ctx, selection, "max_retry_credentials"); errEnd != nil {
				return nil, errEnd
			}
			if lastErr != nil {
				preferredErr := preferredExecutionAttemptError(lastErr, upstreamErr)
				if isCredentialTerminatedError(preferredErr) {
					return nil, preferredErr
				}
				return nil, markHomeRetryRoundExhausted(preferredErr, roundTiming.RetryAfter(), true)
			}
			return nil, &Error{Code: "auth_not_found", Message: "no auth available"}
		}
		if homeMode && lastHomeAuthID != "" && auth.ID != lastHomeAuthID {
			homeSameAuthRetryPending = false
		}
		if selection != nil {
			// A legacy Home may ignore excluded_auth_ids and return the same
			// credential again. Reject credentials explicitly excluded from this
			// round while retaining the explicit same-auth retry path, which
			// intentionally leaves the credential out of homeExcludedAuthIDs.
			if _, alreadyTried := tried[auth.ID]; alreadyTried {
				if _, excluded := homeExcludedAuthIDs[auth.ID]; excluded {
					if errEnd := m.endHomeSelectionBeforeRedispatch(ctx, selection, "repeated_excluded_auth"); errEnd != nil {
						return nil, errEnd
					}
					if lastErr != nil {
						preferredErr := preferredExecutionAttemptError(lastErr, upstreamErr)
						if isCredentialTerminatedError(preferredErr) {
							return nil, preferredErr
						}
						return nil, markHomeRetryRoundExhausted(preferredErr, roundTiming.RetryAfter(), false)
					}
					return nil, repeatedHomeAuthError()
				} else {
					homeSameAuthRetries[auth.ID]++
					if homeSameAuthRetries[auth.ID] > 1 {
						// A fresh Home selection may retry the same auth once for
						// connection lifecycle or authorization recovery. Repeated
						// failures must still rotate away from this credential.
						homeExcludedAuthIDs[auth.ID] = struct{}{}
						if errEnd := m.endHomeSelectionBeforeRedispatch(ctx, selection, "repeated_same_auth"); errEnd != nil {
							return nil, errEnd
						}
						continue
					}
				}
			}
		}

		if homeMode {
			if eligibility := authSelectionEligibilityForRequest(ctx, opts); eligibility.disallowsForImageGeneration(auth) {
				homeExcludedAuthIDs[auth.ID] = struct{}{}
				tried[auth.ID] = struct{}{}
				if selection != nil {
					if errEnd := m.endHomeSelectionBeforeRedispatch(ctx, selection, "image_generation_disabled"); errEnd != nil {
						return nil, errEnd
					}
				}
				lastErr = keepPreferredCandidateError(lastErr, &Error{
					Code:       ErrorCodeImageGenerationDisabled,
					Message:    "image generation is disabled for this credential",
					HTTPStatus: http.StatusNotFound,
				})
				homeAuthCount++
				continue
			}
		}

		keepaliveForProvider := isAntigravityKeepalive && canonicalSchedulingProvider(provider) == "antigravity"
		setAntigravityKeepaliveMetadata(&opts, keepaliveForProvider)
		if homeMode {
			setAntigravityKeepaliveMetadata(&pickOpts, keepaliveForProvider)
		}
		entry := logEntryWithRequestID(ctx)
		debugLogAuthSelection(entry, auth, provider, routeModel)
		if selection != nil {
			if errRuntimeAuth := m.bindHomeSelectionRuntimeAuth(ctx, opts, selection); errRuntimeAuth != nil {
				selection.End("runtime_auth_bind_failed")
				return nil, errRuntimeAuth
			}
		}
		tried[auth.ID] = struct{}{}
		execCtx := ctx
		releaseAttempt := func() {}
		if selection != nil {
			var errBind error
			execCtx, releaseAttempt, errBind = homeExecutionAttemptContext(ctx, selection)
			if errBind != nil {
				selection.End("attempt_bind_failed")
				return nil, errBind
			}
		}
		execCtx = m.WithAuthTransport(execCtx, auth)
		execCtx = m.withAntigravityModelState(execCtx, auth)
		// Enrich before auth preparation so prepare-stage usage records observe the client request.
		if homeMode {
			clearSchedulerSelectionID(opts.Metadata)
			clearSchedulerSelectionID(pickOpts.Metadata)
			if selection.SelectionID != "" {
				pickOpts.Metadata[cliproxyexecutor.SelectionIDMetadataKey] = selection.SelectionID
				opts.Metadata[cliproxyexecutor.SelectionIDMetadataKey] = selection.SelectionID
			}
		}
		execCtx = contextWithRequestedModelAlias(execCtx, pickOpts, routeModel)
		execCtx = coreusage.WithSelectionID(execCtx, selectionIDFromOptions(pickOpts))
		if selection != nil {
			execCtx = coreusage.WithHomeSelection(execCtx, coreusage.HomeSelection{
				Reused: selection.Retained(), Model: routeModel, CredentialPolicy: credentialPolicyFromContext(ctx),
			})
		}
		execCtx = m.newUpstreamAttemptContext(execCtx)
		models, pooled, aliasResult, routing := m.executionModelCandidatesWithAlias(auth, routeModel)
		// Home owns dispatched credential availability; only local selections need state filtering.
		if selection == nil {
			models = m.filterExecutionModelsForRequest(execCtx, auth, routeModel, models, pooled, pickOpts.Headers)
		}
		if selection != nil && aliasResult.ForceMapping && responseAlias != "" {
			aliasResult.OriginalAlias = responseAlias
		}
		if len(models) == 0 {
			if selection != nil {
				homeExcludedAuthIDs[auth.ID] = struct{}{}
				lastHomeAuthID = auth.ID
				homeSameAuthRetryPending = false
				releaseAttempt()
				if errEnd := m.endHomeSelectionBeforeRedispatch(ctx, selection, "no_execution_models"); errEnd != nil {
					return nil, errEnd
				}
			}
			continue
		}
		var crossAccountFailover bool
		if selection != nil {
			priorAttempted := requestAttemptedAuthsFromContext(ctx)
			crossAccountFailover = selection.crossAccount ||
				isCrossAccountFailoverAttempt(pickOpts.Metadata, attempted, nil, priorAttempted, auth.ID) ||
				(canonicalSchedulingProvider(selection.Provider) == "antigravity" && priorAttempted != nil && priorAttempted.hasSignedRequestMaterial() && priorAttempted.hasDispatchedOtherThan(auth.ID))
			var scrubExec ProviderExecutor
			if strings.TrimSpace(selection.ExecutorPlugin) == "" {
				scrubExec = selection.Executor
			}
			recordRequestDispatchedAuth(ctx, selection.Provider, scrubExec, auth.ID)
		} else {
			crossAccountFailover = isCrossAccountFailoverAttempt(pickOpts.Metadata, attempted, requestRefusedAuthsFromContext(ctx), requestAttemptedAuthsFromContext(ctx), auth.ID)
			attempted[auth.ID] = struct{}{}
			recordRequestAttemptedAuth(ctx, auth.ID)
			if authID := strings.TrimSpace(auth.ID); authID != "" {
				lastAttemptedAuthID = authID
			}
		}
		publishSelectedAuthMetadata(opts.Metadata, auth)
		if homeMode {
			syncPublishedSelectedAuthMetadata(pickOpts.Metadata, opts.Metadata)
		}
		prepareSeq := m.nextExecutionSeq()
		var preparedAuth *Auth
		var errPrepare error
		if selection != nil {
			preparedAuth, errPrepare = m.prepareHomeRequestAuth(execCtx, selection, models[0])
		} else {
			preparedAuth, errPrepare = m.prepareRequestAuth(execCtx, executor, auth)
		}
		if errPrepare != nil {
			if preparedAuth != nil {
				auth = preparedAuth
			}
			errPrepare = markUpstreamExecutionAttemptFromContext(execCtx, errPrepare)
			errPrepare = markAttemptProvider(errPrepare, provider)
			if errCtx := execCtx.Err(); errCtx != nil {
				if selection != nil {
					releaseAttempt()
					selection.End("attempt_canceled")
				}
				return nil, errCtx
			}
			if isAntigravityCredentialReplayError(errPrepare) {
				if selection != nil {
					releaseAttempt()
					selection.End("request_stopped")
				}
				if lastErr != nil || upstreamErr != nil {
					preferredErr := preferredExecutionAttemptError(lastErr, upstreamErr)
					if homeMode {
						if isCredentialTerminatedError(preferredErr) {
							return nil, preferredErr
						}
						return nil, markHomeRetryRoundExhausted(preferredErr, roundTiming.RetryAfter(), false)
					}
					return nil, preferredErr
				}
				return nil, errPrepare
			}
			if selection != nil {
				excludeAuth := shouldExcludeHomeAuthAfterStreamError(execCtx, auth, errPrepare)
				if homeSameAuthRetries[auth.ID] > 0 {
					excludeAuth = true
				}
				if excludeAuth {
					homeExcludedAuthIDs[auth.ID] = struct{}{}
				}
				lastHomeAuthID = auth.ID
				homeSameAuthRetryPending = !excludeAuth
			}
			if selection == nil {
				if errCancel := claudeOAuthRequestCancellation(execCtx, auth, errPrepare); errCancel != nil {
					return nil, errCancel
				}
			}
			stateModel := m.selectionModelKeyForAuth(auth, routeModel)
			if selection != nil && selection.ExecutorPlugin != "" {
				stateModel = models[0]
			} else if stateModel == "" {
				stateModel = canonicalModelKey(routeModel)
			}
			prepareOpts := pickOpts
			if selection != nil {
				prepareOpts.Metadata = applyHomeSelectionSessionMetadata(pickOpts.Metadata, selection)
			}
			result := Result{AuthID: auth.ID, AccountID: auth.ConfiguredAccountID(), accountIDCaptured: true, Provider: provider, Model: stateModel, RouteModel: routeModel, Success: false, Error: resultErrorFromError(errPrepare), Options: prepareOpts, AccessToken: authAccessTokenForRequest(execCtx, auth, prepareOpts.Headers), RefreshToken: authRefreshToken(auth), CredentialVersion: auth.CredentialVersion, RegistrationEpoch: auth.RegistrationEpoch, ExecutionSeq: prepareSeq}
			if ra := retryAfterFromError(errPrepare); ra != nil {
				result.RetryAfter = ra
			}
			if isCredentialScopedError(errPrepare) {
				result.CredentialScope = true
			}
			action, okAction := matchRequestScopedErrorAction(auth, errPrepare, m.requestScopedErrorConfig(execCtx))
			applyRequestScopedActionToResult(errPrepare, action, okAction, &result)
			if selection != nil {
				m.reportHomeResult(execCtx, result, auth)
				releaseAttempt()
			} else {
				m.MarkResult(execCtx, result)
			}
			errPrepare = annotateTrustedRetryAfterByHint(errPrepare)
			if shouldWrapRequestScopedContinueError(provider, errPrepare, action, okAction) {
				errPrepare = wrapRequestScopedContinueError(errPrepare)
			}
			syncPreferredUpstreamError(&upstreamErr, errPrepare)
			if isRequestStopError(errPrepare) {
				if selection != nil {
					selection.End("request_stopped")
				}
				return nil, errPrepare
			}
			if isAntigravityTerminalPolicyStopError(provider, errPrepare) {
				if selection != nil {
					selection.End("request_stopped")
				}
				return nil, wrapRequestStopError(errPrepare)
			}
			if isRequestScopedStop(action, okAction) {
				if selection != nil {
					selection.End("request_stopped")
				}
				return nil, wrapRequestStopError(errPrepare)
			}
			if isTerminalRequestStopErrorForProvider(provider, errPrepare) || (!okAction && !isCredentialScopedError(errPrepare) && isRequestInvalidError(errPrepare)) {
				if selection != nil {
					selection.End("request_invalid")
				}
				return nil, errPrepare
			}
			lastErr = keepPreferredCandidateError(lastErr, errPrepare)
			if homeMode {
				roundTiming.Observe(errPrepare)
			}
			if selection != nil {
				if errEnd := m.endHomeSelectionBeforeRedispatch(ctx, selection, "prepare_failed"); errEnd != nil {
					return nil, errEnd
				}
			}
			continue
		}
		if preparedAuth != nil {
			auth = preparedAuth
		}
		execReq := sanitizeDownstreamWebsocketFallbackRequest(execCtx, auth, req)
		restoreModel := restoreExecutionModel && (selection == nil || selection.ExecutorPlugin == "")
		if selection != nil && !restoreModel {
			execReq = attachResolvedHomeModelInfo(execReq, auth, routeModel, selection.modelInfo, selection.configurationUpdateSupport)
		}
		streamExecutionModel := ""
		if restoreModel {
			streamExecutionModel = executionModel
		}
		execOpts := opts
		if selection != nil {
			execOpts.ExecutionLifecycle = selection
			if selection.CanonicalSessionID != "" || selection.lcpAffinitySessionID != "" || selection.crossAccount {
				execOpts.Metadata = applyHomeSelectionSessionMetadata(execOpts.Metadata, selection)
			}
		} else if pickOpts.Metadata != nil {
			if canonicalID, ok := pickOpts.Metadata[cliproxyexecutor.CanonicalSessionIDMetadataKey]; ok {
				meta := make(map[string]any, len(execOpts.Metadata)+2)
				for k, v := range execOpts.Metadata {
					meta[k] = v
				}
				meta[cliproxyexecutor.CanonicalSessionIDMetadataKey] = canonicalID
				if parentID, okParent := pickOpts.Metadata[cliproxyexecutor.ParentSessionIDMetadataKey]; okParent && parentID != canonicalID {
					meta[cliproxyexecutor.ParentSessionIDMetadataKey] = parentID
				} else {
					delete(meta, cliproxyexecutor.ParentSessionIDMetadataKey)
				}
				execOpts.Metadata = meta
			}
		}
		if selection != nil {
			if crossAccountFailover || isCrossAccountFailoverAttempt(pickOpts.Metadata, attempted, nil, requestAttemptedAuthsFromContext(ctx), auth.ID) {
				execOpts.Metadata = setCrossAccountFailoverMetadata(execOpts.Metadata)
			}
		} else if crossAccountFailover || isCrossAccountFailoverAttempt(pickOpts.Metadata, attempted, requestRefusedAuthsFromContext(ctx), requestAttemptedAuthsFromContext(ctx), auth.ID) {
			execOpts.Metadata = setCrossAccountFailoverMetadata(execOpts.Metadata)
		}
		payload := execOpts.OriginalRequest
		if len(payload) == 0 {
			payload = execReq.Payload
		}
		execOpts.Metadata = ensureCanonicalSessionMetadata(execOpts.Metadata, execOpts.Headers, payload)
		execCtx = syncMetadataSessionToContext(execCtx, execOpts.Metadata)
		if homeMode && len(models) > 1 {
			models = models[:1]
			pooled = false
		}
		var onHomeStreamAttempt func(*Auth)
		if selection != nil {
			onHomeStreamAttempt = func(attemptAuth *Auth) {
				attemptedAuthID := ""
				if attemptAuth != nil {
					attemptedAuthID = strings.TrimSpace(attemptAuth.ID)
				}
				if attemptedAuthID == "" && auth != nil {
					attemptedAuthID = strings.TrimSpace(auth.ID)
				}
				if attemptedAuthID != "" {
					attempted[attemptedAuthID] = struct{}{}
					recordRequestAttemptedAuth(ctx, attemptedAuthID)
					lastAttemptedAuthID = attemptedAuthID
				}
			}
		}
		streamResult, errStream := m.executeStreamWithModelPoolAndAttemptHook(execCtx, executor, auth, provider, execReq, execOpts, routeModel, streamExecutionModel, models, pooled, aliasResult, routing, !homeMode || selection != nil, selection != nil, onHomeStreamAttempt)
		if errStream != nil {
			errStream = markAttemptProvider(errStream, provider)
			if statusCodeFromError(errStream) == http.StatusPaymentRequired && auth != nil {
				recordRequestRefusedAuth(ctx, auth.ID)
			} else if auth != nil && isAntigravityRetryDelayCeilingExceeded(provider, retryAfterFromError(errStream)) {
				recordRequestRetryRefusedAuth(ctx, auth.ID)
				if selection != nil {
					homeExcludedAuthIDs[auth.ID] = struct{}{}
				}
			}
			if auth != nil && isAntigravityProvider(provider) && isAntigravityCreditsEligibleAttemptError(errStream) &&
				requestAttemptedAuthsFromContext(ctx).hasExecuted(auth.ID) {
				recordRequestCreditsEligibleAuth(ctx, auth.ID)
			}
			if isCredentialTerminatedError(errStream) {
				recordRequestRefusedAuth(ctx, auth.ID)
				if selection != nil {
					homeExcludedAuthIDs[auth.ID] = struct{}{}
					lastHomeAuthID = auth.ID
					homeSameAuthRetryPending = false
					releaseAttempt()
					if errEnd := m.endHomeSelectionBeforeRedispatch(ctx, selection, "credential_refused"); errEnd != nil {
						return nil, errEnd
					}
				}
				lastErr = errStream
				if homeMode {
					homeAuthCount++
				}
				continue
			}
			syncPreferredUpstreamError(&upstreamErr, errStream)
			if isTerminalRequestStopErrorForProvider(provider, errStream) || isTOSViolationErrorForProvider(provider, errStream) || (!IsRequestScopedContinueError(errStream) && ((!isCredentialScopedError(errStream) && isRequestInvalidError(errStream)) || cliproxyexecutor.IsUpstreamWebsocketTurnError(errStream))) {
				// Only redispatch needs a release acknowledgement. Preserve the final
				// response even when Home cannot acknowledge the released admission.
				if selection != nil {
					releaseAttempt()
					selection.End("request_stopped")
				}
				if isAntigravityTerminalPolicyStopError(provider, errStream) && !isRequestStopError(errStream) {
					return nil, wrapRequestStopError(errStream)
				}
				return nil, errStream
			}
			if selection != nil {
				excludeAuth := shouldExcludeHomeAuthAfterStreamError(execCtx, auth, errStream)
				if homeSameAuthRetries[auth.ID] > 0 {
					excludeAuth = true
				}
				if excludeAuth {
					homeExcludedAuthIDs[auth.ID] = struct{}{}
				}
				lastHomeAuthID = auth.ID
				homeSameAuthRetryPending = !excludeAuth
			}
			if selection != nil {
				releaseAttempt()
				if errEnd := m.endHomeSelectionBeforeRedispatch(ctx, selection, "stream_start_failed"); errEnd != nil {
					return nil, errEnd
				}
			}
			if errCtx := execCtx.Err(); errCtx != nil && ctx != nil && ctx.Err() != nil {
				return nil, errCtx
			}
			lastErr = keepPreferredCandidateError(lastErr, errStream)
			if homeMode {
				roundTiming.Observe(errStream)
			}
			if homeMode {
				homeAuthCount++
			}
			continue
		}
		if selection != nil {
			if m.retainHomeWebsocketSelection(ctx, opts, routeModel, selection) {
				return wrapHomeStream(ctx, streamResult, nil, releaseAttempt), nil
			}
			return wrapHomeStream(ctx, streamResult, selection, releaseAttempt), nil
		}
		return streamResult, nil
	}
}

func shouldExcludeHomeAuthAfterStreamError(ctx context.Context, _ *Auth, err error) bool {
	if err == nil || isConnectionLifecycleError(err) {
		return false
	}
	// A 426 during a downstream websocket attempt is a transport fallback
	// signal and may retry the same credential once.
	if cliproxyexecutor.DownstreamWebsocket(ctx) && statusCodeFromError(err) == http.StatusUpgradeRequired {
		return false
	}
	return true
}

func withAttemptedAuthTracker(opts cliproxyexecutor.Options, attempted map[string]struct{}) cliproxyexecutor.Options {
	if attempted == nil {
		return opts
	}
	meta := cloneRequestMetadata(opts.Metadata)
	prevCallback, _ := meta[cliproxyexecutor.SelectedAuthCallbackMetadataKey].(func(string))
	meta[cliproxyexecutor.SelectedAuthCallbackMetadataKey] = func(authID string) {
		if strings.TrimSpace(authID) != "" {
			attempted[authID] = struct{}{}
		}
		if prevCallback != nil {
			prevCallback(authID)
		}
	}
	opts.Metadata = meta
	return opts
}

type metadataCloneVisitKey struct {
	ptr      uintptr
	capacity int
	isSlice  bool
	typ      reflect.Type
}

var metadataMapAnyType = reflect.TypeFor[map[string]any]()

func cloneRequestMetadata(src map[string]any) map[string]any {
	if len(src) == 0 {
		return make(map[string]any, 4)
	}
	dst := make(map[string]any, len(src)+4)
	var visited map[metadataCloneVisitKey]any
	rootKey := metadataCloneVisitKey{ptr: reflect.ValueOf(src).Pointer()}
	for k, v := range src {
		dst[k] = cloneRequestMetadataValue(v, rootKey, dst, &visited)
	}
	return dst
}

func cloneRequestMetadataValue(v any, rootKey metadataCloneVisitKey, rootDst map[string]any, visited *map[metadataCloneVisitKey]any) any {
	switch v.(type) {
	case nil, string, bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, uintptr, float32, float64, func(string):
		return v
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Map:
		if rv.IsNil() {
			return v
		}
		key := metadataCloneVisitKey{ptr: rv.Pointer()}
		if key == rootKey {
			if rv.Type() == metadataMapAnyType {
				return rootDst
			}
			return reflect.ValueOf(rootDst).Convert(rv.Type()).Interface()
		}
		if *visited == nil {
			*visited = make(map[metadataCloneVisitKey]any)
		} else if existing, ok := (*visited)[key]; ok {
			ev := reflect.ValueOf(existing)
			if ev.Type() == rv.Type() {
				return existing
			}
			return ev.Convert(rv.Type()).Interface()
		}
		cloned := reflect.MakeMapWithSize(rv.Type(), rv.Len())
		(*visited)[key] = cloned.Interface()
		elemType := rv.Type().Elem()
		iter := rv.MapRange()
		for iter.Next() {
			cloned.SetMapIndex(iter.Key(), cloneReflectMetadataElement(iter.Value(), elemType, rootKey, rootDst, visited))
		}
		return cloned.Interface()
	case reflect.Slice:
		if rv.IsNil() {
			return v
		}
		if rv.Cap() == 0 {
			return reflect.MakeSlice(rv.Type(), 0, 0).Interface()
		}
		elemType := rv.Type().Elem()
		if elemType.Size() == 0 {
			return reflect.MakeSlice(rv.Type(), rv.Len(), rv.Cap()).Interface()
		}
		key := metadataCloneVisitKey{ptr: rv.Pointer(), capacity: rv.Cap(), isSlice: true, typ: elemType}
		if *visited == nil {
			*visited = make(map[metadataCloneVisitKey]any)
		} else if existing, ok := (*visited)[key]; ok {
			ev := reflect.ValueOf(existing)
			if ev.Type() != rv.Type() {
				ev = ev.Convert(rv.Type())
			}
			return ev.Slice(0, rv.Len()).Interface()
		}
		clonedFull := reflect.MakeSlice(rv.Type(), rv.Cap(), rv.Cap())
		(*visited)[key] = clonedFull.Interface()
		fullSrc := rv.Slice(0, rv.Cap())
		switch elemType.Kind() {
		case reflect.Map, reflect.Slice, reflect.Array, reflect.Struct, reflect.Interface:
			for i := 0; i < rv.Cap(); i++ {
				clonedFull.Index(i).Set(cloneReflectMetadataElement(fullSrc.Index(i), elemType, rootKey, rootDst, visited))
			}
		default:
			reflect.Copy(clonedFull, fullSrc)
		}
		return clonedFull.Slice(0, rv.Len()).Interface()
	case reflect.Array:
		cloned := reflect.New(rv.Type()).Elem()
		elemType := rv.Type().Elem()
		for i := 0; i < rv.Len(); i++ {
			cloned.Index(i).Set(cloneReflectMetadataElement(rv.Index(i), elemType, rootKey, rootDst, visited))
		}
		return cloned.Interface()
	case reflect.Struct:
		rt := rv.Type()
		var cloned reflect.Value
		for i := 0; i < rt.NumField(); i++ {
			sf := rt.Field(i)
			if !sf.IsExported() {
				continue
			}
			fv := rv.Field(i)
			switch fv.Kind() {
			case reflect.Map, reflect.Slice, reflect.Array, reflect.Struct, reflect.Interface:
				if !cloned.IsValid() {
					cloned = reflect.New(rt).Elem()
					cloned.Set(rv)
				}
				cloned.Field(i).Set(cloneReflectMetadataElement(fv, sf.Type, rootKey, rootDst, visited))
			}
		}
		if !cloned.IsValid() {
			return v
		}
		return cloned.Interface()
	default:
		return v
	}
}

func cloneReflectMetadataElement(elem reflect.Value, elemType reflect.Type, rootKey metadataCloneVisitKey, rootDst map[string]any, visited *map[metadataCloneVisitKey]any) reflect.Value {
	switch elem.Kind() {
	case reflect.Interface:
		if elem.IsNil() {
			return reflect.Zero(elemType)
		}
		clonedVal := cloneRequestMetadataValue(elem.Interface(), rootKey, rootDst, visited)
		if clonedVal == nil {
			return reflect.Zero(elemType)
		}
		return reflect.ValueOf(clonedVal)
	case reflect.Map, reflect.Slice:
		if elem.IsNil() {
			return elem
		}
		return reflect.ValueOf(cloneRequestMetadataValue(elem.Interface(), rootKey, rootDst, visited))
	case reflect.Array, reflect.Struct:
		return reflect.ValueOf(cloneRequestMetadataValue(elem.Interface(), rootKey, rootDst, visited))
	default:
		return elem
	}
}

func ensureRequestedModelMetadata(opts cliproxyexecutor.Options, requestedModel string) cliproxyexecutor.Options {
	opts.Metadata = cloneRequestMetadata(opts.Metadata)
	requestedModel = strings.TrimSpace(requestedModel)
	if requestedModel == "" {
		return opts
	}
	if hasRequestedModelMetadata(opts.Metadata) {
		return opts
	}
	opts.Metadata[cliproxyexecutor.RequestedModelMetadataKey] = requestedModel
	return opts
}

func authSelectionModelFromOptions(opts cliproxyexecutor.Options, fallback string) string {
	fallback = strings.TrimSpace(fallback)
	if len(opts.Metadata) == 0 {
		return fallback
	}
	raw, ok := opts.Metadata[cliproxyexecutor.AuthSelectionModelMetadataKey]
	if !ok || raw == nil {
		return fallback
	}
	switch value := raw.(type) {
	case string:
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	case []byte:
		if strings.TrimSpace(string(value)) != "" {
			return strings.TrimSpace(string(value))
		}
	}
	return fallback
}

func executionModelForAuthSelection(opts cliproxyexecutor.Options, model string) (string, bool) {
	model = strings.TrimSpace(model)
	if model == "" {
		return "", false
	}
	selectionModel := authSelectionModelFromOptions(opts, model)
	if selectionModel == model {
		return "", false
	}
	return model, true
}

func withHomeAuthCount(opts cliproxyexecutor.Options, count int) cliproxyexecutor.Options {
	if count <= 0 {
		count = 1
	}
	meta := make(map[string]any, len(opts.Metadata)+1)
	for k, v := range opts.Metadata {
		meta[k] = v
	}
	meta[homeAuthCountMetadataKey] = count
	opts.Metadata = meta
	return opts
}

func withHomeRetryRound(opts cliproxyexecutor.Options, retryRound int) cliproxyexecutor.Options {
	meta := make(map[string]any, len(opts.Metadata)+1)
	for key, value := range opts.Metadata {
		meta[key] = value
	}
	if retryRound > 0 {
		meta[homeRetryRoundMetadataKey] = retryRound
	} else {
		delete(meta, homeRetryRoundMetadataKey)
	}
	opts.Metadata = meta
	return opts
}

func withHomeExcludedAuthIDs(opts cliproxyexecutor.Options, tried map[string]struct{}) cliproxyexecutor.Options {
	meta := make(map[string]any, len(opts.Metadata)+1)
	for key, value := range opts.Metadata {
		meta[key] = value
	}
	excluded := make(map[string]struct{})
	for _, authID := range homeExcludedAuthIDsFromMetadata(meta) {
		excluded[authID] = struct{}{}
	}
	for authID := range tried {
		if authID = strings.TrimSpace(authID); authID != "" {
			excluded[authID] = struct{}{}
		}
	}
	if len(excluded) == 0 {
		delete(meta, ExcludedAuthIDsMetadataKey)
	} else {
		ids := make([]string, 0, len(excluded))
		for authID := range excluded {
			ids = append(ids, authID)
		}
		sort.Strings(ids)
		meta[ExcludedAuthIDsMetadataKey] = ids
	}
	opts.Metadata = meta
	return opts
}

func homeAuthCountFromMetadata(meta map[string]any) int {
	if len(meta) == 0 {
		return 1
	}
	switch value := meta[homeAuthCountMetadataKey].(type) {
	case int:
		if value > 0 {
			return value
		}
	case int64:
		if value > 0 {
			return int(value)
		}
	case float64:
		if value > 0 {
			return int(value)
		}
	}
	return 1
}

func homeExcludedAuthIDsFromMetadata(meta map[string]any) []string {
	if len(meta) == 0 {
		return nil
	}
	raw, ok := meta[ExcludedAuthIDsMetadataKey]
	if !ok {
		return nil
	}
	seen := make(map[string]struct{})
	ids := make([]string, 0)
	appendID := func(value string) {
		value = strings.TrimSpace(value)
		if value == "" {
			return
		}
		if _, exists := seen[value]; exists {
			return
		}
		seen[value] = struct{}{}
		ids = append(ids, value)
	}
	switch values := raw.(type) {
	case []string:
		for _, value := range values {
			appendID(value)
		}
	case []any:
		for _, value := range values {
			if text, okText := value.(string); okText {
				appendID(text)
			}
		}
	case map[string]struct{}:
		for value := range values {
			appendID(value)
		}
	case map[string]bool:
		for value, enabled := range values {
			if enabled {
				appendID(value)
			}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	sort.Strings(ids)
	return ids
}

func hasRequestedModelMetadata(meta map[string]any) bool {
	if len(meta) == 0 {
		return false
	}
	raw, ok := meta[cliproxyexecutor.RequestedModelMetadataKey]
	if !ok || raw == nil {
		return false
	}
	switch v := raw.(type) {
	case string:
		return strings.TrimSpace(v) != ""
	case []byte:
		return strings.TrimSpace(string(v)) != ""
	default:
		return false
	}
}

type homeAuthPrepareFlight struct {
	done              chan struct{}
	cancel            context.CancelFunc
	waiters           int
	base              *Auth
	result            *Auth
	err               error
	upstreamAttempted bool
}

func homeAuthPrepareKey(ctx context.Context, auth *Auth) string {
	if auth == nil {
		return ""
	}
	id := strings.TrimSpace(auth.ID)
	if id == "" {
		return ""
	}
	payload := struct {
		ID                  string                       `json:"id"`
		Index               string                       `json:"index,omitempty"`
		RegistrationEpoch   uint64                       `json:"registration_epoch,omitempty"`
		CredentialVersion   uint64                       `json:"credential_version,omitempty"`
		Provider            string                       `json:"provider"`
		Prefix              string                       `json:"prefix,omitempty"`
		Label               string                       `json:"label,omitempty"`
		FileName            string                       `json:"file_name,omitempty"`
		ProxyURL            string                       `json:"proxy_url,omitempty"`
		ProxyConnectionPool *ProxyConnectionPoolOverride `json:"proxy_connection_pool,omitempty"`
		RequestProxyURL     string                       `json:"request_proxy_url,omitempty"`
		Attributes          map[string]string            `json:"attributes,omitempty"`
		Metadata            map[string]any               `json:"metadata,omitempty"`
	}{
		ID:                  id,
		Index:               strings.TrimSpace(auth.Index),
		RegistrationEpoch:   auth.RegistrationEpoch,
		CredentialVersion:   auth.CredentialVersion,
		Provider:            strings.ToLower(strings.TrimSpace(auth.Provider)),
		Prefix:              strings.TrimSpace(auth.Prefix),
		Label:               strings.TrimSpace(auth.Label),
		FileName:            strings.TrimSpace(auth.FileName),
		ProxyURL:            strings.TrimSpace(auth.ProxyURL),
		ProxyConnectionPool: auth.ProxyConnectionPool,
		RequestProxyURL:     strings.TrimSpace(cliproxyexecutor.RequestProxyURL(ctx)),
		Attributes:          auth.Attributes,
		Metadata:            auth.Metadata,
	}
	encoded, errMarshal := json.Marshal(payload)
	if errMarshal != nil {
		return ""
	}
	sum := sha256.Sum256(encoded)
	return id + "|" + hex.EncodeToString(sum[:])
}

func prepareProviderLabel(provider string) string {
	label := strings.ToLower(strings.TrimSpace(provider))
	if label == "" {
		return "request"
	}
	return label
}

func sameOptionalInterface(a, b any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if sameInterfaceHeader(a, b) {
		return true
	}
	return sameReflectValue(addressableValue(reflect.ValueOf(a)), addressableValue(reflect.ValueOf(b)))
}

func sameInterfaceHeader(a, b any) bool {
	// An empty interface value stores a two-word (type, data) header; matching headers
	// guarantee the interface value was preserved verbatim (for example via Auth.Clone).
	ha := *(*[2]uintptr)(unsafe.Pointer(&a))
	hb := *(*[2]uintptr)(unsafe.Pointer(&b))
	runtime.KeepAlive(a)
	runtime.KeepAlive(b)
	return ha == hb
}

func addressableValue(v reflect.Value) reflect.Value {
	if !v.IsValid() || v.CanAddr() || !v.CanInterface() {
		return v
	}
	copyVal := reflect.New(v.Type()).Elem()
	copyVal.Set(v)
	return copyVal
}

func funcInstancePointer(v reflect.Value) (uintptr, bool) {
	if v.Kind() != reflect.Func {
		return 0, false
	}
	if v.IsNil() {
		return 0, true
	}
	if v.CanAddr() {
		return *(*uintptr)(v.Addr().UnsafePointer()), true
	}
	if v.CanInterface() {
		copyVal := reflect.New(v.Type()).Elem()
		copyVal.Set(v)
		return *(*uintptr)(copyVal.Addr().UnsafePointer()), true
	}
	return 0, false
}

func sameReflectValue(va, vb reflect.Value) bool {
	if !va.IsValid() || !vb.IsValid() {
		return !va.IsValid() && !vb.IsValid()
	}
	if va.Type() != vb.Type() {
		return false
	}
	switch va.Kind() {
	case reflect.Bool:
		return va.Bool() == vb.Bool()
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return va.Int() == vb.Int()
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return va.Uint() == vb.Uint()
	case reflect.Float32, reflect.Float64:
		return va.Float() == vb.Float()
	case reflect.Complex64, reflect.Complex128:
		return va.Complex() == vb.Complex()
	case reflect.String:
		return va.String() == vb.String()
	case reflect.Pointer, reflect.Chan, reflect.UnsafePointer:
		return va.Pointer() == vb.Pointer()
	case reflect.Func:
		if va.IsNil() || vb.IsNil() {
			return va.IsNil() && vb.IsNil()
		}
		pa, okA := funcInstancePointer(va)
		pb, okB := funcInstancePointer(vb)
		return okA && okB && pa == pb
	case reflect.Map:
		if va.IsNil() || vb.IsNil() {
			return va.IsNil() && vb.IsNil()
		}
		return va.Pointer() == vb.Pointer()
	case reflect.Slice:
		if va.IsNil() || vb.IsNil() {
			return va.IsNil() && vb.IsNil()
		}
		return va.Pointer() == vb.Pointer() && va.Len() == vb.Len() && va.Cap() == vb.Cap()
	case reflect.Interface:
		if va.IsNil() || vb.IsNil() {
			return va.IsNil() && vb.IsNil()
		}
		if va.CanAddr() && vb.CanAddr() {
			ha := *(*[2]uintptr)(va.Addr().UnsafePointer())
			hb := *(*[2]uintptr)(vb.Addr().UnsafePointer())
			if ha == hb {
				return true
			}
		}
		return sameReflectValue(addressableValue(va.Elem()), addressableValue(vb.Elem()))
	case reflect.Struct:
		for i := 0; i < va.NumField(); i++ {
			if !sameReflectValue(va.Field(i), vb.Field(i)) {
				return false
			}
		}
		return true
	case reflect.Array:
		for i := 0; i < va.Len(); i++ {
			if !sameReflectValue(va.Index(i), vb.Index(i)) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func mergeHomePreparedSnapshot(base, current, prepared *Auth) *Auth {
	if current == nil {
		return prepared.Clone()
	}
	if prepared == nil {
		return current.Clone()
	}
	merged := MergePreparedAuth(base, current.Clone(), prepared.Clone())
	if merged == nil {
		return nil
	}
	// Preserve caller-owned Storage/Runtime unless preparation actually replaced them.
	if base != nil && sameOptionalInterface(prepared.Storage, base.Storage) {
		merged.Storage = current.Storage
	}
	if base != nil && sameOptionalInterface(prepared.Runtime, base.Runtime) {
		merged.Runtime = current.Runtime
	}
	return merged
}

// prepareHomeRequestAuth prepares a dispatch auth without reading or updating local auth state.
func (m *Manager) prepareHomeRequestAuth(ctx context.Context, selection *HomeDispatchSelection, upstreamModel string) (*Auth, error) {
	if selection == nil {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx = context.WithValue(ctx, homeAuthPreparationModelKey{}, canonicalModelKey(upstreamModel))
	auth := selection.CloneAuth()
	var scrubExec ProviderExecutor
	if strings.TrimSpace(selection.ExecutorPlugin) == "" {
		scrubExec = selection.Executor
	}
	if errOwnership := verifyAntigravityRequestCredentialForExecutor(ctx, selection.Provider, scrubExec, auth, false); errOwnership != nil {
		return nil, errOwnership
	}
	credentialExecutor := selection.Executor
	if selection.ExecutorPlugin != "" {
		credentialExecutor = selection.authExecutor
	}
	prepared, errPrepare := m.prepareHomeAuthSnapshot(ctx, credentialExecutor, auth, selection.ExecutorPlugin != "")
	if errPrepare != nil {
		lockAntigravityRequestAfterUnauthorizedForAuth(ctx, selection.Provider, auth, errPrepare)
		warnLogHomeCredentialFailure(ctx, "request_auth_preparation", selection.Provider, auth, errPrepare)
	} else if selection.ExecutorPlugin != "" && prepared != auth {
		preserveHomeRoutingAttributes(prepared, auth)
	}
	if errPrepare == nil {
		errPrepare = verifyPreparedAntigravityCredentialForExecutor(ctx, selection.Provider, scrubExec, auth, prepared)
	}
	return prepared, errPrepare
}

func (m *Manager) prepareHomeAuthSnapshot(ctx context.Context, executor ProviderExecutor, auth *Auth, delegated bool) (*Auth, error) {
	if m == nil || executor == nil || auth == nil {
		return auth, nil
	}
	preparer, ok := executor.(RequestAuthPreparer)
	if !ok || preparer == nil {
		return auth, nil
	}
	shouldPrepare := preparer.ShouldPrepareRequestAuth
	if providerPreparer, okProvider := preparer.(HomePluginRequestAuthPreparer); delegated && okProvider {
		shouldPrepare = providerPreparer.ShouldPrepareHomePluginRequestAuth
	}
	if !shouldPrepare(auth) {
		return auth, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if errCtx := ctx.Err(); errCtx != nil {
		return auth, errCtx
	}

	prepareDirect := func(callCtx context.Context) (*Auth, error) {
		target := auth.Clone()
		if !shouldPrepare(target) {
			return target, nil
		}
		updated, errPrepare := preparer.PrepareRequestAuth(callCtx, target)
		if errPrepare != nil {
			return auth, errPrepare
		}
		if updated == nil {
			return target, nil
		}
		return updated, nil
	}

	key := homeAuthPrepareKey(ctx, auth)
	if key == "" {
		return prepareDirect(ctx)
	}

	m.homePrepareMu.Lock()
	if m.homePrepareFlights == nil {
		m.homePrepareFlights = make(map[string]*homeAuthPrepareFlight)
	}
	flight, exists := m.homePrepareFlights[key]
	if exists && flight != nil {
		flight.waiters++
		m.homePrepareMu.Unlock()
	} else {
		flightCtx, cancelFlight := context.WithCancel(context.WithoutCancel(ctx))
		flightCtx = cliproxyexecutor.WithUpstreamAttemptTracker(flightCtx)
		// Clone once before starting the goroutine so the caller's auth cannot race.
		baseSnapshot := auth.Clone()
		snapshot := baseSnapshot.Clone()
		flight = &homeAuthPrepareFlight{
			done:    make(chan struct{}),
			cancel:  cancelFlight,
			waiters: 1,
			base:    baseSnapshot,
		}
		m.homePrepareFlights[key] = flight
		m.homePrepareMu.Unlock()

		authID := strings.TrimSpace(snapshot.ID)
		providerLabel := prepareProviderLabel(snapshot.Provider)
		go func() {
			defer func() {
				if r := recover(); r != nil {
					// Avoid logging or returning panic values that may embed credential material.
					log.Errorf("home request auth preparation panicked for provider=%s auth_id=%s", providerLabel, authID)
					flight.result = nil
					flight.err = fmt.Errorf("prepare %s auth: unexpected panic during home preparation", providerLabel)
				}
				cancelFlight()
				m.homePrepareMu.Lock()
				if m.homePrepareFlights[key] == flight {
					delete(m.homePrepareFlights, key)
				}
				m.homePrepareMu.Unlock()
				close(flight.done)
			}()

			if !shouldPrepare(snapshot) {
				flight.result = snapshot
				return
			}
			updated, errPrepare := preparer.PrepareRequestAuth(flightCtx, snapshot)
			flight.upstreamAttempted = cliproxyexecutor.UpstreamAttempted(flightCtx)
			if errPrepare != nil {
				flight.err = errPrepare
				return
			}
			if updated == nil {
				flight.result = snapshot
				return
			}
			flight.result = updated
		}()
	}

	select {
	case <-flight.done:
		if flight.upstreamAttempted {
			cliproxyexecutor.MarkUpstreamAttempt(ctx)
		}
		if flight.err != nil {
			return auth, flight.err
		}
		if flight.result == nil {
			return auth.Clone(), nil
		}
		return mergeHomePreparedSnapshot(flight.base, auth, flight.result), nil
	case <-ctx.Done():
		m.homePrepareMu.Lock()
		flight.waiters--
		shouldCancel := flight.waiters == 0
		if shouldCancel && m.homePrepareFlights[key] == flight {
			delete(m.homePrepareFlights, key)
		}
		m.homePrepareMu.Unlock()
		if shouldCancel {
			flight.cancel()
		}
		return auth, ctx.Err()
	}
}

func (m *Manager) prepareRequestAuth(ctx context.Context, executor ProviderExecutor, auth *Auth) (*Auth, error) {
	if m == nil || executor == nil || auth == nil {
		return auth, nil
	}
	if errOwnership := verifyAntigravityRequestCredentialForExecutor(ctx, auth.Provider, executor, auth, false); errOwnership != nil {
		return nil, errOwnership
	}
	preparer, ok := executor.(RequestAuthPreparer)
	if !ok {
		return auth, nil
	}

	return m.prepareRequestAuthInternal(ctx, preparer, auth, 0, 0)
}

func (m *Manager) prepareRequestAuthAtVersion(ctx context.Context, executor ProviderExecutor, auth *Auth, expectedEpoch, expectedVersion uint64) (*Auth, error) {
	if m == nil || executor == nil || auth == nil {
		return auth, nil
	}
	if errOwnership := verifyAntigravityRequestCredentialForExecutor(ctx, auth.Provider, executor, auth, false); errOwnership != nil {
		return nil, errOwnership
	}
	preparer, ok := executor.(RequestAuthPreparer)
	if !ok {
		return auth, nil
	}

	return m.prepareRequestAuthInternal(ctx, preparer, auth, expectedEpoch, expectedVersion)
}

// PrepareRequestAuth prepares a registered credential using the same serialization
// and lifecycle checks as normal request execution. Management tools use this path too.
func (m *Manager) PrepareRequestAuth(ctx context.Context, preparer RequestAuthPreparer, auth *Auth) (*Auth, error) {
	return m.prepareRequestAuthInternal(ctx, preparer, auth, 0, 0)
}

func (m *Manager) prepareRequestAuthInternal(ctx context.Context, preparer RequestAuthPreparer, auth *Auth, expectedEpoch, expectedVersion uint64) (prepared *Auth, err error) {
	if m == nil || preparer == nil || auth == nil {
		return auth, nil
	}
	provider := auth.Provider
	executor, _ := preparer.(ProviderExecutor)
	if errOwnership := verifyAntigravityRequestCredentialForExecutor(ctx, provider, executor, auth, false); errOwnership != nil {
		return nil, errOwnership
	}
	defer func() {
		if err == nil {
			err = verifyPreparedAntigravityCredentialForExecutor(ctx, provider, executor, auth, prepared)
		} else {
			lockAntigravityRequestAfterUnauthorizedForAuth(ctx, provider, auth, err)
		}
	}()
	id := strings.TrimSpace(auth.ID)
	if !preparer.ShouldPrepareRequestAuth(auth) {
		if expectedVersion != 0 && id != "" {
			current, okCurrent := m.GetByID(id)
			if !okCurrent || current == nil {
				return nil, errVerifyCredentialRemoved
			}
			if (expectedEpoch != 0 && current.RegistrationEpoch != expectedEpoch) || current.CredentialVersion != expectedVersion {
				return nil, errVerifyCredentialSuperseded
			}
		}
		return auth, nil
	}

	if id == "" {
		return preparer.PrepareRequestAuth(ctx, auth.Clone())
	}

	releaseRefresh, errLock := m.lockRefreshContext(ctx, id)
	if errLock != nil {
		return nil, errLock
	}
	defer releaseRefresh()

	m.mu.RLock()
	current := m.auths[id]
	var target *Auth
	if current != nil {
		target = current.Clone()
	}
	m.mu.RUnlock()
	if target == nil {
		if expectedVersion != 0 {
			return nil, errVerifyCredentialRemoved
		}
		return nil, fmt.Errorf("prepare %s auth: credential no longer registered", prepareProviderLabel(auth.Provider))
	}
	if expectedVersion != 0 && ((expectedEpoch != 0 && target.RegistrationEpoch != expectedEpoch) || target.CredentialVersion != expectedVersion) {
		return nil, errVerifyCredentialSuperseded
	}

	// The backing record may have changed since selection; verify the actual
	// snapshot before allowing preparation to perform network I/O.
	if errOwnership := verifyPreparedAntigravityCredentialForExecutor(ctx, provider, executor, auth, target); errOwnership != nil {
		return nil, errOwnership
	}
	if !preparer.ShouldPrepareRequestAuth(target) {
		return target, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	base := target.Clone()
	currentExpectedVersion := expectedVersion
	var latestCommitted *Auth
	prepOpts := executionAuthRefreshOptions{
		holdRefreshLock: true,
		expectedEpoch:   expectedEpoch,
		onAuthUpdated: func(saved *Auth) {
			if saved != nil {
				base = saved.Clone()
				latestCommitted = saved.Clone()
			}
		},
	}
	if expectedVersion != 0 {
		prepOpts.expectedVersion = &currentExpectedVersion
	}
	prepCtx := m.withExecutionAuthRefresh(ctx, prepOpts)
	updated, errPrepare := preparer.PrepareRequestAuth(prepCtx, base.Clone())
	if expectedVersion != 0 {
		currentAfter, okAfter := m.GetByID(id)
		if !okAfter || currentAfter == nil {
			return nil, errVerifyCredentialRemoved
		}
		if (expectedEpoch != 0 && currentAfter.RegistrationEpoch != expectedEpoch) || currentAfter.CredentialVersion != currentExpectedVersion {
			return nil, errVerifyCredentialSuperseded
		}
	}
	if errPrepare != nil {
		if latestCommitted != nil {
			return latestCommitted, errPrepare
		}
		return auth, errPrepare
	}
	if updated == nil {
		if latestCommitted != nil {
			if errCtx := ctx.Err(); errCtx != nil {
				return latestCommitted, errCtx
			}
			return latestCommitted, nil
		}
		return target, nil
	}
	if latestCommitted != nil && preparedAuthMatchesBase(base, updated) {
		if errCtx := ctx.Err(); errCtx != nil {
			return latestCommitted, errCtx
		}
		return latestCommitted, nil
	}

	if errOwnership := verifyPreparedAntigravityCredentialForExecutor(ctx, provider, executor, base, updated); errOwnership != nil {
		return nil, errOwnership
	}
	commitCtx := context.WithoutCancel(ctx)
	if expectedVersion != 0 {
		saved, committed, baseSuperseded, errUpdate := m.updatePreparedAuthStrict(commitCtx, base, updated)
		if errUpdate != nil {
			if strings.Contains(errUpdate.Error(), "stale registration epoch") {
				return nil, errVerifyCredentialSuperseded
			}
			return nil, errUpdate
		}
		if saved == nil {
			return nil, errVerifyCredentialRemoved
		}
		if !committed || baseSuperseded {
			return nil, errVerifyCredentialSuperseded
		}
		if errCtx := ctx.Err(); errCtx != nil {
			return saved, errCtx
		}
		return saved, nil
	}

	saved, errUpdate := m.UpdatePreparedAuth(commitCtx, base, updated)
	if errUpdate != nil {
		return nil, errUpdate
	}
	if saved != nil {
		if errCtx := ctx.Err(); errCtx != nil {
			return saved, errCtx
		}
		return saved, nil
	}
	if strings.EqualFold(strings.TrimSpace(auth.Provider), "meta") {
		return nil, fmt.Errorf("prepare meta auth: credential removed during mint")
	}
	return nil, fmt.Errorf("prepare %s auth: credential removed during preparation", prepareProviderLabel(auth.Provider))
}

func contextWithRequestedModelAlias(ctx context.Context, opts cliproxyexecutor.Options, fallback string) context.Context {
	alias := requestedModelAliasFromOptions(opts, fallback)
	ctx = coreusage.WithRequestedModelAlias(ctx, alias)
	effort := reasoningEffortFromOptions(opts)
	if effort != "" {
		ctx = coreusage.WithReasoningEffort(ctx, effort)
	}
	serviceTier := serviceTierFromOptions(opts)
	if serviceTier != "" {
		ctx = coreusage.WithServiceTier(ctx, serviceTier)
	}
	if generate, ok := generateFromOptions(opts); ok {
		ctx = coreusage.WithGenerate(ctx, generate)
	}
	ctx = coreusage.WithStream(ctx, opts.Stream)
	if selectionID := selectionIDFromOptions(opts); selectionID != "" {
		ctx = coreusage.WithSelectionID(ctx, selectionID)
	} else if _, exists := opts.Metadata[cliproxyexecutor.SelectionIDMetadataKey]; exists {
		ctx = coreusage.WithSelectionID(ctx, "")
	}
	return ctx
}

func selectionIDFromOptions(opts cliproxyexecutor.Options) string {
	return stringMetadataValue(opts.Metadata, cliproxyexecutor.SelectionIDMetadataKey)
}

func requestedModelAliasFromOptions(opts cliproxyexecutor.Options, fallback string) string {
	fallback = strings.TrimSpace(fallback)
	if len(opts.Metadata) == 0 {
		return fallback
	}
	raw, ok := opts.Metadata[cliproxyexecutor.RequestedModelMetadataKey]
	if !ok || raw == nil {
		return fallback
	}
	switch value := raw.(type) {
	case string:
		if strings.TrimSpace(value) == "" {
			return fallback
		}
		return strings.TrimSpace(value)
	case []byte:
		if len(value) == 0 {
			return fallback
		}
		return strings.TrimSpace(string(value))
	default:
		return fallback
	}
}

func reasoningEffortFromOptions(opts cliproxyexecutor.Options) string {
	if len(opts.Metadata) == 0 {
		return ""
	}
	raw, ok := opts.Metadata[cliproxyexecutor.ReasoningEffortMetadataKey]
	if !ok || raw == nil {
		return ""
	}
	switch value := raw.(type) {
	case string:
		return strings.TrimSpace(value)
	case []byte:
		return strings.TrimSpace(string(value))
	default:
		return ""
	}
}

func serviceTierFromOptions(opts cliproxyexecutor.Options) string {
	return stringMetadataValue(opts.Metadata, cliproxyexecutor.ServiceTierMetadataKey)
}

func generateFromOptions(opts cliproxyexecutor.Options) (bool, bool) {
	if len(opts.Metadata) == 0 {
		return false, false
	}
	raw, ok := opts.Metadata[cliproxyexecutor.GenerateMetadataKey]
	if !ok || raw == nil {
		return false, false
	}
	switch value := raw.(type) {
	case bool:
		return value, true
	default:
		return false, false
	}
}

func stringMetadataValue(metadata map[string]any, key string) string {
	if len(metadata) == 0 {
		return ""
	}
	raw, ok := metadata[key]
	if !ok || raw == nil {
		return ""
	}
	switch value := raw.(type) {
	case string:
		return strings.TrimSpace(value)
	case []byte:
		return strings.TrimSpace(string(value))
	default:
		return ""
	}
}

func pinnedAuthIDFromMetadata(meta map[string]any) string {
	if len(meta) == 0 {
		return ""
	}
	raw, ok := meta[cliproxyexecutor.PinnedAuthMetadataKey]
	if !ok || raw == nil {
		return ""
	}
	switch val := raw.(type) {
	case string:
		return strings.TrimSpace(val)
	case []byte:
		return strings.TrimSpace(string(val))
	default:
		return ""
	}
}

func metadataBoolFlag(meta map[string]any, key string) bool {
	if len(meta) == 0 {
		return false
	}
	raw, ok := meta[key]
	if !ok || raw == nil {
		return false
	}
	switch val := raw.(type) {
	case bool:
		return val
	case string:
		parsed, err := strconv.ParseBool(strings.TrimSpace(val))
		return err == nil && parsed
	case []byte:
		parsed, err := strconv.ParseBool(strings.TrimSpace(string(val)))
		return err == nil && parsed
	default:
		return false
	}
}

func disallowFreeAuthFromMetadata(meta map[string]any) bool {
	return metadataBoolFlag(meta, cliproxyexecutor.DisallowFreeAuthMetadataKey)
}

func isImagesEndpointRequestPath(requestPath string) bool {
	path := strings.TrimSpace(requestPath)
	if path == "" {
		return false
	}
	return path == "/v1/images/generations" ||
		path == "/v1/images/edits" ||
		strings.HasSuffix(path, "/v1/images/generations") ||
		strings.HasSuffix(path, "/v1/images/edits")
}

func requestPathFromMetadata(meta map[string]any) string {
	if len(meta) == 0 {
		return ""
	}
	raw, ok := meta[cliproxyexecutor.RequestPathMetadataKey]
	if !ok || raw == nil {
		return ""
	}
	switch val := raw.(type) {
	case string:
		return strings.TrimSpace(val)
	case []byte:
		return strings.TrimSpace(string(val))
	default:
		return ""
	}
}

func requireImageGenerationFromMetadata(meta map[string]any) bool {
	if metadataBoolFlag(meta, cliproxyexecutor.RequireImageGenerationMetadataKey) {
		return true
	}
	return isImagesEndpointRequestPath(requestPathFromMetadata(meta))
}

func globalDisableImageGenerationAllFromMetadata(meta map[string]any) bool {
	return metadataBoolFlag(meta, cliproxyexecutor.GlobalDisableImageGenerationAllMetadataKey)
}

func isFreeCodexAuth(auth *Auth) bool {
	if auth == nil || auth.Attributes == nil {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(auth.Provider), "codex") {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(auth.Attributes["plan_type"]), "free")
}

func publishSelectedAuthMetadata(meta map[string]any, auth *Auth) {
	if len(meta) == 0 || auth == nil {
		return
	}
	if authID := strings.TrimSpace(auth.ID); authID != "" {
		meta[cliproxyexecutor.SelectedAuthMetadataKey] = authID
		if callback, ok := meta[cliproxyexecutor.SelectedAuthCallbackMetadataKey].(func(string)); ok && callback != nil {
			callback(authID)
		}
	}
	if authIndex := strings.TrimSpace(auth.EnsureIndex()); authIndex != "" {
		meta[cliproxyexecutor.SelectedAuthIndexMetadataKey] = authIndex
		if callback, ok := meta[cliproxyexecutor.SelectedAuthIndexCallbackMetadataKey].(func(string)); ok && callback != nil {
			callback(authIndex)
		}
	}
}

func syncPublishedSelectedAuthMetadata(dst, src map[string]any) {
	if dst == nil || src == nil {
		return
	}
	if authID, ok := src[cliproxyexecutor.SelectedAuthMetadataKey]; ok {
		dst[cliproxyexecutor.SelectedAuthMetadataKey] = authID
	} else {
		delete(dst, cliproxyexecutor.SelectedAuthMetadataKey)
	}
	if authIndex, ok := src[cliproxyexecutor.SelectedAuthIndexMetadataKey]; ok {
		dst[cliproxyexecutor.SelectedAuthIndexMetadataKey] = authIndex
	} else {
		delete(dst, cliproxyexecutor.SelectedAuthIndexMetadataKey)
	}
}

func (m *Manager) executorFor(provider string) ProviderExecutor {
	m.mu.RLock()
	defer m.mu.RUnlock()
	exec, _ := m.executorLocked(provider)
	return exec
}

// roundTripperContextKey is an unexported context key type to avoid collisions.
type roundTripperContextKey struct{}

// WithAuthTransport applies the same per-account transport to inference and model discovery.
func (m *Manager) WithAuthTransport(ctx context.Context, auth *Auth) context.Context {
	if rt := m.roundTripperFor(auth); rt != nil {
		ctx = context.WithValue(ctx, roundTripperContextKey{}, rt)
		return context.WithValue(ctx, "cliproxy.roundtripper", rt)
	}
	return ctx
}

// roundTripperFor retrieves an HTTP RoundTripper for the given auth if a provider is registered.
func (m *Manager) roundTripperFor(auth *Auth) http.RoundTripper {
	m.mu.RLock()
	p := m.rtProvider
	m.mu.RUnlock()
	if p == nil || auth == nil {
		return nil
	}
	return p.RoundTripperFor(auth)
}

// RoundTripperProvider defines a minimal provider of per-auth HTTP transports.
type RoundTripperProvider interface {
	RoundTripperFor(auth *Auth) http.RoundTripper
}

// RequestPreparer is an optional interface that provider executors can implement
// to mutate outbound HTTP requests with provider credentials.
type RequestPreparer interface {
	PrepareRequest(req *http.Request, auth *Auth) error
}

func executorKeyFromAuth(auth *Auth) string {
	if auth == nil {
		return ""
	}
	if auth.Attributes != nil {
		providerKey := strings.TrimSpace(auth.Attributes["provider_key"])
		compatName := strings.TrimSpace(auth.Attributes["compat_name"])
		if compatName != "" {
			if providerKey == "" {
				providerKey = compatName
			}
			return util.OpenAICompatibleProviderKey(providerKey)
		}
	}
	if strings.EqualFold(strings.TrimSpace(auth.Provider), "openai-compatibility") {
		providerKey := strings.TrimSpace(auth.Label)
		if providerKey == "" {
			providerKey = "openai-compatibility"
		}
		return util.OpenAICompatibleProviderKey(providerKey)
	}
	provider := strings.ToLower(strings.TrimSpace(auth.Provider))
	switch provider {
	case "kimi.com":
		return "kimi"
	case "kimi.ai":
		return "kimi-ai"
	default:
		return provider
	}
}

// logEntryWithRequestID returns a logrus entry with request_id field if available in context.
func logEntryWithRequestID(ctx context.Context) *log.Entry {
	if ctx == nil {
		return log.NewEntry(log.StandardLogger())
	}
	if reqID := logging.GetRequestID(ctx); reqID != "" {
		return log.WithField("request_id", reqID)
	}
	return log.NewEntry(log.StandardLogger())
}

func debugLogAuthSelection(entry *log.Entry, auth *Auth, provider string, model string) {
	if !log.IsLevelEnabled(log.DebugLevel) {
		return
	}
	if entry == nil || auth == nil {
		return
	}
	accountType, accountInfo := auth.AccountInfo()
	proxyInfo := auth.ProxyInfo()
	suffix := ""
	if proxyInfo != "" {
		suffix = " " + proxyInfo
	}
	switch accountType {
	case "api_key":
		entry.Debugf("Use API key %s for model %s%s", util.HideAPIKey(accountInfo), model, suffix)
	case "oauth":
		ident := formatOauthIdentity(auth, provider, accountInfo)
		entry.Debugf("Use OAuth %s for model %s%s", ident, model, suffix)
	}
}

func formatOauthIdentity(auth *Auth, provider string, accountInfo string) string {
	if auth == nil {
		return ""
	}
	// Prefer the auth's provider when available.
	providerName := strings.TrimSpace(auth.Provider)
	if providerName == "" {
		providerName = strings.TrimSpace(provider)
	}
	// Only log the basename to avoid leaking host paths.
	// FileName may be unset for some auth backends; fall back to ID.
	authFile := strings.TrimSpace(auth.FileName)
	if authFile == "" {
		authFile = strings.TrimSpace(auth.ID)
	}
	if authFile != "" {
		authFile = filepath.Base(authFile)
	}
	parts := make([]string, 0, 3)
	if providerName != "" {
		parts = append(parts, "provider="+providerName)
	}
	if authFile != "" {
		parts = append(parts, "auth_file="+authFile)
	}
	if len(parts) == 0 {
		return accountInfo
	}
	return strings.Join(parts, " ")
}

func formatAuthIdentity(auth *Auth, provider string) string {
	if auth == nil {
		return "auth=nil"
	}
	accountType, accountInfo := auth.AccountInfo()
	switch accountType {
	case "api_key":
		return fmt.Sprintf("api_key=%s", util.HideAPIKey(accountInfo))
	case "oauth":
		return formatOauthIdentity(auth, provider, accountInfo)
	default:
		if auth.FileName != "" {
			return fmt.Sprintf("auth_file=%s", filepath.Base(auth.FileName))
		}
		if auth.ID != "" {
			return fmt.Sprintf("auth_id=%s", auth.ID)
		}
		if accountInfo != "" {
			return accountInfo
		}
		return "unknown"
	}
}

func warnLogHomeCredentialFailure(ctx context.Context, operation, provider string, auth *Auth, err error) {
	if err == nil {
		return
	}
	provider = strings.TrimSpace(provider)
	if provider == "" && auth != nil {
		provider = strings.TrimSpace(auth.Provider)
	}
	fields := log.Fields{
		"auth":      formatAuthIdentity(auth, provider),
		"operation": operation,
		"provider":  provider,
	}
	if statusCode := statusCodeFromError(err); statusCode != 0 {
		fields["status"] = statusCode
	}
	logEntryWithRequestID(ctx).WithFields(fields).Warnf("Home credential operation failed: err=%s", safeErrorDiagnosticForLog(err))
}

func safeErrorDiagnosticForLog(err error) string {
	if err == nil {
		return ""
	}
	diagnostic := err.Error()
	type logDiagnosticError interface {
		LogDiagnostic() string
	}
	var diagnosticErr logDiagnosticError
	if errors.As(err, &diagnosticErr) && diagnosticErr != nil {
		if markedDiagnostic := strings.TrimSpace(diagnosticErr.LogDiagnostic()); markedDiagnostic != "" {
			diagnostic = markedDiagnostic
		}
	}
	return logging.SafeDiagnosticForLog(diagnostic)
}

func warnLogUpstreamFailure(ctx context.Context, entry *log.Entry, provider, model string, auth *Auth, duration time.Duration, err error) {
	if err == nil {
		return
	}
	if ctx != nil && errors.Is(ctx.Err(), context.Canceled) {
		return
	}
	if errors.Is(err, context.Canceled) {
		return
	}
	if isRequestInvalidError(err) {
		return
	}
	if entry == nil {
		if ctx != nil {
			entry = logEntryWithRequestID(ctx)
		} else {
			entry = log.NewEntry(log.StandardLogger())
		}
	}
	authIdent := formatAuthIdentity(auth, provider)
	errSummary := safeErrorDiagnosticForLog(err)
	duration = duration.Round(time.Millisecond)
	if statusCode := statusCodeFromError(err); statusCode != 0 {
		entry.Warnf("%3d | %13v | upstream execution failed: provider=%s model=%s auth=%s err=%s", statusCode, duration, provider, model, authIdent, errSummary)
		return
	}
	entry.Warnf("upstream execution failed: provider=%s model=%s auth=%s duration=%s err=%s", provider, model, authIdent, duration, errSummary)
}

// InjectCredentials delegates per-provider HTTP request preparation when supported.
// If the registered executor for the auth provider implements RequestPreparer,
// it will be invoked to modify the request (e.g., add headers).
func (m *Manager) InjectCredentials(req *http.Request, authID string) error {
	if req == nil || authID == "" {
		return nil
	}
	m.mu.RLock()
	a := m.auths[authID]
	var authClone *Auth
	var exec ProviderExecutor
	if a != nil {
		authClone = a.Clone()
		exec, _ = m.executorLocked(executorKeyFromAuth(a))
	}
	m.mu.RUnlock()
	if authClone == nil || exec == nil {
		return nil
	}
	if p, ok := exec.(RequestPreparer); ok && p != nil {
		return m.prepareHTTPRequestWithExecutionAuthRefresh(req, authClone, p)
	}
	return nil
}

func (m *Manager) prepareHTTPRequestWithExecutionAuthRefresh(req *http.Request, auth *Auth, preparer RequestPreparer) error {
	origCtx := req.Context()
	if errOwnership := verifyAntigravityRequestCredential(origCtx, auth.Provider, auth, false); errOwnership != nil {
		return errOwnership
	}
	prepCtx := m.withExecutionAuthRefresh(origCtx, executionAuthRefreshOptions{})
	prepReq := req.WithContext(prepCtx)
	errPrep := preparer.PrepareRequest(prepReq, auth)
	finalCtx := origCtx
	if updatedCtx := prepReq.Context(); updatedCtx != prepCtx {
		finalCtx = context.WithValue(updatedCtx, executionAuthRefreshContextKey{}, nil)
	}
	*req = *prepReq.WithContext(finalCtx)
	return errPrep
}

// PrepareHttpRequest injects provider credentials into the supplied HTTP request.
func (m *Manager) PrepareHttpRequest(ctx context.Context, auth *Auth, req *http.Request) error {
	if m == nil {
		return &Error{Code: "provider_not_found", Message: "manager is nil"}
	}
	if auth == nil {
		return &Error{Code: "auth_not_found", Message: "auth is nil"}
	}
	if req == nil {
		return &Error{Code: "invalid_request", Message: "http request is nil"}
	}
	if ctx != nil {
		*req = *req.WithContext(ctx)
	}
	providerKey := executorKeyFromAuth(auth)
	if providerKey == "" {
		return &Error{Code: "provider_not_found", Message: "auth provider is empty"}
	}
	exec := m.executorFor(providerKey)
	if exec == nil {
		return &Error{Code: "provider_not_found", Message: "executor not registered for provider: " + providerKey}
	}
	preparer, ok := exec.(RequestPreparer)
	if !ok || preparer == nil {
		return &Error{Code: "not_supported", Message: "executor does not support http request preparation"}
	}
	return m.prepareHTTPRequestWithExecutionAuthRefresh(req, auth, preparer)
}

// NewHttpRequest constructs a new HTTP request and injects provider credentials into it.
func (m *Manager) NewHttpRequest(ctx context.Context, auth *Auth, method, targetURL string, body []byte, headers http.Header) (*http.Request, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	method = strings.TrimSpace(method)
	if method == "" {
		method = http.MethodGet
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	httpReq, err := http.NewRequestWithContext(ctx, method, targetURL, reader)
	if err != nil {
		return nil, err
	}
	if headers != nil {
		httpReq.Header = headers.Clone()
	}
	if errPrepare := m.PrepareHttpRequest(ctx, auth, httpReq); errPrepare != nil {
		return nil, errPrepare
	}
	return httpReq, nil
}

// HttpRequest injects provider credentials into the supplied HTTP request and executes it.
func (m *Manager) HttpRequest(ctx context.Context, auth *Auth, req *http.Request) (*http.Response, error) {
	if m == nil {
		return nil, &Error{Code: "provider_not_found", Message: "manager is nil"}
	}
	if auth == nil {
		return nil, &Error{Code: "auth_not_found", Message: "auth is nil"}
	}
	if req == nil {
		return nil, &Error{Code: "invalid_request", Message: "http request is nil"}
	}
	providerKey := executorKeyFromAuth(auth)
	if providerKey == "" {
		return nil, &Error{Code: "provider_not_found", Message: "auth provider is empty"}
	}
	exec := m.executorFor(providerKey)
	if exec == nil {
		return nil, &Error{Code: "provider_not_found", Message: "executor not registered for provider: " + providerKey}
	}
	if ctx == nil {
		ctx = req.Context()
	}
	ctx = m.withCodexClientRequest(ctx, false, true, req.Header)
	return exec.HttpRequest(m.withExecutionAuthRefresh(ctx, executionAuthRefreshOptions{}), auth, req)
}

func ensureCanonicalSessionMetadata(metadata map[string]any, headers http.Header, payload []byte) map[string]any {
	if metadata != nil {
		if canonicalID, ok := metadata[cliproxyexecutor.CanonicalSessionIDMetadataKey].(string); ok && strings.TrimSpace(canonicalID) != "" {
			return metadata
		}
	}
	canonicalID := CanonicalSessionID(headers, payload, metadata)
	if canonicalID == "" {
		return metadata
	}
	out := make(map[string]any, len(metadata)+1)
	for k, v := range metadata {
		out[k] = v
	}
	out[cliproxyexecutor.CanonicalSessionIDMetadataKey] = canonicalID
	return out
}

func syncMetadataSessionToContext(ctx context.Context, metadata map[string]any) context.Context {
	if ctx == nil {
		return nil
	}
	canonicalID := ""
	if len(metadata) > 0 {
		canonicalID, _ = metadata[cliproxyexecutor.CanonicalSessionIDMetadataKey].(string)
		if canonicalID == "" {
			canonicalID, _ = metadata[cliproxyexecutor.LCPAffinitySessionIDMetadataKey].(string)
		}
		if canonicalID == "" {
			if execID, _ := metadata[cliproxyexecutor.ExecutionSessionMetadataKey].(string); execID != "" {
				execID = strings.TrimSpace(execID)
				if !strings.HasPrefix(execID, "execution:") {
					canonicalID = "execution:" + execID
				} else {
					canonicalID = execID
				}
			}
		}
		if canonicalID == "" {
			if derivedID, _ := metadata[cliproxyexecutor.DerivedSessionIDMetadataKey].(string); derivedID != "" {
				derivedID = strings.TrimSpace(derivedID)
				if !strings.HasPrefix(derivedID, "derived:") {
					canonicalID = "derived:" + derivedID
				} else {
					canonicalID = derivedID
				}
			}
		}
	}
	canonicalID = strings.TrimSpace(canonicalID)
	if canonicalID == "" {
		clientMeta := logging.GetClientRequestMetadata(ctx)
		if clientMeta.SessionID != "" || clientMeta.ParentSessionID != "" || clientMeta.NodeKind != "" || clientMeta.IsFork || clientMeta.IsCompaction {
			clientMeta.SessionID = ""
			clientMeta.ParentSessionID = ""
			clientMeta.NodeKind = ""
			clientMeta.IsFork = false
			clientMeta.IsCompaction = false
			ctx = logging.WithClientRequestMetadata(ctx, clientMeta)
		}
		return util.WithSessionID(ctx, "")
	}
	clientMeta := logging.GetClientRequestMetadata(ctx)
	clientMeta.SessionID = cliproxysession.BoundSessionIdentity(canonicalID)
	if parentID, ok := metadata[cliproxyexecutor.ParentSessionIDMetadataKey].(string); ok && strings.TrimSpace(parentID) != "" {
		clientMeta.ParentSessionID = cliproxysession.BoundSessionIdentity(strings.TrimSpace(parentID))
	} else {
		clientMeta.ParentSessionID = ""
	}
	if clientMeta.SessionID == clientMeta.ParentSessionID {
		clientMeta.ParentSessionID = ""
	}
	if nodeKind, ok := metadata[cliproxyexecutor.NodeKindMetadataKey].(string); ok && strings.TrimSpace(nodeKind) != "" {
		clientMeta.NodeKind = strings.TrimSpace(nodeKind)
	} else {
		clientMeta.NodeKind = ""
	}
	if isFork, ok := metadata[cliproxyexecutor.IsForkMetadataKey].(bool); ok {
		clientMeta.IsFork = isFork
	} else {
		clientMeta.IsFork = false
	}
	if isCompaction, ok := metadata[cliproxyexecutor.IsCompactionMetadataKey].(bool); ok {
		clientMeta.IsCompaction = isCompaction
	} else {
		clientMeta.IsCompaction = false
	}
	ctx = logging.WithClientRequestMetadata(ctx, clientMeta)
	return util.WithSessionID(ctx, clientMeta.SessionID)
}

func modelModalitiesContain(modalities []string, target string) bool {
	for _, modality := range modalities {
		if strings.EqualFold(strings.TrimSpace(modality), target) {
			return true
		}
	}
	return false
}

func modelSupportsTextProbeModalities(info *registry.ModelInfo) bool {
	if info == nil {
		return false
	}
	if len(info.SupportedInputModalities) > 0 && !modelModalitiesContain(info.SupportedInputModalities, "text") {
		return false
	}
	if len(info.SupportedOutputModalities) > 0 && !modelModalitiesContain(info.SupportedOutputModalities, "text") {
		return false
	}
	return true
}

func selectVerifyInferenceModel(models []*registry.ModelInfo) string {
	var nonThinking, zeroAllowed, firstText, textModalityFallback, fallback string
	for _, info := range models {
		if info == nil {
			continue
		}
		id := strings.TrimSpace(info.ID)
		if id == "" {
			continue
		}
		if fallback == "" {
			fallback = id
		}
		if !modelSupportsTextProbeModalities(info) {
			continue
		}
		lowerID := strings.ToLower(id)
		if strings.Contains(lowerID, "image") || strings.Contains(lowerID, "video") {
			if textModalityFallback == "" {
				textModalityFallback = id
			}
			continue
		}
		if firstText == "" {
			firstText = id
		}
		if info.Thinking == nil {
			if nonThinking == "" {
				nonThinking = id
			}
			continue
		}
		if info.Thinking.ZeroAllowed && zeroAllowed == "" {
			zeroAllowed = id
		}
	}
	switch {
	case nonThinking != "":
		return nonThinking
	case zeroAllowed != "":
		return zeroAllowed
	case firstText != "":
		return firstText
	case textModalityFallback != "":
		return textModalityFallback
	default:
		return fallback
	}
}

func resolveVerifyInferenceRouteModel(auth *Auth, provider, model string) (string, error) {
	if routeModel := strings.TrimSpace(model); routeModel != "" {
		return routeModel, nil
	}
	if auth != nil {
		if selected := selectVerifyInferenceModel(registry.GetGlobalRegistry().GetModelsForClient(auth.ID)); selected != "" {
			return selected, nil
		}
	}
	switch provider {
	case "codex", "openai":
		return "gpt-5", nil
	default:
		return "", &Error{
			Code:       "model_required",
			Message:    fmt.Sprintf("no registered models available for %s credential; specify a model or wait for model discovery", provider),
			HTTPStatus: http.StatusBadRequest,
		}
	}
}

func buildVerifyInferencePayload(provider, verifyModel string) []byte {
	doc := ojson.NewDocString(`{"model":"","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"ping"}]}],"store":false}`)
	_ = doc.Set("model", verifyModel)
	if provider == "codex" {
		// Codex upstreams reject integer max_output_tokens below 16, so the minimal
		// verification budget must sit at that floor. Other providers omit
		// max_output_tokens to avoid rejecting or truncating thinking models.
		_ = doc.Set("max_output_tokens", 16)
	}
	return doc.Bytes()
}

func verifyCancellationError(execCtx context.Context, auth *Auth, err error) error {
	if execCtx != nil {
		if errCtx := execCtx.Err(); errCtx != nil {
			return errCtx
		}
	}
	return claudeOAuthRequestCancellation(execCtx, auth, err)
}

func verifyCredentialSupersededError() *Error {
	return &Error{
		Code:       "credential_superseded",
		Message:    "credential was replaced during verification; re-run verification for the new credential",
		HTTPStatus: http.StatusConflict,
	}
}

func verifyCredentialRemovedError() *Error {
	return &Error{
		Code:       "auth_not_found",
		Message:    "credential was removed during verification",
		HTTPStatus: http.StatusConflict,
	}
}

// tryRefreshVerifyAuthAfterUnauthorized refreshes an account-pinned credential
// once after a 401 while fencing on both RegistrationEpoch and CredentialVersion
// so an external replacement with the same ID fails with 409 credential_superseded
// instead of retrying or verifying the replacement credential.
func (m *Manager) tryRefreshVerifyAuthAfterUnauthorized(ctx context.Context, auth *Auth, execErr error, alreadyTried bool, clientHeaders http.Header, credVersion, regEpoch uint64) (*Auth, bool, error) {
	if m == nil || auth == nil || execErr == nil {
		return auth, false, nil
	}
	if isRequestScopedError(execErr) || isRequestStopError(execErr) || isRequestTerminatedError(execErr) || isAntigravityTerminalPolicyStopError(auth.Provider, execErr) || isInvalidGrantError(execErr) || !isUnauthorizedError(execErr) {
		return auth, false, nil
	}
	if _, ruleMatched := matchRequestScopedErrorAction(auth, execErr, m.requestScopedErrorConfig(ctx)); ruleMatched {
		return auth, false, nil
	}
	if isAlternateTokenUnauthorizedError(execErr) || isUnclassifiedUnauthorizedError(execErr) || isTerminalUnauthorizedError(execErr) {
		return auth, false, nil
	}
	current, okCurrent := m.GetByID(auth.ID)
	if !okCurrent || current == nil {
		return nil, false, verifyCredentialRemovedError()
	}
	if current.RegistrationEpoch != regEpoch || current.CredentialVersion != credVersion {
		return current, false, verifyCredentialSupersededError()
	}
	failedToken := authAccessTokenForRequest(ctx, auth, clientHeaders)
	if alreadyTried || !authHasRefreshCredential(auth) || hasUnauthorizedAuthFailure(auth) {
		if failedToken != "" {
			m.markRejectedAccessToken(auth.ID, failedToken)
		}
		return auth, false, nil
	}
	log.Debugf("unauthorized response for %s (%s) during verification, refreshing credentials before retry", auth.Provider, auth.ID)
	refreshed, errRefresh := m.refreshAuthForRequestAtVersion(ctx, auth.ID, failedToken, regEpoch, credVersion)
	if errors.Is(errRefresh, errVerifyCredentialRemoved) {
		return nil, false, verifyCredentialRemovedError()
	}
	if errors.Is(errRefresh, errVerifyCredentialSuperseded) {
		latest, _ := m.GetByID(auth.ID)
		return latest, false, verifyCredentialSupersededError()
	}
	if errRefresh != nil || refreshed == nil {
		log.Debugf("credential refresh during verification failed for %s (%s): %v", auth.Provider, auth.ID, errRefresh)
		latest, okLatest := m.GetByID(auth.ID)
		if !okLatest || latest == nil {
			return nil, false, verifyCredentialRemovedError()
		}
		if latest.RegistrationEpoch != regEpoch || latest.CredentialVersion != credVersion {
			return latest, false, verifyCredentialSupersededError()
		}
		return auth, false, nil
	}
	if failedToken != "" && authAccessTokenForRequest(ctx, refreshed, clientHeaders) == failedToken && (refreshed.RejectedAccessToken == failedToken || refreshed.RejectedSIWCAccessToken == failedToken) {
		return auth, false, nil
	}
	return refreshed, true, nil
}

func (m *Manager) recordVerifyFailure(execCtx context.Context, auth *Auth, provider, stateModel, routeModel string, opts cliproxyexecutor.Options, accessToken string, credVersion, regEpoch, executionSeq uint64, err error) {
	rerr := resultErrorFromError(err)
	if rerr != nil {
		rerr.Message = sanitizeRenewalMessage(rerr.Message)
	}
	result := Result{
		AuthID:            auth.ID,
		AccountID:         auth.ConfiguredAccountID(),
		accountIDCaptured: true,
		Provider:          provider,
		Model:             stateModel,
		RouteModel:        routeModel,
		Success:           false,
		Error:             rerr,
		RetryAfter:        retryAfterFromError(err),
		CredentialScope:   isCredentialScopedError(err),
		Options:           opts,
		AccessToken:       accessToken,
		RefreshToken:      authRefreshToken(auth),
		CredentialVersion: credVersion,
		RegistrationEpoch: regEpoch,
		ExecutionSeq:      executionSeq,
	}
	m.ApplyRequestScopedErrorResult(execCtx, auth, err, &result)
	m.MarkResult(execCtx, result)
}

func (m *Manager) completeVerifyInferenceSuccess(execCtx context.Context, auth *Auth, provider, stateModel, routeModel string, opts cliproxyexecutor.Options, accessToken string, credVersion, regEpoch, executionSeq uint64, attemptStart time.Time) (*Auth, error) {
	appliedVerification := m.markResult(execCtx, Result{
		AuthID:            auth.ID,
		AccountID:         auth.ConfiguredAccountID(),
		accountIDCaptured: true,
		Provider:          provider,
		Model:             stateModel,
		RouteModel:        routeModel,
		Success:           true,
		CompletedResponse: true,
		OperatorVerify:    true,
		Options:           opts,
		startedAt:         attemptStart,
		AccessToken:       accessToken,
		RefreshToken:      authRefreshToken(auth),
		CredentialVersion: credVersion,
		RegistrationEpoch: regEpoch,
		ExecutionSeq:      executionSeq,
	})
	updated, okUpdated := m.GetByID(auth.ID)
	if !okUpdated || updated == nil {
		return nil, verifyCredentialRemovedError()
	}
	if updated.CredentialVersion != credVersion || updated.RegistrationEpoch != regEpoch {
		return updated, verifyCredentialSupersededError()
	}
	if !appliedVerification || !updated.InferenceVerified {
		return updated, &Error{
			Code:       "verification_not_applied",
			Message:    "upstream completed the verification request, but the credential is still cooling down or disabled; it was not marked verified",
			HTTPStatus: http.StatusConflict,
		}
	}
	return updated, nil
}

// VerifyInference performs an operator-triggered, account-pinned inference verification
// using an isolated session and minimal non-user prompt/token budget. It never falls back
// to another credential and requires a completed response before marking InferenceVerified.
func (m *Manager) VerifyInference(ctx context.Context, id, model string) (*Auth, error) {
	if m == nil {
		return nil, &Error{Code: "manager_unavailable", Message: "auth manager is not initialized", HTTPStatus: http.StatusServiceUnavailable}
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, &Error{Code: "invalid_request", Message: "auth id is required", HTTPStatus: http.StatusBadRequest}
	}
	auth, ok := m.GetByID(id)
	if !ok || auth == nil {
		return nil, &Error{Code: "auth_not_found", Message: "credential not found", HTTPStatus: http.StatusNotFound}
	}
	if auth.Disabled || auth.Status == StatusDisabled {
		return auth, &Error{Code: "auth_disabled", Message: "credential is disabled", HTTPStatus: http.StatusConflict}
	}
	if auth.RequiresSignIn {
		return auth, &Error{Code: "sign_in_required", Message: "credential requires sign-in before inference verification", HTTPStatus: http.StatusConflict}
	}
	provider := strings.ToLower(strings.TrimSpace(auth.Provider))
	executorKey := executorKeyFromAuth(auth)
	if executorKey == "" {
		executorKey = provider
	}
	m.mu.RLock()
	executor, okExec := m.executorLocked(executorKey)
	m.mu.RUnlock()
	if !okExec || executor == nil {
		return auth, &Error{Code: "executor_not_found", Message: "executor not registered for provider", HTTPStatus: http.StatusBadRequest}
	}

	routeModel, errModel := resolveVerifyInferenceRouteModel(auth, provider, model)
	if errModel != nil {
		return auth, errModel
	}
	verifyModel := routeModel
	if candidates, _, _, _ := m.executionModelCandidatesWithAlias(auth, routeModel); len(candidates) > 0 && strings.TrimSpace(candidates[0]) != "" {
		verifyModel = strings.TrimSpace(candidates[0])
	}
	stateModel := m.selectionModelKeyForAuth(auth, routeModel)
	if stateModel == "" {
		stateModel = canonicalModelKey(routeModel)
	}

	sessionID := fmt.Sprintf("verify-%s-%d", auth.ID, time.Now().UTC().UnixNano())
	payload := buildVerifyInferencePayload(provider, verifyModel)
	req := cliproxyexecutor.Request{
		Model:   verifyModel,
		Payload: payload,
	}
	opts := cliproxyexecutor.Options{
		Stream:          true,
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		ResponseFormat:  sdktranslator.FormatOpenAIResponse,
		OriginalRequest: payload,
		Headers:         http.Header{"X-Session-Id": {sessionID}},
		Metadata:        map[string]any{cliproxyexecutor.CanonicalSessionIDMetadataKey: sessionID},
	}

	baseCtx := ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	if errCtx := baseCtx.Err(); errCtx != nil {
		return auth, errCtx
	}
	baseCtx = m.WithAuthTransport(baseCtx, auth)
	execCtx := syncMetadataSessionToContext(m.newUpstreamAttemptContext(baseCtx), opts.Metadata)
	executionSeq := m.nextExecutionSeq()

	baseExecutor := executor
	accessToken := authAccessTokenForRequest(execCtx, auth, opts.Headers)
	credVersion := auth.CredentialVersion
	regEpoch := auth.RegistrationEpoch
	didRefreshOnUnauthorized := false

	for {
		preparedAuth, errPrepare := m.prepareRequestAuthAtVersion(execCtx, baseExecutor, auth, regEpoch, credVersion)
		if errPrepare == nil {
			if preparedAuth != nil {
				if preparedAuth.RegistrationEpoch != regEpoch {
					return preparedAuth, verifyCredentialSupersededError()
				}
				auth = preparedAuth
				accessToken = authAccessTokenForRequest(execCtx, auth, opts.Headers)
				credVersion = auth.CredentialVersion
				regEpoch = auth.RegistrationEpoch
			}
			break
		}
		if errors.Is(errPrepare, errVerifyCredentialRemoved) {
			return nil, verifyCredentialRemovedError()
		}
		if errors.Is(errPrepare, errVerifyCredentialSuperseded) {
			latest, _ := m.GetByID(auth.ID)
			return latest, verifyCredentialSupersededError()
		}
		if preparedAuth != nil && preparedAuth.RegistrationEpoch == regEpoch {
			auth = preparedAuth
			accessToken = authAccessTokenForRequest(execCtx, auth, opts.Headers)
			credVersion = auth.CredentialVersion
			regEpoch = auth.RegistrationEpoch
		}
		if errCancel := verifyCancellationError(execCtx, auth, errPrepare); errCancel != nil {
			updated, _ := m.GetByID(auth.ID)
			return updated, errCancel
		}
		if accessToken != "" {
			refreshed, okRefresh, errSuperseded := m.tryRefreshVerifyAuthAfterUnauthorized(newUpstreamAttemptContext(execCtx), auth, errPrepare, didRefreshOnUnauthorized, opts.Headers, credVersion, regEpoch)
			if errSuperseded != nil {
				return refreshed, errSuperseded
			}
			if okRefresh {
				auth = refreshed
				didRefreshOnUnauthorized = true
				execCtx = syncMetadataSessionToContext(m.newUpstreamAttemptContext(baseCtx), opts.Metadata)
				executionSeq = m.nextExecutionSeq()
				accessToken = authAccessTokenForRequest(execCtx, auth, opts.Headers)
				credVersion = auth.CredentialVersion
				regEpoch = auth.RegistrationEpoch
				continue
			}
		}
		if errCancel := verifyCancellationError(execCtx, auth, errPrepare); errCancel != nil {
			updated, _ := m.GetByID(auth.ID)
			return updated, errCancel
		}
		m.recordVerifyFailure(execCtx, auth, provider, stateModel, routeModel, opts, accessToken, credVersion, regEpoch, executionSeq, errPrepare)
		updated, _ := m.GetByID(auth.ID)
		return updated, errPrepare
	}
	executor = executorForAuth(baseExecutor, auth)

	var activeVerifyAuth atomic.Pointer[Auth]
	activeVerifyAuth.Store(auth)
	syncVerifyAuth := func() {
		if currentAuth := activeVerifyAuth.Load(); currentAuth != nil && currentAuth != auth {
			auth = currentAuth
			accessToken = authAccessTokenForRequest(execCtx, auth, opts.Headers)
			credVersion = auth.CredentialVersion
			regEpoch = auth.RegistrationEpoch
		}
	}
	verifyRefreshCtx := func(base context.Context) context.Context {
		return m.withExecutionAuthRefresh(base, executionAuthRefreshOptions{
			expectedEpoch:   regEpoch,
			expectedVersion: &credVersion,
			onAuthUpdated: func(updated *Auth) {
				if updated != nil {
					activeVerifyAuth.Store(updated.Clone())
				}
			},
		})
	}

	for {
		activeVerifyAuth.Store(auth)
		verifyStreamStart := time.Now()
		streamRes, errStream := executor.ExecuteStream(verifyRefreshCtx(execCtx), auth, req, opts)
		syncVerifyAuth()
		if errStream != nil {
			if errors.Is(errStream, errVerifyCredentialRemoved) {
				return nil, verifyCredentialRemovedError()
			}
			if errors.Is(errStream, errVerifyCredentialSuperseded) {
				latest, _ := m.GetByID(auth.ID)
				return latest, verifyCredentialSupersededError()
			}
			if errCancel := verifyCancellationError(execCtx, auth, errStream); errCancel != nil {
				updated, _ := m.GetByID(auth.ID)
				return updated, errCancel
			}
			rerr := resultErrorFromError(errStream)
			if rerr != nil && rerr.HTTPStatus == http.StatusNotImplemented {
				opts.Stream = false
				for {
					activeVerifyAuth.Store(auth)
					verifyExecStart := time.Now()
					resp, errExec := executor.Execute(verifyRefreshCtx(execCtx), auth, req, opts)
					syncVerifyAuth()
					if errExec != nil {
						if errors.Is(errExec, errVerifyCredentialRemoved) {
							return nil, verifyCredentialRemovedError()
						}
						if errors.Is(errExec, errVerifyCredentialSuperseded) {
							latest, _ := m.GetByID(auth.ID)
							return latest, verifyCredentialSupersededError()
						}
						if errCancel := verifyCancellationError(execCtx, auth, errExec); errCancel != nil {
							updated, _ := m.GetByID(auth.ID)
							return updated, errCancel
						}
						refreshed, okRefresh, errSuperseded := m.tryRefreshVerifyAuthAfterUnauthorized(newUpstreamAttemptContext(execCtx), auth, errExec, didRefreshOnUnauthorized, opts.Headers, credVersion, regEpoch)
						if errSuperseded != nil {
							return refreshed, errSuperseded
						}
						if okRefresh {
							auth = refreshed
							executor = executorForAuth(baseExecutor, auth)
							didRefreshOnUnauthorized = true
							execCtx = syncMetadataSessionToContext(m.newUpstreamAttemptContext(baseCtx), opts.Metadata)
							executionSeq = m.nextExecutionSeq()
							accessToken = authAccessTokenForRequest(execCtx, auth, opts.Headers)
							credVersion = auth.CredentialVersion
							regEpoch = auth.RegistrationEpoch
							continue
						}
						if errCancel := verifyCancellationError(execCtx, auth, errExec); errCancel != nil {
							updated, _ := m.GetByID(auth.ID)
							return updated, errCancel
						}
						m.recordVerifyFailure(execCtx, auth, provider, stateModel, routeModel, opts, accessToken, credVersion, regEpoch, executionSeq, errExec)
						updated, _ := m.GetByID(auth.ID)
						return updated, errExec
					}
					if errCancel := verifyCancellationError(execCtx, auth, nil); errCancel != nil {
						updated, _ := m.GetByID(auth.ID)
						return updated, errCancel
					}
					if resp.Incomplete || !isCompletedExecutionPayload(resp.Payload) {
						incompleteErr := &Error{Code: "incomplete_response", Message: "verification response did not complete", HTTPStatus: http.StatusBadGateway}
						updated, _ := m.GetByID(auth.ID)
						return updated, incompleteErr
					}
					return m.completeVerifyInferenceSuccess(execCtx, auth, provider, stateModel, routeModel, opts, accessToken, credVersion, regEpoch, executionSeq, verifyExecStart)
				}
			}
			refreshed, okRefresh, errSuperseded := m.tryRefreshVerifyAuthAfterUnauthorized(newUpstreamAttemptContext(execCtx), auth, errStream, didRefreshOnUnauthorized, opts.Headers, credVersion, regEpoch)
			if errSuperseded != nil {
				return refreshed, errSuperseded
			}
			if okRefresh {
				auth = refreshed
				executor = executorForAuth(baseExecutor, auth)
				didRefreshOnUnauthorized = true
				execCtx = syncMetadataSessionToContext(m.newUpstreamAttemptContext(baseCtx), opts.Metadata)
				executionSeq = m.nextExecutionSeq()
				accessToken = authAccessTokenForRequest(execCtx, auth, opts.Headers)
				credVersion = auth.CredentialVersion
				regEpoch = auth.RegistrationEpoch
				continue
			}
			if errCancel := verifyCancellationError(execCtx, auth, errStream); errCancel != nil {
				updated, _ := m.GetByID(auth.ID)
				return updated, errCancel
			}
			m.recordVerifyFailure(execCtx, auth, provider, stateModel, routeModel, opts, accessToken, credVersion, regEpoch, executionSeq, errStream)
			updated, _ := m.GetByID(auth.ID)
			return updated, errStream
		}

		var sawCompleted bool
		var sawIncomplete bool
		var completionTracker streamCompletionTracker
		var chunkErr error
		if streamRes != nil && streamRes.Chunks != nil {
		streamDrain:
			for {
				select {
				case <-execCtx.Done():
					discardStreamChunks(streamRes.Chunks)
					updated, _ := m.GetByID(auth.ID)
					return updated, execCtx.Err()
				case chunk, okChunk := <-streamRes.Chunks:
					if !okChunk {
						break streamDrain
					}
					if chunk.Err != nil && chunkErr == nil {
						chunkErr = chunk.Err
					}
					if chunk.Incomplete {
						sawIncomplete = true
					}
					if len(chunk.Payload) > 0 {
						comp, incomp := completionTracker.Observe(chunk.Payload)
						if comp {
							sawCompleted = true
						}
						if incomp {
							sawIncomplete = true
						}
					}
				}
			}
			if comp, incomp := completionTracker.Flush(); comp || incomp {
				if comp {
					sawCompleted = true
				}
				if incomp {
					sawIncomplete = true
				}
			}
		}
		if errCancel := verifyCancellationError(execCtx, auth, chunkErr); errCancel != nil {
			updated, _ := m.GetByID(auth.ID)
			return updated, errCancel
		}
		if chunkErr != nil {
			if !sawCompleted {
				refreshed, okRefresh, errSuperseded := m.tryRefreshVerifyAuthAfterUnauthorized(newUpstreamAttemptContext(execCtx), auth, chunkErr, didRefreshOnUnauthorized, opts.Headers, credVersion, regEpoch)
				if errSuperseded != nil {
					return refreshed, errSuperseded
				}
				if okRefresh {
					auth = refreshed
					executor = executorForAuth(baseExecutor, auth)
					didRefreshOnUnauthorized = true
					execCtx = syncMetadataSessionToContext(m.newUpstreamAttemptContext(baseCtx), opts.Metadata)
					executionSeq = m.nextExecutionSeq()
					accessToken = authAccessTokenForRequest(execCtx, auth, opts.Headers)
					credVersion = auth.CredentialVersion
					regEpoch = auth.RegistrationEpoch
					continue
				}
				if errCancel := verifyCancellationError(execCtx, auth, chunkErr); errCancel != nil {
					updated, _ := m.GetByID(auth.ID)
					return updated, errCancel
				}
			}
			m.recordVerifyFailure(execCtx, auth, provider, stateModel, routeModel, opts, accessToken, credVersion, regEpoch, executionSeq, chunkErr)
			updated, _ := m.GetByID(auth.ID)
			return updated, chunkErr
		}
		if !sawCompleted || sawIncomplete {
			incompleteErr := &Error{Code: "incomplete_response", Message: "verification stream ended without a completed response", HTTPStatus: http.StatusBadGateway}
			updated, _ := m.GetByID(auth.ID)
			return updated, incompleteErr
		}
		return m.completeVerifyInferenceSuccess(execCtx, auth, provider, stateModel, routeModel, opts, accessToken, credVersion, regEpoch, executionSeq, verifyStreamStart)
	}
}

func isCrossAccountFailoverAttempt(pickMeta map[string]any, attempted, refused map[string]struct{}, priorAttempted *requestAuthIDSet, authID string) bool {
	if pickMeta != nil {
		if flag, ok := pickMeta[cliproxyexecutor.CrossAccountFailoverMetadataKey].(bool); ok && flag {
			return true
		}
	}
	if priorAttempted.hasOtherThan(authID) {
		return true
	}
	for id := range attempted {
		if id != "" && id != authID {
			return true
		}
	}
	for id := range refused {
		if id != "" && id != authID {
			return true
		}
	}
	return false
}

func setCrossAccountFailoverMetadata(meta map[string]any) map[string]any {
	cloned := make(map[string]any, len(meta)+1)
	for k, v := range meta {
		cloned[k] = v
	}
	cloned[cliproxyexecutor.CrossAccountFailoverMetadataKey] = true
	return cloned
}
