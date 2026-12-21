package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
)

type cliCheckConfigDiagnostic struct {
	Stage   string `json:"stage"`
	Code    string `json:"code"`
	Field   string `json:"field,omitempty"`
	Message string `json:"message"`
}

type cliCheckConfigRoutingSummary struct {
	Strategy                string         `json:"strategy"`
	SessionAffinity         bool           `json:"session_affinity"`
	CooldownStatusCode      int            `json:"cooldown_status_code"`
	ForceModelPrefix        bool           `json:"force_model_prefix"`
	SynthesizedCredentials  int            `json:"synthesized_credentials"`
	CredentialsByProvider   map[string]int `json:"credentials_by_provider"`
	OAuthModelAliasChannels int            `json:"oauth_model_alias_channels"`
	OAuthExcludedChannels   int            `json:"oauth_excluded_channels"`
}

type cliCheckConfigSummary struct {
	Host                  string                       `json:"host"`
	Port                  int                          `json:"port"`
	TLSEnabled            bool                         `json:"tls_enabled"`
	AuthDir               string                       `json:"auth_dir"`
	APIKeyCount           int                          `json:"api_key_count"`
	ManagementEnabled     bool                         `json:"management_enabled"`
	PluginsEnabled        bool                         `json:"plugins_enabled"`
	TrustedProxyCount     int                          `json:"trusted_proxy_count"`
	ExampleAPIKeySafeMode bool                         `json:"example_api_key_safe_mode"`
	Routing               cliCheckConfigRoutingSummary `json:"routing"`
}

type cliCheckConfigReport struct {
	Valid      bool                       `json:"valid"`
	ConfigPath string                     `json:"config_path"`
	SourceHash string                     `json:"source_hash,omitempty"`
	Summary    *cliCheckConfigSummary     `json:"summary,omitempty"`
	Errors     []cliCheckConfigDiagnostic `json:"errors"`
	Warnings   []cliCheckConfigDiagnostic `json:"warnings"`
}

