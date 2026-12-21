package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAntigravityAICodeEndpointModeValidationAndV8Mapping(t *testing.T) {
	for _, mode := range []string{"", "v1internal", "auto", "v1alpha", " V1ALPHA "} {
		raw := "config-version: 8\noauth:\n  providers:\n    antigravity:\n      aicode-endpoint-mode: " + mode + "\n"
		if mode == "" {
			raw = "config-version: 8\noauth:\n  providers:\n    antigravity: {}\n"
		}
		if errVal := ValidateV8Config([]byte(raw)); errVal != nil {
			t.Fatalf("ValidateV8Config(mode=%q) error = %v, want nil", mode, errVal)
		}
		cfg, errParse := ParseConfigBytes([]byte(raw))
		if errParse != nil {
			t.Fatalf("ParseConfigBytes(mode=%q) error = %v", mode, errParse)
		}
		wantNorm, ok := NormalizeAntigravityAICodeEndpointMode(mode)
		if !ok {
			t.Fatalf("NormalizeAntigravityAICodeEndpointMode(%q) ok = false", mode)
		}
		if cfg.Antigravity.AICodeEndpointMode != wantNorm {
			t.Fatalf("AICodeEndpointMode = %q, want %q", cfg.Antigravity.AICodeEndpointMode, wantNorm)
		}
		cloned := cfg.CloneForRuntime()
		if cloned.Antigravity.AICodeEndpointMode != wantNorm {
			t.Fatalf("cloned AICodeEndpointMode = %q, want %q", cloned.Antigravity.AICodeEndpointMode, wantNorm)
		}
	}

	for _, invalidCase := range []struct {
		name     string
		raw      string
		validate bool
	}{
		{
			name:     "v8_bogus_mode",
			raw:      "config-version: 8\noauth:\n  providers:\n    antigravity:\n      aicode-endpoint-mode: bogus-mode\n",
			validate: true,
		},
		{
			name:     "v8_typo_v1alph",
			raw:      "config-version: 8\noauth:\n  providers:\n    antigravity:\n      aicode-endpoint-mode: v1alph\n",
			validate: true,
		},
		{
			name:     "legacy_typo_v1alph",
			raw:      "antigravity:\n  aicode-endpoint-mode: v1alph\n",
			validate: false,
		},
	} {
		t.Run(invalidCase.name, func(t *testing.T) {
			if invalidCase.validate {
				if errVal := ValidateV8Config([]byte(invalidCase.raw)); errVal == nil {
					t.Fatalf("ValidateV8Config(%s) accepted invalid aicode-endpoint-mode, want error", invalidCase.name)
				}
			}
			if _, errParse := ParseConfigBytes([]byte(invalidCase.raw)); errParse == nil {
				t.Fatalf("ParseConfigBytes(%s) accepted invalid aicode-endpoint-mode, want error", invalidCase.name)
			}
			cfgPath := filepath.Join(t.TempDir(), "config.yaml")
			if errWrite := os.WriteFile(cfgPath, []byte(invalidCase.raw), 0o600); errWrite != nil {
				t.Fatalf("write temp config: %v", errWrite)
			}
			if _, errOpt := LoadConfigOptional(cfgPath, true); errOpt == nil {
				t.Fatalf("LoadConfigOptional(%s, optional=true) swallowed invalid aicode-endpoint-mode into standby, want error", invalidCase.name)
			}
			if _, errPrep := PrepareConfigBytesForUploadWithOptional([]byte(invalidCase.raw), true); errPrep == nil {
				t.Fatalf("PrepareConfigBytesForUploadWithOptional(%s, optional=true) swallowed invalid aicode-endpoint-mode, want error", invalidCase.name)
			}
		})
	}
}

func TestAntigravitySkipRefreshOnTOSViolationV8MappingAndDefault(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want bool
	}{
		{
			name: "default_false_when_omitted",
			raw:  "config-version: 8\noauth:\n  providers:\n    antigravity: {}\n",
			want: false,
		},
		{
			name: "explicit_false",
			raw:  "config-version: 8\noauth:\n  providers:\n    antigravity:\n      skip-refresh-on-tos-violation: false\n",
			want: false,
		},
		{
			name: "explicit_true",
			raw:  "config-version: 8\noauth:\n  providers:\n    antigravity:\n      skip-refresh-on-tos-violation: true\n",
			want: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if errVal := ValidateV8Config([]byte(tc.raw)); errVal != nil {
				t.Fatalf("ValidateV8Config() error = %v, want nil", errVal)
			}
			cfg, errParse := ParseConfigBytes([]byte(tc.raw))
			if errParse != nil {
				t.Fatalf("ParseConfigBytes() error = %v", errParse)
			}
			if cfg.Antigravity.SkipRefreshOnTOSViolation != tc.want {
				t.Fatalf("SkipRefreshOnTOSViolation = %v, want %v", cfg.Antigravity.SkipRefreshOnTOSViolation, tc.want)
			}
			cloned := cfg.CloneForRuntime()
			if cloned.Antigravity.SkipRefreshOnTOSViolation != tc.want {
				t.Fatalf("cloned SkipRefreshOnTOSViolation = %v, want %v", cloned.Antigravity.SkipRefreshOnTOSViolation, tc.want)
			}
		})
	}
}
