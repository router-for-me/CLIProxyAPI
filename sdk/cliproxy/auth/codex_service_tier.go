package auth

import "strings"

// SupportsCodexUltrafast reports whether a Codex OAuth account has ProMax.
func (a *Auth) SupportsCodexUltrafast() bool {
	return a != nil && strings.EqualFold(strings.TrimSpace(a.Provider), "codex") && a.AuthKind() == AuthKindOAuth && strings.EqualFold(authAttribute(a, "plan_type"), "promax")
}

// HasCodexUltrafast reports whether an enabled ProMax account is present.
func (m *Manager) HasCodexUltrafast() bool {
	if m == nil || m.HomeEnabled() {
		return false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, a := range m.auths {
		if !isAuthDisabled(a) && a.SupportsCodexUltrafast() {
			return true
		}
	}
	return false
}
