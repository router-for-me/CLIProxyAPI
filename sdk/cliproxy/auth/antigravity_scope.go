package auth

import (
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// AntigravityAICodeScopeState distinguishes an absent legacy declaration from
// a refusal. Malformed declarations block catalog probes but are not OAuth refusals.
type AntigravityAICodeScopeState uint8

const (
	AICodeScopeUnknown AntigravityAICodeScopeState = iota
	AICodeScopeGranted
	AICodeScopeDenied
	AICodeScopeInvalid
)

// AntigravityAICodeScope reads the declaration without inferring it from a
// legacy scope string, which may omit scopes available through a separate grant.
func AntigravityAICodeScope(metadata map[string]any) AntigravityAICodeScopeState {
	raw, exists := metadata["aicode_scope_granted"]
	if !exists {
		return AICodeScopeUnknown
	}
	granted, valid := raw.(bool)
	if !valid {
		return AICodeScopeInvalid
	}
	if granted {
		return AICodeScopeGranted
	}
	return AICodeScopeDenied
}

// BlocksAICode reports whether to skip AICode probes and cached capabilities.
func (s AntigravityAICodeScopeState) BlocksAICode() bool {
	return s == AICodeScopeDenied || s == AICodeScopeInvalid
}

// AntigravityCatalogScopeDenied applies the resolved endpoint mode. A denied
// AICode grant does not prevent v1internal-only catalog discovery.
//
// aicode_scope_granted is about auth/aicode. A Business AICode route needs
// cloud-platform and is denied only by a scope record that lacks it.
func AntigravityCatalogScopeDenied(a *Auth, mode string) bool {
	if a == nil || (mode != config.AntigravityAICodeEndpointModeAuto && mode != config.AntigravityAICodeEndpointModeV1Alpha) {
		return false
	}
	if tokenScope := AntigravityAICodeTokenScope(a); tokenScope == antigravity.BusinessAICodeScope {
		return AntigravityAICodeGrantDeniedForScope(a, tokenScope)
	}
	return AntigravityAICodeScope(a.Metadata).BlocksAICode()
}
