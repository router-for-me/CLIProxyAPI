package main

import (
	"bytes"
	"path/filepath"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestArgvEnablesBoolFlag(t *testing.T) {
	tests := []struct {
		name string
		args []string
		flag string
		want bool
	}{
		{name: "bare long flag", args: []string{"--discover-json"}, flag: "discover-json", want: true},
		{name: "assigned true", args: []string{"--discover-json=true"}, flag: "discover-json", want: true},
		{name: "assigned false", args: []string{"--discover-json=false"}, flag: "discover-json", want: false},
		{name: "does not match timeout", args: []string{"--discover-timeout", "3"}, flag: "discover", want: false},
		{name: "bare discover", args: []string{"--discover"}, flag: "discover", want: true},
		{name: "stops at terminator", args: []string{"--", "--discover-json"}, flag: "discover-json", want: false},
		{name: "stops at non-flag", args: []string{"foo", "--discover-json"}, flag: "discover-json", want: false},
		{name: "skips config value", args: []string{"--config", "config.yaml", "--discover-json"}, flag: "discover-json", want: true},
		{name: "bare check-config", args: []string{"-check-config"}, flag: "check-config", want: true},
		{name: "check-config before config flag", args: []string{"-check-config", "-config", "config.yaml"}, flag: "check-config", want: true},
		{name: "check-config disabled explicitly", args: []string{"--check-config=false"}, flag: "check-config", want: false},
		{name: "config value matching check-config flag name", args: []string{"-config", "-check-config"}, flag: "check-config", want: false},
		{name: "google-ultra-login before check-config", args: []string{"-google-ultra-login", "-check-config", "-config", "config.yaml"}, flag: "check-config", want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := argvEnablesBoolFlag(tt.args, tt.flag); got != tt.want {
				t.Fatalf("argvEnablesBoolFlag(%v, %q) = %t, want %t", tt.args, tt.flag, got, tt.want)
			}
		})
	}
}

func TestShouldEnableExampleAPIKeySafeMode(t *testing.T) {
	cfgWithExampleKey := &config.Config{
		SDKConfig: config.SDKConfig{
			APIKeys: []string{"real-key", " your-api-key-1 "},
		},
	}
	cfgWithRealKey := &config.Config{
		SDKConfig: config.SDKConfig{
			APIKeys: []string{"real-key"},
		},
	}

	tests := []struct {
		name               string
		cfg                *config.Config
		commandMode        bool
		tuiMode            bool
		standalone         bool
		cloudConfigMissing bool
		homeMode           bool
		want               bool
	}{
		{
			name: "normal server with example key",
			cfg:  cfgWithExampleKey,
			want: true,
		},
		{
			name:       "standalone tui with example key",
			cfg:        cfgWithExampleKey,
			tuiMode:    true,
			standalone: true,
			want:       true,
		},
		{
			name:        "pure tui client is not blocked",
			cfg:         cfgWithExampleKey,
			tuiMode:     true,
			standalone:  false,
			commandMode: false,
			want:        false,
		},
		{
			name:        "one-shot command is not blocked",
			cfg:         cfgWithExampleKey,
			commandMode: true,
			want:        false,
		},
		{
			name:     "home mode is not blocked",
			cfg:      cfgWithExampleKey,
			homeMode: true,
			want:     false,
		},
		{
			name:               "cloud standby without config is not blocked",
			cfg:                cfgWithExampleKey,
			cloudConfigMissing: true,
			want:               false,
		},
		{
			name: "normal server with real key",
			cfg:  cfgWithRealKey,
			want: false,
		},
		{
			name: "nil config",
			cfg:  nil,
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := shouldEnableExampleAPIKeySafeMode(tt.cfg, tt.commandMode, tt.tuiMode, tt.standalone, tt.cloudConfigMissing, tt.homeMode)
			if got != tt.want {
				t.Fatalf("shouldEnableExampleAPIKeySafeMode() = %t, want %t", got, tt.want)
			}
		})
	}
}

