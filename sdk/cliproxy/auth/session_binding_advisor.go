package auth

import (
	"context"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	log "github.com/sirupsen/logrus"
)

// SessionBindingAdvice describes a speculative recommendation, not a reservation.
// Called remains true on abstention: the host must recheck for concurrent bindings
// even when it subsequently picks a fallback. Auth belongs to the caller's input.
type SessionBindingAdvice struct {
	Called bool
	Auth   *Auth
	finish func(map[string]any, SessionBindingOutcome)
}

// SessionBindingOutcome describes the result of the host's binding transaction.
// Superseded takes precedence even when the winner chose the same credential.
type SessionBindingOutcome struct {
	Bound                bool
	Superseded           bool
	PropagateSelectionID bool
}

// Finish reports a validated recommendation once, after the host commits,
// adopts a concurrent binding, or abandons selection. The zero advice is safe.
func (a SessionBindingAdvice) Finish(metadata map[string]any, outcome SessionBindingOutcome) {
	if a.finish != nil {
		a.finish(metadata, outcome)
	}
}

// SessionBindingRequest describes a native binding decision after hard exclusions
// and before priority fallback. PreserveBinding covers warm hits and transient
// failover that must not replace the existing binding.
type SessionBindingRequest struct {
	Candidates      []*Auth
	Metadata        map[string]any
	PreserveBinding bool
}

// AdviseSessionBinding consults an advisor only for new or replacement bindings.
// No request values, credential metadata or attributes are sent to the advisor.
// A plugin error falls back to native selection; caller cancellation does not.
func AdviseSessionBinding(ctx context.Context, advisor PluginSessionBindingAdvisor, request SessionBindingRequest) (SessionBindingAdvice, error) {
	var advice SessionBindingAdvice
	if ctx == nil {
		ctx = context.Background()
	}
	if errCtx := ctx.Err(); errCtx != nil {
		return advice, errCtx
	}
	if advisor == nil || request.PreserveBinding || len(request.Candidates) <= 1 ||
		pinnedAuthIDFromMetadata(request.Metadata) != "" || isCountTokensOperationMetadata(request.Metadata) ||
		isAntigravityKeepaliveMarked(request.Metadata) || !advisor.HasSessionBindingAdvisor() {
		return advice, nil
	}
	candidates := sessionBindingAdvisorCandidates(request.Candidates)
	if len(candidates) <= 1 {
		return advice, nil
	}
	req := pluginapi.SchedulerPickRequest{Candidates: candidates}
	advisorCtx := detachAdvisorCallbackContext(ctx)
	var (
		resp      pluginapi.SchedulerPickResponse
		handled   bool
		report    func(result string, selectionID string)
		errAdvise error
	)
	advice.Called = true
	if outcomeAdvisor, ok := advisor.(PluginSessionBindingOutcomeAdvisor); ok {
		resp, handled, report, errAdvise = outcomeAdvisor.AdviseSessionBindingWithOutcome(advisorCtx, req)
	} else {
		resp, handled, errAdvise = advisor.AdviseSessionBinding(advisorCtx, req)
	}
	if errCtx := ctx.Err(); errCtx != nil {
		return advice, errCtx
	}
	if errAdvise != nil || !handled || !resp.Handled || resp.Reject || strings.TrimSpace(resp.DelegateBuiltin) != "" {
		return advice, nil
	}
	// Validate against the original candidates, not the plugin-visible slice.
	advice.Auth = pickSchedulerAuthByID(request.Candidates, resp.AuthID)
	if advice.Auth != nil && report != nil {
		var finished atomic.Bool
		advice.finish = func(meta map[string]any, outcome SessionBindingOutcome) {
			if !finished.CompareAndSwap(false, true) {
				return
			}
			result := pluginapi.SessionBindingOutcomeUnbound
			if outcome.Superseded {
				result = pluginapi.SessionBindingOutcomeSuperseded
			} else if outcome.Bound {
				result = pluginapi.SessionBindingOutcomeApplied
			}
			selectionID := ""
			if outcome.PropagateSelectionID && meta != nil {
				selectionID = uuid.NewString()
				meta[cliproxyexecutor.SelectionIDMetadataKey] = selectionID
			} else {
				clearSchedulerSelectionID(meta)
			}
			defer func() {
				if recover() != nil {
					log.Errorf("session binding outcome reporter panic recovered: result=%s", result)
				}
			}()
			report(result, selectionID)
		}
	}
	return advice, nil
}

type advisorDetachedContext struct {
	parent context.Context
}

func (c advisorDetachedContext) Deadline() (time.Time, bool) { return c.parent.Deadline() }
func (c advisorDetachedContext) Done() <-chan struct{}       { return c.parent.Done() }
func (c advisorDetachedContext) Err() error                  { return c.parent.Err() }
func (c advisorDetachedContext) Value(any) any               { return nil }

func detachAdvisorCallbackContext(parent context.Context) context.Context {
	if parent == nil {
		return context.Background()
	}
	return advisorDetachedContext{parent: parent}
}

func sessionBindingAdvisorCandidates(auths []*Auth) []pluginapi.SchedulerAuthCandidate {
	if len(auths) == 0 {
		return nil
	}
	out := make([]pluginapi.SchedulerAuthCandidate, 0, len(auths))
	for _, auth := range auths {
		if auth == nil {
			continue
		}
		id := strings.TrimSpace(auth.ID)
		if id == "" {
			continue
		}
		provider := strings.ToLower(strings.TrimSpace(auth.Provider))
		if provider == "" {
			provider = strings.ToLower(strings.TrimSpace(executorKeyFromAuth(auth)))
		}
		out = append(out, pluginapi.SchedulerAuthCandidate{
			ID:       id,
			Provider: provider,
			Priority: authPriority(auth),
		})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
