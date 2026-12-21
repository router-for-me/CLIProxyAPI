package cmd

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	log "github.com/sirupsen/logrus"
)

func writeSelfSignedTLSPair(t *testing.T, dir string) (string, string) {
	t.Helper()
	priv, errKey := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if errKey != nil {
		t.Fatalf("GenerateKey: %v", errKey)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"localhost"},
	}
	derBytes, errCert := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if errCert != nil {
		t.Fatalf("CreateCertificate: %v", errCert)
	}
	keyDER, errMarshalKey := x509.MarshalECPrivateKey(priv)
	if errMarshalKey != nil {
		t.Fatalf("MarshalECPrivateKey: %v", errMarshalKey)
	}
	certPath := filepath.Join(dir, "cert.pem")
	keyPath := filepath.Join(dir, "key.pem")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: derBytes})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	if errWriteCert := os.WriteFile(certPath, certPEM, 0o600); errWriteCert != nil {
		t.Fatalf("WriteFile(cert): %v", errWriteCert)
	}
	if errWriteKey := os.WriteFile(keyPath, keyPEM, 0o600); errWriteKey != nil {
		t.Fatalf("WriteFile(key): %v", errWriteKey)
	}
	return certPath, keyPath
}

func TestCheckConfigValidatesExampleConfigReadOnly(t *testing.T) {
	examplePath := filepath.Join("..", "..", "config.example.yaml")
	before, errRead := os.ReadFile(examplePath)
	if errRead != nil {
		t.Fatalf("ReadFile(config.example.yaml): %v", errRead)
	}

	var stdout, stderr bytes.Buffer
	code := runCheckConfig(examplePath, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("runCheckConfig(config.example.yaml) = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, stdout.String(), stderr.String())
	}

	var report CheckConfigReport
	if errUnmarshal := json.Unmarshal(stdout.Bytes(), &report); errUnmarshal != nil {
		t.Fatalf("json.Unmarshal: %v\nstdout:\n%s", errUnmarshal, stdout.String())
	}
	if !report.Valid {
		t.Fatalf("report.Valid = false, want true (errors=%+v)", report.Errors)
	}
	if report.Summary == nil || !report.Summary.ExampleAPIKeySafeMode {
		t.Fatalf("expected example_api_key_safe_mode warning on config.example.yaml, got summary=%+v warnings=%+v", report.Summary, report.Warnings)
	}

	after, errReadAfter := os.ReadFile(examplePath)
	if errReadAfter != nil || !bytes.Equal(before, after) {
		t.Fatalf("config.example.yaml changed after read-only check: err=%v", errReadAfter)
	}
}

func TestCheckConfigValidTLSAndLegacyLayout(t *testing.T) {
	dir := t.TempDir()
	certPath, keyPath := writeSelfSignedTLSPair(t, dir)
	cfgPath := filepath.Join(dir, "legacy.yaml")
	raw := "host: 127.0.0.1\nport: 8317\nproxy-url: socks5h://user:secret-pass@127.0.0.1:1080\ntls:\n  enable: true\n  cert: " + certPath + "\n  key: " + keyPath + "\napi-keys:\n  - k1\n  - k1\nrouting:\n  strategy: wrr\n  session-affinity: true\n  session-affinity-ttl: 45m\n  session-affinity-rebind-on: quota\ncooldown-status-code: 503\nclaude-api-key:\n  - api-key: sk-ant-secret\n    base-url: https://api.anthropic.com\n    fingerprint-profile: claude-code-cli\n    cloak:\n      entrypoint: sdk-cli\n      cache-ttl: 1h\n"
	if errWrite := os.WriteFile(cfgPath, []byte(raw), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}

	var stdout, stderr bytes.Buffer
	code := runCheckConfig(cfgPath, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("runCheckConfig() = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, stdout.String(), stderr.String())
	}
	if strings.Contains(stdout.String(), "secret-pass") || strings.Contains(stdout.String(), "sk-ant-secret") {
		t.Fatalf("report leaked credential secrets:\n%s", stdout.String())
	}

	var report CheckConfigReport
	if errUnmarshal := json.Unmarshal(stdout.Bytes(), &report); errUnmarshal != nil {
		t.Fatalf("json.Unmarshal: %v", errUnmarshal)
	}
	if !report.Valid || report.Summary == nil {
		t.Fatalf("expected valid report with summary, got %+v", report)
	}
	if !report.Summary.TLSEnabled || report.Summary.APIKeyCount != 1 {
		t.Fatalf("unexpected summary: %+v", report.Summary)
	}
	if report.Summary.Routing.Strategy != "weighted-round-robin" ||
		report.Summary.Routing.CooldownStatusCode != 503 ||
		report.Summary.Routing.SynthesizedCredentials != 1 ||
		report.Summary.Routing.CredentialsByProvider["claude"] != 1 {
		t.Fatalf("unexpected routing summary: %+v", report.Summary.Routing)
	}
}

func TestCheckConfigCollectsValidationErrorsWithoutLeakingSecrets(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "broken.yaml")
	raw := `config-version: 8
server:
  host: "::1"
  port: 70000
  tls:
    enable: true
    cert: ""
    key: ""
observability:
  pprof:
    enable: true
    addr: "not-a-host-port"
requests:
  proxy-url: "ftp://proxyuser:super-secret-proxy@proxy.invalid:8080"
routing:
  strategy: "unknown-strategy"
  session-affinity: true
  session-affinity-ttl: "-5s"
  session-affinity-rebind-on: "sometimes"
  cooldown:
    status-code: 200
api-keys:
  claude:
    - name: "claude-broken"
      base-url: "https://user:base-secret@api.example.com:99999/secret-path-token/v1?api_key=query-secret-val#frag-secret"
      keys:
        - api-key: "sk-ant-top-secret"
          fingerprint-profile: "unknown-profile"
          cloak:
            entrypoint: "bad-ep"
            cache-ttl: "99h"
`
	if errWrite := os.WriteFile(cfgPath, []byte(raw), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}

	var stdout, stderr bytes.Buffer
	code := runCheckConfig(cfgPath, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("runCheckConfig() = %d, want 1\nstdout:\n%s", code, stdout.String())
	}

	outStr := stdout.String()
	for _, secret := range []string{"super-secret-proxy", "sk-ant-top-secret", "base-secret", "secret-path-token", "query-secret-val", "frag-secret"} {
		if strings.Contains(outStr, secret) {
			t.Fatalf("error report leaked secret %q:\n%s", secret, outStr)
		}
	}
	if !strings.Contains(outStr, "https://api.example.com:99999") {
		t.Fatalf("expected redacted scheme+host diagnostic in output:\n%s", outStr)
	}

	var report CheckConfigReport
	if errUnmarshal := json.Unmarshal([]byte(outStr), &report); errUnmarshal != nil {
		t.Fatalf("json.Unmarshal: %v", errUnmarshal)
	}
	if report.Valid {
		t.Fatal("report.Valid = true, want false")
	}

	codes := make(map[string]bool, len(report.Errors))
	for _, diag := range report.Errors {
		codes[diag.Code] = true
	}
	wantCodes := []string{
		"invalid_port",
		"invalid_tls_config",
		"invalid_pprof_addr",
		"invalid_proxy_url",
		"invalid_routing_strategy",
		"invalid_session_affinity_ttl",
		"invalid_session_affinity_rebind_on",
		"invalid_cooldown_status_code",
		"invalid_base_url",
		"invalid_fingerprint_profile",
		"invalid_claude_cloak",
	}
	for _, wantCode := range wantCodes {
		if !codes[wantCode] {
			t.Errorf("missing expected error code %q in %+v", wantCode, report.Errors)
		}
	}
}

func TestCheckConfigRejectsUnbracketedIPv6HostAndDirectoryAndParseErrors(t *testing.T) {
	t.Run("directory_path", func(t *testing.T) {
		report := CheckConfig(t.TempDir())
		if report.Valid || len(report.Errors) == 0 || report.Errors[0].Stage != "load" {
			t.Fatalf("expected load error for directory path, got %+v", report)
		}
	})

	t.Run("unbracketed_ipv6_host", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "ipv6.yaml")
		if errWrite := os.WriteFile(cfgPath, []byte("server:\n  host: \"::1\"\n  port: 8317\n"), 0o600); errWrite != nil {
			t.Fatal(errWrite)
		}
		report := CheckConfig(cfgPath)
		if report.Valid || len(report.Errors) != 1 || report.Errors[0].Code != "invalid_listen_address" {
			t.Fatalf("expected invalid_listen_address error, got %+v", report)
		}
	})

	t.Run("invalid_trusted_proxy_and_model_catalog", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "bad-catalog.yaml")
		if errWrite := os.WriteFile(cfgPath, []byte("models:\n  catalog: relative/path.json\n"), 0o600); errWrite != nil {
			t.Fatal(errWrite)
		}
		report := CheckConfig(cfgPath)
		if report.Valid || len(report.Errors) == 0 || report.Errors[0].Stage != "parse" {
			t.Fatalf("expected parse error for relative model catalog, got %+v", report)
		}
	})

	t.Run("ephemeral_port_warning", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "port0.yaml")
		if errWrite := os.WriteFile(cfgPath, []byte("debug: true\n"), 0o600); errWrite != nil {
			t.Fatal(errWrite)
		}
		report := CheckConfig(cfgPath)
		if !report.Valid {
			t.Fatalf("expected valid report for port 0, got errors=%+v", report.Errors)
		}
		if len(report.Warnings) != 1 || report.Warnings[0].Code != "ephemeral_port" {
			t.Fatalf("expected ephemeral_port warning, got %+v", report.Warnings)
		}
	})
}