func TestCheckConfigValidReadOnlySubprocess(t *testing.T) {
	// Occupy the configured port to prove -check-config never attempts to bind it.
	listener, errListen := net.Listen("tcp", "127.0.0.1:0")
	if errListen != nil {
		t.Fatal(errListen)
	}
	t.Cleanup(func() {
		_ = listener.Close()
	})
	occupiedPort := listener.Addr().(*net.TCPAddr).Port

	dir := t.TempDir()
	authDir := filepath.Join(dir, "auths")
	kvPath := filepath.Join(dir, "kv.db")
	configPath := filepath.Join(dir, "config.yaml")

	rawConfig := fmt.Sprintf(`config-version: 8
server:
  server-id: ""
  host: "127.0.0.1"
  port: %d
  trusted-proxies:
    - "127.0.0.1"
  kv-store:
    path: %q
management:
  secret-key: "plaintext-preflight-secret"
observability:
  logging-to-file: true
oauth:
  auth-dir: %q
access:
  api-keys:
    - "preflight-real-key"
routing:
  strategy: "weighted-round-robin"
  session-affinity: true
  session-affinity-ttl: "30m"
  cooldown:
    status-code: 529
api-keys:
  openai-compatibility:
    - name: "openrouter"
      base-url: "https://openrouter.ai/api/v1"
      keys:
        - api-key: "sk-compat-secret"
          weight: 2
`, occupiedPort, kvPath, authDir)

	if errWrite := os.WriteFile(configPath, []byte(rawConfig), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	beforeInfo, errStatBefore := os.Stat(configPath)
	if errStatBefore != nil {
		t.Fatal(errStatBefore)
	}
	sum := sha256.Sum256([]byte(rawConfig))
	wantHash := hex.EncodeToString(sum[:])

	command, stdout, stderr := newServerExitCommand(t, dir, "-check-config", "-config", configPath)
	// Inject remote store and cloud env vars to ensure -check-config stays local and read-only.
	command.Env = append(command.Env,
		"DEPLOY=cloud",
		"HOME_JWT=invalid.jwt.token",
		"PGSTORE_DSN=postgres://127.0.0.1:1/cliproxy?sslmode=disable",
		"OBJECTSTORE_ENDPOINT=http://127.0.0.1:1",
		"GITSTORE_GIT_URL=http://127.0.0.1:1/repo.git",
	)

	errRun := command.Run()
	if errRun != nil || command.ProcessState == nil || command.ProcessState.ExitCode() != 0 {
		t.Fatalf("expected exit code 0 for valid -check-config, got err=%v exit=%v\nstdout:\n%s\nstderr:\n%s",
			errRun, command.ProcessState, stdout.String(), stderr.String())
	}

	outStr := stdout.String()
	if strings.Contains(outStr, "CLIProxyAPI Version:") {
		t.Fatalf("expected pure JSON stdout without version banner, got:\n%s", outStr)
	}
	for _, secret := range []string{"plaintext-preflight-secret", "preflight-real-key", "sk-compat-secret"} {
		if strings.Contains(outStr, secret) {
			t.Fatalf("stdout leaked secret %q:\n%s", secret, outStr)
		}
	}

	var report cliCheckConfigReport
	if errUnmarshal := json.Unmarshal([]byte(outStr), &report); errUnmarshal != nil {
		t.Fatalf("stdout is not valid JSON: %v\nstdout:\n%s", errUnmarshal, outStr)
	}
	if !report.Valid {
		t.Fatalf("report.Valid = false, want true (errors=%+v)", report.Errors)
	}
	if report.ConfigPath != configPath {
		t.Fatalf("report.ConfigPath = %q, want %q", report.ConfigPath, configPath)
	}
	if report.SourceHash != wantHash {
		t.Fatalf("report.SourceHash = %q, want %q", report.SourceHash, wantHash)
	}
	if len(report.Errors) != 0 {
		t.Fatalf("len(report.Errors) = %d, want 0 (%+v)", len(report.Errors), report.Errors)
	}
	if len(report.Warnings) != 0 {
		t.Fatalf("len(report.Warnings) = %d, want 0 (%+v)", len(report.Warnings), report.Warnings)
	}
	if report.Summary == nil {
		t.Fatal("report.Summary = nil, want populated summary")
	}
	if report.Summary.Host != "127.0.0.1" || report.Summary.Port != occupiedPort {
		t.Fatalf("summary host:port = %q:%d, want 127.0.0.1:%d", report.Summary.Host, report.Summary.Port, occupiedPort)
	}
	if report.Summary.AuthDir != authDir {
		t.Fatalf("summary.AuthDir = %q, want %q", report.Summary.AuthDir, authDir)
	}
	if !report.Summary.ManagementEnabled || report.Summary.APIKeyCount != 1 || report.Summary.TrustedProxyCount != 1 {
		t.Fatalf("unexpected summary counts: %+v", report.Summary)
	}
	if report.Summary.Routing.Strategy != "weighted-round-robin" ||
		!report.Summary.Routing.SessionAffinity ||
		report.Summary.Routing.CooldownStatusCode != 529 ||
		report.Summary.Routing.SynthesizedCredentials != 1 {
		t.Fatalf("unexpected routing summary: %+v", report.Summary.Routing)
	}

	// Verify strict read-only behavior: file bytes and mtime must be unchanged, and no runtime artifacts created.
	afterBytes, errReadAfter := os.ReadFile(configPath)
	if errReadAfter != nil {
		t.Fatal(errReadAfter)
	}
	if !bytes.Equal(afterBytes, []byte(rawConfig)) {
		t.Fatalf("config file was modified by -check-config:\ngot:\n%s\nwant:\n%s", string(afterBytes), rawConfig)
	}
	afterInfo, errStatAfter := os.Stat(configPath)
	if errStatAfter != nil {
		t.Fatal(errStatAfter)
	}
	if !afterInfo.ModTime().Equal(beforeInfo.ModTime()) {
		t.Fatalf("config file mtime changed: before=%v after=%v", beforeInfo.ModTime(), afterInfo.ModTime())
	}
	for _, unexpectedPath := range []string{authDir, kvPath, filepath.Join(dir, "logs"), filepath.Join(dir, "static")} {
		if _, errStat := os.Stat(unexpectedPath); !os.IsNotExist(errStat) {
			t.Fatalf("expected %q not to be created by -check-config (stat err=%v)", unexpectedPath, errStat)
		}
	}
}

func TestCheckConfigInvalidOutputsJSONAndExitsNonZero(t *testing.T) {
	tests := []struct {
		name        string
		writeFile   bool
		content     string
		wantStage   string
		wantCode    string
		wantMessage string
	}{
		{
			name:      "missing_file",
			writeFile: false,
			wantStage: "load",
			wantCode:  "config_read_failed",
		},
		{
			name:        "malformed_yaml",
			writeFile:   true,
			content:     "routing: [\n",
			wantStage:   "parse",
			wantCode:    "config_parse_failed",
			wantMessage: "parse config",
		},
		{
			name:        "invalid_routing_strategy",
			writeFile:   true,
			content:     "server:\n  port: 8317\nrouting:\n  strategy: invalid-mode\n",
			wantStage:   "routing",
			wantCode:    "invalid_routing_strategy",
			wantMessage: "routing.strategy",
		},
		{
			name:        "invalid_tls_files",
			writeFile:   true,
			content:     "server:\n  port: 8317\n  tls:\n    enable: true\n    cert: /nonexistent/cert.pem\n    key: /nonexistent/key.pem\n",
			wantStage:   "listener",
			wantCode:    "invalid_tls_keypair",
			wantMessage: "tls",
		},
		{
			name:        "invalid_upstream_base_url",
			writeFile:   true,
			content:     "server:\n  port: 8317\napi-keys:\n  openai-compatibility:\n    - name: broken\n      base-url: ftp://bad.example/v1\n      keys:\n        - api-key: sk-test\n",
			wantStage:   "routing",
			wantCode:    "invalid_base_url",
			wantMessage: "base-url",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			configPath := filepath.Join(dir, "config.yaml")
			if tt.writeFile {
				if errWrite := os.WriteFile(configPath, []byte(tt.content), 0o600); errWrite != nil {
					t.Fatal(errWrite)
				}
			}

			command, stdout, stderr := newServerExitCommand(t, dir, "-check-config", "-config", configPath)
			errRun := command.Run()
			if errRun == nil || command.ProcessState == nil || command.ProcessState.ExitCode() == 0 {
				t.Fatalf("expected non-zero exit code for %s, got err=%v exit=%v\nstdout:\n%s\nstderr:\n%s",
					tt.name, errRun, command.ProcessState, stdout.String(), stderr.String())
			}

			outStr := stdout.String()
			if strings.Contains(outStr, "CLIProxyAPI Version:") {
				t.Fatalf("expected pure JSON stdout without version banner, got:\n%s", outStr)
			}

			var report cliCheckConfigReport
			if errUnmarshal := json.Unmarshal([]byte(outStr), &report); errUnmarshal != nil {
				t.Fatalf("stdout is not valid JSON: %v\nstdout:\n%s\nstderr:\n%s", errUnmarshal, outStr, stderr.String())
			}
			if report.Valid {
				t.Fatalf("report.Valid = true, want false")
			}
			if len(report.Errors) == 0 {
				t.Fatalf("expected at least one validation error in report: %+v", report)
			}

			matched := false
			for _, diag := range report.Errors {
				if diag.Stage != tt.wantStage || diag.Code != tt.wantCode || strings.TrimSpace(diag.Message) == "" {
					continue
				}
				if tt.wantMessage == "" || strings.Contains(strings.ToLower(diag.Message), strings.ToLower(tt.wantMessage)) {
					matched = true
					break
				}
			}
			if !matched {
				t.Fatalf("expected error with stage=%q code=%q message=%q, got: %+v", tt.wantStage, tt.wantCode, tt.wantMessage, report.Errors)
			}
		})
	}
}

