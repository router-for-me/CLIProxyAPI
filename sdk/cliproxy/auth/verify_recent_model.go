package auth

import (
	"strings"
	"time"
)

// recentVerifyModel returns the model that most recently answered for this
// credential's provider, preferring the credential itself. The first catalog
// entry can be a model the upstream has since retired; a model that just
// worked makes a reliable inference probe. It returns "" without history.
func (m *Manager) recentVerifyModel(target *Auth) string {
	if m == nil || target == nil {
		return ""
	}
	provider := strings.ToLower(strings.TrimSpace(target.Provider))
	m.mu.RLock()
	defer m.mu.RUnlock()

	var own, newest string
	var ownAt, newestAt time.Time
	for id, candidate := range m.auths {
		if candidate == nil || strings.ToLower(strings.TrimSpace(candidate.Provider)) != provider {
			continue
		}
		model, at := latestObservedModel(candidate.ModelStates)
		if model == "" {
			continue
		}
		if id == target.ID && at.After(ownAt) {
			own, ownAt = model, at
		}
		if at.After(newestAt) {
			newest, newestAt = model, at
		}
	}
	if own != "" {
		return own
	}
	return newest
}

// latestObservedModel picks the model whose quota headers arrived last; the
// upstream only sends them with a response it accepted.
func latestObservedModel(states map[string]*ModelState) (string, time.Time) {
	var model string
	var latest time.Time
	for name, state := range states {
		name = strings.TrimSpace(name)
		if state == nil || name == "" || !state.Quota.ObservedAt.After(latest) {
			continue
		}
		model, latest = name, state.Quota.ObservedAt
	}
	return model, latest
}