func TestCheckConfigSupportsAllRoutingStrategyAliases(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{raw: "", want: "round-robin"},
		{raw: "round-robin", want: "round-robin"},
		{raw: "roundrobin", want: "round-robin"},
		{raw: "rr", want: "round-robin"},
		{raw: "RR", want: "round-robin"},
		{raw: "weighted-round-robin", want: "weighted-round-robin"},
		{raw: "weightedroundrobin", want: "weighted-round-robin"},
		{raw: "wrr", want: "weighted-round-robin"},
		{raw: "fill-first", want: "fill-first"},
		{raw: "fillfirst", want: "fill-first"},
		{raw: "ff", want: "fill-first"},
		{raw: "quota-aware", want: "quota-aware"},
	}

	for _, tc := range cases {
		name := tc.raw
		if name == "" {
			name = "empty"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			cfgPath := filepath.Join(dir, "strategy.yaml")
			raw := "config-version: 8\nserver:\n  port: 8317\nrouting:\n  strategy: " + tc.raw + "\n"
			if tc.raw == "" {
				raw = "config-version: 8\nserver:\n  port: 8317\n"
			}
			if errWrite := os.WriteFile(cfgPath, []byte(raw), 0o600); errWrite != nil {
				t.Fatal(errWrite)
			}

			report := CheckConfig(cfgPath)
			if !report.Valid {
				t.Fatalf("expected routing.strategy=%q to be valid, got errors=%+v", tc.raw, report.Errors)
			}
			if report.Summary == nil || report.Summary.Routing.Strategy != tc.want {
				t.Fatalf("strategy=%q got summary=%+v, want %q", tc.raw, report.Summary, tc.want)
			}
		})
	}
}