func TestCheckConfigDefaultPathAndExampleKeyWarning(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	rawConfig := "config-version: 8\nserver:\n  port: 8317\naccess:\n  api-keys:\n    - your-api-key-1\n"
	if errWrite := os.WriteFile(configPath, []byte(rawConfig), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}

	command, stdout, stderr := newServerExitCommand(t, dir, "--check-config")
	errRun := command.Run()
	if errRun != nil || command.ProcessState == nil || command.ProcessState.ExitCode() != 0 {
		t.Fatalf("expected exit code 0, got err=%v exit=%v\nstdout:\n%s\nstderr:\n%s",
			errRun, command.ProcessState, stdout.String(), stderr.String())
	}

	var report cliCheckConfigReport
	if errUnmarshal := json.Unmarshal(stdout.Bytes(), &report); errUnmarshal != nil {
		t.Fatalf("stdout is not valid JSON: %v\nstdout:\n%s", errUnmarshal, stdout.String())
	}
	if !report.Valid {
		t.Fatalf("report.Valid = false, want true (errors=%+v)", report.Errors)
	}
	if report.Summary == nil || !report.Summary.ExampleAPIKeySafeMode {
		t.Fatalf("expected summary.ExampleAPIKeySafeMode = true, got %+v", report.Summary)
	}
	foundWarning := false
	for _, warn := range report.Warnings {
		if warn.Code == "example_api_keys" {
			foundWarning = true
			break
		}
	}
	if !foundWarning {
		t.Fatalf("expected warning code example_api_keys, got %+v", report.Warnings)
	}

	afterBytes, errRead := os.ReadFile(configPath)
	if errRead != nil || string(afterBytes) != rawConfig {
		t.Fatalf("config.yaml was modified or unreadable: err=%v got=%q", errRead, string(afterBytes))
	}
}

