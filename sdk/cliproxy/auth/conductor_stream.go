package auth

import (
	"bytes"
	"context"

	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginwire"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func discardStreamChunks(ch <-chan cliproxyexecutor.StreamChunk) {
	if ch == nil {
		return
	}
	go func() {
		for range ch {
		}
	}()
}

type streamBootstrapError struct {
	cause   error
	headers http.Header
	// attemptID identifies the upstream attempt marker this wrapper was
	// built from, so syncPreferredUpstreamError can tell a retry hint
	// refreshed for the same attempt apart from one raised by a different
	// credential attempt that surfaced an equal error value.
	attemptID uint64
}

func cloneHTTPHeader(headers http.Header) http.Header {
	if headers == nil {
		return nil
	}
	return headers.Clone()
}

func newStreamBootstrapError(err error, headers http.Header) error {
	if err == nil {
		return nil
	}
	upstreamAttempt := hasUpstreamExecutionAttempt(err)
	provider := upstreamAttemptProviderFromError(err)
	var marked *upstreamExecutionAttemptError
	attemptID := uint64(0)
	if errors.As(err, &marked) && marked != nil {
		attemptID = marked.attemptID
	}
	err = unwrapUpstreamExecutionAttempt(err)
	if existing, ok := err.(*streamBootstrapError); ok && existing != nil {
		// Already wrapped: refresh the captured headers when the caller
		// supplies a newer set, but never nest another wrapper.
		if headers != nil {
			existing.headers = cloneHTTPHeader(headers)
		}
		if upstreamAttempt {
			return markUpstreamExecutionAttemptWithProviderAndID(existing, provider, attemptID)
		}
		return existing
	}
	bootstrapErr := &streamBootstrapError{
		cause:     err,
		headers:   cloneHTTPHeader(headers),
		attemptID: attemptID,
	}
	if upstreamAttempt {
		return markUpstreamExecutionAttemptWithProviderAndID(bootstrapErr, provider, attemptID)
	}
	return bootstrapErr
}

func (e *streamBootstrapError) Error() string {
	if e == nil || e.cause == nil {
		return ""
	}
	return e.cause.Error()
}

