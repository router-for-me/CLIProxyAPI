package auth

import (
	"context"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
)

type resetAttemptKey struct{}
type resetAttempt struct {
	mu              sync.Mutex
	model, provider string
	started         time.Time
	samples         []resetSample
}

// Capture only bounded quota fields, at receipt rather than stream completion.
// The conductor will decide whether the attempt still belongs to this account.
func (m *Manager) captureReset(ctx context.Context, a *Auth, model string) context.Context {
	if a == nil || (a.Provider != "codex" && a.Provider != "claude") {
		return ctx
	}
	return captureReset(ctx, a.Provider, canonicalModelLookupKey(model))
}

func captureReset(ctx context.Context, provider, model string) context.Context {
	r := &resetAttempt{model: model, provider: provider, started: time.Now()}
	ctx = context.WithValue(ctx, resetAttemptKey{}, r)
	if provider != "codex" && provider != "claude" {
		return ctx
	}
	return logging.WithHeaderObserver(ctx, func(h http.Header, at time.Time) {
		windows := nativeWindows(provider, collectQuotaSignals(provider, h), at)
		if len(windows) > 0 {
			r.mu.Lock()
			if len(r.samples) == maxResetSamples {
				r.samples = slices.Delete(r.samples, 0, maxResetSamples/2)
			}
			r.samples = append(r.samples, resetSample{at: at, windows: windows})
			r.mu.Unlock()
		}
	})
}

func modelScopedResets(cfg *config.Config, provider string) bool {
	return cfg != nil && (provider == "codex" && cfg.Codex.ModelLevelCooling || provider == "claude" && cfg.Claude.ModelLevelCooling)
}

func (s resetSample) scopeModel(model string) {
	for i := range s.windows {
		if s.windows[i].Pool == "" {
			s.windows[i].Model = model
		}
	}
}

func (m *Manager) resetSeeds(a *Auth, now time.Time) []resetSample {
	scoped := modelScopedResets(m.runtimeConfigSnapshot(), a.Provider)
	var seeds []resetSample
	// A partial response may have replaced the passive snapshot. Prefer
	// the retained events, including shared pools only observed by polling.
	retained := map[time.Time]bool{}
	if a.resets != nil && a.Provider != "devin" {
		// Compacted windows may be the only remaining record for a quiet
		// model. Keep the counter's original age when changing scope.
		for _, w := range a.resets.baseline {
			if w.plugin || scoped && w.Model == "" && w.Pool == "" {
				continue
			}
			at := laterTime(w.usedAt, w.policyAt)
			if at.IsZero() {
				at = latestWindowTime(w)
			}
			s := resetSample{at: at, model: w.Model, windows: []resetWindow{w}}
			if !scoped {
				s.scopeModel("")
			}
			seeds = append(seeds, s)
		}
		for _, s := range a.resets.history {
			// Replay the same history horizon as recordReset. Older calendars
			// can still support fresh counters; choice checks eligibility.
			if now.Sub(s.at) >= 2*resetFreshness || s.windows[0].plugin {
				continue
			}
			s.windows = slices.Clone(s.windows)
			switch {
			case !scoped:
				s.scopeModel("")
			case s.model != "":
				s.scopeModel(s.model)
			default:
				s.windows = slices.DeleteFunc(s.windows, func(w resetWindow) bool { return w.Pool == "" })
				if len(s.windows) == 0 {
					continue
				}
			}
			retained[s.at] = true
			seeds = append(seeds, s)
		}
	}
	add := func(q *QuotaState, floor time.Time, model string) {
		events := q.observation.events
		if len(events) == 0 {
			events = []resetSample{{at: q.ObservedAt, windows: nativeWindows(a.Provider, q.Signals, q.ObservedAt)}}
		}
		for _, s := range events {
			if retained[s.at] || len(s.windows) == 0 || !s.at.After(floor) || s.at.After(now) || now.Sub(s.at) >= resetFreshness {
				continue
			}
			s.windows = slices.Clone(s.windows)
			s.success, s.model = q.observation.success, model
			s.scopeModel(model)
			seeds = append(seeds, s)
		}
	}
	if !scoped {
		add(&a.Quota, a.QuotaResetAt, "")
	} else {
		for key, state := range a.ModelStates {
			if state == nil {
				continue
			}
			model := canonicalModelLookupKey(key)
			if a.AuthKind() == AuthKindAPIKey {
				model = m.resetModel(a, key)
			}
			add(&state.Quota, laterTime(a.QuotaResetAt, state.QuotaResetAt), model)
		}
	}
	slices.SortStableFunc(seeds, func(x, y resetSample) int { return x.at.Compare(y.at) })
	return seeds
}

