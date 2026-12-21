package auth

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

const (
	AntigravitySignatureGrantScopeMetadataKey       = "cpa_signature_cache_grant"
	AntigravitySignatureGrantBindingMetadataKey     = "cpa_signature_cache_grant_binding"
	AntigravitySignatureGrantHomeBindingMetadataKey = "cpa_signature_cache_grant_home_binding"
)

// AntigravitySignatureGrant identifies a cache namespace and its binding to the
// current token pair. Only a retained identity can be sent back to Home.
type AntigravitySignatureGrant struct {
	Identity string
	Binding  string
	Retained bool
}

// AntigravitySignatureGrant resolves a full credential using the host's enum
// scope. A managed executor may use the dispatched scope only after the
// refresh token has been removed.
func (a *Auth) AntigravitySignatureGrant(homeScope string) AntigravitySignatureGrant {
	refresh := authMetadataString(a, "refresh_token")
	access := authMetadataString(a, "access_token")
	if refresh == "" && access == "" {
		return AntigravitySignatureGrant{}
	}
	homeScope = strings.TrimSpace(homeScope)
	if homeScope == "" && refresh == "" {
		homeScope = strings.TrimSpace(a.Attributes[AntigravityModelEnumHomeScopeAttribute])
	}
	digest := sha256.Sum256([]byte(refresh + "\x00" + access))
	binding := "grant:" + hex.EncodeToString(digest[:8])
	grant := AntigravitySignatureGrant{Binding: binding, Identity: binding}
	if retained := authMetadataString(a, AntigravitySignatureGrantScopeMetadataKey); retained != "" {
		homeBinding := authMetadataString(a, AntigravitySignatureGrantHomeBindingMetadataKey)
		if authMetadataString(a, AntigravitySignatureGrantBindingMetadataKey) == binding ||
			(homeBinding != "" && homeBinding == AntigravitySignatureGrantHomeBinding(homeScope)) {
			grant.Identity, grant.Retained = retained, true
			return grant
		}
	}
	if homeScope != "" {
		grant.Identity = AntigravitySignatureGrantFromEnumScope(homeScope)
	}
	return grant
}

// AntigravitySignatureGrantFromEnumScope derives the initial cache identity from the Home scope.
func AntigravitySignatureGrantFromEnumScope(enumScope string) string {
	enumScope = strings.TrimSpace(enumScope)
	if enumScope == "" {
		return ""
	}
	digest := sha256.Sum256([]byte(enumScope))
	return "home-grant:" + hex.EncodeToString(digest[:8])
}

// AntigravitySignatureGrantHomeBinding authenticates the retained identity
// on older managed snapshots without a refresh token.
func AntigravitySignatureGrantHomeBinding(enumScope string) string {
	enumScope = strings.TrimSpace(enumScope)
	if enumScope == "" {
		return ""
	}
	digest := sha256.Sum256([]byte(enumScope))
	return "home-bind:" + hex.EncodeToString(digest[:8])
}

// BindAntigravitySignatureGrant binds a pre-refresh identity to the current
// tokens. A scope is supplied by the authoritative host after rotation.
func (a *Auth) BindAntigravitySignatureGrant(identity, homeScope string) {
	if a == nil || a.Metadata == nil {
		return
	}
	delete(a.Metadata, AntigravitySignatureGrantScopeMetadataKey)
	delete(a.Metadata, AntigravitySignatureGrantBindingMetadataKey)
	delete(a.Metadata, AntigravitySignatureGrantHomeBindingMetadataKey)
	if identity == "" {
		return
	}
	binding := a.AntigravitySignatureGrant("").Binding
	if binding == "" {
		return
	}
	a.Metadata[AntigravitySignatureGrantScopeMetadataKey] = identity
	a.Metadata[AntigravitySignatureGrantBindingMetadataKey] = binding
	if homeBinding := AntigravitySignatureGrantHomeBinding(homeScope); homeBinding != "" {
		a.Metadata[AntigravitySignatureGrantHomeBindingMetadataKey] = homeBinding
	}
}