func (e *streamBootstrapError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func (e *streamBootstrapError) Headers() http.Header {
	if e == nil {
		return nil
	}
	return cloneHTTPHeader(e.headers)
}

// streamHeaderError attaches upstream response headers to an error that must be
// returned directly (for example a request-fault bootstrap failure) without
// becoming a streamBootstrapError. It exposes Headers() so the error path can
// forward upstream diagnostic headers, while Unwrap preserves the original
// error classification and status.
type streamHeaderError struct {
	cause   error
	headers http.Header
}

func (e *streamHeaderError) Error() string {
	if e == nil || e.cause == nil {
		return ""
	}
	return e.cause.Error()
}

func (e *streamHeaderError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func (e *streamHeaderError) Headers() http.Header {
	if e == nil {
		return nil
	}
	return cloneHTTPHeader(e.headers)
}

func newStreamHeaderError(err error, headers http.Header) error {
	if err == nil {
		return nil
	}
	if headers == nil {
		return err
	}
	if existing, ok := err.(*streamHeaderError); ok && existing != nil {
		return &streamHeaderError{cause: existing.cause, headers: cloneHTTPHeader(headers)}
	}
	return &streamHeaderError{cause: err, headers: cloneHTTPHeader(headers)}
}

func streamErrorResult(headers http.Header, err error) *cliproxyexecutor.StreamResult {
	ch := make(chan cliproxyexecutor.StreamChunk, 1)
	ch <- cliproxyexecutor.StreamChunk{Err: err}
	close(ch)
	return &cliproxyexecutor.StreamResult{
		Headers: cloneHTTPHeader(headers),
		Chunks:  ch,
	}
}

func validateStreamResult(result *cliproxyexecutor.StreamResult, err error) (*cliproxyexecutor.StreamResult, error) {
	if err != nil {
		return result, err
	}
	if result == nil || result.Chunks == nil {
		return result, &Error{Code: "empty_stream", Message: "upstream stream has no source", Retryable: true}
	}
	return result, nil
}

func readStreamBootstrap(ctx context.Context, ch <-chan cliproxyexecutor.StreamChunk) ([]cliproxyexecutor.StreamChunk, bool, error) {
	if ch == nil {
		return nil, true, nil
	}
	sawIncomplete := false
	sawPairedTerminalError := false
	for {
		var (
			chunk cliproxyexecutor.StreamChunk
			ok    bool
		)
		if ctx != nil {
			// Prefer a chunk that is already available so an upstream error delivered together
			// with a context cancellation is not discarded.
			select {
			case chunk, ok = <-ch:
			default:
				select {
				case <-ctx.Done():
					return nil, false, ctx.Err()
				case chunk, ok = <-ch:
				}
			}
		} else {
			chunk, ok = <-ch
		}
		if !ok {
			return nil, true, nil
		}
		if chunk.Err != nil {
			return nil, false, chunk.Err
		}
		if len(chunk.Payload) == 0 {
			if chunk.Incomplete {
				sawIncomplete = true
			}
			if chunk.PairedTerminalError {
				sawPairedTerminalError = true
			}
			continue
		}
		if sawIncomplete {
			chunk.Incomplete = true
		}
		if sawPairedTerminalError {
			chunk.PairedTerminalError = true
		}
		return []cliproxyexecutor.StreamChunk{chunk}, false, nil
	}
}

// shouldRecordCanceledUpstreamError reports whether an upstream error should
// still be recorded when the request context was canceled while the executor
// was returning: errors carrying RetryAfter, terminal TOS_VIOLATION responses,
// and terminal revoked/invalid OAuth grant errors. Plain client cancellations
// without these markers return false.
func isCanceledTerminalGrantError(err error) bool {
	if err == nil || codex.IsRefreshPreSendError(err) {
		return false
	}
	if isAntigravityRevokedGrantError(err) {
		return true
	}
	code := strings.ToLower(strings.TrimSpace(errorCodeFromError(err)))
	if code == "invalid_grant" || code == antigravityTerminalOAuthGrantCode {
		return true
	}
	status := statusCodeFromError(err)
	if status != http.StatusUnauthorized && status != http.StatusBadRequest {
		return false
	}
	trimmed := strings.TrimSpace(err.Error())
	if trimmed == "" {
		return false
	}
	if strings.HasPrefix(trimmed, "{") && ojson.Valid(trimmed) {
		errField := ojson.Get(trimmed, "error")
		if errField.Exists() && errField.Type == ojson.String && strings.EqualFold(strings.TrimSpace(errField.String()), "invalid_grant") {
			return true
		}
	}
	if status == http.StatusUnauthorized {
		lower := strings.ToLower(trimmed)
		if lower == "invalid_grant" || strings.HasPrefix(lower, "invalid_grant:") || strings.HasPrefix(lower, "invalid_grant ") {
			return true
		}
	}
	return false
}

const (
	streamOutcomeNone int32 = iota
	streamOutcomeSuccess
	streamOutcomeFailure
)

func isConfirmedCanceledTerminalCredentialError(provider string, err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	return isTOSViolationErrorForProvider(provider, err) ||
		isCanceledTerminalGrantError(err)
}

func shouldRecordCanceledUpstreamError(provider string, err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if retryAfterFromError(err) != nil {
		return true
	}
	if statusCodeFromError(err) == http.StatusTooManyRequests && isCredentialScopedError(err) {
		return true
	}
	return isConfirmedCanceledTerminalCredentialError(provider, err)
}

// shouldRecordCanceledPairedTerminalError reports whether a StreamChunk.Err
// paired with an already-emitted error payload chunk should still be recorded
// when the downstream cancels in response to that error payload.
func shouldRecordCanceledPairedTerminalError(err error) bool {
	return err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
}

func shouldRecordCanceledStreamError(provider string, err error, pairedTerminalError bool) bool {
	if shouldRecordCanceledUpstreamError(provider, err) {
		return true
	}
	return pairedTerminalError && shouldRecordCanceledPairedTerminalError(err)
}

// recordCanceledUpstreamCooldown keeps an upstream-confirmed cooldown or
// terminal credential error (RetryAfter, 403 TOS_VIOLATION, or 401/400
// invalid_grant) when the request context was canceled while the executor was
// returning, for example because the downstream connection was closed in
// response to the same upstream error. Plain client cancellations are not
// recorded.
func (m *Manager) recordCanceledUpstreamCooldown(ctx context.Context, auth *Auth, provider, resultModel, routeModel string, opts cliproxyexecutor.Options, err error, ephemeral bool, executionSeq uint64) {
	m.recordCanceledUpstreamCooldownWithStateOnly(ctx, auth, provider, resultModel, routeModel, opts, err, ephemeral, executionSeq, false)
}

func (m *Manager) recordCanceledUpstreamCooldownWithStateOnly(ctx context.Context, auth *Auth, provider, resultModel, routeModel string, opts cliproxyexecutor.Options, err error, ephemeral bool, executionSeq uint64, stateOnly bool) {
	if m == nil || auth == nil || !shouldRecordCanceledUpstreamError(provider, err) {
		return
	}
	m.recordCanceledUpstreamFailureWithStateOnly(ctx, auth, provider, resultModel, routeModel, opts, err, ephemeral, executionSeq, stateOnly)
}

func (m *Manager) recordCanceledUpstreamFailureWithStateOnly(ctx context.Context, auth *Auth, provider, resultModel, routeModel string, opts cliproxyexecutor.Options, err error, ephemeral bool, executionSeq uint64, stateOnly bool) {
	if m == nil || auth == nil || err == nil {
		return
	}
	retryAfter := retryAfterFromError(err)
	action, okAction := matchRequestScopedErrorAction(auth, err, m.requestScopedErrorConfig(ctx))
	result := Result{AuthID: auth.ID, AccountID: auth.ConfiguredAccountID(), accountIDCaptured: true, Provider: provider, Model: resultModel, RouteModel: routeModel, Success: false, Error: resultErrorFromError(err), Options: opts, RetryAfter: retryAfter, AccessToken: authAccessTokenForRequest(ctx, auth, opts.Headers), CredentialVersion: auth.CredentialVersion, RegistrationEpoch: auth.RegistrationEpoch, ExecutionSeq: executionSeq, stateOnly: stateOnly}
	result.CredentialScope = isCredentialScopedError(err)
	applyRequestScopedActionToResult(err, action, okAction, &result)
	m.recordExecutionResult(context.WithoutCancel(ctx), result, auth, ephemeral)
}

// drainCanceledStreamChunks synchronously inspects any chunks already buffered
// in ch and then asynchronously drains remaining chunks until ch closes,
// recording at most one canceled upstream error guarded by outcomeState.
// If post-terminal reconciliation already recorded streamOutcomeSuccess before
// a confirmed terminal credential error (403 TOS_VIOLATION / 401 invalid_grant)
// arrived during teardown lag, the terminal credential error is applied as a
// state-only credential update so the credential is disabled/revoked without
// counting a second upstream execution or emitting a duplicate OnResult hook.
// When pairedTerminalError is true (or a drained chunk carries PairedTerminalError),
// a paired non-cancellation StreamChunk.Err is also preserved so post-error
// client cancellation cannot drop failure accounting.
// It returns true when an already-buffered error was recorded synchronously.
func (m *Manager) drainCanceledStreamChunks(
	ctx context.Context,
	auth *Auth,
	resolveAuth func() *Auth,
	provider, resultModel, routeModel string,
	opts cliproxyexecutor.Options,
	ephemeral bool,
	executionSeq uint64,
	ch <-chan cliproxyexecutor.StreamChunk,
	outcomeState *atomic.Int32,
	pairedTerminalError bool,
) bool {
	if ch == nil {
		return false
	}
	if outcomeState != nil && outcomeState.Load() == streamOutcomeFailure {
		discardStreamChunks(ch)
		return false
	}
	tryRecord := func(err error, allowPaired bool) bool {
		if err == nil || !shouldRecordCanceledStreamError(provider, err, allowPaired) {
			return false
		}
		recordSeq := executionSeq
		stateOnly := false
		if outcomeState != nil {
			if !outcomeState.CompareAndSwap(streamOutcomeNone, streamOutcomeFailure) {
				if !isConfirmedCanceledTerminalCredentialError(provider, err) || !outcomeState.CompareAndSwap(streamOutcomeSuccess, streamOutcomeFailure) {
					return false
				}
				stateOnly = true
				recordSeq = m.nextExecutionSeq()
			}
		}
		active := auth
		if resolveAuth != nil {
			if latest := resolveAuth(); latest != nil {
				active = latest
			}
		}
		m.recordCanceledUpstreamFailureWithStateOnly(ctx, active, provider, resultModel, routeModel, opts, err, ephemeral, recordSeq, stateOnly)
		return true
	}
	for {
		select {
		case chunk, ok := <-ch:
			if !ok {
				return false
			}
			if chunk.PairedTerminalError {
				pairedTerminalError = true
			}
			if tryRecord(chunk.Err, pairedTerminalError) {
				discardStreamChunks(ch)
				return true
			}
		default:
			allowPaired := pairedTerminalError
			go func() {
				for chunk := range ch {
					if chunk.PairedTerminalError {
						allowPaired = true
					}
					if tryRecord(chunk.Err, allowPaired) {
						for range ch {
						}
						return
					}
				}
			}()
			return false
		}
	}
}

func (m *Manager) wrapStreamResult(ctx context.Context, auth *Auth, provider, resultModel, routeModel string, headers http.Header, buffered []cliproxyexecutor.StreamChunk, remaining <-chan cliproxyexecutor.StreamChunk, aliasResult OAuthModelAliasResult, ephemeralResult bool, opts cliproxyexecutor.Options, executionSeq uint64) *cliproxyexecutor.StreamResult {
	return m.wrapStreamResultWithCancel(ctx, auth, provider, resultModel, routeModel, headers, buffered, remaining, aliasResult, ephemeralResult, opts, executionSeq, nil)
}

func (m *Manager) wrapStreamResultWithCancel(ctx context.Context, auth *Auth, provider, resultModel, routeModel string, headers http.Header, buffered []cliproxyexecutor.StreamChunk, remaining <-chan cliproxyexecutor.StreamChunk, aliasResult OAuthModelAliasResult, ephemeralResult bool, opts cliproxyexecutor.Options, executionSeq uint64, cancelAttempt context.CancelFunc) *cliproxyexecutor.StreamResult {
	return m.wrapStreamResultWithCancelAndAuthResolver(ctx, auth, nil, provider, resultModel, routeModel, headers, buffered, remaining, aliasResult, ephemeralResult, opts, executionSeq, time.Time{}, cancelAttempt)
}

func (m *Manager) wrapStreamResultWithCancelAndAuthResolver(ctx context.Context, auth *Auth, resolveAuth func() *Auth, provider, resultModel, routeModel string, headers http.Header, buffered []cliproxyexecutor.StreamChunk, remaining <-chan cliproxyexecutor.StreamChunk, aliasResult OAuthModelAliasResult, ephemeralResult bool, opts cliproxyexecutor.Options, executionSeq uint64, attemptStart time.Time, cancelAttempt context.CancelFunc) *cliproxyexecutor.StreamResult {
	ctx = m.withCodexClientRequest(ctx, isOpenAIImageExecutionOptions(opts), false, opts.Headers)
	currentAuth := func() *Auth {
		if resolveAuth != nil {
			if latest := resolveAuth(); latest != nil {
				return latest
			}
		}
		return auth
	}
	// Only trim this handoff copy. The caller still owns the full request for
	// bootstrap retries, and affinity, Home and SDK consumers may need it at EOF.
	if provider == "codex" && opts.SourceFormat == sdktranslator.FormatOpenAIResponse && !ephemeralResult &&
		len(opts.OriginalRequest) > 0 && isBuiltInSelector(m.Selector()) && m.ResultPolicy() == nil {
		if snapshot := m.hook.snapshotWithoutOriginal(); snapshot != nil {
			ctx = context.WithValue(ctx, streamResultSnapshotKey{}, snapshot)
			opts.OriginalRequest = nil
		}
	}
	// Codex client detection is already snapshotted onto ctx above so the stream
	// goroutine never reads reused request headers or gin.Context.
	currentAccessToken := func(a *Auth) string {
		return authAccessTokenForRequest(ctx, a)
	}
	out := make(chan cliproxyexecutor.StreamChunk)
	streamStart := time.Now()
	if attemptStart.IsZero() {
		attemptStart = streamStart
	}
	go func() {
		var failed bool
		var sawCompleted bool
		var sawIncomplete bool
		var sawPairedTerminalError bool
		var completionTracker streamCompletionTracker
		var recordedSuccess bool
		var outcomeState atomic.Int32
		recordSuccess := func() {
			if failed || recordedSuccess || !outcomeState.CompareAndSwap(streamOutcomeNone, streamOutcomeSuccess) {
				return
			}
			recordedSuccess = true
			recordCtx := ctx
			if recordCtx != nil && recordCtx.Err() != nil {
				recordCtx = context.WithoutCancel(recordCtx)
			}
			active := currentAuth()
			m.recordExecutionResult(recordCtx, Result{AuthID: active.ID, AccountID: active.ConfiguredAccountID(), accountIDCaptured: true, Provider: provider, Model: resultModel, RouteModel: routeModel, Success: true, CompletedResponse: sawCompleted && !sawIncomplete, Options: opts, startedAt: attemptStart, AccessToken: currentAccessToken(active), CredentialVersion: active.CredentialVersion, RegistrationEpoch: active.RegistrationEpoch, ExecutionSeq: executionSeq}, active, ephemeralResult)
		}
		defer func() {
			if failed || sawPairedTerminalError || recordedSuccess || ctx == nil || (!sawCompleted && !sawIncomplete) {
				return
			}
			if !errors.Is(ctx.Err(), context.Canceled) {
				return
			}
			// Reconcile early post-terminal cancellation (when downstream acknowledged
			// delivery with nil after response.completed or response.incomplete) so
			// credential/Home execution accounting matches the normal EOF path while
			// keeping CompletedResponse false for incomplete terminals.
			if deliveryErr, tracked := coreusage.WaitStreamDelivery(ctx); tracked && deliveryErr == nil {
				recordSuccess()
			}
		}()
		defer close(out)
		if cancelAttempt != nil {
			defer cancelAttempt()
		}
		forward := true
		var rewriter *StreamRewriter
		if aliasResult.ForceMapping && strings.TrimSpace(aliasResult.OriginalAlias) != "" {
			rewriter = NewStreamRewriter(StreamRewriteOptions{RewriteModel: aliasResult.OriginalAlias})
		}
		emit := func(chunk cliproxyexecutor.StreamChunk) bool {
			if chunk.Err != nil && !failed {
				if ctxErr := ctx.Err(); ctxErr != nil {
					if shouldRecordCanceledStreamError(provider, chunk.Err, sawPairedTerminalError) {
						if outcomeState.CompareAndSwap(streamOutcomeNone, streamOutcomeFailure) {
							m.recordCanceledUpstreamFailureWithStateOnly(ctx, currentAuth(), provider, resultModel, routeModel, opts, chunk.Err, ephemeralResult, executionSeq, false)
						}
						failed = true
						return false
					}
					if !isRequestScopedError(chunk.Err) {
						failed = true
						return false
					}
				}
				failed = true
				active := currentAuth()
				entry := logEntryWithRequestID(ctx)
				warnLogUpstreamFailure(ctx, entry, provider, resultModel, active, time.Since(streamStart), chunk.Err)
				rerr := resultErrorFromError(chunk.Err)
				action, okAction := matchRequestScopedErrorAction(active, chunk.Err, m.requestScopedErrorConfig(ctx))
				result := Result{AuthID: active.ID, AccountID: active.ConfiguredAccountID(), accountIDCaptured: true, Provider: provider, Model: resultModel, RouteModel: routeModel, Success: false, Error: rerr, Options: opts, AccessToken: currentAccessToken(active), CredentialVersion: active.CredentialVersion, RegistrationEpoch: active.RegistrationEpoch, ExecutionSeq: executionSeq}
				result.RetryAfter = retryAfterFromError(chunk.Err)
				result.CredentialScope = isCredentialScopedError(chunk.Err)
				applyRequestScopedActionToResult(chunk.Err, action, okAction, &result)
				if outcomeState.CompareAndSwap(streamOutcomeNone, streamOutcomeFailure) {
					m.recordExecutionResult(ctx, result, active, ephemeralResult)
				}
				poolProviders := routeProvidersFromContext(ctx)
				if len(poolProviders) == 0 && strings.TrimSpace(provider) != "" {
					poolProviders = []string{provider}
				}
				poolModel := routeModel
				if strings.TrimSpace(poolModel) == "" {
					poolModel = resultModel
				}
				chunk.Err = m.AnnotateMidStreamOverloadRetryAfter(ctx, poolProviders, poolModel, opts, active.ID, chunk.Err)
				if !shouldSkipCredentialCooldown(result.Error) {
					chunk.Err = m.ReconcilePoolCooldownTerminalError(ctx, poolProviders, poolModel, opts, active.ID, chunk.Err)
				}
				if okAction && !isRequestTerminatedError(chunk.Err) {
					if isRequestScopedStop(action, okAction) {
						if !isRequestStopError(chunk.Err) && !isAntigravityTerminalPolicyStopError(provider, chunk.Err) {
							chunk.Err = wrapRequestStopError(chunk.Err)
						}
					} else if shouldWrapRequestScopedContinueError(provider, chunk.Err, action, okAction) {
						chunk.Err = wrapRequestScopedContinueError(chunk.Err)
					}
				}
			}
			if !forward {
				return false
			}
			if chunk.Err != nil {
				if session := continuitySessionFromContext(ctx); session != nil {
					session.setLastStreamProvider(provider)
				}
				if ctx == nil {
					out <- chunk
					if cancelAttempt != nil {
						cancelAttempt()
					}
					forward = false
					return true
				}
				select {
				case <-ctx.Done():
					forward = false
					return false
				case out <- chunk:
					if cancelAttempt != nil {
						cancelAttempt()
					}
					forward = false
					return true
				}
			}
			if chunk.Incomplete {
				sawIncomplete = true
			}
			if chunk.PairedTerminalError {
				sawPairedTerminalError = true
			}
			if len(chunk.Payload) == 0 {
				return true
			}
			completedChunk, incompleteChunk := completionTracker.Observe(chunk.Payload)
			if completedChunk {
				sawCompleted = true
			}
			if incompleteChunk {
				sawIncomplete = true
			}
			payload := rewriteForceMappedStreamChunk(rewriter, chunk.Payload)
			if len(payload) == 0 {
				return true
			}
			chunk.Payload = payload
			if ctx == nil {
				out <- chunk
				return true
			}
			select {
			case <-ctx.Done():
				forward = false
				return false
			case out <- chunk:
				return true
			}
		}
		drainCanceledRemaining := func() {
			if cancelAttempt != nil {
				cancelAttempt()
			}
			if remaining == nil {
				return
			}
			if failed || outcomeState.Load() == streamOutcomeFailure {
				discardStreamChunks(remaining)
				return
			}
			if m.drainCanceledStreamChunks(ctx, auth, resolveAuth, provider, resultModel, routeModel, opts, ephemeralResult, executionSeq, remaining, &outcomeState, sawPairedTerminalError) {
				failed = true
			}
		}
		for i, chunk := range buffered {
			if !forward {
				break
			}
			if ok := emit(chunk); !ok {
				if !failed {
					for _, rem := range buffered[i+1:] {
						if rem.PairedTerminalError {
							sawPairedTerminalError = true
						}
						if rem.Err != nil && shouldRecordCanceledStreamError(provider, rem.Err, sawPairedTerminalError) {
							if outcomeState.CompareAndSwap(streamOutcomeNone, streamOutcomeFailure) {
								m.recordCanceledUpstreamFailureWithStateOnly(ctx, currentAuth(), provider, resultModel, routeModel, opts, rem.Err, ephemeralResult, executionSeq, false)
							}
							failed = true
							break
						}
					}
				}
				drainCanceledRemaining()
				return
			}
		}
		for {
			var (
				chunk cliproxyexecutor.StreamChunk
				open  bool
			)
			if ctx != nil {
				// Prefer a chunk that is already available so an upstream error delivered
				// together with cancellation can still record its RetryAfter or terminal state.
				select {
				case chunk, open = <-remaining:
				default:
					select {
					case <-ctx.Done():
						drainCanceledRemaining()
						return
					case chunk, open = <-remaining:
					}
				}
			} else {
				chunk, open = <-remaining
			}
			if !open {
				break
			}
			if !forward {
				continue
			}
			if ok := emit(chunk); !ok {
				drainCanceledRemaining()
				return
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
		if forward {
			tail := finishForceMappedStreamChunks(rewriter)
			rewriter = nil
			if len(tail) > 0 {
				tailChunk := cliproxyexecutor.StreamChunk{Payload: tail}
				if !emit(tailChunk) {
					return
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
		}
		if !failed && (ctx == nil || ctx.Err() == nil) {
			recordSuccess()
		}
	}()
	return &cliproxyexecutor.StreamResult{Headers: headers, Chunks: out}
}

// streamCompletionTracker buffers partial SSE/JSON lines across chunk boundaries
// so completion and incomplete markers split across chunks are still recognized.
type streamCompletionTracker struct {
	lineBuf []byte
}

func (s *streamCompletionTracker) Observe(payload []byte) (completed, incomplete bool) {
	if len(payload) == 0 {
		return false, false
	}
	if len(s.lineBuf) == 0 && payload[len(payload)-1] == '\n' {
		return streamPayloadCompletionFlags(payload)
	}
	s.lineBuf = append(s.lineBuf, payload...)
	for {
		idx := bytes.IndexByte(s.lineBuf, '\n')
		if idx < 0 {
			break
		}
		line := s.lineBuf[:idx+1]
		s.lineBuf = s.lineBuf[idx+1:]
		comp, incomp := streamPayloadCompletionFlags(line)
		if comp {
			completed = true
		}
		if incomp {
			incomplete = true
		}
	}
	if len(s.lineBuf) > 0 {
		trimmed := bytes.TrimSpace(s.lineBuf)
		data := trimmed
		if bytes.HasPrefix(data, []byte("data:")) {
			data = bytes.TrimSpace(bytes.TrimPrefix(data, []byte("data:")))
		}
		if len(data) >= 2 && data[0] == '{' && data[len(data)-1] == '}' && json.Valid(data) {
			comp, incomp := jsonObjectCompletionFlags(data)
			if comp {
				completed = true
			}
			if incomp {
				incomplete = true
			}
			s.lineBuf = nil
			return completed, incomplete
		}
		const maxLineBuf = 1 << 20
		if !mayBeCompletionLinePrefix(s.lineBuf) || len(s.lineBuf) > maxLineBuf {
			s.lineBuf = nil
		}
	}
	return completed, incomplete
}

func mayBeCompletionLinePrefix(buf []byte) bool {
	trimmed := bytes.TrimSpace(buf)
	if len(trimmed) == 0 {
		return false
	}
	if trimmed[0] == '{' {
		return true
	}
	const dataPrefix = "data:"
	if len(trimmed) < len(dataPrefix) {
		return bytes.HasPrefix([]byte(dataPrefix), trimmed)
	}
	if !bytes.HasPrefix(trimmed, []byte(dataPrefix)) {
		return false
	}
	rest := bytes.TrimSpace(trimmed[len(dataPrefix):])
	return len(rest) == 0 || rest[0] == '{'
}

func (s *streamCompletionTracker) Flush() (completed, incomplete bool) {
	if len(s.lineBuf) == 0 {
		return false, false
	}
	rem := s.lineBuf
	s.lineBuf = nil
	return streamPayloadCompletionFlags(rem)
}

func streamPayloadCompletionFlags(payload []byte) (completed, incomplete bool) {
	if len(payload) == 0 {
		return false, false
	}
	for _, rawLine := range bytes.Split(payload, []byte("\n")) {
		line := bytes.TrimSpace(rawLine)
		if len(line) == 0 || bytes.HasPrefix(line, []byte(":")) || bytes.HasPrefix(line, []byte("event:")) || bytes.HasPrefix(line, []byte("id:")) || bytes.HasPrefix(line, []byte("retry:")) {
			continue
		}
		data := line
		if bytes.HasPrefix(line, []byte("data:")) {
			data = bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
		}
		if bytes.Equal(data, []byte("[DONE]")) {
			continue
		}
		if len(data) < 2 || data[0] != '{' || data[len(data)-1] != '}' {
			continue
		}
		comp, incomp := jsonObjectCompletionFlags(data)
		if comp {
			completed = true
		}
		if incomp {
			incomplete = true
		}
	}
	return completed, incomplete
}

// anthropicStopReasonFlags classifies an Anthropic stop_reason value with the
// same allow/deny semantics for both streaming message_delta events and
// non-streaming message payloads.
func anthropicStopReasonFlags(stopReason string) (completed, incomplete bool) {
	switch strings.ToLower(strings.TrimSpace(stopReason)) {
	case "max_tokens", "stopsequencemaxtokens", "refusal", "model_context_window_exceeded", "pause_turn":
		return false, true
	case "end_turn", "stop_sequence", "tool_use":
		return true, false
	}
	return false, false
}

// geminiCandidatesCompletionFlags inspects a Gemini/Antigravity candidates slice
// and classifies terminal finishReason values as completed or incomplete.
func geminiCandidatesCompletionFlags(candidates []any) (completed, incomplete bool) {
	for _, item := range candidates {
		cand, okCand := item.(map[string]any)
		if !okCand {
			continue
		}
		fr, okFR := cand["finishReason"].(string)
		if !okFR {
			continue
		}
		switch strings.ToUpper(strings.TrimSpace(fr)) {
		case "MAX_TOKENS",
			"SAFETY",
			"RECITATION",
			"OTHER",
			"MALFORMED_FUNCTION_CALL",
			"UNEXPECTED_TOOL_CALL",
			"MALFORMED_RESPONSE",
			"PROHIBITED_CONTENT",
			"BLOCKLIST",
			"SPII",
			"IMAGE_SAFETY",
			"LANGUAGE",
			"NO_IMAGE":
			incomplete = true
		case "STOP":
			completed = true
		}
	}
	return completed, incomplete
}

func isInteractionsIncompleteFinishReason(finishReason string) bool {
	switch strings.ToLower(strings.TrimSpace(finishReason)) {
	case "length", "max_tokens", "max_output_tokens", "content_filter", "safety", "recitation":
		return true
	}
	return false
}

func jsonObjectCompletionFlags(rawJSON []byte) (completed, incomplete bool) {
	return jsonObjectCompletionFlagsWithInteractions(rawJSON, true)
}

func jsonObjectCompletionFlagsWithInteractions(rawJSON []byte, includeInteractionsSSE bool) (completed, incomplete bool) {
	var obj map[string]any
	if err := json.Unmarshal(rawJSON, &obj); err != nil || len(obj) == 0 {
		return false, false
	}
	if obj["error"] != nil {
		return false, true
	}
	eventType, _ := obj["type"].(string)
	eventType = strings.TrimSpace(eventType)
	usedEventTypeField := false
	if includeInteractionsSSE && eventType == "" {
		if interactionEventType, ok := obj["event_type"].(string); ok {
			eventType = strings.TrimSpace(interactionEventType)
			usedEventTypeField = eventType != ""
		}
	}
	status, _ := obj["status"].(string)
	status = strings.ToLower(strings.TrimSpace(status))
	respObj, hasRespObj := obj["response"].(map[string]any)
	if hasRespObj {
		if respObj["error"] != nil || respObj["incomplete_details"] != nil {
			incomplete = true
		}
		if respStatus, _ := respObj["status"].(string); strings.TrimSpace(respStatus) != "" {
			status = strings.ToLower(strings.TrimSpace(respStatus))
		}
	}
	isInteraction := false
	if includeInteractionsSSE {
		if obj["incomplete_details"] != nil {
			incomplete = true
		}
		objectType, _ := obj["object"].(string)
		objectType = strings.ToLower(strings.TrimSpace(objectType))
		interactionObj, hasInteractionObj := obj["interaction"].(map[string]any)
		isInteraction = hasInteractionObj || objectType == "interaction"
		if hasInteractionObj {
			if interactionObj["error"] != nil || interactionObj["incomplete_details"] != nil {
				incomplete = true
			}
			if interactionStatus, _ := interactionObj["status"].(string); strings.TrimSpace(interactionStatus) != "" {
				status = strings.ToLower(strings.TrimSpace(interactionStatus))
			}
			if fr, okFR := interactionObj["finish_reason"].(string); okFR && isInteractionsIncompleteFinishReason(fr) {
				incomplete = true
			}
		}
		if isInteraction || strings.HasPrefix(eventType, "interaction.") || (usedEventTypeField && eventType == "finish") {
			if fr, okFR := obj["finish_reason"].(string); okFR && isInteractionsIncompleteFinishReason(fr) {
				incomplete = true
			}
		}
	}
	switch status {
	case "incomplete", "failed", "cancelled", "canceled":
		return false, true
	case "completed", "requires_action":
		if isInteraction {
			completed = true
		}
	}
	switch eventType {
	case "response.incomplete", "response.failed", "response.cancelled", "response.canceled", "error":
		return false, true
	case "interaction.incomplete", "interaction.failed", "interaction.cancelled", "interaction.canceled":
		if includeInteractionsSSE {
			return false, true
		}
	case "response.completed", "response.done", "message_stop":
		if status == "" || status == "completed" {
			return true, incomplete
		}
		return false, true
	case "interaction.completed", "interaction.complete", "interaction.done":
		if includeInteractionsSSE {
			if status == "" || status == "completed" || status == "requires_action" {
				return true, incomplete
			}
			return false, true
		}
	case "finish":
		if includeInteractionsSSE && usedEventTypeField {
			if status == "" || status == "completed" || status == "requires_action" {
				return true, incomplete
			}
			return false, true
		}
	case "message_delta":
		if deltaObj, ok := obj["delta"].(map[string]any); ok {
			if sr, okSR := deltaObj["stop_reason"].(string); okSR {
				deltaCompleted, deltaIncomplete := anthropicStopReasonFlags(sr)
				if deltaIncomplete {
					incomplete = true
				}
				if deltaCompleted {
					completed = true
				}
			}
		}
	}
	if choices, ok := obj["choices"].([]any); ok {
		for _, item := range choices {
			choice, okChoice := item.(map[string]any)
			if !okChoice {
				continue
			}
			fr, okFR := choice["finish_reason"].(string)
			if !okFR {
				continue
			}
			switch strings.ToLower(strings.TrimSpace(fr)) {
			case "length", "content_filter":
				incomplete = true
			case "stop", "tool_calls", "function_call", "end_turn":
				completed = true
			}
		}
	}
	if candidates, ok := obj["candidates"].([]any); ok {
		candCompleted, candIncomplete := geminiCandidatesCompletionFlags(candidates)
		if candCompleted {
			completed = true
		}
		if candIncomplete {
			incomplete = true
		}
	}
	if hasRespObj {
		if candidates, ok := respObj["candidates"].([]any); ok {
			candCompleted, candIncomplete := geminiCandidatesCompletionFlags(candidates)
			if candCompleted {
				completed = true
			}
			if candIncomplete {
				incomplete = true
			}
		}
	}
	return completed, incomplete
}

func isCompletedExecutionPayload(payload []byte) bool {
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) < 2 || trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
		return false
	}
	var obj map[string]any
	if err := json.Unmarshal(trimmed, &obj); err != nil || len(obj) == 0 {
		return false
	}
	if obj["error"] != nil || obj["incomplete_details"] != nil {
		return false
	}
	comp, incomp := jsonObjectCompletionFlagsWithInteractions(trimmed, false)
	if incomp {
		return false
	}
	if comp {
		return true
	}
	status, _ := obj["status"].(string)
	status = strings.ToLower(strings.TrimSpace(status))
	if respObj, ok := obj["response"].(map[string]any); ok {
		if respObj["error"] != nil || respObj["incomplete_details"] != nil {
			return false
		}
		if respStatus, _ := respObj["status"].(string); strings.TrimSpace(respStatus) != "" {
			status = strings.ToLower(strings.TrimSpace(respStatus))
		}
	}
	switch status {
	case "incomplete", "failed", "cancelled", "canceled", "in_progress", "queued":
		return false
	case "completed":
		return true
	}
	if objType, _ := obj["type"].(string); strings.TrimSpace(objType) == "message" {
		if stopReason, ok := obj["stop_reason"].(string); ok {
			msgCompleted, msgIncomplete := anthropicStopReasonFlags(stopReason)
			if msgIncomplete {
				return false
			}
			if msgCompleted {
				return true
			}
		}
	}
	if output, ok := obj["output"].([]any); ok && len(output) > 0 && status == "" {
		return true
	}
	return false
}

func (m *Manager) executeStreamWithModelPool(ctx context.Context, executor ProviderExecutor, auth *Auth, provider string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, routeModel, executionModel string, execModels []string, pooled bool, aliasResult OAuthModelAliasResult, routing *apiKeyModelRoutingSnapshot, allowRetry bool, ephemeralResult bool) (*cliproxyexecutor.StreamResult, error) {
	return m.executeStreamWithModelPoolAndAttemptHook(ctx, executor, auth, provider, req, opts, routeModel, executionModel, execModels, pooled, aliasResult, routing, allowRetry, ephemeralResult, nil)
}

func (m *Manager) executeStreamWithModelPoolAndAttemptHook(ctx context.Context, executor ProviderExecutor, auth *Auth, provider string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, routeModel, executionModel string, execModels []string, pooled bool, aliasResult OAuthModelAliasResult, routing *apiKeyModelRoutingSnapshot, allowRetry bool, ephemeralResult bool, onUpstreamAttempt func(*Auth)) (*cliproxyexecutor.StreamResult, error) {
	if executor == nil {
		return nil, &Error{Code: "executor_not_found", Message: "executor not registered"}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	executor = executorForAuth(executor, auth)
	baseCtx := contextWithRequestedModelAlias(ctx, opts, routeModel)
	var lastErr error
	var upstreamErr error
	didRefreshOnUnauthorized := false
	for idx, execModel := range execModels {
		execCtx := withUpstreamAttemptProvider(m.newUpstreamAttemptContext(baseCtx), provider)
		resultModel := m.stateModelForExecution(auth, routeModel, execModel, pooled)
		execReq := req
		execReq.Model = execModel
		if executionModel != "" {
			execReq.Model = executionModel
		}
		execOpts := opts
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
				if auth != nil {
					recordRequestRefusedAuth(execCtx, auth.ID)
				}
				if upstreamErr != nil {
					return nil, preferredExecutionAttemptError(lastErr, upstreamErr)
				}
			}
			return nil, errIntercept
		}
		if errIntercept == nil {
			if errBlocked := antigravityPostInterceptTargetBlockedError(execCtx, auth, routeModel, resultModel, execReq.Payload, execOpts, m.runtimeConfigSnapshot(), time.Now()); errBlocked != nil {
				recordAntigravityAttemptedModelFromAttempt(ctx, execCtx, provider, auth.ID, "", errBlocked)
				lastErr = errBlocked
				continue
			}
		}
		execReq = attachResolvedExecutionModelInfo(routing, execReq, auth, routeModel, execModel, executionModel != "")
		if errCtx := execCtx.Err(); errCtx != nil {
			return nil, errCtx
		}
		entry := logEntryWithRequestID(execCtx)
		execCtx = syncMetadataSessionToContext(execCtx, execOpts.Metadata)
		executionSeq := m.nextExecutionSeq()
		accessToken := authAccessTokenForRequest(execCtx, auth, execOpts.Headers)
		var activeAuth *atomic.Pointer[Auth]
		syncActiveAuth := func() {
			if activeAuth == nil {
				return
			}
			if currentAuth := activeAuth.Load(); currentAuth != nil && currentAuth != auth {
				auth = currentAuth
				accessToken = authAccessTokenForRequest(execCtx, auth, execOpts.Headers)
			}
		}
		authResolverFor := func(ptr *atomic.Pointer[Auth], fallback *Auth) func() *Auth {
			return func() *Auth {
				if ptr != nil {
					if latest := ptr.Load(); latest != nil {
						return latest.Clone()
					}
				}
				return fallback
			}
		}

		var cancelAttempt context.CancelFunc
		var attemptCleaned bool
		startAttempt := func(parent context.Context) context.Context {
			if cancelAttempt != nil {
				cancelAttempt()
			}
			attemptActiveAuth := &atomic.Pointer[Auth]{}
			activeAuth = attemptActiveAuth
			var attemptCtx context.Context
			attemptCtx, cancelAttempt = context.WithCancel(parent)
			attemptCtx = pluginwire.WithAttempt(attemptCtx)
			attemptCtx = m.withExecutionAuthRefresh(attemptCtx, executionAuthRefreshOptions{
				ephemeral: ephemeralResult,
				onAuthUpdated: func(updated *Auth) {
					if updated != nil {
						attemptActiveAuth.Store(updated.Clone())
					}
				},
			})
			attemptCleaned = false
			return attemptCtx
		}
		cancelCurrentAttempt := func() {
			if cancelAttempt != nil {
				cancelAttempt()
				cancelAttempt = nil
			}
		}
		abandonAttempt := func(res *cliproxyexecutor.StreamResult) {
			cancelCurrentAttempt()
			if attemptCleaned {
				return
			}
			attemptCleaned = true
			if res != nil && res.Chunks != nil {
				discardStreamChunks(res.Chunks)
			}
		}
		abandonCanceledAttempt := func(res *cliproxyexecutor.StreamResult, err error) {
			cancelCurrentAttempt()
			if attemptCleaned {
				return
			}
			attemptCleaned = true
			syncActiveAuth()
			fallbackAuth := auth.Clone()
			resolveAttemptAuth := authResolverFor(activeAuth, fallbackAuth)
			var recorded atomic.Int32
			if shouldRecordCanceledUpstreamError(provider, err) {
				if recorded.CompareAndSwap(streamOutcomeNone, streamOutcomeFailure) {
					m.recordCanceledUpstreamCooldown(execCtx, resolveAttemptAuth(), provider, resultModel, routeModel, execOpts, err, ephemeralResult, executionSeq)
				}
				if res != nil && res.Chunks != nil {
					discardStreamChunks(res.Chunks)
				}
				return
			}
			if res != nil && res.Chunks != nil {
				drainCtx := m.withCodexClientRequest(execCtx, isOpenAIImageExecutionOptions(execOpts), false, execOpts.Headers)
				m.drainCanceledStreamChunks(drainCtx, fallbackAuth, resolveAttemptAuth, provider, resultModel, routeModel, execOpts, ephemeralResult, executionSeq, res.Chunks, &recorded, false)
			}
		}

		if onUpstreamAttempt != nil {
			onUpstreamAttempt(auth)
		}
		var preRefreshStreamErr error
		attemptCtx := startAttempt(execCtx)
		startStream := time.Now()
		attemptStart := startStream
		var streamResult *cliproxyexecutor.StreamResult
		errStream := errIntercept
		if errStream == nil {
			streamResult, errStream = executor.ExecuteStream(attemptCtx, auth, execReq, execOpts)
		}
		syncActiveAuth()
		errStream = markUpstreamExecutionAttemptFromContext(attemptCtx, errStream)
		if errIntercept == nil && !executorReportsAntigravityBusinessAttempt(executor) && (errStream == nil || hasUpstreamExecutionAttempt(errStream)) {
			recordRequestExecutedAuth(execCtx, auth.ID)
		}
		durationStream := time.Since(startStream)
		if errStream != nil {
			if isHomeExecutorPluginUnavailableError(errStream) {
				abandonAttempt(streamResult)
				return nil, errStream
			}
			if errCtx := execCtx.Err(); errCtx != nil {
				abandonCanceledAttempt(streamResult, errStream)
				return nil, errCtx
			}
			abandonAttempt(streamResult)
			lockAntigravityRequestAfterUnauthorized(execCtx, provider, errStream)
			if allowRetry && !ephemeralResult && errIntercept == nil {
				alreadyTried := didRefreshOnUnauthorized
				refreshed, okRefresh, errRefresh := m.refreshAfterUnauthorizedForRequest(newUpstreamAttemptContext(execCtx), auth, errStream, alreadyTried, execOpts.Headers)
				if errRefresh != nil {
					return nil, errRefresh
				}
				if okRefresh {
					preRefreshStreamErr = errStream
					auth = refreshed
					publishSelectedAuthMetadata(execOpts.Metadata, auth)
					didRefreshOnUnauthorized = true
					execCtx = m.newUpstreamAttemptContext(execCtx)
					execCtx = syncMetadataSessionToContext(execCtx, execOpts.Metadata)
					executionSeq = m.nextExecutionSeq()
					accessToken = authAccessTokenForRequest(execCtx, auth, execOpts.Headers)
					attemptCtx = startAttempt(execCtx)
					startRetry := time.Now()
					attemptStart = startRetry
					streamResult, errStream = executor.ExecuteStream(attemptCtx, auth, execReq, execOpts)
					syncActiveAuth()
					errStream = markUpstreamExecutionAttemptFromContext(attemptCtx, errStream)
					if !executorReportsAntigravityBusinessAttempt(executor) && (errStream == nil || hasUpstreamExecutionAttempt(errStream)) {
						recordRequestExecutedAuth(execCtx, auth.ID)
					}
					durationRetry := time.Since(startRetry)
					if errStream != nil {
						if errCtx := execCtx.Err(); errCtx != nil {
							abandonCanceledAttempt(streamResult, errStream)
							return nil, errCtx
						}
						abandonAttempt(streamResult)
						warnLogUpstreamFailure(execCtx, entry, provider, execModel, auth, durationRetry, errStream)
					}
				} else {
					warnLogUpstreamFailure(execCtx, entry, provider, execModel, auth, durationStream, errStream)
				}
			} else {
				warnLogUpstreamFailure(execCtx, entry, provider, execModel, auth, durationStream, errStream)
			}
		}
		if !ephemeralResult {
			if errCancel := claudeOAuthRequestCancellation(execCtx, auth, errStream); errCancel != nil {
				abandonAttempt(streamResult)
				return nil, errCancel
			}
		}
		streamResult, errStream = validateStreamResult(streamResult, errStream)
		errStream = markUpstreamExecutionAttemptFromContext(attemptCtx, errStream)
		if errStream != nil {
			abandonAttempt(streamResult)
			recordAntigravityAttemptedModelFromAttempt(ctx, execCtx, provider, auth.ID, resultModel, errStream)
			rerr := resultErrorFromError(errStream)
			action, okAction := matchRequestScopedErrorAction(auth, errStream, m.requestScopedErrorConfig(execCtx))
			result := Result{AuthID: auth.ID, AccountID: auth.ConfiguredAccountID(), accountIDCaptured: true, Provider: provider, Model: resultModel, RouteModel: routeModel, Success: false, Error: rerr, Options: execOpts, AccessToken: accessToken, CredentialVersion: auth.CredentialVersion, RegistrationEpoch: auth.RegistrationEpoch, ExecutionSeq: executionSeq}
			result.RetryAfter = retryAfterFromError(errStream)
			if isCredentialScopedError(errStream) {
				result.CredentialScope = true
			}
			applyRequestScopedActionToResult(errStream, action, okAction, &result)
			m.recordExecutionResult(execCtx, result, auth, ephemeralResult)
			errStream = annotateTrustedRetryAfterByHint(errStream)
			if shouldWrapRequestScopedContinueError(provider, errStream, action, okAction) {
				errStream = wrapRequestScopedContinueError(errStream)
			}
			if hasUpstreamExecutionAttempt(errStream) {
				syncPreferredUpstreamError(&upstreamErr, errStream)
			} else if preRefreshStreamErr != nil {
				syncPreferredUpstreamError(&upstreamErr, preRefreshStreamErr)
			}
			if isRequestStopError(errStream) {
				return nil, errStream
			}
			if isAntigravityTerminalPolicyStopError(provider, errStream) {
				return nil, wrapRequestStopError(errStream)
			}
			if okAction {
				if isRequestScopedStop(action, okAction) {
					return nil, wrapRequestStopError(errStream)
				}
				if isRequestTerminatedError(errStream) {
					return nil, errStream
				}
				lastErr = errStream
				if result.CredentialScope || isAntigravityRetryDelayCeilingExceeded(provider, result.RetryAfter) {
					return nil, preferredExecutionAttemptError(errStream, upstreamErr)
				}
				continue
			}
			if isTerminalRequestStopErrorForProvider(provider, errStream) || (!isCredentialScopedError(errStream) && isRequestInvalidError(errStream)) || cliproxyexecutor.IsUpstreamWebsocketTurnError(errStream) {
				return nil, errStream
			}
			lastErr = errStream
			if result.CredentialScope || isAntigravityRetryDelayCeilingExceeded(provider, result.RetryAfter) {
				return nil, preferredExecutionAttemptError(errStream, upstreamErr)
			}
			continue
		}

		var preRefreshBootstrapErr error
		var preRefreshBootstrapHeaders http.Header
		buffered, closed, bootstrapErr := readStreamBootstrap(attemptCtx, streamResult.Chunks)
		syncActiveAuth()
		bootstrapErr = markUpstreamExecutionAttemptFromContext(attemptCtx, bootstrapErr)
		if errCtx := execCtx.Err(); errCtx != nil {
			abandonCanceledAttempt(streamResult, bootstrapErr)
			return nil, errCtx
		}
		if bootstrapErr != nil {
			abandonAttempt(streamResult)
			lockAntigravityRequestAfterUnauthorized(execCtx, provider, bootstrapErr)
			if allowRetry && !ephemeralResult {
				alreadyTried := didRefreshOnUnauthorized
				refreshed, okRefresh, errRefresh := m.refreshAfterUnauthorizedForRequest(newUpstreamAttemptContext(execCtx), auth, bootstrapErr, alreadyTried, execOpts.Headers)
				if errRefresh != nil {
					return nil, errRefresh
				}
				if okRefresh {
					preRefreshBootstrapErr = bootstrapErr
					preRefreshBootstrapHeaders = streamResult.Headers
					auth = refreshed
					publishSelectedAuthMetadata(execOpts.Metadata, auth)
					didRefreshOnUnauthorized = true
					execCtx = m.newUpstreamAttemptContext(execCtx)
					execCtx = syncMetadataSessionToContext(execCtx, execOpts.Metadata)
					executionSeq = m.nextExecutionSeq()
					accessToken = authAccessTokenForRequest(execCtx, auth, execOpts.Headers)
					attemptCtx = startAttempt(execCtx)
					startRetry := time.Now()
					attemptStart = startRetry
					retryStream, retryErr := executor.ExecuteStream(attemptCtx, auth, execReq, execOpts)
					syncActiveAuth()
					retryErr = markUpstreamExecutionAttemptFromContext(attemptCtx, retryErr)
					retryStream, retryErr = validateStreamResult(retryStream, retryErr)
					retryErr = markUpstreamExecutionAttemptFromContext(attemptCtx, retryErr)
					if retryErr != nil {
						if errCtx := execCtx.Err(); errCtx != nil {
							abandonCanceledAttempt(retryStream, retryErr)
							return nil, errCtx
						}
						abandonAttempt(retryStream)
						bootstrapErr = retryErr
						warnLogUpstreamFailure(execCtx, entry, provider, execModel, auth, time.Since(startRetry), bootstrapErr)
						streamResult = &cliproxyexecutor.StreamResult{}
					} else {
						streamResult = retryStream
						buffered, closed, bootstrapErr = readStreamBootstrap(attemptCtx, streamResult.Chunks)
						syncActiveAuth()
						bootstrapErr = markUpstreamExecutionAttemptFromContext(attemptCtx, bootstrapErr)
						if errCtx := execCtx.Err(); errCtx != nil {
							abandonCanceledAttempt(streamResult, bootstrapErr)
							return nil, errCtx
						}
						if bootstrapErr != nil {
							abandonAttempt(streamResult)
							warnLogUpstreamFailure(execCtx, entry, provider, execModel, auth, time.Since(startRetry), bootstrapErr)
						}
					}
				} else {
					warnLogUpstreamFailure(execCtx, entry, provider, execModel, auth, time.Since(startStream), bootstrapErr)
				}
			} else {
				warnLogUpstreamFailure(execCtx, entry, provider, execModel, auth, time.Since(startStream), bootstrapErr)
			}
		}
		if !ephemeralResult {
			if errCancel := claudeOAuthRequestCancellation(execCtx, auth, bootstrapErr); errCancel != nil {
				abandonAttempt(streamResult)
				return nil, errCancel
			}
		}
		if bootstrapErr != nil {
			abandonAttempt(streamResult)
			recordAntigravityAttemptedModelFromAttempt(ctx, execCtx, provider, auth.ID, resultModel, bootstrapErr)
			if !hasUpstreamExecutionAttempt(bootstrapErr) {
				if preRefreshBootstrapErr != nil {
					syncPreferredUpstreamError(&upstreamErr, newStreamBootstrapError(preRefreshBootstrapErr, preRefreshBootstrapHeaders))
				} else if preRefreshStreamErr != nil {
					syncPreferredUpstreamError(&upstreamErr, preRefreshStreamErr)
				}
			}
			action, okAction := matchRequestScopedErrorAction(auth, bootstrapErr, m.requestScopedErrorConfig(execCtx))
			if okAction {
				rerr := resultErrorFromError(bootstrapErr)
				result := Result{AuthID: auth.ID, AccountID: auth.ConfiguredAccountID(), accountIDCaptured: true, Provider: provider, Model: resultModel, RouteModel: routeModel, Success: false, Error: rerr, Options: execOpts, AccessToken: accessToken, CredentialVersion: auth.CredentialVersion, RegistrationEpoch: auth.RegistrationEpoch, ExecutionSeq: executionSeq}
				result.RetryAfter = retryAfterFromError(bootstrapErr)
				if isCredentialScopedError(bootstrapErr) {
					result.CredentialScope = true
				}
				applyRequestScopedActionToResult(bootstrapErr, action, okAction, &result)
				m.recordExecutionResult(execCtx, result, auth, ephemeralResult)
				bootstrapErr = annotateTrustedRetryAfterByHint(bootstrapErr)
				if shouldWrapRequestScopedContinueError(provider, bootstrapErr, action, okAction) {
					bootstrapErr = wrapRequestScopedContinueError(bootstrapErr)
				}
				if isRequestStopError(bootstrapErr) {
					headerErr := newStreamHeaderError(bootstrapErr, streamResult.Headers)
					syncPreferredUpstreamError(&upstreamErr, headerErr)
					return nil, headerErr
				}
				if isAntigravityTerminalPolicyStopError(provider, bootstrapErr) {
					headerErr := newStreamHeaderError(bootstrapErr, streamResult.Headers)
					syncPreferredUpstreamError(&upstreamErr, headerErr)
					return nil, wrapRequestStopError(headerErr)
				}
				if isRequestScopedStop(action, okAction) {
					headerErr := newStreamHeaderError(bootstrapErr, streamResult.Headers)
					syncPreferredUpstreamError(&upstreamErr, headerErr)
					return nil, wrapRequestStopError(headerErr)
				}
				bootstrapErr = wrapRequestScopedContinueError(bootstrapErr)
				bootstrapErr = newStreamBootstrapError(bootstrapErr, streamResult.Headers)
				syncPreferredUpstreamError(&upstreamErr, bootstrapErr)
				if isRequestTerminatedError(bootstrapErr) {
					return nil, bootstrapErr
				}
				lastErr = bootstrapErr
				if result.CredentialScope || isAntigravityRetryDelayCeilingExceeded(provider, result.RetryAfter) {
					currentErr := bootstrapErr
					return nil, preferredExecutionAttemptError(currentErr, upstreamErr)
				}
				continue
			}
			if isTerminalRequestStopErrorForProvider(provider, bootstrapErr) || isTOSViolationErrorForProvider(provider, bootstrapErr) || (!isCredentialScopedError(bootstrapErr) && isRequestInvalidError(bootstrapErr)) || cliproxyexecutor.IsUpstreamWebsocketTurnError(bootstrapErr) {
				rerr := resultErrorFromError(bootstrapErr)
				result := Result{AuthID: auth.ID, AccountID: auth.ConfiguredAccountID(), accountIDCaptured: true, Provider: provider, Model: resultModel, RouteModel: routeModel, Success: false, Error: rerr, Options: execOpts, AccessToken: accessToken, CredentialVersion: auth.CredentialVersion, RegistrationEpoch: auth.RegistrationEpoch, ExecutionSeq: executionSeq}
				result.RetryAfter = retryAfterFromError(bootstrapErr)
				if isCredentialScopedError(bootstrapErr) {
					result.CredentialScope = true
				}
				applyRequestScopedActionToResult(bootstrapErr, "", false, &result)
				m.recordExecutionResult(execCtx, result, auth, ephemeralResult)
				bootstrapErr = annotateTrustedRetryAfterByHint(bootstrapErr)
				syncPreferredUpstreamError(&upstreamErr, bootstrapErr)
				headerErr := newStreamHeaderError(bootstrapErr, streamResult.Headers)
				if isAntigravityTerminalPolicyStopError(provider, bootstrapErr) && !isRequestStopError(bootstrapErr) {
					return nil, wrapRequestStopError(headerErr)
				}
				return nil, headerErr
			}
			if idx < len(execModels)-1 {
				rerr := resultErrorFromError(bootstrapErr)
				result := Result{AuthID: auth.ID, AccountID: auth.ConfiguredAccountID(), accountIDCaptured: true, Provider: provider, Model: resultModel, RouteModel: routeModel, Success: false, Error: rerr, Options: execOpts, AccessToken: accessToken, CredentialVersion: auth.CredentialVersion, RegistrationEpoch: auth.RegistrationEpoch, ExecutionSeq: executionSeq}
				result.RetryAfter = retryAfterFromError(bootstrapErr)
				if isCredentialScopedError(bootstrapErr) {
					result.CredentialScope = true
				}
				m.recordExecutionResult(execCtx, result, auth, ephemeralResult)
				bootstrapErr = annotateTrustedRetryAfterByHint(bootstrapErr)
				bootstrapErr = newStreamBootstrapError(bootstrapErr, streamResult.Headers)
				syncPreferredUpstreamError(&upstreamErr, bootstrapErr)
				lastErr = bootstrapErr
				if result.CredentialScope || isAntigravityRetryDelayCeilingExceeded(provider, result.RetryAfter) {
					currentErr := bootstrapErr
					return nil, preferredExecutionAttemptError(currentErr, upstreamErr)
				}
				continue
			}
			rerr := resultErrorFromError(bootstrapErr)
			result := Result{AuthID: auth.ID, AccountID: auth.ConfiguredAccountID(), accountIDCaptured: true, Provider: provider, Model: resultModel, RouteModel: routeModel, Success: false, Error: rerr, Options: execOpts, AccessToken: accessToken, CredentialVersion: auth.CredentialVersion, RegistrationEpoch: auth.RegistrationEpoch, ExecutionSeq: executionSeq}
			result.RetryAfter = retryAfterFromError(bootstrapErr)
			if isCredentialScopedError(bootstrapErr) {
				result.CredentialScope = true
			}
			m.recordExecutionResult(execCtx, result, auth, ephemeralResult)
			bootstrapErr = annotateTrustedRetryAfterByHint(bootstrapErr)
			bootstrapErr = newStreamBootstrapError(bootstrapErr, streamResult.Headers)
			syncPreferredUpstreamError(&upstreamErr, bootstrapErr)
			currentErr := bootstrapErr
			return nil, preferredExecutionAttemptError(currentErr, upstreamErr)
		}

		if closed || len(buffered) == 0 {
			cancelCurrentAttempt()
			if !closed && !attemptCleaned {
				attemptCleaned = true
				discardStreamChunks(streamResult.Chunks)
			}
			emptyErr := markUpstreamExecutionAttemptFromContext(attemptCtx, &Error{Code: "empty_stream", Message: "upstream stream closed before first payload", Retryable: true})
			recordAntigravityAttemptedModelFromAttempt(ctx, execCtx, provider, auth.ID, resultModel, emptyErr)
			currentErr := newStreamBootstrapError(emptyErr, streamResult.Headers)
			if hasUpstreamExecutionAttempt(emptyErr) {
				syncPreferredUpstreamError(&upstreamErr, currentErr)
			} else if preRefreshBootstrapErr != nil {
				syncPreferredUpstreamError(&upstreamErr, newStreamBootstrapError(preRefreshBootstrapErr, preRefreshBootstrapHeaders))
			} else if preRefreshStreamErr != nil {
				syncPreferredUpstreamError(&upstreamErr, preRefreshStreamErr)
			}
			warnLogUpstreamFailure(execCtx, entry, provider, execModel, auth, time.Since(startStream), emptyErr)
			result := Result{AuthID: auth.ID, AccountID: auth.ConfiguredAccountID(), accountIDCaptured: true, Provider: provider, Model: resultModel, RouteModel: routeModel, Success: false, Error: resultErrorFromError(emptyErr), Options: execOpts, AccessToken: accessToken, CredentialVersion: auth.CredentialVersion, RegistrationEpoch: auth.RegistrationEpoch, ExecutionSeq: executionSeq}
			m.recordExecutionResult(execCtx, result, auth, ephemeralResult)
			if idx < len(execModels)-1 {
				lastErr = emptyErr
				continue
			}
			return nil, preferredExecutionAttemptError(currentErr, upstreamErr)
		}

		syncActiveAuth()
		attemptAliasResult := resolveAttemptAliasResult(routing, auth, routeModel, execModel, aliasResult)
		handoffCancel := cancelAttempt
		cancelAttempt = nil
		handoffAuth := auth.Clone()
		return m.wrapStreamResultWithCancelAndAuthResolver(execCtx, handoffAuth, authResolverFor(activeAuth, handoffAuth), provider, resultModel, routeModel, streamResult.Headers, buffered, streamResult.Chunks, attemptAliasResult, ephemeralResult, execOpts, executionSeq, attemptStart, handoffCancel), nil
	}
	if lastErr == nil {
		lastErr = &Error{Code: "auth_not_found", Message: "no upstream model available"}
	}
	return nil, preferredExecutionAttemptError(lastErr, upstreamErr)
}
