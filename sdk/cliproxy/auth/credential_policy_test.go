package auth

import "testing"

func TestCredentialPolicyCodexModelsV1AllowsOnlyCodexOAuth(t *testing.T) {
	policy, valid := NormalizeCredentialPolicy(" CODEX_MODELS_V1 ")
	if !valid || policy != CredentialPolicyCodexModelsV1 {
		t.Fatalf("normalized policy = %q, %v, want %q, true", policy, valid, CredentialPolicyCodexModelsV1)
	}
	tests := []struct {
		name string
		auth *Auth
		want bool
	}{
		{name: "codex oauth", auth: &Auth{Provider: "codex", Metadata: map[string]any{"access_token": "token"}}, want: true},
		{name: "codex api key", auth: &Auth{Provider: "codex", Attributes: map[string]string{AttributeAPIKey: "sk-test"}}, want: false},
		{name: "codex api key with alpha search", auth: &Auth{Provider: "codex", Attributes: map[string]string{AttributeAPIKey: "sk-test", AttributeCodexAlphaSearch: "true"}}, want: false},
		{name: "other provider oauth", auth: &Auth{Provider: "claude", Metadata: map[string]any{"access_token": "token"}}, want: false},
		{name: "nil auth", auth: nil, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := CredentialPolicyAllows(policy, tt.auth); got != tt.want {
				t.Fatalf("CredentialPolicyAllows() = %v, want %v", got, tt.want)
			}
		})
	}
}
