package cmd

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
)

func TestAntigravityLoginAuthOptions(t *testing.T) {
	enterprise := antigravity.AuthModeBusinessLicensedEnterprise
	for _, tc := range []struct {
		name, mode, projectID string
		wantMode, wantProject string
		wantErr               bool
	}{
		{name: "no flags keeps the consumer flow"},
		{name: "consumer", mode: "personal_consumer", wantMode: "personal_consumer"},
		{name: "enterprise", mode: " Business_Licensed_Enterprise ", projectID: " acme-gemini-prod ", wantMode: enterprise, wantProject: "acme-gemini-prod"},
		{name: "enterprise without a project is left to the login", mode: enterprise, wantMode: enterprise},
		{name: "project without a mode", projectID: "acme-gemini-prod", wantErr: true},
		{name: "project with the consumer mode", mode: "personal_consumer", projectID: "acme-gemini-prod", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, errOpts := antigravityLoginAuthOptions(&LoginOptions{
				NoBrowser:            true,
				CallbackPort:         51199,
				ProxyURL:             "direct",
				AntigravityAuthMode:  tc.mode,
				AntigravityProjectID: tc.projectID,
			})
			if tc.wantErr {
				if errOpts == nil {
					t.Fatal("antigravityLoginAuthOptions() error = nil, want a rejected project")
				}
				return
			}
			if errOpts != nil {
				t.Fatalf("antigravityLoginAuthOptions() error = %v", errOpts)
			}
			if !got.NoBrowser || got.CallbackPort != 51199 || got.ProxyURL != "direct" {
				t.Fatalf("shared login options were not carried over: %+v", got)
			}
			mode, hasMode := got.Metadata[sdkAuth.AntigravityAuthModeMetadataKey]
			if mode != tc.wantMode || hasMode != (tc.wantMode != "") || got.ProjectID != tc.wantProject {
				t.Fatalf("auth mode = %q (set=%v), project = %q; want %q, %q", mode, hasMode, got.ProjectID, tc.wantMode, tc.wantProject)
			}
		})
	}
}
