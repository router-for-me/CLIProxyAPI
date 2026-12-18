package auth

import (
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

// SupportsCodexUltrafast reports whether a Codex OAuth account has ProMax.
func (a *Auth) SupportsCodexUltrafast() bool {
	return a != nil && strings.EqualFold(strings.TrimSpace(a.Provider), "codex") && a.AuthKind() == AuthKindOAuth && strings.EqualFold(authAttribute(a, "plan_type"), "promax")
}

// HasCodexUltrafast reports whether an enabled ProMax account supports the advertised route.
func (m *Manager) HasCodexUltrafast(model string) bool {
	if m == nil || strings.TrimSpace(model) == "" || m.HomeEnabled() {
		return false
	}
	reg := registry.GetGlobalRegistry()
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, a := range m.auths {
		if !isAuthDisabled(a) && a.SupportsCodexUltrafast() && m.authSupportsRouteModel(reg, a, model) {
			return true
		}
	}
	return false
}