func TestHomeConfigPayloadPortApplication(t *testing.T) {
	tests := []struct {
		name     string
		yamlBody string
		wantPort int
	}{
		{
			name:     "custom port honored",
			yamlBody: "port: 9090\n",
			wantPort: 9090,
		},
		{
			name:     "custom port 8327 honored",
			yamlBody: "port: 8327\n",
			wantPort: 8327,
		},
		{
			name:     "missing port defaults to 8317",
			yamlBody: "debug: true\n",
			wantPort: 8317,
		},
		{
			name:     "standard port 8317 preserved",
			yamlBody: "port: 8317\n",
			wantPort: 8317,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parsed, errParse := config.ParseConfigBytes([]byte(tt.yamlBody))
			if errParse != nil {
				t.Fatalf("ParseConfigBytes() error = %v", errParse)
			}
			if parsed == nil {
				parsed = &config.Config{}
			}
			parsed.Port = config.NormalizeHomePort(parsed.Port)
			if parsed.Port != tt.wantPort {
				t.Fatalf("parsed.Port = %d, want %d", parsed.Port, tt.wantPort)
			}
		})
	}
}

func TestResolveManagementBaseURL(t *testing.T) {
	tests := []struct {
		name    string
		flagURL string
		cfg     *config.Config
		want    string
	}{
		{
			name:    "flag takes highest precedence",
			flagURL: "https://flag.example.com",
			cfg: &config.Config{
				RemoteManagement: config.RemoteManagement{
					BaseURL: "https://cfg.example.com",
				},
				Port: 9000,
			},
			want: "https://flag.example.com",
		},
		{
			name:    "config base url used when flag is empty",
			flagURL: "",
			cfg: &config.Config{
				RemoteManagement: config.RemoteManagement{
					BaseURL: "https://cfg.example.com",
				},
				Port: 9000,
			},
			want: "https://cfg.example.com",
		},
		{
			name:    "config port used when neither flag nor base url provided",
			flagURL: "",
			cfg: &config.Config{
				Port: 9090,
			},
			want: "http://127.0.0.1:9090",
		},
		{
			name:    "nil config falls back to default port 8317",
			flagURL: "",
			cfg:     nil,
			want:    "http://127.0.0.1:8317",
		},
		{
			name:    "zero port falls back to default port 8317",
			flagURL: "",
			cfg: &config.Config{
				Port: 0,
			},
			want: "http://127.0.0.1:8317",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := resolveManagementBaseURL(tt.flagURL, tt.cfg)
			if got != tt.want {
				t.Fatalf("resolveManagementBaseURL(%q, %v) = %q, want %q", tt.flagURL, tt.cfg, got, tt.want)
			}
		})
	}
}

func TestLoadPluginBootstrapConfigDoesNotRewriteFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	raw := []byte("port: 8317\nmanagement:\n  secret-key: bootstrap-secret\n")
	if errCreate := config.CreateConfigFile(path, raw); errCreate != nil {
		t.Fatal(errCreate)
	}
	cfg := loadPluginBootstrapConfig(path)
	if cfg.Port != 8317 || cfg.ServerID != "" {
		t.Fatalf("plugin config port = %d, server ID = %q", cfg.Port, cfg.ServerID)
	}
	got, errRead := config.ReadConfigFile(path)
	if errRead != nil || !bytes.Equal(got, raw) {
		t.Fatalf("plugin bootstrap changed the config: %q, %v", got, errRead)
	}
}

func TestParseObjectStoreAllowUnconditional(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		want    bool
		wantErr bool
	}{
		{name: "empty defaults false", raw: "", want: false},
		{name: "whitespace defaults false", raw: "   ", want: false},
		{name: "true", raw: "true", want: true},
		{name: "uppercase TRUE", raw: "TRUE", want: true},
		{name: "numeric 1", raw: "1", want: true},
		{name: "false", raw: "false", want: false},
		{name: "numeric 0", raw: "0", want: false},
		{name: "invalid value", raw: "yes", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, errParse := parseObjectStoreAllowUnconditional(tt.raw)
			if tt.wantErr {
				if errParse == nil {
					t.Fatalf("parseObjectStoreAllowUnconditional(%q) error = nil, want error", tt.raw)
				}
				return
			}
			if errParse != nil {
				t.Fatalf("parseObjectStoreAllowUnconditional(%q) unexpected error: %v", tt.raw, errParse)
			}
			if got != tt.want {
				t.Fatalf("parseObjectStoreAllowUnconditional(%q) = %t, want %t", tt.raw, got, tt.want)
			}
		})
	}
}