func TestCheckConfigSkipsPluginBootstrapExecution(t *testing.T) {
	dir := t.TempDir()
	pluginsDir := filepath.Join(dir, "plugins")
	if errMkdir := os.MkdirAll(pluginsDir, 0o700); errMkdir != nil {
		t.Fatal(errMkdir)
	}
	// Place invalid binary files matching Unix and Windows plugin extensions.
	for _, name := range []string{"broken.so", "broken.dylib", "broken.dll"} {
		if errWrite := os.WriteFile(filepath.Join(pluginsDir, name), []byte("not-a-shared-library"), 0o600); errWrite != nil {
			t.Fatal(errWrite)
		}
	}

	configPath := filepath.Join(dir, "config.yaml")
	rawConfig := fmt.Sprintf("config-version: 8\nserver:\n  port: 8317\nplugins:\n  enabled: true\n  dir: %q\n", pluginsDir)
	if errWrite := os.WriteFile(configPath, []byte(rawConfig), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}

	command, stdout, stderr := newServerExitCommand(t, dir, "-check-config", "-config", configPath)
	errRun := command.Run()
	if errRun != nil || command.ProcessState == nil || command.ProcessState.ExitCode() != 0 {
		t.Fatalf("expected exit code 0 with plugins enabled, got err=%v exit=%v\nstdout:\n%s\nstderr:\n%s",
			errRun, command.ProcessState, stdout.String(), stderr.String())
	}
	if strings.Contains(stderr.String(), "dlopen") || strings.Contains(stderr.String(), "preflight probe") {
		t.Fatalf("expected -check-config to skip plugin loading, got stderr:\n%s", stderr.String())
	}

	var report cliCheckConfigReport
	if errUnmarshal := json.Unmarshal(stdout.Bytes(), &report); errUnmarshal != nil {
		t.Fatalf("stdout is not valid JSON: %v\nstdout:\n%s", errUnmarshal, stdout.String())
	}
	if !report.Valid || report.Summary == nil || !report.Summary.PluginsEnabled {
		t.Fatalf("expected valid report with plugins_enabled=true, got %+v", report)
	}
}

func TestCheckConfigWithPrecedingBoolFlagSkipsBannerAndPlugins(t *testing.T) {
	dir := t.TempDir()
	pluginsDir := filepath.Join(dir, "plugins")
	if errMkdir := os.MkdirAll(pluginsDir, 0o700); errMkdir != nil {
		t.Fatal(errMkdir)
	}
	for _, name := range []string{"broken.so", "broken.dylib", "broken.dll"} {
		if errWrite := os.WriteFile(filepath.Join(pluginsDir, name), []byte("not-a-shared-library"), 0o600); errWrite != nil {
			t.Fatal(errWrite)
		}
	}

	configPath := filepath.Join(dir, "config.yaml")
	rawConfig := fmt.Sprintf("config-version: 8\nserver:\n  port: 8317\nplugins:\n  enabled: true\n  dir: %q\n", pluginsDir)
	if errWrite := os.WriteFile(configPath, []byte(rawConfig), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}

	command, stdout, stderr := newServerExitCommand(t, dir, "-google-ultra-login", "-check-config", "-config", configPath)
	errRun := command.Run()
	if errRun != nil || command.ProcessState == nil || command.ProcessState.ExitCode() != 0 {
		t.Fatalf("expected exit code 0, got err=%v exit=%v\nstdout:\n%s\nstderr:\n%s",
			errRun, command.ProcessState, stdout.String(), stderr.String())
	}
	if strings.Contains(stdout.String(), "CLIProxyAPI Version:") {
		t.Fatalf("expected pure JSON stdout without version banner, got:\n%s", stdout.String())
	}
	if strings.Contains(stderr.String(), "dlopen") || strings.Contains(stderr.String(), "preflight probe") {
		t.Fatalf("expected -check-config to skip plugin bootstrap, got stderr:\n%s", stderr.String())
	}

	var report cliCheckConfigReport
	if errUnmarshal := json.Unmarshal(stdout.Bytes(), &report); errUnmarshal != nil {
		t.Fatalf("stdout is not valid JSON: %v\nstdout:\n%s", errUnmarshal, stdout.String())
	}
	if !report.Valid || report.Summary == nil || !report.Summary.PluginsEnabled {
		t.Fatalf("expected valid report with plugins_enabled=true, got %+v", report)
	}
}

