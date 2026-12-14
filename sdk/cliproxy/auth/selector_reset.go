package auth

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// EarliestResetSelector uses the normal selector pipeline, including its
// priority, session, eligibility and transport rules. Only ranking changes.
type EarliestResetSelector struct{ rotation RoundRobinSelector }

func resetEnabled(s Selector) bool {
	if a, ok := s.(*SessionAffinitySelector); ok {
		s = a.fallback
	}
	_, ok := s.(*EarliestResetSelector)
	return ok
}

type resetManagerKey struct{}

func (s *EarliestResetSelector) Pick(ctx context.Context, provider, model string, opts executor.Options, auths []*Auth) (*Auth, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	m, _ := ctx.Value(resetManagerKey{}).(*Manager)
	ctx = WithCodexClientRequest(ctx, IsCodexClientRequest(ctx, opts.Headers))
	now := time.Now()
	if m == nil {
		filtered := make([]*Auth, 0, len(auths))
		for _, a := range auths {
			if a != nil && !m.resetChoice(a, model, now).blockedUntil.After(now) {
				filtered = append(filtered, a)
			}
		}
		auths = filtered
	}
	available, err := getSelectorAvailableAuths(ctx, auths, provider, model, now)
	if err != nil {
		return nil, err
	}
	transport := provider
	if provider == "mixed" && len(available) > 0 {
		transport = available[0].Provider
		for _, a := range available {
			if a.Provider != transport {
				transport = provider
				break
			}
		}
	}
	available = preferCodexWebsocketAuths(ctx, transport, available)
	var best resetChoice
	tied := make([]*Auth, 0, len(available))
	for _, a := range available {
		choice := m.resetChoice(a, model, now)
		if len(tied) == 0 || choice.compare(best) < 0 {
			best = choice
			tied = tied[:0]
		}
		if choice.compare(best) == 0 {
			tied = append(tied, a)
		}
	}
	return s.rotation.Pick(context.WithValue(ctx, prevalidatedAuthCandidatesKey{}, true), provider, model, opts, tied)
}

func (m *Manager) resetModel(a *Auth, route string) string {
	if m != nil {
		route = m.selectionModelForAuth(a, route)
		if !m.usesPublishedModelRoutes(a) {
			route = m.applyAPIKeyModelAlias(a, route)
		}
	}
	return strings.ToLower(canonicalModelKey(route))
}

func (m *Manager) resetChoice(a *Auth, route string, now time.Time) resetChoice {
	if a == nil {
		return resetChoice{}
	}
	if m != nil && a.Provider == "devin" && m.devinModelLevelCoolingEnabled() {
		return resetChoice{}
	}
	b := a.resets
	if b == nil || a.Provider == "devin" && a.Quota.ObservedAt.After(b.Observed) {
		q := &a.Quota
		if m.modelScopedResets(a.Provider) {
			state := existingModelState(a, m.selectionModelKeyForAuth(a, route))
			if state == nil {
				return resetChoice{}
			}
			q = &state.Quota
		}
		if q.ObservedAt.IsZero() || q.ObservedAt.After(now) {
			return resetChoice{}
		}
		tmp := &Auth{}
		if b != nil {
			tmp.resets = &resetBook{floor: b.floor, verified: b.verified}
		}
		tmp.recordReset(resetSample{at: q.ObservedAt, windows: nativeWindows(a.Provider, q.Signals, q.ObservedAt)})
		b = tmp.resets
	}
	if b == nil || now.Sub(b.Observed) >= resetFreshness {
		return resetChoice{}
	}
	choice := b.choice(m.resetModel(a, route), now)
	if !choice.blockedUntil.IsZero() && m.cooldownDisabledForAuth(a) {
		choice.blockedUntil = time.Time{}
	}
	return choice
}

func (b *resetBook) choice(model string, now time.Time) resetChoice {
	pool := ""
	if poolName(model) == "spark" {
		pool = "spark"
	}
	for _, w := range b.Windows {
		if w.Pool == model && model != "" && now.Sub(latestWindowTime(w)) < resetFreshness {
			pool = model
			break
		}
	}
	var out resetChoice
	var allow time.Time
	verified := b.verified[model]
	for _, w := range b.Windows {
		if w.Pool != pool || w.Model != "" && w.Model != model || !w.Reset.IsZero() && !w.Reset.After(now) {
			continue
		}
		if w.policy > 0 && w.policyAt.After(verified) && now.Sub(w.policyAt) < resetFreshness {
			allow = laterTime(allow, w.policyAt)
		}
	}
	for _, w := range b.Windows {
		if w.Pool != pool || w.Model != "" && w.Model != model || !w.Reset.IsZero() && !w.Reset.After(now) {
			continue
		}
		if w.Name != "policy" && w.Reset.After(now) && laterTime(w.usedAt, w.resetAt).After(verified) && now.Sub(laterTime(w.usedAt, w.resetAt)) < resetFreshness {
			candidate := resetChoice{deadline: w.Reset, weekly: w.Period == weekSeconds}
			if candidate.compare(out) < 0 {
				out.deadline, out.weekly = w.Reset, candidate.weekly
			}
		}
		var denied time.Time
		if w.policy < 0 && !w.policyAt.Before(allow) {
			denied = w.policyAt
		}
		if w.Left != nil && *w.Left == 0 && allow.IsZero() {
			denied = laterTime(denied, w.usedAt)
		}
		if denied.After(verified) && !denied.After(now) {
			until := denied.Add(resetFreshness)
			if !w.Reset.IsZero() && w.Reset.Before(until) {
				until = w.Reset
			}
			if until.After(now) {
				out.blockedUntil = laterTime(out.blockedUntil, until)
				out.deniedAt = laterTime(out.deniedAt, denied)
			}
		}
	}
	return out
}

// Called under the manager read lock, before priority filtering.
func (m *Manager) routeBlock(ctx context.Context, a *Auth, route, model string, now time.Time, headers ...http.Header) (bool, blockReason, time.Time) {
	blocked, reason, next := isAuthBlockedForModelForRequest(ctx, a, model, now, headers...)
	if resetEnabled(m.selector) && (!blocked || reason == blockReasonCooldown) {
		if until := m.resetChoice(a, route, now).blockedUntil; until.After(now) {
			return true, blockReasonCooldown, laterTime(next, until)
		}
	}
	return blocked, reason, next
}

// ResetBlocked lets a long-lived transport recheck an existing pin.
func (m *Manager) ResetBlocked(a *Auth, route string, now time.Time) bool {
	return m != nil && resetEnabled(m.Selector()) && !m.HomeEnabled() && m.resetChoice(a, route, now).blockedUntil.After(now)
}
