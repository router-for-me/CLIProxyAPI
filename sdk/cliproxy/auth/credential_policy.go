package auth

import "strings"

const (
	// CredentialPolicyCodexAlphaSearchV1 selects credentials supported by Codex Alpha Search.
	CredentialPolicyCodexAlphaSearchV1 = "codex_alpha_search_v1"
	// CredentialPolicyCodexModelsV1 selects Codex OAuth credentials, which can read the
	// ChatGPT Codex backend model catalog.
	CredentialPolicyCodexModelsV1 = "codex_models_v1"
)

// NormalizeCredentialPolicy accepts an omitted policy and preserves an unknown
// name so it cannot inadvertently become an unrestricted selection.
func NormalizeCredentialPolicy(policy string) (string, bool) {
	policy = strings.TrimSpace(policy)
	switch strings.ToLower(policy) {
	case CredentialPolicyCodexAlphaSearchV1:
		return CredentialPolicyCodexAlphaSearchV1, true
	case CredentialPolicyCodexModelsV1:
		return CredentialPolicyCodexModelsV1, true
	case "":
		return "", true
	default:
		return policy, false
	}
}

// CredentialPolicyAllows applies a dispatch policy to a credential.
func CredentialPolicyAllows(policy string, auth *Auth) bool {
	policy, valid := NormalizeCredentialPolicy(policy)
	if !valid {
		return false
	}
	if policy == "" {
		return true
	}
	if auth == nil {
		return false
	}
	switch policy {
	case CredentialPolicyCodexAlphaSearchV1:
		if !strings.EqualFold(strings.TrimSpace(auth.Provider), "codex") {
			return false
		}
		switch auth.AuthKind() {
		case AuthKindOAuth:
			return true
		case AuthKindAPIKey:
			return strings.EqualFold(authAttribute(auth, AttributeCodexAlphaSearch), "true")
		default:
			return false
		}
	case CredentialPolicyCodexModelsV1:
		return strings.EqualFold(strings.TrimSpace(auth.Provider), "codex") && auth.AuthKind() == AuthKindOAuth
	default:
		return false
	}
}
