package config

import (
	"testing"

	"gopkg.in/yaml.v3"
)

func TestV8CodexCloakingIdentityConfig(t *testing.T) {
	raw := []byte(`
upstream:
  codex:
    cloaking-user-agent: "  codex_cli_rs/0.178.0 (Mac OS 27.2.1; arm64)  "
    cloaking-originator: " codex_cli_rs "
api-keys:
  codex:
    - name: codex-1
      base-url: "https://example.invalid/v1"
      cloaking-user-agent: "group-agent/1.0"
      cloaking-originator: "group-originator"
      keys:
        - api-key: "key-1"
        - api-key: "key-2"
          cloaking-user-agent: " key-agent/2.0 "
          cloaking-originator: " key-originator "
`)

	if err := ValidateV8Config(raw); err != nil {
		t.Fatalf("ValidateV8Config() error = %v", err)
	}
	cfg, err := ParseConfigBytes(raw)
	if err != nil {
		t.Fatalf("ParseConfigBytes() error = %v", err)
	}
	const wantGlobalAgent = "codex_cli_rs/0.178.0 (Mac OS 27.2.1; arm64)"
	if got := cfg.Codex.CloakingUserAgent; got != wantGlobalAgent {
		t.Errorf("Codex.CloakingUserAgent = %q, want %q", got, wantGlobalAgent)
	}
	if got := cfg.Codex.CloakingOriginator; got != "codex_cli_rs" {
		t.Errorf("Codex.CloakingOriginator = %q, want %q", got, "codex_cli_rs")
	}
	if got := cfg.ForAPIKey().Codex.CloakingUserAgent; got != wantGlobalAgent {
		t.Errorf("ForAPIKey().Codex.CloakingUserAgent = %q, want %q", got, wantGlobalAgent)
	}
	if len(cfg.CodexKey) != 2 {
		t.Fatalf("len(CodexKey) = %d, want 2", len(cfg.CodexKey))
	}
	if got := cfg.CodexKey[0].CloakingUserAgent; got != "group-agent/1.0" {
		t.Errorf("CodexKey[0].CloakingUserAgent = %q, want %q", got, "group-agent/1.0")
	}
	if got := cfg.CodexKey[0].CloakingOriginator; got != "group-originator" {
		t.Errorf("CodexKey[0].CloakingOriginator = %q, want %q", got, "group-originator")
	}
	if got := cfg.CodexKey[1].CloakingUserAgent; got != "key-agent/2.0" {
		t.Errorf("CodexKey[1].CloakingUserAgent = %q, want %q", got, "key-agent/2.0")
	}
	if got := cfg.CodexKey[1].CloakingOriginator; got != "key-originator" {
		t.Errorf("CodexKey[1].CloakingOriginator = %q, want %q", got, "key-originator")
	}
}

func TestCodexCloakingIdentityLegacyLayoutMapsToUpstream(t *testing.T) {
	raw := []byte(`
codex:
  cloaking-user-agent: "legacy-agent/1.0"
  cloaking-originator: "legacy-originator"
`)
	migrated, _, err := NormalizeConfigLayout(raw, true)
	if err != nil {
		t.Fatalf("NormalizeConfigLayout() error = %v", err)
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(migrated, &doc); err != nil {
		t.Fatalf("yaml.Unmarshal() error = %v", err)
	}
	if got := yamlPath(doc.Content[0], "upstream.codex.cloaking-user-agent"); got == nil || got.Value != "legacy-agent/1.0" {
		t.Errorf("upstream.codex.cloaking-user-agent = %v, want legacy-agent/1.0", got)
	}
	if got := yamlPath(doc.Content[0], "upstream.codex.cloaking-originator"); got == nil || got.Value != "legacy-originator" {
		t.Errorf("upstream.codex.cloaking-originator = %v, want legacy-originator", got)
	}
	if got := yamlPath(doc.Content[0], "oauth.providers.codex.cloaking-user-agent"); got != nil {
		t.Error("legacy cloaking identity was migrated into the OAuth-only Codex section")
	}
}
