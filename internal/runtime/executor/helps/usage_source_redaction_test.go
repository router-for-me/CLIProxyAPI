package helps

import (
	"context"
	"strings"
	"testing"

	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

func TestResolveUsageSourceRedactsFileBackedAPIKey(t *testing.T) {
	const secret = "sk-plugin-file-plaintext-secret"

	filePluginWithEmail := &cliproxyauth.Auth{
		ID:       "acme.json",
		FileName: "acme.json",
		Provider: "acme",
		Label:    "acme-acct",
		Attributes: map[string]string{
			cliproxyauth.AttributeAuthKind:      cliproxyauth.AuthKindAPIKey,
			cliproxyauth.AttributeAPIKey:        secret,
			cliproxyauth.AttributePath:          "/auths/acme.json",
			cliproxyauth.AttributeSource:        "/auths/acme.json",
			cliproxyauth.AttributeSourceBackend: cliproxyauth.AuthSourceFile,
		},
		Metadata: map[string]any{
			"type":  "acme",
			"email": "user@example.com",
		},
	}
	if src := resolveUsageSource(filePluginWithEmail, secret); src != "user@example.com" || strings.Contains(src, secret) {
		t.Fatalf("resolveUsageSource(file plugin with email) = %q, want user@example.com without secret", src)
	}

	filePluginNoEmail := &cliproxyauth.Auth{
		ID:       "acme-no-email.json",
		FileName: "acme-no-email.json",
		Provider: "acme",
		Label:    secret,
		Attributes: map[string]string{
			cliproxyauth.AttributeAuthKind:      cliproxyauth.AuthKindAPIKey,
			cliproxyauth.AttributeAPIKey:        secret,
			cliproxyauth.AttributePath:          "/auths/acme-no-email.json",
			cliproxyauth.AttributeSource:        "/auths/acme-no-email.json",
			cliproxyauth.AttributeSourceBackend: cliproxyauth.AuthSourceFile,
		},
		Metadata: map[string]any{"type": "acme"},
	}
	if src := resolveUsageSource(filePluginNoEmail, secret); src == "" || strings.Contains(src, secret) {
		t.Fatalf("resolveUsageSource(file plugin without email) = %q, want non-empty safe identifier without secret", src)
	}

	// Verify UsageReporter.buildRecord emits redacted Source for file-backed plugin API keys.
	reporter := NewUsageReporter(context.Background(), "acme", "acme-model", filePluginWithEmail)
	record := reporter.buildRecord(usage.Detail{TotalTokens: 10}, false, usage.Failure{})
	if strings.Contains(record.Source, secret) || record.Source != "user@example.com" {
		t.Fatalf("UsageReporter record.Source = %q, want user@example.com without secret", record.Source)
	}

	// Config API key credentials must retain existing source behavior.
	configKeyAuth := &cliproxyauth.Auth{
		ID:       "openai:0",
		Provider: "openai",
		Attributes: map[string]string{
			cliproxyauth.AttributeAuthKind:      cliproxyauth.AuthKindAPIKey,
			cliproxyauth.AttributeAPIKey:        "sk-config-visible",
			cliproxyauth.AttributeSource:        "config:openai",
			cliproxyauth.AttributeSourceBackend: cliproxyauth.AuthSourceConfig,
		},
	}
	if src := resolveUsageSource(configKeyAuth, ""); src != "sk-config-visible" {
		t.Fatalf("resolveUsageSource(config api_key) = %q, want sk-config-visible", src)
	}

	// Static access_token stored as Label must never leak into usage Source.
	const staticTok = "gho_static_access_token_secret_9043"
	fileStaticAccessToken := &cliproxyauth.Auth{
		ID:       "kimi-static.json",
		FileName: "kimi-static.json",
		Provider: "kimi",
		Label:    staticTok,
		Attributes: map[string]string{
			cliproxyauth.AttributeAuthKind:      cliproxyauth.AuthKindAPIKey,
			cliproxyauth.AttributePath:          "/auths/kimi-static.json",
			cliproxyauth.AttributeSource:        "/auths/kimi-static.json",
			cliproxyauth.AttributeSourceBackend: cliproxyauth.AuthSourceFile,
		},
		Metadata: map[string]any{
			"type":         "kimi",
			"auth_kind":    "apikey",
			"access_token": staticTok,
		},
	}
	if src := resolveUsageSource(fileStaticAccessToken, staticTok); src == "" || strings.Contains(src, staticTok) {
		t.Fatalf("resolveUsageSource(static access_token label) = %q, want non-empty safe identifier without secret", src)
	}

	// Secret stored in Attributes[access_token] and leaked into Label/FileName/ID must never appear in usage Source.
	const attrAccessSecret = "sk_attr_access_secret_9043"
	fileSecretInID := &cliproxyauth.Auth{
		ID:       attrAccessSecret + ".json",
		FileName: attrAccessSecret + ".json",
		Provider: "kimi",
		Label:    attrAccessSecret,
		Attributes: map[string]string{
			cliproxyauth.AttributeAuthKind:      cliproxyauth.AuthKindAPIKey,
			"access_token":                      attrAccessSecret,
			cliproxyauth.AttributePath:          "/auths/" + attrAccessSecret + ".json",
			cliproxyauth.AttributeSource:        "/auths/" + attrAccessSecret + ".json",
			cliproxyauth.AttributeSourceBackend: cliproxyauth.AuthSourceFile,
		},
		Metadata: map[string]any{"type": "kimi", "auth_kind": "apikey"},
	}
	if src := resolveUsageSource(fileSecretInID, attrAccessSecret); src == "" || strings.Contains(src, attrAccessSecret) {
		t.Fatalf("resolveUsageSource(secret in attr/filename/id) = %q, want non-empty safe identifier without secret", src)
	}

	// Devin session_token stored as Label must never appear in usage Source.
	const sessSecret = "devin_session_secret_9043"
	devinSessionAuth := &cliproxyauth.Auth{
		ID:       "devin-static.json",
		FileName: "devin-static.json",
		Provider: "devin",
		Label:    sessSecret,
		Attributes: map[string]string{
			cliproxyauth.AttributeAuthKind:      cliproxyauth.AuthKindAPIKey,
			cliproxyauth.AttributePath:          "/auths/devin-static.json",
			cliproxyauth.AttributeSource:        "/auths/devin-static.json",
			cliproxyauth.AttributeSourceBackend: cliproxyauth.AuthSourceFile,
		},
		Metadata: map[string]any{"type": "devin", "auth_kind": "apikey", "session_token": sessSecret},
	}
	if src := resolveUsageSource(devinSessionAuth, ""); src == "" || strings.Contains(src, sessSecret) {
		t.Fatalf("resolveUsageSource(devin session_token label) = %q, want non-empty safe identifier without secret", src)
	}

	// camelCase accessToken, dca_token, and nested token objects must never leak through Label.
	for _, tc := range []struct {
		name   string
		secret string
		meta   map[string]any
	}{
		{name: "camelCase accessToken", secret: "sk_camel_access_9043", meta: map[string]any{"type": "acme", "auth_kind": "apikey", "accessToken": "sk_camel_access_9043"}},
		{name: "dca_token", secret: "dca:meta_secret_9043", meta: map[string]any{"type": "meta", "auth_kind": "apikey", "dca_token": "dca:meta_secret_9043"}},
		{name: "nested token map", secret: "sk_nested_tok_9043", meta: map[string]any{"type": "acme", "auth_kind": "apikey", "token": map[string]any{"access_token": "sk_nested_tok_9043"}}},
	} {
		a := &cliproxyauth.Auth{
			ID:       "cred.json",
			FileName: "cred.json",
			Provider: "acme",
			Label:    tc.secret,
			Attributes: map[string]string{
				cliproxyauth.AttributeAuthKind:      cliproxyauth.AuthKindAPIKey,
				cliproxyauth.AttributeSourceBackend: cliproxyauth.AuthSourceFile,
			},
			Metadata: tc.meta,
		}
		if src := resolveUsageSource(a, ""); src == "" || strings.Contains(src, tc.secret) {
			t.Fatalf("resolveUsageSource(%s) = %q, want safe identifier without secret", tc.name, src)
		}
	}
}
