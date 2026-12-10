package auth

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
)

func TestBuildAntigravityLoginAuthRecordsAuthMode(t *testing.T) {
	token := &antigravity.TokenResponse{AccessToken: "access", RefreshToken: "refresh", ExpiresIn: 3600}

	enterprise := BuildAntigravityLoginAuth(token, "admin@acme.example", "10001", antigravity.LoginProject{
		ID:       "acme-gemini-prod",
		PaidTier: "enterprise-tier",
		AuthMode: antigravity.AuthModeBusinessLicensedEnterprise,
	})
	if enterprise == nil {
		t.Fatal("BuildAntigravityLoginAuth() returned nil for an enterprise login")
	}
	if got, _ := enterprise.Metadata["auth_mode"].(string); got != antigravity.AuthModeBusinessLicensedEnterprise {
		t.Fatalf("Metadata[auth_mode] = %q, want %q", got, antigravity.AuthModeBusinessLicensedEnterprise)
	}
	if got, _ := enterprise.Metadata["project_id"].(string); got != "acme-gemini-prod" {
		t.Fatalf("Metadata[project_id] = %q, want acme-gemini-prod", got)
	}

	consumer := BuildAntigravityLoginAuth(token, "user@example.com", "10002", antigravity.LoginProject{ID: "consumer-proj-1"})
	if consumer == nil {
		t.Fatal("BuildAntigravityLoginAuth() returned nil for a consumer login")
	}
	if _, present := consumer.Metadata["auth_mode"]; present {
		t.Fatal("a login without a chosen mode must not write auth_mode")
	}
}
