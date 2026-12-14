package auth

import (
	"context"
	"maps"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
)

type resetAttemptKey struct{}
type resetAttempt struct {
	mu      sync.Mutex
	model   string
	started time.Time
	samples []resetSample
}

// Capture only bounded quota fields, at receipt rather than stream completion.
// The conductor will decide whether the attempt still belongs to this account.
func captureReset(ctx context.Context, a *Auth, model string) context.Context {
	if a == nil {
		return ctx
	}
	r := &resetAttempt{model: strings.ToLower(canonicalModelKey(model)), started: time.Now()}
	provider := a.Provider
	if provider != "codex" && provider != "claude" {
		return ctx
	}
	ctx = context.WithValue(ctx, resetAttemptKey{}, r)
	return logging.WithHeaderObserver(ctx, func(h http.Header) {
		at := time.Now()
		windows := nativeWindows(provider, collectQuotaSignals(provider, h), at)
		if len(windows) > 0 {
			r.mu.Lock()
			r.samples = append(r.samples, resetSample{at: at, windows: windows})
			r.mu.Unlock()
		}
	})
}

func (m *Manager) modelScopedResets(provider string) bool {
	if m == nil {
		return false
	}
	cfg := m.runtimeConfigSnapshot()
	return cfg != nil && (provider == "codex" && cfg.Codex.ModelLevelCooling || provider == "claude" && cfg.Claude.ModelLevelCooling)
}

func (m *Manager) observeReset(ctx context.Context, a *Auth, r Result, h http.Header, now time.Time) (string, time.Time) {
	route := r.RouteModel
	if route == "" {
		route = r.Model
	}
	model := m.resetModel(a, route)
	started := now
	var samples []resetSample
	if attempt, ok := ctx.Value(resetAttemptKey{}).(*resetAttempt); ok {
		model, started = attempt.model, attempt.started
		attempt.mu.Lock()
		samples = attempt.samples
		attempt.samples = nil
		attempt.mu.Unlock()
	} else if len(h) > 0 {
		samples = []resetSample{{at: now, windows: nativeWindows(a.Provider, collectQuotaSignals(a.Provider, h), now)}}
	}
	scoped := !r.CredentialScope && m.modelScopedResets(a.Provider)
	for _, sample := range samples {
		if scoped {
			for i := range sample.windows {
				if sample.windows[i].Pool == "" {
					sample.windows[i].Model = model
				}
			}
		}
		sample.success = r.Success
		a.recordReset(sample)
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
	b := *a.resets
	b.Windows = nil
	for _, w := range a.resets.Windows {
		if w.policy != 0 || w.Name == "policy" {
			continue
		}
		if w.Left != nil {
			w.Left = fraction(*w.Left)
		}
		b.Windows = append(b.Windows, w)
	}
	b.history = nil
	b.baseline = nil
	b.verified = nil
	return &b
}
