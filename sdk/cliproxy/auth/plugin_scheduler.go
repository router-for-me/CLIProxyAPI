package auth

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/google/uuid"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// PluginSchedulerPlan snapshots the scheduler and its priority scope for one
// selection. Hosts can use AllPriorities to avoid loading unnecessary tiers.
type PluginSchedulerPlan struct {
	scheduler     PluginScheduler
	AllPriorities bool
}

// NewPluginSchedulerPlan preserves the priority scope across a concurrent reload.
func NewPluginSchedulerPlan(scheduler PluginScheduler) PluginSchedulerPlan {
	return PluginSchedulerPlan{scheduler: scheduler, AllPriorities: pluginSchedulerNeedsAllPriorities(scheduler)}
}

func pluginSchedulerNeedsAllPriorities(scheduler PluginScheduler) bool {
	if pluginSchedulerWantsAcrossPriorities(scheduler) {
		return true
	}
	if pool, ok := scheduler.(pluginSchedulerPriorityPool); ok && pool != nil {
		if pool.SchedulerWantsAllPriorityCandidates() {
			return true
		}
		// Hosts that narrow per-scheduler priority tiers internally can receive the full
		// available pool while an active scheduler is installed, so hot-reloading a single
		// non-across scheduler into an across-priorities replacement still sees lower tiers.
		if state, okState := scheduler.(pluginSchedulerState); okState && state != nil && state.HasScheduler() {
			return true
		}
	}
	return false
}

// PluginSchedulerRequest contains only credentials already eligible for this request.
// Pick narrows their priority scope and never sends credential metadata to the plugin.
type PluginSchedulerRequest struct {
	Provider   string
	Providers  []string
	Model      string
	Options    cliproxyexecutor.Options
	Candidates []*Auth
}

// PluginSchedulerDecision contains either an original candidate or a validated
// builtin delegation. Excluded also applies to an unhandled pick. Hosts propagate
// SelectionID only if the direct or delegated selection succeeds.
type PluginSchedulerDecision struct {
	Auth            *Auth
	DelegateBuiltin string
	Excluded        map[string]struct{}
	SelectionID     string
}

// Pick runs a plugin without reserving a credential or changing caller metadata.
// The host retains its own concurrency checks, builtin scheduler and persistence.
func (p PluginSchedulerPlan) Pick(ctx context.Context, request PluginSchedulerRequest) (PluginSchedulerDecision, error) {
	return p.pick(ctx, request, nil)
}

func (p PluginSchedulerPlan) pick(ctx context.Context, request PluginSchedulerRequest, presentCandidates func(*pluginapi.SchedulerPickRequest, []*Auth)) (PluginSchedulerDecision, error) {
	var decision PluginSchedulerDecision
	if len(request.Candidates) == 0 || !isPluginSchedulerActive(p.scheduler) {
		return decision, nil
	}
	if ctx != nil && ctx.Err() != nil {
		return decision, ctx.Err()
	}
	candidates := request.Candidates
	if slices.Contains(candidates, nil) {
		candidates = slices.DeleteFunc(slices.Clone(candidates), func(a *Auth) bool { return a == nil })
	}
	if !p.AllPriorities {
		candidates = highestPriorityAuths(candidates)
	}
	providerKey := strings.ToLower(strings.TrimSpace(request.Provider))
	requestProvider := providerKey
	if requestProvider == "mixed" {
		requestProvider = ""
	}
	req := pluginapi.SchedulerPickRequest{
		Provider:   requestProvider,
		Providers:  schedulerProviders(providerKey, request.Providers),
		Model:      request.Model,
		Stream:     request.Options.Stream,
		Options:    schedulerOptions(request.Options),
		Candidates: schedulerAuthCandidates(candidates),
	}
	if len(req.Candidates) == 0 {
		return decision, nil
	}
	if presentCandidates != nil {
		presentCandidates(&req, candidates)
	}
	selectionID := uuid.NewString()
	if req.Options.Metadata == nil {
		req.Options.Metadata = make(map[string]any)
	}
	req.Options.Metadata[cliproxyexecutor.SelectionIDMetadataKey] = selectionID
	resp, handled, errPick := p.scheduler.PickAuth(ctx, req)
	if ctx != nil && ctx.Err() != nil {
		return decision, ctx.Err()
	}
	if errPick != nil {
		return decision, errPick
	}
	if !handled || !resp.Handled {
		decision.Excluded = excludedCandidateIDSet(resp.ExcludeCandidates)
		return decision, nil
	}
	if resp.Reject {
		return decision, NewSchedulerRejection(resp)
	}
	if selected := pickSchedulerAuthByID(candidates, resp.AuthID); selected != nil {
		decision.Auth = selected
		decision.SelectionID = selectionID
		return decision, nil
	}
	switch strategy := strings.TrimSpace(resp.DelegateBuiltin); strategy {
	case pluginapi.SchedulerBuiltinRoundRobin, pluginapi.SchedulerBuiltinFillFirst:
		decision.DelegateBuiltin = strategy
		decision.SelectionID = selectionID
		decision.Excluded = excludedCandidateIDSet(resp.ExcludeCandidates)
	}
	return decision, nil
}

// NewSchedulerRejection creates a terminal rejection with normalized HTTP details.
// Call only after the plugin has explicitly handled and rejected the request.
func NewSchedulerRejection(resp pluginapi.SchedulerPickResponse) error {
	rejectCode := strings.TrimSpace(resp.RejectCode)
	if rejectCode == "" {
		rejectCode = "auth_unavailable"
	}
	rejectMessage := strings.TrimSpace(resp.RejectReason)
	if rejectMessage == "" {
		rejectMessage = "scheduler rejected candidate selection"
	}
	return wrapSchedulerRejectError(newSchedulerRejectionError(
		rejectCode,
		rejectMessage,
		resp.RejectHTTPStatus,
		resp.RejectRetryAfterSeconds,
		resp.RejectBody,
	))
}

// SchedulerRejectionDetails extracts a transport-independent copy of a rejection.
// The implicit status used by CPA is not reported as an explicit plugin choice.
func SchedulerRejectionDetails(err error) (pluginapi.SchedulerPickResponse, bool) {
	rejection, ok := errors.AsType[schedulerRejectError](err)
	if !ok {
		return pluginapi.SchedulerPickResponse{}, false
	}
	base, okBase := errors.AsType[*Error](rejection.error)
	if !okBase || base == nil {
		return pluginapi.SchedulerPickResponse{}, false
	}
	resp := pluginapi.SchedulerPickResponse{
		Handled: true, Reject: true, RejectCode: base.Code, RejectReason: base.Message,
	}
	if detail, okDetail := errors.AsType[*schedulerRejectionError](rejection.error); okDetail && detail != nil {
		if detail.explicitHTTPStatus {
			resp.RejectHTTPStatus = detail.StatusCode()
		}
		resp.RejectRetryAfterSeconds = detail.retryAfterSeconds
		resp.RejectBody = detail.ResponseBody()
	}
	return resp, true
}
