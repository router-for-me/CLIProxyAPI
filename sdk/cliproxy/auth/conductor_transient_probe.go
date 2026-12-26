package auth

import (
	"context"
	"net/http"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const (
	transientProbeInitialDelay = 10 * time.Second
	transientProbeMaxDelay     = 60 * time.Second
)

func (m *Manager) singleCodexTransientProbeEnabled() bool {
	cfg := m.runtimeConfigSnapshot()
	return cfg != nil && cfg.SingleCodexTransientProbe && !cfg.Home.Enabled && cfg.TransientErrorCooldownSeconds >= 0
}

func (m *Manager) hasSingleEnabledCodexLocked() bool {
	var enabled *Auth
	for _, auth := range m.auths {
		if auth == nil || auth.Disabled || auth.Status == StatusDisabled {
			continue
		}
		if enabled != nil {
			return false
		}
		enabled = auth
	}
	return enabled != nil && enabled.Provider == "codex"
}

func (p CredentialResultPolicy) qualifiesForTransientProbe(ctx context.Context, result Result, headers http.Header) bool {
	return p.singleCodexTransientProbe && !p.DisableCooling && !result.Success &&
		!result.CredentialScope && !result.OperatorVerify && !isCountTokensResult(result) &&
		result.ExecutionSeq != 0 && inFlightScopeFromContext(ctx) != nil &&
		result.RetryAfter == nil && headers.Get("Retry-After") == "" &&
		isTransientCooldownStatus(statusCodeFromResult(result.Error)) &&
		!isForceCooldownError(result.Error) && !isQuotaCooldownResultError(result.Error) &&
		!isModelSupportResultError(result.Error) && !isCloudflareChallengeResultError(result.Error)
}

func (s *ModelState) scheduleTransientProbe(now time.Time) time.Time {
	s.transientProbeDelay = min(transientProbeMaxDelay, max(transientProbeInitialDelay, 2*s.transientProbeDelay))
	s.transientProbeOwner = nil
	return now.Add(s.transientProbeDelay)
}

func (s *ModelState) clearTransientProbe() {
	s.transientProbeDelay = 0
	s.transientProbeOwner = nil
}

// presentTransientProbeCandidate changes only the status reported to the plugin.
// These candidates already passed the normal host eligibility and availability checks.
func (m *Manager) presentTransientProbeCandidate(req *pluginapi.SchedulerPickRequest, candidates []*Auth, model string) {
	if !m.singleCodexTransientProbeEnabled() || len(candidates) != 1 || len(req.Candidates) != 1 {
		return
	}
	auth := candidates[0]
	if auth == nil || auth.Provider != "codex" || auth.Status != StatusError {
		return
	}
	state := existingModelState(auth, m.selectionModelForAuth(auth, model))
	if state == nil || state.transientProbeDelay == 0 || state.NextRetryAfter.After(time.Now()) ||
		!isTransientCooldownStatus(statusCodeFromResult(state.LastError)) {
		return
	}
	m.mu.RLock()
	single := m.hasSingleEnabledCodexLocked()
	m.mu.RUnlock()
	if single {
		req.Candidates[0].Status = string(StatusActive)
	}
}

// claimTransientProbe serializes recovery admissions after normal selection,
// including races where several requests were selected from the same snapshot.
func (m *Manager) claimTransientProbe(ctx context.Context, selected *Auth, model string, opts cliproxyexecutor.Options) error {
	if selected == nil || isCountTokensOperationMetadata(opts.Metadata) || !m.singleCodexTransientProbeEnabled() {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.hasSingleEnabledCodexLocked() {
		return nil
	}
	auth := m.auths[selected.ID]
	if auth == nil || m.cooldownDisabledForAuth(auth) {
		return nil
	}
	model = m.selectionModelForAuth(auth, model)
	state := existingModelState(auth, model)
	if state == nil || state.transientProbeDelay == 0 {
		return nil
	}
	if blocked, _, _ := isAuthBlockedForModelForRequest(ctx, auth, model, time.Now(), opts.Headers); blocked {
		return &Error{Code: "auth_unavailable", Message: "Codex recovery probe pending", HTTPStatus: http.StatusServiceUnavailable}
	}
	scope := inFlightScopeFromContext(ctx)
	if scope == nil || scope.ended.Load() || ctx.Err() != nil {
		return &Error{Code: "auth_unavailable", Message: "Codex recovery probe unavailable", HTTPStatus: http.StatusServiceUnavailable}
	}
	if owner := state.transientProbeOwner; owner != nil && !owner.ended.Load() {
		// Nested model callbacks can finish the owner's preparation without
		// taking ownership or changing the pending probe as a side effect.
		for parent := scope.parent; parent != nil && !parent.ended.Load(); parent = parent.parent {
			if parent == owner {
				return nil
			}
		}
		return &Error{Code: "auth_unavailable", Message: "Codex recovery probe pending", HTTPStatus: http.StatusServiceUnavailable}
	}
	state.transientProbeOwner = scope
	return nil
}

// releaseTransientProbeForResultLocked releases a completed attempt without
// changing availability state when its result cannot update the credential.
func (m *Manager) releaseTransientProbeForResultLocked(ctx context.Context, auth *Auth, result Result) {
	scope := inFlightScopeFromContext(ctx)
	if scope == nil || result.stateOnly || auth.Provider != "codex" {
		return
	}
	if result.RouteModel != "" {
		model := m.selectionModelForAuth(auth, result.RouteModel)
		if state := existingModelState(auth, model); state != nil && state.transientProbeOwner == scope {
			state.transientProbeOwner = nil
			return
		}
	}
	if state := existingModelState(auth, result.Model); state != nil && state.transientProbeOwner == scope {
		state.transientProbeOwner = nil
	}
}