func TestCheckConfigRedactsSecretsInParseAndValidationErrors(t *testing.T) {
	tests := []struct {
		name         string
		yaml         string
		wantCode     string
		forbidden    []string
		wantContains []string
	}{
		{
			name:         "yaml_type_error_scalar_secret",
			yaml:         "config-version: 8\nserver:\n  port: 8317\naccess:\n  api-keys: \"sk-yaml-type-secret-123\"\n",
			wantCode:     "config_parse_failed",
			forbidden:    []string{"sk-yaml-type-secret-123"},
			wantContains: []string{"cannot unmarshal", "<redacted>"},
		},
		{
			name:         "yaml_type_error_port_secret",
			yaml:         "config-version: 8\nserver:\n  port: \"sk-port-type-secret-456\"\n",
			wantCode:     "config_parse_failed",
			forbidden:    []string{"sk-port-type-secret-456"},
			wantContains: []string{"cannot unmarshal", "<redacted>"},
		},
		{
			name:         "quoted_config_validation_error_secret",
			yaml:         "config-version: 8\nserver:\n  port: 8317\n  kv-store:\n    sync-mode: \"sk-sync-mode-secret-789\"\n",
			wantCode:     "config_parse_failed",
			forbidden:    []string{"sk-sync-mode-secret-789"},
			wantContains: []string{"server.kv-store.sync-mode", "<redacted>", "\"sync\", \"batch\", or \"periodic\""},
		},
		{
			name:         "marker_injection_cannot_bypass_redaction",
			yaml:         "config-version: 8\nserver:\n  port: 8317\n  kv-store:\n    sync-mode: \"invalid (allowed: sk-marker-bypass-secret)\"\n",
			wantCode:     "config_parse_failed",
			forbidden:    []string{"sk-marker-bypass-secret"},
			wantContains: []string{"server.kv-store.sync-mode", "<redacted>", "\"sync\", \"batch\", or \"periodic\""},
		},
		{
			name:         "wrapped_net_parse_cidr_error_secret",
			yaml:         "config-version: 8\nserver:\n  port: 8317\n  trusted-proxies:\n    - \"sk-trusted-proxy-secret\"\n",
			wantCode:     "config_parse_failed",
			forbidden:    []string{"sk-trusted-proxy-secret"},
			wantContains: []string{"trusted-proxies", "invalid CIDR address: <redacted>"},
		},
		{
			name:         "upstream_base_url_path_and_query_secret",
			yaml:         "config-version: 8\nserver:\n  port: 8317\napi-keys:\n  openai-compatibility:\n    - name: example\n      base-url: \"https://example.com:99999/secret-path-seg/v1?api_key=openai-query-secret#frag-secret\"\n      keys:\n        - api-key: \"sk-openai-key-secret\"\n",
			wantCode:     "invalid_base_url",
			forbidden:    []string{"secret-path-seg", "openai-query-secret", "frag-secret", "sk-openai-key-secret"},
			wantContains: []string{"https://example.com:99999"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			cfgPath := filepath.Join(dir, "config.yaml")
			if errWrite := os.WriteFile(cfgPath, []byte(tt.yaml), 0o600); errWrite != nil {
				t.Fatal(errWrite)
			}

			var stdout, stderr bytes.Buffer
			code := runCheckConfig(cfgPath, &stdout, &stderr)
			if code != 1 {
				t.Fatalf("runCheckConfig() = %d, want 1\nstdout:\n%s", code, stdout.String())
			}

			outStr := stdout.String()
			for _, secret := range tt.forbidden {
				if strings.Contains(outStr, secret) {
					t.Fatalf("JSON report leaked secret %q:\n%s", secret, outStr)
				}
			}

			var report CheckConfigReport
			if errUnmarshal := json.Unmarshal([]byte(outStr), &report); errUnmarshal != nil {
				t.Fatalf("json.Unmarshal: %v\nstdout:\n%s", errUnmarshal, outStr)
			}
			if report.Valid || len(report.Errors) == 0 {
				t.Fatalf("expected invalid report with errors, got %+v", report)
			}
			if report.Errors[0].Code != tt.wantCode {
				t.Fatalf("error code = %q, want %q (errors=%+v)", report.Errors[0].Code, tt.wantCode, report.Errors)
			}
			for _, expected := range tt.wantContains {
				if !strings.Contains(report.Errors[0].Message, expected) {
					t.Fatalf("expected message %q to contain %q", report.Errors[0].Message, expected)
				}
			}
		})
	}
}

