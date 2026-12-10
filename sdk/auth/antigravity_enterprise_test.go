package auth

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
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
	if _, present := consumer.Metadata["quota_project"]; present {
		t.Fatal("a consumer login must leave a stored quota_project untouched")
	}
}

// The authorization response may omit scope. Enterprise verification mints an
// AICode-scoped token, so the saved credential must not be marked scope-denied.
func TestBuildAntigravityLoginAuthRecordsVerifiedAICodeGrant(t *testing.T) {
	scopeless := &antigravity.TokenResponse{AccessToken: "access", RefreshToken: "refresh", ExpiresIn: 3600}
	for _, tc := range []struct {
		name    string
		project antigravity.LoginProject
		want    bool
	}{
		{"verified enterprise grant", antigravity.LoginProject{ID: "acme-gemini-prod", AuthMode: antigravity.AuthModeBusinessLicensedEnterprise, AICodeScopeVerified: true}, true},
		{"unverified login without scope", antigravity.LoginProject{ID: "consumer-proj-1"}, false},
	} {
		record := BuildAntigravityLoginAuth(scopeless, "admin@acme.example", "10001", tc.project)
		if record == nil {
			t.Fatalf("%s: BuildAntigravityLoginAuth() returned nil", tc.name)
		}
		if got, _ := record.Metadata["aicode_scope_granted"].(bool); got != tc.want {
			t.Errorf("%s: aicode_scope_granted = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A stored quota_project outranks project_id. An enterprise login writes an
// empty value so the save merge cannot restore a project it never verified.
func TestBuildAntigravityLoginAuthClearsStaleEnterpriseQuotaProject(t *testing.T) {
	token := &antigravity.TokenResponse{AccessToken: "access", RefreshToken: "refresh", ExpiresIn: 3600}
	record := BuildAntigravityLoginAuth(token, "admin@acme.example", "10001", antigravity.LoginProject{
		ID:       "new-project",
		AuthMode: antigravity.AuthModeBusinessLicensedEnterprise,
	})
	if record == nil {
		t.Fatal("BuildAntigravityLoginAuth() returned nil")
	}
	coreauth.MergeExistingAuthMetadata(record, map[string]any{"quota_project": "old-project", "priority": float64(4)})
	if got := coreauth.ResolveAntigravityAICodeQuotaProject(record); got != "new-project" {
		t.Fatalf("quota project after merge = %q, want the verified new-project", got)
	}
	if got, _ := record.Metadata["priority"].(float64); got != 4 {
		t.Fatalf("priority = %v, want operator metadata preserved", record.Metadata["priority"])
	}
}
