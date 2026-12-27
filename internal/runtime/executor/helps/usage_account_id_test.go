package helps

import (
	"context"
	"testing"

	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

func TestUsageReporterPropagatesConfiguredAccountID(t *testing.T) {
	configuredAuth := &cliproxyauth.Auth{
		ID:       "claude:apikey:abc123",
		Provider: "claude",
		Attributes: map[string]string{
			cliproxyauth.AttributeAPIKey:              "sk-ant-secret",
			cliproxyauth.AttributeSource:              "config:claude[abc123]",
			cliproxyauth.AttributeConfiguredAccountID: "  acct-team-a  ",
		},
	}
	reporter := NewUsageReporter(context.Background(), "claude", "claude-sonnet-4", configuredAuth)
	record := reporter.buildRecord(usage.Detail{InputTokens: 10}, false)
	if record.AccountID != "acct-team-a" {
		t.Fatalf("record.AccountID = %q, want %q", record.AccountID, "acct-team-a")
	}

	// OAuth account_id metadata must not populate ConfiguredAccountID on usage records.
	oauthAuth := &cliproxyauth.Auth{
		ID:       "codex-oauth.json",
		Provider: "codex",
		Attributes: map[string]string{
			"account_id": "oauth-chatgpt-acct",
		},
		Metadata: map[string]any{
			"account_id": "oauth-chatgpt-acct",
		},
	}
	oauthReporter := NewUsageReporter(context.Background(), "codex", "gpt-5.4", oauthAuth)
	oauthRecord := oauthReporter.buildRecord(usage.Detail{InputTokens: 10}, false)
	if oauthRecord.AccountID != "" {
		t.Fatalf("oauth record.AccountID = %q, want empty", oauthRecord.AccountID)
	}
}

func TestEmitWebSocketResponseEventPropagatesConfiguredAccountID(t *testing.T) {
	var captured cliproxyexecutor.WebSocketResponseEvent
	opts := cliproxyexecutor.Options{
		WebSocketResponseObserver: func(_ context.Context, ev cliproxyexecutor.WebSocketResponseEvent) {
			captured = ev
		},
	}
	auth := &cliproxyauth.Auth{
		ID:       "codex:apikey:def456",
		Provider: "codex",
		Label:    "codex-apikey",
		Attributes: map[string]string{
			cliproxyauth.AttributeAPIKey:              "sk-codex-secret",
			cliproxyauth.AttributeConfiguredAccountID: "acct-ws-1",
		},
	}
	EmitWebSocketResponseEvent(context.Background(), opts, auth, "codex", "gpt-5.4", []byte(`{"type":"response.completed"}`))
	if captured.AccountID != "acct-ws-1" {
		t.Fatalf("captured.AccountID = %q, want %q", captured.AccountID, "acct-ws-1")
	}
}