func TestRunCheckConfigIsolatesLogrusFromStdout(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "warn.yaml")
	raw := "config-version: 8\nserver:\n  port: 8317\nobservability:\n  usage:\n    redis-usage-queue-retention-seconds: 4000\n"
	if errWrite := os.WriteFile(cfgPath, []byte(raw), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}

	var stdout, stderr bytes.Buffer
	logger := log.StandardLogger()
	prevOut := logger.Out
	logger.SetOutput(&stdout)
	defer logger.SetOutput(prevOut)

	code := runCheckConfig(cfgPath, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("runCheckConfig() = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, stdout.String(), stderr.String())
	}

	var report CheckConfigReport
	if errUnmarshal := json.Unmarshal(stdout.Bytes(), &report); errUnmarshal != nil {
		t.Fatalf("stdout was polluted by logger output: %v\nstdout:\n%s\nstderr:\n%s", errUnmarshal, stdout.String(), stderr.String())
	}
	if !report.Valid {
		t.Fatalf("expected valid report, got errors=%+v", report.Errors)
	}
	if !strings.Contains(stderr.String(), "redis-usage-queue-retention-seconds") {
		t.Fatalf("expected parser normalization warning on stderr, got: %q", stderr.String())
	}
	if logger.Out != &stdout {
		t.Fatal("expected runCheckConfig to restore previous logrus output writer")
	}
}