// A plugin snapshot or verification alone does not mean passive native
// observations have been loaded. Use the same view for reads and writes.
func (m *Manager) resetSnapshot(a *Auth, now time.Time) *resetBook {
	b := a.resets
	if b != nil && len(b.history) > 0 && !(a.Provider == "devin" && a.Quota.ObservedAt.After(b.Observed)) {
		return b
	}
	return m.rebuildResets(a, now)
}

func (m *Manager) rebuildResets(a *Auth, now time.Time) *resetBook {
	view := Auth{resets: a.resets.pluginBaseline()}
	for _, seed := range m.resetSeeds(a, now) {
		view.recordReset(seed)
	}
	return view.resets
}

func (m *Manager) recordReset(a *Auth, s resetSample) {
	a.resets = m.resetSnapshot(a, time.Now())
	a.recordReset(s)
}

func (m *Manager) observeReset(ctx context.Context, a *Auth, r Result, h http.Header, now time.Time) (string, time.Time) {
	route := r.RouteModel
	if route == "" {
		route = r.Model
	}
	model := m.resetModel(a, route)
	started := now
	samples := r.quotaSamples
	if attempt, ok := ctx.Value(resetAttemptKey{}).(*resetAttempt); ok {
		model, started = attempt.model, attempt.started
	} else if len(h) > 0 {
		at := r.quotaReceivedAt
		samples = []resetSample{{at: at, windows: nativeWindows(a.Provider, collectQuotaSignals(a.Provider, h), at)}}
	}
	scoped := !r.CredentialScope && modelScopedResets(m.runtimeConfigSnapshot(), a.Provider)
	for _, sample := range samples {
		if !r.CredentialScope {
			sample.model = model
		}
		if scoped {
			sample.scopeModel(model)
		}
		sample.success = r.Success
		m.recordReset(a, sample)
	}
	return model, started
}

func (a *Auth) verifyReset(model string, started time.Time) {
	var b resetBook
	if a.resets != nil {
		b = *a.resets
	}
	b.verified = maps.Clone(b.verified)
	if b.verified == nil {
		b.verified = make(map[string]time.Time)
	}
	for k, t := range b.verified {
		if started.Sub(t) > 2*resetFreshness {
			delete(b.verified, k)
		}
	}
	b.verified[model] = laterTime(b.verified[model], started)
	a.resets = &b
}

func sameResetOwner(old, next *Auth, mode updateAuthMode) bool {
	if old.Provider != next.Provider {
		return false
	}
	for _, k := range []string{"base_url", "api_key", "org_id", "organization_id", "organization_uuid", "project_id", "workspace_id"} {
		field := func(a *Auth) string {
			if v := a.Attributes[k]; v != "" {
				return v
			}
			return authMetadataString(a, k)
		}
		if field(old) != field(next) {
			return false
		}
	}
	email, id := extractAuthIdentity(old)
	newEmail, newID := extractAuthIdentity(next)
	if id != "" && newID != "" {
		return id == newID
	}
	if email != "" && newEmail != "" {
		return strings.EqualFold(email, newEmail)
	}
	return mode == updateModeRefresh || mode == updateModePrepare || !CredentialsChanged(old, next) || authRefreshToken(old) != "" && authRefreshToken(old) == authRefreshToken(next)
}

// RoutingQuota exposes a detached view for the v8 credentials endpoint.
func (a *Auth) RoutingQuota() any {
	if a.resets == nil || len(a.resets.Windows) == 0 {
		return nil
	}
	b := resetBook{Observed: a.resets.Observed}
	for _, w := range a.resets.Windows {
		if w.policy != 0 {
			continue
		}
		if w.Left != nil {
			w.Left = fraction(*w.Left)
		}
		b.Windows = append(b.Windows, w)
	}
	return &b
}