func TestCheckConfigNormalizationWarningsDoNotPolluteStdout(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	rawConfig := "config-version: 8\nserver:\n  port: 8317\nobservability:\n  usage:\n    redis-usage-queue-retention-seconds: 4000\n"
	if errWrite := os.WriteFile(configPath, []byte(rawConfig), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}

	command, stdout, stderr := newServerExitCommand(t, dir, "-check-config", "-config", configPath)
	errRun := command.Run()
	if errRun != nil || command.ProcessState == nil || command.ProcessState.ExitCode() != 0 {
		t.Fatalf("expected exit code 0, got err=%v exit=%v\nstdout:\n%s\nstderr:\n%s",
			errRun, command.ProcessState, stdout.String(), stderr.String())
	}

	var report cliCheckConfigReport
	if errUnmarshal := json.Unmarshal(stdout.Bytes(), &report); errUnmarshal != nil {
		t.Fatalf("stdout is not valid JSON when parser emits warning: %v\nstdout:\n%s\nstderr:\n%s",
			errUnmarshal, stdout.String(), stderr.String())
	}
	if !report.Valid {
		t.Fatalf("expected valid report, got errors=%+v", report.Errors)
	}
	if !strings.Contains(stderr.String(), "redis-usage-queue-retention-seconds") {
		t.Fatalf("expected normalization warning on stderr, got: %q", stderr.String())
	}
}

const checkConfigNoWorkersHelperEnv = "CLIPROXY_TEST_CHECK_CONFIG_NO_WORKERS_HELPER"

func TestCheckConfigNoWorkersHelper(t *testing.T) {
	if os.Getenv(checkConfigNoWorkersHelperEnv) != "1" {
		return
	}
	for index, arg := range os.Args {
		if arg == "--" {
			os.Args = append([]string{os.Args[0]}, os.Args[index+1:]...)
			flag.CommandLine = flag.NewFlagSet(os.Args[0], flag.ExitOnError)
			code := run()
			if _, isPipe := gin.DefaultWriter.(*io.PipeWriter); isPipe {
				_, _ = fmt.Fprintln(os.Stderr, "unexpected gin.DefaultWriter background pipe worker started")
				os.Exit(99)
			}
			if _, isPipe := gin.DefaultErrorWriter.(*io.PipeWriter); isPipe {
				_, _ = fmt.Fprintln(os.Stderr, "unexpected gin.DefaultErrorWriter background pipe worker started")
				os.Exit(99)
			}
			os.Exit(code)
		}
	}
	t.Fatal("missing server arguments")
}

func TestCheckConfigDoesNotStartLoggerBackgroundWorkers(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	if errWrite := os.WriteFile(configPath, []byte("config-version: 8\nserver:\n  port: 8317\n"), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCheckConfigNoWorkersHelper$", "--", "-check-config", "-config", configPath)
	command.SysProcAttr = &serverExitProcessAttrs
	command.Dir = dir
	command.Env = append(os.Environ(), checkConfigNoWorkersHelperEnv+"=1")

	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr

	errRun := command.Run()
	if errRun != nil || command.ProcessState == nil || command.ProcessState.ExitCode() != 0 {
		t.Fatalf("expected exit code 0 without logger pipe workers, got err=%v exit=%v\nstdout:\n%s\nstderr:\n%s",
			errRun, command.ProcessState, stdout.String(), stderr.String())
	}

	var report cliCheckConfigReport
	if errUnmarshal := json.Unmarshal(stdout.Bytes(), &report); errUnmarshal != nil {
		t.Fatalf("stdout is not valid JSON: %v\nstdout:\n%s", errUnmarshal, stdout.String())
	}
	if !report.Valid {
		t.Fatalf("expected valid report, got errors=%+v", report.Errors)
	}
}
