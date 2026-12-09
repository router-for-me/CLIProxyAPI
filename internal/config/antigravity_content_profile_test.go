package config_test

import (
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestAntigravityAGYContentProfileValidation(t *testing.T) {
	cases := []struct {
		name    string
		cfg     config.AntigravityConfig
		wantErr string
	}{
		{name: "agy with cli", cfg: config.AntigravityConfig{ContentProfile: "agy", ClientProfile: "cli"}},
		{name: "agy defaults", cfg: config.AntigravityConfig{ContentProfile: "", ClientProfile: ""}},
		{name: "agy without cli", cfg: config.AntigravityConfig{ContentProfile: "agy", ClientProfile: "hub"}, wantErr: "requires client-profile: cli"},
		{name: "bad content profile", cfg: config.AntigravityConfig{ContentProfile: "other", ClientProfile: "cli"}, wantErr: "expected off or agy"},
		{name: "bad builtin tools", cfg: config.AntigravityConfig{ContentProfile: "agy", ClientProfile: "cli", AGYBuiltinTools: "all"}, wantErr: "expected omit or client"},
		{name: "bad catalog", cfg: config.AntigravityConfig{ContentProfile: "agy", ClientProfile: "cli", AGYToolCatalog: "huge"}, wantErr: "expected compact, off or full"},
		{name: "bad server name", cfg: config.AntigravityConfig{ContentProfile: "agy", ClientProfile: "cli", AGYMCPServerName: "bad name"}, wantErr: "agy-mcp-server-name"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cfg.Validate()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("Validate() error = %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Validate() error = %v, want %q", err, tc.wantErr)
			}
		})
	}
}
