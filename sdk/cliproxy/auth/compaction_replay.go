package auth

import "strings"

// ResponsesCompactionReplaySupport is an optional executor capability. It keeps
// transport gates aligned with the executor and selected credential without
// extending the mandatory ProviderExecutor interface.
type ResponsesCompactionReplaySupport interface {
	SupportsResponsesCompactionReplay(auth *Auth) bool
}

// SupportsResponsesCompactionReplay resolves wrappers and the selected executor.
// The legacy Codex default is retained for hosts that have not registered an
// executor or that use older wrappers without this optional capability.
func SupportsResponsesCompactionReplay(executor ProviderExecutor, auth *Auth) bool {
	if auth == nil {
		return false
	}
	if capable, ok := executor.(ResponsesCompactionReplaySupport); ok {
		return capable.SupportsResponsesCompactionReplay(auth)
	}
	if owned := unwrapProviderExecutor(executor); owned != nil {
		if capable, ok := owned.(ResponsesCompactionReplaySupport); ok {
			return capable.SupportsResponsesCompactionReplay(auth)
		}
	}
	return strings.EqualFold(strings.TrimSpace(auth.Provider), "codex")
}

// SupportsResponsesCompactionReplay queries the current executor registry, so
// reloading or replacing an executor does not leave stale transport capability.
func (m *Manager) SupportsResponsesCompactionReplay(auth *Auth) bool {
	if m == nil || auth == nil {
		return false
	}
	m.mu.RLock()
	executor := m.executors[strings.ToLower(strings.TrimSpace(executorKeyFromAuth(auth)))]
	m.mu.RUnlock()
	return SupportsResponsesCompactionReplay(executor, auth)
}
